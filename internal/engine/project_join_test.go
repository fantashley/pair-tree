package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/store"
)

const (
	joinLegacyURL = "git@github.com:team/proj.git"
	joinCanonURL  = "https://github.com/team/proj"
)

// dupScene is a machine with two projects of one repository: old,
// recorded under the URL as written, and canon, under its canonical
// form; each with a worktree, a thread and a checkout.
type dupScene struct {
	m          *machine
	old, canon string
	wOld       string
	wCanon     string
	tOld       string
	coOld      string
}

// startIn records a worktree of the machine's clone in project (the
// folder's own if empty), mounts it and makes a thread owning it.
func (m *machine) startIn(t *testing.T, project string) (wt, thread, dir string) {
	t.Helper()
	c := create(t, m.e, CreateOptions{Repo: m.repo, Project: project})
	if project != "" && c.Project.ID != project {
		t.Fatalf("created in %s, not %s", c.Project.ID, project)
	}
	dir = mount(t, m.e, MountOptions{Worktree: c.Worktree.ID, Dir: filepath.Join(t.TempDir(), "co")}).Path
	tc, err := m.e.CreateThread(context.Background(), ThreadOptions{Prompt: "add a feature", Author: "ashley", Worktree: c.Worktree.ID})
	if err != nil {
		t.Fatal(err)
	}
	return c.Worktree.ID, tc.Thread.ID, dir
}

// duplicate gives the machine the two projects.
func duplicate(t *testing.T, m *machine) *dupScene {
	t.Helper()
	setOrigin(t, m.repo, joinLegacyURL)
	sc := &dupScene{m: m, canon: ProjectID(IdentityRemote, joinCanonURL)}
	sc.old = legacyProject(t, m.e, joinLegacyURL)
	sc.wOld, sc.tOld, sc.coOld = m.startIn(t, "")
	if got := m.project(t, sc.wOld); got != sc.old {
		t.Fatalf("the clone's own spelling gave %s, not %s", got, sc.old)
	}
	sc.wCanon, _, _ = m.startIn(t, sc.canon)
	return sc
}

func (m *machine) join(t *testing.T, a, b string) *ProjectJoin {
	t.Helper()
	res, err := m.e.JoinProjects(context.Background(), ProjectJoinOptions{A: a, B: b})
	if err != nil {
		t.Fatalf("join %s %s: %v", a, b, err)
	}
	return res
}

// checkJoined checks that old is gone into canon on the machine.
func (sc *dupScene) checkJoined(t *testing.T) {
	t.Helper()
	m := sc.m
	if _, err := m.e.Project(sc.old); !errors.Is(err, ErrNotFound) {
		t.Errorf("the dropped project: %v", err)
	}
	if d, _, err := m.e.PendingJoin(); err != nil || d != "" {
		t.Errorf("pending join %q %v", d, err)
	}
	for _, w := range []string{sc.wOld, sc.wCanon} {
		if got := m.project(t, w); got != sc.canon {
			t.Errorf("worktree %s is in %s", w, got)
		}
	}
	if to, redirected, err := m.e.ResolveProject(sc.old); err != nil || !redirected || to != sc.canon {
		t.Errorf("redirect: %s %v %v", to, redirected, err)
	}
	// A fresh handle takes locks again, and the clone's own spelling
	// finds the survivor.
	s, err := store.Open(m.e.s.Root())
	if err != nil {
		t.Fatal(err)
	}
	held, err := s.Lock(context.Background())
	if err != nil {
		t.Fatalf("locks after the join: %v", err)
	}
	held.Release()
	if res := create(t, m.e, CreateOptions{Repo: m.repo}); res.Project.ID != sc.canon || res.ProjectCreated {
		t.Errorf("the old spelling finds %s (created %v)", res.Project.ID, res.ProjectCreated)
	}
	if res := create(t, m.e, CreateOptions{Repo: m.repo, Project: sc.old}); res.Project.ID != sc.canon {
		t.Errorf("--project with the dropped ID finds %s", res.Project.ID)
	}
	if _, err := m.e.CommitIndex(context.Background(), sc.canon); err != nil {
		t.Errorf("commit index: %v", err)
	}
	// The checkout of a moved worktree still syncs.
	write(t, sc.coOld, "after.txt", "after\n", 0o644)
	doSync(t, m.e, sc.coOld, SyncOptions{Agent: "claude-code"})
}

