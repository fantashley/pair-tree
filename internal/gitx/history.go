package gitx

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// runInput runs git in dir with stdin as its standard input and returns
// its standard output.
func runInput(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	return runCmd(ctx, cmd, args)
}

// isOID reports whether s looks like a full object name: 40 (SHA-1) or 64
// (SHA-256) lowercase hex digits.
func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// isZeroOID reports whether s is the all-zero object name git uses for
// "no object" (a line not committed yet, say).
func isZeroOID(s string) bool { return strings.Trim(s, "0") == "" }

// HasCommits reports, for each of oids, whether the repository holds it
// as a commit, with one `git cat-file --batch-check`. Names that aren't
// full object names are reported as missing.
func (r *Repo) HasCommits(ctx context.Context, oids []string) (map[string]bool, error) {
	out := map[string]bool{}
	var in bytes.Buffer
	var asked []string
	for _, o := range oids {
		if isOID(o) && !slices.Contains(asked, o) {
			asked = append(asked, o)
			in.WriteString(o + "\n")
		}
	}
	if len(asked) == 0 {
		return out, nil
	}
	res, err := runInput(ctx, r.Dir, in.Bytes(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(res), "\n"), "\n")
	if len(lines) != len(asked) {
		return nil, fmt.Errorf("git cat-file --batch-check: %d answers for %d names", len(lines), len(asked))
	}
	for i, l := range lines {
		f := strings.Fields(l)
		out[asked[i]] = len(f) == 2 && f[0] == asked[i] && f[1] == "commit"
	}
	return out, nil
}

// Commit is a commit and its parents, first parent first.
type Commit struct {
	ID      string
	Parents []string
}

// RevList lists the commits reachable from tip but from none of exclude,
// oldest first (parents before children), stopping after max commits:
// more reports that the walk stopped there, and the list then holds the
// max newest ones. Every name in exclude must be a commit the repository
// holds (see HasCommits).
func (r *Repo) RevList(ctx context.Context, tip string, exclude []string, max int) (commits []Commit, more bool, err error) {
	var in bytes.Buffer
	in.WriteString(tip + "\n")
	for _, x := range exclude {
		if strings.ContainsAny(x, " \n") || strings.HasPrefix(x, "-") {
			return nil, false, fmt.Errorf("bad commit name %q", x)
		}
		in.WriteString("^" + x + "\n")
	}
	out, err := runInput(ctx, r.Dir, in.Bytes(), "rev-list", "--topo-order", "--parents",
		"--max-count="+strconv.Itoa(max+1), "--stdin")
	if err != nil {
		return nil, false, err
	}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		commits = append(commits, Commit{ID: f[0], Parents: f[1:]})
	}
	if len(commits) > max {
		commits, more = commits[:max], true
	}
	slices.Reverse(commits)
	return commits, more, nil
}

// TreeChange is a path a commit changed, as `git diff-tree --raw` shows
// it: the old and new modes and objects (all zeros when absent), and the
// status (A, D, M, T).
type TreeChange struct {
	OldMode, NewMode string
	OldOID, NewOID   string
	Status           string
	Path             string
}

// Absent reports whether the change's new side is absent (a deletion).
func (c TreeChange) Absent() bool { return isZeroOID(c.NewOID) }

// CommitChanges returns, for each commit, the paths it changed against
// its first parent (everything it holds, for a root commit), with one
// `git diff-tree --stdin`. Renames are shown as a deletion and an
// addition.
func (r *Repo) CommitChanges(ctx context.Context, commits []Commit) (map[string][]TreeChange, error) {
	out := map[string][]TreeChange{}
	if len(commits) == 0 {
		return out, nil
	}
	var in bytes.Buffer
	for _, c := range commits {
		in.WriteString(c.ID)
		if len(c.Parents) > 0 {
			in.WriteString(" " + c.Parents[0])
		}
		in.WriteString("\n")
	}
	res, err := runInput(ctx, r.Dir, in.Bytes(), "diff-tree", "--stdin", "-r", "-z", "--no-renames", "--root", "--always")
	if err != nil {
		return nil, err
	}
	// Each commit's section starts with its name and a NUL, then raw
	// entries: ":old new oldoid newoid status\0path\0".
	var cur string
	s := string(res)
	for len(s) > 0 {
		if s[0] == '\n' || s[0] == 0 {
			s = s[1:]
			continue
		}
		if s[0] != ':' {
			end := strings.IndexAny(s, "\n\x00")
			if end < 0 {
				end = len(s)
			}
			cur = s[:end]
			if !isOID(cur) {
				return nil, fmt.Errorf("git diff-tree: unexpected line %q", cur)
			}
			if _, ok := out[cur]; !ok {
				out[cur] = nil
			}
			s = s[end:]
			continue
		}
		meta, rest, ok := strings.Cut(s, "\x00")
		if !ok {
			return nil, fmt.Errorf("git diff-tree: unterminated entry %q", s)
		}
		path, rest, ok := strings.Cut(rest, "\x00")
		f := strings.Fields(meta[1:])
		if !ok || len(f) != 5 || cur == "" {
			return nil, fmt.Errorf("git diff-tree: unexpected entry %q", meta)
		}
		out[cur] = append(out[cur], TreeChange{OldMode: f[0], NewMode: f[1], OldOID: f[2], NewOID: f[3], Status: f[4], Path: path})
		s = rest
	}
	return out, nil
}

