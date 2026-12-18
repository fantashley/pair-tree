// Package jjx is a thin wrapper over the jj command-line tool, for the
// few commands a managed checkout of a jj project needs (see
// docs/DESIGN.md, "jj checkouts"). Every command runs with --no-pager and
// --color=never, in the folder it names, without the variables that would
// point Git at another repository.
package jjx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/fantashley/pair-tree/internal/gitx"
)

// MinVersion is the oldest jj a managed checkout is set up with.
var MinVersion = Version{0, 38, 0}

// ErrNotFound is returned by Find when jj isn't on PATH.
var ErrNotFound = errors.New("jj is not on PATH")

// ErrTooOld is wrapped by Find's error for a jj older than MinVersion, or
// one whose version can't be read.
var ErrTooOld = errors.New("jj is too old")

// Version is a jj release's version.
type Version [3]int

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// Less reports whether v is older than w.
func (v Version) Less(w Version) bool {
	for i := range v {
		if v[i] != w[i] {
			return v[i] < w[i]
		}
	}
	return false
}

var versionRE = regexp.MustCompile(`^jj (\d+)\.(\d+)\.(\d+)`)

// ParseVersion reads the output of `jj --version` ("jj 0.47.1", maybe
// followed by a build suffix).
func ParseVersion(out string) (Version, bool) {
	m := versionRE.FindStringSubmatch(strings.TrimSpace(out))
	if m == nil {
		return Version{}, false
	}
	var v Version
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, false
		}
		v[i] = n
	}
	return v, true
}

// JJ is a jj binary new enough to use.
type JJ struct {
	Path    string
	Version Version
}

// Find looks jj up on PATH and checks its version.
func Find(ctx context.Context) (*JJ, error) {
	path, err := exec.LookPath("jj")
	if err != nil {
		return nil, ErrNotFound
	}
	j := &JJ{Path: path}
	out, err := j.run(ctx, "", "--version")
	if err != nil {
		return nil, err
	}
	v, ok := ParseVersion(string(out))
	if !ok {
		return nil, fmt.Errorf("%w: can't read its version from %q; jj %s or later is needed", ErrTooOld, strings.TrimSpace(string(out)), MinVersion)
	}
	if v.Less(MinVersion) {
		return nil, fmt.Errorf("%w: found %s, need %s or later", ErrTooOld, v, MinVersion)
	}
	j.Version = v
	return j, nil
}

// Error is a jj command that failed.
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
	return fmt.Sprintf("jj %s: %s", strings.Join(e.Args, " "), msg)
}

func (e *Error) Unwrap() error { return e.Err }

// run runs jj in dir (the process's folder when empty).
func (j *JJ) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	return j.runErr(ctx, dir, &stderr, args...)
}

// runErr is run, leaving jj's stderr in stderr.
func (j *JJ) runErr(ctx context.Context, dir string, stderr *bytes.Buffer, args ...string) ([]byte, error) {
	all := append([]string{"--no-pager", "--color=never"}, args...)
	cmd := exec.CommandContext(ctx, j.Path, all...)
	cmd.Dir = dir
	cmd.Env = gitx.Env()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return stdout.Bytes(), &Error{Args: args, Stderr: stderr.String(), Err: err}
	}
	return stdout.Bytes(), nil
}

