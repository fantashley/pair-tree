package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// clock gives m a clock the test moves.
func clock(m *machine) *time.Time {
	now := time.Now().UTC()
	m.e.Now = func() time.Time { return now }
	return &now
}

func maintain(t *testing.T, m *machine, opts MaintainOptions) *RemoteMaintenance {
	t.Helper()
	s, err := m.e.RemoteMaintain(context.Background(), "shared", opts)
	if err != nil {
		t.Fatalf("remote maintain: %v", err)
	}
	return s
}

func maintenanceOf(t *testing.T, m *machine) *MaintenanceStatus {
	t.Helper()
	st, err := m.e.RemoteMaintenanceStatus("shared")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func autoRun(t *testing.T, m *machine) {
	t.Helper()
	if err := m.e.AutoRun(context.Background()); err != nil {
		t.Fatalf("worker: %v", err)
	}
}

func stopAtStep(m *machine, step string) {
	m.e.step = func(name string) error {
		if name == step {
			return errors.New("stop")
		}
		return nil
	}
}

func TestRemoteMaintainSetting(t *testing.T) {
	a, _, _ := twoMachines(t)
	ctx := context.Background()
	wt, _, _ := a.start(t)
	a.push(t)
	if st := maintenanceOf(t, a); st != nil {
		t.Fatalf("a setting before any: %+v", st)
	}
	for name, opts := range map[string]MaintainOptions{
		"nothing to run": {},
		"too often":      {GC: true, Every: time.Hour},
		"short grace":    {GC: true, Grace: time.Hour},
	} {
		if _, err := a.e.RemoteMaintain(ctx, "shared", opts); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := a.e.RemoteMaintain(ctx, "nope", MaintainOptions{GC: true}); !errors.Is(err, ErrNoRemote) {
		t.Errorf("no such remote: %v", err)
	}
	if st := maintenanceOf(t, a); st != nil {
		t.Fatalf("a refused setting was written: %+v", st)
	}

	s := maintain(t, a, MaintainOptions{GC: true})
	if !s.GC || s.Compact || s.Every != DefaultMaintainEvery || s.Grace != DefaultMaintainGrace || s.RemoteKind != "folder" {
		t.Fatalf("setting: %+v", s)
	}
	autoRun(t, a)
	st := maintenanceOf(t, a)
	if st.GC == nil || st.GC.Last == nil || st.GC.Last.Outcome != AutoOK || st.Compact != nil || st.Disabled != "" {
		t.Fatalf("after a run: %+v %+v", st, st.GC)
	}
	// Status carries it.
	if res, err := a.e.RemoteStatus(ctx, "shared"); err != nil || res.Maintenance == nil || res.Maintenance.Setting.ID != s.ID {
		t.Fatalf("status: %+v, %v", res, err)
	}

	// Turning it on again is a new setting: the state starts over.
	s2 := maintain(t, a, MaintainOptions{GC: true, Compact: true, Every: 48 * time.Hour})
	if s2.ID == s.ID {
		t.Fatal("the same ID twice")
	}
	if st := maintenanceOf(t, a); st.GC != nil || st.Compact != nil || st.Setting.Every != 48*time.Hour {
		t.Fatalf("the old setting's state stayed: %+v", st)
	}

	// Restricting the remote stops it, visibly; it can't be turned on
	// there.
	if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{a.project(t, wt)}}); err != nil {
		t.Fatal(err)
	}
	if st := maintenanceOf(t, a); !strings.Contains(st.Disabled, "restricted") {
		t.Fatalf("restricted: %q", st.Disabled)
	}
	if due, err := a.e.maintainDue(a.e.now()); err != nil || len(due) != 0 {
		t.Fatalf("due on a restricted remote: %+v, %v", due, err)
	}
	if _, err := a.e.RemoteMaintain(ctx, "shared", MaintainOptions{GC: true}); !errors.Is(err, ErrRemoteRestricted) {
		t.Fatalf("turning it on, restricted: %v", err)
	}
	// Lifting the restriction restores nothing: what was turned on was
	// the remote as it was then.
	if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Unrestricted: true}); err != nil {
		t.Fatal(err)
	}
	if st := maintenanceOf(t, a); !strings.Contains(st.Disabled, "configuration changed") {
		t.Fatalf("unrestricted again: %q", st.Disabled)
	}
	if due, err := a.e.maintainDue(a.e.now()); err != nil || len(due) != 0 {
		t.Fatalf("due after the restriction was lifted: %+v, %v", due, err)
	}
	if err := a.e.AutoRun(ctx); err != nil {
		t.Fatal(err)
	}
	if st := maintenanceOf(t, a); st.GC != nil {
		t.Fatalf("it ran: %+v", st.GC)
	}
	// A version that doesn't know the ID drops it at any write.
	s3 := maintain(t, a, MaintainOptions{GC: true})
	if st := maintenanceOf(t, a); st.Disabled != "" || s3.RemoteConfig == "" {
		t.Fatalf("turned on again: %q, %+v", st.Disabled, s3)
	}
	raw, err := a.e.remoteRaw("shared")
	if err != nil || raw.ConfigID != s3.RemoteConfig {
		t.Fatalf("config: %+v, %v", raw, err)
	}
	raw.ConfigID = ""
	if err := a.e.saveRemote(raw); err != nil {
		t.Fatal(err)
	}
	if st := maintenanceOf(t, a); !strings.Contains(st.Disabled, "configuration changed") {
		t.Fatalf("after an older version's write: %q", st.Disabled)
	}
	// A write that changes nothing the setting relies on keeps it.
	s4 := maintain(t, a, MaintainOptions{GC: true})
	if raw, err = a.e.remoteRaw("shared"); err != nil {
		t.Fatal(err)
	}
	if err := a.e.saveRemote(raw); err != nil {
		t.Fatal(err)
	}
	if st := maintenanceOf(t, a); st.Disabled != "" || st.Setting.ID != s4.ID {
		t.Fatalf("after a write that changed nothing: %q", st.Disabled)
	}

	if s := maintain(t, a, MaintainOptions{Off: true}); s != nil {
		t.Fatalf("off: %+v", s)
	}
	if st := maintenanceOf(t, a); st != nil {
		t.Fatalf("after off: %+v", st)
	}
	rdir := filepath.Join(a.e.s.Root(), "remotes", "shared")
	for _, f := range []string{maintainFile, maintainStateFile} {
		if _, err := os.Lstat(filepath.Join(rdir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s stayed: %v", f, err)
		}
	}
	// Off twice is fine.
	maintain(t, a, MaintainOptions{Off: true})
}

