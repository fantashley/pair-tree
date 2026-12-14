package engine

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// threeSpellings gives a two old spellings of one repository and its
// canonical project, pushed and pulled by b, then joins both old ones
// into the canonical one on a and pushes.
func threeSpellings(t *testing.T, a, b *machine, late func(sa *dupScene, other string)) (sa *dupScene, other string) {
	t.Helper()
	sa = duplicate(t, a)
	other = legacyProject(t, a.e, "ssh://git@github.com/team/proj.git")
	a.startIn(t, other)
	a.push(t)
	b.pull(t)
	if late != nil {
		late(sa, other)
	}
	a.join(t, sa.old, sa.canon)
	a.join(t, other, sa.canon)
	a.push(t)
	return sa, other
}

// TestRemotePublishJoins: several joins are published in one run, one
// generation each, in the order given.
func TestRemotePublishJoins(t *testing.T) {
	ctx := context.Background()
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		sa, other := threeSpellings(t, a, b, nil)
		pairs := []JoinPair{{other, sa.canon}, {sa.old, sa.canon}}
		before := a.view(t).Gen

		dry, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{DryRun: true})
		if err != nil || len(dry.Published) != 2 || !dry.DryRun || dry.Published[0].Gen != 0 || dry.Published[1].Dropped != sa.old {
			t.Fatalf("dry run: %+v %v", dry, err)
		}
		if got := a.view(t).Gen; got != before {
			t.Fatalf("the dry run moved the remote to %d", got)
		}

		res, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
		if err != nil || len(res.Published) != 2 || res.Stopped != nil || len(res.Left) != 0 {
			t.Fatalf("published: %+v %v", res, err)
		}
		if p := res.Published; p[0].Dropped != other || p[0].Gen != before+1 || p[1].Dropped != sa.old || p[1].Gen != before+2 {
			t.Fatalf("generations: %+v %+v (from %d)", p[0], p[1], before)
		}
		v := a.view(t)
		for _, id := range []string{sa.old, other} {
			if j := v.Joined[id]; j == nil || j.Into != sa.canon {
				t.Fatalf("the remote's joins: %+v", v.Joined)
			}
		}
		again, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
		if err != nil || len(again.Published) != 2 || !again.Published[0].Already || !again.Published[1].Already {
			t.Fatalf("published again: %+v %v", again, err)
		}
		b.pull(t)
		if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("b's projects: %v", ps)
		}
		if ps := fresh().liveProjects(t); len(ps) != 0 {
			t.Fatalf("a fresh machine's projects before its pull: %v", ps)
		}
		f := fresh()
		f.pull(t)
		if ps := f.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("a fresh machine's projects: %v", ps)
		}
		sameHistory(t, a, b)
	})
}

// TestRemotePublishJoinsChecked: every pair is checked against the
// joins made here before any is published.
func TestRemotePublishJoinsChecked(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	// b publishes an alias under one old spelling before a joins it.
	sa, other := threeSpellings(t, a, b, func(sa *dupScene, other string) {
		addAlias(t, b, other, alias("c2", "b"))
		b.pushSel(t, PushSelection{Projects: []string{other}})
	})
	before := a.view(t).Gen
	for want, pairs := range map[string][]JoinPair{
		"isn't joined into":     {{sa.old, sa.canon}, {sa.canon, other}},
		"named as joined twice": {{sa.old, sa.canon}, {sa.old, sa.canon}},
		"one project":           {{sa.old, sa.canon}, {other, other}},
		"isn't a project ID":    {{sa.old, sa.canon}, {"other", sa.canon}},
		"no join to publish":    nil,
	} {
		res, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
		if err == nil || res != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %+v %v", want, res, err)
		}
	}
	if got := a.view(t).Gen; got != before {
		t.Fatalf("a refused run moved the remote to %d (was %d)", got, before)
	}
	// A dropped project that came back (the pull brings b's alias,
	// published under it) is found before the first pair goes out.
	a.pull(t)
	if here, err := a.e.hereUnder([]string{other}); err != nil || !here[other] {
		t.Fatalf("the project didn't come back: %v %v", here, err)
	}
	res, err := a.e.RemotePublishJoins(ctx, "shared", []JoinPair{{sa.old, sa.canon}, {other, sa.canon}}, RemotePublishJoinOptions{})
	if err == nil || res != nil || !strings.Contains(err.Error(), "is here again") {
		t.Fatalf("a project that came back: %+v %v", res, err)
	}
	if got := a.view(t).Gen; got != before {
		t.Fatalf("a refused run moved the remote to %d (was %d)", got, before)
	}
}

