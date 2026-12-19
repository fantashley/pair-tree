package engine

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

func (m *machine) publishJoin(t *testing.T, dropped, survivor string) *RemoteJoinPublished {
	t.Helper()
	res, err := m.e.RemotePublishJoin(context.Background(), "shared", dropped, survivor, RemotePublishJoinOptions{})
	if err != nil {
		t.Fatalf("publish-join %s %s: %v", dropped, survivor, err)
	}
	return res
}

// liveProjects returns the IDs of the projects a machine holds.
func (m *machine) liveProjects(t *testing.T) []string {
	t.Helper()
	db, err := m.e.readLocal()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for id := range db.projects {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (m *machine) view(t *testing.T) *remoteView {
	t.Helper()
	ctx := context.Background()
	cfg, err := m.e.Remote("shared")
	if err != nil {
		t.Fatal(err)
	}
	r, err := m.e.openRemote(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	v, err := m.e.loadView(ctx, "shared", r, m.receipt(t))
	if err != nil {
		t.Fatal(err)
	}
	v = v.clone()
	if _, err := fetchGens(ctx, r, v); err != nil {
		t.Fatal(err)
	}
	return v
}

// joinedScene: a has two projects of one repository with an alias
// each, b has pulled both (late then runs); a joins them and pushes the
// survivor.
func joinedScene(t *testing.T, a, b *machine, late func(*dupScene)) *dupScene {
	t.Helper()
	sa := duplicate(t, a)
	addAlias(t, a, sa.old, alias("c1", "a"))
	addAlias(t, a, sa.canon, alias("c9", "a"))
	a.push(t)
	b.pull(t)
	if late != nil {
		late(sa)
	}
	a.join(t, sa.old, sa.canon)
	a.push(t)
	return sa
}

// TestRemotePublishJoin: a join published to a remote is applied by a
// machine holding both projects, and a fresh machine's pull yields one
// live project.
func TestRemotePublishJoin(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		// b records an alias under the dropped ID before a joins, which a
		// never pulls: the publication puts it under the survivor's log.
		sa := joinedScene(t, a, b, func(sa *dupScene) {
			addAlias(t, b, sa.old, alias("c2", "b"))
			b.pushSel(t, PushSelection{Projects: []string{sa.old}})
		})

		st, err := a.e.RemoteStatus(ctx, "shared")
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Joins) != 0 || len(st.Unpublished) != 1 || st.Unpublished[0].Dropped != sa.old || st.Unpublished[0].Into != sa.canon {
			t.Fatalf("status before: joins %+v, unpublished %+v", st.Joins, st.Unpublished)
		}
		dry, err := a.e.RemotePublishJoin(ctx, "shared", sa.old, sa.canon, RemotePublishJoinOptions{DryRun: true})
		if err != nil || dry.Gen != 0 || dry.AliasBatches != 1 || dry.AliasSkipped != 1 {
			t.Fatalf("dry run: %+v %v", dry, err)
		}
		before := a.view(t).Gen
		res := a.publishJoin(t, sa.old, sa.canon)
		if res.Gen != before+1 || res.Already || res.AliasBatches != 1 || res.AliasSkipped != 1 {
			t.Fatalf("published: %+v (remote was at %d)", res, before)
		}
		v := a.view(t)
		if j := v.Joined[sa.old]; j == nil || j.Into != sa.canon || j.Gen != res.Gen || v.Format5 != res.Gen {
			t.Fatalf("the remote's joins: %+v, format5 %d", v.Joined, v.Format5)
		}
		if _, ok := v.Docs[projectKey(sa.old)]; ok || len(v.Logs[aliasesKey(sa.old)]) != 0 {
			t.Fatalf("the dropped project is still on the remote")
		}
		if again := a.publishJoin(t, sa.old, sa.canon); !again.Already || again.Gen != 0 {
			t.Fatalf("published again: %+v", again)
		}
		rec := a.receipt(t)
		if read, _ := rec.readTo(); read != res.Gen || rec.Gen >= res.Gen {
			t.Fatalf("receipt after: pulled %d, read %d", rec.Gen, read)
		}
		st, err = a.e.RemoteStatus(ctx, "shared")
		if err != nil || len(st.Unpublished) != 0 || len(st.Joins) != 1 || !st.Joins[0].Applied {
			t.Fatalf("status after: %+v %v", st, err)
		}

		// b holds both projects: a push refuses, its pull joins them.
		if _, err := b.e.RemotePush(ctx, "shared", PushOptions{}); !errors.Is(err, ErrJoinUnapplied) {
			t.Fatalf("b's push: %v", err)
		}
		st, err = b.e.RemoteStatus(ctx, "shared")
		if err != nil || len(st.Joins) != 1 || st.Joins[0].Applied {
			t.Fatalf("b's status: %+v %v", st, err)
		}
		pd, err := b.e.RemotePull(ctx, "shared", PullOptions{DryRun: true})
		if err != nil || !pd.JoinFirst || len(pd.Joined) != 1 || pd.Joined[0].Dropped != sa.old {
			t.Fatalf("b's dry pull: %+v %v", pd, err)
		}
		if _, err := b.e.Project(sa.old); err != nil {
			t.Fatalf("the dry run changed b: %v", err)
		}
		pulled := b.pull(t)
		if len(pulled.Joined) != 1 || pulled.Joined[0].Dropped != sa.old || pulled.Joined[0].Survivor != sa.canon || pulled.Joined[0].Evidence != "remote" {
			t.Fatalf("b's pull: %+v", pulled.Joined)
		}
		if got := b.liveProjects(t); !slices.Equal(got, []string{sa.canon}) {
			t.Fatalf("b's projects: %v", got)
		}
		if got := b.project(t, sa.wOld); got != sa.canon {
			t.Fatalf("b's worktree is in %s", got)
		}
		// a's next pull takes the batch the publication put under the
		// survivor.
		a.pull(t)
		want := map[string]string{"c1": "a", "c9": "a", "c2": "b"}
		for _, m := range []*machine{a, b} {
			if got := liveAuthors(t, m, sa.canon); !mapsEqual(got, want) {
				t.Errorf("aliases: %v", got)
			}
		}
		sameHistory(t, a, b)
		if res := b.push(t); !res.UpToDate {
			t.Errorf("b's push after: %+v", res)
		}

		// A fresh machine: one live project, lookups by the old ID lead
		// to it.
		c := fresh()
		got := c.pull(t)
		if len(got.Joined) != 1 || len(got.Duplicates) != 0 {
			t.Fatalf("the fresh pull: joined %+v, duplicates %+v", got.Joined, got.Duplicates)
		}
		if ps := c.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("the fresh machine's projects: %v", ps)
		}
		if to, moved, err := c.e.ResolveProject(sa.old); err != nil || !moved || to != sa.canon {
			t.Fatalf("the fresh machine resolves the old ID to %s %v %v", to, moved, err)
		}
		if got := liveAuthors(t, c, sa.canon); !mapsEqual(got, want) {
			t.Errorf("the fresh machine's aliases: %v", got)
		}
		sameHistory(t, a, c)
		if res := c.pull(t); len(res.Joined) != 0 || !res.UpToDate {
			t.Errorf("the fresh machine's second pull: %+v", res)
		}
	})
}

// plainJoin: a has the two projects and no aliases, both machines hold
// them; a joins and publishes without pushing the worktrees first, so
// the generation moves them on the remote.
func plainJoin(t *testing.T, a, b *machine) *dupScene {
	t.Helper()
	sa := duplicate(t, a)
	a.push(t)
	b.pull(t)
	a.join(t, sa.old, sa.canon)
	return sa
}

func agreedProject(t *testing.T, m *machine, wt string) string {
	t.Helper()
	return docString(m.receipt(t).Agreed[worktreeKey(wt)], "project")
}

// TestRemotePublishJoinMoves: the generation moves the remote's
// worktrees, and the publisher's agreed values with them.
func TestRemotePublishJoinMoves(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		sa := plainJoin(t, a, b)
		if got := agreedProject(t, a, sa.wOld); got != sa.old {
			t.Fatalf("agreed before: %s", got)
		}
		res := a.publishJoin(t, sa.old, sa.canon)
		if res.Worktrees != 1 || res.AliasBatches != 0 {
			t.Fatalf("published: %+v", res)
		}
		if got := remoteField(a.view(t), worktreeKey(sa.wOld), "project"); got != sa.canon {
			t.Fatalf("the remote has the worktree in %s", got)
		}
		if got := agreedProject(t, a, sa.wOld); got != sa.canon {
			t.Fatalf("agreed after: %s", got)
		}
		if res := a.push(t); !res.UpToDate {
			t.Errorf("a's push after: %+v", res)
		}
		if res := a.pull(t); len(res.Joined) != 0 {
			t.Errorf("a's pull after: %+v", res)
		}
		b.pull(t)
		if got := b.project(t, sa.wOld); got != sa.canon {
			t.Errorf("b's worktree is in %s", got)
		}
		c := fresh()
		c.pull(t)
		if ps := c.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("the fresh machine's projects: %v", ps)
		}
		sameHistory(t, a, c)
		sameHistory(t, a, b)
	})
}

