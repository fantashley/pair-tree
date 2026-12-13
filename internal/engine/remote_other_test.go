package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

// stopPullAtJournal leaves b with the journal of a pull from "shared"
// that would bring in a's worktree, which it returns, and a second,
// empty remote "other".
func stopPullAtJournal(t *testing.T, a, b *machine) string {
	t.Helper()
	ctx := context.Background()
	if _, err := b.e.RemoteAdd(ctx, "other", filepath.Join(t.TempDir(), "other")); err != nil {
		t.Fatal(err)
	}
	wt, _, _ := a.start(t)
	a.push(t)
	b.e.step = stepAt("remote-pull-journal", 1)
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("the pull didn't stop")
	}
	b.e.step = nil
	if p, err := b.e.PendingPull(); err != nil || p != "shared" {
		t.Fatalf("pending pull %q %v", p, err)
	}
	return wt
}

// TestRemotePullLeavesAnothersJournal: a manual pull finishes only its
// own remote's interrupted pull. One from another remote refuses, naming
// the remote to pull, and changes nothing.
func TestRemotePullLeavesAnothersJournal(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt := stopPullAtJournal(t, a, b)

	for _, opts := range []PullOptions{{}, {ApplyDeletes: true}, {Fork: true}} {
		_, err := b.e.RemotePull(ctx, "other", opts)
		var pp *PullPendingError
		if !errors.As(err, &pp) || pp.Remote != "shared" || !errors.Is(err, store.ErrPullPending) {
			t.Fatalf("a pull from another remote (%+v): %v", opts, err)
		}
		if p, err := b.e.PendingPull(); err != nil || p != "shared" {
			t.Fatalf("pending pull afterwards %q %v", p, err)
		}
		if b.e.has(wt) {
			t.Fatal("the other remote's pull finished the journal")
		}
	}
	// A dry run finishes nothing either, and still previews.
	if _, err := b.e.RemotePull(ctx, "other", PullOptions{DryRun: true}); err != nil {
		t.Fatalf("a dry run from another remote: %v", err)
	}
	if b.e.has(wt) {
		t.Fatal("a dry run finished the journal")
	}

	if pr := b.pull(t); pr.Recovered != "shared" {
		t.Fatalf("the remote's own pull: %+v", pr)
	}
	if !b.e.has(wt) {
		t.Fatal("the journal wasn't finished")
	}
	if pr, err := b.e.RemotePull(ctx, "other", PullOptions{}); err != nil || pr.Recovered != "" {
		t.Fatalf("the other remote's pull afterwards: %+v %v", pr, err)
	}
}

// TestRemotePullFinishesAnothersAutoJournal: an automatic pull's journal
// is finished by whatever meets it, a manual pull from another remote
// included.
func TestRemotePullFinishesAnothersAutoJournal(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt := stopPullAtJournal(t, a, b)

	// Make the journal an automatic pull's.
	p := b.e.s.PullPendingPath()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]json.RawMessage
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatal(err)
	}
	j["auto"] = json.RawMessage("true")
	if err := b.e.s.WriteJSON(p, j); err != nil {
		t.Fatal(err)
	}
	if got, err := b.e.readJournal(); err != nil || !got.Auto {
		t.Fatalf("journal %+v %v", got, err)
	}

	pr, err := b.e.RemotePull(ctx, "other", PullOptions{})
	if err != nil {
		t.Fatalf("a pull from another remote: %v", err)
	}
	if pr.Recovered != "shared" || !b.e.has(wt) {
		t.Fatalf("the automatic journal wasn't finished: %+v", pr)
	}
}

