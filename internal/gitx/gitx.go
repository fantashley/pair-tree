// Package gitx is a thin wrapper over the git command-line tool. Every
// command runs as `git -C <dir> …`, so it works on the repository at dir
// whatever the process's working folder is.
package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ErrNotTopLevel is returned by Open for a folder that is inside a Git
// repository's working tree but isn't its top level.
var ErrNotTopLevel = errors.New("not the top level of a Git repository")

// ErrNotRepo is returned by Open for a folder that isn't in a Git working
// tree.
var ErrNotRepo = errors.New("not in a Git repository")

// ErrNoCommits is returned by Head for a repository whose current branch
// has no commits yet.
var ErrNoCommits = errors.New("the repository has no commits yet")

// Repo is the top level of a Git working tree.
type Repo struct {
	// Dir is the absolute path of the top level, with symbolic links
	// resolved.
	Dir string
}

// Error is a git command that failed.
type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = e.Err.Error()
	}
	return fmt.Sprintf("git %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *Error) Unwrap() error { return e.Err }

// exitCode returns the exit code of a failed git command, or -1.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// repoEnv lists environment variables that would point git at another
// repository or index than the one named by -C. They are set while git
// runs hooks, for example.
var repoEnv = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_NAMESPACE",
	"GIT_PREFIX",
}

func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	env := os.Environ()
	out := env[:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, v := range repoEnv {
			if name == v {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	cmd.Env = out
	return cmd
}

// run runs git in dir and returns its standard output.
func run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return stdout.Bytes(), &Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

// Open returns the repository whose top level is dir. It refuses a folder
// that isn't a Git working tree's top level: ErrNotRepo outside a working
// tree (a bare repository included), ErrNotTopLevel inside one.
func Open(ctx context.Context, dir string) (*Repo, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(real); err != nil {
		return nil, err
	} else if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", abs)
	}
	out, err := run(ctx, real, "rev-parse", "--show-toplevel")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	top := strings.TrimSuffix(string(out), "\n")
	var gerr *Error
	if errors.As(err, &gerr) && (strings.Contains(gerr.Stderr, "not a git repository") ||
		strings.Contains(gerr.Stderr, "must be run in a work tree")) {
		return nil, fmt.Errorf("%s: %w", abs, ErrNotRepo)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", abs, err)
	}
	if top == "" {
		return nil, fmt.Errorf("%s: %w", abs, ErrNotRepo)
	}
	realTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		return nil, err
	}
	if realTop != real {
		return nil, fmt.Errorf("%s: %w (the top level is %s)", abs, ErrNotTopLevel, realTop)
	}
	return &Repo{Dir: real}, nil
}

// Remote is a configured remote.
type Remote struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Remotes returns the repository's remotes, sorted by name, with their
// fetch URLs as git reports them (url.<base>.insteadOf applied), except
// that a local path is made absolute against the top level, where git
// resolves it, and has its symbolic links resolved if it exists.
func (r *Repo) Remotes(ctx context.Context) ([]Remote, error) {
	out, err := run(ctx, r.Dir, "remote")
	if err != nil {
		return nil, err
	}
	var remotes []Remote
	for _, name := range strings.Split(string(out), "\n") {
		if name == "" {
			continue
		}
		u, err := run(ctx, r.Dir, "remote", "get-url", "--", name)
		if err != nil {
			return nil, err
		}
		url := strings.TrimSuffix(string(u), "\n")
		if IsLocalPath(url) {
			url = resolveLocal(r.Dir, url)
		}
		remotes = append(remotes, Remote{Name: name, URL: url})
	}
	return remotes, nil
}