func TestProjectJoin(t *testing.T) {
	ctx := context.Background()
	m, _, _ := twoMachines(t)
	sc := duplicate(t, m)
	// Aliases: one only the old project has, one both name, and one the
	// survivor's log holds already (it came through another machine).
	addAlias(t, m, sc.old, alias("c1", "old"))
	addAlias(t, m, sc.old, alias("c2", "old"))
	addAlias(t, m, sc.canon, alias("c2", "canon"))
	addAlias(t, m, sc.canon, alias("c3", "canon"))
	recs, err := m.e.readAliases(sc.old)
	if err != nil {
		t.Fatal(err)
	}
	copied := alias("c1", "old")
	copied.FirstBatch = recs[0].Batch
	addAlias(t, m, sc.canon, copied)
	addAlias(t, m, sc.canon, unalias("c1"))

	// Records naming the old project, a restricted remote taking both,
	// and the same automatic mapping on both.
	ip, err := m.e.s.AdoptPath("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.e.s.WriteJSON(ip, &adoptIntent{Path: "/nowhere", Worktree: "wt_000000000000", Project: sc.old}); err != nil {
		t.Fatal(err)
	}
	wp, err := m.e.s.WorkspacePath("fedcba9876543210")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.e.s.WriteJSON(wp, &workspaceRecord{Op: workspaceAdd, Path: "/nowhere-ws", Project: sc.old}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{sc.old, sc.canon}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{sc.old, sc.canon} {
		if _, err := m.e.AutoConfigure(ctx, AutoOptions{Project: p, Remote: "shared", Push: true}); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := m.e.AutoMappingOf(sc.canon)

	// The dry run plans the same join for either order, and writes
	// nothing.
	for _, pair := range [][2]string{{sc.old, sc.canon}, {sc.canon, sc.old}} {
		dry, err := m.e.JoinProjects(ctx, ProjectJoinOptions{A: pair[0], B: pair[1], DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if !dry.DryRun || dry.Dropped != sc.old || dry.Survivor != sc.canon || dry.Evidence != "canonical" {
			t.Fatalf("dry run %+v", dry)
		}
	}
	if _, err := m.e.Project(sc.old); err != nil {
		t.Fatalf("after the dry run: %v", err)
	}

	res := m.join(t, sc.canon, sc.old)
	if res.Dropped != sc.old || res.Survivor != sc.canon || !slices.Equal(res.Worktrees, []string{sc.wOld}) {
		t.Fatalf("join %+v", res)
	}
	if res.AliasBatches != 1 || res.AliasSkipped != 1 || res.Records != 2 {
		t.Errorf("counts %+v", res)
	}
	if want := []AliasOverlap{{Project: sc.canon, To: "c2", Kind: KindAlias}}; !slices.Equal(res.Overlaps, want) {
		t.Errorf("overlaps %+v", res.Overlaps)
	}
	if len(res.Remotes) != 1 || !slices.Equal(res.Remotes[0].After, []string{sc.canon}) {
		t.Errorf("remotes %+v", res.Remotes)
	}
	sc.checkJoined(t)
	// The fold: the survivor's unalias of the copied statement holds,
	// the appended alias of c2 is last, c3 is untouched.
	if got, want := liveAuthors(t, m, sc.canon), map[string]string{"c2": "old", "c3": "canon"}; !mapsEqual(got, want) {
		t.Errorf("live aliases %v", got)
	}
	raw, err := m.e.remoteRaw("shared")
	if err != nil || !slices.Equal(raw.Projects, []string{sc.canon}) {
		t.Errorf("list %v %v", raw, err)
	}
	after, err := m.e.AutoMappingOf(sc.canon)
	if err != nil || after == nil || after.ID == before.ID || after.Remote != "shared" || !after.Push || after.RemoteLocation != before.RemoteLocation {
		t.Errorf("mapping %+v %v", after, err)
	}
	for _, p := range []string{ip, wp} {
		var rec struct {
			Project string `json:"project"`
			Path    string `json:"path"`
		}
		if err := store.ReadJSON(p, &rec); err != nil || rec.Project != sc.canon || rec.Path == "" {
			t.Errorf("%s: %+v %v", p, rec, err)
		}
	}
	rs, err := m.e.Redirects()
	if err != nil || len(rs) != 1 || rs[0].Identity != joinLegacyURL || len(rs[0].Aliases) != 2 {
		t.Errorf("redirects %+v %v", rs, err)
	}
	// Naming the dropped project again says where it went; a list given
	// its ID stores the survivor.
	if _, err := m.e.JoinProjects(ctx, ProjectJoinOptions{A: sc.old, B: sc.canon}); err == nil || !strings.Contains(err.Error(), "joined into") {
		t.Errorf("a second join: %v", err)
	}
	if got, err := m.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{sc.old}}); err != nil || !slices.Equal(got.Projects, []string{sc.canon}) {
		t.Errorf("remote projects with the dropped ID: %+v %v", got, err)
	}
	l, err := m.e.ListProjects()
	if err != nil || len(l.Redirects) != 1 || len(l.Joining) != 0 {
		t.Errorf("list %+v %v", l, err)
	}
}

func TestProjectJoinSurvivor(t *testing.T) {
	ctx := context.Background()
	e := newEngine(t)
	a := legacyProject(t, e, "git@github.com:o/r")
	b := legacyProject(t, e, "git@github.com:o/r.git")
	other := legacyProject(t, e, "git@github.com:x/y")
	path := &Project{ID: ProjectID(IdentityPath, "/srv/r"), IdentityKind: IdentityPath, Identity: "/srv/r", Created: e.now()}
	if err := e.writeProject(path); err != nil {
		t.Fatal(err)
	}
	// Two old spellings: the smaller ID survives, either way round.
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		dry, err := e.JoinProjects(ctx, ProjectJoinOptions{A: pair[0], B: pair[1], DryRun: true})
		if err != nil || dry.Survivor != min(a, b) || dry.Dropped != max(a, b) {
			t.Fatalf("two old spellings: %+v %v", dry, err)
		}
	}
	for name, pair := range map[string][2]string{"another repository": {a, other}, "a folder's project": {a, path.ID}} {
		if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: pair[0], B: pair[1]}); !errors.Is(err, ErrNotJoinable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A project pulled without its identity isn't joined.
	blank := &Project{ID: "proj_0000000000aa", IdentityKind: IdentityRemote, Created: e.now()}
	if err := e.writeProject(blank); err != nil {
		t.Fatal(err)
	}
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: a, B: blank.ID}); !errors.Is(err, ErrNotJoinable) {
		t.Errorf("no identity: %v", err)
	}
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: a, B: "proj_0000000000bb"}); err == nil {
		t.Error("joined a project that isn't here")
	}
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{}); !errors.Is(err, ErrNoJoin) {
		t.Errorf("nothing to finish: %v", err)
	}
	// Joining b into a, then the canonical project with a: the redirect
	// from b follows.
	lo, hi := min(a, b), max(a, b)
	if res, err := e.JoinProjects(ctx, ProjectJoinOptions{A: a, B: b}); err != nil || res.Survivor != lo {
		t.Fatalf("join: %+v %v", res, err)
	}
	canon := create(t, e, CreateOptions{Repo: spelled(t, "ssh://git@github.com/o/r").Dir, Project: ProjectID(IdentityRemote, ghURL)})
	if res, err := e.JoinProjects(ctx, ProjectJoinOptions{A: lo, B: canon.Project.ID}); err != nil || res.Survivor != canon.Project.ID {
		t.Fatalf("join into the canonical project: %+v %v", res, err)
	}
	for _, id := range []string{lo, hi} {
		if to, _, err := e.ResolveProject(id); err != nil || to != canon.Project.ID {
			t.Errorf("%s leads to %s (%v)", id, to, err)
		}
	}
	for _, url := range []string{"git@github.com:o/r", "git@github.com:o/r.git"} {
		if res := create(t, e, CreateOptions{Repo: spelled(t, url).Dir}); res.Project.ID != canon.Project.ID || res.ProjectCreated {
			t.Errorf("%s finds %s", url, res.Project.ID)
		}
	}
}

