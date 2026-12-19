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
	"sync"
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
	full := []string{"-C", dir}
	if isReadOnly(ctx) {
		// On the command line: the last word on a setting, after the
		// repository's, the person's and anything the environment
		// carries (GIT_CONFIG_PARAMETERS, GIT_CONFIG_COUNT).
		for _, c := range readOnlyConfig {
			full = append(full, "-c", c)
		}
	}
	cmd := exec.CommandContext(ctx, "git", append(full, args...)...)
	cmd.Env = Env()
	if noReplace, _ := ctx.Value(noReplaceKey{}).(bool); noReplace {
		cmd.Env = append(cmd.Env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE="+NoGraftFile)
	}
	if isReadOnly(ctx) {
		cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	}
	if b := budgetOf(ctx); b != nil && b.Alloc > 0 {
		cmd.Env = append(cmd.Env, fmt.Sprintf("GIT_ALLOC_LIMIT=%d", b.Alloc))
	}
	return cmd
}

// readOnlyConfig is the configuration every command under ReadOnly
// runs with, whatever the repository's, the person's or the
// environment's says: no signature is checked while commits are listed
// (log.showSignature would run the configured verifier, a program), and
// no file system monitor is asked what changed (core.fsmonitor names a
// hook, a program, or starts Git's daemon). It is cleared, not set to
// false: Git up to 2.35 takes "false" for a hook's path, and every
// version takes an empty value for none.
var readOnlyConfig = []string{
	"log.showSignature=false",
	"core.fsmonitor=",
}

// isReadOnly reports whether ctx is a ReadOnly one.
func isReadOnly(ctx context.Context) bool {
	quiet, _ := ctx.Value(readOnlyKey{}).(bool)
	return quiet
}

type readOnlyKey struct{}

// ReadOnly returns a context under which every git command this
// package runs takes no optional lock (so it never refreshes a
// repository's index), fetches no missing object from a promisor
// remote, and runs no signature verifier; a blame under it reads the
// commits alone, not the configured lists of revisions to ignore
// (blame.ignoreRevsFile names files of the working tree, which may be
// missing): for a reader that must change nothing, reach no network,
// start no configured program and depend on no working file.
func ReadOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyKey{}, true)
}

// ErrBudget is wrapped by the error of a git command that would read
// more than its context's Budget allows.
var ErrBudget = errors.New("more than this reader may read")

// Budget bounds what the git commands run under a context may read
// into memory, for a reader that must not be made to hold a
// repository's large objects: Object is the largest object read whole
// (ReadBlobs, RawCommits; its size is known before it is read), Output
// the most one command may print, and Total the most all of them
// together may read. Alloc is the largest single allocation git itself
// may make (GIT_ALLOC_LIMIT): a blame loads whole the versions of a
// file it walks through, whatever the size of the one asked for. Zero
// is no limit. A command over it stops and fails with an error
// wrapping ErrBudget.
type Budget struct {
	Object, Output, Total, Alloc int64

	mu   sync.Mutex
	used int64
}

type budgetKey struct{}

// WithBudget returns a context whose git commands read within b.
func WithBudget(ctx context.Context, b *Budget) context.Context {
	return context.WithValue(ctx, budgetKey{}, b)
}

func budgetOf(ctx context.Context) *Budget {
	b, _ := ctx.Value(budgetKey{}).(*Budget)
	return b
}

// take counts n more bytes read, or refuses.
func (b *Budget) take(n int64) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Total > 0 && b.used+n > b.Total {
		return fmt.Errorf("git: %w (%d bytes in all)", ErrBudget, b.Total)
	}
	b.used += n
	return nil
}

// object counts an object of size bytes about to be read whole, or
// refuses.
func (b *Budget) object(oid string, size int64) error {
	if b == nil {
		return nil
	}
	if b.Object > 0 && size > b.Object {
		return fmt.Errorf("git: object %s is %d bytes: %w", oid, size, ErrBudget)
	}
	return b.take(size)
}

// output is where a command under a budget writes its standard output:
// it refuses what passes the budget, which stops the command.
type output struct {
	// Not embedded: a bytes.Buffer's ReadFrom would be used instead of
	// Write, past the checks.
	buf bytes.Buffer
	b   *Budget
	err error
}

