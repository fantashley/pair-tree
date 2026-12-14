package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

// frozenUnits lists, for each unit, its thread and the worktrees it
// keeps as tombstones.
func frozenUnits(us []DeleteUnit) []string {
	var out []string
	for _, u := range us {
		ws := slices.Clone(u.Tombstoned)
		slices.Sort(ws)
		out = append(out, u.Thread+"~"+strings.Join(ws, ","))
	}
	slices.Sort(out)
	return out
}

// TestRemoteApplyTombstone: a thread the remote deleted with
// --tombstone goes here too, and its worktree stays as a tombstone the
// kept fork replays from.
func TestRemoteApplyTombstone(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		s := newTombScene(t, a, b)
		b.pull(t)
		s.tombstone(t)

		// A plain pull changes nothing here.
		b.pull(t)
		here(t, b, s.t, s.w)
		if w, err := b.e.Worktree(s.w); err != nil || w.Tombstone || w.Owner != s.t {
			t.Fatalf("before: %+v, %v", w, err)
		}

		dry := b.applyDeletes(t, true)
		if got, want := frozenUnits(dry.Applied), []string{s.t + "~" + s.w}; !slices.Equal(got, want) || len(dry.Kept) != 0 {
			t.Fatalf("dry run: %v, want %v (kept %+v)", got, want, dry.Kept)
		}
		wantUnits(t, "dry run removes", dry.Applied, s.tk)
		here(t, b, s.t, s.w)
		if w, _ := b.e.Worktree(s.w); w.Tombstone {
			t.Fatal("the dry run wrote a tombstone")
		}

		res := b.applyDeletes(t, false)
		if got, want := frozenUnits(res.Applied), []string{s.t + "~" + s.w}; !slices.Equal(got, want) {
			t.Fatalf("applied: %v, want %v", got, want)
		}
		gone(t, b, s.t)
		isLocalTombstone(t, b, s.w, a)
		here(t, b, s.f, s.fw)
		if _, err := os.Stat(b.e.s.PullPendingPath()); !os.IsNotExist(err) {
			t.Fatalf("the journal is left: %v", err)
		}
		// Nothing more to apply.
		if res := b.applyDeletes(t, false); len(res.Applied)+len(res.Kept) != 0 {
			t.Fatalf("again: %+v", res)
		}
		// The fork still replays from the tombstone, and work goes on.
		if want, got := headOf(t, a.e, s.fw), headOf(t, b.e, s.fw); want.Seq != got.Seq || !manifestsEqual(want.Manifest, got.Manifest) {
			t.Fatalf("the fork's head here: seq %d, want %d", got.Seq, want.Seq)
		}
		if _, err := b.e.AppendMessage(ctx, s.f, MessageOptions{Role: RoleUser, Author: "bea", Text: "on"}); err != nil {
			t.Fatal(err)
		}
		b.push(t)
		a.pull(t)
		c := fresh()
		c.pull(t)
		here(t, c, s.f, s.fw)
		isLocalTombstone(t, c, s.w, a)
		sameHistoryOf(t, b, c, s.wk)
		// A local delete of the fork removes the tombstone nothing
		// reaches any more, as for any tombstone.
		if _, err := b.e.DeleteThread(ctx, s.f, true); err != nil {
			t.Fatal(err)
		}
		gone(t, b, s.f, s.fw, s.w)
	})
}

