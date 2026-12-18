package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/store"
)

// stagingPath is m's staging folder for the remote "shared".
func stagingPath(m *machine) string {
	return filepath.Join(m.e.s.Root(), "remotes", "shared", stagingFolder)
}

// stagedFiles lists the files under m's staging folder (relative).
func stagedFiles(t *testing.T, m *machine) []string {
	t.Helper()
	var out []string
	root := stagingPath(m)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func noStaging(t *testing.T, m *machine) {
	t.Helper()
	if _, err := os.Lstat(stagingPath(m)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging folder left: %v %v", err, stagedFiles(t, m))
	}
}

func countPrefix(files []string, prefix string) int {
	n := 0
	for _, f := range files {
		if strings.HasPrefix(f, prefix) {
			n++
		}
	}
	return n
}

// randomText returns n bytes that don't compress.
func randomText(seed uint64, n int) string {
	r := rand.New(rand.NewPCG(seed, seed+1))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + r.IntN(26))
		if r.IntN(64) == 0 {
			b[i] = '\n'
		}
	}
	return string(b)
}

// TestRemotePullStagesAndResumes: a pull whose download fails part way
// keeps what it staged, writes no journal, and the next pull uses it
// without downloading it again (the fake refuses those objects then).
func TestRemotePullStagesAndResumes(t *testing.T) {
	a, b, s := twoMachinesGCS(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	for i := range 4 {
		a.work(t, thread, coA, "f"+string(rune('0'+i))+".txt", randomText(uint64(i), 4096))
	}
	a.push(t)

	// One object at a time: the batches and starts come first, then the
	// blobs, the first of which arrives cut short, and its resumed read
	// is refused.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/blobs/", Truncate: true})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/blobs/", Status: 403})
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{Jobs: 1}); err == nil {
		t.Fatal("pull with a cut blob succeeded")
	}
	if j, err := b.e.readJournal(); err != nil || j != nil {
		t.Fatalf("journal after a failed download: %v, %v", j, err)
	}
	files := stagedFiles(t, b)
	if countPrefix(files, stagingObjects+"/") == 0 {
		t.Fatalf("nothing staged: %v", files)
	}
	if n := countPrefix(files, stagingTmp+"/"); n != 0 {
		t.Fatalf("temporary files left: %v", files)
	}
	st, err := b.e.RemoteStatus(ctx, "shared")
	if err != nil {
		t.Fatal(err)
	}
	if st.Staged != len(files) || st.StagedBytes == 0 {
		t.Fatalf("status: staged %d (%d bytes), want %d files", st.Staged, st.StagedBytes, len(files))
	}

	// What is staged isn't downloaded again.
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/w/", Status: 403, Times: 1000})
	s.Inject(gcsfake.Fault{Op: gcsfake.OpMedia, Object: "team/pairdb/t/", Status: 403, Times: 1000})
	pr := b.pull(t)
	s.ClearFaults()
	if pr.Blobs == 0 {
		t.Fatalf("pull: %+v", pr)
	}
	sameHistory(t, a, b)
	noStaging(t, b)
	if st, err := b.e.RemoteStatus(ctx, "shared"); err != nil || st.Staged != 0 {
		t.Fatalf("status after: %+v, %v", st, err)
	}
}

// TestRemotePullStagingSteps stops a pull at each staging step; the
// next pull finishes or resumes it.
func TestRemotePullStagingSteps(t *testing.T) {
	for _, step := range []string{"remote-pull-staged", "remote-pull-spool", "remote-pull-unstage"} {
		t.Run(step, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			_, thread, coA := a.start(t)
			a.work(t, thread, coA, "g.txt", "g\n")
			a.push(t)
			n := 0
			b.e.step = func(name string) error {
				if name == step {
					if n++; n == 2 || step != "remote-pull-staged" {
						return errors.New("stop")
					}
				}
				return nil
			}
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{Jobs: 1}); err == nil {
				t.Fatal("pull didn't stop")
			}
			b.e.step = nil
			j, err := b.e.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			switch step {
			case "remote-pull-unstage":
				// Applied whole: the journal is gone, the staging folder
				// not yet, and nothing refuses.
				if j != nil {
					t.Fatal("journal left")
				}
				if len(stagedFiles(t, b)) == 0 {
					t.Fatal("staging folder gone")
				}
				sameHistory(t, a, b)
				if _, err := b.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleUser, Author: "x", Text: "hi"}); err != nil {
					t.Fatal(err)
				}
			default:
				if j != nil {
					t.Fatalf("journal written before %s", step)
				}
				if len(stagedFiles(t, b)) == 0 {
					t.Fatal("nothing staged")
				}
			}
			pr := b.pull(t)
			if step == "remote-pull-unstage" && !pr.UpToDate {
				t.Fatalf("pull after: %+v", pr)
			}
			noStaging(t, b)
			if step != "remote-pull-unstage" {
				sameHistory(t, a, b)
			}
		})
	}
}