// TestRemotePublishJoinInterrupted stops a publication at each step;
// the same command, a push or a pull finishes it.
func TestRemotePublishJoinInterrupted(t *testing.T) {
	for _, step := range []string{"remote-join-objects", "remote-join-intent", "remote-join-gen", "remote-join-receipt"} {
		for _, by := range []string{"publish", "push", "pull", "compacted"} {
			t.Run(step+"/"+by, func(t *testing.T) {
				onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
					ctx := context.Background()
					sa := duplicate(t, a)
					addAlias(t, a, sa.canon, alias("c9", "a"))
					a.push(t)
					b.pull(t)
					addAlias(t, b, sa.old, alias("c2", "b"))
					b.pushSel(t, PushSelection{Projects: []string{sa.old}})
					if by == "compacted" {
						b.compact(t, RemoteCompactOptions{}) // the fence
					}
					a.join(t, sa.old, sa.canon)
					before := a.view(t).Gen

					a.e.step = stepAt(step, 1)
					if _, err := a.e.RemotePublishJoin(ctx, "shared", sa.old, sa.canon, RemotePublishJoinOptions{}); err == nil {
						t.Fatal("the publication didn't stop")
					}
					a.e.step = nil
					created := step == "remote-join-gen" || step == "remote-join-receipt"
					if got := a.view(t).Gen; (got == before+1) != created {
						t.Fatalf("the remote is at %d after the stop (was %d)", got, before)
					}
					intent, err := a.e.livePushIntent("shared", a.receipt(t))
					if err != nil {
						t.Fatal(err)
					}
					if want := step == "remote-join-intent" || step == "remote-join-gen"; (intent != nil) != want {
						t.Fatalf("a live intent: %v", intent != nil)
					}

					if by == "compacted" {
						if !created {
							t.Skip("no generation to compact behind")
						}
						// Another machine applies the join and compacts
						// twice: the join's generation is gone.
						b.pull(t)
						b.compact(t, RemoteCompactOptions{})
						_, tb, co := b.start(t)
						b.work(t, tb, co, "b.txt", "b\n")
						b.push(t)
						b.compact(t, RemoteCompactOptions{})
						if g, _, err := readGen(ctx, remoteOf(t, b), before+1); err != nil || g != nil {
							t.Fatalf("the join's generation is still there: %v %v", g, err)
						}
					}
					republish := func() {
						// Nothing was published: the pull brought the
						// dropped project back (b's alias), so the join
						// is repeated and the survivor pushed first.
						if _, err := a.e.RemotePublishJoin(ctx, "shared", sa.old, sa.canon, RemotePublishJoinOptions{}); err == nil {
							t.Fatal("published with the dropped project back")
						}
						a.join(t, sa.old, sa.canon)
						a.pushSel(t, PushSelection{Projects: []string{sa.canon}})
						if res := a.publishJoin(t, sa.old, sa.canon); res.Already || res.AliasBatches != 0 {
							t.Fatalf("publishing after the repeat: %+v", res)
						}
					}
					switch by {
					case "publish":
						res := a.publishJoin(t, sa.old, sa.canon)
						if res.Already != (step != "remote-join-objects") {
							t.Fatalf("finishing by publishing: %+v", res)
						}
					case "push":
						// The intent is settled first. The push itself is
						// behind once the join is out: the survivor's log
						// has the batch the publication moved.
						_, err := a.e.RemotePush(ctx, "shared", PushOptions{})
						if step == "remote-join-objects" {
							if err != nil {
								t.Fatalf("push: %v", err)
							}
							a.publishJoin(t, sa.old, sa.canon)
						} else if !errors.Is(err, ErrRemoteAhead) {
							t.Fatalf("push: %v", err)
						}
					default:
						a.pull(t)
						if step == "remote-join-objects" {
							republish()
						}
					}
					if p, _ := a.e.remoteFile("shared", remotePushIntentFile); fileExists(p) {
						t.Fatal("the intent is still there")
					}
					v := a.view(t)
					if j := v.Joined[sa.old]; j == nil || j.Into != sa.canon {
						t.Fatalf("the remote's joins: %+v", v.Joined)
					}
					if got := remoteField(v, worktreeKey(sa.wOld), "project"); got != sa.canon {
						t.Fatalf("the remote has the worktree in %s", got)
					}
					if got := agreedProject(t, a, sa.wOld); got != sa.canon {
						t.Fatalf("a's agreed project: %s", got)
					}
					a.pull(t)
					b.pull(t)
					if res := a.push(t); !res.UpToDate {
						t.Errorf("a's push at the end: %+v", res)
					}
					want := map[string]string{"c9": "a", "c2": "b"}
					c := fresh()
					c.pull(t)
					for _, m := range []*machine{a, b, c} {
						if got := liveAuthors(t, m, sa.canon); !mapsEqual(got, want) {
							t.Errorf("aliases: %v", got)
						}
						// (b's own clone's project is there too once it
						// recorded in it.)
						if ps := m.liveProjects(t); !slices.Contains(ps, sa.canon) || slices.Contains(ps, sa.old) || len(ps) > 2 || len(ps) == 2 && by != "compacted" {
							t.Errorf("projects: %v", ps)
						}
					}
					sameHistory(t, a, b)
					sameHistory(t, a, c)
				})
			})
		}
	}
}

// TestRemoteJoinPullInterrupted stops the join a pull applies at each
// of its steps, on a machine holding both projects and on a fresh one;
// the next pull finishes it.
func TestRemoteJoinPullInterrupted(t *testing.T) {
	type stop struct {
		step  string
		fresh bool
	}
	stops := []stop{{"join-journal", false}, {"join-aliases", false}, {"join-alias-append", false}, {"join-redirect", false},
		{"join-worktree", false}, {"join-records", false}, {"join-index", false}, {"join-remotes", false}, {"join-remove", false}, {"join-clear", false},
		{"join-journal", true}, {"join-install", true}, {"join-redirect", true}, {"join-remove", true}, {"join-clear", true},
		{"remote-pull-journal", true}, {"remote-pull-docs", true}, {"remote-pull-journal", false}}
	for _, st := range stops {
		name := st.step + "/held"
		if st.fresh {
			name = st.step + "/fresh"
		}
		t.Run(name, func(t *testing.T) {
			onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
				ctx := context.Background()
				sa := joinedScene(t, a, b, func(sa *dupScene) {
					// b holds a worktree of its own under the dropped ID,
					// never pushed.
					addAlias(t, b, sa.old, alias("c2", "b"))
				})
				a.publishJoin(t, sa.old, sa.canon)
				m := b
				if st.fresh {
					m = fresh()
				}
				m.e.step = stepAt(st.step, 1)
				if _, err := m.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
					t.Fatal("the pull didn't stop")
				}
				m.e.step = nil
				if d, _, err := m.e.PendingJoin(); err != nil {
					t.Fatal(err)
				} else if d != "" {
					// Nothing else runs meanwhile.
					if _, err := m.e.RemotePush(ctx, "shared", PushOptions{}); !errors.Is(err, store.ErrJoinPending) {
						t.Fatalf("a push under the join's journal: %v", err)
					}
				} else if st.step != "join-journal" && strings.HasPrefix(st.step, "join-") {
					t.Fatal("no journal after the stop")
				}
				res := m.pull(t)
				if strings.HasPrefix(st.step, "join-") && len(res.Joined) != 1 {
					t.Fatalf("the finishing pull: %+v", res.Joined)
				}
				if ps := m.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
					t.Fatalf("projects: %v", ps)
				}
				if to, moved, err := m.e.ResolveProject(sa.old); err != nil || !moved || to != sa.canon {
					t.Fatalf("the old ID leads to %s %v %v", to, moved, err)
				}
				if d, _, err := m.e.PendingJoin(); err != nil || d != "" {
					t.Fatalf("pending join %q %v", d, err)
				}
				want := map[string]string{"c1": "a", "c9": "a"}
				if !st.fresh {
					want["c2"] = "b"
					m.push(t)
					a.pull(t)
				}
				if got := liveAuthors(t, m, sa.canon); !mapsEqual(got, want) {
					t.Errorf("aliases: %v", got)
				}
				sameHistory(t, a, m)
				if res := m.pull(t); len(res.Joined) != 0 {
					t.Errorf("a second pull joined again: %+v", res.Joined)
				}
			})
		})
	}
}

