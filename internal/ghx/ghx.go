// Package ghx asks GitHub about pull requests through the GitHub CLI,
// gh, with the person's own login. It sends GitHub a repository and a
// pull request number, nothing else. See docs/DESIGN.md, "Rewritten
// commits", Pull requests.
package ghx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Host is the only GitHub host covered.
const Host = "github.com"

// MaxCommits is the most commits GitHub lists for a pull request.
const MaxCommits = 250

// Errors of gh.
var (
	// ErrNoGH is gh missing from PATH.
	ErrNoGH = errors.New("the GitHub CLI, gh, isn't on PATH (or record the alias with --from and --to)")
	// ErrNotLoggedIn is gh without a login GitHub accepts.
	ErrNotLoggedIn = errors.New("gh isn't logged in to github.com: run gh auth login --hostname github.com")
	// ErrNotFound is a pull request GitHub doesn't have, or that gh's
	// login can't see.
	ErrNotFound = errors.New("no such pull request, or gh's login can't see it")
)

// Runner runs gh with args and returns its standard output. A run that
// fails returns an *Error (or ErrNoGH).
type Runner func(ctx context.Context, args ...string) ([]byte, error)

// Error is a gh run that failed.
type Error struct {
	Args   []string
	Code   int
	Stderr string
}

func (e *Error) Error() string {
	msg := firstLine(e.Stderr)
	if msg == "" {
		msg = fmt.Sprintf("exit status %d", e.Code)
	}
	return "gh " + strings.Join(e.Args, " ") + ": " + msg
}

// firstLine returns the first nonblank line of s that isn't one of gh's
// hints.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "hint:") || strings.HasPrefix(l, "- ") {
			continue
		}
		return l
	}
	return ""
}

// dropEnv lists variables that would point gh at another repository or
// host than the one named.
var dropEnv = []string{"GH_REPO", "GH_HOST"}

// Exec is the Runner that runs gh from PATH: without a terminal or input,
// with prompts, update checks and colour off.
func Exec(ctx context.Context, args ...string) ([]byte, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return nil, ErrNoGH
	}
	cmd := exec.CommandContext(ctx, path, args...)
	env := os.Environ()
	out := env[:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, d := range dropEnv {
			drop = drop || name == d
		}
		if !drop {
			out = append(out, kv)
		}
	}
	cmd.Env = append(out, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_SPINNER_DISABLED=1", "NO_COLOR=1", "CLICOLOR=0", "GH_PAGER=cat")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return stdout.Bytes(), &Error{Args: args, Code: ee.ExitCode(), Stderr: stderr.String()}
		}
		return nil, fmt.Errorf("gh: %w", err)
	}
	return stdout.Bytes(), nil
}

// Repository is a GitHub repository, OWNER/NAME as written.
type Repository struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
}

func (r Repository) String() string { return r.Owner + "/" + r.Name }

// Same reports whether r and o name the same repository (GitHub ignores
// case).
func (r Repository) Same(o Repository) bool {
	return strings.EqualFold(r.Owner, o.Owner) && strings.EqualFold(r.Name, o.Name)
}

// URL is the repository's address.
func (r Repository) URL() string { return "https://" + Host + "/" + r.String() }

