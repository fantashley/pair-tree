package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
)

// tombScene: a has thread t (worktree w, two files of work) and a fork f
// of it (worktree fw, forked from w), all pushed.
type tombScene struct {
	a, b   *machine
	w, t   string
	co     string
	f, fw  string
	cof    string
	wk, tk string
	fk     string
	fwk    string
}

func newTombScene(t *testing.T, a, b *machine) *tombScene {
	t.Helper()
	s := &tombScene{a: a, b: b}
	s.w, s.t, s.co = a.start(t)
	a.work(t, s.t, s.co, "one.txt", "one\n")
	a.work(t, s.t, s.co, "two.txt", "two\n")
	s.fork(t)
	a.push(t)
	return s
}

// fork makes the scene's fork of t, with a checkout and a file of work.
func (s *tombScene) fork(t *testing.T) {
	t.Helper()
	f, err := s.a.e.ForkThread(context.Background(), s.t, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	s.f, s.fw = f.Thread.ID, f.Worktrees[0].Worktree
	s.cof = mount(t, s.a.e, MountOptions{Worktree: s.fw, Dir: filepath.Join(t.TempDir(), "cof")}).Path
	s.a.work(t, s.f, s.cof, "fork.txt", "fork\n")
	s.wk, s.tk, s.fk, s.fwk = worktreeKey(s.w), threadKey(s.t), threadKey(s.f), worktreeKey(s.fw)
}

func (s *tombScene) tombstone(t *testing.T) *RemoteDeleteResult {
	t.Helper()
	return s.a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{s.t}, Tombstone: true})
}

func deletedKeys(os []RemoteDeleted) []string {
	var out []string
	for _, o := range os {
		out = append(out, o.Key)
	}
	slices.Sort(out)
	return out
}

func statusObject(t *testing.T, m *machine, k string) RemoteObjectStatus {
	t.Helper()
	st, err := m.e.RemoteStatus(context.Background(), "shared")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range st.Objects {
		if o.Key == k {
			return o
		}
	}
	return RemoteObjectStatus{}
}

// isLocalTombstone checks m holds wt as a tombstone with n records, and
// that its history replays.
func isLocalTombstone(t *testing.T, m *machine, wt string, like *machine) {
	t.Helper()
	w, err := m.e.Worktree(wt)
	if err != nil {
		t.Fatalf("the tombstone isn't here: %v", err)
	}
	if !w.Tombstone || w.Owner != "" {
		t.Fatalf("worktree %s here: tombstone %v, owner %q", wt, w.Tombstone, w.Owner)
	}
	want, got := headOf(t, like.e, wt), headOf(t, m.e, wt)
	if want.Seq != got.Seq || !manifestsEqual(want.Manifest, got.Manifest) {
		t.Fatalf("the tombstone's head: seq %d, want %d", got.Seq, want.Seq)
	}
}

// TestRemoteTombstone: a thread whose worktree was forked is deleted
// with --tombstone: its conversation goes, its worktree stays frozen,
// and every machine goes on.
func TestRemoteTombstone(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		s := newTombScene(t, a, b)
		b.pull(t)
		r := remoteOf(t, a)

		// Without the flag it refuses, and says the flag would do.
		_, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{s.t}})
		var ref *RemoteDeleteRefusal
		if !errors.As(err, &ref) || !ref.Tombstone || !strings.Contains(err.Error(), "--tombstone") {
			t.Fatalf("plain delete: %v", err)
		}
		// A dry run lists it all and writes nothing.
		before := freshView(t, r).Gen
		dry, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{s.t}, Tombstone: true, DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(deletedKeys(dry.Objs), []string{s.tk}) || !slices.Equal(deletedKeys(dry.Tombstoned), []string{s.wk}) {
			t.Fatalf("dry run: deleted %v, tombstoned %v", deletedKeys(dry.Objs), deletedKeys(dry.Tombstoned))
		}
		if len(dry.Descendants) != 1 || dry.Descendants[0].Key != s.fk || !slices.Equal(dry.Descendants[0].Chain, []string{s.tk}) {
			t.Fatalf("dry run: descendants %+v", dry.Descendants)
		}
		if freshView(t, r).Gen != before {
			t.Fatal("the dry run wrote a generation")
		}

		res := s.tombstone(t)
		if !slices.Equal(deletedKeys(res.Objs), []string{s.tk}) || !slices.Equal(deletedKeys(res.Tombstoned), []string{s.wk}) || len(res.Descendants) != 1 {
			t.Fatalf("delete: %+v", res)
		}
		g, _, err := readGen(ctx, r, res.Gen)
		// The fork is kept, so the delete records where its parent
		// belonged, in format 7.
		if err != nil || g.Format != RemoteFormat7 || len(g.Tombstoned) != 1 || !slices.Equal(g.Deleted[s.tk].Placed, []string{a.project(t, s.fw)}) {
			t.Fatalf("the delete's generation: %+v, %v", g, err)
		}
		if n := oldVersionReads(t, r); n != res.Gen {
			t.Fatalf("an older version stops at %d, want %d", n, res.Gen)
		}
		v := freshView(t, r)
		tomb := v.Tombstoned[s.wk]
		if tomb == nil || !v.isDeleted(s.tk) || v.Format4 != res.Gen || v.Docs[s.wk] != nil || v.Logs[s.wk] != nil || v.Starts[s.w] != "" {
			t.Fatalf("the view: tombstone %+v, format4 %d", tomb, v.Format4)
		}
		if docString(tomb.Doc, "owner") != "" || len(tomb.Logs[s.wk]) == 0 || tomb.Start == "" {
			t.Fatalf("the tombstone: %+v", tomb)
		}
		// The cache is view-7.json alone.
		for _, f := range []string{remoteViewFile, remoteView2File, remoteView3File, remoteView4File, remoteView5File, remoteView6File} {
			p, _ := a.e.remoteFile("shared", f)
			if _, err := os.Stat(p); err == nil {
				t.Errorf("%s is left", f)
			}
		}
		if p, _ := a.e.remoteFile("shared", remoteView7File); true {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("no view-7.json: %v", err)
			}
		}
		// It can't be named or tombstoned again.
		if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Worktrees: []string{s.w}}); !errors.Is(err, ErrTombstonedOnRemote) {
			t.Fatalf("deleting a tombstone by name: %v", err)
		}

		// Status, here and on the machine that pulled before.
		if o := statusObject(t, a, s.wk); o.State != RemoteTombstonedRemote || o.Frozen == nil || *o.Frozen != len(tomb.Logs[s.wk]) || o.LocalMore {
			t.Fatalf("status of the worktree: %+v", o)
		}
		wantStates(t, a, map[string]string{s.tk: RemoteDeletedRemote, s.fk: RemoteInSync, s.fwk: RemoteInSync})

		// gc removes the conversation, and keeps the tombstone's history.
		a.remoteGC(t, RemoteGCOptions{})
		for _, k := range payloads(t, r) {
			if strings.HasPrefix(k, s.tk+"/") {
				t.Errorf("%s is left after gc", k)
			}
		}
		checkRemote(t, a, true)

		// A new machine gets the fork and, for it, the tombstone; never
		// the deleted thread.
		c := fresh()
		pr := c.pull(t)
		if _, err := c.e.Thread(s.t); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the deleted thread on a new machine: %v", err)
		}
		isLocalTombstone(t, c, s.w, a)
		if !slices.Contains(pr.Imported, s.wk) || !slices.Contains(pr.Imported, s.fk) {
			t.Fatalf("imported %v", pr.Imported)
		}
		fc, err := c.e.Thread(s.f)
		if err != nil || fc.Parent == nil || fc.Parent.Thread != s.t {
			t.Fatalf("the fork there: %+v, %v", fc, err)
		}
		wf, _ := c.e.Worktree(s.fw)
		if _, err := c.e.StateAt(s.w, wf.ForkOrigin.Seq); err != nil {
			t.Fatalf("the fork origin doesn't replay: %v", err)
		}
		if again := c.pull(t); !again.UpToDate {
			t.Fatalf("pull again: %+v", again)
		}
		wantStates(t, c, map[string]string{s.wk: RemoteTombstonedRemote})
		// It records in the fork and pushes: its tombstone stays here.
		if _, err := c.e.AppendMessage(ctx, s.f, MessageOptions{Role: RoleUser, Author: "cy", Text: "from the new machine"}); err != nil {
			t.Fatal(err)
		}
		if p := c.push(t); p.Logs[s.fk] == 0 || p.Logs[s.wk] != 0 || len(p.LeftOut) != 0 {
			t.Fatalf("the new machine's push: logs %v, left out %v", p.Logs, p.LeftOut)
		}
		a.pull(t)

		// The machine with a live copy keeps it, untouched.
		b.pull(t)
		if w, _ := b.e.Worktree(s.w); w.Tombstone || w.Owner != s.t {
			t.Fatalf("b's copy: %+v", w)
		}
		wantStates(t, b, map[string]string{s.wk: RemoteTombstonedRemote, s.tk: RemoteDeletedRemote})

		// The kept fork goes on: new events, and a rename, publish.
		a.work(t, s.f, s.cof, "more.txt", "more\n")
		if _, err := a.e.RenameThread(ctx, s.f, "the fork"); err != nil {
			t.Fatal(err)
		}
		p := a.push(t)
		if p.Logs[s.fk] == 0 || len(p.LeftOut) != 0 || !slices.Contains(p.TombstonedRemote, s.wk) || !slices.Contains(p.DeletedRemote, s.tk) {
			t.Fatalf("push after: logs %v, left out %v, tombstoned %v", p.Logs, p.LeftOut, p.TombstonedRemote)
		}
		c.pull(t)
		b.pull(t)
		if ft, _ := c.e.Thread(s.f); ft.Title != "the fork" {
			t.Fatalf("the rename didn't travel: %q", ft.Title)
		}

		// A fork of the deleted thread made since stays here, though its
		// origin is covered: its copied events are the conversation.
		f2, err := a.e.ForkThread(ctx, s.t, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		// Work recorded in the tombstoned worktree stays here too.
		a.work(t, s.t, s.co, "late.txt", "late\n")
		p = a.push(t)
		wantLeft(t, p, threadKey(f2.Thread.ID), worktreeKey(f2.Worktrees[0].Worktree))
		if p.Logs[s.wk] != 0 || p.Logs[s.tk] != 0 {
			t.Fatalf("published %v", p.Logs)
		}
		if o := statusObject(t, a, s.wk); !o.LocalMore {
			t.Fatalf("status with late work: %+v", o)
		}
		if _, err := a.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Worktrees: []string{s.w}}}); !errors.Is(err, ErrTombstonedOnRemote) {
			t.Fatalf("pushing a tombstone by name: %v", err)
		}
		if _, err := c.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Worktrees: []string{s.w}}}); !errors.Is(err, ErrTombstonedOnRemote) {
			t.Fatalf("pulling a tombstone by name: %v", err)
		}
		// A fork whose origin is past the frozen end is left out for
		// that, whatever its parent.
		f3, err := a.e.ForkThread(ctx, s.f, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		p = a.push(t)
		if p.Logs[threadKey(f3.Thread.ID)] == 0 {
			t.Fatalf("a fork of the kept fork wasn't published: %v, left out %v", p.Logs, p.LeftOut)
		}
		checkRemote(t, a, true)
		v2 := freshView(t, r)
		if got := v2.Tombstoned[s.wk]; got == nil || len(got.Logs[s.wk]) != len(tomb.Logs[s.wk]) {
			t.Fatal("the tombstone changed")
		}
	})
}