func TestProjectJoinClone(t *testing.T) {
	ctx := context.Background()
	e := newEngine(t)
	const spelling = "github-personal:o/r"
	r := spelled(t, spelling)
	before := create(t, e, CreateOptions{Repo: r.Dir})
	if before.Project.Identity != spelling {
		t.Fatalf("the alias's project %+v", before.Project)
	}
	canon := create(t, e, CreateOptions{Repo: spelled(t, ghURL).Dir})
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: before.Project.ID, B: canon.Project.ID}); !errors.Is(err, ErrNotJoinable) {
		t.Fatalf("without evidence: %v", err)
	}
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: before.Project.ID, B: canon.Project.ID, Clone: r.Dir}); !errors.Is(err, ErrNotJoinable) {
		t.Fatalf("a clone without an endpoint: %v", err)
	}
	// An endpoint made for another origin proves nothing.
	if _, err := e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{URL: ghURL}); err != nil {
		t.Fatal(err)
	}
	setOrigin(t, r.Dir, "github-work:o/r")
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: before.Project.ID, B: canon.Project.ID, Clone: r.Dir}); !errors.Is(err, ErrNotJoinable) {
		t.Fatalf("a stale endpoint: %v", err)
	}
	setOrigin(t, r.Dir, spelling)
	// An endpoint to another repository doesn't connect them.
	away := spelled(t, spelling)
	if _, err := e.SetProjectEndpoint(ctx, away.Dir, EndpointOptions{URL: "https://github.com/x/y"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.JoinProjects(ctx, ProjectJoinOptions{A: before.Project.ID, B: canon.Project.ID, Clone: away.Dir}); !errors.Is(err, ErrNotJoinable) {
		t.Fatalf("an endpoint elsewhere: %v", err)
	}
	res, err := e.JoinProjects(ctx, ProjectJoinOptions{A: canon.Project.ID, B: before.Project.ID, Clone: r.Dir})
	if err != nil || res.Evidence != "clone" || res.Survivor != canon.Project.ID || res.Dropped != before.Project.ID {
		t.Fatalf("join: %+v %v", res, err)
	}
	// A clone with the spelling and no endpoint follows the redirect; one
	// whose endpoint leads elsewhere finds its own repository.
	if got := create(t, e, CreateOptions{Repo: spelled(t, spelling).Dir}); got.Project.ID != canon.Project.ID {
		t.Errorf("the spelling finds %s", got.Project.ID)
	}
	if got := create(t, e, CreateOptions{Repo: away.Dir}); got.Project.ID != ProjectID(IdentityRemote, "https://github.com/x/y") {
		t.Errorf("the endpoint elsewhere finds %s", got.Project.ID)
	}
}

func TestProjectJoinRefusals(t *testing.T) {
	ctx := context.Background()
	m, _, _ := twoMachines(t)
	sc := duplicate(t, m)
	refused := func(name string) {
		t.Helper()
		if _, err := m.e.JoinProjects(ctx, ProjectJoinOptions{A: sc.old, B: sc.canon}); !errors.Is(err, ErrJoinRefused) {
			t.Fatalf("%s: %v", name, err)
		}
		if d, _, _ := m.e.PendingJoin(); d != "" {
			t.Fatalf("%s: a journal was written", name)
		}
		if got := m.project(t, sc.wOld); got != sc.old {
			t.Fatalf("%s: the worktree moved", name)
		}
	}
	// A list holding exactly one of the two.
	for _, only := range []string{sc.old, sc.canon} {
		if _, err := m.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{only}}); err != nil {
			t.Fatal(err)
		}
		refused("a list with only " + only)
	}
	if _, err := m.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Unrestricted: true}); err != nil {
		t.Fatal(err)
	}
	// One mapping only, then two that differ.
	if _, err := m.e.AutoConfigure(ctx, AutoOptions{Project: sc.old, Remote: "shared", Push: true}); err != nil {
		t.Fatal(err)
	}
	refused("one mapping")
	if _, err := m.e.AutoConfigure(ctx, AutoOptions{Project: sc.canon, Remote: "shared", Push: true, Pull: true}); err != nil {
		t.Fatal(err)
	}
	refused("differing mappings")
	if _, err := m.e.AutoConfigure(ctx, AutoOptions{Project: sc.old, Off: true}); err != nil {
		t.Fatal(err)
	}
	refused("the other mapping only")
	if _, err := m.e.AutoConfigure(ctx, AutoOptions{Project: sc.canon, Off: true}); err != nil {
		t.Fatal(err)
	}
	// The automatic worker's lock refuses too.
	unlock, err := m.e.s.LockAuto(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := store.Open(m.e.s.Root())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(s2).JoinProjects(ctx, ProjectJoinOptions{A: sc.old, B: sc.canon}); err == nil || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("with the worker running: %v", err)
	}
	unlock()
	m.join(t, sc.old, sc.canon)
	sc.checkJoined(t)
	if m, err := m.e.AutoMappingOf(sc.canon); err != nil || m != nil {
		t.Errorf("a mapping appeared: %+v %v", m, err)
	}
}