// TestRemotePublishJoinsStops: a pair the remote refuses stops the run,
// with the ones before it published and the ones after it not tried.
// Here the first publication puts a batch another machine published
// under the dropped project into the survivor's log, so the second
// needs a pull first.
func TestRemotePublishJoinsStops(t *testing.T) {
	ctx := context.Background()
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		sa, other := threeSpellings(t, a, b, func(sa *dupScene, other string) {
			addAlias(t, b, sa.old, alias("c2", "b"))
			b.pushSel(t, PushSelection{Projects: []string{sa.old}})
		})
		before := a.view(t).Gen
		pairs := []JoinPair{{sa.old, sa.canon}, {other, sa.canon}}
		res, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
		if err == nil || !strings.Contains(err.Error(), "pull first") {
			t.Fatalf("the second pair: %+v %v", res, err)
		}
		if res == nil || len(res.Published) != 1 || res.Published[0].AliasBatches != 1 || res.Stopped == nil || res.Stopped.JoinPair != pairs[1] || res.Stopped.State != JoinNotPublished || len(res.Left) != 0 {
			t.Fatalf("what was done: %+v", res)
		}
		v := a.view(t)
		if v.Gen != before+1 || v.Joined[sa.old] == nil || v.Joined[other] != nil {
			t.Fatalf("the remote at %d (was %d): %+v", v.Gen, before, v.Joined)
		}
		// Three pairs: the one after the refused one isn't tried.
		res, err = a.e.RemotePublishJoins(ctx, "shared", []JoinPair{pairs[1], pairs[0]}, RemotePublishJoinOptions{})
		if err == nil || len(res.Published) != 0 || res.Stopped.JoinPair != pairs[1] || !slices.Equal(res.Left, pairs[:1]) {
			t.Fatalf("refused first: %+v %v", res, err)
		}
		a.pull(t)
		res, err = a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
		if err != nil || len(res.Published) != 2 || !res.Published[0].Already || res.Published[1].Already || res.Published[1].Gen != before+2 {
			t.Fatalf("after the pull: %+v %v", res, err)
		}
		b.pull(t)
		if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
			t.Fatalf("b's projects: %v", ps)
		}
		sameHistory(t, a, b)
	})
}

// TestRemotePublishJoinsInterrupted: a later pair's publication stopped
// at each step leaves the earlier ones published, and the same run
// again finishes it.
func TestRemotePublishJoinsInterrupted(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"remote-join-objects", "remote-join-intent", "remote-join-gen", "remote-join-receipt"} {
		t.Run(step, func(t *testing.T) {
			a, b, _ := twoMachines(t)
			// A batch the second publication must move, so that every
			// step runs for it.
			sa, other := threeSpellings(t, a, b, func(sa *dupScene, other string) {
				addAlias(t, b, other, alias("c2", "b"))
				b.pushSel(t, PushSelection{Projects: []string{other}})
			})
			before := a.view(t).Gen
			pairs := []JoinPair{{sa.old, sa.canon}, {other, sa.canon}}
			a.e.step = stepAt(step, 2)
			res, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
			a.e.step = nil
			if err == nil || res == nil || len(res.Published) != 1 || res.Published[0].Gen != before+1 || res.Stopped.JoinPair != pairs[1] {
				t.Fatalf("the stopped run: %+v %v", res, err)
			}
			created := step == "remote-join-gen" || step == "remote-join-receipt"
			// The run says whether the pair's generation is out.
			wantState, wantGen := JoinNotPublished, before+2
			if created {
				wantState = JoinPublished
			} else if step == "remote-join-objects" {
				wantGen = 0
			}
			if res.Stopped.State != wantState || res.Stopped.Gen != wantGen {
				t.Fatalf("the stopped pair: %+v, want %s at %d", res.Stopped, wantState, wantGen)
			}
			if got := a.view(t).Gen; (got == before+2) != created {
				t.Fatalf("the remote is at %d after the stop (was %d)", got, before)
			}
			res, err = a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
			if err != nil || len(res.Published) != 2 || !res.Published[0].Already {
				t.Fatalf("the run again: %+v %v", res, err)
			}
			// An intent whose generation wasn't created is settled by
			// creating it, so the pair is found published already.
			if res.Published[1].Already != (step != "remote-join-objects") {
				t.Fatalf("the second pair, again: %+v", res.Published[1])
			}
			if p, _ := a.e.remoteFile("shared", remotePushIntentFile); fileExists(p) {
				t.Fatal("the intent is still there")
			}
			v := a.view(t)
			if v.Gen != before+2 || v.Joined[sa.old] == nil || v.Joined[other] == nil {
				t.Fatalf("the remote at %d: %+v", v.Gen, v.Joined)
			}
			b.pull(t)
			if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
				t.Fatalf("b's projects: %v", ps)
			}
			sameHistory(t, a, b)
		})
	}
}

