package engine

import (
	"bufio"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// A remote's staging folder (docs/DESIGN.md, "Staging"):
// remotes/<name>/staging/ holds what pulls downloaded, content-addressed
// and verified, so that nothing downloaded is held in memory and a
// failed, refused or interrupted pull is resumed without downloading
// again what arrived. Only a holder of the remote's lock uses it.
const (
	stagingFolder  = "staging"
	stagingBlobs   = "blobs"
	stagingObjects = "objects"
	stagingTmp     = "tmp"
)

// pullStage is a remote's staging folder.
type pullStage struct {
	dir  string // remotes/<name>/staging
	name string

	mu     sync.Mutex
	counts map[string]int  // records per staged batch object, by digest
	parsed map[string]bool // batches read whole, by batchRef
	blobs  map[string]bool // blobs this pull checked or downloaded
	synced map[string]bool // blobs/ and objects/ whose entry in staging/ is durable
}

func batchRef(id, digest string) string { return id + "@" + digest }

// stagingOf returns the staging folder of the remote named name, without
// touching it.
func (e *Engine) stagingOf(name string) (*pullStage, error) {
	dir, err := e.remoteFile(name, stagingFolder)
	if err != nil {
		return nil, err
	}
	return &pullStage{dir: dir, name: name, counts: map[string]int{}, parsed: map[string]bool{}, blobs: map[string]bool{}, synced: map[string]bool{}}, nil
}

// openStage returns the staging folder of the remote named name, with
// the temporary files an interrupted download left removed. The caller
// holds the remote's lock.
func (e *Engine) openStage(name string) (*pullStage, error) {
	st, err := e.stagingOf(name)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(filepath.Join(st.dir, stagingTmp)); err != nil {
		return nil, err
	}
	return st, nil
}

// removeStage removes the staging folder of the remote named name. The
// caller holds the remote's lock.
func (e *Engine) removeStage(name string) error {
	st, err := e.stagingOf(name)
	if err != nil {
		return err
	}
	return e.s.RemoveTree(st.dir)
}

func (st *pullStage) blobPath(h string) string {
	return filepath.Join(st.dir, stagingBlobs, h)
}

func (st *pullStage) objectPath(digest string) string {
	return filepath.Join(st.dir, stagingObjects, digest)
}

func lexists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// hasBlob reports whether the blob named h is staged and checked: by
// this pull's download, or by checkBlobs. An unchecked staged file
// counts as missing: the download replaces it.
func (st *pullStage) hasBlob(h string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.blobs[h]
}

// checkBlobs checks every staged blob an earlier pull left, as a
// download does (inflated into a SHA-256 that must give its name, the
// zlib stream ending cleanly with nothing after it), and removes those
// that don't pass, so the pull downloads them again. A pull calls it
// before planning, outside PairDB's locks.
func (st *pullStage) checkBlobs(ctx context.Context) error {
	dir := filepath.Join(st.dir, stagingBlobs)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if err := ctx.Err(); err != nil {
			return err
		}
		h := ent.Name()
		p := filepath.Join(dir, h)
		ok, err := checkStagedBlob(p, h)
		if err != nil {
			return err
		}
		if !ok {
			if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		st.mu.Lock()
		st.blobs[h] = true
		st.mu.Unlock()
	}
	return nil
}

// checkStagedBlob reports whether the file at p is a regular file
// holding the stored form of the blob named h. Only a failure to read
// the folder or file is an error.
func checkStagedBlob(p, h string) (bool, error) {
	if !validHash(h) {
		return false, nil
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return false, err
	} else if !fi.Mode().IsRegular() {
		return false, nil
	}
	br := bufio.NewReaderSize(f, 64<<10)
	zr, err := zlib.NewReader(br)
	if err != nil {
		return false, nil
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, zr); err != nil {
		return false, nil
	}
	if err := zr.Close(); err != nil {
		return false, nil
	}
	if _, err := br.ReadByte(); err != io.EOF {
		return false, nil
	}
	return hex.EncodeToString(sum.Sum(nil)) == h, nil
}

// hasObject reports whether the object with this digest is staged.
func (st *pullStage) hasObject(digest string) bool {
	return validSHA(digest) && lexists(st.objectPath(digest))
}

// has reports whether everything n names is staged.
func (st *pullStage) has(n *pullNeed) bool {
	for _, d := range n.batches {
		if !st.hasObject(d) {
			return false
		}
	}
	for _, d := range n.starts {
		if !st.hasObject(d) {
			return false
		}
	}
	for h := range n.blobs {
		if !st.hasBlob(h) {
			return false
		}
	}
	return true
}

// errUnstaged is a staged object that is missing or no longer matches
// its digest (it is removed then): a pull run again downloads it.
var errUnstaged = errors.New("a staged object is missing or damaged: run the pull again")

// readObject returns the staged object with this digest, checking it;
// ok is false if it isn't staged. A staged object that doesn't match is
// removed, and reported as not staged.
func (st *pullStage) readObject(digest string) (data []byte, ok bool, err error) {
	if !validSHA(digest) {
		return nil, false, fmt.Errorf("invalid digest %q", digest)
	}
	p := st.objectPath(digest)
	data, err = os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if sha(data) != digest {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, false, err
		}
		return nil, false, nil
	}
	return data, true, nil
}