// stepAt stops at the nth time (from 1) the step name is reached.
func stepAt(name string, n int) func(string) error {
	seen := 0
	return func(s string) error {
		if s == name {
			if seen++; seen == n {
				return errors.New("stop")
			}
		}
		return nil
	}
}

func TestProjectJoinInterrupted(t *testing.T) {
	type stop struct {
		step string
		n    int
	}
	stops := []stop{{"join-journal", 1}, {"join-aliases", 1}, {"join-alias-append", 1}, {"join-alias-append", 2}, {"join-redirect", 1},
		{"join-worktree", 1}, {"join-worktree", 2}, {"join-records", 1}, {"join-index", 1}, {"join-remotes", 1},
		{"join-auto", 1}, {"join-remove", 1}, {"join-clear", 1}}
	for _, st := range stops {
		t.Run(st.step+"-"+string(rune('0'+st.n)), func(t *testing.T) {
			ctx := context.Background()
			m, _, _ := twoMachines(t)
			sc := duplicate(t, m)
			second, _, _ := m.startIn(t, "")
			addAlias(t, m, sc.old, alias("c1", "old"))
			addAlias(t, m, sc.old, alias("c2", "old"))
			addAlias(t, m, sc.canon, alias("c2", "canon"))
			if _, err := m.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Projects: []string{sc.old, sc.canon}}); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{sc.old, sc.canon} {
				if _, err := m.e.AutoConfigure(ctx, AutoOptions{Project: p, Remote: "shared", Push: true}); err != nil {
					t.Fatal(err)
				}
			}
			m.e.step = stepAt(st.step, st.n)
			if _, err := m.e.JoinProjects(ctx, ProjectJoinOptions{A: sc.old, B: sc.canon}); err == nil {
				t.Fatal("the join wasn't stopped")
			}
			m.e.step = nil
			d, s, err := m.e.PendingJoin()
			if err != nil {
				t.Fatal(err)
			}
			if st.step == "join-journal" {
				// Nothing was written: there is nothing to finish.
				if d != "" {
					t.Fatal("a journal before its step")
				}
				if _, err := m.e.JoinProjects(ctx, ProjectJoinOptions{}); !errors.Is(err, ErrNoJoin) {
					t.Fatalf("nothing to finish: %v", err)
				}
				m.join(t, sc.old, sc.canon)
			} else {
				if d != sc.old || s != sc.canon {
					t.Fatalf("pending %q %q", d, s)
				}
				// Until it is finished nothing else takes a lock, from
				// another process either.
				s2, err := store.Open(m.e.s.Root())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s2.Lock(ctx); !errors.Is(err, store.ErrJoinPending) {
					t.Fatalf("a lock set under the journal: %v", err)
				}
				if _, err := s2.LockRemote(ctx, "shared"); !errors.Is(err, store.ErrJoinPending) {
					t.Fatalf("a remote's lock under the journal: %v", err)
				}
				if _, err := s2.LockAutoState(ctx); !errors.Is(err, store.ErrJoinPending) {
					t.Fatalf("the automatic state's lock under the journal: %v", err)
				}
				e2 := New(s2)
				if _, err := e2.Sync(ctx, sc.coOld, SyncOptions{}); !errors.Is(err, store.ErrJoinPending) {
					t.Fatalf("a sync under the journal: %v", err)
				}
				if _, err := e2.JoinProjects(ctx, ProjectJoinOptions{A: sc.old, B: "proj_0000000000aa"}); !errors.Is(err, store.ErrJoinPending) {
					t.Fatalf("another join under the journal: %v", err)
				}
				if _, err := e2.JoinProjects(ctx, ProjectJoinOptions{A: sc.old, B: sc.canon, DryRun: true}); !errors.Is(err, store.ErrJoinPending) {
					t.Fatalf("a dry run under the journal: %v", err)
				}
				// Finished from another process, with no arguments.
				res, err := e2.JoinProjects(ctx, ProjectJoinOptions{})
				if err != nil || !res.Resumed || res.Dropped != sc.old || res.AliasBatches != 2 {
					t.Fatalf("finishing: %+v %v", res, err)
				}
			}
			sc.checkJoined(t)
			if got := m.project(t, second); got != sc.canon {
				t.Errorf("the second worktree is in %s", got)
			}
			if got, want := liveAuthors(t, m, sc.canon), map[string]string{"c1": "old", "c2": "old"}; !mapsEqual(got, want) {
				t.Errorf("live aliases %v", got)
			}
			recs, err := m.e.readAliases(sc.canon)
			if err != nil || len(recs) != 3 {
				t.Errorf("alias records %d %v", len(recs), err)
			}
			raw, err := m.e.remoteRaw("shared")
			if err != nil || !slices.Equal(raw.Projects, []string{sc.canon}) {
				t.Errorf("list %v %v", raw, err)
			}
			if am, err := m.e.AutoMappingOf(sc.canon); err != nil || am == nil || am.Project != sc.canon {
				t.Errorf("mapping %+v %v", am, err)
			}
			if _, err := os.Stat(filepath.Join(m.e.s.Root(), "projects", sc.old)); !os.IsNotExist(err) {
				t.Errorf("the dropped folder: %v", err)
			}
		})
	}
}

