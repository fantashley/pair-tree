package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fantashley/pair-tree/internal/ghx"
	"github.com/fantashley/pair-tree/internal/gitx"
)

// How a pull request was merged, as commit alias --github decides it.
const (
	// PRSquash: the merge commit rewrites the pull request's commits.
	PRSquash = "squash"
	// PRRebase: each commit the merge left rewrites one of the pull
	// request's, in order.
	PRRebase = "rebase"
	// PRMerge: a merge commit; the pull request's own commits are on
	// the base branch, so no alias is needed.
	PRMerge = "merge"
	// PRNone: the pull request's head itself is on the base branch.
	PRNone = "none"
)

// rebaseWindow is how long before the merge commit GitHub may have
// written the earlier commits of a rebase.
const rebaseWindow = 10 * time.Minute

// Errors of commit alias --github.
var (
	// ErrNoGitHubRemote is a repository with no remote on github.com.
	ErrNoGitHubRemote = errors.New("no remote of this repository is on github.com")
	// ErrWrongRepository is a pull request of a repository that isn't
	// one of this repository's remotes.
	ErrWrongRepository = errors.New("not a repository this one has as a remote")
	// ErrPRAmbiguous is a pull request that can't be placed, or whose
	// merge can't be told, without a guess.
	ErrPRAmbiguous = errors.New("ambiguous")
	// ErrPROpen is a pull request not merged yet.
	ErrPROpen = errors.New("it is open: nothing to alias until it is merged")
	// ErrPRClosed is a pull request closed without being merged.
	ErrPRClosed = errors.New("it was closed without being merged")
	// ErrPRUnverified is a merge that neither a rebase nor a squash
	// explains.
	ErrPRUnverified = errors.New("can't tell how it was merged: use commit alias --from and --to")
	// ErrPRCommitsMissing is a pull request whose commits, or merge
	// commit, aren't in the repository.
	ErrPRCommitsMissing = errors.New("commits missing from this repository")
	// ErrUnsafeHistory is a shallow repository or a partial clone, which
	// commit alias --github refuses.
	ErrUnsafeHistory = errors.New("can't read this repository's history safely")
)

// PullRequestAliasOptions are commit alias --github's.
type PullRequestAliasOptions struct {
	// PR is N, #N or https://github.com/OWNER/REPO/pull/N.
	PR string
	// Author names who made the aliases (default: Git's user.name).
	Author string
	// AllRebased records a rebase's earlier pairs too, on the person's
	// word (only its merge commit's is proved).
	AllRebased bool
}

// PullRequestAlias is what commit alias --github recorded.
type PullRequestAlias struct {
	Project    string `json:"project"`
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	URL        string `json:"url"`
	// Method is PRSquash, PRRebase, PRMerge or PRNone.
	Method      string              `json:"method"`
	MergeCommit string              `json:"merge_commit"`
	Aliases     []*CommitAliasAdded `json:"aliases"`
	Skipped     []AliasSkip         `json:"skipped,omitempty"`
	// Suggested are a rebase's earlier pairs, left to the person without
	// AllRebased.
	Suggested []AliasSuggestion `json:"suggested,omitempty"`
}

// AliasSuggestion is a pair of a rebase that commit alias --github didn't
// record, with the command that records it.
type AliasSuggestion struct {
	To      string   `json:"to"`
	From    []string `json:"from"`
	Command string   `json:"command"`
}

// AliasSkip is a pair of a rebase that got no alias, and why.
type AliasSkip struct {
	To     string   `json:"to"`
	From   []string `json:"from"`
	Reason string   `json:"reason"`
	err    error
}

// PRCommitsMissingError says which commits are missing and how to fetch
// them. It wraps ErrPRCommitsMissing.
type PRCommitsMissingError struct {
	Repository string   `json:"repository"`
	Number     int      `json:"number"`
	Missing    []string `json:"missing"`
	Commands   []string `json:"commands"`
}

func (e *PRCommitsMissingError) Error() string {
	return fmt.Sprintf("%s#%d: %d of its commits aren't in this repository, and commit alias --github doesn't fetch; run\n  %s\nthen try again",
		e.Repository, e.Number, len(e.Missing), strings.Join(e.Commands, "\n  "))
}

func (e *PRCommitsMissingError) Unwrap() error { return ErrPRCommitsMissing }

// githubRepo is a GitHub repository among a repository's remotes.
type githubRepo struct {
	repo    ghx.Repository
	remotes []string // sorted, origin first
}