// TestRemoteTombstoneApplyRules: the view's rules for a tombstoning
// generation.
func TestRemoteTombstoneApplyRules(t *testing.T) {
	a, b, _ := twoMachines(t)
	s := newTombScene(t, a, b)
	r := remoteOf(t, a)
	v := freshView(t, r)
	pos := func(v *remoteView) genTombstone {
		bs := v.Logs[s.wk]
		return genTombstone{Logs: map[string]logPos{s.wk: {Batches: len(bs), SHA: bs[len(bs)-1].SHA}}, Start: v.Starts[s.w]}
	}
	gen := func(v *remoteView, format int, edit func(*generation)) *generation {
		g := &generation{Format: format, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(),
			Deleted:    map[string]deletedObject{s.tk: {}},
			Tombstoned: map[string]genTombstone{s.wk: pos(v)}}
		if edit != nil {
			edit(g)
		}
		return g
	}
	for name, edit := range map[string]func(*generation){
		"format 2":      func(g *generation) { g.Format = RemoteFormat2 },
		"wrong batches": func(g *generation) { p := g.Tombstoned[s.wk]; p.Logs[s.wk] = logPos{Batches: 1, SHA: p.Logs[s.wk].SHA} },
		"wrong start": func(g *generation) {
			p := g.Tombstoned[s.wk]
			p.Start = strings.Repeat("0", 64)
			g.Tombstoned[s.wk] = p
		},
		"a thread":    func(g *generation) { g.Tombstoned[s.fk] = genTombstone{} },
		"deleted too": func(g *generation) { g.Deleted[s.wk] = deletedObject{} },
		"unknown":     func(g *generation) { g.Tombstoned["w/wt_000000000000"] = genTombstone{} },
		"with a log":  func(g *generation) { g.Logs = map[string]genLog{s.fk: {From: len(v.Logs[s.fk])}} },
	} {
		c := v.clone()
		if err := c.apply(gen(c, RemoteFormat4, edit), "x"); !errors.Is(err, ErrRemoteChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	c := v.clone()
	if err := c.apply(gen(c, RemoteFormat4, nil), strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if !c.isTombstoned(s.wk) || c.Format4 != c.Gen {
		t.Fatalf("after: %+v", c)
	}
	frozen := len(c.Tombstoned[s.wk].Logs[s.wk])
	// A later generation naming it changes nothing; tombstoning it again
	// is damage.
	later := &generation{Format: RemoteFormat, Gen: c.Gen + 1, Prev: c.Digest, Time: time.Now(),
		Logs:   map[string]genLog{s.wk: {From: 99, Batches: []viewBatch{{ID: "b_x", SHA: strings.Repeat("b", 64)}}}},
		Docs:   map[string]doc{s.wk: {"owner": json.RawMessage(`"thread_x"`)}},
		Starts: map[string]string{s.w: strings.Repeat("c", 64)}}
	if err := c.apply(later, strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	if got := c.Tombstoned[s.wk]; len(got.Logs[s.wk]) != frozen || docString(got.Doc, "owner") != "" || c.Docs[s.wk] != nil || c.Logs[s.wk] != nil || c.Starts[s.w] != "" {
		t.Fatalf("a later generation changed the tombstone: %+v", got)
	}
	again := &generation{Format: RemoteFormat4, Gen: c.Gen + 1, Prev: c.Digest, Time: time.Now(), Tombstoned: map[string]genTombstone{s.wk: {}}}
	if err := c.clone().apply(again, "x"); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("tombstoning twice: %v", err)
	}
	// Compaction generations follow the state's format.
	for _, f := range []int{RemoteFormat3, RemoteFormat4} {
		cg := &generation{Format: f, Gen: c.Gen + 1, Prev: c.Digest, Time: time.Now(), Compact: &genCompact{Checkpoint: strings.Repeat("e", 64)}}
		err := c.clone().apply(cg, "x")
		if (f == RemoteFormat4) != (err == nil) {
			t.Errorf("a format-%d compaction after a tombstone: %v", f, err)
		}
		cg.Gen, cg.Prev = v.Gen+1, v.Digest
		err = v.clone().apply(cg, "x")
		if (f == RemoteFormat3) != (err == nil) {
			t.Errorf("a format-%d compaction before any: %v", f, err)
		}
	}
	// A delete of the tombstone moves it to the deleted objects, with a
	// proof of what it was.
	del := &generation{Format: RemoteFormat2, Gen: c.Gen + 1, Prev: c.Digest, Time: time.Now(), Deleted: map[string]deletedObject{
		s.wk: {Logs: map[string]logPos{s.wk: pos(v).Logs[s.wk]}, Start: pos(v).Start}}}
	if err := c.apply(del, strings.Repeat("f", 64)); err != nil {
		t.Fatal(err)
	}
	if d := c.Deleted[s.wk]; c.isTombstoned(s.wk) || d.Proof == nil || !d.Proof.OK || c.Docs[s.wk] != nil || c.Format4 == 0 {
		t.Fatalf("after deleting the tombstone: %+v", c.Deleted[s.wk])
	}
}

// TestRemoteTombstoneRefusals: what --tombstone still refuses, and what
// a tombstone is exempt from.
func TestRemoteTombstoneRefusals(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	w, th, co := a.start(t)
	evs, _ := a.e.Events(th)
	target := evs[len(evs)-1].Seq
	a.work(t, th, co, "r.txt", "to be reverted\n")
	if _, err := a.e.Revert(ctx, th, RevertOptions{To: &target}); err != nil {
		t.Fatal(err)
	}
	a.work(t, th, co, "kept.txt", "kept\n")
	f, err := a.e.ForkThread(ctx, th, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	sh, err := a.e.ForkThread(ctx, th, ForkOptions{Share: true})
	if err != nil {
		t.Fatal(err)
	}
	// A second thread takes a worktree over from the first, by hand.
	w2 := create(t, a.e, CreateOptions{Repo: a.repo}).Worktree.ID
	if _, _, err := a.e.Attach(ctx, w2, th); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.e.Detach(ctx, w2, th); err != nil {
		t.Fatal(err)
	}
	keeper, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "carry on", Author: "ashley", Worktree: w2})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)

	// A share and an ownership change of a live kept worktree refuse,
	// flag or not.
	_, err = a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{th}, Tombstone: true})
	var ref *RemoteDeleteRefusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "shares "+worktreeKey(w)) || !strings.Contains(err.Error(), "changed the ownership of "+worktreeKey(w2)) {
		t.Fatalf("delete: %v", err)
	}
	for _, n := range ref.Needed {
		if strings.Contains(n, "forked from") || strings.Contains(n, "a fork of") || strings.Contains(n, "restored by a revert") {
			t.Errorf("still refused: %s", n)
		}
	}
	// With the shared fork and the other worktree's thread in the set,
	// the revert edits in the tombstone don't refuse.
	res, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{th, sh.Thread.ID, keeper.Thread.ID}, Tombstone: true})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Equal(deletedKeys(res.Tombstoned), []string{worktreeKey(w)}) || !slices.Contains(deletedKeys(res.Objs), worktreeKey(w2)) {
		t.Fatalf("deleted %v, tombstoned %v", deletedKeys(res.Objs), deletedKeys(res.Tombstoned))
	}
	c := newMachineOn(t, remoteDirOf(t, a), a.repo)
	c.pull(t)
	isLocalTombstone(t, c, w, a)
	if _, err := c.e.Thread(f.Thread.ID); err != nil {
		t.Fatal(err)
	}
}