// The worker runs a gc when it is due, and not before: what a delete
// left is retired, then removed once its grace is over.
func TestMaintainGC(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		d := newDeleteScene(t, a, b, "")
		now := clock(a)
		r := remoteOf(t, a)
		a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
		starts := 0
		a.e.StartAuto = func() error { starts++; return nil }

		// Nothing is due, or started, without a setting.
		if w := a.e.AutoDispatch(context.Background(), a.project(t, d.wt2), d.co2); len(w) != 0 || starts != 0 {
			t.Fatalf("no setting: %q, %d starts", w, starts)
		}
		autoRun(t, a)
		if v := freshView(t, r); v.Gen != 2 {
			t.Fatalf("a worker without a setting wrote generation %d", v.Gen)
		}

		s := maintain(t, a, MaintainOptions{GC: true})
		// Any dispatch starts the worker for it.
		if w := a.e.AutoDispatch(context.Background(), a.project(t, d.wt2), d.co2); len(w) != 0 || starts != 1 {
			t.Fatalf("due: %q, %d starts", w, starts)
		}
		// A watch's next ticks don't start it again while it is on its
		// way, or can't run.
		if w := a.e.AutoDispatch(context.Background(), a.project(t, d.wt2), d.co2); len(w) != 0 || starts != 1 {
			t.Fatalf("a second tick: %q, %d starts", w, starts)
		}
		*now = now.Add(maintainRestart)
		if w := a.e.AutoDispatch(context.Background(), a.project(t, d.wt2), d.co2); len(w) != 0 || starts != 2 {
			t.Fatalf("after a while: %q, %d starts", w, starts)
		}
		autoRun(t, a)
		st := maintenanceOf(t, a)
		l := st.GC.Last
		if l.Outcome != AutoOK || l.Gen != 3 || l.Retired == 0 || l.Deleted != 0 || l.Kept == 0 || !st.GC.Next.Equal(now.Add(s.Every)) {
			t.Fatalf("first gc: %+v, next %s", l, st.GC.Next)
		}
		if !slices.Contains(payloads(t, r), blobKey(d.onlyT1Blob)) {
			t.Fatal("the blob went before its grace")
		}

		// Not due: no dispatch, and a worker does nothing.
		*now = now.Add(s.Every - time.Minute)
		if w := a.e.AutoDispatch(context.Background(), a.project(t, d.wt2), d.co2); len(w) != 0 || starts != 2 {
			t.Fatalf("not due: %q, %d starts", w, starts)
		}
		autoRun(t, a)
		if got := maintenanceOf(t, a).GC.Last; !got.Time.Equal(l.Time) {
			t.Fatalf("ran before it was due: %+v", got)
		}

		*now = now.Add(time.Minute)
		autoRun(t, a)
		l = maintenanceOf(t, a).GC.Last
		if l.Outcome != AutoOK || l.Deleted == 0 || l.Gen != 0 {
			t.Fatalf("second gc: %+v", l)
		}
		if slices.Contains(payloads(t, r), blobKey(d.onlyT1Blob)) {
			t.Fatal("the blob stayed")
		}
		checkRemote(t, a, true)
		b.pull(t)
		c := fresh()
		c.pull(t)
		if _, err := c.e.Thread(d.t2); err != nil {
			t.Fatal(err)
		}
	})
}