func (o *output) Write(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	if o.b != nil {
		if o.b.Output > 0 && int64(o.buf.Len()+len(p)) > o.b.Output {
			o.err = fmt.Errorf("git: a command printed over %d bytes: %w", o.b.Output, ErrBudget)
			return 0, o.err
		}
		if o.err = o.b.take(int64(len(p))); o.err != nil {
			return 0, o.err
		}
	}
	return o.buf.Write(p)
}

// runCmd runs a prepared command, collecting its output within the
// context's budget.
func runCmd(ctx context.Context, cmd *exec.Cmd, args []string) ([]byte, error) {
	stdout := &output{b: budgetOf(ctx)}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if stdout.err != nil {
			return nil, stdout.err
		}
		if b := stdout.b; b != nil && b.Alloc > 0 && strings.Contains(stderr.String(), "attempting to allocate") {
			return nil, fmt.Errorf("git %s needs more memory than %d bytes at once: %w", args[0], b.Alloc, ErrBudget)
		}
		return stdout.buf.Bytes(), &Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	return stdout.buf.Bytes(), nil
}

type noReplaceKey struct{}

// NoGraftFile is the grafts file git reads under WithoutReplacements: a
// path below /dev/null, which no one can create, and whose opening fails
// with ENOTDIR, which Git takes as no grafts, silently.
const NoGraftFile = "/dev/null/grafts"

// WithoutReplacements returns a context under which every git command
// this package runs reads objects as stored, ignoring replacement refs
// (git replace) and the legacy grafts file (info/grafts, through
// GIT_GRAFT_FILE), so a commit is the one its id names and its parents
// the ones it stores.
func WithoutReplacements(ctx context.Context) context.Context {
	return context.WithValue(ctx, noReplaceKey{}, true)
}

// Env returns the process's environment without the variables that would
// point git at another repository or index (GIT_DIR and friends), for git
// and for programs that run git, such as a checkout's prepare script.
func Env() []string {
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
	return out
}

// run runs git in dir and returns its standard output.
func run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return runCmd(ctx, command(ctx, dir, args...), args)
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