// TestProjectJoinRemote: a join on one machine reaches another through
// a restricted remote that still holds the moved worktree under the
// dropped ID; the other machine runs the same join, and they converge.
func TestProjectJoinRemote(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, _ func() *machine) {
		ctx := context.Background()
		sa := duplicate(t, a)
		addAlias(t, a, sa.old, alias("c1", "a"))
		addAlias(t, a, sa.canon, alias("c9", "a"))
		list := RemoteProjectsOptions{Projects: []string{sa.old, sa.canon}}
		for _, m := range []*machine{a, b} {
			if _, err := m.e.RemoteProjects(ctx, "shared", list); err != nil {
				t.Fatal(err)
			}
		}
		a.push(t)
		b.pull(t)
		if got := b.project(t, sa.wOld); got != sa.old {
			t.Fatalf("b has the worktree in %s", got)
		}

		a.join(t, sa.old, sa.canon)
		// The remote still records the worktree under the dropped ID,
		// and the list is the survivor's alone: a push of the survivor
		// moves it.
		res := a.pushSel(t, PushSelection{Projects: []string{sa.canon}})
		if res.UpToDate {
			t.Fatalf("push after the join: %+v", res)
		}
		cfg, err := a.e.Remote("shared")
		if err != nil {
			t.Fatal(err)
		}
		r, err := a.e.openRemote(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		view, err := a.e.loadView(ctx, "shared", r, a.receipt(t))
		if err != nil {
			t.Fatal(err)
		}
		if got := remoteField(view, worktreeKey(sa.wOld), "project"); got != sa.canon {
			t.Fatalf("the remote has the worktree in %s", got)
		}
		if st := a.push(t); !st.UpToDate {
			t.Errorf("a whole push after it published %+v", st)
		}

		// b takes the move, still has the dropped project, and joins the
		// same way.
		pulled := b.pull(t)
		if got := b.project(t, sa.wOld); got != sa.canon {
			t.Fatalf("b has the worktree in %s after the pull (%+v)", got, pulled)
		}
		if _, err := b.e.Project(sa.old); err != nil {
			t.Fatalf("b's copy of the dropped project: %v", err)
		}
		if res := b.join(t, sa.canon, sa.old); res.Survivor != sa.canon || res.AliasBatches != 0 || res.AliasSkipped != 1 {
			t.Fatalf("b's join: %+v", res)
		}
		if got, want := liveAuthors(t, b, sa.canon), liveAuthors(t, a, sa.canon); !mapsEqual(got, want) || len(got) != 2 {
			t.Errorf("aliases: b %v, a %v", got, want)
		}
		b.push(t)
		if res := a.pull(t); len(res.Duplicates) != 0 {
			t.Errorf("duplicates on a: %+v", res.Duplicates)
		}
		if _, err := a.e.Project(sa.old); !errors.Is(err, ErrNotFound) {
			t.Errorf("the dropped project is back on a: %v", err)
		}
		sameHistory(t, a, b)
	})
}