// batch returns the records of batch id staged under digest; ok is false
// if it isn't staged.
func (st *pullStage) batch(id, digest string) ([]json.RawMessage, bool, error) {
	data, ok, err := st.readObject(digest)
	if err != nil || !ok {
		return nil, ok, err
	}
	recs, err := parseBatchObject(data, id)
	if err != nil {
		return nil, false, fmt.Errorf("%w: batch %s: %v", ErrRemoteChanged, id, err)
	}
	st.mu.Lock()
	st.counts[digest] = len(recs)
	st.parsed[batchRef(id, digest)] = true
	st.mu.Unlock()
	return recs, true, nil
}

// records returns a planned batch's records: its own, else the staged
// ones (errUnstaged if they aren't).
func (st *pullStage) records(b journalBatch) ([]json.RawMessage, error) {
	if b.Records != nil {
		return b.Records, nil
	}
	recs, ok, err := st.batch(b.ID, b.SHA)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("batch %s: %w", b.ID, errUnstaged)
	}
	return recs, nil
}

// check makes sure the staged batch b was read whole (its digest, its
// ID and its records checked), reading it if this pull hasn't.
func (st *pullStage) check(b journalBatch) error {
	st.mu.Lock()
	done := st.parsed[batchRef(b.ID, b.SHA)]
	st.mu.Unlock()
	if done {
		return nil
	}
	_, err := st.records(b)
	return err
}

// eachRecord calls fn with each record of bs in order, reading one
// staged batch at a time.
func (st *pullStage) eachRecord(bs []journalBatch, fn func(json.RawMessage) error) error {
	for _, b := range bs {
		recs, err := st.records(b)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if err := fn(r); err != nil {
				return err
			}
		}
	}
	return nil
}

// count returns how many records bs hold.
func (st *pullStage) count(bs []journalBatch) (int64, error) {
	var n int64
	for _, b := range bs {
		if b.Records != nil {
			n += int64(len(b.Records))
			continue
		}
		st.mu.Lock()
		c, ok := st.counts[b.SHA]
		st.mu.Unlock()
		if !ok {
			recs, err := st.records(b)
			if err != nil {
				return 0, err
			}
			c = len(recs)
		}
		n += int64(c)
	}
	return n, nil
}

// start returns the staged start object with this digest (errUnstaged
// if it isn't staged).
func (st *pullStage) start(digest string) ([]byte, error) {
	data, ok, err := st.readObject(digest)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("start %s: %w", digest, errUnstaged)
	}
	return data, nil
}

// temp creates a temporary file in tmp/.
func (st *pullStage) temp() (*os.File, error) {
	dir := filepath.Join(st.dir, stagingTmp)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, "obj-*")
}

// place fsyncs and closes f, then renames it to p and makes the name
// durable: p's folder, and once per pull and folder (blobs/ or objects/)
// the folders above it up to the remote's.
func (st *pullStage) place(f *os.File, p string) error {
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return err
	}
	if err := store.SyncDir(dir); err != nil {
		return err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.synced[dir] {
		return nil
	}
	if err := st.syncAbove(); err != nil {
		return err
	}
	st.synced[dir] = true
	return nil
}

