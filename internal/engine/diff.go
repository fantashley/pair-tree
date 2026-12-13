package engine

import (
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/store"
)

// DiffOptions say what DiffWorktree compares the worktree's head with.
type DiffOptions struct {
	// Since compares with the worktree's state after record Since.
	Since *int64
	// Merge previews merging the worktree Merge into this one: the head
	// compared with the merged result.
	Merge string
}

// Diff side kinds.
const (
	DiffCommit = "commit" // a commit's tree (the base commit)
	DiffEmpty  = "empty"  // nothing (a worktree with no base commit)
	DiffState  = "state"  // a recorded state
	DiffMerge  = "merge"  // the result of merging another worktree in
)

// DiffSide names one side of a diff.
type DiffSide struct {
	Kind   string    `json:"kind"`
	Commit string    `json:"commit,omitempty"`
	State  *StateRef `json:"state,omitempty"`
}

func (s DiffSide) String() string {
	switch s.Kind {
	case DiffCommit:
		return "commit " + shortCommit(s.Commit)
	case DiffState:
		return fmt.Sprintf("%s (seq %d)", s.State.Worktree, s.State.Seq)
	}
	return s.Kind
}

// File statuses in a diff.
const (
	DiffAdded       = "added"
	DiffDeleted     = "deleted"
	DiffModified    = "modified" // contents, mode or both
	DiffRenamed     = "renamed"  // the same contents at a new path (and maybe a new mode)
	DiffTypeChanged = "type-changed"
)

// FileDiff is one path's change. Old and New are the entries as a
// checkout shows them: a conflict's files in its disk form (Conflict
// names the conflict New belongs to). Hunks are the line diff of their
// contents (a symbolic link's target, for links), none if either is
// binary (Binary).
type FileDiff struct {
	Path     string          `json:"path"`
	From     string          `json:"from,omitempty"`
	Status   string          `json:"status"`
	Old      *Entry          `json:"old"`
	New      *Entry          `json:"new"`
	Binary   bool            `json:"binary,omitempty"`
	Hunks    []difftext.Hunk `json:"hunks,omitempty"`
	Conflict string          `json:"conflict,omitempty"`

	// typeHalves are a type change's deletion and addition, diffed.
	typeHalves *[2]FileDiff
}