// GitRoot returns the Git folder of the jj repository at dir, without
// snapshotting its working copy.
func (j *JJ) GitRoot(ctx context.Context, dir string) (string, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "git", "root")
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// ConfigGet returns the effective value of a config key in dir (every
// layer jj reads there; outside any repository, the user's own), without
// snapshotting a working copy. ok is false when the key isn't set.
func (j *JJ) ConfigGet(ctx context.Context, dir, key string) (value string, ok bool, err error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "config", "get", "--", key)
	if err != nil {
		var je *Error
		if errors.As(err, &je) && strings.Contains(je.Stderr, "Value not found") {
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSuffix(string(out), "\n"), true, nil
}

// ConfigListed reports whether jj lists a value for key in dir: one set
// in a config file or the environment, not by jj's built-in defaults.
func (j *JJ) ConfigListed(ctx context.Context, dir, key string) (bool, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "config", "list", "--", key)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// ConfigUnsetRepo removes a key from the repository config of the jj
// repository at dir.
func (j *JJ) ConfigUnsetRepo(ctx context.Context, dir, key string) error {
	_, err := j.run(ctx, dir, "--ignore-working-copy", "config", "unset", "--repo", "--", key)
	return err
}

// ErrRevsetWarning is returned by Resolves for a revset jj evaluates
// with a warning (an alias it can't resolve, which it replaces).
var ErrRevsetWarning = errors.New("jj warns about it")

// Resolves returns nil if revset evaluates in the jj repository at dir
// without an error or a warning that mentions about (an alias's name),
// else jj's error, or an error wrapping ErrRevsetWarning with those
// warnings. Other warnings (about the user's config, say) don't count.
func (j *JJ) Resolves(ctx context.Context, dir, revset, about string) error {
	var stderr bytes.Buffer
	if _, err := j.runErr(ctx, dir, &stderr, "--ignore-working-copy", "log", "--no-graph", "--limit", "1", "-T", "commit_id", "-r", revset); err != nil {
		return err
	}
	var bad []string
	for _, w := range Warnings(stderr.String()) {
		if strings.Contains(w, about) {
			bad = append(bad, w)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: %s", ErrRevsetWarning, strings.Join(bad, "; "))
	}
	return nil
}

// Root runs `jj root` in dir without snapshotting it, which makes jj
// note where the repository is now.
func (j *JJ) Root(ctx context.Context, dir string) error {
	_, err := j.run(ctx, dir, "--ignore-working-copy", "root")
	return err
}

// ConfigSetRepo sets a key to a string value in the repository config of
// the jj repository at dir.
func (j *JJ) ConfigSetRepo(ctx context.Context, dir, key, value string) error {
	_, err := j.run(ctx, dir, "--ignore-working-copy", "config", "set", "--repo", "--", key, TOMLString(value))
	return err
}

// Override is a config value given to one command with --config: a
// string, or with Raw a TOML value written as it is (false, 1).
type Override struct {
	Key   string
	Value string
	Raw   bool
}

// InitColocate runs `jj git init --colocate` in dir, an existing Git
// repository's top level, with config overrides for that command only.
// It returns the warnings jj printed.
func (j *JJ) InitColocate(ctx context.Context, dir string, overrides []Override) ([]string, error) {
	var args []string
	for _, o := range overrides {
		v := o.Value
		if !o.Raw {
			v = TOMLString(v)
		}
		args = append(args, "--config", o.Key+"="+v)
	}
	args = append(args, "git", "init", "--colocate")
	var stderr bytes.Buffer
	if _, err := j.runErr(ctx, dir, &stderr, args...); err != nil {
		return nil, err
	}
	return Warnings(stderr.String()), nil
}

// Warnings returns the warnings in jj's stderr output: each line that
// starts with "Warning: ", with the indented lines after it.
func Warnings(stderr string) []string {
	var out []string
	in := false
	for _, line := range strings.Split(stderr, "\n") {
		switch {
		case strings.HasPrefix(line, "Warning: "):
			out = append(out, strings.TrimSpace(strings.TrimPrefix(line, "Warning: ")))
			in = true
		case in && strings.HasPrefix(line, " ") && strings.TrimSpace(line) != "":
			sep := "; "
			if strings.HasSuffix(out[len(out)-1], ":") {
				sep = " "
			}
			out[len(out)-1] += sep + strings.TrimSpace(line)
		default:
			in = false
		}
	}
	return out
}

// TOMLString quotes s as a TOML basic string, which jj's config commands
// take as a value: JSON's string syntax, without HTML escaping, is one,
// once DEL, which JSON leaves alone and TOML forbids, is escaped too.
func TOMLString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes
	return strings.ReplaceAll(strings.TrimSuffix(b.String(), "\n"), "\x7f", `\u007f`)
}

// MinWorkspaceVersion is the oldest jj whose `workspace add --colocate`
// gives a new workspace a Git worktree, which Pairtree needs to adopt it
// (see docs/DESIGN.md, "Workspaces: a folder per agent session").
var MinWorkspaceVersion = Version{0, 46, 0}

// Commits resolves revset in the jj repository at dir to its commits'
// IDs. It snapshots dir's working copy first, as jj does by default, so
// @ and @- mean what they do for the person there.
func (j *JJ) Commits(ctx context.Context, dir, revset string) ([]string, error) {
	out, err := j.run(ctx, dir, "log", "--no-graph", "-T", `commit_id ++ "\n"`, "-r", revset)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// Empty reports whether the commit revset (one commit) changes nothing
// against its parents, without snapshotting a working copy.
func (j *JJ) Empty(ctx context.Context, dir, revset string) (bool, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "log", "--no-graph", "-T", `if(empty, "empty", "changed") ++ "\n"`, "-r", revset)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "empty", nil
}

// Workspace is a jj workspace: its name and root folder.
type Workspace struct {
	Name string
	Root string
}

// Workspaces lists the workspaces of the jj repository at dir, without
// snapshotting a working copy.
func (j *JJ) Workspaces(ctx context.Context, dir string) ([]Workspace, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "workspace", "list", "-T", `name ++ "\t" ++ root ++ "\n"`)
	if err != nil {
		return nil, err
	}
	var list []Workspace
	for _, line := range strings.Split(string(out), "\n") {
		name, root, ok := strings.Cut(line, "\t")
		if ok {
			list = append(list, Workspace{Name: name, Root: root})
		}
	}
	return list, nil
}

