package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// spelled makes a repository whose origin is url.
func spelled(t *testing.T, url string) *gittest.Repo {
	t.Helper()
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	r.Git("remote", "add", "origin", url)
	return r
}

// legacyProject writes a project as an older version would have: its
// identity the URL as written.
func legacyProject(t *testing.T, e *Engine, url string) string {
	t.Helper()
	p := &Project{ID: ProjectID(IdentityRemote, url), IdentityKind: IdentityRemote, Identity: url, Root: t.TempDir(), Created: e.now()}
	if err := e.writeProject(p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

const ghURL = "https://github.com/o/r"

func TestProjectSpellings(t *testing.T) {
	e := newEngine(t)
	first := create(t, e, CreateOptions{Repo: spelled(t, "git@github.com:o/r").Dir})
	if !first.ProjectCreated || first.Project.ID != ProjectID(IdentityRemote, ghURL) || first.Project.Identity != ghURL {
		t.Fatalf("new project %+v", first.Project)
	}
	for _, url := range []string{"git@github.com:o/r.git", ghURL, ghURL + ".git", "ssh://git@github.com/o/r", "https://GitHub.com/o/r/", "ssh://git@ssh.github.com:443/o/r.git"} {
		res := create(t, e, CreateOptions{Repo: spelled(t, url).Dir})
		if res.ProjectCreated || res.Project.ID != first.Project.ID {
			t.Errorf("%s: project %s (created %v)", url, res.Project.ID, res.ProjectCreated)
		}
	}
	// Spellings that aren't known to be the same stay apart.
	for _, url := range []string{"ssh://git@github.com:22/o/r", "https://github.com/o/R", "git@github.com:o/r2"} {
		res := create(t, e, CreateOptions{Repo: spelled(t, url).Dir})
		if res.Project.ID == first.Project.ID {
			t.Errorf("%s: joined %s", url, first.Project.ID)
		}
	}
}

func TestProjectLegacyIdentity(t *testing.T) {
	e := newEngine(t)
	old := legacyProject(t, e, "git@github.com:o/r.git")
	// The old spelling finds it, and so does any other.
	for _, url := range []string{"git@github.com:o/r.git", ghURL, "ssh://git@github.com/o/r"} {
		res := create(t, e, CreateOptions{Repo: spelled(t, url).Dir})
		if res.ProjectCreated || res.Project.ID != old || res.Project.Identity != "git@github.com:o/r.git" {
			t.Errorf("%s: project %+v", url, res.Project)
		}
	}
	// A project of the canonical URL wins over an equivalent.
	canon := legacyProject(t, e, ghURL)
	if res := create(t, e, CreateOptions{Repo: spelled(t, "ssh://git@github.com/o/r").Dir}); res.Project.ID != canon {
		t.Errorf("canonical's project: %s", res.Project.ID)
	}
	// The folder's own spelling wins over both.
	if res := create(t, e, CreateOptions{Repo: spelled(t, "git@github.com:o/r.git").Dir}); res.Project.ID != old {
		t.Errorf("own spelling's project: %s", res.Project.ID)
	}
}

func TestProjectAmbiguous(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	a := legacyProject(t, e, "git@github.com:o/r")
	b := legacyProject(t, e, "git@github.com:o/r.git")
	r := spelled(t, ghURL)
	if _, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir}); !errors.Is(err, ErrProjectAmbiguous) ||
		!strings.Contains(err.Error(), a) || !strings.Contains(err.Error(), b) {
		t.Fatalf("ambiguous create: %v", err)
	}
	if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, ErrProjectAmbiguous) {
		t.Fatalf("ambiguous adopt: %v", err)
	}
	// It leaves no pending adopt behind.
	if p, err := e.s.AdoptPath(store.FolderKey(r.Dir)); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused adopt left its intent: %v", err)
	}
	if _, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir, Project: "proj_000000000000"}); !errors.Is(err, ErrNotCandidate) {
		t.Fatalf("a foreign --project: %v", err)
	}
	res := create(t, e, CreateOptions{Repo: r.Dir, Project: b})
	if res.Project.ID != b || res.Project.Identity != "git@github.com:o/r.git" {
		t.Fatalf("chosen %+v", res.Project)
	}
	// Choosing the canonical URL's own (new) project is allowed too.
	res = create(t, e, CreateOptions{Repo: r.Dir, Project: ProjectID(IdentityRemote, ghURL)})
	if !res.ProjectCreated || res.Project.Identity != ghURL {
		t.Fatalf("canonical chosen %+v", res.Project)
	}
	// The exact spelling decides alone.
	if res := create(t, e, CreateOptions{Repo: spelled(t, "git@github.com:o/r").Dir}); res.Project.ID != a {
		t.Errorf("exact: %s", res.Project.ID)
	}
	// With the canonical URL's project now there, it decides.
	if res := create(t, e, CreateOptions{Repo: spelled(t, "ssh://git@github.com/o/r").Dir}); res.Project.ID != ProjectID(IdentityRemote, ghURL) {
		t.Errorf("after: %s", res.Project.ID)
	}
	// A mount --existing-checkout accepts any candidate's worktree.
	w := create(t, e, CreateOptions{Repo: r.Dir, Project: a, FromWorkingCopy: true})
	if _, err := e.Mount(ctx, MountOptions{Worktree: w.Worktree.ID, Dir: r.Dir, Existing: true}); err != nil {
		t.Fatalf("mount a candidate's worktree: %v", err)
	}
	other := create(t, e, CreateOptions{Repo: spelled(t, "git@github.com:x/y").Dir, FromWorkingCopy: true})
	if _, err := e.Mount(ctx, MountOptions{Worktree: other.Worktree.ID, Dir: spelled(t, ghURL).Dir, Existing: true}); err == nil {
		t.Fatal("mounted another repository's worktree")
	}
}