// An automatic compaction never makes the first: it says so once, and
// runs once a person has.
func TestMaintainCompact(t *testing.T) {
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	wt, thread, co := a.start(t)
	a.push(t)
	b.pull(t)
	now := clock(a)
	r := remoteOf(t, a)
	s := maintain(t, a, MaintainOptions{Compact: true})
	autoRun(t, a)
	st := maintenanceOf(t, a)
	l := st.Compact.Last
	if l.Outcome != AutoSkipped || !l.Person || !strings.Contains(l.Message, "remote compact shared") || !st.Compact.Next.Equal(now.Add(s.Every)) {
		t.Fatalf("no fence: %+v, next %s", l, st.Compact.Next)
	}
	if v := freshView(t, r); v.Gen != 1 || v.Fence != 0 {
		t.Fatalf("it compacted: generation %d, fence %d", v.Gen, v.Fence)
	}
	project := a.project(t, wt)
	if w := a.e.AutoDispatch(ctx, project, co); len(w) != 1 || !strings.Contains(w[0], "never been compacted") {
		t.Fatalf("warning: %q", w)
	}
	if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 {
		t.Fatalf("warned twice: %q", w)
	}
	// The same thing found again isn't said again.
	*now = now.Add(s.Every)
	autoRun(t, a)
	if l := maintenanceOf(t, a).Compact.Last; !l.Time.Equal(*now) || !l.Reported {
		t.Fatalf("second look: %+v", l)
	}
	if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 {
		t.Fatalf("warned again: %q", w)
	}

	a.compact(t, RemoteCompactOptions{}) // 2, the fence
	a.work(t, thread, co, "one.txt", "one\n")
	a.push(t) // 3
	*now = now.Add(s.Every)
	autoRun(t, a)
	l = maintenanceOf(t, a).Compact.Last
	if l.Outcome != AutoOK || l.Gen != 4 || l.Checkpoint != 4 || l.Person {
		t.Fatalf("compaction: %+v", l)
	}
	if v := freshView(t, r); v.Gen != 4 || v.Fence != 2 {
		t.Fatalf("remote: generation %d, fence %d", v.Gen, v.Fence)
	}
	b.pull(t)
	// gc and compaction of one setting: one a pass, gc first.
	maintain(t, a, MaintainOptions{GC: true, Compact: true})
	due, err := a.e.maintainDue(a.e.now())
	if err != nil || len(due) != 2 || due[0].op != OpGC || due[1].op != OpCompact {
		t.Fatalf("due: %+v, %v", due, err)
	}
	autoRun(t, a)
	if st := maintenanceOf(t, a); st.GC == nil || st.GC.Last.Outcome != AutoOK || st.Compact == nil || st.Compact.Last.Outcome != AutoOK {
		t.Fatalf("both: %+v", st)
	}
}