// AddWorkspace runs `jj workspace add --colocate --name name -r commit
// target` in dir, a workspace of the repository. jj snapshots dir's
// working copy first. It returns jj's warnings.
func (j *JJ) AddWorkspace(ctx context.Context, dir, name, commit, target string) ([]string, error) {
	var stderr bytes.Buffer
	if _, err := j.runErr(ctx, dir, &stderr, "workspace", "add", "--colocate", "--name", name, "-r", commit, "--", target); err != nil {
		return nil, err
	}
	return Warnings(stderr.String()), nil
}

// ForgetWorkspace runs `jj workspace forget name` in dir without
// snapshotting dir's working copy; jj removes the workspace's Git
// worktree too.
func (j *JJ) ForgetWorkspace(ctx context.Context, dir, name string) error {
	_, err := j.run(ctx, dir, "--ignore-working-copy", "workspace", "forget", "--", name)
	return err
}

// Keeps reports whether jj's history keeps commit: it is an ancestor of
// one of the repository's visible heads. It snapshots no working copy.
func (j *JJ) Keeps(ctx context.Context, dir, commit string) (bool, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "log", "--no-graph", "-T", `commit_id ++ "\n"`,
		"-r", "present("+commit+") & ::visible_heads()")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// CommitOrigin is the operation that created a commit, as jj's
// evolution log names it: the workspace it ran in and its description.
type CommitOrigin struct {
	Workspace   string
	Description string
}

// CommitOrigins returns, for each commit of every change in revset's
// evolution, the operation that created it, without snapshotting a
// working copy.
func (j *JJ) CommitOrigins(ctx context.Context, dir, revset string) (map[string]CommitOrigin, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "evolog", "--no-graph", "-r", revset, "-T",
		`if(operation, commit.commit_id() ++ "\t" ++ json(operation.workspace_name()) ++ "\t" ++ json(operation.description()) ++ "\n")`)
	if err != nil {
		return nil, err
	}
	m := map[string]CommitOrigin{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("jj evolog: unexpected line %q", line)
		}
		var o CommitOrigin
		if err := json.Unmarshal([]byte(f[1]), &o.Workspace); err != nil {
			return nil, fmt.Errorf("jj evolog: %q: %w", line, err)
		}
		if err := json.Unmarshal([]byte(f[2]), &o.Description); err != nil {
			return nil, fmt.Errorf("jj evolog: %q: %w", line, err)
		}
		if _, ok := m[f[0]]; !ok {
			m[f[0]] = o
		}
	}
	return m, nil
}

// Op is an operation of jj's operation log.
type Op struct {
	ID          string
	Parents     []string
	Description string
}

// OpLog returns up to n of the newest operations of the repository at
// dir, newest first, without snapshotting its working copy.
func (j *JJ) OpLog(ctx context.Context, dir string, n int) ([]Op, error) {
	out, err := j.run(ctx, dir, "--ignore-working-copy", "op", "log", "--no-graph", "-n", strconv.Itoa(n), "-T",
		`id ++ "\t" ++ parents.map(|p| p.id()).join(",") ++ "\t" ++ json(description) ++ "\n"`)
	if err != nil {
		return nil, err
	}
	var ops []Op
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("jj op log: unexpected line %q", line)
		}
		op := Op{ID: f[0]}
		if f[1] != "" {
			op.Parents = strings.Split(f[1], ",")
		}
		if err := json.Unmarshal([]byte(f[2]), &op.Description); err != nil {
			return nil, fmt.Errorf("jj op log: %q: %w", line, err)
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// RemoteBookmarksAt returns the remote bookmarks of the repository at dir
// as they were at operation op, as "NAME@REMOTE" → the commit each points
// at ("" for a conflicted one). jj's own "git" remote is left out.
func (j *JJ) RemoteBookmarksAt(ctx context.Context, dir, op string) (map[string]string, error) {
	out, err := j.run(ctx, dir, "--at-op", op, "--ignore-working-copy", "bookmark", "list", "--all-remotes", "-T",
		`if(remote, json(name) ++ "\t" ++ json(remote) ++ "\t" ++ if(normal_target, normal_target.commit_id(), "") ++ "\n")`)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("jj bookmark list: unexpected line %q", line)
		}
		var name, remote string
		if err := json.Unmarshal([]byte(f[0]), &name); err != nil {
			return nil, fmt.Errorf("jj bookmark list: %q: %w", line, err)
		}
		if err := json.Unmarshal([]byte(f[1]), &remote); err != nil {
			return nil, fmt.Errorf("jj bookmark list: %q: %w", line, err)
		}
		if remote == "git" {
			continue
		}
		m[name+"@"+remote] = f[2]
	}
	return m, nil
}
