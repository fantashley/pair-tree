package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/jjx"
)

// jjCarried are the jj settings a managed checkout of a jj project gets
// from the project (docs/DESIGN.md, "jj checkouts"). Nothing else is read.
var jjCarried = []string{"user.name", "user.email", jjTrunk}

// jjExcludeLine is added to a jj checkout's info/exclude, beside jj's own
// .jj/.gitignore.
const jjExcludeLine = "/" + JJDir + "/"

// findJJ is jjx.Find; tests replace it.
var findJJ = jjx.Find

// jjFor decides whether a managed checkout of the project at proj is a
// jj checkout: the project has a .jj folder at its top level, jj is on
// PATH and new enough, and the project's jj repository is colocated with
// its Git repository. head is the worktree's head manifest, conflicts
// as entries (a conflict's sides are at or below its path, so its path
// stands for them all), base its base commit ("" for none); neither may
// hold a top-level .jj, and the warning names the first such path in
// sorted order. It
// returns nil and a warning when the project is a jj project but the
// checkout can't be one, and nil and no warning when the project isn't.
func jjFor(ctx context.Context, proj *gitx.Repo, head Manifest, base string, gitlinks bool) (*jjx.JJ, string, error) {
	fi, err := os.Lstat(filepath.Join(proj.Dir, JJDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if !fi.IsDir() {
		return nil, "", nil
	}
	const plain = "the checkout is a plain Git repository"
	j, err := findJJ(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, fmt.Sprintf("the project is a jj repository, but %v; %s", err, plain), nil
	}
	for _, p := range slices.Sorted(maps.Keys(head)) {
		if IsJJ(p) {
			return nil, fmt.Sprintf("the project is a jj repository, but the worktree records %s, in jj's folder; %s", p, plain), nil
		}
	}
	// jj doesn't support submodules: see docs/DESIGN.md, "Submodules".
	if gitlinks {
		const why = "the project is a jj repository, but the worktree has submodules, which jj doesn't support; %s"
		if hasGitlinks(wantFiles(head)) {
			return nil, fmt.Sprintf(why, plain), nil
		}
		if base != "" {
			if has, err := proj.HasGitlinks(ctx, base); err != nil {
				return nil, "", err
			} else if has {
				return nil, fmt.Sprintf(why, plain), nil
			}
		}
	}
	if base != "" {
		names, err := proj.TopLevelNames(ctx, base)
		if err != nil {
			return nil, "", err
		}
		for _, n := range names {
			if IsJJ(n) {
				return nil, fmt.Sprintf("the project is a jj repository, but the base commit %s has %s, jj's folder, in its tree; %s", base, n, plain), nil
			}
		}
	}
	root, err := j.GitRoot(ctx, proj.Dir)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, fmt.Sprintf("the project has a .jj folder, but jj can't read it (%v); %s", err, plain), nil
	}
	common, err := proj.CommonDir(ctx)
	if err != nil {
		return nil, "", err
	}
	if !samePath(root, common, proj.Dir) {
		return nil, fmt.Sprintf("the project's jj repository is not colocated with its Git repository (jj uses %s); %s", root, plain), nil
	}
	return j, "", nil
}

// samePath reports whether a and b (relative ones against dir) name the
// same folder, symlinks resolved.
func samePath(a, b, dir string) bool {
	norm := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return resolveExisting(p)
	}
	return norm(a) == norm(b)
}

// resolveExisting returns the absolute path p cleaned, with the symbolic
// links of its longest existing part resolved: what it names, even when
// its last parts don't exist (a folder gone, a .git file in it).
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for q := p; ; q = filepath.Dir(q) {
		if r, err := filepath.EvalSymlinks(q); err == nil {
			slices.Reverse(rest)
			return filepath.Join(append([]string{r}, rest...)...)
		}
		if filepath.Dir(q) == q {
			return p
		}
		rest = append(rest, filepath.Base(q))
	}
}