// TestRemotePublishJoinsUnsettled: a run that can't finish what an
// earlier one left interrupted blames no pair of its own.
func TestRemotePublishJoinsUnsettled(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa, other := threeSpellings(t, a, b, nil)
	pairs := []JoinPair{{sa.old, sa.canon}, {other, sa.canon}}
	before := a.view(t).Gen
	a.e.step = stepAt("remote-join-intent", 2)
	res, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
	a.e.step = nil
	if err == nil || len(res.Published) != 1 || res.Stopped == nil || res.Stopped.State != JoinNotPublished || res.Stopped.Gen != before+2 {
		t.Fatalf("the stopped run: %+v %v", res, err)
	}
	// The saved intent can't be read: finishing it fails, before the
	// first pair (published already) is looked at.
	p, err := a.e.remoteFile("shared", remotePushIntentFile)
	if err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
	var un *PushUnsettled
	if !errors.As(err, &un) || res == nil || !res.Unsettled || res.Stopped != nil || len(res.Published) != 0 || !slices.Equal(res.Left, pairs) {
		t.Fatalf("with the intent unreadable: %+v %v", res, err)
	}
	// A dry run settles nothing, so it doesn't meet it.
	if _, err := a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{DryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if err := os.WriteFile(p, good, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = a.e.RemotePublishJoins(ctx, "shared", pairs, RemotePublishJoinOptions{})
	if err != nil || res.Unsettled || len(res.Published) != 2 || !res.Published[0].Already || !res.Published[1].Already {
		t.Fatalf("with the intent back: %+v %v", res, err)
	}
	if v := a.view(t); v.Gen != before+2 || v.Joined[other] == nil {
		t.Fatalf("the remote at %d: %+v", v.Gen, v.Joined)
	}
}

// TestRemotePublishJoinsChain: when the remote joins A into B and this
// machine has since joined B into C, publishing B into C puts A under
// C; naming A and C says so.
func TestRemotePublishJoinsChain(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	other := legacyProject(t, a.e, "ssh://git@github.com/team/proj.git")
	a.startIn(t, other)
	a.push(t)
	first := a.join(t, sa.old, other)
	a.push(t)
	a.publishJoin(t, first.Dropped, first.Survivor)
	a.join(t, first.Survivor, sa.canon)
	a.push(t)
	st, err := a.e.RemoteStatus(ctx, "shared")
	if err != nil || len(st.Unpublished) != 1 || st.Unpublished[0].Dropped != first.Survivor || st.Unpublished[0].Into != sa.canon {
		t.Fatalf("status: %+v %v", st, err)
	}
	_, err = a.e.RemotePublishJoins(ctx, "shared", []JoinPair{{first.Dropped, sa.canon}}, RemotePublishJoinOptions{})
	if err == nil || !strings.Contains(err.Error(), "publish-join shared "+first.Survivor+" "+sa.canon) {
		t.Fatalf("naming the first project: %v", err)
	}
	if _, err := a.e.RemotePublishJoins(ctx, "shared", []JoinPair{{first.Survivor, sa.canon}}, RemotePublishJoinOptions{}); err != nil {
		t.Fatal(err)
	}
	v := a.view(t)
	for _, id := range []string{first.Dropped, first.Survivor} {
		if j := v.Joined[id]; j == nil || j.Into != sa.canon {
			t.Fatalf("the remote's joins: %+v", v.Joined[id])
		}
	}
	if st, err := a.e.RemoteStatus(ctx, "shared"); err != nil || len(st.Unpublished) != 0 {
		t.Fatalf("status after: %+v %v", st, err)
	}
	b.pull(t)
	if ps := b.liveProjects(t); !slices.Equal(ps, []string{sa.canon}) {
		t.Fatalf("b's projects: %v", ps)
	}
	sameHistory(t, a, b)
}