// TestRemoteApplyTombstoneKept: the unit stays whole when the copy isn't
// what the remote froze, or something here the remote doesn't hold
// needs the thread.
func TestRemoteApplyTombstoneKept(t *testing.T) {
	t.Run("behind", func(t *testing.T) {
		a, b, _ := twoMachines(t)
		s := newTombScene(t, a, b)
		b.pull(t) // b's copy stops here, with what the fork needs
		a.work(t, s.t, s.co, "three.txt", "three\n")
		a.push(t)
		s.tombstone(t)
		res := b.applyDeletes(t, false)
		why := keptWhy(t, res, s.tk)
		if !strings.Contains(why, s.wk+" has other history than the remote's tombstone") {
			t.Fatalf("why: %s", why)
		}
		here(t, b, s.t, s.w)
		if w, _ := b.e.Worktree(s.w); w.Tombstone || w.Owner != s.t {
			t.Fatalf("the copy changed: %+v", w)
		}
	})
	t.Run("recorded since", func(t *testing.T) {
		a, b, _ := twoMachines(t)
		ctx := context.Background()
		s := newTombScene(t, a, b)
		b.pull(t)
		s.tombstone(t)
		if _, err := b.e.AppendMessage(ctx, s.t, MessageOptions{Role: RoleUser, Author: "bea", Text: "still here"}); err != nil {
			t.Fatal(err)
		}
		res := b.applyDeletes(t, false)
		if why := keptWhy(t, res, s.tk); !strings.Contains(why, "has history the remote didn't delete") {
			t.Fatalf("why: %s", why)
		}
		here(t, b, s.t, s.w)
		if w, _ := b.e.Worktree(s.w); w.Tombstone {
			t.Fatal("a kept unit's worktree became a tombstone")
		}
	})
	t.Run("checkout", func(t *testing.T) {
		a, b, _ := twoMachines(t)
		s := newTombScene(t, a, b)
		b.pull(t)
		s.tombstone(t)
		// The deleting machine has a checkout of the worktree.
		a.pull(t)
		res := a.applyDeletes(t, false)
		if why := keptWhy(t, res, s.tk); !strings.Contains(why, s.wk+" has a checkout at") {
			t.Fatalf("why: %s", why)
		}
		here(t, a, s.t, s.w)
	})
	t.Run("local fork", func(t *testing.T) {
		a, b, _ := twoMachines(t)
		ctx := context.Background()
		s := newTombScene(t, a, b)
		b.pull(t)
		s.tombstone(t)
		// A fork only this machine has: the remote doesn't hold it as a
		// fork of the thread, so its parent stays here.
		g, err := b.e.ForkThread(ctx, s.t, ForkOptions{Author: "bea"})
		if err != nil {
			t.Fatal(err)
		}
		res := b.applyDeletes(t, false)
		why := keptWhy(t, res, s.tk)
		if !strings.Contains(why, threadKey(g.Thread.ID)+" is a fork of "+s.tk) {
			t.Fatalf("why: %s", why)
		}
		// The published fork's parent alone wouldn't have kept it.
		if strings.Contains(why, s.fk+" is a fork of") {
			t.Fatalf("the published fork keeps it: %s", why)
		}
		here(t, b, s.t, s.w)
		if _, err := b.e.DeleteThread(ctx, g.Thread.ID, true); err != nil {
			t.Fatal(err)
		}
		res = b.applyDeletes(t, false)
		if got := frozenUnits(res.Applied); !slices.Equal(got, []string{s.t + "~" + s.w}) {
			t.Fatalf("applied: %v (kept %+v)", got, res.Kept)
		}
		gone(t, b, s.t)
		isLocalTombstone(t, b, s.w, a)
	})
}

// TestRemoteApplyTombstoneInterrupted: an apply that makes a tombstone
// is finished from its journal wherever it stopped, and a version that
// only knows removals can't read that journal.
func TestRemoteApplyTombstoneInterrupted(t *testing.T) {
	for _, step := range []string{"remote-apply-plan", "remote-apply-journal", "remote-apply-tombstone", "remote-apply-remove", "remote-apply-done", "remote-apply-clear"} {
		t.Run(step, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			s := newTombScene(t, a, b)
			b.pull(t)
			s.tombstone(t)
			stopAtStep(b, step)
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{ApplyDeletes: true}); err == nil {
				t.Fatal("the apply didn't stop")
			}
			b.e.step = nil
			if step == "remote-apply-plan" {
				here(t, b, s.t, s.w)
				b.applyDeletes(t, false)
			} else {
				_, err := b.e.AppendMessage(ctx, s.f, MessageOptions{Role: RoleUser, Author: "bea", Text: "hi"})
				if !errors.Is(err, store.ErrPullPending) {
					t.Fatalf("append: %v", err)
				}
				data, err := os.ReadFile(b.e.s.PullPendingPath())
				if err != nil {
					t.Fatal(err)
				}
				// What a version with removals only checks, and one
				// from before the apply.
				var marks struct {
					Logs string `json:"logs"`
					Op   string `json:"op"`
				}
				if err := json.Unmarshal(data, &marks); err != nil || marks.Logs != opApplyTombstones || marks.Op != opApplyTombstones {
					t.Fatalf("journal marks: %+v, %v", marks, err)
				}
				var j pullJournal
				if err := json.Unmarshal(data, &j); err != nil || len(j.Tombstone) != 1 || j.Tombstone[0].Key != s.wk || !slices.Equal(j.Remove, []string{s.tk}) {
					t.Fatalf("journal: %+v, %v", j, err)
				}
				res := b.pull(t)
				if res.Recovered != "shared" {
					t.Fatalf("recovered %q", res.Recovered)
				}
			}
			gone(t, b, s.t)
			isLocalTombstone(t, b, s.w, a)
			here(t, b, s.f, s.fw)
			if _, err := os.Stat(b.e.s.PullPendingPath()); !os.IsNotExist(err) {
				t.Fatalf("the journal is left: %v", err)
			}
			if _, err := b.e.AppendMessage(ctx, s.f, MessageOptions{Role: RoleUser, Author: "bea", Text: "hi"}); err != nil {
				t.Fatal(err)
			}
			b.push(t)
		})
	}
}