func TestAdoptProjectChoiceInterrupted(t *testing.T) {
	for _, step := range []string{"adopt-intent", "project", "worktree", "adopt-mount", "register"} {
		t.Run(step, func(t *testing.T) {
			e := newEngine(t)
			ctx := context.Background()
			a := legacyProject(t, e, "git@github.com:o/r")
			b := legacyProject(t, e, "git@github.com:o/r.git")
			r := spelled(t, ghURL)
			stop := errors.New("stop")
			e.step = func(name string) error {
				if name == step {
					return stop
				}
				return nil
			}
			if _, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: b}); !errors.Is(err, stop) {
				t.Fatalf("stopped at %s: %v", step, err)
			}
			e.step = nil
			published := step == "adopt-mount" || step == "register"
			switch {
			case published:
				// Another choice is refused once the worktree is
				// published there.
				if _, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: a}); err == nil || !strings.Contains(err.Error(), b) {
					t.Fatalf("a conflicting --project: %v", err)
				}
			case step != "adopt-intent":
				// Before, another choice replaces it.
				res, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: a})
				if err != nil || res.Worktree.Project != a {
					t.Fatalf("replaced: %+v %v", res, err)
				}
				return
			default:
				// No intent: an unqualified adopt is ambiguous still.
				if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, ErrProjectAmbiguous) {
					t.Fatalf("after: %v", err)
				}
				res, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: a})
				if err != nil || res.Worktree.Project != a {
					t.Fatalf("adopt: %+v %v", res, err)
				}
				return
			}
			// Without one, the intent's choice holds.
			res, err := e.AdoptFolder(ctx, r.Dir)
			if err != nil {
				t.Fatal(err)
			}
			if res.Worktree.Project != b {
				t.Fatalf("resumed into %s", res.Worktree.Project)
			}
		})
	}
}

