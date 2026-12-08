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
// PutBlob returns. To store many blobs, use a BlobBatch, which syncs each
// folder once.
func (s *Store) PutBlob(data []byte) (string, error) {
	b := s.NewBlobBatch()
	h, err := b.Put(data)
	if err != nil {
		return "", err
	}
	return h, b.Commit()
}

// BlobBatch stores several blobs and makes them durable together. Blobs
// are readable as soon as Put returns, but durable only after Commit:
// commit before writing a record that names them.
type BlobBatch struct {
	s      *Store
	shards map[string]bool
}

// NewBlobBatch starts a batch of blob writes.
func (s *Store) NewBlobBatch() *BlobBatch {
	return &BlobBatch{s: s, shards: map[string]bool{}}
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

// Commit makes every blob put in the batch durable: it fsyncs each shard
// folder once, then the blobs folder, which holds the shards' entries.
func (b *BlobBatch) Commit() error {
	if len(b.shards) == 0 {
		return nil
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
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrBlobCorrupt, hash, err)
	}
	if HashBytes(data) != hash {
		return nil, fmt.Errorf("%w: %s: contents don't match", ErrBlobCorrupt, hash)
	}
	return data, nil
}
