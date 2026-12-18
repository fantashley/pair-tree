package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/fantashley/pair-tree/internal/store"
)

// conflictPaths returns the paths of m's conflict entries, sorted.
func conflictPaths(m Manifest) []string {
	var out []string
	for p, ent := range m {
		if ent.Type == TypeConflict {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// ConflictStatus is an unresolved conflict in a worktree.
type ConflictStatus struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	// Theirs is where a checkout keeps the other side, relative to its
	// folder; "" for a text conflict, or a side that is absent.
	Theirs string `json:"theirs,omitempty"`
	// Commits are a conflict's gitlink sides' commits, since a gitlink
	// side is never written; nil if it has none.
	Commits *GitlinkSides `json:"commits,omitempty"`
}

// GitlinkSides are the commits of a conflict's gitlink sides ("" for a
// side that is absent or not a gitlink).
type GitlinkSides struct {
	Base   string `json:"base,omitempty"`
	Ours   string `json:"ours,omitempty"`
	Theirs string `json:"theirs,omitempty"`
}

// conflictStatuses lists m's conflicts.
func conflictStatuses(m Manifest) []ConflictStatus {
	var out []ConflictStatus
	for _, p := range conflictPaths(m) {
		c := m[p]
		cs := ConflictStatus{Path: p, Kind: c.Kind}
		// Theirs is shown only where its disk form writes something: a
		// gitlink, or a tree of nothing but gitlinks, writes nothing.
		if c.Kind != ConflictText && len(DiskForm(p, c).Theirs) > 0 {
			cs.Theirs = TheirsPath(p)
		}
		oid := func(ent *Entry) string {
			if ent != nil && ent.Type == TypeGitlink {
				return ent.OID
			}
			return ""
		}
		if sides := (GitlinkSides{oid(c.Base), oid(c.Ours), oid(c.Theirs)}); sides != (GitlinkSides{}) {
			cs.Commits = &sides
		}
		out = append(out, cs)
	}
	return out
}

// writeConflicts rewrites the checkout's .pairtree/conflicts/ folder from
// the manifest m: the theirs side of each of its conflicts (see
// DiskForm), and nothing else. The folder is generated: nothing in it is
// recorded, and it isn't fsynced, since the next sync rewrites it.
func (e *Engine) writeConflicts(top string, m Manifest) error {
	theirs := conflictTheirs(m)
	t, err := openDirTree(top)
	if err != nil {
		return err
	}
	defer t.close()
	held, _, err := t.readPath(PairtreeDir)
	if err != nil {
		return err
	}
	switch {
	case held == heldAbsent && len(theirs) == 0:
		return nil
	case held != heldAbsent && held != heldFolder:
		if len(theirs) == 0 {
			return nil
		}
		return fmt.Errorf("%s in %s is a %s, not a folder: Pairtree keeps the other side of conflicts in %s", PairtreeDir, top, describeHeld(held), ConflictsDir)
	}
	// Every sync looks, so a rewrite that was interrupted or failed is
	// repaired by the next, but rewrites only what differs.
	if ok, err := conflictsWritten(top, theirs); err != nil || ok {
		return err
	}
	if err := t.removeAll(ConflictsDir); err != nil {
		return err
	}
	for _, q := range slices.Sorted(maps.Keys(theirs)) {
		ent := theirs[q]
		data, err := e.s.GetBlob(ent.Hash)
		if err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
		t.reset()
		d, name := splitPath(q)
		fd, err := t.dir(d, true)
		if err != nil {
			return fmt.Errorf("writing %s: %w", q, err)
		}
		if err := createAt(fd, name, ent, data); err != nil {
			return fmt.Errorf("writing %s: %w", q, err)
		}
	}
	return nil
}

// createAt creates the file or symbolic link ent, with contents data, at
// name in the folder fd. It never follows a link or replaces anything.
func createAt(fd int, name string, ent Entry, data []byte) error {
	switch ent.Type {
	case TypeSymlink:
		return unix.Symlinkat(string(data), fd, name)
	case TypeFile:
		perm := uint32(0o666)
		if ent.Mode == ModeExecutable {
			perm = 0o777
		}
		ffd, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(ffd), name)
		err = writeAndSync(f, data, ent.Mode == ModeExecutable)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	}
	return fmt.Errorf("can't write a %s entry", ent.Type)
}

// Resolve resolves conflicts in the checkout at dir (or the nearest
// folder above it that is one): for each conflicted path, it records the
// side resolve names (ResolveOurs, ResolveTheirs, or ResolveDisk, the
// path as it is on disk: a file, a subtree, or nothing), with origin
// resolve, in a sync that records the checkout's other changes too. See
// SyncOptions.Resolve.
func (e *Engine) Resolve(ctx context.Context, dir string, resolve map[string]string, opts SyncOptions) (*SyncResult, error) {
	if len(resolve) == 0 {
		return nil, errors.New("no path to resolve")
	}
	opts.Resolve = resolve
	opts.IfChanged = false
	return e.Sync(ctx, dir, opts)
}

// conflictsWritten reports whether the checkout's conflicts folder holds
// exactly the entries in want (paths relative to the checkout), and no
// other file or folder.
func conflictsWritten(top string, want Manifest) (bool, error) {
	w, err := newWalker(top)
	if err != nil {
		return false, err
	}
	defer w.close()
	held, err := lstatNoFollow(w, ConflictsDir)
	if err != nil {
		return false, err
	}
	switch {
	case held == heldAbsent:
		return len(want) == 0, nil
	case held != heldFolder:
		return false, nil
	}
	files, dirs, special, err := listBelow(w, ConflictsDir)
	if err != nil || len(special) > 0 || len(files) != len(want) {
		return false, err
	}
	needed := map[string]bool{}
	for p := range want {
		for a := parentPath(p); a != ConflictsDir && a != ""; a = parentPath(a) {
			needed[a] = true
		}
	}
	if len(dirs) != len(needed) {
		return false, nil
	}
	for _, d := range dirs {
		if !needed[d] {
			return false, nil
		}
	}
	for _, f := range files {
		ent, ok := want[f]
		if !ok {
			return false, nil
		}
		got, data, _, err := w.read(f)
		if err != nil || got == nil {
			return false, err
		}
		got.Hash = store.HashBytes(data)
		if !got.Equal(&ent) {
			return false, nil
		}
	}
	return true, nil
}

// conflictTheirs returns the other sides of m's conflicts, at their
// places in the conflicts folder.
func conflictTheirs(m Manifest) Manifest {
	theirs := Manifest{}
	for p, ent := range m {
		if ent.Type == TypeConflict {
			maps.Copy(theirs, DiskForm(p, ent).Theirs)
		}
	}
	return theirs
}