// TestRemoteJoinRace: another machine takes the publication's
// generation number, with a new batch of the dropped project's alias
// log; the publication starts over with it.
func TestRemoteJoinRace(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		sa := plainJoin(t, a, b)
		// b records a worktree under the dropped ID that a never sees.
		setOrigin(t, b.repo, joinLegacyURL)
		wb, tb, co := b.startIn(t, sa.old)
		b.work(t, tb, co, "b.txt", "b\n")
		b.push(t)
		before := a.view(t).Gen
		raced := false
		a.e.step = func(name string) error {
			if name == "remote-join-intent" && !raced {
				raced = true
				addAlias(t, b, sa.old, alias("c2", "b"))
				b.pushSel(t, PushSelection{Projects: []string{sa.old}})
			}
			return nil
		}
		res := a.publishJoin(t, sa.old, sa.canon)
		a.e.step = nil
		if !raced || res.Gen != before+2 || res.AliasBatches != 1 || res.Worktrees != 2 {
			t.Fatalf("published: %+v (raced %v, remote was at %d)", res, raced, before)
		}
		// The worktree a never pulled got no agreed value: its pull
		// brings it in, under the survivor.
		if _, ok := a.receipt(t).Agreed[worktreeKey(wb)]; ok {
			t.Fatal("an agreed value for a worktree that isn't here")
		}
		a.pull(t)
		if got := a.project(t, wb); got != sa.canon {
			t.Fatalf("b's worktree is in %s on a", got)
		}
		if got := liveAuthors(t, a, sa.canon); got["c2"] != "b" {
			t.Fatalf("a's aliases: %v", got)
		}
		b.pull(t)
		c := fresh()
		c.pull(t)
		for _, m := range []*machine{a, b, c} {
			if ps := m.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
				t.Errorf("projects: %v", ps)
			}
		}
		sameHistory(t, a, b)
		sameHistory(t, a, c)
	})
}

func writeRedirect(t *testing.T, m *machine, id, into string) {
	t.Helper()
	p, err := m.e.s.JoinedPath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.e.s.WriteJSON(p, &Redirect{ID: id, Into: into, IdentityKind: IdentityRemote, Identity: joinLegacyURL, Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

// TestRemoteJoinChainsAndConflicts: joins made here that the remote's
// joins extend resolve; ones they contradict refuse the pull.
func TestRemoteJoinChainsAndConflicts(t *testing.T) {
	ctx := context.Background()
	t.Run("chain", func(t *testing.T) {
		a, b, _ := twoMachines(t)
		sa := duplicate(t, a)
		other := legacyProject(t, a.e, "ssh://git@github.com/team/proj.git")
		wOther, _, _ := a.startIn(t, other)
		a.push(t)
		b.pull(t)
		// b joins the two old spellings; a joins each into the canonical
		// project and publishes both.
		own := b.join(t, sa.old, other)
		a.join(t, sa.old, sa.canon)
		a.join(t, other, sa.canon)
		a.push(t)
		a.publishJoin(t, sa.old, sa.canon)
		a.publishJoin(t, other, sa.canon)
		res := b.pull(t)
		if len(res.Joined) != 1 || res.Joined[0].Dropped != own.Survivor || res.Joined[0].Survivor != sa.canon {
			t.Fatalf("b's pull joined %+v (b had joined %s into %s)", res.Joined, own.Dropped, own.Survivor)
		}
		if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("b's projects: %v", ps)
		}
		for _, id := range []string{sa.old, other} {
			if to, _, err := b.e.ResolveProject(id); err != nil || to != sa.canon {
				t.Errorf("%s leads to %s on b (%v)", id, to, err)
			}
		}
		if got := b.project(t, wOther); got != sa.canon {
			t.Errorf("the other spelling's worktree is in %s", got)
		}
		st, err := b.e.RemoteStatus(ctx, "shared")
		if err != nil || len(st.Joins) != 2 || !st.Joins[0].Applied || !st.Joins[1].Applied || len(st.Unpublished) != 0 {
			t.Fatalf("b's status: %+v %v", st, err)
		}
		sameHistory(t, a, b)
	})
	for _, kind := range []string{"reverse", "elsewhere"} {
		t.Run(kind, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			sa := joinedScene(t, a, b, nil)
			a.publishJoin(t, sa.old, sa.canon)
			c := newMachineOn(t, dir, a.repo)
			if kind == "reverse" {
				writeRedirect(t, c, sa.canon, sa.old)
			} else {
				writeRedirect(t, c, sa.old, ProjectID(IdentityRemote, "https://example.com/else"))
			}
			if _, err := c.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrJoinConflict) {
				t.Fatalf("the pull: %v", err)
			}
			if ps := c.liveProjects(t); len(ps) != 0 {
				t.Fatalf("the refused pull made %v", ps)
			}
			if d, _, err := c.e.PendingJoin(); err != nil || d != "" {
				t.Fatalf("pending join %q %v", d, err)
			}
		})
	}
}

// TestRemoteJoinConsent: a join a pull would apply is refused, before
// anything changes, where the local join's consent rules refuse it.
func TestRemoteJoinConsent(t *testing.T) {
	ctx := context.Background()
	a, b, dir := twoMachines(t)
	sa := joinedScene(t, a, b, nil)
	a.publishJoin(t, sa.old, sa.canon)

	// Another remote of b's lists the dropped project alone.
	if _, err := b.e.RemoteAddWith(ctx, "second", filepath.Join(t.TempDir(), "r2"), RemoteAddOptions{Only: []string{sa.old}}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrJoinRefused) {
		t.Fatalf("b's pull with a one-sided list: %v", err)
	}
	if _, err := b.e.Project(sa.old); err != nil {
		t.Fatalf("the refused pull changed b: %v", err)
	}
	if got := b.project(t, sa.wOld); got != sa.old {
		t.Fatalf("the refused pull moved b's worktree to %s", got)
	}
	if _, err := b.e.RemoteProjects(ctx, "second", RemoteProjectsOptions{Projects: []string{sa.old, sa.canon}}); err != nil {
		t.Fatal(err)
	}
	// Mappings that differ refuse too.
	if _, err := b.e.AutoConfigure(ctx, AutoOptions{Project: sa.old, Remote: "shared", Push: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrJoinRefused) {
		t.Fatalf("b's pull with one mapping: %v", err)
	}
	if _, err := b.e.AutoConfigure(ctx, AutoOptions{Project: sa.old, Off: true}); err != nil {
		t.Fatal(err)
	}
	if res := b.pull(t); len(res.Joined) != 1 {
		t.Fatalf("b's pull: %+v", res)
	}
	if c, err := b.e.Remote("second"); err != nil || !slices.Equal(c.Projects, []string{sa.canon}) {
		t.Fatalf("the second remote's list: %+v %v", c, err)
	}

	// A fresh machine limited to the survivor alone: the same refusal,
	// until both are listed.
	c := newMachineOn(t, dir, a.repo)
	if _, err := c.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{sa.canon}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.RemotePull(ctx, "shared", PullOptions{}); !errors.Is(err, ErrJoinRefused) {
		t.Fatalf("the fresh machine's pull: %v", err)
	}
	if ps := c.liveProjects(t); len(ps) != 0 {
		t.Fatalf("the refused pull made %v", ps)
	}
	if _, err := c.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{sa.canon, sa.old}}); err != nil {
		t.Fatal(err)
	}
	c.pull(t)
	if ps := c.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
		t.Fatalf("the fresh machine's projects: %v", ps)
	}
	if cfg, err := c.e.Remote("shared"); err != nil || !slices.Equal(cfg.Projects, []string{sa.canon}) {
		t.Fatalf("the fresh machine's list: %+v %v", cfg, err)
	}
}

