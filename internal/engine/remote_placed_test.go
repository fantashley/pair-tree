package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPlacedGenerationRules: what the state accepts of a delete that
// records a placement, and what a checkpoint may hold of one.
func TestPlacedGenerationRules(t *testing.T) {
	a, b, _ := twoMachines(t)
	s := newTombScene(t, a, b)
	proj := a.project(t, s.fw)
	base := freshViewAt(t, a)
	pos := func(lk string) logPos {
		bs := base.Logs[lk]
		return logPos{Batches: len(bs), SHA: bs[len(bs)-1].SHA}
	}
	apply := func(edit func(g *generation)) (*remoteView, error) {
		v := base.clone()
		g := &generation{Format: RemoteFormat7, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(),
			Deleted:    map[string]deletedObject{s.tk: {Logs: map[string]logPos{s.tk: pos(s.tk)}, Placed: []string{proj}}},
			Tombstoned: map[string]genTombstone{s.wk: {Logs: map[string]logPos{s.wk: pos(s.wk)}, Start: base.Starts[s.w]}}}
		edit(g)
		return v, v.apply(g, strings.Repeat("a", 64))
	}
	v, err := apply(func(*generation) {})
	if err != nil || v.Format7 != v.Gen || v.Format4 != v.Gen || v.ckptFormat() != RemoteFormat7 {
		t.Fatalf("a sound placing delete: %v, format7 %d, format4 %d", err, v.Format7, v.Format4)
	}
	if ps, ok := v.placedOf(s.t); !ok || !slices.Equal(ps, []string{proj}) || !v.placedSound() {
		t.Fatalf("the placement: %v, %v", ps, ok)
	}
	placed := func(ps ...string) func(g *generation) {
		return func(g *generation) {
			d := g.Deleted[s.tk]
			d.Placed = ps
			g.Deleted[s.tk] = d
		}
	}
	for name, edit := range map[string]func(g *generation){
		"in format 4":       func(g *generation) { g.Format = RemoteFormat4 },
		"in format 2":       func(g *generation) { g.Format, g.Tombstoned = RemoteFormat2, nil },
		"format 7, nothing": placed(),
		"unsorted":          placed("proj_zzzzzzzzzzzz", proj),
		"twice":             placed(proj, proj),
		"not a project":     placed("wt_aaaaaaaaaaaa"),
		"on a worktree": func(g *generation) {
			g.Tombstoned = nil
			g.Deleted[s.wk] = deletedObject{Logs: map[string]logPos{s.wk: pos(s.wk)}, Start: base.Starts[s.w], Placed: []string{proj}}
		},
	} {
		if _, err := apply(edit); !errors.Is(err, ErrRemoteChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Compactions after it are of format 7, and its checkpoint carries
	// the placement.
	c := v.clone()
	c.Fence, c.Gen = 1, v.Gen+1
	history := make([]string, c.Gen-1)
	for i := range history {
		history[i] = strings.Repeat("a", 64)
	}
	data, err := ckptBytes(c, history)
	if err != nil || !strings.Contains(string(data), `"placed":["`+proj+`"]`) || !strings.Contains(string(data), `"format":7`) || !strings.Contains(string(data), `"format7":`) {
		t.Fatalf("the checkpoint: %v\n%s", err, data)
	}
	// It reads back; with the mark negative, as a checkpoint of an
	// earlier format, it doesn't.
	parse := func(data []byte, format int) error {
		g := &generation{Format: format, Gen: c.Gen, Compact: &genCompact{Checkpoint: sha(data)}}
		gdata, _ := json.Marshal(g)
		_, err := parseCheckpoint(c.Gen, data, gdata)
		return err
	}
	if err := parse(data, RemoteFormat7); err != nil {
		t.Fatalf("reading the checkpoint back: %v", err)
	}
	neg := strings.Replace(string(data), fmt.Sprintf(`"format7":%d`, c.Format7), `"format7":-1`, 1)
	neg = strings.Replace(neg, `"format":7`, `"format":4`, 1)
	if neg == string(data) || !strings.Contains(neg, `"placed"`) {
		t.Fatalf("the doctored checkpoint:\n%s", neg)
	}
	if err := parse([]byte(neg), RemoteFormat4); !errors.Is(err, ErrRemoteChanged) {
		t.Errorf("a format-4 checkpoint with a negative format-7 mark and a placement: %v", err)
	}
	for _, f := range []int{RemoteFormat4, RemoteFormat6, RemoteFormat7} {
		g := &generation{Format: f, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(), Compact: &genCompact{Checkpoint: strings.Repeat("c", 64)}}
		if err := v.clone().apply(g, strings.Repeat("b", 64)); (f == RemoteFormat7) != (err == nil) {
			t.Errorf("a compaction of format %d after a placing delete: %v", f, err)
		}
	}
	// A checkpoint's state can't hold a placement without the format's
	// mark, on a worktree, or malformed.
	for name, edit := range map[string]func(v *remoteView){
		"no format 7":     func(v *remoteView) { v.Format7 = 0 },
		"a negative mark": func(v *remoteView) { v.Format7 = -1 },
		"before it":       func(v *remoteView) { v.Format7 = v.Gen + 1 },
		"malformed": func(v *remoteView) {
			d := v.Deleted[s.tk]
			d.Placed = []string{"nope"}
			v.Deleted[s.tk] = d
		},
		"on a worktree": func(v *remoteView) {
			v.Deleted[s.fwk] = deletedObject{Gen: v.Gen, Placed: []string{proj}}
		},
	} {
		bad := v.clone()
		edit(bad)
		if bad.placedSound() {
			t.Errorf("%s passes", name)
		}
	}
}

// TestRemotePlacedChain: a delete places a thread through a parent an
// earlier delete placed, and a thread tied to nothing isn't placed.
func TestRemotePlacedChain(t *testing.T) {
	a, _, dir := twoMachines(t)
	ctx := context.Background()
	w0, t0, co0 := a.start(t)
	a.work(t, t0, co0, "one.txt", "one\n")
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
	// A conversation with no worktree, and its fork.
	bare, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "just talk", Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.ForkThread(ctx, bare.Thread.ID, ForkOptions{Author: "ashley"}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	proj := a.project(t, w0)

	first := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{t0}, Tombstone: true})
	if len(first.Objs) != 1 || !slices.Equal(first.Objs[0].Placed, []string{proj}) {
		t.Fatalf("the first delete: %+v", first.Objs)
	}
	// The second thread's own events and its parent's record place it.
	second := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{f1.Thread.ID}, Tombstone: true})
	if len(second.Objs) != 1 || !slices.Equal(second.Objs[0].Placed, []string{proj}) {
		t.Fatalf("the second delete: %+v", second.Objs)
	}
	// Tied to no project: no placement, and the delete keeps the
	// format it had before placements.
	third := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{bare.Thread.ID}, Tombstone: true})
	if len(third.Objs) != 1 || third.Objs[0].Placed != nil {
		t.Fatalf("the third delete: %+v", third.Objs)
	}
	if g, _, err := readGen(ctx, remoteOf(t, a), third.Gen); err != nil || g.Format != RemoteFormat4 {
		t.Fatalf("the third delete's generation: %+v, %v", g, err)
	}
	// A machine restricted to the project gets the leaf, through both
	// tombstones.
	c := newMachineOn(t, dir, a.repo)
	if _, err := c.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.RemotePull(ctx, "only", PullOptions{}); err != nil {
		t.Fatalf("restricted pull: %v", err)
	}
	here(t, c, f2.Thread.ID, f2.Worktrees[0].Worktree)
	if want, got := headOf(t, a.e, f2.Worktrees[0].Worktree), headOf(t, c.e, f2.Worktrees[0].Worktree); want.Seq != got.Seq || !manifestsEqual(want.Manifest, got.Manifest) {
		t.Fatalf("the leaf's head there: seq %d, want %d", got.Seq, want.Seq)
	}
	checkRemote(t, a, false)
}