// githubRepos groups a repository's remotes by the GitHub repository
// they name.
func githubRepos(ctx context.Context, repo *gitx.Repo) ([]githubRepo, error) {
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	var out []githubRepo
	for _, r := range remotes {
		c, ok := gitx.CanonicalRemote(r.URL)
		if !ok {
			continue
		}
		gr, ok := ghx.RepositoryOfURL(c)
		if !ok {
			continue
		}
		i := slices.IndexFunc(out, func(g githubRepo) bool { return g.repo.Same(gr) })
		if i < 0 {
			out = append(out, githubRepo{repo: gr})
			i = len(out) - 1
		}
		out[i].remotes = append(out[i].remotes, r.Name)
	}
	for i := range out {
		slices.SortFunc(out[i].remotes, func(a, b string) int {
			if (a == "origin") != (b == "origin") {
				if a == "origin" {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
	}
	return out, nil
}

// AliasPullRequest records the aliases a pull request merged on GitHub
// needs, in the project of the repository at dir, asking gh what was
// merged. See docs/DESIGN.md, "Rewritten commits", Pull requests.
func (e *Engine) AliasPullRequest(ctx context.Context, dir string, opts PullRequestAliasOptions) (*PullRequestAlias, error) {
	ref, err := ghx.ParseRef(opts.PR)
	if err != nil {
		return nil, err
	}
	// The commits GitHub names are the ones read, never replacements.
	ctx = gitx.WithoutReplacements(ctx)
	repo, project, err := e.aliasRepo(ctx, dir)
	if err != nil {
		return nil, err
	}
	repos, err := githubRepos(ctx, repo)
	if err != nil {
		return nil, err
	}
	var gr githubRepo
	switch {
	case ref.Repo != nil:
		i := slices.IndexFunc(repos, func(g githubRepo) bool { return g.repo.Same(*ref.Repo) })
		if i < 0 {
			return nil, fmt.Errorf("%s: %w", ref.Repo, ErrWrongRepository)
		}
		gr = repos[i]
	case len(repos) == 0:
		return nil, ErrNoGitHubRemote
	case len(repos) > 1:
		var names []string
		for _, g := range repos {
			names = append(names, g.repo.String())
		}
		return nil, fmt.Errorf("#%d: %w: the remotes name several GitHub repositories (%s): give the pull request's URL",
			ref.Number, ErrPRAmbiguous, strings.Join(names, ", "))
	default:
		gr = repos[0]
	}
	name := fmt.Sprintf("%s#%d", gr.repo, ref.Number)
	remote := shellQuote(gr.remotes[0])
	if shallow, err := repo.IsShallow(ctx); err != nil {
		return nil, err
	} else if shallow {
		return nil, fmt.Errorf("%s: %w: the repository is shallow, and its cut history can make a merge look like a rewrite; run\n  git fetch --unshallow -- %s\nthen try again", name, ErrUnsafeHistory, remote)
	}
	// Grafts are off under ctx (GIT_GRAFT_FILE): a Git that names
	// another grafts file didn't take that, so anything there but
	// nothing or an empty regular file refuses.
	if gp, err := repo.GitPath(ctx, "info/grafts"); err != nil {
		return nil, err
	} else if gp != gitx.NoGraftFile {
		if why, holds := graftFileProblem(gp); why != "" {
			// Only a regular file can be converted: git would open
			// anything else too (and block on a FIFO).
			fix := "remove it (or replace it with a regular file)"
			if holds {
				fix = "convert it into replacement refs, which are ignored, with\n  git replace --convert-graft-file\nor remove it"
			}
			return nil, fmt.Errorf("%s: %w: this Git won't turn grafts off, and the repository's grafts file (%s) %s (grafts change which commits are ancestors); %s, then try again", name, ErrUnsafeHistory, gp, why, fix)
		}
	}
	if partial, err := repo.IsPartialClone(ctx); err != nil {
		return nil, err
	} else if partial {
		return nil, fmt.Errorf("%s: %w: the repository is a partial clone, whose Git may fetch missing objects by itself while it reads, and commit alias --github never fetches", name, ErrUnsafeHistory)
	}

	run := e.gh
	if run == nil {
		run = ghx.Exec
	}
	pr, err := ghx.GetPullRequest(ctx, run, gr.repo, ref.Number)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	base, ok := ghx.ParseRepository(pr.Base.Repo.FullName)
	if pr.Number != ref.Number || !ok || !base.Same(gr.repo) {
		return nil, fmt.Errorf("%s: gh answered for another pull request (%s#%d)", name, pr.Base.Repo.FullName, pr.Number)
	}
	switch {
	case pr.State == "open":
		return nil, fmt.Errorf("%s: %w", name, ErrPROpen)
	case !pr.Merged:
		return nil, fmt.Errorf("%s: %w", name, ErrPRClosed)
	case !ValidOID(pr.MergeCommit) || !ValidOID(pr.Head.SHA):
		return nil, fmt.Errorf("%s: gh gave no merge commit or head for a merged pull request", name)
	case pr.Commits <= 0:
		return nil, fmt.Errorf("%s: gh says it has no commits", name)
	case pr.Commits > ghx.MaxCommits:
		return nil, fmt.Errorf("%s has %d commits, more than the %d GitHub lists: record its aliases with --from and --to", name, pr.Commits, ghx.MaxCommits)
	}
	listed, err := ghx.PullRequestCommits(ctx, run, gr.repo, ref.Number)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var ps []string
	seen := map[string]bool{}
	for _, c := range listed {
		if !ValidOID(c.SHA) || seen[c.SHA] {
			return nil, fmt.Errorf("%s: gh listed a commit twice, or one that isn't a full commit id (%q)", name, c.SHA)
		}
		seen[c.SHA] = true
		ps = append(ps, c.SHA)
	}
	if len(ps) != pr.Commits || ps[len(ps)-1] != pr.Head.SHA {
		last := "nothing"
		if len(ps) > 0 {
			last = shortCommit(ps[len(ps)-1])
		}
		return nil, fmt.Errorf("%s: gh listed %d commits ending at %s, not its %d ending at its head %s",
			name, len(ps), last, pr.Commits, shortCommit(pr.Head.SHA))
	}
	res := &PullRequestAlias{Project: project, Repository: gr.repo.String(), Number: ref.Number, URL: pr.URL,
		MergeCommit: pr.MergeCommit, Aliases: []*CommitAliasAdded{}}
	if res.URL == "" {
		res.URL = fmt.Sprintf("%s/pull/%d", gr.repo.URL(), ref.Number)
	}

	// Everything must be here: nothing is fetched.
	have, err := repo.HasCommits(ctx, append([]string{pr.MergeCommit}, ps...))
	if err != nil {
		return nil, err
	}
	missing := &PRCommitsMissingError{Repository: gr.repo.String(), Number: ref.Number}
	if slices.ContainsFunc(ps, func(p string) bool { return !have[p] }) {
		for _, p := range ps {
			if !have[p] {
				missing.Missing = append(missing.Missing, p)
			}
		}
		missing.Commands = append(missing.Commands, fmt.Sprintf("git fetch -- %s refs/pull/%d/head", remote, ref.Number))
	}
	if !have[pr.MergeCommit] {
		missing.Missing = append(missing.Missing, pr.MergeCommit)
		// The base branch is GitHub's text: named only if it is a plain
		// branch name (else the merge commit itself is fetched).
		what := pr.MergeCommit
		if plainBranch(pr.Base.Ref) {
			what = shellQuote("refs/heads/" + pr.Base.Ref)
		}
		missing.Commands = append(missing.Commands, fmt.Sprintf("git fetch -- %s %s", remote, what))
	}
	if len(missing.Missing) > 0 {
		return nil, missing
	}

	m := pr.MergeCommit
	head := pr.Head.SHA
	raw, err := repo.RawCommits(ctx, []string{m})
	if err != nil {
		return nil, err
	}
	mc := raw[m]
	onBase := head == m
	if !onBase {
		if onBase, err = repo.IsAncestor(ctx, head, m); err != nil {
			return nil, err
		}
	}
	if onBase {
		res.Method = PRNone
		if len(mc.Parents) > 1 {
			res.Method = PRMerge
		}
		return res, nil
	}
	if len(mc.Parents) != 1 {
		return nil, fmt.Errorf("%s: %w (its merge commit %s has %d parents and doesn't hold its head)", name, ErrPRUnverified, shortCommit(m), len(mc.Parents))
	}

	rebase, err := rebasePairs(ctx, repo, ps, m, mc)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	author := opts.Author
	if author == "" {
		author, _, _ = repo.Config(ctx, "user.name")
	}
	// Blame reads blobs: the guard keeps gc from deleting one meanwhile.
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	b, err := e.aliasBlamer(ctx, repo, project)
	if err != nil {
		return nil, err
	}
	squash, err := squashSource(ctx, b, ps, head, m, mc.Parents[0])
	if err != nil {
		return nil, err
	}
	switch {
	case rebase == nil && squash == nil:
		return nil, fmt.Errorf("%s: %w", name, ErrPRUnverified)
	case rebase != nil && squash != nil && len(ps) > 1:
		return nil, fmt.Errorf("%s: %w: both a squash and a rebase explain its merge: use commit alias --from and --to", name, ErrPRAmbiguous)
	case rebase == nil:
		res.Method = PRSquash
		planned, err := e.planAlias(ctx, b, *squash, author)
		if err != nil {
			return nil, fmt.Errorf("%s: aliasing %s: %w", name, shortCommit(m), err)
		}
		res.Aliases = append(res.Aliases, planned)
		if err := e.appendAliases(ctx, project, res.Aliases, nil); err != nil {
			return nil, err
		}
		return res, nil
	}

	res.Method = PRRebase
	live, err := e.liveAliases(project)
	if err != nil {
		return nil, err
	}
	keep := map[string]*CommitAlias{} // the existing aliases planning may replace
	for i, r := range rebase {
		as := aliasSource{base: r.base, from: []string{ps[i]}, to: r.to}
		if r.to != m && !opts.AllRebased {
			res.Suggested = append(res.Suggested, AliasSuggestion{To: r.to, From: as.from,
				Command: fmt.Sprintf("pair-tree commit alias --from %s --to %s", ps[i], r.to)})
			continue
		}
		if al := live[r.to]; al != nil && r.to != m && !sameSource(al, as) {
			res.Skipped = append(res.Skipped, AliasSkip{To: r.to, From: as.from, Reason: "it has an alias of other commits already"})
			continue
		}
		keep[r.to] = live[r.to]
		planned, err := e.planAlias(ctx, b, as, author)
		if errors.Is(err, ErrAliasNoMatch) || errors.Is(err, ErrAliasUnrecorded) {
			res.Skipped = append(res.Skipped, AliasSkip{To: r.to, From: as.from, Reason: err.Error(), err: err})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: aliasing %s to %s: %w", name, shortCommit(r.to), shortCommit(ps[i]), err)
		}
		res.Aliases = append(res.Aliases, planned)
	}
	if len(res.Aliases) == 0 {
		why := ErrAliasNoMatch
		for _, s := range res.Skipped {
			if errors.Is(s.err, ErrAliasUnrecorded) {
				why = ErrAliasUnrecorded
			}
		}
		return nil, fmt.Errorf("%s: none of the rebased commits it would record could be aliased: %w", name, why)
	}
	err = e.appendAliases(ctx, project, res.Aliases, func(now map[string]*CommitAlias) error {
		for to, was := range keep {
			if to != m && !sameRecord(now[to], was) {
				return fmt.Errorf("%s: the alias of %s changed meanwhile: try again", name, shortCommit(to))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// sameRecord reports whether two reads of an alias log's live alias of a
// commit found the same record.
func sameRecord(a, b *CommitAlias) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Batch == b.Batch && a.FirstBatch == b.FirstBatch && a.Time.Equal(b.Time)
}

// sameSource reports whether an alias names the same source commits as
// as.
func sameSource(al *CommitAlias, as aliasSource) bool {
	return al.Base == as.base && slices.Equal(al.From, as.from)
}

// rebasePair is a commit a rebase left on the base branch: it rewrites
// the listed commit at the same place, whose parent is base.
type rebasePair struct {
	to, base string
}

// rebasePairs returns the commits a rebase merge of ps left, ending at m
// (one parent), paired with ps by order, when they prove it: ps linear,
// m's first-parent chain as long, each of its commits with one parent
// and the author and message of the listed commit at its place, byte for
// byte, none of them listed, and each with m's committer, written at
// most rebaseWindow before m. Nil when m isn't a copy of the last listed
// commit; ErrPRAmbiguous when it is but the rest isn't proved.
func rebasePairs(ctx context.Context, repo *gitx.Repo, ps []string, m string, mc gitx.RawCommit) ([]rebasePair, error) {
	praw, err := repo.RawCommits(ctx, ps)
	if err != nil {
		return nil, err
	}
	for i, p := range ps {
		pars := praw[p].Parents
		if len(pars) != 1 || i > 0 && pars[0] != ps[i-1] {
			return nil, nil // not linear: no rebase
		}
	}
	n := len(ps)
	chain := make([]string, n)
	raws := make([]gitx.RawCommit, n)
	chain[n-1], raws[n-1] = m, mc
	formed := 1
	for i := n - 2; i >= 0; i-- {
		next := raws[i+1]
		if len(next.Parents) != 1 {
			break
		}
		r, err := repo.RawCommits(ctx, next.Parents)
		if err != nil {
			return nil, err
		}
		chain[i], raws[i] = next.Parents[0], r[next.Parents[0]]
		formed++
	}
	same := func(i int) bool {
		return raws[i].Author == praw[ps[i]].Author && string(raws[i].Message) == string(praw[ps[i]].Message)
	}
	if !same(n - 1) {
		return nil, nil // m isn't a copy of the last commit: no rebase
	}
	matched := 0
	for i := n - formed; i < n; i++ {
		if same(i) {
			matched++
		}
	}
	if matched < n || len(raws[0].Parents) != 1 {
		return nil, fmt.Errorf("%w: %d of the %d commits before its merge commit match its commits", ErrPRAmbiguous, matched, n)
	}
	mWho, mAt, ok := gitx.Ident(mc.Committer)
	if !ok {
		return nil, fmt.Errorf("%w: its merge commit's committer can't be read", ErrPRAmbiguous)
	}
	listed := map[string]bool{}
	for _, p := range ps {
		listed[p] = true
	}
	out := make([]rebasePair, n)
	for i, r := range chain {
		who, at, ok := gitx.Ident(raws[i].Committer)
		if listed[r] || !ok || who != mWho || at.After(mAt) || at.Before(mAt.Add(-rebaseWindow)) {
			return nil, fmt.Errorf("%w: %s matches its commit %s but can't be shown to be this merge's", ErrPRAmbiguous, shortCommit(r), shortCommit(ps[i]))
		}
		out[i] = rebasePair{to: r, base: praw[ps[i]].Parents[0]}
	}
	return out, nil
}

// squashSource returns the alias a squash merge of ps (ending at head)
// into m (whose parent is parent) makes, when it is proved: the commits
// reachable from head and not from parent are exactly ps, head and parent
// have one merge base B, and m's change corresponds strictly to B's to
// head. Nil when it isn't.
func squashSource(ctx context.Context, b *blamer, ps []string, head, m, parent string) (*aliasSource, error) {
	repo := b.repo
	own, more, err := repo.RevList(ctx, head, []string{parent}, len(ps))
	if err != nil {
		return nil, err
	}
	if more || len(own) != len(ps) {
		return nil, nil
	}
	for _, c := range own {
		if !slices.Contains(ps, c.ID) {
			return nil, nil
		}
	}
	bases, err := repo.MergeBases(ctx, head, parent)
	if err != nil || len(bases) != 1 {
		return nil, err
	}
	src, err := repo.TreeDiff(ctx, bases[0], head)
	if err != nil {
		return nil, err
	}
	chs, err := repo.CommitChanges(ctx, []gitx.Commit{{ID: m, Parents: []string{parent}}})
	if err != nil {
		return nil, err
	}
	if _, ok, err := b.correspond(repo, src, chs[m], true); err != nil || !ok {
		return nil, err
	}
	return &aliasSource{base: bases[0], from: slices.Clone(ps), to: m, src: src}, nil
}

// graftFileProblem says why a grafts file a Git would read is unsafe, or
// "" when there is none (nothing at the path, or a folder above it
// missing or not a folder) or it is an empty regular file. Anything
// else refuses: a non-empty file holds grafts, and a special file (a
// FIFO, a device) reports no size while Git could read grafts through
// it, or block opening it. The path isn't followed: a link refuses.
// holds says the file is a non-empty regular file, which git replace
// --convert-graft-file can convert.
func graftFileProblem(path string) (why string, holds bool) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return "", false
	case err != nil:
		return fmt.Sprintf("can't be checked (%v)", err), false
	case !fi.Mode().IsRegular():
		return fmt.Sprintf("isn't a regular file (%s)", fileKind(fi.Mode())), false
	case fi.Size() > 0:
		return "isn't empty", true
	}
	return "", false
}

// fileKind names a file mode's type, for a refusal.
func fileKind(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return "a folder"
	case m&fs.ModeSymlink != 0:
		return "a symbolic link"
	case m&fs.ModeNamedPipe != 0:
		return "a FIFO"
	case m&fs.ModeSocket != 0:
		return "a socket"
	case m&fs.ModeDevice != 0:
		return "a device"
	}
	return "a special file"
}

// plainBranch reports whether name is a branch name safe to show in a
// command: not empty, not an option, and without a refspec's colon,
// whitespace, control characters or the characters Git refuses in
// names.
func plainBranch(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") || strings.Contains(name, "..") ||
		strings.Contains(name, "//") || strings.Contains(name, "@{") || !utf8.ValidString(name) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	for _, r := range name {
		if r <= ' ' || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(":~^?*[\\", r) {
			return false
		}
	}
	return true
}