// WorktreeDiff is a diff of a worktree from one state to another.
type WorktreeDiff struct {
	Worktree string     `json:"worktree"`
	From     DiffSide   `json:"from"`
	To       DiffSide   `json:"to"`
	Files    []FileDiff `json:"files"`
	// Conflicts are the unresolved conflicts of To.
	Conflicts []ConflictStatus `json:"conflicts,omitempty"`
	// Merge is the previewed merge: its source head, base and warnings.
	Merge    *WorktreeMerge `json:"merge,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
}

// DiffWorktree compares the worktree ref's head with its base commit's
// tree (nothing, if it has none), with its state after record
// opts.Since, or, with opts.Merge, with the result of merging that
// worktree's head into it: a preview of MergeWorktrees that reads the
// recorded states only (no sync) and writes nothing: the blobs it makes
// (a base commit's files, merged results) stay in memory. It holds the
// blob guard until its last read, so the result needs no blob to print. The merge
// preview refuses as the merge does while either side has a conflict,
// unless the head already holds that worktree's head (UpToDate).
func (e *Engine) DiffWorktree(ctx context.Context, ref string, opts DiffOptions) (*WorktreeDiff, error) {
	w, err := e.ownableWorktree(ref)
	if err != nil {
		return nil, err
	}
	if opts.Since != nil && opts.Merge != "" {
		return nil, fmt.Errorf("a diff compares with one state: give --since or --merge, not both")
	}
	guard, err := e.s.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer guard.Release()
	head, err := e.PeekHead(ref)
	if err != nil {
		return nil, err
	}
	d := &WorktreeDiff{Worktree: ref, Files: []FileDiff{}}
	headRef := StateRef{Worktree: ref, Seq: head.Seq}
	from, to := Manifest{}, head.Manifest
	d.From = DiffSide{Kind: DiffEmpty}
	d.To = DiffSide{Kind: DiffState, State: &headRef}
	blobs := e.s.NewMemoryBlobs()
	switch {
	case opts.Merge != "":
		src, err := e.ownableWorktree(opts.Merge)
		if err != nil {
			return nil, err
		}
		if src.ID == ref {
			return nil, fmt.Errorf("can't merge worktree %s into itself", ref)
		}
		if err := checkSamePolicy(src, w); err != nil {
			return nil, err
		}
		sh, err := e.PeekHead(src.ID)
		if err != nil {
			return nil, err
		}
		from = head.Manifest
		if to, err = e.mergeDiff(ctx, d, blobs, headRef, head.Manifest, StateRef{Worktree: src.ID, Seq: sh.Seq}, sh.Manifest, mergeLimits{}); err != nil {
			return nil, err
		}
	case opts.Since != nil:
		st, err := e.StateAt(ref, *opts.Since)
		if err != nil {
			return nil, err
		}
		from = st.Manifest
		d.From = DiffSide{Kind: DiffState, State: &StateRef{Worktree: ref, Seq: st.Seq}}
	case w.BaseCommit != "":
		repo, err := e.repoWith(ctx, []string{w.BaseCommit}, w)
		if err != nil {
			return nil, err
		}
		if repo == nil {
			return nil, fmt.Errorf("no repository of project %s holds worktree %s's base commit %s", w.Project, ref, shortCommit(w.BaseCommit))
		}
		if from, err = recordCommit(ctx, repo, w.BaseCommit, w.Gitlinks, blobs, &Created{}); err != nil {
			return nil, err
		}
		d.From = DiffSide{Kind: DiffCommit, Commit: w.BaseCommit}
	}
	d.Conflicts = conflictStatuses(to)
	if d.Files, err = diffFiles(ctx, from, to, blobs); err != nil {
		return nil, err
	}
	return d, nil
}

// diffFiles lists the changes from the manifest a to b, as a checkout
// shows them, with their line diffs (for a type change, which WriteText
// shows as a deletion and an addition, those two's), reading contents
// through blobs.
func diffFiles(ctx context.Context, a, b Manifest, blobs *store.BlobBatch) ([]FileDiff, error) {
	out, err := changedFiles(ctx, a, b)
	if err != nil {
		return nil, err
	}
	if err := diffHunks(out, blobs); err != nil {
		return nil, err
	}
	return out, nil
}

// changedFiles lists the changes from the manifest a to b, as a
// checkout shows them, by their entries alone: no contents are read,
// and no line diff is made (diffHunks). It stops with the context's
// error.
func changedFiles(ctx context.Context, a, b Manifest) ([]FileDiff, error) {
	av, _ := diskFiles(a)
	bv, owned := diskFiles(b)
	var added, deleted []string
	out := []FileDiff{}
	for i, p := range manifestPaths(av, bv) {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		before, after := entryAt(av, p), entryAt(bv, p)
		if before.Equal(after) {
			continue
		}
		switch {
		case before == nil:
			added = append(added, p)
			continue
		case after == nil:
			deleted = append(deleted, p)
			continue
		}
		fd := FileDiff{Path: p, Status: DiffModified, Old: before, New: after}
		if before.Type != after.Type {
			fd.Status = DiffTypeChanged
		}
		out = append(out, fd)
	}
	// Renames: a deleted and an added path with the same contents and
	// type, the same name preferred.
	// Each added path takes the first deleted one, in path order, that
	// has its contents and its name and isn't taken, else the first
	// with its contents: found through two queues per contents (all,
	// and by name), each read once, so the pairing takes time in
	// proportion to the paths.
	type key struct{ typ, hash, base string }
	gone := map[key][]string{}
	for _, p := range deleted {
		k := key{typ: av[p].Type, hash: av[p].Hash + av[p].OID}
		gone[k] = append(gone[k], p)
		k.base = path.Base(p)
		gone[k] = append(gone[k], p)
	}
	used := map[string]bool{}
	// first takes the first path of a queue that isn't used yet.
	first := func(k key) string {
		q := gone[k]
		for len(q) > 0 && used[q[0]] {
			q = q[1:]
		}
		gone[k] = q
		if len(q) == 0 {
			return ""
		}
		return q[0]
	}
	for i, p := range added {
		if i%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		after := entryAt(bv, p)
		fd := FileDiff{Path: p, Status: DiffAdded, New: after}
		k := key{typ: after.Type, hash: after.Hash + after.OID}
		pick := first(key{k.typ, k.hash, path.Base(p)})
		if pick == "" {
			pick = first(k)
		}
		if pick != "" {
			used[pick] = true
			fd.Status, fd.From, fd.Old = DiffRenamed, pick, entryAt(av, pick)
		}
		out = append(out, fd)
	}
	for _, p := range deleted {
		if !used[p] {
			out = append(out, FileDiff{Path: p, Status: DiffDeleted, Old: entryAt(av, p)})
		}
	}
	slices.SortFunc(out, func(x, y FileDiff) int { return strings.Compare(x.Path, y.Path) })
	for i := range out {
		if de, ok := owned[out[i].Path]; ok {
			out[i].Conflict = de.Conflict
		}
	}
	return out, nil
}

// diffHunks gives each of the changes its line diff, reading contents
// through blobs.
func diffHunks(out []FileDiff, blobs *store.BlobBatch) error {
	for i := range out {
		fd := &out[i]
		switch fd.Status {
		case DiffRenamed:
			continue
		case DiffTypeChanged:
			// A deletion and an addition, as WriteText shows it.
			del, err := diffOne(fd.Old, nil, blobs)
			if err != nil {
				return err
			}
			add, err := diffOne(nil, fd.New, blobs)
			if err != nil {
				return err
			}
			fd.typeHalves = &[2]FileDiff{
				{Path: fd.Path, Status: DiffDeleted, Old: fd.Old, Hunks: del.Hunks, Binary: del.Binary},
				{Path: fd.Path, Status: DiffAdded, New: fd.New, Hunks: add.Hunks, Binary: add.Binary},
			}
			continue
		}
		one, err := diffOne(fd.Old, fd.New, blobs)
		if err != nil {
			return err
		}
		fd.Binary, fd.Hunks = one.Binary, one.Hunks
	}
	return nil
}

// entryMode is an entry's mode as Git writes it.
func entryMode(ent *Entry) string {
	switch ent.Type {
	case TypeSymlink:
		return "120000"
	case TypeGitlink:
		return "160000"
	}
	return ent.Mode
}

// WriteText writes the diff as a unified diff, the way `git diff` does,
// after a summary: what it compares and, for a merge preview, its base,
// and the conflicts. The summary lines come before the first "diff
// --git" line, where patch tools ignore them. It reads no blob.
func (d *WorktreeDiff) WriteText(w io.Writer) error {
	var b strings.Builder
	if m := d.Merge; m != nil {
		fmt.Fprintf(&b, "merge of %s (seq %d) into %s", m.Src.Worktree, m.Src.Seq, d.From)
		if m.UpToDate {
			b.WriteString(": already merged\n")
		} else {
			fmt.Fprintf(&b, ", base %s\n", m.Base)
		}
	}
	for _, c := range d.Conflicts {
		fmt.Fprintf(&b, "conflict (%s): %s", c.Kind, quotePath(c.Path))
		if c.Theirs != "" {
			fmt.Fprintf(&b, " (the other side at %s)", quotePath(c.Theirs))
		}
		b.WriteString("\n")
	}
	for _, fd := range d.Files {
		if fd.Status != DiffTypeChanged {
			writeFileDiff(&b, fd)
			continue
		}
		// A type change is a deletion and an addition.
		if fd.typeHalves == nil {
			return fmt.Errorf("%s: a type change without its diff", fd.Path)
		}
		writeFileDiff(&b, fd.typeHalves[0])
		writeFileDiff(&b, fd.typeHalves[1])
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func writeFileDiff(b *strings.Builder, fd FileDiff) {
	from := fd.Path
	if fd.From != "" {
		from = fd.From
	}
	a, bb := quotePath("a/"+from), quotePath("b/"+fd.Path)
	fmt.Fprintf(b, "diff --git %s %s\n", a, bb)
	switch fd.Status {
	case DiffAdded:
		fmt.Fprintf(b, "new file mode %s\n", entryMode(fd.New))
		a = "/dev/null"
	case DiffDeleted:
		fmt.Fprintf(b, "deleted file mode %s\n", entryMode(fd.Old))
		bb = "/dev/null"
	default:
		if om, nm := entryMode(fd.Old), entryMode(fd.New); om != nm {
			fmt.Fprintf(b, "old mode %s\nnew mode %s\n", om, nm)
		}
		if fd.Status == DiffRenamed {
			fmt.Fprintf(b, "similarity index 100%%\nrename from %s\nrename to %s\n", quotePath(from), quotePath(fd.Path))
		}
	}
	switch {
	case fd.Binary:
		fmt.Fprintf(b, "Binary files %s and %s differ\n", a, bb)
	case len(fd.Hunks) > 0:
		fmt.Fprintf(b, "--- %s\n+++ %s\n", fileHeaderName(a), fileHeaderName(bb))
		difftext.WriteHunks(b, fd.Hunks)
	}
}

// fileHeaderName returns a name for a "---" or "+++" line: followed by
// a tab if it holds a space, as Git writes it, so the name's end is
// clear.
func fileHeaderName(name string) string {
	if strings.Contains(name, " ") {
		return name + "\t"
	}
	return name
}

// diffOne returns the line diff of two entries' contents.
func diffOne(old, new *Entry, blobs *store.BlobBatch) (*FileDiff, error) {
	var a, b []byte
	var err error
	read := func(ent *Entry) ([]byte, error) {
		if ent.Type == TypeGitlink {
			// A submodule's commit, as Git shows it.
			return []byte("Subproject commit " + ent.OID + "\n"), nil
		}
		return blobs.Get(ent.Hash)
	}
	if old != nil {
		if a, err = read(old); err != nil {
			return nil, err
		}
	}
	if new != nil {
		if b, err = read(new); err != nil {
			return nil, err
		}
	}
	fd := &FileDiff{}
	if difftext.IsBinary(a) || difftext.IsBinary(b) {
		fd.Binary = string(a) != string(b)
		return fd, nil
	}
	fd.Hunks = difftext.Hunks(a, b, difftext.Context)
	return fd, nil
}

// quotePath quotes a path as Git does when it holds a control
// character, a double quote, a backslash or a byte outside ASCII.
func quotePath(p string) string {
	needs := false
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == '"' || c == '\\' || c >= 0x7f {
			needs = true
			break
		}
	}
	if !needs {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\v':
			b.WriteString(`\v`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			if c < 0x20 || c >= 0x7f {
				fmt.Fprintf(&b, `\%03o`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