func remoteDirOf(t *testing.T, m *machine) string {
	t.Helper()
	c, err := m.e.Remote("shared")
	if err != nil {
		t.Fatal(err)
	}
	return c.Location()
}

// TestRemoteTombstoneHeads: a kept thread's numbered head is enough to
// keep a worktree as a tombstone, and to bring it to a new machine.
func TestRemoteTombstoneHeads(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		w, first, co := a.start(t)
		a.work(t, first, co, "one.txt", "one\n")
		if _, _, err := a.e.Detach(ctx, w, first); err != nil {
			t.Fatal(err)
		}
		second, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "take over", Author: "ashley", Worktree: w})
		if err != nil {
			t.Fatal(err)
		}
		a.work(t, second.Thread.ID, co, "two.txt", "two\n")
		a.push(t)
		res := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{second.Thread.ID}, Tombstone: true})
		if !slices.Equal(deletedKeys(res.Tombstoned), []string{worktreeKey(w)}) || len(res.Descendants) != 0 {
			t.Fatalf("delete: %+v", res)
		}
		c := fresh()
		c.pull(t)
		if _, err := c.e.Thread(first); err != nil {
			t.Fatal(err)
		}
		isLocalTombstone(t, c, w, a)
		// An unrelated delete there leaves the tombstone: the kept
		// thread's heads still name it, and its state still replays.
		un, err := c.e.CreateThread(ctx, ThreadOptions{Prompt: "unrelated", Author: "cy"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.e.DeleteThread(ctx, un.Thread.ID, true); err != nil {
			t.Fatal(err)
		}
		isLocalTombstone(t, c, w, a)
		evs, err := c.e.Events(first)
		if err != nil {
			t.Fatal(err)
		}
		checked := false
		for _, ev := range evs {
			for hw, seq := range ev.Heads {
				if hw == w {
					if _, err := c.e.StateAt(w, seq); err != nil {
						t.Fatalf("the head of event %d doesn't replay: %v", ev.Seq, err)
					}
					checked = true
				}
			}
		}
		if !checked {
			t.Fatal("no event of the kept thread names the worktree at a head")
		}
		// The kept thread is its project's: a project push from there
		// publishes what it records.
		if _, err := c.e.AppendMessage(ctx, first, MessageOptions{Role: RoleUser, Author: "cy", Text: "still here"}); err != nil {
			t.Fatal(err)
		}
		pp, err := c.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{c.project(t, w)}}})
		if err != nil || pp.Logs[threadKey(first)] == 0 {
			t.Fatalf("project push from the new machine: %+v, %v", pp, err)
		}
		a.pull(t)
		// Selected alone, the thread crosses into the tombstone's project
		// (it owns nothing there now); with the project, it brings it.
		d := fresh()
		_, err = d.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Threads: []string{first}}})
		if ref := refusal(t, err); len(ref.Crossing) != 1 || !strings.Contains(ref.Crossing[0], "a tombstone of project") {
			t.Fatalf("selected pull: %v", err)
		}
		if _, err := d.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{a.project(t, w)}}}); err != nil {
			t.Fatalf("project pull: %v", err)
		}
		isLocalTombstone(t, d, w, a)
		// The first thread deleted too: nothing needs the tombstone, and
		// it goes with it.
		res = a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{first}})
		if !slices.Equal(deletedKeys(res.Objs), []string{threadKey(first), worktreeKey(w)}) {
			t.Fatalf("second delete: %+v", res.Objs)
		}
		for _, o := range res.Objs {
			if o.Key == worktreeKey(w) && !o.WasTombstone {
				t.Fatalf("not marked a tombstone: %+v", o)
			}
		}
		a.remoteGC(t, RemoteGCOptions{})
		r := remoteOf(t, a)
		v := freshView(t, r)
		if len(v.Tombstoned) != 0 || !v.isDeleted(worktreeKey(w)) || v.Format4 == 0 {
			t.Fatalf("the view after: %+v", v.Tombstoned)
		}
		for _, k := range payloads(t, r) {
			if strings.HasPrefix(k, worktreeKey(w)+"/") {
				t.Errorf("%s is left", k)
			}
		}
		checkRemote(t, a, true)
	})
}