// setupJJ makes the managed clone at clone (in its staging folder) a jj
// repository colocated with it: the project's identity for the first
// working-copy commit, the project's bookmarks tracked through the local
// remote (unless the project has a remote named local of its own) and
// no other remote's, and the carried settings the project has in the
// clone's repository config. It returns jj's warnings.
func (e *Engine) setupJJ(ctx context.Context, j *jjx.JJ, proj, clone *gitx.Repo, remotes []gitx.Remote) ([]string, error) {
	if _, err := ensureExcluded(ctx, clone, []string{jjExcludeLine}); err != nil {
		return nil, err
	}
	type setting struct{ key, value string }
	var carry []setting
	var overrides []jjx.Override
	for _, key := range jjCarried {
		// Set somewhere, not by jj's defaults.
		listed, err := j.ConfigListed(ctx, proj.Dir, key)
		if err != nil {
			return nil, fmt.Errorf("reading the project's jj config: %w", err)
		}
		if !listed {
			continue
		}
		v, ok, err := j.ConfigGet(ctx, proj.Dir, key)
		if err != nil {
			return nil, fmt.Errorf("reading the project's jj config: %w", err)
		}
		if !ok {
			continue
		}
		carry = append(carry, setting{key, v})
		if key == "user.name" || key == "user.email" {
			overrides = append(overrides, jjx.Override{Key: key, Value: v})
		}
	}
	// Local bookmarks come from the project's alone, wherever the user's
	// config would track others (the project's own local included).
	hasLocal := false
	for _, r := range remotes {
		hasLocal = hasLocal || r.Name == "local"
		overrides = append(overrides, jjx.Override{Key: jjRemoteKey(r.Name), Value: "~*"})
	}
	if !hasLocal {
		overrides = append(overrides, jjx.Override{Key: jjRemoteKey("local"), Value: "*"})
	}
	// Before 0.42 this deprecated setting tracks every remote, whatever
	// the patterns above say.
	legacy := j.Version.Less(jjx.Version{0, 42, 0})
	if legacy {
		overrides = append(overrides, jjx.Override{Key: jjAutoLocal, Value: "false", Raw: true})
	}
	// Init never evaluates a trunk() the new repository can't resolve.
	overrides = append(overrides, jjx.Override{Key: jjTrunk, Value: "root()"})
	initWarnings, err := j.InitColocate(ctx, clone.Dir, overrides)
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, w := range initWarnings {
		if legacy && strings.Contains(w, jjAutoLocal) {
			continue // its deprecation, which we caused
		}
		warnings = append(warnings, "jj: "+w)
	}
	for _, s := range carry {
		if err := e.atStep("jj-config"); err != nil {
			return nil, err
		}
		if err := j.ConfigSetRepo(ctx, clone.Dir, s.key, s.value); err != nil {
			return nil, err
		}
	}
	carried := slices.ContainsFunc(carry, func(s setting) bool { return s.key == jjTrunk })
	fixed, err := fixTrunk(ctx, j, clone.Dir, carried)
	if err != nil {
		return nil, err
	}
	return append(warnings, fixed...), nil
}

// fixTrunk makes trunk() resolve in the jj repository at dir, or jj fails
// or warns there: first without the project's, if it was carried, then
// as root(). It returns a warning for each step taken.
func fixTrunk(ctx context.Context, j *jjx.JJ, dir string, carried bool) ([]string, error) {
	var warnings []string
	setRoot := false
	for {
		rerr := j.Resolves(ctx, dir, "trunk()", "trunk()")
		if rerr == nil {
			return warnings, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var je *jjx.Error
		if !errors.As(rerr, &je) && !errors.Is(rerr, jjx.ErrRevsetWarning) {
			return nil, rerr
		}
		switch {
		case carried:
			if err := j.ConfigUnsetRepo(ctx, dir, jjTrunk); err != nil {
				return nil, err
			}
			carried = false
			warnings = append(warnings, fmt.Sprintf("the project's trunk() doesn't resolve in the checkout, so it isn't carried: %v", rerr))
		case !setRoot:
			if err := j.ConfigSetRepo(ctx, dir, jjTrunk, "root()"); err != nil {
				return nil, err
			}
			setRoot = true
			warnings = append(warnings, fmt.Sprintf("trunk() doesn't resolve in the checkout, so it is root() there: %v", rerr))
		default:
			return nil, fmt.Errorf("trunk() doesn't resolve in the checkout: %w", rerr)
		}
	}
}

// placedJJ runs in a jj checkout just moved into place: jj notes where
// the repository now is, so its config record isn't taken for an
// orphan's, and trunk() is checked again, since user config rules scoped
// to the checkout's folder apply only now. Failures are warnings: the
// files are in place.
func placedJJ(ctx context.Context, j *jjx.JJ, dir string) []string {
	if err := j.Root(ctx, dir); err != nil {
		return []string{fmt.Sprintf("jj can't open the checkout after moving it into place: %v", err)}
	}
	warnings, err := fixTrunk(ctx, j, dir, false)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("checking trunk() in the checkout: %v", err))
	}
	return warnings
}

// jjAutoLocal is the setting jj before 0.42 reads to track every remote.
const jjAutoLocal = "git.auto-local-bookmark"

// jjTrunk is the trunk() alias's config key.
const jjTrunk = `revset-aliases."trunk()"`

// jjRemoteKey is the config key of a remote's bookmark auto-tracking.
func jjRemoteKey(remote string) string {
	return "remotes." + jjx.TOMLString(remote) + ".auto-track-bookmarks"
}
