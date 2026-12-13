package store

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// ErrBlobNotFound is returned by GetBlob for a hash the store doesn't hold.
var ErrBlobNotFound = errors.New("blob not found")

// ErrBlobCorrupt is returned by GetBlob when a blob's contents don't match
// its name.
var ErrBlobCorrupt = errors.New("blob corrupt")

// HashBytes returns the blob name of data: the lowercase hex SHA-256 of its
// raw bytes.
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Store) blobPath(hash string) (string, error) {
	if !validHash(hash) {
		return "", fmt.Errorf("invalid blob hash %q", hash)
	}
	return filepath.Join(s.root, "blobs", hash[:2], hash[2:]), nil
}

// HasBlob reports whether the store holds the blob named hash.
func (s *Store) HasBlob(hash string) (bool, error) {
	p, err := s.blobPath(hash)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// PutBlob stores data and returns its hash. The blob is durable when
// PutBlob returns. held must hold the blob guard (see NewBlobBatch). To
// store many blobs, use a BlobBatch, which syncs each folder once.
func (s *Store) PutBlob(held *Locks, data []byte) (string, error) {
	b := s.NewBlobBatch(held)
	h, err := b.Put(data)
	if err != nil {
		return "", err
	}
	return h, b.Commit()
}

// ErrNoGuard is returned by Put on a batch whose lock set doesn't hold the
// blob guard.
var ErrNoGuard = errors.New("storing a blob needs a lock set that holds the blob guard")

// BlobBatch stores several blobs and makes them durable together. Blobs
// are readable as soon as Put returns, but durable only after Commit:
// commit before writing a record that names them.
//
// A memory batch (NewMemoryBlobs) stores nothing: it keeps the blobs the
// store doesn't hold in memory, and Get reads them from there.
type BlobBatch struct {
	s      *Store
	held   *Locks
	shards map[string]bool
	mem    map[string][]byte // a memory batch's blobs; nil otherwise
}

// NewBlobBatch starts a batch of blob writes. held is the lock set the
// writer holds from before its first Put until the record that names the
// blobs is durable: it must hold the blob guard, which keeps gc from
// deleting a blob between Put (which may find it already stored) and that
// record. Put refuses otherwise.
func (s *Store) NewBlobBatch(held *Locks) *BlobBatch {
	return &BlobBatch{s: s, held: held, shards: map[string]bool{}}
}

// NewMemoryBlobs returns a batch that writes nothing to the store: for
// blobs a read-only command makes (a diff's), which no record will name.
func (s *Store) NewMemoryBlobs() *BlobBatch {
	return &BlobBatch{s: s, shards: map[string]bool{}, mem: map[string][]byte{}}
}

// Get returns the contents of the blob named hash: a memory batch's own,
// else the store's.
func (b *BlobBatch) Get(hash string) ([]byte, error) {
	if data, ok := b.mem[hash]; ok {
		return data, nil
	}
	return b.s.GetBlob(hash)
}

// Put stores data, if the store doesn't hold it yet, and returns its hash.
// The contents are fsynced before they are renamed into place, so a blob
// that is visible is whole.
func (b *BlobBatch) Put(data []byte) (string, error) {
	hash := HashBytes(data)
	p, err := b.s.blobPath(hash)
	if err != nil {
		return "", err
	}
	if b.mem != nil {
		if _, ok := b.mem[hash]; !ok {
			if _, err := os.Stat(p); err != nil {
				b.mem[hash] = bytes.Clone(data)
			}
		}
		return hash, nil
	}
	if err := b.s.writable(); err != nil {
		return "", err
	}
	if !b.held.HoldsIn(b.s, GuardKey) {
		return "", ErrNoGuard
	}
	shard := filepath.Dir(p)
	// Commit syncs the shard even when the blob is already there: the
	// process that renamed it into place may not have synced it yet.
	b.shards[shard] = true
	if _, err := os.Stat(p); err == nil {
		return hash, nil
	}
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	if err := os.Mkdir(shard, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	// Concurrent writers of the same blob rename identical contents over
	// each other, which is harmless.
	if err := writeTempAndRename(p, buf.Bytes(), 0o444); err != nil {
		return "", fmt.Errorf("storing blob %s: %w", hash, err)
	}
	return hash, nil
}

// PutStaged stores the blob named hash from the file at path, which
// holds its stored form (zlib) and whose contents are durable: a remote
// pull's staged blob, verified when it was staged. The file is renamed
// into place unless the store holds the blob already (then it is left
// where it is). Like Put, it needs the blob guard, and the blob is
// durable only after Commit. It reports whether it moved the file.
func (b *BlobBatch) PutStaged(hash, path string) (bool, error) {
	if b.mem != nil {
		return false, errors.New("a memory batch can't take a staged blob")
	}
	if err := b.s.writable(); err != nil {
		return false, err
	}
	if !b.held.HoldsIn(b.s, GuardKey) {
		return false, ErrNoGuard
	}
	p, err := b.s.blobPath(hash)
	if err != nil {
		return false, err
	}
	shard := filepath.Dir(p)
	b.shards[shard] = true
	if _, err := os.Stat(p); err == nil {
		return false, nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("staged blob %s isn't a file", hash)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		return false, err
	}
	if err := os.Mkdir(shard, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return false, err
	}
	if err := os.Rename(path, p); err != nil {
		return false, fmt.Errorf("storing blob %s: %w", hash, err)
	}
	return true, nil
}

// Keep adds a blob the store already holds, which the batch's writer
// reuses without putting it (a cached hash), to the blobs Commit makes
// durable: whoever stored it may not have synced it yet.
func (b *BlobBatch) Keep(hash string) error {
	if b.mem != nil {
		return nil
	}
	if !b.held.HoldsIn(b.s, GuardKey) {
		return ErrNoGuard
	}
	p, err := b.s.blobPath(hash)
	if err != nil {
		return err
	}
	b.shards[filepath.Dir(p)] = true
	return nil
}

// Commit makes every blob put in the batch durable: it fsyncs each shard
// folder once, then the blobs folder, which holds the shards' entries.
func (b *BlobBatch) Commit() error {
	if len(b.shards) == 0 {
		return nil
	}
	if err := b.s.writable(); err != nil {
		return err
	}
	shards := slices.Sorted(maps.Keys(b.shards))
	for _, d := range shards {
		if err := SyncDir(d); err != nil {
			return err
		}
	}
	if err := SyncDir(filepath.Join(b.s.root, "blobs")); err != nil {
		return err
	}
	clear(b.shards)
	return nil
}

// GetBlob returns the contents of the blob named hash, checking them against
// the hash.
func (s *Store) GetBlob(hash string) ([]byte, error) {
	return s.getBlob(hash, -1)
}

// ErrBlobTooLarge is a blob larger than a reader asked for.
var ErrBlobTooLarge = errors.New("blob too large")

// GetBlobMax is GetBlob for a blob of at most max bytes: it stops
// reading a larger one at that size, with ErrBlobTooLarge.
func (s *Store) GetBlobMax(hash string, max int) ([]byte, error) {
	return s.getBlob(hash, max)
}

// A blob's buffer starts at blobGuessRatio times its stored size, at
// most blobGuessMax.
const (
	blobGuessRatio = 4
	blobGuessMax   = 8 << 20
)

func (s *Store) getBlob(hash string, max int) ([]byte, error) {
	p, err := s.blobPath(hash)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrBlobNotFound, hash)
		}
		return nil, err
	}
	defer f.Close()
	zr, err := zlib.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrBlobCorrupt, hash, err)
	}
	defer zr.Close()
	var r io.Reader = zr
	if max >= 0 {
		r = io.LimitReader(zr, int64(max)+1)
	}
	// Text is stored at a few times less than its size: starting from
	// a guess by the file's size saves most of the copying a buffer
	// grown from nothing does. The guess bounds nothing: a blob is as
	// long as it is.
	var buf bytes.Buffer
	if fi, err := f.Stat(); err == nil {
		guess := min(fi.Size(), blobGuessMax/blobGuessRatio) * blobGuessRatio
		if max >= 0 {
			guess = min(guess, int64(max)+1)
		}
		buf.Grow(int(guess) + bytes.MinRead)
	}
	if _, err := buf.ReadFrom(r); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrBlobCorrupt, hash, err)
	}
	data := buf.Bytes()
	if cap(data) > 2*len(data)+bytes.MinRead {
		// Guessed far too much (what is stored hardly compressed):
		// the caller keeps only what the blob needs.
		data = bytes.Clone(data)
	}
	if max >= 0 && len(data) > max {
		return nil, fmt.Errorf("%w: %s is over %d bytes", ErrBlobTooLarge, hash, max)
	}
	if HashBytes(data) != hash {
		return nil, fmt.Errorf("%w: %s: contents don't match", ErrBlobCorrupt, hash)
	}
	return data, nil
}