// TestProjectJoinComesBack: history published under the dropped ID after
// a join brings the project back, reported, and the join is repeated.
func TestProjectJoinComesBack(t *testing.T) {
	onBoth(t, func(t *testing.T, a, b *machine, _ func() *machine) {
		ctx := context.Background()
		sa := duplicate(t, a)
		addAlias(t, a, sa.old, alias("c1", "a"))
		a.push(t)
		b.pull(t)
		a.join(t, sa.old, sa.canon)
		a.push(t)
		if res := a.pull(t); len(res.Imported) != 0 {
			t.Fatalf("a pull after the join imported %v", res.Imported)
		}
		// The remote still holds the dropped project (the join isn't
		// published), but it isn't here again: status reports nothing.
		if st, err := a.e.RemoteStatus(ctx, "shared"); err != nil || len(st.Duplicates) != 0 {
			t.Fatalf("status after the join: duplicates %+v %v", st.Duplicates, err)
		}

		// b, which hasn't joined, removes the alias under the old ID:
		// only the alias log changes on the remote.
		b.pull(t)
		addAlias(t, b, sa.old, unalias("c1"))
		b.push(t)
		// A pull of another project's selection leaves it; a pull of the
		// survivor brings it back.
		res, err := a.e.RemotePull(ctx, "shared", PullOptions{Select: PushSelection{Projects: []string{sa.canon}}})
		if err != nil {
			t.Fatal(err)
		}
		want := []ProjectDuplicate{{Remote: sa.old, Local: sa.canon, Joined: true}}
		if !slices.Equal(res.Duplicates, want) {
			t.Fatalf("duplicates %+v (imported %v)", res.Duplicates, res.Imported)
		}
		if got := liveAuthors(t, a, sa.canon); got["c1"] != "a" {
			t.Fatalf("before the repeat: %v", got)
		}
		// Lookups keep following the redirect meanwhile.
		if got := create(t, a.e, CreateOptions{Repo: a.repo}); got.Project.ID != sa.canon {
			t.Errorf("the old spelling finds %s", got.Project.ID)
		}
		st, err := a.e.RemoteStatus(ctx, "shared")
		if err != nil || !slices.Equal(st.Duplicates, want) {
			t.Errorf("status duplicates %+v %v", st.Duplicates, err)
		}
		rep := a.join(t, sa.old, sa.canon)
		if rep.Evidence != "redirect" || rep.AliasBatches != 1 || rep.AliasSkipped != 1 {
			t.Fatalf("the repeat: %+v", rep)
		}
		if got := liveAuthors(t, a, sa.canon); len(got) != 0 {
			t.Errorf("after the repeat: %v", got)
		}
		if res := a.pull(t); len(res.Imported) != 0 || len(res.Duplicates) != 0 {
			t.Errorf("the next pull: imported %v, duplicates %+v", res.Imported, res.Duplicates)
		}

		// A worktree b records under the old ID brings it back too, and
		// the repeat moves it.
		setOrigin(t, b.repo, joinLegacyURL)
		wt, thread, co := b.startIn(t, sa.old)
		b.work(t, thread, co, "b.txt", "b\n")
		b.push(t)
		if res := a.pull(t); !slices.Equal(res.Duplicates, want) {
			t.Fatalf("duplicates after b's worktree: %+v", res.Duplicates)
		}
		if got := a.project(t, wt); got != sa.old {
			t.Fatalf("the pulled worktree is in %s", got)
		}
		if rep := a.join(t, sa.old, sa.canon); !slices.Equal(rep.Worktrees, []string{wt}) {
			t.Fatalf("the second repeat: %+v", rep)
		}
		if got := a.project(t, wt); got != sa.canon {
			t.Errorf("the worktree is in %s", got)
		}
		a.push(t)
	})
}

