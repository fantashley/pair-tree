package store

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
)

// A framed log is an append-only JSON Lines file written in batches. Every
// record line is a JSON object with a string "batch" field naming its
// batch, and each batch is closed by a line
//
//	{"kind":"batch_end","batch":"b_…","count":N,"start":OFFSET}
//
// where N is the number of record lines in the batch and OFFSET is the byte
// offset of its first line. A batch is appended
// with one write and fsynced. Readers apply only complete batches, and a
// writer truncates a torn tail before it appends.
//
// A crash can tear only the batch being appended, because every earlier
// batch was fsynced before it and a writer truncates a torn tail before
// appending. So the log is read as: complete batches, then at most one torn
// append. Damage anywhere else is reported as ErrLogCorrupt, and nothing
// is truncated.

// KindBatchEnd is the kind of the line that closes a batch.
const KindBatchEnd = "batch_end"

// ErrLogCorrupt is returned when a log is damaged in a way a crash during
// an append can't explain.
var ErrLogCorrupt = errors.New("log corrupt")

// ErrLockNotHeld is returned when a log is appended to without its lock.
var ErrLockNotHeld = errors.New("lock not held")

// Log is a framed log file in a store and the lock that guards appends to
// it.
type Log struct {
	s    *Store
	path string
	lock LockKey
}

func (s *Store) openLog(dir, name string, lock LockKey) (*Log, error) {
	if err := CheckID(name); err != nil {
		return nil, fmt.Errorf("log name: %w", err)
	}
	return &Log{s: s, path: filepath.Join(dir, name), lock: lock}, nil
}

// WorktreeLog returns the log named name (e.g. edits.jsonl) in a worktree's
// folder, guarded by the worktree's lock.
func (s *Store) WorktreeLog(id, name string) (*Log, error) {
	dir, err := s.WorktreeDir(id)
	if err != nil {
		return nil, err
	}
	return s.openLog(dir, name, WorktreeLock(id))
}

// ThreadLog returns the log named name (e.g. events.jsonl) in a thread's
// folder, guarded by the thread's lock.
func (s *Store) ThreadLog(id, name string) (*Log, error) {
	dir, err := s.ThreadDir(id)
	if err != nil {
		return nil, err
	}
	return s.openLog(dir, name, ThreadLock(id))
}

// ProjectLog returns the log named name in a project's folder, guarded by
// the project's lock.
func (s *Store) ProjectLog(id, name string) (*Log, error) {
	dir, err := s.ProjectDir(id)
	if err != nil {
		return nil, err
	}
	return s.openLog(dir, name, ProjectLock(id))
}

// Path returns the log's file path.
func (l *Log) Path() string { return l.path }

// Lock returns the key of the lock that guards appends.
func (l *Log) Lock() LockKey { return l.lock }

// Batch is one complete batch read from a log.
type Batch struct {
	ID string
	// Records are the batch's record lines, without the closing line. Each
	// is a JSON object that includes the "batch" field.
	Records []json.RawMessage
	// Start and End are the byte offsets of the batch in the file.
	Start, End int64
}

// lineHead is the part of a log line that framing looks at.
type lineHead struct {
	Kind  string
	Batch string
	Count int   // closing lines only
	Start int64 // closing lines only: the offset of the batch's first line
}