// TestRemotePullLeavesAnothersJoin: the join a pull from one remote
// started applying is finished by a pull from that remote (or project
// join), never by a pull from another.
func TestRemotePullLeavesAnothersJoin(t *testing.T) {
	for _, finish := range []string{"pull", "project join"} {
		t.Run(finish, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			ctx := context.Background()
			sa := joinedScene(t, a, b, nil)
			a.publishJoin(t, sa.old, sa.canon)
			if _, err := b.e.RemoteAdd(ctx, "other", filepath.Join(t.TempDir(), "other")); err != nil {
				t.Fatal(err)
			}
			b.e.step = stepAt("join-worktree", 1)
			if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
				t.Fatal("the pull didn't stop")
			}
			b.e.step = nil
			if d, _, err := b.e.PendingJoin(); err != nil || d != sa.old {
				t.Fatalf("pending join %q %v", d, err)
			}

			_, err := b.e.RemotePull(ctx, "other", PullOptions{})
			var jp *JoinPendingError
			if !errors.As(err, &jp) || jp.Remote != "shared" || jp.Dropped != sa.old || !errors.Is(err, store.ErrJoinPending) {
				t.Fatalf("a pull from another remote: %v", err)
			}
			if d, _, err := b.e.PendingJoin(); err != nil || d != sa.old {
				t.Fatalf("pending join afterwards %q %v", d, err)
			}
			// Under the join's locks too: a journal that became another
			// remote's after the pull looked.
			if _, err := b.e.JoinProjects(ctx, ProjectJoinOptions{Remote: "other"}); !errors.As(err, &jp) || jp.Remote != "shared" {
				t.Fatalf("finishing only another remote's join: %v", err)
			}

			// And for the same two projects: the other remote's pull
			// found the same join published, and another process's
			// pull from shared wrote the journal before it applied it.
			if _, err := b.e.JoinProjects(ctx, ProjectJoinOptions{A: sa.old, B: sa.canon, Remote: "other"}); !errors.As(err, &jp) || jp.Remote != "shared" {
				t.Fatalf("another remote's join of the same projects: %v", err)
			}
			if d, _, err := b.e.PendingJoin(); err != nil || d != sa.old {
				t.Fatalf("pending join after the refusals %q %v", d, err)
			}

			if finish == "pull" {
				if res := b.pull(t); len(res.Joined) != 1 {
					t.Fatalf("the remote's own pull: %+v", res.Joined)
				}
			} else if _, err := b.e.JoinProjects(ctx, ProjectJoinOptions{}); err != nil {
				t.Fatalf("project join: %v", err)
			}
			if d, _, err := b.e.PendingJoin(); err != nil || d != "" {
				t.Fatalf("pending join at the end %q %v", d, err)
			}
			if _, err := b.e.RemotePull(ctx, "other", PullOptions{}); err != nil {
				t.Fatalf("the other remote's pull afterwards: %v", err)
			}
		})
	}
}

// TestRemotePullLeavesProjectJoin: an interrupted join that project
// join started isn't a pull's to finish, even when the remote published
// the same join: the pull refuses, and project join finishes it.
func TestRemotePullLeavesProjectJoin(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	sa := joinedScene(t, a, b, nil)
	a.publishJoin(t, sa.old, sa.canon)
	b.e.step = stepAt("join-worktree", 1)
	if _, err := b.e.JoinProjects(ctx, ProjectJoinOptions{A: sa.old, B: sa.canon}); err == nil {
		t.Fatal("the join didn't stop")
	}
	b.e.step = nil
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, store.ErrJoinPending) {
		t.Fatalf("a pull under project join's journal: %v", err)
	}
	if _, err := b.e.JoinProjects(ctx, ProjectJoinOptions{A: sa.old, B: sa.canon, Remote: "shared"}); !errors.Is(err, store.ErrJoinPending) {
		t.Fatalf("a pull's join under project join's journal: %v", err)
	}
	if d, _, err := b.e.PendingJoin(); err != nil || d == "" {
		t.Fatalf("pending join %q %v", d, err)
	}
	if _, err := b.e.JoinProjects(ctx, ProjectJoinOptions{}); err != nil {
		t.Fatalf("project join: %v", err)
	}
	b.pull(t)
}