// TestProjectJoinRemoteAdd: a remote added with the dropped project's ID
// takes the survivor.
func TestProjectJoinRemoteAdd(t *testing.T) {
	ctx := context.Background()
	m, _, _ := twoMachines(t)
	sc := duplicate(t, m)
	m.join(t, sc.old, sc.canon)
	c, err := m.e.RemoteAddWith(ctx, "second", filepath.Join(t.TempDir(), "r2"), RemoteAddOptions{Only: []string{sc.old}})
	if err != nil || !slices.Equal(c.Projects, []string{sc.canon}) {
		t.Fatalf("remote add: %+v %v", c, err)
	}
	if _, err := m.e.RemotePush(ctx, "second", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	keys := remoteKeys(t, m, "second")
	if !keys[worktreeKey(sc.wOld)] || !keys[worktreeKey(sc.wCanon)] {
		t.Errorf("the restricted push left a worktree out: %v", keys)
	}
}

// TestProjectJoinPullBeforePublish: another machine extends a worktree
// under the dropped ID before the join is published; whole and selected
// pulls take the edit, and the worktree stays in the survivor.
func TestProjectJoinPullBeforePublish(t *testing.T) {
	for _, selected := range []bool{false, true} {
		name := "whole"
		if selected {
			name = "selected"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			a, b, _ := twoMachines(t)
			sa := duplicate(t, a)
			a.push(t)
			b.pull(t)
			a.join(t, sa.old, sa.canon)
			setOrigin(t, b.repo, joinLegacyURL)
			// The pulled project gets its folder, as a create would give it.
			pb, err := b.e.Project(sa.old)
			if err != nil {
				t.Fatal(err)
			}
			pb.Identity, pb.Root = joinLegacyURL, b.repo
			if err := b.e.writeProject(pb); err != nil {
				t.Fatal(err)
			}
			coB := mount(t, b.e, MountOptions{Worktree: sa.wOld, Dir: filepath.Join(t.TempDir(), "co")}).Path
			b.work(t, sa.tOld, coB, "b.txt", "b\n")
			b.push(t)
			opts := PullOptions{}
			if selected {
				opts.Select = PushSelection{Projects: []string{sa.canon}}
			}
			res, err := a.e.RemotePull(ctx, "shared", opts)
			if err != nil {
				t.Fatalf("pull: %v", err)
			}
			if res.Appended[worktreeKey(sa.wOld)] == 0 {
				t.Fatalf("the edit wasn't pulled: %+v", res)
			}
			if got := a.project(t, sa.wOld); got != sa.canon {
				t.Errorf("the worktree is in %s", got)
			}
			if _, err := a.e.Project(sa.old); !errors.Is(err, ErrNotFound) {
				t.Errorf("the dropped project came back: %v", err)
			}
			a.push(t)
		})
	}
}