// TestRemotePlacedBareAncestor: a deleted thread whose own parent is
// tied to no project isn't placed, whatever it is tied to itself: a
// restricted remote left its forks out before the delete, and does
// after it.
func TestRemotePlacedBareAncestor(t *testing.T) {
	a, _, dir := twoMachines(t)
	ctx := context.Background()
	w0, t0, co0 := a.start(t)
	a.work(t, t0, co0, "one.txt", "one\n")
	bare, err := a.e.CreateThread(ctx, ThreadOptions{Prompt: "just talk", Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	mid, err := a.e.ForkThread(ctx, bare.Thread.ID, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	// The fork of the bare thread takes the worktree over.
	if _, _, err := a.e.Detach(ctx, w0, t0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.e.Attach(ctx, w0, mid.Thread.ID); err != nil {
		t.Fatal(err)
	}
	a.work(t, mid.Thread.ID, co0, "two.txt", "two\n")
	kid, err := a.e.ForkThread(ctx, mid.Thread.ID, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	proj := a.project(t, w0)
	db, err := a.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &RemoteConfig{Name: "only", Projects: []string{proj}}
	if sv, err := newScope(cfg, db, freshViewAt(t, a)).thread(kid.Thread.ID); err != nil || sv.in {
		t.Fatalf("before the delete: in %v, %v", sv.in, err)
	}
	res := a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{mid.Thread.ID}, Tombstone: true})
	if len(res.Objs) != 1 || res.Objs[0].Placed != nil {
		t.Fatalf("the delete placed a thread whose parent is tied to nothing: %+v", res.Objs)
	}
	if g, _, err := readGen(ctx, remoteOf(t, a), res.Gen); err != nil || g.Format != RemoteFormat4 {
		t.Fatalf("the delete's generation: %+v, %v", g, err)
	}
	if sv, err := newScope(cfg, db, freshViewAt(t, a)).thread(kid.Thread.ID); err != nil || sv.in {
		t.Fatalf("after the delete: in %v, %v", sv.in, err)
	}
	c := newMachineOn(t, dir, a.repo)
	if _, err := c.e.RemoteAdd(ctx, "only", dir, proj); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.RemotePull(ctx, "only", PullOptions{}); err == nil {
		t.Fatal("a restricted pull took the fork")
	}
	if _, err := c.e.Thread(kid.Thread.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the fork there: %v", err)
	}
}