// TestRemoteTombstoneLiveCopy: a pull never changes a live copy of a
// tombstoned worktree; it refuses while the copy lacks the history
// needed, and a local delete makes way.
func TestRemoteTombstoneLiveCopy(t *testing.T) {
	for _, how := range []string{"owned", "detached", "tombstone", "diverged tombstone"} {
		t.Run(how, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			s := &tombScene{a: a, b: b}
			s.w, s.t, s.co = a.start(t)
			a.work(t, s.t, s.co, "one.txt", "one\n")
			a.push(t)
			b.pull(t) // b's copy stops here
			var own *Forked
			switch how {
			case "detached":
				if _, _, err := b.e.Detach(ctx, s.w, s.t); err != nil {
					t.Fatal(err)
				}
			case "tombstone", "diverged tombstone":
				// b forks the thread, so its own delete keeps a tombstone.
				var err error
				if own, err = b.e.ForkThread(ctx, s.t, ForkOptions{Author: "bea"}); err != nil {
					t.Fatal(err)
				}
				if how == "diverged tombstone" {
					create(t, b.e, CreateOptions{Repo: b.repo})
					cob := mount(t, b.e, MountOptions{Worktree: s.w, Dir: filepath.Join(t.TempDir(), "cob")}).Path
					b.work(t, s.t, cob, "b.txt", "b\n")
				}
				if _, err := b.e.DeleteThread(ctx, s.t, true); err != nil {
					t.Fatal(err)
				}
				if w, _ := b.e.Worktree(s.w); w == nil || !w.Tombstone {
					t.Fatalf("b's copy isn't a tombstone: %+v", w)
				}
			}
			a.work(t, s.t, s.co, "two.txt", "two\n")
			s.fork(t)
			a.push(t)
			s.tombstone(t)

			pull := func() error {
				_, err := b.e.RemotePull(ctx, "shared", PullOptions{})
				return err
			}
			switch how {
			case "tombstone":
				// A prefix of the frozen history: it takes the rest.
				if err := pull(); err != nil {
					t.Fatalf("pull: %v", err)
				}
				isLocalTombstone(t, b, s.w, a)
				if _, err := b.e.Thread(own.Thread.ID); err != nil {
					t.Fatal(err)
				}
			case "diverged tombstone":
				ref := refusal(t, pull())
				if len(ref.Tombstoned) != 1 || !strings.Contains(ref.Tombstoned[0], s.wk) || !strings.Contains(ref.Tombstoned[0], "a tombstone here") {
					t.Fatalf("refusal: %+v", ref)
				}
				if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
					t.Fatal("a journal was written")
				}
				// What doesn't need it still comes, by a selection.
				if _, err := b.e.Thread(s.f); err == nil {
					t.Fatal("the fork is here")
				}
			default:
				ref := refusal(t, pull())
				if len(ref.Tombstoned) != 1 || !strings.Contains(ref.Tombstoned[0], s.wk) || !strings.Contains(ref.Tombstoned[0], s.fwk) || !strings.Contains(ref.Tombstoned[0], "a live copy") {
					t.Fatalf("refusal: %+v", ref)
				}
				if _, err := os.Stat(b.e.s.PullPendingPath()); err == nil {
					t.Fatal("a journal was written")
				}
				before, _ := b.e.Worktree(s.w)
				owner := s.t
				if how == "detached" {
					if before.Owner != "" {
						t.Fatalf("owner %q", before.Owner)
					}
					tc, err := b.e.CreateThread(ctx, ThreadOptions{Prompt: "to delete", Author: "bea", Worktree: s.w})
					if err != nil {
						t.Fatal(err)
					}
					owner = tc.Thread.ID
				}
				if _, err := b.e.DeleteThread(ctx, owner, true); err != nil {
					t.Fatal(err)
				}
				if err := pull(); err != nil {
					t.Fatalf("pull after the local delete: %v", err)
				}
				isLocalTombstone(t, b, s.w, a)
				if _, err := b.e.Thread(s.f); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestRemoteTombstoneCovered: a live copy that holds the frozen history
// serves what a pull needs of it, and stays live.
func TestRemoteTombstoneCovered(t *testing.T) {
	a, b, _ := twoMachines(t)
	s := &tombScene{a: a, b: b}
	s.w, s.t, s.co = a.start(t)
	a.work(t, s.t, s.co, "one.txt", "one\n")
	a.push(t)
	b.pull(t)
	s.fork(t)
	a.push(t)
	s.tombstone(t)
	b.pull(t)
	if w, _ := b.e.Worktree(s.w); w.Tombstone || w.Owner != s.t {
		t.Fatalf("b's copy: %+v", w)
	}
	if _, err := b.e.Thread(s.f); err != nil {
		t.Fatal(err)
	}
	// --apply-deletes does here what the remote did: the thread goes,
	// its worktree stays as a tombstone.
	res := b.applyDeletes(t, false)
	if len(res.Kept) != 0 || len(res.Applied) != 1 || !slices.Equal(res.Applied[0].Tombstoned, []string{s.w}) {
		t.Fatalf("applied %+v, kept %+v", res.Applied, res.Kept)
	}
	gone(t, b, s.t)
	isLocalTombstone(t, b, s.w, a)
}

// TestRemoteTombstoneInterrupted: the delete's one step, and each step
// of the pull that imports a tombstone.
func TestRemoteTombstoneInterrupted(t *testing.T) {
	t.Run("remote-delete-gen", func(t *testing.T) {
		onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
			ctx := context.Background()
			s := newTombScene(t, a, b)
			a.e.step = func(name string) error {
				if name == "remote-delete-gen" {
					return errors.New("stop")
				}
				return nil
			}
			if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{s.t}, Tombstone: true}); err == nil {
				t.Fatal("delete didn't stop")
			}
			a.e.step = nil
			// The generation is there: every machine reads the tombstone.
			c := fresh()
			c.pull(t)
			isLocalTombstone(t, c, s.w, a)
			if _, err := a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{s.t}, Tombstone: true}); !errors.Is(err, ErrDeletedOnRemote) {
				t.Fatalf("delete again: %v", err)
			}
			a.work(t, s.f, s.cof, "on.txt", "on\n")
			a.push(t)
			c.pull(t)
			checkRemote(t, a, false)
		})
	})
	for _, step := range []string{"remote-pull-staged", "remote-pull-spool", "remote-pull-blobs", "remote-pull-journal", "remote-pull-append", "remote-pull-docs", "remote-pull-receipt", "remote-pull-clear", "remote-pull-unstage"} {
		t.Run(step, func(t *testing.T) {
			onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
				ctx := context.Background()
				s := newTombScene(t, a, b)
				s.tombstone(t)
				a.remoteGC(t, RemoteGCOptions{})
				c := fresh()
				c.e.step = func(name string) error {
					if name == step {
						return errors.New("stop")
					}
					return nil
				}
				if _, err := c.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
					t.Fatal("pull didn't stop")
				}
				c.e.step = nil
				c.pull(t)
				if _, err := os.Stat(c.e.s.PullPendingPath()); err == nil {
					t.Fatal("journal left")
				}
				isLocalTombstone(t, c, s.w, a)
				if _, err := c.e.Thread(s.f); err != nil {
					t.Fatal(err)
				}
				if again := c.pull(t); !again.UpToDate {
					t.Fatalf("pull again: %+v", again)
				}
			})
		})
	}
}