// TestRemoteJoinIrrelevant: a join of projects a transfer doesn't write
// is left alone, and applied when one of them is named.
func TestRemoteJoinIrrelevant(t *testing.T) {
	ctx := context.Background()
	a, b, dir := twoMachines(t)
	sa := joinedScene(t, a, b, nil)
	q := otherProject(t, a)
	a.push(t)
	a.publishJoin(t, sa.old, sa.canon)
	qp := q.Worktree.Project

	// b holds both projects: a selection of another project goes on,
	// both ways, and says what it left.
	res := b.pullSel(t, PushSelection{Projects: []string{qp}})
	if len(res.Joined) != 0 || len(res.JoinsLeft) != 1 || res.JoinsLeft[0].Dropped != sa.old {
		t.Fatalf("pull of another project: joined %+v, left %+v", res.Joined, res.JoinsLeft)
	}
	if _, err := b.e.Project(sa.old); err != nil {
		t.Fatalf("the dropped project on b: %v", err)
	}
	if !b.e.has(q.Worktree.ID) {
		t.Fatal("the other project wasn't pulled")
	}
	b.pushSel(t, PushSelection{Projects: []string{qp}})
	for _, sel := range []PushSelection{{}, {Projects: []string{sa.old}}, {Projects: []string{sa.canon}}, {Worktrees: []string{sa.wOld}}, {Threads: []string{sa.tOld}}} {
		if _, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: sel}); !errors.Is(err, ErrJoinUnapplied) {
			t.Fatalf("push %+v: %v", sel, err)
		}
	}
	// Restricted to the other project here, a push of the survivor is
	// out of scope, not refused for a join a pull of the list wouldn't
	// apply.
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{qp}}); err != nil {
		t.Fatal(err)
	}
	_, err := b.e.RemotePush(ctx, "shared", PushOptions{Select: PushSelection{Projects: []string{sa.canon}}})
	var ref *RemoteRefusal
	if errors.Is(err, ErrJoinUnapplied) || !errors.As(err, &ref) || !slices.ContainsFunc(ref.OutOfScope, func(s string) bool { return strings.Contains(s, sa.canon) }) {
		t.Fatalf("push of the survivor to the restricted remote: %v", err)
	}
	if _, err := b.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Unrestricted: true}); err != nil {
		t.Fatal(err)
	}
	// Naming a worktree of the dropped project applies it.
	res = b.pullSel(t, PushSelection{Worktrees: []string{sa.wOld}})
	if len(res.Joined) != 1 || len(res.JoinsLeft) != 0 {
		t.Fatalf("pull of the worktree: joined %+v, left %+v", res.Joined, res.JoinsLeft)
	}
	if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon, qp}) && !slices.Equal(ps, []string{qp, sa.canon}) {
		t.Fatalf("b's projects: %v", ps)
	}

	// A machine limited to the other project never sees either.
	c := newMachineOn(t, dir, a.repo)
	if _, err := c.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{qp}}); err != nil {
		t.Fatal(err)
	}
	res = c.pull(t)
	if len(res.Joined) != 0 || len(res.JoinsLeft) != 1 {
		t.Fatalf("the limited pull: joined %+v, left %+v", res.Joined, res.JoinsLeft)
	}
	if ps := c.liveProjects(t); !slices.Equal(ps, []string{qp}) {
		t.Fatalf("the limited machine's projects: %v", ps)
	}
	if rs, err := c.e.Redirects(); err != nil || len(rs) != 0 {
		t.Fatalf("the limited machine's redirects: %+v %v", rs, err)
	}
	// A fresh one naming the dropped ID gets the survivor.
	d := newMachineOn(t, dir, a.repo)
	res = d.pullSel(t, PushSelection{Projects: []string{sa.old}})
	if len(res.Joined) != 1 || !d.e.has(sa.wOld) || !d.e.has(sa.wCanon) || d.e.has(q.Worktree.ID) {
		t.Fatalf("pull --project of the dropped ID: %+v", res)
	}
	if ps := d.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
		t.Fatalf("its projects: %v", ps)
	}
}

// TestRemoteJoinComesBack: the dropped project comes back from another
// remote after the join was published; the join is unapplied until a
// pull repeats it.
func TestRemoteJoinComesBack(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	addAlias(t, a, sa.old, alias("c1", "a"))
	a.push(t)
	b.pull(t)
	dir2 := filepath.Join(t.TempDir(), "r2")
	if _, err := a.e.RemoteAdd(ctx, "second", dir2); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemotePush(ctx, "second", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	a.join(t, sa.old, sa.canon)
	a.push(t)
	a.publishJoin(t, sa.old, sa.canon)

	other := newMachineOn(t, dir2, a.repo)
	other.pull(t)
	addAlias(t, other, sa.old, alias("c2", "other"))
	other.push(t)
	res, err := a.e.RemotePull(ctx, "second", PullOptions{})
	if err != nil || len(res.Duplicates) != 1 {
		t.Fatalf("a's pull from the second remote: %+v %v", res, err)
	}
	if _, err := a.e.Project(sa.old); err != nil {
		t.Fatalf("the dropped project didn't come back: %v", err)
	}
	st, err := a.e.RemoteStatus(ctx, "shared")
	if err != nil || len(st.Joins) != 1 || st.Joins[0].Applied {
		t.Fatalf("status with the project back: %+v %v", st, err)
	}
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); !errors.Is(err, ErrJoinUnapplied) {
		t.Fatalf("a's push with the project back: %v", err)
	}
	got := a.pull(t)
	if len(got.Joined) != 1 || got.Joined[0].AliasBatches != 1 {
		t.Fatalf("a's pull: %+v", got.Joined)
	}
	if _, err := a.e.Project(sa.old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the dropped project after the pull: %v", err)
	}
	a.push(t)
	b.pull(t)
	if got := liveAuthors(t, b, sa.canon); got["c2"] != "other" || got["c1"] != "a" {
		t.Fatalf("b's aliases: %v", got)
	}
	sameHistory(t, a, b)
}