// What a person must settle is left alone: an interrupted push or pull,
// a remote name another command holds.
func TestMaintainWaits(t *testing.T) {
	t.Run("push", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		ctx := context.Background()
		d := newDeleteScene(t, a, b, dir)
		a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
		now := clock(a)
		a.work(t, d.t2, d.co2, "more.txt", "more\n")
		stopAtStep(a, "remote-push-gen")
		if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
			t.Fatal("push didn't stop")
		}
		a.e.step = nil
		intent := filepath.Join(a.e.s.Root(), "remotes", "shared", remotePushIntentFile)
		if _, err := os.Lstat(intent); err != nil {
			t.Fatal(err)
		}
		maintain(t, a, MaintainOptions{GC: true})
		autoRun(t, a)
		st := maintenanceOf(t, a)
		l := st.GC.Last
		if l.Outcome != AutoSkipped || !strings.Contains(l.Message, "interrupted push") || st.GC.Attempts != 1 || !st.GC.Next.Equal(now.Add(time.Minute)) {
			t.Fatalf("with an intent: %+v, %+v", l, st.GC)
		}
		if _, err := os.Lstat(intent); err != nil {
			t.Fatalf("the worker settled the intent: %v", err)
		}
		if v := freshView(t, remoteOf(t, a)); v.Gen != 3 {
			t.Fatalf("generation %d", v.Gen)
		}
		// A person settles it, and is told once, however often it
		// is found again.
		if !l.Person {
			t.Fatalf("not a person's: %+v", l)
		}
		if w := a.e.AutoDispatch(ctx, a.project(t, d.wt2), d.co2); len(w) != 1 || !strings.Contains(w[0], "interrupted push") {
			t.Fatalf("warning: %q", w)
		}
		*now = now.Add(time.Minute)
		autoRun(t, a)
		if st := maintenanceOf(t, a); st.GC.Attempts != 2 || !st.GC.Next.Equal(now.Add(2*time.Minute)) {
			t.Fatalf("second try: %+v", st.GC)
		}
		if w := a.e.AutoDispatch(ctx, a.project(t, d.wt2), d.co2); len(w) != 0 {
			t.Fatalf("warned twice: %q", w)
		}
		*now = now.Add(time.Minute)
		a.push(t)
		*now = now.Add(time.Minute)
		autoRun(t, a)
		if st := maintenanceOf(t, a); st.GC.Last.Outcome != AutoOK || st.GC.Attempts != 0 {
			t.Fatalf("after the push: %+v", st.GC.Last)
		}
	})
	t.Run("pull", func(t *testing.T) {
		a, b, dir := twoMachines(t)
		ctx := context.Background()
		d := newDeleteScene(t, a, b, dir)
		a.work(t, d.t2, d.co2, "more.txt", "more\n")
		a.push(t)
		stopAtStep(b, "remote-pull-journal")
		if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
			t.Fatal("pull didn't stop")
		}
		b.e.step = nil
		maintain(t, b, MaintainOptions{GC: true})
		autoRun(t, b)
		if l := maintenanceOf(t, b).GC.Last; l.Outcome != AutoSkipped || !l.Person || !strings.Contains(l.Message, "interrupted pull") {
			t.Fatalf("with a journal: %+v", l)
		}
		if v := freshView(t, remoteOf(t, b)); v.Gen != 2 {
			t.Fatalf("generation %d", v.Gen)
		}
		b.pull(t)
	})
	t.Run("busy", func(t *testing.T) {
		a, _, _ := twoMachines(t)
		a.start(t)
		a.push(t)
		defer func(d time.Duration) { maintainLockWait = d }(maintainLockWait)
		maintainLockWait = 50 * time.Millisecond
		maintain(t, a, MaintainOptions{GC: true})
		unlock, err := a.e.s.LockRemote(context.Background(), "shared")
		if err != nil {
			t.Fatal(err)
		}
		autoRun(t, a)
		unlock()
		if l := maintenanceOf(t, a).GC.Last; l.Outcome != AutoSkipped || !strings.Contains(l.Message, "busy") {
			t.Fatalf("busy: %+v", l)
		}
	})
}