// GitDir returns the Git directory of the repository dir is in: a
// working tree's, a bare repository's, or the one dir is inside of. It
// returns an error wrapping ErrNotRepo when dir is in none.
func GitDir(ctx context.Context, dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	out, err := run(ctx, real, "rev-parse", "--absolute-git-dir")
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var gerr *Error
	if errors.As(err, &gerr) && strings.Contains(gerr.Stderr, "not a git repository") {
		return "", fmt.Errorf("%s: %w", dir, ErrNotRepo)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// TopLevel returns the top level of the working tree dir is in, with
// symbolic links resolved, or an error wrapping ErrNotRepo.
func TopLevel(ctx context.Context, dir string) (string, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	out, err := run(ctx, real, "rev-parse", "--show-toplevel")
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	top := strings.TrimSuffix(string(out), "\n")
	if err != nil || top == "" {
		var gerr *Error
		if top == "" || errors.As(err, &gerr) && (strings.Contains(gerr.Stderr, "not a git repository") ||
			strings.Contains(gerr.Stderr, "must be run in a work tree")) {
			return "", fmt.Errorf("%s: %w", dir, ErrNotRepo)
		}
		return "", fmt.Errorf("%s: %w", dir, err)
	}
	return filepath.EvalSymlinks(top)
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

// StripUserinfo returns a remote URL without its userinfo, where the
// credentials it may carry are usually written.
// In a URL (scheme://…, also after a remote helper's "transport::"), the
// userinfo before the host, the text up to the last "@" before the first
// "/", "?" or "#", is removed: the user name and the password. A user name
// alone is removed too: Git sends it as the user name, but a token is often
// written there (https://TOKEN@host/…) and a server can take it as the
// secret, so the two can't be told apart. Credentials in the path or query
// are kept.
// The exception is an ssh URL (ssh, git+ssh, ssh+git), whose user name is a
// login, not a secret: only a password is removed from it. Anything else
// (an scp-style address such as git@host:path, a local path, or a URL
// without userinfo) is returned unchanged, byte for byte.
func StripUserinfo(url string) string {
	sep := strings.Index(url, "://")
	if sep < 0 {
		return url
	}
	start := sep + len("://")
	end := len(url)
	if i := strings.IndexAny(url[start:], "/?#"); i >= 0 {
		end = start + i
	}
	at := strings.LastIndexByte(url[start:end], '@')
	if at < 0 {
		return url
	}
	userinfo := url[start : start+at]
	keep := ""
	scheme := url[:sep]
	if i := strings.LastIndex(scheme, "::"); i >= 0 {
		scheme = scheme[i+len("::"):]
	}
	switch strings.ToLower(scheme) {
	case "ssh", "git+ssh", "ssh+git":
		user, _, _ := strings.Cut(userinfo, ":")
		if user != "" {
			keep = user + "@"
		}
	}
	return url[:start] + keep + url[start+at+1:]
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

// TopLevelNames lists the names of the entries at the top of commit's
// tree.
func (r *Repo) TopLevelNames(ctx context.Context, commit string) ([]string, error) {
	out, err := run(ctx, r.Dir, "ls-tree", "-z", "--name-only", "--full-tree", "--end-of-options", commit)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Split(string(out), "\x00") {
		if n != "" {
			names = append(names, n)
		}
	}
	return names, nil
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
	// OID is the object the index holds for the path at stage 0 (a
	// gitlink's commit, say), or "" for an untracked or unmerged path.
	OID string
	// Unmerged says the index holds the path in merge stages (a merge in
	// progress), not at stage 0.
	Unmerged bool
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
		file := IndexFile{Path: path, Mode: f[0], OID: f[1]}
		if f[2] != "0" {
			file.OID, file.Unmerged = "", true
		}
		files = append(files, file)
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
	return r.readObjects(ctx, oids, "blob", fn)
}

// readObjects reads the objects named by oids, each of type typ, with
// one `git cat-file --batch`, and calls fn with each, in order.
func (r *Repo) readObjects(ctx context.Context, oids []string, typ string, fn func(oid string, data []byte) error) (err error) {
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
	budget := budgetOf(ctx)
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
		if f[1] != typ {
			return fmt.Errorf("git cat-file: %s is a %s, not a %s", oid, f[1], typ)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || size < 0 {
			return fmt.Errorf("git cat-file: bad size in %q", strings.TrimSpace(header))
		}
		if err := budget.object(oid, size); err != nil {
			return err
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

// Clone makes a new clone of the repository at src in the folder dst,
// which must be absent or empty, without checking out any files. The
// clone's remote is named origin, whatever clone.defaultRemoteName says,
// and is src.
func Clone(ctx context.Context, src, dst string) (*Repo, error) {
	if !filepath.IsAbs(src) || !filepath.IsAbs(dst) {
		return nil, fmt.Errorf("clone %s into %s: paths must be absolute", src, dst)
	}
	if _, err := run(ctx, filepath.Dir(dst), "clone", "--quiet", "--no-checkout", "--origin", "origin", "--", src, dst); err != nil {
		return nil, err
	}
	return Open(ctx, dst)
}

// AddRemote adds a remote with the given name and URL.
func (r *Repo) AddRemote(ctx context.Context, name, url string) error {
	_, err := run(ctx, r.Dir, "remote", "add", "--", name, url)
	return hideURL(err, url)
}

// RemoveRemote removes a remote and its remote-tracking branches.
func (r *Repo) RemoveRemote(ctx context.Context, name string) error {
	_, err := run(ctx, r.Dir, "remote", "remove", "--", name)
	return err
}

// RenameRemote renames a remote, and its remote-tracking branches with it.
func (r *Repo) RenameRemote(ctx context.Context, from, to string) error {
	_, err := run(ctx, r.Dir, "remote", "rename", "--no-progress", "--", from, to)
	return err
}

// Fetch fetches refspecs from url, without tags. A glob refspec that
// matches nothing is not an error.
func (r *Repo) Fetch(ctx context.Context, url string, refspecs ...string) error {
	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--", url}, refspecs...)
	_, err := run(ctx, r.Dir, args...)
	return err
}

// HasCommit reports whether the repository holds the commit oid.
func (r *Repo) HasCommit(ctx context.Context, oid string) (bool, error) {
	_, err := run(ctx, r.Dir, "cat-file", "-e", "--end-of-options", oid+"^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if exitCode(err) == 1 || exitCode(err) == 128 {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// MergeBase returns the best common ancestor of the commits a and b, as
// `git merge-base` chooses it, or "" if they have none.
func (r *Repo) MergeBase(ctx context.Context, a, b string) (string, error) {
	out, err := run(ctx, r.Dir, "merge-base", "--end-of-options", a, b)
	if err != nil {
		if ctx.Err() == nil && exitCode(err) == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// IsShallow reports whether the repository is a shallow clone, whose
// history stops short of some commits' parents.
func (r *Repo) IsShallow(ctx context.Context) (bool, error) {
	out, err := run(ctx, r.Dir, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// DetachAt points HEAD straight at commit (a detached HEAD) and makes the
// index commit's tree, without touching the files in the working tree or
// any branch.
func (r *Repo) DetachAt(ctx context.Context, commit string) error {
	if _, err := run(ctx, r.Dir, "update-ref", "--no-deref", "-m", "pair-tree: detach", "HEAD", commit); err != nil {
		return err
	}
	_, err := run(ctx, r.Dir, "read-tree", "--end-of-options", commit)
	return err
}

// GitPath returns the absolute path of p inside the repository's Git
// folder, as `git rev-parse --git-path` resolves it: a .git file (a
// gitdir pointer) is followed, and in a linked worktree, shared files
// such as info/exclude are in the common folder.
func (r *Repo) GitPath(ctx context.Context, p string) (string, error) {
	out, err := run(ctx, r.Dir, "rev-parse", "--git-path", p)
	if err != nil {
		return "", err
	}
	gp := strings.TrimSuffix(string(out), "\n")
	if gp == "" {
		return "", fmt.Errorf("git rev-parse --git-path %s: no path", p)
	}
	if !filepath.IsAbs(gp) {
		gp = filepath.Join(r.Dir, gp)
	}
	return gp, nil
}

// CommonDir returns the absolute path of the repository's common Git
// folder (`git rev-parse --git-common-dir`): its .git folder, or for a
// linked worktree the main working tree's.
func (r *Repo) CommonDir(ctx context.Context) (string, error) {
	out, err := run(ctx, r.Dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	d := strings.TrimSuffix(string(out), "\n")
	if d == "" {
		return "", errors.New("git rev-parse --git-common-dir: no path")
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(r.Dir, d)
	}
	return d, nil
}

// Ignored returns the paths among paths (slash-separated, relative to the
// top level) that git ignores, as `git check-ignore` reports them: a
// tracked path is never ignored, and the type on disk decides whether a
// pattern that ends in a slash matches.
func (r *Repo) Ignored(ctx context.Context, paths []string) (map[string]bool, error) {
	ignored := map[string]bool{}
	if len(paths) == 0 {
		return ignored, nil
	}
	var in bytes.Buffer
	for _, p := range paths {
		if strings.ContainsRune(p, 0) || strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("bad path %q", p)
		}
		// check-ignore takes pathspecs, and doesn't support
		// --literal-pathspecs: after "./", a leading ":" is no longer
		// pathspec magic.
		in.WriteString("./" + p)
		in.WriteByte(0)
	}
	cmd := command(ctx, r.Dir, "check-ignore", "-z", "--stdin")
	cmd.Stdin = &in
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Exit code 1 means none of the paths is ignored.
		if exitCode(err) != 1 {
			return nil, &Error{Args: []string{"check-ignore", "-z", "--stdin"}, Stderr: stderr.String(), Err: err}
		}
	}
	for _, p := range splitZ(stdout.Bytes()) {
		ignored[strings.TrimPrefix(p, "./")] = true
	}
	return ignored, nil
}

// RemoteURLs returns where a remote fetches from and pushes to, as git
// reports them (`remote get-url --all` and `--push --all`: insteadOf and
// pushInsteadOf applied, push URLs falling back to the URLs), with local
// paths anchored and resolved as in Remotes.
func (r *Repo) RemoteURLs(ctx context.Context, name string) (urls, pushURLs []string, err error) {
	get := func(push bool) ([]string, error) {
		args := []string{"remote", "get-url", "--all"}
		if push {
			args = append(args, "--push")
		}
		out, err := run(ctx, r.Dir, append(args, "--", name)...)
		if err != nil {
			return nil, err
		}
		var vals []string
		for _, u := range strings.Split(string(out), "\n") {
			if u == "" {
				continue
			}
			if IsLocalPath(u) {
				u = resolveLocal(r.Dir, u)
			}
			vals = append(vals, u)
		}
		return vals, nil
	}
	if urls, err = get(false); err != nil {
		return nil, nil, err
	}
	if pushURLs, err = get(true); err != nil {
		return nil, nil, err
	}
	return urls, pushURLs, nil
}

// AddURL adds a URL to a remote.
func (r *Repo) AddURL(ctx context.Context, name, url string) error {
	_, err := run(ctx, r.Dir, "remote", "set-url", "--add", "--", name, url)
	return hideURL(err, url)
}

// AddPushURL adds a push URL to a remote.
func (r *Repo) AddPushURL(ctx context.Context, name, url string) error {
	_, err := run(ctx, r.Dir, "remote", "set-url", "--add", "--push", "--", name, url)
	return hideURL(err, url)
}

// SetUnborn points HEAD at branch, which must not exist yet, and empties
// the index, without touching the files in the working tree: the state of
// a repository before its first commit.
func (r *Repo) SetUnborn(ctx context.Context, branch string) error {
	ref := "refs/heads/" + branch
	if _, err := run(ctx, r.Dir, "check-ref-format", ref); err != nil {
		return err
	}
	if _, err := run(ctx, r.Dir, "rev-parse", "--verify", "--quiet", ref); err == nil {
		return fmt.Errorf("branch %s already exists", branch)
	}
	if _, err := run(ctx, r.Dir, "symbolic-ref", "HEAD", ref); err != nil {
		return err
	}
	_, err := run(ctx, r.Dir, "read-tree", "--empty")
	return err
}

// hideURL replaces url in a failed git command's arguments and message,
// since a URL can hold credentials.
func hideURL(err error, url string) error {
	var gerr *Error
	if url == "" || !errors.As(err, &gerr) {
		return err
	}
	args := slices.Clone(gerr.Args)
	for i, a := range args {
		if a == url {
			args[i] = "<url>"
		}
	}
	return &Error{Args: args, Stderr: strings.ReplaceAll(gerr.Stderr, url, "<url>"), Err: gerr.Err}
}

// Config returns the value of a Git configuration key as the repository
// sees it (its own config, then the global and system ones), and whether
// it is set.
func (r *Repo) Config(ctx context.Context, key string) (string, bool, error) {
	out, err := run(ctx, r.Dir, "config", "--get", key)
	if err != nil {
		if exitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSuffix(string(out), "\n"), true, nil
}

// ConfigBool returns the value of key as Git reads a boolean (yes, on,
// 1, True, ...). ok is false if it isn't set or isn't a boolean.
func (r *Repo) ConfigBool(ctx context.Context, key string) (value, ok bool, err error) {
	out, err := run(ctx, r.Dir, "config", "--type=bool", "--get", key)
	if err != nil {
		if exitCode(err) == 1 || exitCode(err) == 128 {
			return false, false, nil
		}
		return false, false, err
	}
	return strings.TrimSpace(string(out)) == "true", true, nil
}

// UserConfig returns the value of key in the user's and the system's Git
// configuration, outside any repository. ok is false if it isn't set.
func UserConfig(ctx context.Context, key string) (value string, ok bool, err error) {
	out, err := run(ctx, string(filepath.Separator), "config", "--get", key)
	if err != nil {
		if exitCode(err) == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSuffix(string(out), "\n"), true, nil
}

// MergeFile merges the changes from base to ours and from base to theirs
// with `git merge-file`, and returns the result and the number of
// conflicting hunks, which the result marks with conflict markers
// labelled with labels (ours, base, theirs). It works on bytes, outside
// any repository, through temporary files. Binary contents are the
// caller's to refuse: git would.
func MergeFile(ctx context.Context, ours, base, theirs []byte, labels [3]string) (merged []byte, conflicts int, err error) {
	dir, err := os.MkdirTemp("", "pair-tree-merge-")
	if err != nil {
		return nil, 0, err
	}
	defer os.RemoveAll(dir)
	names := [3]string{"ours", "base", "theirs"}
	for i, data := range [][]byte{ours, base, theirs} {
		if err := os.WriteFile(filepath.Join(dir, names[i]), data, 0o600); err != nil {
			return nil, 0, err
		}
	}
	args := []string{"merge-file", "-p",
		"-L", labels[0], "-L", labels[1], "-L", labels[2],
		names[0], names[1], names[2]}
	out, err := run(ctx, dir, args...)
	if err == nil {
		return out, 0, nil
	}
	// The exit code is the number of conflicts (at most 127); a
	// negative one, an error, shows as 255.
	if code := exitCode(err); code > 0 && code < 128 {
		return out, code, nil
	}
	return nil, 0, err
}