// A choice that isn't the folder's is refused before anything records
// it; an interrupted adopt's choice holds for a retry without one.
func TestAdoptProjectChoice(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	legacyProject(t, e, "git@github.com:o/r")
	b := legacyProject(t, e, "git@github.com:o/r.git")
	r := spelled(t, ghURL)
	if _, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: "proj_000000000000"}); !errors.Is(err, ErrNotCandidate) {
		t.Fatalf("a mistyped --project: %v", err)
	}
	if st, err := e.AdoptStatus(r.Dir); err != nil || st.Pending {
		t.Fatalf("left an intent: %+v %v", st, err)
	}
	stop := errors.New("stop")
	e.step = func(name string) error {
		if name == "worktree" {
			return stop
		}
		return nil
	}
	if _, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: b}); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	e.step = nil
	res, err := e.AdoptFolder(ctx, r.Dir)
	if err != nil || res.Worktree.Project != b {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

// An older version's intent (no project) resumes when its worktree's
// project is a candidate.
func TestAdoptLegacyIntent(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	old := legacyProject(t, e, "git@github.com:o/r.git")
	r := spelled(t, ghURL)
	stop := errors.New("stop")
	e.step = func(name string) error {
		if name == "adopt-mount" {
			return stop
		}
		return nil
	}
	if _, err := e.AdoptFolder(ctx, r.Dir); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	e.step = nil
	res, err := e.AdoptFolder(ctx, r.Dir)
	if err != nil || !res.Resumed || res.Worktree.Project != old {
		t.Fatalf("resumed %+v %v", res, err)
	}
}

func TestProjectEndpoint(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	alias := "github-personal:o/r"
	raw := legacyProject(t, e, alias)
	r := spelled(t, alias)
	// Without an endpoint the alias is its own spelling.
	if res := create(t, e, CreateOptions{Repo: r.Dir}); res.Project.ID != raw {
		t.Fatalf("no endpoint: %s", res.Project.ID)
	}
	// ssh -G resolves it; the raw spelling's project no longer counts.
	defer func(f func(context.Context, gitx.RemoteURL) (gitx.RemoteURL, error)) { resolveSSH = f }(resolveSSH)
	resolveSSH = func(_ context.Context, u gitx.RemoteURL) (gitx.RemoteURL, error) {
		u.Host, u.User, u.Port, u.Resolved = "github.com", "git", "22", true
		return u, nil
	}
	l, err := e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{SSH: true})
	if err != nil {
		t.Fatal(err)
	}
	if l.Endpoint == nil || l.Endpoint.URL != ghURL || l.Endpoint.Via != EndpointSSH || l.Canonical != ghURL || !l.New || l.Member(raw) {
		t.Fatalf("lookup %+v", l)
	}
	res := create(t, e, CreateOptions{Repo: r.Dir})
	if !res.ProjectCreated || res.Project.ID != ProjectID(IdentityRemote, ghURL) {
		t.Fatalf("with endpoint: %+v", res.Project)
	}
	if _, err := e.CreateWorktree(ctx, CreateOptions{Repo: r.Dir, Project: raw}); !errors.Is(err, ErrNotCandidate) {
		t.Fatalf("raw spelling chosen: %v", err)
	}
	// Another clone of the same repository finds it.
	if res := create(t, e, CreateOptions{Repo: spelled(t, "git@github.com:o/r.git").Dir}); res.Project.ID != ProjectID(IdentityRemote, ghURL) {
		t.Errorf("other spelling: %s", res.Project.ID)
	}
	// A changed origin makes the endpoint stale.
	r.Git("remote", "set-url", "origin", "github-personal:o/other")
	l, err = e.ProjectEndpoint(ctx, r.Dir)
	if err != nil || l.Endpoint != nil || l.StaleEndpoint == nil || l.Canonical != "" {
		t.Fatalf("stale: %+v %v", l, err)
	}
	r.Git("remote", "set-url", "origin", alias)
	// --url, and --remove.
	if l, err = e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{URL: "git@gitlab.com:o/r.git"}); err != nil || l.Canonical != "https://gitlab.com/o/r" {
		t.Fatalf("--url: %+v %v", l, err)
	}
	if l, err = e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{Remove: true}); err != nil || l.Endpoint != nil || l.Project != raw {
		t.Fatalf("--remove: %+v %v", l, err)
	}

	// Refusals leave the endpoint as it was.
	if _, err := e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{URL: "/srv/r"}); !errors.Is(err, ErrNoEndpoint) {
		t.Errorf("a path: %v", err)
	}
	if _, err := e.SetProjectEndpoint(ctx, spelled(t, ghURL).Dir, EndpointOptions{SSH: true}); !errors.Is(err, ErrNoEndpoint) {
		t.Errorf("HTTPS --ssh: %v", err)
	}
	t.Setenv("GIT_SSH_COMMAND", "ssh -F /x")
	if _, err := e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{SSH: true}); !errors.Is(err, ErrNoEndpoint) || !strings.Contains(err.Error(), "--url") {
		t.Errorf("GIT_SSH_COMMAND: %v", err)
	}
	t.Setenv("GIT_SSH_COMMAND", "")
	r.Git("config", "core.sshCommand", "ssh -F /x")
	if _, err := e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{SSH: true}); !errors.Is(err, ErrNoEndpoint) {
		t.Errorf("core.sshCommand: %v", err)
	}
	r.Git("config", "--unset", "core.sshCommand")
	// A relative path off a forge has no canonical form.
	resolveSSH = func(_ context.Context, u gitx.RemoteURL) (gitx.RemoteURL, error) {
		u.Host, u.Port, u.Resolved = "example.com", "22", true
		return u, nil
	}
	if _, err := e.SetProjectEndpoint(ctx, r.Dir, EndpointOptions{SSH: true}); !errors.Is(err, ErrNoEndpoint) {
		t.Errorf("relative off a forge: %v", err)
	}
	if l, _ := e.ProjectEndpoint(ctx, r.Dir); l.Endpoint != nil {
		t.Errorf("a refusal set %+v", l.Endpoint)
	}
}