// TestProjectJoinReturnedAliases: a dropped project that is here again
// (a worktree brought it back) still has its alias log pulled and
// pushed with a selection of its survivor.
func TestProjectJoinReturnedAliases(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	a.push(t)
	b.pull(t)
	a.join(t, sa.old, sa.canon)
	a.push(t)
	b.pull(t)
	setOrigin(t, b.repo, joinLegacyURL)
	_, thread, co := b.startIn(t, sa.old)
	b.work(t, thread, co, "b.txt", "b\n")
	b.push(t)
	sel := PullOptions{Select: PushSelection{Projects: []string{sa.canon}}}
	if _, err := a.e.RemotePull(ctx, "shared", sel); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.Project(sa.old); err != nil {
		t.Fatalf("the dropped project isn't back: %v", err)
	}
	// Now only its alias log changes on the remote.
	addAlias(t, b, sa.old, alias("c7", "b"))
	b.push(t)
	if _, err := a.e.RemotePull(ctx, "shared", sel); err != nil {
		t.Fatal(err)
	}
	if got := liveAuthors(t, a, sa.old); got["c7"] != "b" {
		t.Fatalf("the alias under the dropped ID wasn't pulled: %v", got)
	}
	// And an alias recorded here under it is pushed with the survivor.
	addAlias(t, a, sa.old, alias("c8", "a"))
	a.pushSel(t, PushSelection{Projects: []string{sa.canon}})
	b.pull(t)
	if got := liveAuthors(t, b, sa.old); got["c8"] != "a" {
		t.Errorf("the alias wasn't pushed: %v", got)
	}
	// The survivor's mapping covers a checkout still under the old ID.
	if _, err := a.e.AutoConfigure(ctx, AutoOptions{Project: sa.canon, Remote: "shared", Push: true}); err != nil {
		t.Fatal(err)
	}
	if st, err := a.e.ProjectAutoStatus(ctx, sa.old); err != nil || st == nil || st.Mapping.Project != sa.canon {
		t.Errorf("automatic status of the dropped ID: %+v %v", st, err)
	}
}

// TestProjectJoinAdoptChoice: adopt --project with a dropped ID records
// the survivor in its intent, so an interrupted adopt is finished with
// the same worktree.
func TestProjectJoinAdoptChoice(t *testing.T) {
	ctx := context.Background()
	m, _, _ := twoMachines(t)
	sc := duplicate(t, m)
	m.join(t, sc.old, sc.canon)
	r := spelled(t, joinLegacyURL)
	m.e.step = stepStop("adopt-mount")
	if _, err := m.e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: sc.old}); err == nil {
		t.Fatal("the adopt wasn't stopped")
	}
	m.e.step = nil
	ws, err := m.e.ListWorktrees("")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: sc.old})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Resumed || len(res.Warnings) != 0 || m.project(t, res.Worktree.ID) != sc.canon {
		t.Fatalf("resumed adopt: %+v", res)
	}
	after, err := m.e.ListWorktrees("")
	if err != nil || len(after) != len(ws) {
		t.Errorf("worktrees: %d before, %d after (%v)", len(ws), len(after), err)
	}
}

// TestProjectJoinPullFork: both machines extend a moved worktree before
// the join is published; a pull --fork splits it, and neither the
// original nor the fork goes back to the dropped project.
func TestProjectJoinPullFork(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	sa := duplicate(t, a)
	a.push(t)
	b.pull(t)
	a.join(t, sa.old, sa.canon)
	pb, err := b.e.Project(sa.old)
	if err != nil {
		t.Fatal(err)
	}
	setOrigin(t, b.repo, joinLegacyURL)
	pb.Identity, pb.Root = joinLegacyURL, b.repo
	if err := b.e.writeProject(pb); err != nil {
		t.Fatal(err)
	}
	coB := mount(t, b.e, MountOptions{Worktree: sa.wOld, Dir: filepath.Join(t.TempDir(), "co")}).Path
	b.work(t, sa.tOld, coB, "b.txt", "b\n")
	b.push(t)
	a.work(t, sa.tOld, sa.coOld, "a.txt", "a\n")
	if _, err := a.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("a diverged pull went through")
	}
	res, err := a.e.RemotePull(ctx, "shared", PullOptions{Fork: true})
	if err != nil {
		t.Fatalf("pull --fork: %v", err)
	}
	if len(res.Forked) == 0 {
		t.Fatalf("nothing forked: %+v", res)
	}
	if _, err := a.e.Project(sa.old); !errors.Is(err, ErrNotFound) {
		t.Errorf("the dropped project came back: %v", err)
	}
	ws, err := a.e.ListWorktrees("")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if w.Project != sa.canon {
			t.Errorf("worktree %s is in %s", w.ID, w.Project)
		}
	}
	a.push(t)
}