// TestRemoteTombstoneGCCompact: gc and compaction over a state with a
// tombstone, each step interrupted, one of the tombstone's keys at a
// rehomed location; and the format-4 gate once the delete's generation
// is gone.
func TestRemoteTombstoneGCCompact(t *testing.T) {
	for _, step := range []string{"", "remote-gc-retire", "remote-gc-delete", "remote-compact-gen", "remote-compact-ckpt", "remote-compact-receipt", "remote-compact-delete"} {
		t.Run("stop at "+step, func(t *testing.T) {
			onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
				ctx := context.Background()
				s := newTombScene(t, a, b)
				r := remoteOf(t, a)
				a.compact(t, RemoteCompactOptions{}) // the fence, of format 3
				fence := freshViewAt(t, a).Fence
				if g, _, _ := readGen(ctx, r, fence); g.Format != RemoteFormat3 {
					t.Fatalf("the fence's format: %d", g.Format)
				}
				// The tombstone's start moves to a rehomed location: a
				// stray copy of its key's bytes can't, so retire it by
				// hand as a gc that found it unreachable would have.
				v := freshViewAt(t, a)
				sk := startKey(s.w)
				data, err := remote.ReadAll(ctx, r, sk)
				if err != nil {
					t.Fatal(err)
				}
				rg := &generation{Format: RemoteFormat2, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now().Add(-48 * time.Hour), Retire: []string{sk}}
				rdata, _ := json.Marshal(rg)
				if created, err := createGen(ctx, r, rg.Gen, rdata); err != nil || !created {
					t.Fatalf("retiring: %v, %v", created, err)
				}
				if _, err := r.PutIfAbsent(ctx, rehomeKey(rg.Gen, sk), strings.NewReader(string(data))); err != nil {
					t.Fatal(err)
				}
				a.pull(t)
				a.work(t, s.f, s.cof, "again.txt", "again\n")
				a.push(t)
				del := s.tombstone(t)

				a.e.step = func(name string) error {
					if name == step && step != "" {
						return errors.New("stop")
					}
					return nil
				}
				_, gerr := a.e.RemoteGC(ctx, "shared", RemoteGCOptions{})
				_, cerr := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{Grace: time.Hour})
				a.e.step = nil
				if step != "" && gerr == nil && cerr == nil {
					t.Fatal("nothing stopped")
				}
				// Whatever stopped, the other machine finishes both.
				b.pull(t)
				b.remoteGC(t, RemoteGCOptions{})
				res := b.compact(t, RemoteCompactOptions{Grace: time.Hour})
				k := res.Checkpoint
				if k <= del.Gen {
					t.Fatalf("the checkpoint %d isn't past the delete %d", k, del.Gen)
				}
				// The delete's generation is gone, and the checkpoint
				// and its generation are of the delete's format: a
				// version that reads format 3 refuses them.
				if got := numbered(t, r, "gen/"); slices.Contains(got, del.Gen) {
					t.Fatalf("generations %v still hold the delete %d", got, del.Gen)
				}
				g, _, err := readGen(ctx, r, k)
				if err != nil || g.Format != RemoteFormat7 || g.Compact == nil {
					t.Fatalf("the compaction generation: %+v, %v", g, err)
				}
				cdata, err := remote.ReadAll(ctx, r, ckptKey(k))
				if err != nil {
					t.Fatal(err)
				}
				var ck struct {
					Format int `json:"format"`
					State  struct {
						Format4    int64                      `json:"format4"`
						Tombstoned map[string]json.RawMessage `json:"tombstoned"`
					} `json:"state"`
				}
				if err := json.Unmarshal(cdata, &ck); err != nil || ck.Format != RemoteFormat7 || ck.State.Format4 != del.Gen || ck.State.Tombstoned[s.wk] == nil {
					t.Fatalf("the checkpoint: format %d, format4 %d, %v", ck.Format, ck.State.Format4, err)
				}
				// The tombstone's start is still at its rehomed location,
				// and a new machine reads it from the checkpoint.
				nv := freshViewAt(t, b)
				if loc := nv.loc(sk); loc != rehomeKey(rg.Gen, sk) {
					t.Fatalf("the start's location: %s", loc)
				}
				c := fresh()
				c.pull(t)
				isLocalTombstone(t, c, s.w, a)
				checkRemote(t, b, true)
				a.pull(t)
				a.work(t, s.f, s.cof, "last.txt", "last\n")
				a.push(t)
				c.pull(t)

				// The fork deleted too: the tombstone goes, and later
				// checkpoints stay of that format.
				out := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{s.f}})
				if !slices.Contains(deletedKeys(out.Objs), s.wk) {
					t.Fatalf("the tombstone stayed: %+v", out.Objs)
				}
				a.remoteGC(t, RemoteGCOptions{})
				res = a.compact(t, RemoteCompactOptions{Grace: time.Hour})
				g, _, err = readGen(ctx, r, res.Checkpoint)
				if err != nil || g.Format != RemoteFormat7 {
					t.Fatalf("the compaction generation after the last tombstone: %+v, %v", g, err)
				}
				cdata, err = remote.ReadAll(ctx, r, ckptKey(res.Checkpoint))
				if err != nil {
					t.Fatal(err)
				}
				ck.State.Tombstoned = nil
				if err := json.Unmarshal(cdata, &ck); err != nil || ck.Format != RemoteFormat7 || len(ck.State.Tombstoned) != 0 {
					t.Fatalf("the checkpoint after: format %d, %v", ck.Format, err)
				}
				for _, key := range payloads(t, r) {
					if strings.HasPrefix(key, s.wk+"/") || strings.HasSuffix(key, "/"+sk) {
						t.Errorf("%s is left", key)
					}
				}
				d := fresh()
				d.pull(t)
				if _, err := d.e.Worktree(s.w); !errors.Is(err, ErrNotFound) {
					t.Fatalf("the tombstone on a new machine: %v", err)
				}
				checkRemote(t, a, true)
			})
		})
	}
}