// TestRemoteJoinAuto: automatic transfers never apply a join; one that
// would write under it is skipped.
func TestRemoteJoinAuto(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := joinedScene(t, a, b, nil)
	a.publishJoin(t, sa.old, sa.canon)
	for _, p := range []string{sa.old, sa.canon} {
		if _, err := b.e.AutoConfigure(ctx, AutoOptions{Project: p, Remote: "shared", Push: true, Pull: true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{sa.old, sa.canon} {
		m, err := b.e.AutoMappingOf(p)
		if err != nil || m == nil {
			t.Fatalf("mapping of %s: %v", p, err)
		}
		consent := &AutoConsent{Project: p, Mapping: m.ID, Check: func() error { return nil }}
		sel := PushSelection{Projects: []string{p}}
		_, err = b.e.RemotePull(ctx, "shared", PullOptions{Select: sel, Allow: []string{p}, Auto: consent})
		if !errors.Is(err, ErrJoinUnapplied) || classifyOutcome(err) != AutoSkipped || !strings.Contains(err.Error(), "pair-tree remote pull shared") {
			t.Fatalf("automatic pull of %s: %v", p, err)
		}
		_, err = b.e.RemotePush(ctx, "shared", PushOptions{Select: sel, Auto: consent})
		if !errors.Is(err, ErrJoinUnapplied) || classifyOutcome(err) != AutoSkipped {
			t.Fatalf("automatic push of %s: %v", p, err)
		}
	}
	if _, err := b.e.Project(sa.old); err != nil {
		t.Fatalf("an automatic transfer changed b: %v", err)
	}
	if d, _, err := b.e.PendingJoin(); err != nil || d != "" {
		t.Fatalf("pending join %q %v", d, err)
	}
	// The manual pull applies it; the two mappings were the same, so the
	// survivor keeps one.
	if res := b.pull(t); len(res.Joined) != 1 {
		t.Fatalf("the manual pull: %+v", res)
	}
	if m, err := b.e.AutoMappingOf(sa.canon); err != nil || m == nil {
		t.Fatalf("the survivor's mapping: %+v %v", m, err)
	}
	// A publication's interrupted intent isn't an automatic push's to
	// settle.
	c, d, _ := twoMachines(t)
	sc := plainJoin(t, c, d)
	c.e.step = stepAt("remote-join-intent", 1)
	if _, err := c.e.RemotePublishJoin(ctx, "shared", sc.old, sc.canon, RemotePublishJoinOptions{}); err == nil {
		t.Fatal("the publication didn't stop")
	}
	c.e.step = nil
	if _, err := c.e.AutoConfigure(ctx, AutoOptions{Project: sc.canon, Remote: "shared", Push: true, Pull: true}); err != nil {
		t.Fatal(err)
	}
	m, err := c.e.AutoMappingOf(sc.canon)
	if err != nil {
		t.Fatal(err)
	}
	consent := &AutoConsent{Project: sc.canon, Mapping: m.ID, Check: func() error { return nil }}
	sel := PushSelection{Projects: []string{sc.canon}}
	if _, err := c.e.RemotePush(ctx, "shared", PushOptions{Select: sel, Auto: consent}); !errors.Is(err, ErrForeignIntent) {
		t.Fatalf("automatic push over a publication's intent: %v", err)
	}
	if _, err := c.e.RemotePull(ctx, "shared", PullOptions{Select: sel, Allow: []string{sc.canon}, Auto: consent}); !errors.Is(err, ErrPushIntentPending) {
		t.Fatalf("automatic pull over a publication's intent: %v", err)
	}
	if got := c.view(t); len(got.Joined) != 0 {
		t.Fatalf("an automatic transfer published the join: %+v", got.Joined)
	}
	c.pull(t)
	if got := c.view(t); got.Joined[sc.old] == nil {
		t.Fatal("the manual pull didn't settle the intent")
	}
}

// TestRemoteJoinCompactGC: after a join, compactions and checkpoints
// are format 5, a machine starting from the checkpoint still applies
// the join, and gc removes the dropped project's alias batches.
func TestRemoteJoinCompactGC(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		ctx := context.Background()
		sa := joinedScene(t, a, b, nil)
		r := remoteOf(t, a)
		under := func() int {
			keys, err := r.List(ctx, "p/"+sa.old)
			if err != nil {
				t.Fatal(err)
			}
			return len(keys)
		}
		if under() == 0 {
			t.Fatal("no alias batch under the dropped project")
		}
		pub := a.publishJoin(t, sa.old, sa.canon)
		if g, _, err := readGen(ctx, r, pub.Gen); err != nil || g.Format != RemoteFormat5 || g.Join == nil || g.Join.Identity != joinLegacyURL || g.Join.Aliases == nil || g.Join.Aliases.Batches != 1 || len(g.Docs) != 0 {
			t.Fatalf("the join's generation: %+v %v", g, err)
		}
		for _, f := range []string{remoteViewFile, remoteView2File, remoteView3File, remoteView4File} {
			if p, _ := a.e.remoteFile("shared", f); fileExists(p) {
				t.Errorf("%s is cached past the join", f)
			}
		}
		if p, _ := a.e.remoteFile("shared", remoteView5File); !fileExists(p) {
			t.Error("no view-5.json")
		}
		a.pull(t)
		comp := a.compact(t, RemoteCompactOptions{})
		g, _, err := readGen(ctx, r, comp.Gen)
		if err != nil || g.Format != RemoteFormat5 || g.Compact == nil {
			t.Fatalf("the compaction generation: %+v %v", g, err)
		}
		cdata, err := remote.ReadAll(ctx, r, ckptKey(comp.Checkpoint))
		if err != nil {
			t.Fatal(err)
		}
		var ck struct {
			Format int `json:"format"`
			State  struct {
				Format5 int64                `json:"format5"`
				Joined  map[string]*viewJoin `json:"joined"`
			} `json:"state"`
		}
		if err := json.Unmarshal(cdata, &ck); err != nil || ck.Format != RemoteFormat5 || ck.State.Format5 != pub.Gen || ck.State.Joined[sa.old] == nil || ck.State.Joined[sa.old].Into != sa.canon {
			t.Fatalf("the checkpoint: %+v %v", ck, err)
		}
		// A second compaction removes the join's generation; a fresh
		// machine reads the join from the checkpoint.
		_, thread, co := a.startIn(t, sa.canon)
		a.work(t, thread, co, "more.txt", "more\n")
		a.push(t)
		a.compact(t, RemoteCompactOptions{})
		c := fresh()
		if res := c.pull(t); len(res.Joined) != 1 {
			t.Fatalf("the fresh pull: %+v", res.Joined)
		}
		if ps := c.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("the fresh machine's projects: %v", ps)
		}
		sameHistory(t, a, c)
		if res := b.pull(t); len(res.Joined) != 1 {
			t.Fatalf("b's pull: %+v", res.Joined)
		}
		sameHistory(t, a, b)

		// gc retires what was under the dropped ID, and removes it after
		// the grace.
		g1 := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace})
		if n := len(g1.Retired); n == 0 {
			t.Fatalf("gc retired nothing: %+v", g1)
		}
		for _, k := range g1.Retired {
			if !strings.HasPrefix(k, "p/"+sa.old+"/") {
				t.Errorf("gc retired %s", k)
			}
		}
		a.e.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
		a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace})
		a.e.Now = time.Now
		if n := under(); n != 0 {
			t.Fatalf("%d objects left under the dropped project", n)
		}
		d := fresh()
		d.pull(t)
		sameHistory(t, a, d)

		// A compaction of format 6 past the grace forgets those
		// retirements: the dropped ID can never be written again. One
		// of the remote's own format (5) keeps them, as the versions
		// that wrote that format replay it.
		kept := func(v *remoteView) (n int) {
			for key := range v.Retired {
				if strings.HasPrefix(key, "p/"+sa.old+"/") {
					n++
				}
			}
			return n
		}
		more := func(name string) {
			t.Helper()
			// A compaction needs a generation after the newest
			// checkpoint.
			a.work(t, thread, co, name, name+"\n")
			a.push(t)
		}
		day := RemoteCompactOptions{Grace: 24 * time.Hour}
		if kept(freshViewAt(t, a)) != len(g1.Retired) {
			t.Fatalf("the retirements before: %d, want %d", kept(freshViewAt(t, a)), len(g1.Retired))
		}
		a.e.Now = func() time.Time { return time.Now().Add(49 * time.Hour) }
		defer func() { a.e.Now = time.Now }()
		more("again.txt")
		if res := a.compact(t, day); res.Forgot != 0 || freshViewAt(t, a).Format6 != 0 {
			t.Fatalf("a format-5 compaction forgot %d", res.Forgot)
		}
		// The remote is idle, its newest generation a checkpoint: asked
		// for format 6, a compaction still has one to write.
		six := RemoteCompactOptions{Grace: 24 * time.Hour, Format: RemoteFormat6}
		sixDry := six
		sixDry.DryRun = true
		if dry, err := a.e.RemoteCompact(ctx, "shared", sixDry); err != nil || dry.Gen == 0 || dry.Forgot != len(g1.Retired) {
			t.Fatalf("a format-6 dry run on an idle remote: %+v, %v", dry, err)
		}
		a.e.Now = time.Now
		if dry, err := a.e.RemoteCompact(ctx, "shared", sixDry); err != nil || dry.Gen == 0 || dry.Forgot != 0 {
			t.Fatalf("a format-6 dry run within the grace: %+v, %v", dry, err)
		}
		a.e.Now = func() time.Time { return time.Now().Add(49 * time.Hour) }
		// A format-5 compaction stopped after its generation: the run
		// that asks for format 6 finishes it, then writes its own. That
		// one, stopped after its generation too, is finished by another
		// machine, which computes the same checkpoint from the
		// generation alone.
		stop := func(opts RemoteCompactOptions) {
			t.Helper()
			a.e.step = func(name string) error {
				if name == "remote-compact-gen" {
					return errors.New("stop")
				}
				return nil
			}
			_, err := a.e.RemoteCompact(ctx, "shared", opts)
			a.e.step = nil
			if err == nil {
				t.Fatal("the compaction didn't stop")
			}
		}
		more("within.txt")
		stop(day)
		open := freshViewAt(t, a)
		if open.Format6 != 0 || kept(open) != len(g1.Retired) {
			t.Fatalf("the interrupted format-5 compaction: format6 %d, %d kept", open.Format6, kept(open))
		}
		stop(six)
		if n := numbered(t, r, ckptPrefix); !slices.Contains(n, open.Gen) {
			t.Fatalf("the interrupted compaction's checkpoint %d wasn't written: %v", open.Gen, n)
		}
		b.pull(t)
		fin := b.compact(t, day)
		cg, _, err := readGen(ctx, r, fin.Checkpoint)
		if err != nil || cg.Format != RemoteFormat6 || cg.Compact == nil {
			t.Fatalf("the compaction generation: %+v, %v", cg, err)
		}
		v := freshViewAt(t, a)
		if j := v.Joined[sa.old]; kept(v) != 0 || j == nil || j.Forgot == nil || j.Into != sa.canon || v.Format6 != fin.Checkpoint {
			t.Fatalf("after: %d retirements kept, join %+v, format6 %d (checkpoint %d)", kept(v), j, v.Format6, fin.Checkpoint)
		}
		if p, _ := b.e.remoteFile("shared", remoteView6File); !fileExists(p) {
			t.Error("no view-6.json")
		}
		// What gc finds under the dropped ID afterwards (a late upload,
		// or a live batch the join left, which no generation retired)
		// is retired from now, so a reader still at the join keeps its
		// grace, and goes after it.
		stray := g1.Retired[0]
		if _, key, ok := parseRehome(stray); ok {
			stray = key
		}
		if _, err := r.PutIfAbsent(ctx, stray, strings.NewReader("late")); err != nil {
			t.Fatal(err)
		}
		a.pull(t)
		g2 := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace})
		if !slices.Equal(g2.Retired, []string{stray}) || len(g2.Deleted) != 0 || under() != 1 {
			t.Fatalf("gc after the compaction: retired %v, deleted %v, %d left", g2.Retired, g2.Deleted, under())
		}
		a.e.Now = func() time.Time { return time.Now().Add(49*time.Hour + DefaultRemoteGCGrace + time.Hour) }
		g3 := a.remoteGC(t, RemoteGCOptions{Grace: DefaultRemoteGCGrace})
		if len(g3.Retired) != 0 || !slices.Contains(g3.Deleted, stray) || under() != 0 {
			t.Fatalf("gc past the grace: retired %v, deleted %v, %d left", g3.Retired, g3.Deleted, under())
		}
		// Later compactions stay of format 6 without being asked, and
		// keep the mark; a new machine reads it.
		more("last.txt")
		last := a.compact(t, day)
		if cg, _, err := readGen(ctx, r, last.Checkpoint); err != nil || cg.Format != RemoteFormat6 {
			t.Fatalf("the next compaction generation: %+v, %v", cg, err)
		}
		if j := freshViewAt(t, a).Joined[sa.old]; j == nil || j.Forgot == nil {
			t.Fatalf("the next checkpoint lost the mark: %+v", j)
		}
		f := fresh()
		f.pull(t)
		sameHistory(t, a, f)
		checkRemote(t, a, true)
		// Only format 6 can be asked for, and never by the worker.
		if _, err := a.e.RemoteCompact(ctx, "shared", RemoteCompactOptions{Format: RemoteFormat5}); err == nil {
			t.Error("a compaction asked for format 5 ran")
		}
	})
}