// FileAt returns the entry at path in commit's tree, or nil if it holds
// none (or holds a folder there).
func (r *Repo) FileAt(ctx context.Context, commit, path string) (*TreeEntry, error) {
	out, err := run(ctx, r.Dir, "--literal-pathspecs", "ls-tree", "-z", "--full-tree", "--end-of-options", commit, "--", path)
	if err != nil {
		return nil, err
	}
	for _, rec := range splitZ(out) {
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: unexpected line %q", rec)
		}
		if p == path && f[1] == "blob" {
			return &TreeEntry{Mode: f[0], Type: f[1], OID: f[2], Path: p}, nil
		}
	}
	return nil, nil
}

// PathAt returns the entry at path in commit's tree, whatever it is (a
// blob, a gitlink with type commit, or a tree), or nil if the tree
// holds nothing there.
func (r *Repo) PathAt(ctx context.Context, commit, path string) (*TreeEntry, error) {
	ents, err := r.lsTree(ctx, commit, path)
	if err != nil {
		return nil, err
	}
	for i := range ents {
		if ents[i].Path == path {
			return &ents[i], nil
		}
	}
	return nil, nil
}

// LsDir lists the entries of one folder of commit's tree (dir, "" for
// the top), folders included (type tree), without descending into
// them. A dir that isn't a folder there gives none.
func (r *Repo) LsDir(ctx context.Context, commit, dir string) ([]TreeEntry, error) {
	if dir == "" {
		return r.lsTree(ctx, commit, "")
	}
	ents, err := r.lsTree(ctx, commit, dir+"/")
	if err != nil {
		return nil, err
	}
	out := ents[:0]
	for _, ent := range ents {
		if strings.HasPrefix(ent.Path, dir+"/") {
			out = append(out, ent)
		}
	}
	return out, nil
}

// lsTree runs one `git ls-tree` of commit, not recursive, for a literal
// path ("" for the top folder).
func (r *Repo) lsTree(ctx context.Context, commit, path string) ([]TreeEntry, error) {
	args := []string{"--literal-pathspecs", "ls-tree", "-z", "--full-tree", "--end-of-options", commit}
	if path != "" {
		args = append(args, "--", path)
	}
	out, err := run(ctx, r.Dir, args...)
	if err != nil {
		return nil, err
	}
	var entries []TreeEntry
	for _, rec := range splitZ(out) {
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: unexpected line %q", rec)
		}
		entries = append(entries, TreeEntry{Mode: f[0], Type: f[1], OID: f[2], Path: p})
	}
	return entries, nil
}

// ObjectSizes returns the size in bytes of each of the objects oids
// (full object names) the repository holds, with one `git cat-file
// --batch-check`; a missing one is left out.
func (r *Repo) ObjectSizes(ctx context.Context, oids []string) (map[string]int64, error) {
	out := map[string]int64{}
	var in bytes.Buffer
	n := 0
	for _, o := range oids {
		if !isOID(o) {
			return nil, fmt.Errorf("bad object name %q", o)
		}
		in.WriteString(o + "\n")
		n++
	}
	if n == 0 {
		return out, nil
	}
	res, err := runInput(ctx, r.Dir, in.Bytes(), "cat-file", "--batch-check=%(objectname) %(objectsize)")
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(strings.TrimSuffix(string(res), "\n"), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 || f[1] == "missing" {
			continue
		}
		size, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git cat-file --batch-check: unexpected line %q", l)
		}
		out[f[0]] = size
	}
	return out, nil
}