// syncAbove fsyncs the staging folder and the remote's folder.
func (st *pullStage) syncAbove() error {
	for _, d := range []string{st.dir, filepath.Dir(st.dir)} {
		if err := store.SyncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// putObject stages data (a batch or start the plan made) under its
// digest, which it returns.
func (st *pullStage) putObject(data []byte) (string, error) {
	digest := sha(data)
	p := st.objectPath(digest)
	// One already there is kept only if it is whole: readObject removes
	// a damaged one (an earlier attempt's), which is then written anew.
	if _, ok, err := st.readObject(digest); err != nil {
		return "", err
	} else if ok {
		return digest, nil
	}
	f, err := st.temp()
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(data); err != nil {
		return "", err
	}
	if err := st.place(f, p); err != nil {
		return "", err
	}
	ok = true
	return digest, nil
}

// stageBatch stages a batch the plan made (its records in memory),
// keeping it by ID and digest only.
func (st *pullStage) stageBatch(jb *journalBatch) error {
	if jb.Records == nil {
		return nil
	}
	obj, err := batchObject(jb.ID, jb.Records)
	if err != nil {
		return err
	}
	digest, err := st.putObject(obj)
	if err != nil {
		return err
	}
	if digest != jb.SHA {
		return fmt.Errorf("batch %s: its records don't give its digest", jb.ID)
	}
	st.mu.Lock()
	st.counts[digest] = len(jb.Records)
	st.parsed[batchRef(jb.ID, digest)] = true
	st.mu.Unlock()
	jb.Records = nil
	return nil
}

// sync makes the staged objects' names durable: blobs/, objects/ and
// the folders above them up to the remote's. place does as it goes;
// this covers names an earlier pull left.
func (st *pullStage) sync() error {
	for _, d := range []string{filepath.Join(st.dir, stagingBlobs), filepath.Join(st.dir, stagingObjects), st.dir, filepath.Dir(st.dir)} {
		if err := store.SyncDir(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// fetchObject downloads the object at key, from its location loc, into
// objects/, checking it against digest as it arrives.
func (st *pullStage) fetchObject(ctx context.Context, r remote.Remote, key, loc, digest, what string) error {
	if !validSHA(digest) {
		return fmt.Errorf("%w: %s has an invalid digest", ErrRemoteChanged, what)
	}
	rc, err := r.Get(ctx, loc)
	if err != nil {
		return notFound(key, loc, fmt.Errorf("reading %s: %w", what, err))
	}
	defer rc.Close()
	f, err := st.temp()
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), rc); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// (A resumed read can find the object gone mid-body.)
		return notFound(key, loc, fmt.Errorf("reading %s: %w", what, err))
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("%w: %s doesn't match its digest", ErrRemoteChanged, what)
	}
	if err := st.place(f, st.objectPath(digest)); err != nil {
		return err
	}
	ok = true
	return nil
}

// teeReader reads through a buffered reader and copies every byte it
// gives out to w: what a zlib reader consumed, and nothing it didn't.
// It is a flate.Reader, so the decompressor reads no further ahead.
type teeReader struct {
	r    *bufio.Reader
	w    *bufio.Writer
	rerr error // the source's failure, other than its end
	werr error
}

func (t *teeReader) note(err error) {
	if err != nil && err != io.EOF && t.rerr == nil {
		t.rerr = err
	}
}

func (t *teeReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		if _, werr := t.w.Write(p[:n]); werr != nil {
			t.werr = werr
			return n, werr
		}
	}
	t.note(err)
	return n, err
}

func (t *teeReader) ReadByte() (byte, error) {
	c, err := t.r.ReadByte()
	if err == nil {
		if werr := t.w.WriteByte(c); werr != nil {
			t.werr = werr
			return 0, werr
		}
	}
	t.note(err)
	return c, err
}

// fetchBlob downloads the blob named h into blobs/: its stored form, as
// received, inflated as it arrives into a SHA-256 that must give h, the
// zlib stream ending cleanly with nothing after it.
func (st *pullStage) fetchBlob(ctx context.Context, r remote.Remote, h, loc string) error {
	if !validHash(h) {
		return fmt.Errorf("%w: invalid blob hash %q", ErrRemoteChanged, h)
	}
	rc, err := r.Get(ctx, loc)
	if err != nil {
		return notFound(blobKey(h), loc, fmt.Errorf("reading blob %s: %w", h, err))
	}
	defer rc.Close()
	f, err := st.temp()
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	t := &teeReader{r: bufio.NewReaderSize(rc, 64<<10), w: bufio.NewWriterSize(f, 64<<10)}
	failed := func(err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case t.werr != nil:
			return fmt.Errorf("staging blob %s: %w", h, t.werr)
		case t.rerr != nil:
			return notFound(blobKey(h), loc, fmt.Errorf("reading blob %s: %w", h, t.rerr))
		}
		return fmt.Errorf("%w: blob %s is damaged (%v)", ErrRemoteChanged, h, err)
	}
	zr, err := zlib.NewReader(t)
	if err != nil {
		return failed(err)
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, zr); err != nil {
		return failed(err)
	}
	if err := zr.Close(); err != nil {
		return failed(err)
	}
	// Nothing may follow the stream; reading to the end also lets the
	// backend check the whole body.
	if _, err := t.r.ReadByte(); err == nil {
		return failed(errors.New("bytes after its end"))
	} else if err != io.EOF {
		t.note(err)
		return failed(err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != h {
		return failed(errors.New("its contents don't match"))
	}
	if err := t.w.Flush(); err != nil {
		return fmt.Errorf("staging blob %s: %w", h, err)
	}
	if err := st.place(f, st.blobPath(h)); err != nil {
		return err
	}
	ok = true
	st.mu.Lock()
	st.blobs[h] = true
	st.mu.Unlock()
	return nil
}

// download stages what need names, jobs objects at once, each from its
// location (loc), verifying each digest and blob hash: see
// docs/DESIGN.md, "Staging".
func (e *Engine) download(ctx context.Context, r remote.Remote, need *pullNeed, st *pullStage, jobs int, loc func(string) string) error {
	type object struct {
		kind byte // 'b' batch, 's' start, 'o' blob
		key  string
	}
	var objs []object
	for _, k := range slices.Sorted(mapsKeys(need.batches)) {
		objs = append(objs, object{'b', k})
	}
	for _, wt := range slices.Sorted(mapsKeys(need.starts)) {
		objs = append(objs, object{'s', wt})
	}
	for _, h := range slices.Sorted(mapsKeys(need.blobs)) {
		objs = append(objs, object{'o', h})
	}
	return transfer(ctx, jobs, objs, func(ctx context.Context, o object) error {
		var err error
		switch o.kind {
		case 'b':
			d := need.batches[o.key]
			if st.hasObject(d) {
				return nil
			}
			err = st.fetchObject(ctx, r, o.key, loc(o.key), d, o.key)
		case 's':
			d := need.starts[o.key]
			if st.hasObject(d) {
				return nil
			}
			err = st.fetchObject(ctx, r, startKey(o.key), loc(startKey(o.key)), d, "the start of "+o.key)
		default:
			if st.hasBlob(o.key) {
				return nil
			}
			err = st.fetchBlob(ctx, r, o.key, loc(blobKey(o.key)))
		}
		if err != nil {
			return err
		}
		return e.atStep("remote-pull-staged")
	})
}

// stageSize returns how many objects the remote's staging folder holds,
// and their bytes.
func (e *Engine) stageSize(name string) (objects int, bytes int64, err error) {
	st, err := e.stagingOf(name)
	if err != nil {
		return 0, 0, err
	}
	for _, sub := range []string{stagingBlobs, stagingObjects} {
		ents, err := os.ReadDir(filepath.Join(st.dir, sub))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, 0, err
		}
		for _, ent := range ents {
			fi, err := ent.Info()
			if err != nil {
				continue
			}
			objects++
			bytes += fi.Size()
		}
	}
	return objects, bytes, nil
}