// resolveLocal returns the local remote path p, relative to the top level
// top if it isn't absolute, as the file system resolves it: with symbolic
// links followed before any ".." after them. A path that doesn't resolve is
// returned anchored but otherwise as written, since cleaning it lexically
// could name another folder.
func resolveLocal(top, p string) string {
	if !filepath.IsAbs(p) {
		p = top + string(filepath.Separator) + p
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// IsLocalPath reports whether a remote URL is a path on this machine rather
// than a URL (scheme://…) or an scp-style address (host:path), following
// git's rule: a colon before the first slash makes it an address.
func IsLocalPath(url string) bool {
	if url == "" || strings.Contains(url, "://") {
		return false
	}
	colon := strings.IndexByte(url, ':')
	slash := strings.IndexByte(url, '/')
	return colon < 0 || slash >= 0 && slash < colon
}

// Head returns the commit HEAD points at, or ErrNoCommits if HEAD names a
// branch with no commits yet.
func (r *Repo) Head(ctx context.Context) (string, error) {
	out, err := run(ctx, r.Dir, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if exitCode(err) == 1 && len(bytes.TrimSpace(out)) == 0 {
			// --verify --quiet exits 1 without a message when the name
			// doesn't resolve. Make sure that's an unborn branch rather
			// than a detached HEAD at something that isn't a commit.
			if _, serr := run(ctx, r.Dir, "symbolic-ref", "--quiet", "HEAD"); serr == nil {
				return "", ErrNoCommits
			}
		}
		return "", fmt.Errorf("resolving HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ResolveCommit returns the full object name of the commit that rev names.
func (r *Repo) ResolveCommit(ctx context.Context, rev string) (string, error) {
	if rev == "" {
		return "", errors.New("empty revision")
	}
	out, err := run(ctx, r.Dir, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if exitCode(err) == 1 {
			return "", fmt.Errorf("%q does not name a commit in %s", rev, r.Dir)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Tree entry modes.
const (
	ModeFile       = "100644"
	ModeExecutable = "100755"
	ModeSymlink    = "120000"
	ModeGitlink    = "160000"
	ModeTree       = "040000"
)

// TreeEntry is one entry of a recursive tree listing.
type TreeEntry struct {
	Mode string
	Type string // blob, commit (a gitlink) or tree
	OID  string
	Path string // slash-separated, relative to the top level
}

// LsTree lists every entry of commit's tree, recursively, without trees
// themselves. Gitlinks are listed with type commit.
func (r *Repo) LsTree(ctx context.Context, commit string) ([]TreeEntry, error) {
	out, err := run(ctx, r.Dir, "ls-tree", "-r", "-z", "--full-tree", "--end-of-options", commit)
	if err != nil {
		return nil, err
	}
	var entries []TreeEntry
	for _, rec := range splitZ(out) {
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: unexpected line %q", rec)
		}
		entries = append(entries, TreeEntry{Mode: f[0], Type: f[1], OID: f[2], Path: path})
	}
	return entries, nil
}

// IndexFile is a path in the working tree that LsFiles lists.
type IndexFile struct {
	Path string
	// Mode is the path's mode in the index, such as ModeGitlink, or ""
	// for an untracked path.
	Mode string
}

// LsFiles lists the paths in the index (`ls-files --stage`) and the
// untracked paths git doesn't ignore (`ls-files --others
// --exclude-standard`), each once, sorted, relative to the top level.
// Indexed paths missing from disk are listed too. An untracked nested
// repository is listed as its folder, with a trailing slash. A path with
// unmerged entries is listed once, with the mode of its first entry, or
// ModeGitlink if any entry is a gitlink.
func (r *Repo) LsFiles(ctx context.Context) ([]IndexFile, error) {
	staged, err := run(ctx, r.Dir, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, err
	}
	others, err := run(ctx, r.Dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	at := map[string]int{} // index in files, for unmerged paths
	var files []IndexFile
	for _, rec := range splitZ(staged) {
		// <mode> SP <object> SP <stage> TAB <path>
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-files: unexpected line %q", rec)
		}
		if i, ok := at[path]; ok {
			// Another stage of an unmerged path: a gitlink in any stage
			// makes the path a gitlink.
			if f[0] == ModeGitlink {
				files[i].Mode = ModeGitlink
			}
			continue
		}
		seen[path] = true
		at[path] = len(files)
		files = append(files, IndexFile{Path: path, Mode: f[0]})
	}
	for _, p := range splitZ(others) {
		if !seen[p] {
			seen[p] = true
			files = append(files, IndexFile{Path: p})
		}
	}
	slices.SortFunc(files, func(a, b IndexFile) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}

func splitZ(out []byte) []string {
	var recs []string
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec != "" {
			recs = append(recs, rec)
		}
	}
	return recs
}

// ReadBlobs reads the contents of the blobs named by oids with one
// `git cat-file --batch` and calls fn with each, in order. It stops at the
// first error fn returns.
func (r *Repo) ReadBlobs(ctx context.Context, oids []string, fn func(oid string, data []byte) error) (err error) {
	if len(oids) == 0 {
		return nil
	}
	args := []string{"cat-file", "--batch"}
	cmd := command(ctx, r.Dir, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	// Feed the names from another goroutine, so a full output pipe can't
	// stall the writer.
	writeErr := make(chan error, 1)
	go func() {
		w := bufio.NewWriter(stdin)
		var err error
		for _, oid := range oids {
			if strings.ContainsAny(oid, " \n") {
				err = fmt.Errorf("bad object name %q", oid)
				break
			}
			if _, err = w.WriteString(oid + "\n"); err != nil {
				break
			}
		}
		if err == nil {
			err = w.Flush()
		}
		if cerr := stdin.Close(); err == nil {
			err = cerr
		}
		writeErr <- err
	}()
	defer func() {
		if err != nil {
			cmd.Process.Kill()
		}
		werr := cmd.Wait()
		<-writeErr
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		} else if err == nil && werr != nil {
			err = &Error{Args: args, Stderr: stderr.String(), Err: werr}
		}
	}()
	br := bufio.NewReaderSize(stdout, 64<<10)
	for _, oid := range oids {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := br.ReadString('\n')
		if err != nil {
			return fmt.Errorf("git cat-file: reading %s: %w", oid, err)
		}
		f := strings.Fields(header)
		if len(f) == 2 && f[1] == "missing" {
			return fmt.Errorf("git cat-file: object %s is missing", oid)
		}
		if len(f) != 3 || f[0] != oid {
			return fmt.Errorf("git cat-file: unexpected header %q for %s", strings.TrimSpace(header), oid)
		}
		if f[1] != "blob" {
			return fmt.Errorf("git cat-file: %s is a %s, not a blob", oid, f[1])
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || size < 0 {
			return fmt.Errorf("git cat-file: bad size in %q", strings.TrimSpace(header))
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(br, data); err != nil {
			return fmt.Errorf("git cat-file: reading %s: %w", oid, err)
		}
		if b, err := br.ReadByte(); err != nil || b != '\n' {
			return fmt.Errorf("git cat-file: %s is not followed by a newline", oid)
		}
		if err := fn(oid, data); err != nil {
			return err
		}
	}
	return nil
}