// BlameLine is one line of `git blame`: the commit that introduced it
// ("" for a line not committed yet), its line number (from 1) and path
// in that commit, and the commit's author.
type BlameLine struct {
	Commit     string
	OrigLine   int
	Path       string
	Author     string
	AuthorTime time.Time
	CommitTime time.Time
	Summary    string
}

// Blame runs `git blame` on path at rev. With contents, it blames those
// contents instead of rev's file, starting from rev, as if they were a
// change on top of it (lines it can't find there are not committed).
func (r *Repo) Blame(ctx context.Context, rev, path string, contents []byte) ([]BlameLine, error) {
	// Raw bytes: a textconv driver would change the lines.
	// --porcelain, not --line-porcelain: a commit's author and subject
	// are printed once, not once for every line it wrote.
	args := []string{"blame", "--porcelain", "--no-textconv"}
	if isReadOnly(ctx) {
		// Clears blame.ignoreRevsFile and blame.ignoreRevs as configured.
		args = append(args, "--no-ignore-revs-file", "--no-ignore-rev")
	}
	if contents != nil {
		args = append(args, "--contents", "-")
	}
	args = append(args, rev, "--", path)
	var out []byte
	var err error
	if contents != nil {
		out, err = runInput(ctx, r.Dir, contents, args...)
	} else {
		out, err = run(ctx, r.Dir, args...)
	}
	if err != nil {
		return nil, err
	}
	return parseBlame(out)
}