// A setting replaced, or turned off, after the worker chose it runs
// nothing and records nothing.
func TestMaintainStale(t *testing.T) {
	for _, how := range []string{"replaced", "off", "restricted"} {
		t.Run(how, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			ctx := context.Background()
			d := newDeleteScene(t, a, b, dir)
			a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
			maintain(t, a, MaintainOptions{GC: true})
			a.e.step = func(name string) error {
				if name != "maintain-run" {
					return nil
				}
				a.e.step = nil
				switch how {
				case "replaced":
					// Not due at once would be another test: compaction
					// only, which this remote refuses.
					maintain(t, a, MaintainOptions{Compact: true})
				case "off":
					maintain(t, a, MaintainOptions{Off: true})
				case "restricted":
					if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{a.project(t, d.wt2)}}); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			autoRun(t, a)
			if v := freshView(t, remoteOf(t, a)); v.Gen != 2 {
				t.Fatalf("a stale gc wrote generation %d", v.Gen)
			}
			st := maintenanceOf(t, a)
			switch how {
			case "replaced":
				if st.GC != nil || st.Compact == nil || st.Compact.Last.Outcome != AutoSkipped {
					t.Fatalf("state: %+v", st)
				}
			case "off":
				if st != nil {
					t.Fatalf("state: %+v", st)
				}
			case "restricted":
				if st.GC != nil || st.Disabled == "" {
					t.Fatalf("state: %+v", st)
				}
			}
		})
	}
}