// TestCompactForgetsByFormat: the same compaction generation forgets a
// joined project's retirements in format 6, and keeps them in the
// formats earlier versions write.
func TestCompactForgetsByFormat(t *testing.T) {
	old, into := "proj_aaaaaaaaaaaa", "proj_bbbbbbbbbbbb"
	key := batchKey(aliasesKey(old), "b1")
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	base := func() *remoteView {
		v := newView()
		v.Gen, v.Digest, v.Fence, v.Format5 = 4, strings.Repeat("d", 64), 2, 3
		v.Docs[projectKey(into)] = doc{}
		v.Joined = map[string]*viewJoin{old: {Into: into, Gen: 3}}
		v.Retired = map[string][]int64{key: {4}, "blobs/" + strings.Repeat("e", 64): {4}}
		v.RetireTimes = map[int64]time.Time{4: at}
		return v
	}
	gen := func(format int) *generation {
		return &generation{Format: format, Gen: 5, Prev: strings.Repeat("d", 64), Time: at.Add(72 * time.Hour),
			Compact: &genCompact{ForgetBefore: at.Add(48 * time.Hour), Checkpoint: strings.Repeat("c", 64)}}
	}
	v5 := base()
	if err := v5.apply(gen(RemoteFormat5), strings.Repeat("f", 64)); err != nil {
		t.Fatal(err)
	}
	if len(v5.Retired[key]) != 1 || v5.Joined[old].Forgot != nil || v5.Format6 != 0 {
		t.Fatalf("format 5: retired %v, join %+v", v5.Retired, v5.Joined[old])
	}
	src := base()
	v6 := src.clone()
	if err := v6.apply(gen(RemoteFormat6), strings.Repeat("f", 64)); err != nil {
		t.Fatal(err)
	}
	if _, ok := v6.Retired[key]; ok || len(v6.Retired) != 1 || v6.Joined[old].Forgot == nil || !v6.Joined[old].Forgot.Equal(at) || v6.Format6 != 5 {
		t.Fatalf("format 6: retired %v, join %+v, format6 %d", v6.Retired, v6.Joined[old], v6.Format6)
	}
	if src.Joined[old].Forgot != nil {
		t.Fatal("applying the compaction changed the state it was cloned from")
	}
	if at2, ok := v6.forgotten(key); !ok || !at2.Equal(at) {
		t.Fatalf("forgotten: %v, %v", at2, ok)
	}
	if _, ok := v5.forgotten(key); ok {
		t.Fatal("format 5 counts the key as forgotten")
	}
	// Within the cutoff nothing goes.
	g := gen(RemoteFormat6)
	g.Compact.ForgetBefore = at
	v := base()
	if err := v.apply(g, strings.Repeat("f", 64)); err != nil || len(v.Retired[key]) != 1 {
		t.Fatalf("within the cutoff: %v, %v", v.Retired, err)
	}
}

// TestRemoteJoinApplyDeletes: a delete's proof names the project the
// worktree had then; a copy the join moved since still matches it.
func TestRemoteJoinApplyDeletes(t *testing.T) {
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	a.push(t)
	b.pull(t)
	b.remoteDelete(t, RemoteDeleteOptions{Threads: []string{sa.tOld}})
	a.join(t, sa.old, sa.canon)
	a.pull(t)
	a.publishJoin(t, sa.old, sa.canon)
	if got := a.project(t, sa.wOld); got != sa.canon {
		t.Fatalf("a's copy is in %s", got)
	}
	// Its checkout keeps the unit until it is unmounted: the reasons
	// must not include changed fields.
	res := a.applyDeletes(t, true)
	if why := keptWhy(t, res, worktreeKey(sa.wOld)); strings.Contains(why, "fields changed") {
		t.Fatalf("kept: %s", why)
	}
}

// TestRemotePublishJoinRefusals: what a publication needs first.
func TestRemotePublishJoinRefusals(t *testing.T) {
	ctx := context.Background()
	a, b, dir := twoMachines(t)
	sa := duplicate(t, a)
	addAlias(t, a, sa.old, alias("c1", "a"))
	publish := func(m *machine, d, s string) error {
		_, err := m.e.RemotePublishJoin(ctx, "shared", d, s, RemotePublishJoinOptions{})
		return err
	}
	wantErr := func(err error, part string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Fatalf("got %v, want %q", err, part)
		}
	}
	wantErr(publish(a, sa.old, sa.old), "one project")
	wantErr(publish(a, "nope", sa.canon), "isn't a project ID")
	// Not joined here.
	wantErr(publish(a, sa.old, sa.canon), "isn't joined into")
	a.join(t, sa.old, sa.canon)
	wantErr(publish(a, sa.canon, sa.old), "isn't joined into")
	// The remote doesn't hold the survivor yet.
	wantErr(publish(a, sa.old, sa.canon), "push it first")
	// A restricted remote must list the survivor.
	q := otherProject(t, a)
	if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{q.Worktree.Project}}); err != nil {
		t.Fatal(err)
	}
	if err := publish(a, sa.old, sa.canon); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("publishing to a remote that doesn't list the survivor: %v", err)
	}
	if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{sa.canon}}); err != nil {
		t.Fatal(err)
	}
	a.push(t)
	// The survivor's aliases here must be the remote's: a batch only
	// here, then one only there.
	addAlias(t, a, sa.canon, alias("c3", "a"))
	wantErr(publish(a, sa.old, sa.canon), "push it first")
	a.push(t)
	b.pull(t)
	addAlias(t, b, sa.canon, alias("c4", "b"))
	b.pushSel(t, PushSelection{Projects: []string{sa.canon}})
	wantErr(publish(a, sa.old, sa.canon), "pull first")
	if v := a.view(t); len(v.Joined) != 0 {
		t.Fatalf("a refusal published %+v", v.Joined)
	}
	// A pull journal refuses it too.
	a.e.step = stepAt("remote-pull-journal", 1)
	if _, err := a.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("the pull didn't stop")
	}
	a.e.step = nil
	a.pull(t)
	// A restricted publisher: the remote holds a worktree of the
	// dropped project... which the generation moves all the same.
	res := a.publishJoin(t, sa.old, sa.canon)
	if res.Gen == 0 {
		t.Fatalf("published: %+v", res)
	}
	// The other machine can't publish the reverse, or a join of the
	// survivor, before it has applied this one.
	writeRedirect(t, b, sa.canon, sa.old)
	if err := publish(b, sa.canon, sa.old); err == nil {
		t.Fatal("published the reverse join")
	}
	if v := a.view(t); len(v.Joined) != 1 {
		t.Fatalf("joins: %+v", v.Joined)
	}
	_ = dir
}