// freshViewAt reads the remote's state as m does: from its newest
// checkpoint.
func freshViewAt(t *testing.T, m *machine) *remoteView {
	t.Helper()
	rp, err := replay(context.Background(), remoteOf(t, m))
	if err != nil {
		t.Fatal(err)
	}
	return rp.view
}

// TestRemoteTombstoneStaleWriter: a push that read the remote before the
// first format-4 delete loses its number, and reads the tombstone.
func TestRemoteTombstoneStaleWriter(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	s := newTombScene(t, a, b)
	b.pull(t)
	// b records in its copy of the thread, and is about to push when a
	// tombstones.
	create(t, b.e, CreateOptions{Repo: b.repo})
	cob := mount(t, b.e, MountOptions{Worktree: s.w, Dir: filepath.Join(t.TempDir(), "cob")}).Path
	b.work(t, s.t, cob, "b.txt", "b\n")
	done := false
	b.e.step = func(name string) error {
		if name == "remote-push-intent" && !done {
			done = true
			s.tombstone(t)
		}
		return nil
	}
	_, err := b.e.RemotePush(ctx, "shared", PushOptions{})
	b.e.step = nil
	if !errors.Is(err, ErrRemoteAhead) {
		t.Fatalf("the stale push: %v", err)
	}
	b.pull(t)
	p := b.push(t)
	if p.Logs[s.wk] != 0 || p.Logs[s.tk] != 0 || !slices.Contains(p.TombstonedRemote, s.wk) {
		t.Fatalf("push after: %+v", p)
	}
	v := freshView(t, remoteOf(t, a))
	if got := v.Tombstoned[s.wk]; got == nil || len(v.Logs[s.wk]) != 0 {
		t.Fatal("the tombstone took the stale push")
	}
	checkRemote(t, a, false)
}

// TestRemoteTombstoneRestricted: on a restricted remote a kept fork of a
// deleted thread is placed by what the delete recorded for its parent;
// without a record it is out of scope, failing closed.
func TestRemoteTombstoneRestricted(t *testing.T) {
	t.Run("no record", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		ctx := context.Background()
		s := newTombScene(t, a, b)
		// The delete as a version without placements wrote it.
		r := remoteOf(t, a)
		v := freshViewAt(t, a)
		pos := func(lk string) logPos {
			bs := v.Logs[lk]
			return logPos{Batches: len(bs), SHA: bs[len(bs)-1].SHA}
		}
		g := &generation{Format: RemoteFormat4, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(),
			Deleted:    map[string]deletedObject{s.tk: {Logs: map[string]logPos{s.tk: pos(s.tk)}}},
			Tombstoned: map[string]genTombstone{s.wk: {Logs: map[string]logPos{s.wk: pos(s.wk)}, Start: v.Starts[s.w]}}}
		data, _ := json.Marshal(g)
		if created, err := createGen(ctx, r, g.Gen, data); err != nil || !created {
			t.Fatalf("writing the delete: %v, %v", created, err)
		}
		a.pull(t)
		proj := a.project(t, s.fw)
		c := newMachineOn(t, dir, a.repo)
		if _, err := c.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
			t.Fatal(err)
		}
		_, err := c.e.RemotePull(ctx, "only", PullOptions{})
		if ref := refusal(t, err); len(ref.OutOfScope) == 0 || !strings.Contains(ref.OutOfScope[0], s.fk) || !strings.Contains(ref.OutOfScope[0], "deleted on the remote, and the delete didn't record where it belonged") {
			t.Fatalf("restricted pull: %v", err)
		}
		if _, err := c.e.Thread(s.f); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the fork of a deleted parent on a restricted remote: %v", err)
		}
		// On the machine that holds it, a restricted push refuses too.
		if _, err := a.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
			t.Fatal(err)
		}
		a.work(t, s.f, s.cof, "f2.txt", "f2\n")
		_, err = a.e.RemotePush(ctx, "only", PushOptions{})
		var rref *RemoteRefusal
		if !errors.As(err, &rref) && !errors.Is(err, ErrRemoteAhead) {
			t.Fatalf("restricted push: %v", err)
		}
		// The unrestricted configuration goes on.
		if p := a.push(t); p.Logs[s.fk] == 0 {
			t.Fatalf("published %v", p.Logs)
		}
	})
	t.Run("placed", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		ctx := context.Background()
		s := newTombScene(t, a, b)
		proj := a.project(t, s.fw)
		dry := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{s.t}, Tombstone: true, DryRun: true})
		res := s.tombstone(t)
		for _, d := range []*RemoteDeleteResult{dry, res} {
			if len(d.Objs) != 1 || !slices.Equal(d.Objs[0].Placed, []string{proj}) {
				t.Fatalf("the delete's placement (dry run %v): %+v", d.DryRun, d.Objs)
			}
		}
		if v := freshViewAt(t, a); v.Format7 != res.Gen || v.Format4 != res.Gen || !slices.Equal(v.Deleted[s.tk].Placed, []string{proj}) {
			t.Fatalf("the state: format7 %d, format4 %d, %+v", v.Format7, v.Format4, v.Deleted[s.tk])
		}
		if p, _ := a.e.remoteFile("shared", remoteView7File); !fileExists(p) {
			t.Error("no view-7.json")
		}
		// A new machine restricted to the project gets the fork, and
		// the tombstone it replays from.
		c := newMachineOn(t, dir, a.repo)
		if _, err := c.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
			t.Fatal(err)
		}
		if _, err := c.e.RemotePull(ctx, "only", PullOptions{}); err != nil {
			t.Fatalf("restricted pull: %v", err)
		}
		here(t, c, s.f, s.fw)
		gone(t, c, s.t)
		if w, err := c.e.Worktree(s.w); err != nil || !w.Tombstone {
			t.Fatalf("the tombstone there: %+v, %v", w, err)
		}
		// The machine that still holds the deleted parent pushes the
		// fork's new work through its restricted configuration.
		if _, err := a.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
			t.Fatal(err)
		}
		if _, err := a.e.RemotePull(ctx, "only", PullOptions{}); err != nil {
			t.Fatalf("restricted pull where the parent's copy is: %v", err)
		}
		here(t, a, s.t, s.w)
		a.work(t, s.f, s.cof, "f2.txt", "f2\n")
		p, err := a.e.RemotePush(ctx, "only", PushOptions{})
		if err != nil || p.Logs[s.fk] == 0 || p.Logs[s.fwk] == 0 {
			t.Fatalf("restricted push: %+v, %v", p, err)
		}
		if _, err := c.e.RemotePull(ctx, "only", PullOptions{}); err != nil {
			t.Fatalf("restricted pull of the new work: %v", err)
		}
		sameHistoryOf(t, a, c, s.fwk)
		// A fork of the deleted thread made since still can't go.
		f2, err := a.e.ForkThread(ctx, s.t, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.e.RemotePush(ctx, "only", PushOptions{Select: PushSelection{Threads: []string{f2.Thread.ID}}}); err == nil {
			t.Fatal("a new fork of the deleted thread was published")
		}
		// Delete and tombstones are for unrestricted configurations.
		if _, err := a.e.RemoteDelete(ctx, "only", RemoteDeleteOptions{Threads: []string{s.f}, Tombstone: true}); !errors.Is(err, ErrRemoteRestricted) {
			t.Fatalf("delete on a restricted remote: %v", err)
		}

		// The scope's rules for the record, on the new machine.
		db, err := c.e.readLocal()
		if err != nil {
			t.Fatal(err)
		}
		verdict := func(edit func(v *remoteView)) scopeVerdict {
			t.Helper()
			nv := freshViewAt(t, a)
			edit(nv)
			sv, err := newScope(&RemoteConfig{Name: "only", Projects: []string{proj}}, db, nv).thread(s.f)
			if err != nil {
				t.Fatal(err)
			}
			return sv
		}
		del := func(v *remoteView, edit func(d *deletedObject)) {
			d := v.Deleted[s.tk]
			edit(&d)
			v.Deleted[s.tk] = d
		}
		if sv := verdict(func(*remoteView) {}); !sv.in {
			t.Fatalf("the fork is out of scope: %s", sv.why)
		}
		other := "proj_zzzzzzzzzzzz"
		for name, c := range map[string]struct {
			edit func(v *remoteView)
			why  string
		}{
			"another project too": {func(v *remoteView) { del(v, func(d *deletedObject) { d.Placed = []string{proj, other} }) }, "takes only"},
			"no placement":        {func(v *remoteView) { del(v, func(d *deletedObject) { d.Placed = nil }) }, "didn't record"},
			"no proof":            {func(v *remoteView) { del(v, func(d *deletedObject) { d.Proof = nil }) }, "didn't record"},
			"a proof that disagrees": {func(v *remoteView) {
				del(v, func(d *deletedObject) { p := *d.Proof; p.OK = false; d.Proof = &p })
			}, "didn't record"},
			"another fork point on the remote": {func(v *remoteView) {
				d := maps.Clone(v.Docs[s.fk])
				d["parent"] = json.RawMessage(`{"thread":"` + s.t + `","event":999}`)
				v.Docs[s.fk] = d
			}, "deleted on the remote"},
			"joined since, not applied here": {func(v *remoteView) {
				v.Joined = map[string]*viewJoin{proj: {Into: other, Gen: v.Gen}}
			}, "pull to apply the join first"},
		} {
			if sv := verdict(c.edit); sv.in || !strings.Contains(sv.why, c.why) {
				t.Errorf("%s: in %v, %q", name, sv.in, sv.why)
			}
		}
		// A transfer of the fork counts the parent's recorded projects,
		// so a join of one of them is found before the transfer starts.
		nv := freshViewAt(t, a)
		del(nv, func(d *deletedObject) { d.Placed = []string{proj, other} })
		both := &RemoteConfig{Name: "only", Projects: []string{proj, other}}
		for name, sel := range map[string]PushSelection{
			"the fork":    {Threads: []string{s.f}},
			"its project": {Projects: []string{proj}},
			"everything":  {},
		} {
			set, all, err := c.e.transferProjects(db, nv, both, sel, nil, nil)
			if err != nil || all || !set[other] || !set[proj] {
				t.Errorf("a transfer of %s: %v, all %v, %v", name, set, all, err)
			}
		}
		// So does a transfer of a thread below the fork, through a live
		// parent that owns nothing, on the machine that made it (a
		// loop of parents ends).
		leaf, err := a.e.ForkThread(ctx, s.f, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		adb, err := a.e.readLocal()
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range adb.worktrees {
			if w.Owner == s.f {
				w.Owner = ""
			}
		}
		nv = freshViewAt(t, a)
		del(nv, func(d *deletedObject) { d.Placed = []string{proj, other} })
		for k, d := range nv.Docs {
			if docString(d, "owner") == s.f {
				d = maps.Clone(d)
				d["owner"] = json.RawMessage(`""`)
				nv.Docs[k] = d
			}
		}
		set, _, err := a.e.transferProjects(adb, nv, both, PushSelection{Threads: []string{leaf.Thread.ID}}, nil, nil)
		if err != nil || !set[other] {
			t.Errorf("a transfer of a thread below the fork: %v, %v", set, err)
		}
		loop := maps.Clone(nv.Docs[s.fk])
		loop["parent"] = json.RawMessage(`{"thread":"` + leaf.Thread.ID + `","event":1}`)
		nv.Docs[s.fk] = loop
		if _, _, err := a.e.transferProjects(adb, nv, both, PushSelection{Threads: []string{leaf.Thread.ID}}, nil, nil); err != nil {
			t.Errorf("a loop of parents: %v", err)
		}
	})
}