var (
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
	nameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// ParseRepository reads OWNER/NAME, refusing anything else (so it can go
// into an API path as it is).
func ParseRepository(s string) (Repository, bool) {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || !ownerRE.MatchString(owner) || !nameRE.MatchString(name) || name == "." || name == ".." {
		return Repository{}, false
	}
	return Repository{Owner: owner, Name: name}, true
}

// RepositoryOfURL returns the GitHub repository of a canonical remote URL
// (https://github.com/OWNER/NAME), or false.
func RepositoryOfURL(canonical string) (Repository, bool) {
	rest, ok := strings.CutPrefix(canonical, "https://"+Host+"/")
	if !ok {
		return Repository{}, false
	}
	return ParseRepository(rest)
}

// Ref is how a pull request was named: a number, with the repository
// when it was given as a URL.
type Ref struct {
	Repo   *Repository
	Number int
}

// ParseRef reads N, #N or https://github.com/OWNER/NAME/pull/N (with
// anything after the number's own path segment, such as /files).
func ParseRef(s string) (Ref, error) {
	bad := fmt.Errorf("%q: want a pull request number (12 or #12) or its URL (https://github.com/OWNER/REPO/pull/12)", s)
	num := func(t string) (int, bool) {
		if t == "" || t[0] == '0' || t[0] == '+' || t[0] == '-' {
			return 0, false
		}
		n, err := strconv.Atoi(t)
		return n, err == nil && n > 0
	}
	if n, ok := num(strings.TrimPrefix(s, "#")); ok {
		return Ref{Number: n}, nil
	}
	rest, ok := strings.CutPrefix(s, "https://"+Host+"/")
	if !ok {
		rest, ok = strings.CutPrefix(s, "http://"+Host+"/")
	}
	if !ok || strings.ContainsAny(rest, "?#") {
		return Ref{}, bad
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 4 || parts[2] != "pull" {
		return Ref{}, bad
	}
	repo, ok := ParseRepository(parts[0] + "/" + parts[1])
	if !ok {
		return Ref{}, bad
	}
	n, ok := num(parts[3])
	if !ok {
		return Ref{}, bad
	}
	return Ref{Repo: &repo, Number: n}, nil
}

// PullRequest is what GitHub says of a pull request.
type PullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
	State  string `json:"state"`
	Merged bool   `json:"merged"`
	// MergeCommit is the commit the merge left on the base branch
	// (merge_commit_sha). While the pull request is open it names a
	// test merge: read it only when Merged.
	MergeCommit string `json:"merge_commit_sha"`
	// Commits is how many commits the pull request has.
	Commits int `json:"commits"`
	Head    struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

// Commit is one of a pull request's commits.
type Commit struct {
	SHA     string `json:"sha"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

// classify turns a failed gh run into ErrNotLoggedIn or ErrNotFound when
// it is one.
func classify(err error) error {
	var ge *Error
	if !errors.As(err, &ge) {
		return err
	}
	switch {
	case ge.Code == 4 || strings.Contains(ge.Stderr, "HTTP 401"):
		return fmt.Errorf("%w (%v)", ErrNotLoggedIn, ge)
	case strings.Contains(ge.Stderr, "HTTP 404"):
		return fmt.Errorf("%w (%v)", ErrNotFound, ge)
	}
	return err
}

func (r Repository) pullPath(n int) string {
	return "repos/" + r.String() + "/pulls/" + strconv.Itoa(n)
}

// GetPullRequest asks GitHub for pull request n of repo.
func GetPullRequest(ctx context.Context, run Runner, repo Repository, n int) (*PullRequest, error) {
	out, err := run(ctx, "api", "--hostname", Host, repo.pullPath(n))
	if err != nil {
		return nil, classify(err)
	}
	var pr PullRequest
	if err := json.Unmarshal(out, &pr); err != nil {
		return nil, fmt.Errorf("gh's answer for %s#%d: %w", repo, n, err)
	}
	return &pr, nil
}

// PullRequestCommits asks GitHub for the commits of pull request n of
// repo, oldest first: every page, read as a stream of JSON arrays (what
// gh api --paginate prints).
func PullRequestCommits(ctx context.Context, run Runner, repo Repository, n int) ([]Commit, error) {
	out, err := run(ctx, "api", "--hostname", Host, "--paginate", repo.pullPath(n)+"/commits?per_page=100")
	if err != nil {
		return nil, classify(err)
	}
	var all []Commit
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []Commit
		if err := dec.Decode(&page); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("gh's list of %s#%d's commits: %w", repo, n, err)
		}
		all = append(all, page...)
	}
	return all, nil
}