// parseLine decodes a log line (without its newline) for framing. ok is
// false for a line that isn't a JSON object with a non-empty string batch
// id, or a closing line without non-negative integer count and start. A
// record's other fields, "kind", "count" and "start" included, may hold any
// JSON value.
func parseLine(line []byte) (h lineHead, ok bool) {
	if len(line) == 0 || line[0] != '{' {
		return h, false
	}
	var raw struct {
		Kind  json.RawMessage `json:"kind"`
		Batch json.RawMessage `json:"batch"`
		Count json.RawMessage `json:"count"`
		Start json.RawMessage `json:"start"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return h, false
	}
	if !isJSONString(raw.Batch) {
		return h, false
	}
	if err := json.Unmarshal(raw.Batch, &h.Batch); err != nil || h.Batch == "" {
		return h, false
	}
	if isJSONString(raw.Kind) {
		if err := json.Unmarshal(raw.Kind, &h.Kind); err != nil {
			return h, false
		}
	}
	if h.Kind == KindBatchEnd {
		var count, start *int64
		if json.Unmarshal(raw.Count, &count) != nil || count == nil || *count < 0 || *count > math.MaxInt32 {
			return h, false
		}
		if json.Unmarshal(raw.Start, &start) != nil || start == nil || *start < 0 {
			return h, false
		}
		h.Count, h.Start = int(*count), *start
	}
	return h, true
}

func isJSONString(raw json.RawMessage) bool { return len(raw) > 0 && raw[0] == '"' }

func isEnd(h lineHead) bool { return h.Kind == KindBatchEnd }

// tailLine is a whole line found by the tail scan.
type tailLine struct {
	start, end int64 // end is after the newline
	head       lineHead
	ok         bool
}

func (t tailLine) isEnd() bool { return t.ok && isEnd(t.head) }

// tail is the end of a log, split into whole lines.
type tail struct {
	lines   []tailLine
	atStart bool  // lines[0] starts the file
	size    int64 // the file's size
}

// errNeedMore says the scan needs lines from before the window.
var errNeedMore = errors.New("need more")

// errBadBody says a batch's own lines don't match its closing line.
var errBadBody = errors.New("bad body")

// lineAt returns the index of the line that starts at off, or -1 if no
// line starts there. It returns errNeedMore if off is before the window.
func (t *tail) lineAt(off int64) (int, error) {
	if len(t.lines) == 0 || off < t.lines[0].start {
		if t.atStart {
			return -1, nil
		}
		return -1, errNeedMore
	}
	i, found := slices.BinarySearchFunc(t.lines, off, func(l tailLine, off int64) int {
		return cmp.Compare(l.start, off)
	})
	if !found {
		return -1, nil
	}
	return i, nil
}

// checkBatch checks the batch closed by lines[i]: its count record lines of
// the batch fill the bytes from its start offset to its closing line, and
// the line before them closes a batch (or the batch starts the file).
// It returns errBadBody, errNeedMore or a corruption error.
func (t *tail) checkBatch(i int) error {
	end := t.lines[i]
	first, err := t.lineAt(end.head.Start)
	if err != nil {
		return err
	}
	if first < 0 || first > i || i-first != end.head.Count {
		return errBadBody
	}
	for _, r := range t.lines[first:i] {
		if !r.ok || isEnd(r.head) || r.head.Batch != end.head.Batch {
			return errBadBody
		}
	}
	return t.checkBoundary(end.head.Start)
}

// checkBoundary checks that the bytes before off end with a closing line,
// or that off starts the file.
func (t *tail) checkBoundary(off int64) error {
	if off == 0 {
		return nil
	}
	first, err := t.lineAt(off)
	if err != nil {
		return err
	}
	if first == 0 && !t.atStart {
		return errNeedMore
	}
	if first <= 0 || !t.lines[first-1].isEnd() {
		return fmt.Errorf("the batch at offset %d doesn't follow a closing line", off)
	}
	return nil
}

// lastEnd returns the index of the last closing line, or -1.
func (t *tail) lastEnd() int {
	for i := len(t.lines) - 1; i >= 0; i-- {
		if t.lines[i].isEnd() {
			return i
		}
	}
	return -1
}

// scan finds the end of the last complete batch. See validEnd.
func (t *tail) scan() (int64, error) {
	li := t.lastEnd()
	if li < 0 {
		if t.atStart {
			return 0, nil // no batch was ever completed
		}
		return 0, errNeedMore
	}
	last := t.lines[li]
	err := t.checkBatch(li)
	if err == nil {
		return last.end, nil
	}
	if !errors.Is(err, errBadBody) {
		return 0, err
	}
	// The last closing line ends a torn append, which must be the last
	// thing in the file and can only have damaged bytes from its own start.
	// The bytes before that start were fsynced earlier, so they must end
	// with a whole batch.
	if last.end != t.size {
		return 0, fmt.Errorf("the batch ending at offset %d is damaged and isn't the last", last.end)
	}
	from := last.head.Start
	first, err := t.lineAt(from)
	if err != nil {
		return 0, err
	}
	if first < 0 || first > li {
		return 0, fmt.Errorf("the damaged batch ending at offset %d claims a start that isn't a line before it", last.end)
	}
	// One append writes one batch, so the torn region can't hold another
	// batch's lines: if it does, the start is wrong and the region holds
	// committed batches.
	for _, r := range t.lines[first:li] {
		if r.ok && (isEnd(r.head) || r.head.Batch != last.head.Batch) {
			return 0, fmt.Errorf("the damaged batch ending at offset %d spans another batch's lines", last.end)
		}
	}
	if from == 0 {
		return 0, nil
	}
	if first == 0 && !t.atStart {
		return 0, errNeedMore
	}
	if first == 0 || !t.lines[first-1].isEnd() {
		return 0, fmt.Errorf("the damaged batch ending at offset %d doesn't follow a closing line", last.end)
	}
	if err := t.checkBatch(first - 1); err != nil {
		if errors.Is(err, errBadBody) {
			return 0, fmt.Errorf("the batches ending at offsets %d and %d are both damaged", from, last.end)
		}
		return 0, err
	}
	return from, nil
}

// validEnd returns the offset just past the last complete batch in f, whose
// size is size. Everything after it is a torn tail.
//
// It reads from the end of the file only. Each closing line records where
// its batch starts. The last closing line either ends a whole batch, which
// must follow another closing line (or start the file), or it ends the torn
// append: then nothing may follow it, and the bytes before the batch's
// start must end with a whole batch. Anything else is damage a crash can't
// explain: ErrLogCorrupt.
func validEnd(f *os.File, size int64) (int64, error) {
	if size == 0 {
		return 0, nil
	}
	window := int64(64 << 10)
	for {
		start := max(0, size-window)
		buf := make([]byte, size-start)
		if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
			return 0, err
		}
		// Split into whole lines. A window that doesn't start the file
		// begins mid-line, so its first piece is skipped.
		t := tail{atStart: start == 0, size: size}
		pos := 0
		if start > 0 {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				pos = len(buf)
			} else {
				pos = i + 1
			}
		}
		for pos < len(buf) {
			i := bytes.IndexByte(buf[pos:], '\n')
			if i < 0 {
				break // a partial last line
			}
			h, ok := parseLine(buf[pos : pos+i])
			t.lines = append(t.lines, tailLine{
				start: start + int64(pos),
				end:   start + int64(pos+i+1),
				head:  h,
				ok:    ok,
			})
			pos += i + 1
		}
		end, err := t.scan()
		if err == nil {
			return end, nil
		}
		if !errors.Is(err, errNeedMore) {
			return 0, fmt.Errorf("%w: %s: %v", ErrLogCorrupt, f.Name(), err)
		}
		if start == 0 {
			return 0, fmt.Errorf("%w: %s: scan ran past the start", ErrLogCorrupt, f.Name())
		}
		window *= 4
	}
}

// ReadBatches calls fn with each complete batch in the log, in order. A
// missing log has no batches. A torn tail is ignored; any other damage is
// reported as ErrLogCorrupt.
func (l *Log) ReadBatches(fn func(Batch) error) error {
	return l.ReadBatchesFrom(0, fn)
}

// ReadBatchesFrom calls fn with each complete batch that starts at or
// after offset from, which must be the start of a batch or the end of
// the log (an End a reader saved earlier), in order. An offset past the
// end of the log, or one that isn't where a batch starts, is reported as
// ErrLogCorrupt.
func (l *Log) ReadBatchesFrom(from int64, fn func(Batch) error) error {
	return l.readBatches(from, -1, nil, fn)
}

// ReadBatchesFromContext is ReadBatchesFrom for a reader with a
// deadline: it stops with ctx's error before reading the log's next
// line, so no batch is read, parsed or handed to fn once ctx is done,
// and a long batch is given up part-way.
func (l *Log) ReadBatchesFromContext(ctx context.Context, from int64, fn func(Batch) error) error {
	return l.readBatches(from, -1, ctx.Err, fn)
}

// ReadRange calls fn with each complete batch from offset from to offset
// to, in order: from must be where a batch starts (or to), and to where
// one ends, as a reader saw them earlier. A log that no longer reaches
// to, or whose batches don't end there, is reported as ErrLogCorrupt.
func (l *Log) ReadRange(from, to int64, fn func(Batch) error) error {
	if to < from {
		return fmt.Errorf("%w: %s: range %d to %d", ErrLogCorrupt, l.path, from, to)
	}
	return l.readBatches(from, to, nil, fn)
}

// readBatches reads the batches from offset from to offset to, or to the
// end of the log when to is negative. With check, it asks it before
// reading each line and stops with its error.
func (l *Log) readBatches(from, to int64, check func() error, fn func(Batch) error) error {
	if from < 0 {
		return fmt.Errorf("%w: %s: negative offset %d", ErrLogCorrupt, l.path, from)
	}
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if off := max(from, to); off > 0 {
				return fmt.Errorf("%w: %s is missing, but offset %d was asked for", ErrLogCorrupt, l.path, off)
			}
			return nil
		}
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	// A range is read as it is: what follows it (an append under way)
	// isn't looked at.
	end := to
	if to < 0 {
		if end, err = validEnd(f, st.Size()); err != nil {
			return err
		}
	} else if to > st.Size() {
		return fmt.Errorf("%w: %s ends at %d, before offset %d", ErrLogCorrupt, l.path, st.Size(), to)
	}
	if from > end {
		return fmt.Errorf("%w: %s ends at %d, before offset %d", ErrLogCorrupt, l.path, end, from)
	}
	if from > 0 {
		// The line before from must end there.
		var b [1]byte
		if _, err := f.ReadAt(b[:], from-1); err != nil || b[0] != '\n' {
			return fmt.Errorf("%w: %s: offset %d is not at a line's start", ErrLogCorrupt, l.path, from)
		}
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, end-from), 64<<10)
	var cur Batch
	off := from
	for off < end {
		if check != nil {
			if err := check(); err != nil {
				return err
			}
		}
		line, err := r.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("%w: %s at offset %d: %v", ErrLogCorrupt, l.path, off, err)
		}
		body := line[:len(line)-1]
		h, ok := parseLine(body)
		if !ok {
			return fmt.Errorf("%w: %s at offset %d: bad line", ErrLogCorrupt, l.path, off)
		}
		switch {
		case !isEnd(h):
			if cur.ID == "" {
				cur = Batch{ID: h.Batch, Start: off}
			} else if h.Batch != cur.ID {
				return fmt.Errorf("%w: %s at offset %d: batch %s is not closed", ErrLogCorrupt, l.path, off, cur.ID)
			}
			cur.Records = append(cur.Records, json.RawMessage(bytes.Clone(body)))
		default:
			if cur.ID == "" {
				cur = Batch{ID: h.Batch, Start: off}
			}
			if h.Batch != cur.ID || h.Count != len(cur.Records) || h.Start != cur.Start {
				return fmt.Errorf("%w: %s at offset %d: batch end doesn't match", ErrLogCorrupt, l.path, off)
			}
			cur.End = off + int64(len(line))
			if err := fn(cur); err != nil {
				return err
			}
			cur = Batch{}
		}
		off += int64(len(line))
	}
	if cur.ID != "" {
		return fmt.Errorf("%w: %s: no batch ends at offset %d", ErrLogCorrupt, l.path, end)
	}
	return nil
}

// End returns the byte offset just past the log's last complete batch,
// reading only the end of the file: a cache that records the End it
// reflects is current while End returns the same offset. A missing log
// ends at 0. Damage a torn append can't explain is ErrLogCorrupt.
func (l *Log) End() (int64, error) {
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return validEnd(f, st.Size())
}

// ReadAll returns every complete batch in the log.
func (l *Log) ReadAll() ([]Batch, error) {
	var out []Batch
	err := l.ReadBatches(func(b Batch) error {
		out = append(out, b)
		return nil
	})
	return out, err
}

// EncodeRecord marshals v as a record line of batch: a JSON object with a
// "batch" field. v must marshal to a JSON object whose "kind", if it is a
// string, isn't "batch_end", and whose "batch", if present, is the string
// batch. The line is checked to read back as a record of batch.
func EncodeRecord(batch string, v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("log record is not a JSON object: %s", data)
	}
	if k, ok := fields["kind"]; ok {
		var kind string
		if json.Unmarshal(k, &kind) == nil && kind == KindBatchEnd {
			return nil, fmt.Errorf("log record may not have kind %q", KindBatchEnd)
		}
	}
	out := data
	if b, ok := fields["batch"]; ok {
		var named string
		if len(b) == 0 || b[0] != '"' || json.Unmarshal(b, &named) != nil || named != batch {
			return nil, fmt.Errorf("log record has batch %s, not %q", b, batch)
		}
	} else {
		idJSON, err := json.Marshal(batch)
		if err != nil {
			return nil, err
		}
		out = make([]byte, 0, len(data)+len(idJSON)+10)
		out = append(out, `{"batch":`...)
		out = append(out, idJSON...)
		if len(fields) > 0 {
			out = append(out, ',')
			out = append(out, data[1:]...)
		} else {
			out = append(out, '}')
		}
	}
	// Check the line the way a reader will see it.
	h, ok := parseLine(out)
	if !ok || h.Batch != batch || isEnd(h) || bytes.IndexByte(out, '\n') >= 0 {
		return nil, fmt.Errorf("log record wouldn't read back as part of batch %q: %s", batch, out)
	}
	return out, nil
}

// Append writes records as one batch named batch and fsyncs the log. The
// caller must hold the log's lock, taken in the same store, in held. Each
// record is encoded with EncodeRecord; if any is refused, the log is not
// touched. An empty batch (only its closing line) is allowed.
//
// Before appending, Append truncates a torn tail, so a torn write never
// merges into this batch. If the log is damaged in a way a crash can't
// explain, it returns ErrLogCorrupt and changes nothing.
func (l *Log) Append(held *Locks, batch string, records []any) (Batch, error) {
	if err := l.s.writable(); err != nil {
		return Batch{}, err
	}
	if !held.HoldsIn(l.s, l.lock) {
		return Batch{}, fmt.Errorf("appending to %s: %w: %s", l.path, ErrLockNotHeld, l.lock)
	}
	if batch == "" {
		return Batch{}, errors.New("appending a batch without an id")
	}
	var buf bytes.Buffer
	raws := make([]json.RawMessage, 0, len(records))
	for _, r := range records {
		line, err := EncodeRecord(batch, r)
		if err != nil {
			return Batch{}, fmt.Errorf("appending to %s: %w", l.path, err)
		}
		raws = append(raws, line)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if _, err := closingLine(batch, len(records), 0); err != nil {
		return Batch{}, fmt.Errorf("appending to %s: %w", l.path, err)
	}

	dir := filepath.Dir(l.path)
	if err := l.s.ensureDir(dir); err != nil {
		return Batch{}, err
	}
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return Batch{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Batch{}, err
	}
	start, err := validEnd(f, st.Size())
	if err != nil {
		return Batch{}, err
	}
	endLine, err := closingLine(batch, len(records), start)
	if err != nil {
		return Batch{}, err
	}
	buf.Write(endLine)
	buf.WriteByte('\n')
	if start < st.Size() {
		if err := f.Truncate(start); err != nil {
			return Batch{}, fmt.Errorf("truncating the torn tail of %s: %w", l.path, err)
		}
	}
	if _, err := f.WriteAt(buf.Bytes(), start); err != nil {
		return Batch{}, fmt.Errorf("appending to %s: %w", l.path, err)
	}
	if err := f.Sync(); err != nil {
		return Batch{}, fmt.Errorf("syncing %s: %w", l.path, err)
	}
	// Make the file's entry durable. It may have been created by this
	// call, or by an earlier one, in any process, interrupted before it
	// synced the folder.
	if err := SyncDir(dir); err != nil {
		return Batch{}, err
	}
	return Batch{ID: batch, Records: raws, Start: start, End: start + int64(buf.Len())}, nil
}

// closingLine encodes the line that closes a batch of count records
// starting at offset start, and checks that it reads back.
func closingLine(batch string, count int, start int64) ([]byte, error) {
	line, err := json.Marshal(struct {
		Kind  string `json:"kind"`
		Batch string `json:"batch"`
		Count int    `json:"count"`
		Start int64  `json:"start"`
	}{KindBatchEnd, batch, count, start})
	if err != nil {
		return nil, err
	}
	if h, ok := parseLine(line); !ok || !isEnd(h) || h.Batch != batch || h.Count != count || h.Start != start {
		return nil, fmt.Errorf("bad batch id %q", batch)
	}
	return line, nil
}

// HasBatch reports whether the log holds a complete batch named batch.
func (l *Log) HasBatch(batch string) (bool, error) {
	found := false
	err := l.ReadBatches(func(b Batch) error {
		if b.ID == batch {
			found = true
			return errStop
		}
		return nil
	})
	if errors.Is(err, errStop) {
		err = nil
	}
	return found, err
}

var errStop = errors.New("stop")

// Sync makes what the log holds durable: it fsyncs the file and its
// folder. A reader that finds a batch another process appended may see
// it before that process fsynced it (if it died first); recovery calls
// Sync, holding the log's lock, before acting on what it found.
func (l *Log) Sync(held *Locks) error {
	if err := l.s.writable(); err != nil {
		return err
	}
	if !held.HoldsIn(l.s, l.lock) {
		return fmt.Errorf("syncing %s: %w: %s", l.path, ErrLockNotHeld, l.lock)
	}
	f, err := os.OpenFile(l.path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return SyncDir(filepath.Dir(l.path))
}

// Last returns the log's last complete batch, reading only the end of the
// file, or nil if the log has none (or doesn't exist). A writer holding
// the log's lock uses it to number the next record without reading the
// whole log. Damage a torn append can't explain is ErrLogCorrupt.
func (l *Log) Last() (*Batch, error) {
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	end, err := validEnd(f, st.Size())
	if err != nil || end == 0 {
		return nil, err
	}
	// The closing line ends at end; find where it starts.
	window := int64(4 << 10)
	var closing []byte
	for {
		from := max(0, end-window)
		buf := make([]byte, end-from)
		if _, err := f.ReadAt(buf, from); err != nil && err != io.EOF {
			return nil, err
		}
		if i := bytes.LastIndexByte(buf[:len(buf)-1], '\n'); i >= 0 {
			closing = buf[i+1 : len(buf)-1]
			break
		}
		if from == 0 {
			closing = buf[:len(buf)-1]
			break
		}
		window *= 4
	}
	h, ok := parseLine(closing)
	if !ok || !isEnd(h) || h.Start > end-int64(len(closing))-1 {
		return nil, fmt.Errorf("%w: %s: the last batch has no closing line", ErrLogCorrupt, l.path)
	}
	body := make([]byte, end-h.Start-int64(len(closing))-1)
	if _, err := f.ReadAt(body, h.Start); err != nil && err != io.EOF {
		return nil, err
	}
	b := Batch{ID: h.Batch, Start: h.Start, End: end}
	for len(body) > 0 {
		i := bytes.IndexByte(body, '\n')
		if i < 0 {
			return nil, fmt.Errorf("%w: %s: the last batch is cut short", ErrLogCorrupt, l.path)
		}
		b.Records = append(b.Records, json.RawMessage(bytes.Clone(body[:i])))
		body = body[i+1:]
	}
	if len(b.Records) != h.Count {
		return nil, fmt.Errorf("%w: %s: the last batch has %d records, not %d", ErrLogCorrupt, l.path, len(b.Records), h.Count)
	}
	return &b, nil
}

// TailID looks for the log's last batch in at most its last window
// bytes, without validating anything before it: the ID on the last
// closing line there. found is false when the window holds no closing
// line (a batch larger than the window, or a torn append that is); a
// log with no bytes, or none at all, is found with no ID. It is what a
// poll for new batches costs, whatever the log holds: readers of
// records use Last and End, which check what they return.
func (l *Log) TailID(window int64) (id string, found bool, err error) {
	f, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", true, nil
		}
		return "", false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	size := st.Size()
	if size == 0 {
		return "", true, nil
	}
	from := max(0, size-window)
	buf := make([]byte, size-from)
	if _, err := io.ReadFull(io.NewSectionReader(f, from, size-from), buf); err != nil {
		return "", false, err
	}
	// Whole lines only, from the last: what follows the last newline is
	// a torn append, and a window that doesn't start the file starts
	// inside a line.
	end := bytes.LastIndexByte(buf, '\n')
	marker := []byte(`"` + KindBatchEnd + `"`)
	for end > 0 {
		start := bytes.LastIndexByte(buf[:end], '\n') + 1
		if start == 0 && from > 0 {
			break
		}
		if line := buf[start:end]; bytes.Contains(line, marker) {
			if h, ok := parseLine(line); ok && isEnd(h) {
				return h.Batch, true, nil
			}
		}
		end = start - 1
	}
	return "", false, nil
}

// Truncate cuts the log back to end, the offset just past one of its
// complete batches (0 removes every batch), and fsyncs it. The caller
// must hold the log's lock in held. Whatever followed end, complete
// batches or a torn append, is gone. An end that isn't a batch boundary
// is refused, changing nothing. A missing log can only be cut to 0.
func (l *Log) Truncate(held *Locks, end int64) error {
	if err := l.s.writable(); err != nil {
		return err
	}
	if !held.HoldsIn(l.s, l.lock) {
		return fmt.Errorf("truncating %s: %w: %s", l.path, ErrLockNotHeld, l.lock)
	}
	if end != 0 {
		found := false
		err := l.ReadBatches(func(b Batch) error {
			if b.End == end {
				found = true
				return errStop
			}
			return nil
		})
		if errors.Is(err, errStop) {
			err = nil
		}
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("truncating %s: %d is not the end of a batch", l.path, end)
		}
	}
	f, err := os.OpenFile(l.path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) && end == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(end); err != nil {
		return fmt.Errorf("truncating %s: %w", l.path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing %s: %w", l.path, err)
	}
	return nil
}