// TestRemotePullKeepsStagingOnRefusal: a refused pull and a dry run keep
// what they staged; a pull that finds a journal of the remote it pulls
// keeps the folder the journal names.
func TestRemotePullKeepsStagingOnRefusal(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	a.work(t, thread, coA, "x.txt", "x\n")
	a.push(t)
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	dry := stagedFiles(t, b)
	if len(dry) == 0 {
		t.Fatal("a dry run staged nothing")
	}
	p, _ := b.e.threadPath(thread, TurnFile)
	if err := os.WriteFile(p, []byte(`{"open":{"session":"s","agent":"claude-code","started":"2026-12-10T00:00:00Z","event":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var ref *RemoteRefusal
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.As(err, &ref) || len(ref.Busy) == 0 {
		t.Fatalf("pull under an open turn: %v", err)
	}
	if got := stagedFiles(t, b); len(got) < len(dry) {
		t.Fatalf("staged after a refusal: %v, before %v", got, dry)
	}
	os.Remove(p)
	b.pull(t)
	noStaging(t, b)
	sameHistory(t, a, b)

	// A journal of this remote names staged objects: nothing removes
	// them until it is finished.
	st, err := b.e.stagingOf("shared")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.putObject([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	j := &pullJournal{Remote: "shared", Staged: true, Receipt: &receipt{}}
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.e.s.WriteFile(b.e.s.PullPendingPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := b.e.readReceipt("shared")
	if err != nil {
		t.Fatal(err)
	}
	c, err := b.e.Remote("shared")
	if err != nil {
		t.Fatal(err)
	}
	r, err := b.e.openRemote(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	view, err := b.e.loadView(ctx, "shared", r, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.e.upToDate("shared", rec, view, true); err != nil {
		t.Fatal(err)
	}
	if len(stagedFiles(t, b)) == 0 {
		t.Fatal("staging removed while a journal of the remote exists")
	}
	if err := b.e.s.RemoveFile(b.e.s.PullPendingPath()); err != nil {
		t.Fatal(err)
	}
	if err := b.e.upToDate("shared", rec, view, true); err != nil {
		t.Fatal(err)
	}
	noStaging(t, b)
}

// legacyJournal is a journal as versions before staging read it.
type legacyJournal struct {
	Remote  string            `json:"remote"`
	Gen     int64             `json:"gen"`
	Digest  string            `json:"digest"`
	Starts  map[string][]byte `json:"starts,omitempty"`
	Logs    []journalLog      `json:"logs,omitempty"`
	Docs    []journalDoc      `json:"docs,omitempty"`
	Receipt *receipt          `json:"receipt"`
	Op      string            `json:"op,omitempty"`
	Forks   []journalFork     `json:"forks,omitempty"`
	Moves   *journalMoves     `json:"moves,omitempty"`
	Auto    bool              `json:"auto,omitempty"`
}

// TestRemotePullJournalForms: a staged journal names its batches and
// starts without their contents, an older version refuses to read it,
// and a journal written before staging (everything inline) still
// finishes, with no staging folder.
func TestRemotePullJournalForms(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, coA := a.start(t)
	a.work(t, thread, coA, "g.txt", "g\n")
	a.push(t)
	b.e.step = func(name string) error {
		if name == "remote-pull-journal" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("pull didn't stop")
	}
	b.e.step = nil
	raw, err := os.ReadFile(b.e.s.PullPendingPath())
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]json.RawMessage
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(shape["logs"]), []byte("{")) || shape["starts"] != nil || shape["start_refs"] == nil {
		t.Fatalf("not a staged journal: %s", raw)
	}
	if bytes.Contains(raw, []byte(`"records"`)) {
		t.Fatalf("a staged journal holds records: %s", raw)
	}
	var old legacyJournal
	if err := json.Unmarshal(raw, &old); err == nil {
		t.Fatal("an older version reads a staged journal")
	}
	j, err := b.e.readJournal()
	if err != nil || j == nil || !j.Staged {
		t.Fatalf("journal: %+v, %v", j, err)
	}
	if j.StartRefs[wt] == "" {
		t.Fatalf("no start for %s: %+v", wt, j.StartRefs)
	}

	// The same journal inline, as an older version wrote it.
	st, err := b.e.stagingOf("shared")
	if err != nil {
		t.Fatal(err)
	}
	inline := legacyJournal{Remote: j.Remote, Gen: j.Gen, Digest: j.Digest, Docs: j.Docs, Receipt: j.Receipt, Op: j.Op, Starts: map[string][]byte{}}
	for w, d := range j.StartRefs {
		if inline.Starts[w], err = st.start(d); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range j.Logs {
		for i := range l.Batches {
			if l.Batches[i].Records, err = st.records(l.Batches[i]); err != nil {
				t.Fatal(err)
			}
			if l.Batches[i].Records == nil {
				l.Batches[i].Records = []json.RawMessage{}
			}
		}
		inline.Logs = append(inline.Logs, l)
	}
	data, err := json.Marshal(inline)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.e.s.WriteFile(b.e.s.PullPendingPath(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.e.removeStage("shared"); err != nil {
		t.Fatal(err)
	}
	if pr := b.pull(t); pr.Recovered != "shared" {
		t.Fatalf("pull: %+v", pr)
	}
	sameHistory(t, a, b)
	noStaging(t, b)
}

// TestRemotePullStagedObjectMissing: a staged journal whose staged
// object is gone is damage: recovery stops, applying nothing more.
func TestRemotePullStagedObjectMissing(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	a.work(t, thread, coA, "g.txt", "g\n")
	a.push(t)
	b.e.step = func(name string) error {
		if name == "remote-pull-journal" {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("pull didn't stop")
	}
	b.e.step = nil
	if err := os.RemoveAll(filepath.Join(stagingPath(b), stagingObjects)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("recovery without its staged objects succeeded")
	}
	if j, _ := b.e.readJournal(); j == nil {
		t.Fatal("journal dropped")
	}
}

// TestRemotePullTrailingBytes: a blob object with bytes after its zlib
// stream is damaged, and isn't staged.
func TestRemotePullTrailingBytes(t *testing.T) {
	a, b, dir := twoMachines(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	a.work(t, thread, coA, "g.txt", "trailing\n")
	a.push(t)
	h := store.HashBytes([]byte("trailing\n"))
	p := filepath.Join(dir, "o", "blobs", h)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(data, 0), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrRemoteChanged) || !strings.Contains(err.Error(), "after its end") {
		t.Fatalf("pull of a blob with trailing bytes: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(stagingPath(b), stagingBlobs, h)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("damaged blob staged: %v", err)
	}
}

// TestRemotePullBoundedMemory pulls a blob far larger than what the pull
// allocates in all: file contents are streamed to the staging folder,
// never read into memory.
func TestRemotePullBoundedMemory(t *testing.T) {
	a, b, _ := twoMachines(t)
	_, thread, coA := a.start(t)
	const size = 24 << 20
	a.work(t, thread, coA, "big.txt", randomText(7, size))
	a.push(t)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	pr := b.pull(t)
	runtime.ReadMemStats(&after)
	if pr.Blobs == 0 {
		t.Fatalf("pull: %+v", pr)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > size/4 {
		t.Fatalf("a pull of a %d-byte blob allocated %d bytes", size, got)
	}
	sameHistory(t, a, b)
}

// TestRemotePullBatchesOneAtATime pulls a thread of many large events:
// the pull's live heap never holds more than a few of them at once.
func TestRemotePullBatchesOneAtATime(t *testing.T) {
	if testing.Short() {
		t.Skip("measures the heap")
	}
	a, b, _ := twoMachines(t)
	_, thread, _ := a.start(t)
	const n, size = 48, 1 << 20
	ctx := context.Background()
	for i := range n {
		if _, err := a.e.AppendMessage(ctx, thread, MessageOptions{Role: RoleAgent, Author: "claude-code", Text: randomText(uint64(100+i), size)}); err != nil {
			t.Fatal(err)
		}
	}
	a.push(t)
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	debug.FreeOSMemory()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak, samples atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			runtime.ReadMemStats(&ms)
			samples.Add(1)
			if ms.HeapAlloc > peak.Load() {
				peak.Store(ms.HeapAlloc)
			}
		}
	})
	pr := b.pull(t)
	close(stop)
	wg.Wait()
	var end runtime.MemStats
	runtime.ReadMemStats(&end)
	t.Logf("pull: %d batches, %d samples, %d MiB allocated, %d GCs", pr.Appended[threadKey(thread)], samples.Load(), (end.TotalAlloc-base.TotalAlloc)>>20, end.NumGC-base.NumGC)
	evs, err := b.e.Events(thread)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) < n || len(evs[len(evs)-1].Text) != size {
		t.Fatalf("pulled %d events", len(evs))
	}
	grew := int64(peak.Load()) - int64(base.HeapAlloc)
	t.Logf("pulled %d MiB of events; the heap grew by %.1f MiB at most", n*size>>20, float64(grew)/(1<<20))
	if grew > n*size/3 {
		t.Fatalf("the heap grew by %d bytes pulling %d", grew, n*size)
	}
	sameHistory(t, a, b)
}

// forgeLastBatch rewrites the last batch of log lk in the folder
// remote's newest generation: its object names another batch ID, and the
// generation names the object's digest, so only reading the batch whole
// shows the damage.
func forgeLastBatch(t *testing.T, dir, lk string) {
	t.Helper()
	gens, err := os.ReadDir(filepath.Join(dir, "o", "gen"))
	if err != nil || len(gens) == 0 {
		t.Fatalf("generations: %v", err)
	}
	gp := filepath.Join(dir, "o", "gen", gens[len(gens)-1].Name())
	data, err := os.ReadFile(gp)
	if err != nil {
		t.Fatal(err)
	}
	var g generation
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	gl, ok := g.Logs[lk]
	if !ok || len(gl.Batches) == 0 {
		t.Fatalf("the newest generation doesn't append to %s", lk)
	}
	last := &gl.Batches[len(gl.Batches)-1]
	obj, err := batchObject(store.NewID(store.PrefixBatch), nil)
	if err != nil {
		t.Fatal(err)
	}
	op := filepath.Join(dir, "o", filepath.FromSlash(batchKey(lk, last.ID)))
	last.SHA = sha(obj)
	g.Logs[lk] = gl
	for p, b := range map[string][]byte{op: obj, gp: mustJSON(t, g)} {
		os.Chmod(p, 0o600)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestRemotePullChecksAliasBatches: an alias log's batches, which the
// plan doesn't replay, are still read whole before the journal names
// them, so a batch object naming another batch refuses the pull and no
// journal is left, whether the log is new here or extends this one's.
func TestRemotePullChecksAliasBatches(t *testing.T) {
	for _, ff := range []bool{false, true} {
		name := "import"
		if ff {
			name = "fast-forward"
		}
		t.Run(name, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			wt, _, _ := a.start(t)
			project := worktreeProject(t, a, wt)
			if ff {
				a.push(t)
				b.pull(t)
				addAlias(t, a, project, alias("c0", "a"))
				a.push(t)
				b.pull(t)
			}
			addAlias(t, a, project, alias("c1", "a"))
			a.push(t)
			forgeLastBatch(t, dir, aliasesKey(project))
			_, err := b.e.RemotePull(context.Background(), "shared", PullOptions{})
			if !errors.Is(err, ErrRemoteChanged) {
				t.Fatalf("pull of a forged alias batch: %v", err)
			}
			if j, err := b.e.readJournal(); err != nil || j != nil {
				t.Fatalf("journal left: %+v, %v", j, err)
			}
		})
	}
}

// TestRemotePullChecksStagedBlobs: a staged blob damaged after an
// interrupted pull is checked before it is used, removed and downloaded
// again, never moved into PairDB as it is.
func TestRemotePullChecksStagedBlobs(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	text := randomText(7, 200<<10)
	a.work(t, thread, coA, "big.txt", text)
	a.push(t)
	h := store.HashBytes([]byte(text))
	p := filepath.Join(stagingPath(b), stagingBlobs, h)
	b.e.step = func(name string) error {
		if name == "remote-pull-staged" && lexists(p) {
			return errors.New("stop")
		}
		return nil
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{Jobs: 1}); err == nil {
		t.Fatal("pull didn't stop")
	}
	b.e.step = nil
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data[:len(data)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	got, err := b.e.s.GetBlob(h)
	if err != nil || len(got) != 200<<10 {
		t.Fatalf("blob after the pull: %d bytes, %v", len(got), err)
	}
	noStaging(t, b)
}

// TestRemotePullStagedNamesDurable: each staged name's folder is synced
// as it is placed, and the folders above it once.
func TestRemotePullStagedNamesDurable(t *testing.T) {
	st := &pullStage{dir: filepath.Join(t.TempDir(), "remote", stagingFolder), counts: map[string]int{}, parsed: map[string]bool{}, blobs: map[string]bool{}, synced: map[string]bool{}}
	if err := os.MkdirAll(filepath.Dir(st.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.putObject([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if !st.synced[filepath.Join(st.dir, stagingObjects)] {
		t.Error("the folders above objects/ weren't synced")
	}
	f, err := st.temp()
	if err != nil {
		t.Fatal(err)
	}
	h := store.HashBytes([]byte("y"))
	if err := st.place(f, st.blobPath(h)); err != nil {
		t.Fatal(err)
	}
	if !st.synced[filepath.Join(st.dir, stagingBlobs)] {
		t.Error("staging/ wasn't synced again for blobs/")
	}
}

// TestRemotePullIdleTurnFile: a turn.json that holds only what outlives
// a turn (settled calls, stopped subagents) doesn't make a pull busy;
// a running subagent or a suspect does.
func TestRemotePullIdleTurnFile(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	_, thread, coA := a.start(t)
	a.push(t)
	b.pull(t)
	p, _ := b.e.threadPath(thread, TurnFile)
	busy := []string{
		`{"subagents":{"a1":{"session":"s","event":1}}}`,
		`{"suspects":[{"thread":"` + thread + `","session":"s","agent":"claude-code","call":"c","lease":{"id":"l"},"since":"2026-12-10T00:00:00Z"}]}`,
	}
	for i, doc := range busy {
		a.work(t, thread, coA, fmt.Sprintf("busy%d.txt", i), "x\n")
		a.push(t)
		if err := os.WriteFile(p, []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}
		var ref *RemoteRefusal
		if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.As(err, &ref) || len(ref.Busy) == 0 {
			t.Fatalf("pull with %s: %v", doc, err)
		}
	}
	idle := `{"settled":["claude-code/s/c"],"subagents":{"a1":{"session":"s","event":1,"stopped":"2026-12-10T00:00:00Z"}}}`
	if err := os.WriteFile(p, []byte(idle), 0o644); err != nil {
		t.Fatal(err)
	}
	b.pull(t)
	sameHistory(t, a, b)
}

// TestPullStagePutReplacesDamaged: an object already staged under a
// digest its bytes don't give (an earlier attempt's, damaged) is written
// anew, not trusted; a fork start staged before is checked again.
func TestPullStagePutReplacesDamaged(t *testing.T) {
	st := &pullStage{dir: filepath.Join(t.TempDir(), "remote", stagingFolder), counts: map[string]int{}, parsed: map[string]bool{}, blobs: map[string]bool{}, synced: map[string]bool{}}
	data := []byte(`{"seq":0}`)
	digest := sha(data)
	p := st.objectPath(digest)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := st.putObject(data); err != nil || got != digest {
		t.Fatalf("put: %s %v", got, err)
	}
	if got, ok, err := st.readObject(digest); err != nil || !ok || string(got) != string(data) {
		t.Fatalf("staged %q %v %v", got, ok, err)
	}
	// A journal naming a fork start staged earlier, now damaged, isn't
	// spooled.
	if err := os.WriteFile(p, []byte("damaged again"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEngine(t)
	j := &pullJournal{Forks: []journalFork{{Key: "w/wt_x", StartSHA: digest}}}
	if err := e.spool(st, j); !errors.Is(err, errUnstaged) {
		t.Fatalf("spool of a damaged staged start: %v", err)
	}
}

// goneMidBody is a remote whose objects' bodies fail partway through
// with ErrNotFound, as a resumed read of an object gc deleted does.
type goneMidBody struct{ remote.Remote }

func (goneMidBody) Get(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader("x\x9c"), iotest.ErrReader(fmt.Errorf("resuming: %w", remote.ErrNotFound)))), nil
}

// TestPullStageGoneMidBody: an object or blob found gone partway through
// its body is a stale read (movedOn reads the remote again), not
// damage.
func TestPullStageGoneMidBody(t *testing.T) {
	st := &pullStage{dir: filepath.Join(t.TempDir(), "remote", stagingFolder), counts: map[string]int{}, parsed: map[string]bool{}, blobs: map[string]bool{}, synced: map[string]bool{}}
	ctx := context.Background()
	var se *staleError
	err := st.fetchObject(ctx, goneMidBody{}, "t/x/b/b_1", "t/x/b/b_1", sha([]byte("x")), "a batch")
	if !errors.As(err, &se) || se.key != "t/x/b/b_1" {
		t.Errorf("an object gone mid-body: %v", err)
	}
	h := strings.Repeat("ab", 32)
	err = st.fetchBlob(ctx, goneMidBody{}, h, blobKey(h))
	if !errors.As(err, &se) || se.key != blobKey(h) {
		t.Errorf("a blob gone mid-body: %v", err)
	}
}