// A worker that dies anywhere in a run leaves a remote the next run, or
// a manual one, finishes.
func TestMaintainInterrupted(t *testing.T) {
	for _, step := range []string{"maintain-run", "remote-gc-retire", "remote-gc-delete", "maintain-record"} {
		t.Run("gc/"+step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			d := newDeleteScene(t, a, b, dir)
			a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
			now := clock(a)
			s := maintain(t, a, MaintainOptions{GC: true})
			if step != "remote-gc-retire" {
				// A first run retires what the delete left; the one
				// interrupted is past its grace, and removes it.
				autoRun(t, a)
				*now = now.Add(s.Every)
			}
			stopAtStep(a, step)
			if err := a.e.AutoRun(context.Background()); err == nil {
				t.Fatal("the worker didn't stop")
			}
			a.e.step = nil
			if got := maintenanceOf(t, a).GC; got != nil && got.Last.Time.Equal(*now) {
				t.Fatalf("an outcome was recorded: %+v", got.Last)
			}
			// Still due: the next worker runs it.
			autoRun(t, a)
			st := maintenanceOf(t, a)
			if l := st.GC.Last; l.Outcome != AutoOK || !l.Time.Equal(*now) || !st.GC.Next.Equal(now.Add(s.Every)) {
				t.Fatalf("the run after: %+v", l)
			}
			checkRemote(t, a, step != "remote-gc-retire")
			b.pull(t)
			c := newMachineOn(t, dir, a.repo)
			c.pull(t)
			if _, err := c.e.Thread(d.t2); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, step := range []string{"remote-compact-gen", "remote-compact-ckpt", "remote-compact-receipt", "remote-compact-delete", "maintain-record"} {
		t.Run("compact/"+step, func(t *testing.T) {
			a, b, dir := twoMachines(t)
			compactScene(t, a, b)
			now := clock(a)
			s := maintain(t, a, MaintainOptions{Compact: true})
			stopAtStep(a, step)
			if err := a.e.AutoRun(context.Background()); err == nil {
				t.Fatal("the worker didn't stop")
			}
			a.e.step = nil
			if st := maintenanceOf(t, a); st.Compact != nil {
				t.Fatalf("an outcome was recorded: %+v", st.Compact)
			}
			autoRun(t, a)
			st := maintenanceOf(t, a)
			if l := st.Compact.Last; l.Outcome != AutoOK || l.Checkpoint != 4 || !st.Compact.Next.Equal(now.Add(s.Every)) {
				t.Fatalf("the run after: %+v", l)
			}
			r := remoteOf(t, a)
			if got := numbered(t, r, "ckpt/"); !slices.Equal(got, []int64{4}) {
				t.Fatalf("checkpoints: %v", got)
			}
			b.pull(t)
			c := newMachineOn(t, dir, a.repo)
			c.pull(t)
		})
	}
}

// Transfers come first: maintenance runs only when none is due.
func TestMaintainAfterTransfers(t *testing.T) {
	a, b, dir := twoMachines(t)
	d := newDeleteScene(t, a, b, dir)
	a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
	project := a.project(t, d.wt2)
	autoBoth(t, a, AutoOptions{Push: true, Pull: true}, project)
	maintain(t, a, MaintainOptions{GC: true})
	askPull(t, a, project)
	var order []string
	a.e.step = func(name string) error {
		if name == "maintain-run" || name == "auto-claim" {
			order = append(order, name)
		}
		return nil
	}
	autoRun(t, a)
	a.e.step = nil
	if len(order) < 2 || order[0] != "auto-claim" || order[len(order)-1] != "maintain-run" {
		t.Fatalf("order: %q", order)
	}
	if l := maintenanceOf(t, a).GC.Last; l == nil || l.Outcome != AutoOK {
		t.Fatalf("gc: %+v", l)
	}
}

// A fence whose checkpoint was never written is a fence: a person made
// it, and the worker finishes it.
func TestMaintainInterruptedFence(t *testing.T) {
	a, b, _ := twoMachines(t)
	a.start(t)
	a.push(t)
	b.pull(t)
	stopAtStep(a, "remote-compact-gen")
	if _, err := a.e.RemoteCompact(context.Background(), "shared", RemoteCompactOptions{}); err == nil {
		t.Fatal("compact didn't stop")
	}
	a.e.step = nil
	r := remoteOf(t, a)
	if got := numbered(t, r, "ckpt/"); len(got) != 0 {
		t.Fatalf("checkpoints: %v", got)
	}
	// Another machine's worker finishes it.
	maintain(t, b, MaintainOptions{Compact: true})
	autoRun(t, b)
	if l := maintenanceOf(t, b).Compact.Last; l.Outcome != AutoOK || l.Checkpoint != 2 {
		t.Fatalf("compaction: %+v", l)
	}
	if got := numbered(t, r, "ckpt/"); !slices.Equal(got, []int64{2}) {
		t.Fatalf("checkpoints: %v", got)
	}
	a.pull(t)
}

// Two machines maintain one remote: each run finds what the other did.
func TestMaintainTwoMachines(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, fresh func() *machine) {
		d := newDeleteScene(t, a, b, "")
		a.compact(t, RemoteCompactOptions{}) // the fence
		a.remoteDelete(t, RemoteDeleteOptions{Threads: []string{d.t1}})
		na, nb := clock(a), clock(b)
		*nb = *na
		for _, m := range []*machine{a, b} {
			maintain(t, m, MaintainOptions{GC: true, Compact: true})
		}
		for round := range 3 {
			for _, m := range []*machine{a, b} {
				autoRun(t, m)
				st := maintenanceOf(t, m)
				if st.GC.Last.Outcome != AutoOK || st.Compact.Last.Outcome != AutoOK {
					t.Fatalf("round %d: gc %+v, compaction %+v", round, st.GC.Last, st.Compact.Last)
				}
			}
			a.work(t, d.t2, d.co2, "more.txt", strings.Repeat("m\n", round+1))
			a.push(t)
			*na = na.Add(DefaultMaintainEvery)
			*nb = *na
		}
		r := remoteOf(t, a)
		if slices.Contains(payloads(t, r), blobKey(d.onlyT1Blob)) {
			t.Fatal("the deleted thread's blob stayed")
		}
		checkRemote(t, a, false)
		b.pull(t)
		c := fresh()
		c.pull(t)
		if _, err := c.e.Thread(d.t2); err != nil {
			t.Fatal(err)
		}
	})
}