// TestRemoteJoinApplyRules: what a view takes as a join generation, and
// what is damage.
func TestRemoteJoinApplyRules(t *testing.T) {
	sum := func(c string) string { return strings.Repeat(c, 64) }
	raw := func(s string) json.RawMessage { return json.RawMessage(`"` + s + `"`) }
	const d, s, x = "proj_dddddddddddd", "proj_ssssssssssss", "proj_xxxxxxxxxxxx"
	base := func() *remoteView {
		return &remoteView{
			Gen: 3, Digest: sum("a"),
			Logs: map[string][]viewBatch{
				aliasesKey(d): {{ID: "b_1", SHA: sum("1")}, {ID: "b_2", SHA: sum("2")}},
				aliasesKey(s): {{ID: "b_3", SHA: sum("3")}},
			},
			Docs: map[string]doc{
				projectKey(d):       {"identity_kind": raw("remote"), "identity": raw("git@h:d")},
				projectKey(s):       {"identity_kind": raw("remote"), "identity": raw("https://h/d")},
				projectKey(x):       {},
				"w/wt_aaaaaaaaaaaa": {"project": raw(d)},
				"w/wt_bbbbbbbbbbbb": {"project": raw(s)},
				"w/wt_cccccccccccc": {"project": raw(x)},
			},
			Starts:     map[string]string{},
			Tombstoned: map[string]*viewTombstone{"w/wt_tttttttttttt": {Doc: doc{"project": raw(d)}, Gen: 2, Start: sum("4")}},
			Format4:    2,
		}
	}
	join := func(v *remoteView, from, into string, edit func(*generation)) *generation {
		g := &generation{Format: RemoteFormat5, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(), Join: &genJoin{From: from, Into: into, IdentityKind: "remote", Identity: "git@h:d"}}
		if bs := v.Logs[aliasesKey(from)]; len(bs) > 0 {
			g.Join.Aliases = &logPos{Batches: len(bs), SHA: bs[len(bs)-1].SHA}
		}
		if edit != nil {
			edit(g)
		}
		return g
	}
	v := base()
	shared := v.Docs["w/wt_aaaaaaaaaaaa"]
	g := join(v, d, s, func(g *generation) {
		g.Logs = map[string]genLog{aliasesKey(s): {From: 1, Batches: []viewBatch{{ID: "b_9", SHA: sum("9")}}}}
	})
	if err := v.apply(g, sum("b")); err != nil {
		t.Fatal(err)
	}
	if _, ok := v.Docs[projectKey(d)]; ok || len(v.Logs[aliasesKey(d)]) != 0 {
		t.Error("the dropped project stays")
	}
	if got := docString(v.Docs["w/wt_aaaaaaaaaaaa"], "project"); got != s {
		t.Errorf("the worktree is in %s", got)
	}
	if got := docString(shared, "project"); got != d {
		t.Errorf("the earlier state's document changed to %s", got)
	}
	if got := docString(v.Tombstoned["w/wt_tttttttttttt"].Doc, "project"); got != s || v.Tombstoned["w/wt_tttttttttttt"].Start != sum("4") {
		t.Errorf("the tombstone: %+v", v.Tombstoned["w/wt_tttttttttttt"])
	}
	if got := docString(v.Docs["w/wt_cccccccccccc"], "project"); got != x {
		t.Errorf("another project's worktree moved to %s", got)
	}
	if j := v.Joined[d]; j == nil || j.Into != s || j.Gen != 4 || j.Identity != "git@h:d" || v.Format5 != 4 || len(v.Logs[aliasesKey(s)]) != 2 {
		t.Errorf("the state: %+v, format5 %d", v.Joined, v.Format5)
	}
	if !v.joinedSound() {
		t.Error("the joins aren't sound")
	}
	// A later join of the survivor takes the earlier one along.
	if err := v.apply(join(v, s, x, nil), sum("c")); err != nil {
		t.Fatal(err)
	}
	if v.Joined[d].Into != x || v.Joined[s].Into != x || v.Joined[d].Gen != 4 || v.Format5 != 4 || !v.joinedSound() {
		t.Errorf("the chain: %+v %+v", v.Joined[d], v.Joined[s])
	}
	for _, k := range []string{"w/wt_aaaaaaaaaaaa", "w/wt_bbbbbbbbbbbb", "w/wt_cccccccccccc"} {
		if got := docString(v.Docs[k], "project"); got != x {
			t.Errorf("%s is in %s", k, got)
		}
	}

	// Damage.
	bad := map[string]func(v *remoteView) *generation{
		"twice":           func(v *remoteView) *generation { v.apply(join(v, d, s, nil), sum("b")); return join(v, d, x, nil) },
		"survivor joined": func(v *remoteView) *generation { v.apply(join(v, s, x, nil), sum("b")); return join(v, d, s, nil) },
		"itself":          func(v *remoteView) *generation { return join(v, d, d, nil) },
		"no survivor":     func(v *remoteView) *generation { return join(v, d, "proj_nnnnnnnnnnnn", nil) },
		"bad id":          func(v *remoteView) *generation { return join(v, "w/wt_aaaaaaaaaaaa", s, nil) },
		"position short": func(v *remoteView) *generation {
			return join(v, d, s, func(g *generation) { g.Join.Aliases.Batches = 1 })
		},
		"position sha": func(v *remoteView) *generation {
			return join(v, d, s, func(g *generation) { g.Join.Aliases.SHA = sum("0") })
		},
		"position missing": func(v *remoteView) *generation { return join(v, d, s, func(g *generation) { g.Join.Aliases = nil }) },
		"another log": func(v *remoteView) *generation {
			return join(v, d, s, func(g *generation) {
				g.Logs = map[string]genLog{aliasesKey(x): {Batches: []viewBatch{{ID: "b_9", SHA: sum("9")}}}}
			})
		},
		"docs": func(v *remoteView) *generation {
			return join(v, d, s, func(g *generation) { g.Docs = map[string]doc{"w/wt_bbbbbbbbbbbb": {"project": raw(s)}} })
		},
		"starts": func(v *remoteView) *generation {
			return join(v, d, s, func(g *generation) { g.Starts = map[string]string{"wt_n": sum("5")} })
		},
		"no join": func(v *remoteView) *generation { return join(v, d, s, func(g *generation) { g.Join = nil }) },
		"format 4 join": func(v *remoteView) *generation {
			return join(v, d, s, func(g *generation) { g.Format = RemoteFormat4 })
		},
		"dropped doc after": func(v *remoteView) *generation {
			v.apply(join(v, d, s, nil), sum("b"))
			return &generation{Format: RemoteFormat, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(), Docs: map[string]doc{projectKey(d): {}}}
		},
		"dropped log after": func(v *remoteView) *generation {
			v.apply(join(v, d, s, nil), sum("b"))
			return &generation{Format: RemoteFormat, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(), Logs: map[string]genLog{aliasesKey(d): {Batches: []viewBatch{{ID: "b_9", SHA: sum("9")}}}}}
		},
		"worktree under it after": func(v *remoteView) *generation {
			v.apply(join(v, d, s, nil), sum("b"))
			return &generation{Format: RemoteFormat, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(), Docs: map[string]doc{"w/wt_bbbbbbbbbbbb": {"project": raw(d)}}}
		},
		"format 4 compaction after": func(v *remoteView) *generation {
			v.apply(join(v, d, s, nil), sum("b"))
			return &generation{Format: RemoteFormat4, Gen: v.Gen + 1, Prev: v.Digest, Time: time.Now(), Compact: &genCompact{Checkpoint: sum("c")}}
		},
	}
	for name, mk := range bad {
		v := base()
		g := mk(v)
		before := v.clone()
		if err := v.apply(g, sum("e")); !errors.Is(err, ErrRemoteChanged) {
			t.Errorf("%s: %v", name, err)
		}
		_ = before
	}
	// A format-5 compaction is taken after a join, and the checkpoint
	// keeps the joins.
	v = base()
	if err := v.apply(join(v, d, s, nil), sum("b")); err != nil {
		t.Fatal(err)
	}
	data, err := ckptBytes(v, []string{sum("7"), sum("8"), sum("9")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"format":5`) || !strings.Contains(string(data), `"format5":4`) || !strings.Contains(string(data), `"joined":{"proj_dddddddddddd":{"gen":4,"identity":"git@h:d","identity_kind":"remote","into":"proj_ssssssssssss"}}`) {
		t.Fatalf("checkpoint: %s", data)
	}
}

// TestRemoteJoinProjectRoots: a selected project whose worktree the
// remote records under a joined survivor makes that join relevant.
func TestRemoteJoinProjectRoots(t *testing.T) {
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	other := legacyProject(t, a.e, "ssh://git@github.com/team/proj.git")
	wOther, _, _ := a.startIn(t, other)
	a.push(t)
	b.pull(t)
	// a joins both old spellings into the canonical project, pushes the
	// moved worktrees, and publishes only one of the joins.
	a.join(t, sa.old, sa.canon)
	a.join(t, other, sa.canon)
	a.push(t)
	a.publishJoin(t, sa.old, sa.canon)
	if got := remoteField(a.view(t), worktreeKey(wOther), "project"); got != sa.canon {
		t.Fatalf("the remote has the other spelling's worktree in %s", got)
	}
	// b still holds the three: a pull of the unpublished spelling's
	// project would write its worktree under the survivor.
	res := b.pullSel(t, PushSelection{Projects: []string{other}})
	if len(res.Joined) != 1 || res.Joined[0].Dropped != sa.old || len(res.JoinsLeft) != 0 {
		t.Fatalf("the pull: joined %+v, left %+v", res.Joined, res.JoinsLeft)
	}
	if _, err := b.e.Project(sa.old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the dropped project on b: %v", err)
	}
}

// TestRemoteJoinRetrySelection: a pull naming the dropped project,
// interrupted in the join, is run again with the same selection.
func TestRemoteJoinRetrySelection(t *testing.T) {
	for _, step := range []string{"join-install", "join-redirect", "join-clear"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			a, b, dir := twoMachines(t)
			sa := joinedScene(t, a, b, nil)
			a.publishJoin(t, sa.old, sa.canon)
			c := newMachineOn(t, dir, a.repo)
			sel := PushSelection{Projects: []string{sa.old}}
			c.e.step = stepAt(step, 1)
			if _, err := c.e.RemotePull(ctx, "shared", PullOptions{Select: sel}); err == nil {
				t.Fatal("the pull didn't stop")
			}
			c.e.step = nil
			res := c.pullSel(t, sel)
			if len(res.Joined) != 1 || !c.e.has(sa.wOld) || !c.e.has(sa.wCanon) {
				t.Fatalf("the retry: %+v", res)
			}
			if ps := c.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
				t.Fatalf("projects: %v", ps)
			}
		})
	}
}

// TestRemoteJoinCheckpointRules: a checkpoint whose state replaying
// generations couldn't have left is refused.
func TestRemoteJoinCheckpointRules(t *testing.T) {
	sum := func(c string) string { return strings.Repeat(c, 64) }
	raw := func(s string) json.RawMessage { return json.RawMessage(`"` + s + `"`) }
	const d, s = "proj_dddddddddddd", "proj_ssssssssssss"
	base := func() *remoteView {
		return &remoteView{
			Gen: 4, Fence: 2, Digest: sum("a"), Format5: 3,
			Logs:   map[string][]viewBatch{aliasesKey(s): {{ID: "b_3", SHA: sum("3")}}},
			Docs:   map[string]doc{projectKey(s): {"identity": raw("https://h/d")}, "w/wt_aaaaaaaaaaaa": {"project": raw(s)}},
			Starts: map[string]string{},
			Joined: map[string]*viewJoin{d: {Into: s, Gen: 3}},
		}
	}
	var rewrite func(map[string]any)
	parse := func(v *remoteView) error {
		data, err := ckptBytes(v, []string{sum("7"), sum("8"), sum("9")})
		if err != nil {
			t.Fatal(err)
		}
		if rewrite != nil {
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			rewrite(m)
			if data, err = json.Marshal(m); err != nil {
				t.Fatal(err)
			}
		}
		g, err := json.Marshal(&generation{Format: RemoteFormat5, Gen: 4, Compact: &genCompact{Checkpoint: sha(data)}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = parseCheckpoint(4, data, g)
		return err
	}
	if err := parse(base()); err != nil {
		t.Fatalf("a sound checkpoint: %v", err)
	}
	bad := map[string]func(v *remoteView){
		"dropped doc":       func(v *remoteView) { v.Docs[projectKey(d)] = doc{} },
		"dropped log":       func(v *remoteView) { v.Logs[aliasesKey(d)] = []viewBatch{{ID: "b_1", SHA: sum("1")}} },
		"worktree under it": func(v *remoteView) { v.Docs["w/wt_aaaaaaaaaaaa"] = doc{"project": raw(d)} },
		"tombstone under it": func(v *remoteView) {
			v.Format4 = 1
			v.Tombstoned = map[string]*viewTombstone{"w/wt_tttttttttttt": {Doc: doc{"project": raw(d)}, Gen: 1, Start: sum("4")}}
		},
		"no survivor":        func(v *remoteView) { delete(v.Docs, projectKey(s)) },
		"gen before format5": func(v *remoteView) { v.Joined[d].Gen = 2 },
		"gen after state":    func(v *remoteView) { v.Joined[d].Gen = 5 },
		"format5 not a join": func(v *remoteView) { v.Format5 = 2 },
		"format5 alone":      func(v *remoteView) { v.Joined = nil },
		"not flat": func(v *remoteView) {
			v.Joined[s] = &viewJoin{Into: "proj_xxxxxxxxxxxx", Gen: 3}
			v.Docs[projectKey("proj_xxxxxxxxxxxx")] = doc{}
		},
	}
	for name, edit := range bad {
		v := base()
		edit(v)
		if err := parse(v); !errors.Is(err, ErrRemoteChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A null tombstone is malformed, not a crash.
	v := base()
	v.Format4 = 1
	v.Tombstoned = map[string]*viewTombstone{"w/wt_tttttttttttt": {Doc: doc{"project": raw(s)}, Gen: 1, Start: sum("4")}}
	if err := parse(v); err != nil {
		t.Fatalf("a checkpoint with a tombstone: %v", err)
	}
	rewrite = func(m map[string]any) {
		m["state"].(map[string]any)["tombstoned"].(map[string]any)["w/wt_tttttttttttt"] = nil
	}
	if err := parse(v); !errors.Is(err, ErrRemoteChanged) {
		t.Errorf("a null tombstone: %v", err)
	}
}

// TestRemoteJoinTombstoneNoRoot: a worktree the remote tombstoned is no
// root of a project selection, so its project there doesn't make a
// join relevant.
func TestRemoteJoinTombstoneNoRoot(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	other := legacyProject(t, a.e, "ssh://git@github.com/team/proj.git")
	wOther, tOther, coOther := a.startIn(t, other)
	a.work(t, tOther, coOther, "one.txt", "one\n")
	a.push(t)
	b.pull(t)
	// a moves the other spelling's worktree to the survivor, forks it,
	// tombstones the original on the remote, and publishes the join of
	// the old spelling only.
	a.join(t, sa.old, sa.canon)
	a.join(t, other, sa.canon)
	f, err := a.e.ForkThread(ctx, tOther, ForkOptions{Author: "ashley"})
	if err != nil {
		t.Fatal(err)
	}
	a.push(t)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{tOther}, Tombstone: true})
	a.publishJoin(t, sa.old, sa.canon)
	v := a.view(t)
	if !v.isTombstoned(worktreeKey(wOther)) || docString(v.Tombstoned[worktreeKey(wOther)].Doc, "project") != sa.canon {
		t.Fatalf("the remote's tombstone: %+v (fork %s)", v.Tombstoned, f.Thread.ID)
	}
	// b still records that worktree under the other spelling's project:
	// pulling that project writes nothing under the survivor.
	res := b.pullSel(t, PushSelection{Projects: []string{other}})
	if len(res.Joined) != 0 || len(res.JoinsLeft) != 1 {
		t.Fatalf("the pull: joined %+v, left %+v", res.Joined, res.JoinsLeft)
	}
	if got := b.project(t, sa.wOld); got != sa.old {
		t.Fatalf("b's worktree of the dropped project moved to %s", got)
	}
}