// TestCheckpointEncodingFormat4 pins the bytes of a checkpoint whose
// state holds a tombstone.
func TestCheckpointEncodingFormat4(t *testing.T) {
	h := func(c string) string { return strings.Repeat(c, 64) }
	v := newView()
	v.Gen, v.Fence, v.Format4 = 4, 2, 3
	v.Docs["t/thread_f"] = doc{"parent": json.RawMessage(`{"thread":"thread_t","event":2}`)}
	v.Logs["t/thread_f"] = []viewBatch{{ID: "b_1", SHA: h("1")}}
	v.Deleted = map[string]deletedObject{"t/thread_t": {Gen: 3, Logs: map[string]logPos{"t/thread_t": {Batches: 1, SHA: h("2")}}}}
	v.Tombstoned = map[string]*viewTombstone{"w/wt_w": {
		Doc: doc{"owner": json.RawMessage(`""`), "project": json.RawMessage(`"proj_p"`)}, Gen: 3,
		Logs: map[string][]viewBatch{"w/wt_w": {{ID: "b_2", SHA: h("3")}}}, Start: h("4")}}
	data, err := ckptBytes(v, []string{h("a"), h("b"), h("c")})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"format":4,"gen":4,"history":["` + h("a") + `","` + h("b") + `","` + h("c") + `"],"state":{` +
		`"deleted":{"t/thread_t":{"gen":3,"logs":{"t/thread_t":{"batches":1,"sha256":"` + h("2") + `"}}}},` +
		`"docs":{"t/thread_f":{"parent":{"thread":"thread_t","event":2}}},"fence":2,"format4":3,"gen":4,` +
		`"logs":{"t/thread_f":[{"id":"b_1","sha256":"` + h("1") + `"}]},"starts":{},` +
		`"tombstoned":{"w/wt_w":{"doc":{"owner":"","project":"proj_p"},"gen":3,"logs":{"w/wt_w":[{"id":"b_2","sha256":"` + h("3") + `"}]},"start":"` + h("4") + `"}}}}`
	if string(data) != want {
		t.Fatalf("checkpoint bytes:\n%s\nwant:\n%s", data, want)
	}
	// It reads back to the same state.
	g := &generation{Format: RemoteFormat4, Gen: 4, Compact: &genCompact{Checkpoint: sha(data)}}
	gdata, _ := json.Marshal(g)
	cp, err := parseCheckpoint(4, data, gdata)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := ckptBytes(cp.State, cp.History); err != nil || string(again) != want {
		t.Fatalf("read back: %v\n%s", err, again)
	}
	// A format-3 generation can't name it, nor a format-3 checkpoint
	// hold a tombstone.
	g.Format = RemoteFormat3
	gdata, _ = json.Marshal(g)
	if _, err := parseCheckpoint(4, data, gdata); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("a format-3 generation with a format-4 checkpoint: %v", err)
	}
}

// TestRemoteTombstoneDescendants: a kept fork's parent goes without any
// tombstone, in a format-4 generation, and descendants are listed
// through kept threads and threads deleted earlier.
func TestRemoteTombstoneDescendants(t *testing.T) {
	a, _, _ := twoMachines(t)
	ctx := context.Background()
	top, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "talk", Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	fork := func(of string) string {
		f, err := a.e.ForkThread(ctx, of, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		return f.Thread.ID
	}
	mid := fork(top.Thread.ID)
	leaf := fork(mid)
	a.push(t)
	r := remoteOf(t, a)
	tk, mk, lk := threadKey(top.Thread.ID), threadKey(mid), threadKey(leaf)

	// The middle one first: its child is listed, the generation of
	// format 4 with nothing tombstoned.
	_, err = a.e.RemoteDelete(ctx, "shared", RemoteDeleteOptions{Threads: []string{mid}})
	var ref *RemoteDeleteRefusal
	if !errors.As(err, &ref) || !ref.Tombstone {
		t.Fatalf("plain delete: %v", err)
	}
	res := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{mid}, Tombstone: true})
	if len(res.Tombstoned) != 0 || len(res.Descendants) != 1 || res.Descendants[0].Key != lk || !slices.Equal(res.Descendants[0].Chain, []string{mk}) {
		t.Fatalf("delete of the middle: %+v", res)
	}
	if g, _, _ := readGen(ctx, r, res.Gen); g.Format != RemoteFormat4 || len(g.Tombstoned) != 0 {
		t.Fatalf("generation: %+v", g)
	}
	// Then the top: the leaf descends from it through the deleted
	// middle, which needs no new format (no direct child is kept).
	res = a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{top.Thread.ID}, Tombstone: true})
	if len(res.Descendants) != 1 || res.Descendants[0].Key != lk || !slices.Equal(res.Descendants[0].Chain, []string{mk, tk}) {
		t.Fatalf("delete of the top: %+v", res.Descendants)
	}
	if g, _, _ := readGen(ctx, r, res.Gen); g.Format != RemoteFormat2 {
		t.Fatalf("generation: %+v", g)
	}
	// The leaf goes on publishing, from here and from a new machine.
	if _, err := a.e.AppendMessage(ctx, leaf, MessageOptions{Role: RoleUser, Author: "ashley", Text: "on"}); err != nil {
		t.Fatal(err)
	}
	if p := a.push(t); p.Logs[lk] == 0 || len(p.LeftOut) != 0 {
		t.Fatalf("push: %+v", p)
	}
	c := newMachineOn(t, remoteDirOf(t, a), a.repo)
	c.pull(t)
	if _, err := c.e.AppendMessage(ctx, leaf, MessageOptions{Role: RoleUser, Author: "cy", Text: "and on"}); err != nil {
		t.Fatal(err)
	}
	if p := c.push(t); p.Logs[lk] == 0 || len(p.LeftOut) != 0 {
		t.Fatalf("push from the new machine: %+v", p)
	}
	a.pull(t)
	sameHistoryOf(t, a, c, lk)
}

// sameHistoryOf checks two machines hold the same log of one object.
func sameHistoryOf(t *testing.T, a, b *machine, k string) {
	t.Helper()
	da, err := a.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	db, err := b.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	if len(da.logs[k]) == 0 || len(da.logs[k]) != len(db.logs[k]) || commonPrefix(da.logs[k], asView(db.logs[k])) != len(da.logs[k]) {
		t.Fatalf("%s: %d batches here, %d there", k, len(da.logs[k]), len(db.logs[k]))
	}
}

func asView(bs []localBatch) []viewBatch {
	out := make([]viewBatch, len(bs))
	for i, b := range bs {
		out[i] = viewBatch{ID: b.ID, SHA: b.SHA}
	}
	return out
}

// TestRemoteTombstoneChain: a selected pull that brings a tombstone in
// follows what the tombstone needs in turn, through the selection: here
// the batches of a live worktree this machine holds only the start of.
func TestRemoteTombstoneChain(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		w0, t0, co0 := a.start(t)
		a.push(t)
		b.pull(t) // b's copy of w0 stops here
		a.work(t, t0, co0, "one.txt", "one\n")
		a.work(t, t0, co0, "two.txt", "two\n")
		f1, err := a.e.ForkThread(ctx, t0, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		w1 := f1.Worktrees[0].Worktree
		co1 := mount(t, a.e, MountOptions{Worktree: w1, Dir: filepath.Join(t.TempDir(), "co1")}).Path
		a.work(t, f1.Thread.ID, co1, "mid.txt", "mid\n")
		f2, err := a.e.ForkThread(ctx, f1.Thread.ID, ForkOptions{Author: "ashley"})
		if err != nil {
			t.Fatal(err)
		}
		w2 := f2.Worktrees[0].Worktree
		a.push(t)
		res := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{f1.Thread.ID}, Tombstone: true})
		if !slices.Equal(deletedKeys(res.Tombstoned), []string{worktreeKey(w1)}) {
			t.Fatalf("delete: %+v", res)
		}
		// The leaf by name: the tombstone comes for it, and the first
		// worktree's missing batches for the tombstone.
		pr, err := b.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Threads: []string{f2.Thread.ID}}})
		if err != nil {
			t.Fatalf("selected pull: %v", err)
		}
		isLocalTombstone(t, b, w1, a)
		if !slices.Contains(pr.Imported, worktreeKey(w1)) || pr.Appended[worktreeKey(w0)] == 0 {
			t.Fatalf("pull: imported %v, appended %v", pr.Imported, pr.Appended)
		}
		wf, err := b.e.Worktree(w2)
		if err != nil {
			t.Fatal(err)
		}
		st, err := b.e.StateAt(w1, wf.ForkOrigin.Seq)
		if err != nil {
			t.Fatalf("the leaf's origin doesn't replay: %v", err)
		}
		if _, ok := st.Manifest["two.txt"]; !ok {
			t.Fatal("the origin's state lacks the first worktree's work")
		}
		tw, _ := b.e.Worktree(w1)
		if _, err := b.e.StateAt(w0, tw.ForkOrigin.Seq); err != nil {
			t.Fatalf("the tombstone's origin doesn't replay: %v", err)
		}
		// A new machine, the same selection.
		c := fresh()
		if _, err := c.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Threads: []string{f2.Thread.ID}}}); err != nil {
			t.Fatalf("selected pull on a new machine: %v", err)
		}
		isLocalTombstone(t, c, w1, a)
		if _, err := c.e.StateAt(w0, tw.ForkOrigin.Seq); err != nil {
			t.Fatalf("there, the tombstone's origin doesn't replay: %v", err)
		}
	})
}