// A worker that can't run, or can't record, isn't started at every
// tick: not while a person's join is unfinished, and not for a remote
// whose state can't be written, which is said once and doesn't keep
// the other remotes waiting.
func TestMaintainNoRestarts(t *testing.T) {
	t.Run("join", func(t *testing.T) {
		a, _, _ := twoMachines(t)
		ctx := context.Background()
		wt, _, co := a.start(t)
		a.push(t)
		maintain(t, a, MaintainOptions{GC: true})
		starts := 0
		a.e.StartAuto = func() error { starts++; return nil }
		if err := os.WriteFile(a.e.s.JoinPendingPath(), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		project := a.project(t, wt)
		for range 3 {
			if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 || starts != 0 {
				t.Fatalf("with a join pending: %q, %d starts", w, starts)
			}
		}
		// A journal a dead worker left is the next worker's: one
		// start, then none for a while.
		now := clock(a)
		if err := os.WriteFile(a.e.s.JoinPendingPath(), []byte(`{"worker":true}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if j, err := a.e.readJoinJournal(); err != nil || j == nil || !j.Worker {
			t.Fatalf("journal: %+v, %v", j, err)
		}
		for range 3 {
			if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 || starts != 1 {
				t.Fatalf("with a worker's join pending: %q, %d starts", w, starts)
			}
		}
		*now = now.Add(maintainRestart)
		if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 || starts != 2 {
			t.Fatalf("a while later: %q, %d starts", w, starts)
		}
		if err := os.Remove(a.e.s.JoinPendingPath()); err != nil {
			t.Fatal(err)
		}
		if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 || starts != 3 {
			t.Fatalf("after it: %q, %d starts", w, starts)
		}
	})
	t.Run("unwritable", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root writes anywhere")
		}
		a, _, _ := twoMachines(t)
		ctx := context.Background()
		wt, _, co := a.start(t)
		a.push(t)
		// A second remote, after the first by name.
		if _, err := a.e.RemoteAdd(ctx, "zz", filepath.Join(t.TempDir(), "zz")); err != nil {
			t.Fatal(err)
		}
		if _, err := a.e.RemotePush(ctx, "zz", PushOptions{}); err != nil {
			t.Fatal(err)
		}
		maintain(t, a, MaintainOptions{GC: true})
		if _, err := a.e.RemoteMaintain(ctx, "zz", MaintainOptions{GC: true}); err != nil {
			t.Fatal(err)
		}
		rdir := filepath.Join(a.e.s.Root(), "remotes", "shared")
		if err := os.Chmod(rdir, 0o555); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(rdir, 0o755)
		starts := 0
		a.e.StartAuto = func() error { starts++; return nil }
		project := a.project(t, wt)
		w := a.e.AutoDispatch(ctx, project, co)
		if len(w) != 1 || !strings.Contains(w[0], "remote shared can't run") || starts != 1 {
			t.Fatalf("first tick: %q, %d starts", w, starts)
		}
		// The worker maintains the other remote, never the one it
		// couldn't record, and says why it failed.
		if err := a.e.AutoRun(ctx); err == nil || !strings.Contains(err.Error(), "remote shared") {
			t.Fatalf("worker: %v", err)
		}
		if v := freshView(t, remoteOf(t, a)); v.Gen != 1 {
			t.Fatalf("the unrecordable remote was maintained: generation %d", v.Gen)
		}
		st, err := a.e.RemoteMaintenanceStatus("zz")
		if err != nil || st.GC == nil || st.GC.Last == nil || st.GC.Last.Outcome != AutoOK {
			t.Fatalf("the other remote: %+v, %v", st, err)
		}
		// Later ticks start nothing and say nothing more.
		for range 3 {
			if w := a.e.AutoDispatch(ctx, project, co); len(w) != 0 || starts != 1 {
				t.Fatalf("later tick: %q, %d starts", w, starts)
			}
		}
	})
}