// Two machines with different spellings share one project; a machine's
// project recorded under the old rule is reported as a duplicate.
func TestProjectSpellingsTwoMachines(t *testing.T) {
	ctx := context.Background()
	a, b, _ := twoMachines(t)
	setOrigin(t, a.repo, "git@github.com:team/proj.git")
	setOrigin(t, b.repo, "https://github.com/team/proj")
	ca := create(t, a.e, CreateOptions{Repo: a.repo})
	cb := create(t, b.e, CreateOptions{Repo: b.repo})
	if ca.Project.ID != cb.Project.ID || ca.Project.Identity != "https://github.com/team/proj" {
		t.Fatalf("projects %+v %+v", ca.Project, cb.Project)
	}
	a.push(t)
	if res := b.pull(t); len(res.Duplicates) != 0 {
		t.Fatalf("duplicates %+v", res.Duplicates)
	}

	// A third machine recorded the repository under the old rule.
	c, _, dir := twoMachines(t)
	setOrigin(t, c.repo, "git@github.com:team/proj.git")
	old := legacyProject(t, c.e, "git@github.com:team/proj.git")
	if res := create(t, c.e, CreateOptions{Repo: c.repo}); res.Project.ID != old {
		t.Fatalf("legacy: %s", res.Project.ID)
	}
	if _, err := c.e.RemoteAdd(ctx, "b", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.RemotePush(ctx, "b", PushOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.e.RemoteAdd(ctx, "c", dir); err != nil {
		t.Fatal(err)
	}
	st, err := b.e.RemoteStatus(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	want := []ProjectDuplicate{{Remote: old, Local: cb.Project.ID, Canonical: "https://github.com/team/proj"}}
	if !slices.Equal(st.Duplicates, want) {
		t.Fatalf("status duplicates %+v", st.Duplicates)
	}
	res, err := b.e.RemotePull(ctx, "c", PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Duplicates, want) {
		t.Fatalf("pull duplicates %+v", res.Duplicates)
	}
	// Both are b's now: a clone with yet another spelling must choose.
	r := spelled(t, "ssh://git@github.com/team/proj.git")
	if res := create(t, b.e, CreateOptions{Repo: r.Dir}); res.Project.ID != cb.Project.ID {
		t.Errorf("canonical's project: %s", res.Project.ID)
	}
	if res := create(t, b.e, CreateOptions{Repo: spelled(t, "git@github.com:team/proj.git").Dir}); res.Project.ID != old {
		t.Errorf("own spelling: %s", res.Project.ID)
	}
}

func setOrigin(t *testing.T, dir, url string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", dir, "remote", "set-url", "origin", url).CombinedOutput(); err != nil {
		t.Fatalf("set-url: %v\n%s", err, out)
	}
}

// A workspace's worktree goes to the source checkout's project, chosen
// with --project, not to whatever its folder would find.
func TestWorkspaceKeepsProject(t *testing.T) {
	for _, fork := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "fork"}[fork], func(t *testing.T) {
			e, r := wsRepo(t)
			ctx := context.Background()
			r.Git("remote", "add", "origin", ghURL)
			legacyProject(t, e, "git@github.com:o/r")
			b := legacyProject(t, e, "git@github.com:o/r.git")
			ad, err := e.AdoptFolderWith(ctx, r.Dir, AdoptOptions{Project: b})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.CreateThread(ctx, ThreadOptions{Prompt: "go", Author: "Ann", Worktree: ad.Worktree.ID}); err != nil {
				t.Fatal(err)
			}
			// The canonical URL's project exists too now.
			legacyProject(t, e, ghURL)
			add, err := e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir: r.Dir, Name: "w", Fork: fork})
			if err != nil {
				t.Fatal(err)
			}
			w, err := e.Worktree(add.Worktree)
			if err != nil || w.Project != b {
				t.Fatalf("workspace's worktree %+v %v", w, err)
			}
		})
	}
}