// parseBlame reads `git blame --line-porcelain` output.
func parseBlame(out []byte) ([]BlameLine, error) {
	var lines []BlameLine
	var cur *BlameLine
	var curOID string
	// What the output said of each commit, the first time it named it.
	seen := map[string]BlameLine{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<30)
	for sc.Scan() {
		l := sc.Text()
		if cur == nil {
			f := strings.Fields(l)
			if len(f) < 3 || !isOID(f[0]) {
				return nil, fmt.Errorf("git blame: unexpected line %q", l)
			}
			n, err := strconv.Atoi(f[1])
			if err != nil {
				return nil, fmt.Errorf("git blame: unexpected line %q", l)
			}
			meta := seen[f[0]]
			cur = &meta
			cur.OrigLine = n
			cur.Commit = ""
			if !isZeroOID(f[0]) {
				cur.Commit = f[0]
			}
			curOID = f[0]
			continue
		}
		if strings.HasPrefix(l, "\t") {
			seen[curOID] = *cur
			lines = append(lines, *cur)
			cur = nil
			continue
		}
		key, val, _ := strings.Cut(l, " ")
		switch key {
		case "author":
			cur.Author = val
		case "author-time":
			if s, err := strconv.ParseInt(val, 10, 64); err == nil {
				cur.AuthorTime = time.Unix(s, 0).UTC()
			}
		case "committer-time":
			if s, err := strconv.ParseInt(val, 10, 64); err == nil {
				cur.CommitTime = time.Unix(s, 0).UTC()
			}
		case "summary":
			cur.Summary = val
		case "filename":
			cur.Path = val
			if strings.HasPrefix(val, `"`) {
				if u, err := strconv.Unquote(val); err == nil {
					cur.Path = u
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if cur != nil {
		return nil, fmt.Errorf("git blame: output ends inside a line's header")
	}
	return lines, nil
}

// CommitMeta is what CommitInfo says of a commit: its parents, first
// parent first, its committer time and its committer's email.
type CommitMeta struct {
	Parents    []string
	CommitTime time.Time
	Committer  string
}

// CommitInfo returns the parents and committer time of each of oids that
// the repository holds as a commit, with one `git log --no-walk`. Names
// it doesn't hold (see HasCommits) are left out.
func (r *Repo) CommitInfo(ctx context.Context, oids []string) (map[string]CommitMeta, error) {
	out := map[string]CommitMeta{}
	have, err := r.HasCommits(ctx, oids)
	if err != nil {
		return nil, err
	}
	var in bytes.Buffer
	for _, o := range oids {
		if have[o] {
			in.WriteString(o + "\n")
			delete(have, o)
		}
	}
	if in.Len() == 0 {
		return out, nil
	}
	res, err := runInput(ctx, r.Dir, in.Bytes(), "log", "--no-walk=unsorted", "--stdin", "--format=%H%x09%ct%x09%ce%x09%P")
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(strings.TrimRight(string(res), "\n"), "\n") {
		f := strings.SplitN(l, "\t", 4)
		if len(f) < 4 || !isOID(f[0]) {
			continue
		}
		s, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git log: unexpected line %q", l)
		}
		out[f[0]] = CommitMeta{Parents: strings.Fields(f[3]), CommitTime: time.Unix(s, 0).UTC(), Committer: f[2]}
	}
	return out, nil
}

// CommitterEmail returns the email Git would give a commit made here
// now (environment and configuration included).
func (r *Repo) CommitterEmail(ctx context.Context) (string, error) {
	out, err := run(ctx, r.Dir, "var", "GIT_COMMITTER_IDENT")
	if err != nil {
		return "", err
	}
	s := string(out)
	i, j := strings.IndexByte(s, '<'), strings.IndexByte(s, '>')
	if i < 0 || j < i {
		return "", fmt.Errorf("git var: unexpected identity %q", strings.TrimSpace(s))
	}
	return s[i+1 : j], nil
}

// RevListAll lists the commits reachable from any of tips but from none
// of exclude, with their parents, in no particular order, stopping after
// max commits (more reports that it stopped). Every name must be a
// commit the repository holds.
func (r *Repo) RevListAll(ctx context.Context, tips, exclude []string, max int) (commits []Commit, more bool, err error) {
	var in bytes.Buffer
	for _, t := range tips {
		if !isOID(t) {
			return nil, false, fmt.Errorf("bad commit name %q", t)
		}
		in.WriteString(t + "\n")
	}
	for _, x := range exclude {
		if !isOID(x) {
			return nil, false, fmt.Errorf("bad commit name %q", x)
		}
		in.WriteString("^" + x + "\n")
	}
	if len(tips) == 0 {
		return nil, false, nil
	}
	out, err := runInput(ctx, r.Dir, in.Bytes(), "rev-list", "--parents", "--max-count="+strconv.Itoa(max+1), "--stdin")
	if err != nil {
		return nil, false, err
	}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		commits = append(commits, Commit{ID: f[0], Parents: f[1:]})
	}
	if len(commits) > max {
		commits, more = commits[:max], true
	}
	return commits, more, nil
}

// MergeBases returns every best common ancestor of commits a and b
// (`git merge-base --all`); none if they share no history.
func (r *Repo) MergeBases(ctx context.Context, a, b string) ([]string, error) {
	out, err := run(ctx, r.Dir, "merge-base", "--all", "--end-of-options", a, b)
	if err != nil {
		if ctx.Err() == nil && exitCode(err) == 1 {
			return nil, nil
		}
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// TreeDiff returns the paths that differ between the trees of commits
// from and to, as CommitChanges gives a commit's.
func (r *Repo) TreeDiff(ctx context.Context, from, to string) ([]TreeChange, error) {
	if !isOID(from) || !isOID(to) {
		return nil, fmt.Errorf("bad commit names %q, %q", from, to)
	}
	res, err := run(ctx, r.Dir, "diff-tree", "-r", "-z", "--no-renames", from, to)
	if err != nil {
		return nil, err
	}
	var out []TreeChange
	s := string(res)
	for len(s) > 0 {
		if s[0] == '\n' || s[0] == 0 {
			s = s[1:]
			continue
		}
		meta, rest, ok := strings.Cut(s, "\x00")
		if !ok || meta == "" || meta[0] != ':' {
			return nil, fmt.Errorf("git diff-tree: unexpected entry %q", meta)
		}
		path, rest, ok := strings.Cut(rest, "\x00")
		f := strings.Fields(meta[1:])
		if !ok || len(f) != 5 {
			return nil, fmt.Errorf("git diff-tree: unexpected entry %q", meta)
		}
		out = append(out, TreeChange{OldMode: f[0], NewMode: f[1], OldOID: f[2], NewOID: f[3], Status: f[4], Path: path})
		s = rest
	}
	return out, nil
}

// CheckAttr returns the values of the attributes attrs for path, as
// `git check-attr` reports them: "set", "unset", "unspecified" or the
// value given. It reads attribute files and runs no filter.
func (r *Repo) CheckAttr(ctx context.Context, path string, attrs ...string) (map[string]string, error) {
	args := append([]string{"check-attr", "-z"}, attrs...)
	out, err := run(ctx, r.Dir, append(args, "--", path)...)
	if err != nil {
		return nil, err
	}
	f := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	vals := map[string]string{}
	for i := 0; i+2 < len(f); i += 3 {
		vals[f[i+1]] = f[i+2]
	}
	return vals, nil
}