// A journal whose marks don't agree with what it carries is refused.
func TestApplyJournalMarks(t *testing.T) {
	for name, data := range map[string]string{
		"tombstones under the old mark": `{"remote":"shared","op":"apply-deletes","logs":"apply-deletes","remove":["t/thread_a"],"tombstone":[{"key":"w/wt_a","doc":{}}]}`,
		"marks that differ":             `{"remote":"shared","op":"apply-deletes","logs":"apply-deletes-tombstones","remove":["t/thread_a"]}`,
		"the new mark with no document": `{"remote":"shared","op":"apply-deletes-tombstones","logs":"apply-deletes-tombstones","remove":["t/thread_a"]}`,
		"an unknown mark":               `{"remote":"shared","op":"apply-more","logs":"apply-more"}`,
	} {
		var j pullJournal
		if err := json.Unmarshal([]byte(data), &j); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	var j pullJournal
	if err := json.Unmarshal([]byte(`{"remote":"shared","op":"apply-deletes","logs":"apply-deletes","remove":["t/thread_a"]}`), &j); err != nil || j.Op != opApplyDeletes {
		t.Fatalf("a removal-only journal: %+v, %v", j, err)
	}
}

// TestRemoteApplyTombstoneSource: a worktree that becomes a tombstone
// still needs what it replays from: a unit that would remove that
// source stays. (A remote that freezes a worktree freezes its sources
// too, so the state is made by hand here.)
func TestRemoteApplyTombstoneSource(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	s := newTombScene(t, a, b)
	// The thread owns its worktree and one forked from it; a second
	// fork of the thread then needs both.
	if _, _, err := a.e.Detach(ctx, s.fw, s.f); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.e.Attach(ctx, s.fw, s.t); err != nil {
		t.Fatal(err)
	}
	g, err := a.e.ForkThread(ctx, s.t, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	b.pull(t)
	res := s.tombstone(t)
	if got := deletedKeys(res.Tombstoned); !slices.Equal(got, []string{s.wk, s.fwk}) && !slices.Equal(got, []string{s.fwk, s.wk}) {
		t.Fatalf("tombstoned: %v", got)
	}
	b.pull(t)
	view := freshView(t, remoteOf(t, b))
	// As the remote is, the unit applies, both worktrees frozen.
	applied, kept, err := b.e.planApply(view, nil)
	if err != nil || len(kept) != 0 || len(applied) != 1 || len(applied[0].Tombstoned) != 2 {
		t.Fatalf("plan: applied %+v, kept %+v, %v", applied, kept, err)
	}
	// With the source deleted instead of frozen, it would be removed
	// from under the tombstone that replays from it.
	tb := view.Tombstoned[s.wk]
	delete(view.Tombstoned, s.wk)
	pos := map[string]logPos{}
	for lk, bs := range tb.Logs {
		pos[lk] = logPos{Batches: len(bs)}
		if len(bs) > 0 {
			pos[lk] = logPos{Batches: len(bs), SHA: bs[len(bs)-1].SHA}
		}
	}
	was := maps.Clone(tb.Doc)
	was["owner"], _ = json.Marshal(s.t)
	view.Deleted[s.wk] = deletedObject{Gen: tb.Gen, Logs: pos, Start: tb.Start,
		Proof: &deletedProof{OK: true, Logs: tb.Logs, Start: tb.Start, Doc: was}}
	applied, kept, err = b.e.planApply(view, nil)
	if err != nil || len(applied) != 0 || len(kept) != 1 {
		t.Fatalf("plan: applied %+v, kept %+v, %v", applied, kept, err)
	}
	why := strings.Join(kept[0].Why, "; ")
	if !strings.Contains(why, "needed: "+s.fwk+" is forked from "+s.wk) {
		t.Fatalf("why: %s", why)
	}
	_ = g
}
