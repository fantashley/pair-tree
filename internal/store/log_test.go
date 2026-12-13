package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type rec struct {
	Seq  int    `json:"seq"`
	Body string `json:"body,omitempty"`
}

func newLog(t *testing.T) (*Store, *Log, *Locks) {
	t.Helper()
	s := newStore(t)
	l, err := s.WorktreeLog("wt_a", "edits.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	held, err := s.Lock(context.Background(), l.Lock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Release() })
	return s, l, held
}

func appendN(t *testing.T, l *Log, held *Locks, id string, n int, body string) Batch {
	t.Helper()
	var recs []any
	for i := range n {
		recs = append(recs, rec{Seq: i + 1, Body: body})
	}
	b, err := l.Append(held, id, recs)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func batchIDs(t *testing.T, l *Log) []string {
	t.Helper()
	bs, err := l.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range bs {
		ids = append(ids, b.ID)
	}
	return ids
}

func TestLogAppendRead(t *testing.T) {
	_, l, held := newLog(t)

	if bs, err := l.ReadAll(); err != nil || len(bs) != 0 {
		t.Fatalf("missing log: %v, %v", bs, err)
	}
	b1 := appendN(t, l, held, "b_1", 2, "x")
	b2 := appendN(t, l, held, "b_2", 0, "")
	b3 := appendN(t, l, held, "b_3", 1, "y")
	if b1.Start != 0 || b2.Start != b1.End || b3.Start != b2.End {
		t.Errorf("offsets: %+v %+v %+v", b1, b2, b3)
	}

	bs, err := l.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 3 {
		t.Fatalf("got %d batches", len(bs))
	}
	if len(bs[0].Records) != 2 || len(bs[1].Records) != 0 || len(bs[2].Records) != 1 {
		t.Fatalf("record counts: %d %d %d", len(bs[0].Records), len(bs[1].Records), len(bs[2].Records))
	}
	var r struct {
		Batch string `json:"batch"`
		Seq   int    `json:"seq"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal(bs[0].Records[1], &r); err != nil {
		t.Fatal(err)
	}
	if r.Batch != "b_1" || r.Seq != 2 || r.Body != "x" {
		t.Errorf("record: %+v", r)
	}
	if bs[2].Start != b3.Start || bs[2].End != b3.End {
		t.Errorf("read offsets %d-%d, appended %d-%d", bs[2].Start, bs[2].End, b3.Start, b3.End)
	}

	data, _ := os.ReadFile(l.Path())
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if lines[2] != `{"kind":"batch_end","batch":"b_1","count":2,"start":0}` {
		t.Errorf("batch end line: %s", lines[2])
	}
	if lines[3] != fmt.Sprintf(`{"kind":"batch_end","batch":"b_2","count":0,"start":%d}`, b2.Start) {
		t.Errorf("empty batch: %s", lines[3])
	}

	ok, err := l.HasBatch("b_2")
	if err != nil || !ok {
		t.Errorf("HasBatch(b_2) = %v, %v", ok, err)
	}
	if ok, _ := l.HasBatch("b_9"); ok {
		t.Error("HasBatch(b_9) = true")
	}
}

func TestLogAppendNeedsLock(t *testing.T) {
	s, l, _ := newLog(t)
	// The same lock key taken in another store doesn't count.
	s2 := newStore(t)
	foreign, err := s2.Lock(context.Background(), l.Lock())
	if err != nil {
		t.Fatal(err)
	}
	defer foreign.Release()
	if _, err := l.Append(foreign, "b_1", nil); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("another store's lock: %v", err)
	}
	if _, err := l.Append(nil, "b_1", nil); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("nil locks: %v", err)
	}
	other, err := s.Lock(context.Background(), WorktreeLock("wt_b"), ThreadLock("wt_a"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Release()
	if _, err := l.Append(other, "b_1", nil); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("wrong locks: %v", err)
	}
}

func TestEncodeRecord(t *testing.T) {
	cases := []struct {
		v       any
		want    string
		wantErr bool
	}{
		{map[string]int{}, `{"batch":"b_1"}`, false},
		{rec{Seq: 3}, `{"batch":"b_1","seq":3}`, false},
		{map[string]string{"batch": "b_1", "op": "write"}, `{"batch":"b_1","op":"write"}`, false},
		{map[string]string{"batch": "b_2"}, "", true},
		{map[string]string{"kind": "batch_end"}, "", true},
		{[]int{1}, "", true},
		{"str", "", true},
		{nil, "", true},
	}
	for _, c := range cases {
		got, err := EncodeRecord("b_1", c.v)
		if c.wantErr {
			if err == nil {
				t.Errorf("EncodeRecord(%v) = %s, want an error", c.v, got)
			}
			continue
		}
		if err != nil || string(got) != c.want {
			t.Errorf("EncodeRecord(%v) = %s, %v; want %s", c.v, got, err, c.want)
		}
	}
}

// TestLogTornAtEveryOffset cuts a log at every byte offset and checks that
// readers see exactly the batches that are whole before the cut, and that an
// append after the cut lands right after them.
func TestLogTornAtEveryOffset(t *testing.T) {
	_, l, held := newLog(t)
	var ends []int64
	for i := range 5 {
		b := appendN(t, l, held, fmt.Sprintf("b_%d", i), i%3, strings.Repeat("z", i*7))
		ends = append(ends, b.End)
	}
	full, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut <= len(full); cut++ {
		if err := os.WriteFile(l.Path(), full[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		whole := 0
		for _, e := range ends {
			if e <= int64(cut) {
				whole++
			}
		}
		got := batchIDs(t, l)
		if len(got) != whole {
			t.Fatalf("cut at %d: read %d batches, want %d", cut, len(got), whole)
		}
		b := appendN(t, l, held, "b_new", 1, "new")
		wantStart := int64(0)
		if whole > 0 {
			wantStart = ends[whole-1]
		}
		if b.Start != wantStart {
			t.Fatalf("cut at %d: appended at %d, want %d", cut, b.Start, wantStart)
		}
		got = batchIDs(t, l)
		if len(got) != whole+1 || got[whole] != "b_new" {
			t.Fatalf("cut at %d: after append read %v", cut, got)
		}
	}
}

func TestLogTornTails(t *testing.T) {
	// Offsets in these tails are relative to the end of the two batches.
	tails := map[string]func(base int) string{
		"records without an end": func(int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + `{"batch":"b_t","seq":2}` + "\n"
		},
		"end with a long count": func(base int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":2,"start":%d}`, base) + "\n"
		},
		"end with a short count": func(base int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + `{"batch":"b_t","seq":2}` + "\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":1,"start":%d}`, base) + "\n"
		},
		"zeros before the end": func(base int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + strings.Repeat("\x00", 40) + "\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":2,"start":%d}`, base) + "\n"
		},
		"zeros":               func(int) string { return strings.Repeat("\x00", 4096) },
		"zeros with newlines": func(int) string { return strings.Repeat("\x00\x00\n", 100) },
		"an end without a start": func(int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + `{"kind":"batch_end","batch":"b_t","count":1}` + "\n"
		},
		"a null count": func(base int) string {
			return fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":null,"start":%d}`, base) + "\n"
		},
		"a string count": func(base int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":"1","start":%d}`, base) + "\n"
		},
		"end without a newline": func(base int) string {
			return `{"batch":"b_t","seq":1}` + "\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":1,"start":%d}`, base)
		},
	}
	for name, tail := range tails {
		t.Run(name, func(t *testing.T) {
			_, l, held := newLog(t)
			appendN(t, l, held, "b_1", 2, "a")
			b2 := appendN(t, l, held, "b_2", 1, "b")
			f, _ := os.OpenFile(l.Path(), os.O_APPEND|os.O_WRONLY, 0)
			f.WriteString(tail(int(b2.End)))
			f.Close()

			if got := batchIDs(t, l); len(got) != 2 {
				t.Fatalf("read %v", got)
			}
			b3 := appendN(t, l, held, "b_3", 1, "c")
			if b3.Start != b2.End {
				t.Errorf("appended at %d, want %d", b3.Start, b2.End)
			}
			if got := batchIDs(t, l); strings.Join(got, ",") != "b_1,b_2,b_3" {
				t.Errorf("after append: %v", got)
			}
		})
	}
}

// TestLogCorrupt damages the log in ways a torn append can't explain:
// readers report ErrLogCorrupt and Append refuses without touching the file.
func TestLogCorrupt(t *testing.T) {
	damage := map[string]func(string) string{
		// The closing line of a middle batch, with a whole batch after it.
		"middle closing line": func(d string) string {
			return strings.Replace(d, `{"kind":"batch_end","batch":"b_2"`, `{"kind":"batch_end","batch":"`+"\x00\x00\x00"+`"`, 1)
		},
		// A middle batch's closing line is missing.
		"missing closing line": func(d string) string {
			i := strings.Index(d, `{"kind":"batch_end","batch":"b_2"`)
			j := i + strings.IndexByte(d[i:], '\n') + 1
			return d[:i] + d[j:]
		},
		// The newline after a middle batch's closing line is damaged, so it
		// runs into the next batch's record.
		"newline after a closing line": func(d string) string {
			i := strings.Index(d, `{"kind":"batch_end","batch":"b_2"`)
			j := i + strings.IndexByte(d[i:], '\n')
			return d[:j] + " " + d[j+1:]
		},
		// The last whole batch is damaged, and a torn append follows it.
		"two torn batches": func(d string) string {
			return strings.Replace(d, `{"batch":"b_3","seq":1,"body":"c"}`, `{"batch":"b_3","seq":1,"body":"c`+"\x00", 1) +
				`{"batch":"b_t","seq":1}` + "\n" + "\x00\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":2,"start":%d}`, len(d)) + "\n"
		},
		// The last batch is damaged and something follows its closing line,
		// so it can't be a torn append.
		"damaged batch with bytes after it": func(d string) string {
			return strings.Replace(d, `{"batch":"b_3","seq":1,"body":"c"}`, `{"batch":"b_3","seq":1,"body":"c`+"\x00", 1) + `{"batch":"b_t"`
		},
		// A record of one batch closed by another batch's closing line: one
		// append writes one batch.
		"end of another batch": func(d string) string {
			return d + `{"batch":"b_t","seq":1}` + "\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_u","count":1,"start":%d}`, len(d)) + "\n"
		},
		// A torn append's closing line says it starts at the beginning of
		// the file, before committed batches.
		"torn append claiming to start the file": func(d string) string {
			return d + "\x00\n" + `{"kind":"batch_end","batch":"b_t","count":1,"start":0}` + "\n"
		},
		// ... or at an earlier batch boundary.
		"torn append claiming an earlier start": func(d string) string {
			i := strings.Index(d, `{"batch":"b_2"`)
			return d + "\x00\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":1,"start":%d}`, i) + "\n"
		},
		// A torn append's closing line says it starts in the middle of a
		// committed batch.
		"torn append starting inside a batch": func(d string) string {
			return d + "\x00\n" + fmt.Sprintf(`{"kind":"batch_end","batch":"b_t","count":1,"start":%d}`, len(d)-5) + "\n"
		},
	}
	for name, f := range damage {
		t.Run(name, func(t *testing.T) {
			_, l, held := newLog(t)
			appendN(t, l, held, "b_1", 2, "aaaa")
			appendN(t, l, held, "b_2", 1, "b")
			appendN(t, l, held, "b_3", 1, "c")
			data, _ := os.ReadFile(l.Path())
			damaged := f(string(data))
			if damaged == string(data) {
				t.Fatal("damage didn't apply")
			}
			os.WriteFile(l.Path(), []byte(damaged), 0o644)
			if _, err := l.ReadAll(); !errors.Is(err, ErrLogCorrupt) {
				t.Errorf("ReadAll = %v, want ErrLogCorrupt", err)
			}
			if _, err := l.Append(held, "b_4", []any{rec{Seq: 1}}); !errors.Is(err, ErrLogCorrupt) {
				t.Errorf("Append = %v, want ErrLogCorrupt", err)
			}
			if after, _ := os.ReadFile(l.Path()); string(after) != damaged {
				t.Error("Append changed a corrupt log")
			}
		})
	}
}

// TestLogCorruptMiddleAppend damages a record far from the end. Append
// reads only the tail, so it doesn't see the damage, but it must not erase
// anything; readers still report it.
func TestLogCorruptMiddleAppend(t *testing.T) {
	_, l, held := newLog(t)
	appendN(t, l, held, "b_1", 2, "aaaa")
	appendN(t, l, held, "b_2", 1, "b")
	data, _ := os.ReadFile(l.Path())
	damaged := strings.Replace(string(data), `"body":"aaaa"`, `"body":"`+"\x00\x00\x00\x00"+`"`, 1)
	os.WriteFile(l.Path(), []byte(damaged), 0o644)
	if _, err := l.ReadAll(); !errors.Is(err, ErrLogCorrupt) {
		t.Errorf("ReadAll = %v, want ErrLogCorrupt", err)
	}
	if _, err := l.Append(held, "b_3", []any{rec{Seq: 1}}); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(l.Path()); !strings.HasPrefix(string(after), damaged) {
		t.Error("Append erased part of the log")
	}
	if _, err := l.ReadAll(); !errors.Is(err, ErrLogCorrupt) {
		t.Errorf("ReadAll after append = %v, want ErrLogCorrupt", err)
	}
}

// TestLogRecordsRoundTrip checks that any record Append accepts reads back,
// and that a refused record leaves the log alone.
func TestLogRecordsRoundTrip(t *testing.T) {
	_, l, held := newLog(t)
	ok := []any{
		map[string]any{"count": "x"},
		map[string]any{"count": -1, "kind": "write"},
		map[string]any{"kind": 5},
		map[string]any{"kind": nil, "batch": "b_1"},
		json.RawMessage(`{"nested":{"kind":"batch_end","batch":"b_x","count":0}}`),
	}
	if _, err := l.Append(held, "b_1", ok); err != nil {
		t.Fatal(err)
	}
	bs, err := l.ReadAll()
	if err != nil || len(bs) != 1 || len(bs[0].Records) != len(ok) {
		t.Fatalf("read %v, %v", bs, err)
	}
	before, _ := os.ReadFile(l.Path())
	bad := [][]any{
		{map[string]any{"batch": nil}},
		{map[string]any{"batch": 7}},
		{map[string]any{"batch": "b_other"}},
		{rec{Seq: 1}, map[string]any{"kind": "batch_end", "count": 0}},
		{json.RawMessage(`{"batch":"b_2","batch":null}`)},
	}
	for _, recs := range bad {
		if _, err := l.Append(held, "b_2", recs); err == nil {
			t.Errorf("Append accepted %v", recs)
		}
	}
	if _, err := l.Append(held, "", nil); err == nil {
		t.Error("Append accepted an empty batch id")
	}
	if after, _ := os.ReadFile(l.Path()); string(after) != string(before) {
		t.Error("a refused append changed the log")
	}
	if got := batchIDs(t, l); len(got) != 1 {
		t.Errorf("read %v", got)
	}
}

// TestLogLargeBatches checks the tail scan when batches and torn tails are
// larger than its first window.
func TestLogLargeBatches(t *testing.T) {
	_, l, held := newLog(t)
	big := strings.Repeat("x", 50<<10)
	appendN(t, l, held, "b_1", 3, big)
	appendN(t, l, held, "b_2", 4, big)
	f, _ := os.OpenFile(l.Path(), os.O_APPEND|os.O_WRONLY, 0)
	for i := range 6 {
		fmt.Fprintf(f, `{"batch":"b_t","seq":%d,"body":%q}`+"\n", i, big)
	}
	f.Close()
	if got := batchIDs(t, l); strings.Join(got, ",") != "b_1,b_2" {
		t.Fatalf("read %v", got)
	}
	appendN(t, l, held, "b_3", 1, "small")
	if got := batchIDs(t, l); strings.Join(got, ",") != "b_1,b_2,b_3" {
		t.Fatalf("after append: %v", got)
	}

	// Many small batches, more than one window's worth.
	_, l2, held2 := newLog(t)
	for i := range 800 {
		appendN(t, l2, held2, fmt.Sprintf("b_%d", i), i%4, "abcdefghij")
	}
	if st, _ := os.Stat(l2.Path()); st.Size() <= 64<<10 {
		t.Fatalf("log is %d bytes, not more than the first window", st.Size())
	}
	if got := batchIDs(t, l2); len(got) != 800 || got[799] != "b_799" {
		t.Fatalf("read %d batches", len(got))
	}
}

func TestLogConcurrentAppenders(t *testing.T) {
	s := newStore(t)
	l, _ := s.WorktreeLog("wt_a", "edits.jsonl")
	const writers, each = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := range writers {
		wg.Go(func() {
			for i := range each {
				err := func() error {
					held, err := s.Lock(context.Background(), l.Lock())
					if err != nil {
						return err
					}
					defer held.Release()
					recs := []any{rec{Seq: i, Body: fmt.Sprint(w)}, rec{Seq: i}}
					_, err = l.Append(held, fmt.Sprintf("b_%d_%d", w, i), recs)
					return err
				}()
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	bs, err := l.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != writers*each {
		t.Fatalf("got %d batches, want %d", len(bs), writers*each)
	}
	seen := map[string]bool{}
	for _, b := range bs {
		if len(b.Records) != 2 || seen[b.ID] {
			t.Fatalf("batch %s: %d records, seen %v", b.ID, len(b.Records), seen[b.ID])
		}
		seen[b.ID] = true
	}
}

func TestLogConstructors(t *testing.T) {
	s := newStore(t)
	tl, err := s.ThreadLog("thread_a", "events.jsonl")
	if err != nil || tl.Lock() != ThreadLock("thread_a") || tl.Path() != filepath.Join(s.Root(), "threads", "thread_a", "events.jsonl") {
		t.Errorf("ThreadLog: %+v, %v", tl, err)
	}
	pl, err := s.ProjectLog("proj_a", "commits.jsonl")
	if err != nil || pl.Lock() != ProjectLock("proj_a") {
		t.Errorf("ProjectLog: %+v, %v", pl, err)
	}
	if _, err := s.WorktreeLog("..", "edits.jsonl"); err == nil {
		t.Error("WorktreeLog accepted a bad id")
	}
	for _, name := range []string{"../wt_b/edits.jsonl", "..", "a/b", ""} {
		if _, err := s.WorktreeLog("wt_a", name); err == nil {
			t.Errorf("WorktreeLog accepted the name %q", name)
		}
	}
}

// TestLogRecreatedAfterRemove checks that a log removed and appended to
// again starts over.
func TestLogRecreatedAfterRemove(t *testing.T) {
	s, l, held := newLog(t)
	appendN(t, l, held, "b_1", 1, "a")
	if err := s.RemoveFile(l.Path()); err != nil {
		t.Fatal(err)
	}
	b := appendN(t, l, held, "b_2", 1, "b")
	if got := batchIDs(t, l); b.Start != 0 || strings.Join(got, ",") != "b_2" {
		t.Errorf("recreated log: start %d, batches %v", b.Start, got)
	}
}

func TestLogEnd(t *testing.T) {
	_, l, held := newLog(t)
	if end, err := l.End(); err != nil || end != 0 {
		t.Fatalf("missing log: %d, %v", end, err)
	}
	appendN(t, l, held, "b_1", 2, "x")
	b2 := appendN(t, l, held, "b_2", 1, "y")
	if end, err := l.End(); err != nil || end != b2.End {
		t.Fatalf("End = %d, %v; want %d", end, err, b2.End)
	}
	// A torn tail doesn't move the end.
	f, err := os.OpenFile(l.Path(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"batch":"b_3","seq":1}` + "\n" + `{"kind":"batch_e`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if end, err := l.End(); err != nil || end != b2.End {
		t.Fatalf("torn tail: End = %d, %v; want %d", end, err, b2.End)
	}
	// Damage before the last batch is reported.
	data, err := os.ReadFile(l.Path())
	if err != nil {
		t.Fatal(err)
	}
	data[b2.Start-2] = 'x'
	if err := os.WriteFile(l.Path(), data[:b2.End], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := l.End(); !errors.Is(err, ErrLogCorrupt) {
		t.Fatalf("damaged log: %v", err)
	}
}

// TestLogTailID: the last batch's ID from the log's end alone, within
// a window: found past a torn append, not found when the window holds
// no closing line.
func TestLogTailID(t *testing.T) {
	_, l, held := newLog(t)
	tail := func(window int64) string {
		t.Helper()
		id, found, err := l.TailID(window)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			return "?"
		}
		return id
	}
	if got := tail(1 << 10); got != "" {
		t.Fatalf("a missing log: %q", got)
	}
	appendN(t, l, held, "b_1", 2, "x")
	if got := tail(1 << 10); got != "b_1" {
		t.Fatalf("one batch: %q", got)
	}
	// A record that says "batch_end" in its text isn't a closing line.
	appendN(t, l, held, "b_2", 3, `the "batch_end" line `+strings.Repeat("y", 3000))
	if got := tail(64 << 10); got != "b_2" {
		t.Fatalf("two batches: %q", got)
	}
	// The closing line is the log's end: a small window finds it,
	// however large the batch.
	if got := tail(256); got != "b_2" {
		t.Fatalf("a window smaller than the batch: %q", got)
	}
	// A torn append after it: still the last complete batch, while the
	// window reaches its closing line.
	f, err := os.OpenFile(l.Path(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"batch":"b_3","seq":1,"text":"` + strings.Repeat("z", 1000)); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got := tail(64 << 10); got != "b_2" {
		t.Fatalf("a torn append: %q", got)
	}
	if got := tail(512); got != "?" {
		t.Fatalf("a torn append larger than the window: %q", got)
	}
	// An empty batch has a closing line too.
	if _, err := l.Append(held, "b_4", nil); err != nil {
		t.Fatal(err)
	}
	if got := tail(1 << 10); got != "b_4" {
		t.Fatalf("an empty batch: %q", got)
	}
	// It agrees with Last.
	if b, err := l.Last(); err != nil || b.ID != tail(64<<10) {
		t.Fatalf("Last says %+v, %v", b, err)
	}
}

func TestLogLast(t *testing.T) {
	_, l, held := newLog(t)
	if b, err := l.Last(); err != nil || b != nil {
		t.Fatalf("missing log: %+v, %v", b, err)
	}
	appendN(t, l, held, "b_1", 2, "x")
	want := appendN(t, l, held, "b_2", 3, strings.Repeat("y", 10000))
	check := func(what string) {
		t.Helper()
		got, err := l.Last()
		if err != nil || got == nil || got.ID != want.ID || got.Start != want.Start || got.End != want.End ||
			len(got.Records) != len(want.Records) {
			t.Fatalf("%s: %+v, %v", what, got, err)
		}
		for i := range got.Records {
			if string(got.Records[i]) != string(want.Records[i]) {
				t.Errorf("%s: record %d: %s", what, i, got.Records[i])
			}
		}
	}
	check("last")
	// A torn tail is not the last batch.
	f, err := os.OpenFile(l.Path(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"batch":"b_3","seq":1}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	check("torn tail")
	// An empty batch is a batch with no records.
	empty, err := l.Append(held, "b_4", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := l.Last(); err != nil || got.ID != "b_4" || len(got.Records) != 0 || got.Start != empty.Start {
		t.Fatalf("empty batch: %+v, %v", got, err)
	}
	// The only batch starts the file.
	_, l2, held2 := newLog(t)
	want = appendN(t, l2, held2, "b_1", 1, "z")
	l = l2
	check("first batch")
}

func TestLogReadBatchesFrom(t *testing.T) {
	_, l, held := newLog(t)
	if err := l.ReadBatchesFrom(0, func(Batch) error { return nil }); err != nil {
		t.Errorf("missing log from 0: %v", err)
	}
	if err := l.ReadBatchesFrom(5, func(Batch) error { return nil }); !errors.Is(err, ErrLogCorrupt) {
		t.Errorf("missing log from 5: %v", err)
	}
	b1 := appendN(t, l, held, "b_1", 2, "x")
	b2 := appendN(t, l, held, "b_2", 1, "y")
	ids := func(from int64) ([]string, error) {
		var out []string
		err := l.ReadBatchesFrom(from, func(b Batch) error {
			out = append(out, b.ID)
			return nil
		})
		return out, err
	}
	for _, c := range []struct {
		from int64
		want string
	}{{0, "b_1 b_2"}, {b1.End, "b_2"}, {b2.End, ""}} {
		got, err := ids(c.from)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("from %d: %v, %v; want %s", c.from, got, err, c.want)
		}
	}
	// Inside a line, inside a batch, or past the end: corrupt.
	data, _ := os.ReadFile(l.Path())
	second := int64(strings.IndexByte(string(data), '\n') + 1)
	for _, from := range []int64{3, second, b2.End + 1, -1} {
		if _, err := ids(from); !errors.Is(err, ErrLogCorrupt) {
			t.Errorf("from %d: %v", from, err)
		}
	}
}

func TestLogReadRange(t *testing.T) {
	_, l, held := newLog(t)
	if err := l.ReadRange(0, 0, func(Batch) error { return nil }); err != nil {
		t.Errorf("missing log, empty range: %v", err)
	}
	if err := l.ReadRange(0, 5, func(Batch) error { return nil }); !errors.Is(err, ErrLogCorrupt) {
		t.Errorf("missing log to 5: %v", err)
	}
	b1 := appendN(t, l, held, "b_1", 2, "x")
	b2 := appendN(t, l, held, "b_2", 1, "y")
	b3 := appendN(t, l, held, "b_3", 3, "z")
	ids := func(from, to int64) ([]string, error) {
		var out []string
		err := l.ReadRange(from, to, func(b Batch) error {
			out = append(out, b.ID)
			return nil
		})
		return out, err
	}
	for _, c := range []struct {
		from, to int64
		want     string
	}{{0, b1.End, "b_1"}, {b1.End, b3.End, "b_2 b_3"}, {b2.End, b2.End, ""}, {0, b3.End, "b_1 b_2 b_3"}} {
		got, err := ids(c.from, c.to)
		if err != nil || strings.Join(got, " ") != c.want {
			t.Errorf("%d to %d: %v, %v; want %s", c.from, c.to, got, err, c.want)
		}
	}
	// A range that isn't batches, or past the end: corrupt.
	data, _ := os.ReadFile(l.Path())
	second := int64(strings.IndexByte(string(data), '\n') + 1)
	for _, r := range [][2]int64{{0, second}, {0, b1.End - 1}, {second, b1.End}, {b2.End, b2.End - 1}, {0, b3.End + 1}, {b1.End + 2, b2.End}} {
		if _, err := ids(r[0], r[1]); !errors.Is(err, ErrLogCorrupt) {
			t.Errorf("%d to %d: %v", r[0], r[1], err)
		}
	}
	// What follows the range isn't read: a torn append after it.
	f, err := os.OpenFile(l.Path(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"batch":"b_4","x":`)
	f.Close()
	if got, err := ids(b1.End, b2.End); err != nil || strings.Join(got, " ") != "b_2" {
		t.Errorf("before a torn tail: %v, %v", got, err)
	}
}

func TestLogTruncate(t *testing.T) {
	_, l, held := newLog(t)
	if err := l.Truncate(held, 0); err != nil {
		t.Fatalf("missing log to 0: %v", err)
	}
	b1 := appendN(t, l, held, "b_1", 2, "x")
	appendN(t, l, held, "b_2", 1, "y")
	if err := l.Truncate(held, b1.End+1); err == nil {
		t.Error("cut mid-batch: no error")
	}
	if got := batchIDs(t, l); strings.Join(got, ",") != "b_1,b_2" {
		t.Fatalf("a refused cut changed the log: %v", got)
	}
	// A torn tail goes with the batches it follows.
	f, err := os.OpenFile(l.Path(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"batch":"b_3","seq":1}` + "\n")
	f.Close()
	if err := l.Truncate(held, b1.End); err != nil {
		t.Fatal(err)
	}
	if got := batchIDs(t, l); strings.Join(got, ",") != "b_1" {
		t.Fatalf("after the cut: %v", got)
	}
	if end, err := l.End(); err != nil || end != b1.End {
		t.Errorf("End = %d, %v; want %d", end, err, b1.End)
	}
	appendN(t, l, held, "b_4", 1, "z")
	if got := batchIDs(t, l); strings.Join(got, ",") != "b_1,b_4" {
		t.Errorf("append after the cut: %v", got)
	}
	if err := l.Truncate(held, 0); err != nil {
		t.Fatal(err)
	}
	if got := batchIDs(t, l); len(got) != 0 {
		t.Errorf("cut to 0: %v", got)
	}
	if err := l.Truncate(nil, 0); !errors.Is(err, ErrLockNotHeld) {
		t.Errorf("without the lock: %v", err)
	}
}

// doneAfter is a context that is done once its Err was asked n times.
type doneAfter struct {
	context.Context
	n int
}

func (c *doneAfter) Err() error {
	if c.n <= 0 {
		return context.DeadlineExceeded
	}
	c.n--
	return nil
}

// TestLogReadContext: a reader with a deadline is handed no batch, and
// reads no line, once its context is done: one done while a batch is
// handled stops before the next batch is read.
func TestLogReadContext(t *testing.T) {
	_, l, held := newLog(t)
	appendN(t, l, held, "b_1", 2, "x")
	b2 := appendN(t, l, held, "b_2", 3, "y")
	appendN(t, l, held, "b_3", 1, "z")
	// Done while the first batch is handled: the second is never read
	// (it would be asked for once more, at least, before its first
	// line).
	ctx, cancel := context.WithCancel(context.Background())
	var got []string
	err := l.ReadBatchesFromContext(ctx, 0, func(b Batch) error {
		got = append(got, b.ID)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || strings.Join(got, " ") != "b_1" {
		t.Errorf("done while handling the first batch: %v, %v", got, err)
	}
	// The context is asked before every line: the log has 3 + 4 + 2
	// lines, and a context done after n checks lets through only the
	// batches whose lines were all read before.
	for n, want := range []string{"", "", "", "b_1", "b_1", "b_1", "b_1", "b_1 b_2", "b_1 b_2"} {
		got = nil
		err := l.ReadBatchesFromContext(&doneAfter{Context: context.Background(), n: n}, 0, func(b Batch) error {
			got = append(got, b.ID)
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) || strings.Join(got, " ") != want {
			t.Errorf("done after %d checks: %v, %v; want %q", n, got, err, want)
		}
	}
	got = nil
	if err := l.ReadBatchesFromContext(&doneAfter{Context: context.Background(), n: 9}, 0, func(b Batch) error {
		got = append(got, b.ID)
		return nil
	}); err != nil || strings.Join(got, " ") != "b_1 b_2 b_3" {
		t.Errorf("a context that lasts: %v, %v", got, err)
	}
	// From an offset, as an index that extends what it read.
	got = nil
	if err := l.ReadBatchesFromContext(context.Background(), b2.End, func(b Batch) error {
		got = append(got, b.ID)
		return nil
	}); err != nil || strings.Join(got, " ") != "b_3" {
		t.Errorf("from the second batch's end: %v, %v", got, err)
	}
}
