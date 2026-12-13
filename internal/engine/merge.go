package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// The merge policy: see docs/DESIGN.md, "Merge policy". Checkout sync
// uses it with base = the last-synced state, ours = the disk and theirs =
// the worktree's head; a worktree merge with base = the merge base, ours
// = the target and theirs = the source.

// binarySniff is how much of a file the binary check looks at.
const binarySniff = 8000

// IsBinary reports whether data is binary: its first 8000 bytes hold a
// NUL.
func IsBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), binarySniff)], 0) >= 0
}

// HasConflictMarkers reports whether data still holds a line that starts
// with a conflict marker that opens or closes a conflict ("<<<<<<<" or
// ">>>>>>>", followed by a space or the end of the line). A separator
// line ("=======") alone doesn't count: Markdown underlines a heading
// with one.
func HasConflictMarkers(data []byte) bool {
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		for _, m := range []string{"<<<<<<<", ">>>>>>>"} {
			if bytes.HasPrefix(line, []byte(m)) && (len(line) == len(m) || line[len(m)] == ' ') {
				return true
			}
		}
	}
	return false
}

// MergeLabels name the sides in a text conflict's markers.
type MergeLabels struct {
	Ours, Base, Theirs string
}

// Merger merges entries and manifests by the merge policy. Merged files
// it makes are stored through Blobs (directly in the store if nil); the
// sides' blobs must be in the store.
type Merger struct {
	e      *Engine
	Blobs  *store.BlobBatch
	Labels MergeLabels
	// limits bound what a preview for a bounded reader reads; merges
	// counts the paths merged by their contents.
	limits mergeLimits
	merges int
}

// NewMerger returns a Merger that stores what it makes through blobs, and
// reads through them too. With nil blobs it stores nothing: what it makes
// stays in memory (a memory batch, see store.NewMemoryBlobs).
func (e *Engine) NewMerger(blobs *store.BlobBatch, labels MergeLabels) *Merger {
	if blobs == nil {
		blobs = e.s.NewMemoryBlobs()
	}
	return &Merger{e: e, Blobs: blobs, Labels: labels}
}

// ErrNestedConflict is wrapped by the error a merge returns when a side
// it must merge, or fold into a type conflict, holds a conflict entry:
// a conflict can't hold another.
var ErrNestedConflict = errors.New("holds an unresolved conflict")

// MergeEntry merges one path's entries by the merge policy: base, ours
// and theirs (nil is absent; none may be a conflict) give the result,
// which is nil (absent), an entry, or a conflict entry. Content and mode
// merge separately: a mode both sides changed differently keeps ours,
// with a warning.
func (m *Merger) MergeEntry(ctx context.Context, p string, base, ours, theirs *Entry) (*Entry, []string, error) {
	for _, side := range []*Entry{base, ours, theirs} {
		if side != nil && side.Type == TypeConflict {
			return nil, nil, fmt.Errorf("merging %s: a side %w", p, ErrNestedConflict)
		}
	}
	switch {
	case ours.Equal(theirs), base.Equal(theirs):
		return ours, nil, nil
	case base.Equal(ours):
		return theirs, nil, nil
	}
	conflict := func(kind string) *Entry {
		return &Entry{Type: TypeConflict, Kind: kind, Base: base, Ours: ours, Theirs: theirs}
	}
	switch {
	case ours == nil || theirs == nil:
		return conflict(ConflictModifyDelete), nil, nil
	case ours.Type != theirs.Type:
		return conflict(ConflictType), nil, nil
	case ours.Type == TypeSymlink:
		return conflict(ConflictSymlink), nil, nil
	case ours.Type == TypeGitlink:
		// Two different commits always conflict, even if one contains
		// the other: see docs/DESIGN.md, "Submodules".
		return conflict(ConflictGitlink), nil, nil
	case ours.Type != TypeFile:
		return nil, nil, fmt.Errorf("merging %s: can't merge %s entries", p, ours.Type)
	}
	var warnings []string
	mode, diverged := mergeMode(base, ours, theirs)
	if diverged {
		warnings = append(warnings, fmt.Sprintf("%s: both sides set its mode, differently (%s and %s); kept %s", p, ours.Mode, theirs.Mode, ours.Mode))
	}
	var baseFile *Entry
	if base != nil && base.Type == TypeFile {
		baseFile = base
	}
	switch {
	case ours.Hash == theirs.Hash, baseFile != nil && baseFile.Hash == theirs.Hash:
		ent := File(mode, ours.Hash)
		return &ent, warnings, nil
	case baseFile != nil && baseFile.Hash == ours.Hash:
		ent := File(mode, theirs.Hash)
		return &ent, warnings, nil
	}
	// Both changed the contents: a text merge, unless one is binary.
	if m.merges++; m.limits.maxMerges > 0 && m.merges > m.limits.maxMerges {
		return nil, nil, fmt.Errorf("%w: both sides changed over %d files", ErrTooLarge, m.limits.maxMerges)
	}
	var baseData []byte
	if baseFile != nil {
		var err error
		if baseData, err = m.e.blobWithin(m.Blobs, baseFile.Hash, m.limits.maxBytes); err != nil {
			return nil, nil, fmt.Errorf("merging %s: %w", p, err)
		}
	}
	oursData, err := m.e.blobWithin(m.Blobs, ours.Hash, m.limits.maxBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("merging %s: %w", p, err)
	}
	theirsData, err := m.e.blobWithin(m.Blobs, theirs.Hash, m.limits.maxBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("merging %s: %w", p, err)
	}
	if IsBinary(baseData) || IsBinary(oursData) || IsBinary(theirsData) {
		return conflict(ConflictBinary), warnings, nil
	}
	merged, n, err := gitx.MergeFile(ctx, oursData, baseData, theirsData,
		[3]string{m.label(m.Labels.Ours, "ours", p), m.label(m.Labels.Base, "base", p), m.label(m.Labels.Theirs, "theirs", p)})
	if err != nil {
		return nil, nil, fmt.Errorf("merging %s: %w", p, err)
	}
	hash, err := m.Blobs.Put(merged)
	if err != nil {
		return nil, nil, err
	}
	if n == 0 {
		ent := File(mode, hash)
		return &ent, warnings, nil
	}
	c := conflict(ConflictText)
	c.Merged = hash
	return c, warnings, nil
}

func (m *Merger) label(l, side, p string) string {
	if l == "" {
		l = side
	}
	return l + ":" + p
}

// mergeMode merges a file's mode: the side that changed it, or ours, with
// diverged set, if both did, differently.
func mergeMode(base, ours, theirs *Entry) (mode string, diverged bool) {
	switch {
	case ours.Mode == theirs.Mode:
		return ours.Mode, false
	case base != nil && base.Type == TypeFile && base.Mode == ours.Mode:
		return theirs.Mode, false
	case base != nil && base.Type == TypeFile && base.Mode == theirs.Mode:
		return ours.Mode, false
	}
	return ours.Mode, true
}

// MergeResult is a merged manifest.
type MergeResult struct {
	Manifest Manifest
	// Conflicts are the paths of the result's conflict entries, sorted.
	Conflicts []string
	Warnings  []string
}

// MergeManifests merges three whole manifests by the merge policy, path
// by path, then folds prefix collisions into type conflicts
// (FoldPrefixCollisions). No side may hold a conflict entry.
func (m *Merger) MergeManifests(ctx context.Context, base, ours, theirs Manifest) (*MergeResult, error) {
	paths := map[string]bool{}
	for _, side := range []Manifest{base, ours, theirs} {
		for p, ent := range side {
			if ent.Type == TypeConflict {
				return nil, fmt.Errorf("%s %w", p, ErrNestedConflict)
			}
			paths[p] = true
		}
	}
	res := &MergeResult{Manifest: Manifest{}}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		ent, warn, err := m.MergeEntry(ctx, p, entryAt(base, p), entryAt(ours, p), entryAt(theirs, p))
		if err != nil {
			return nil, err
		}
		res.Warnings = append(res.Warnings, warn...)
		if ent != nil {
			res.Manifest[p] = *ent
		}
	}
	if _, err := FoldPrefixCollisions(res.Manifest, base, ours, theirs, nil); err != nil {
		return nil, err
	}
	for p, ent := range res.Manifest {
		if ent.Type == TypeConflict {
			res.Conflicts = append(res.Conflicts, p)
		}
	}
	slices.Sort(res.Conflicts)
	return res, nil
}

// entryAt returns m's entry at p, or nil.
func entryAt(m Manifest, p string) *Entry {
	if ent, ok := m[p]; ok {
		return &ent
	}
	return nil
}

// under reports whether p is root or below it.
func under(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

// SideAt returns what manifest m holds at p as a conflict side: its
// entry there, else the subtree below p (a TypeTree entry), else nil.
func SideAt(m Manifest, p string) (*Entry, error) {
	if ent, ok := m[p]; ok {
		if ent.Type == TypeConflict {
			return nil, fmt.Errorf("%s %w", p, ErrNestedConflict)
		}
		return &ent, nil
	}
	var tree Manifest
	for q, ent := range m {
		if !strings.HasPrefix(q, p+"/") {
			continue
		}
		if ent.Type == TypeConflict {
			return nil, fmt.Errorf("%s %w", q, ErrNestedConflict)
		}
		if tree == nil {
			tree = Manifest{}
		}
		tree[q[len(p)+1:]] = ent
	}
	if tree == nil {
		return nil, nil
	}
	ent := Tree(tree)
	return &ent, nil
}

// CollisionRoots returns the paths that are an entry of m while other
// paths sit below them, outermost only, sorted.
func CollisionRoots(m Manifest) []string {
	roots := map[string]bool{}
	for p := range m {
		for _, a := range ancestors(p) {
			if _, ok := m[a]; ok {
				roots[a] = true
				break
			}
		}
	}
	var out []string
	for r := range roots {
		inner := false
		for _, a := range ancestors(r) {
			if roots[a] {
				inner = true
				break
			}
		}
		if !inner {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

// FoldPrefixCollisions folds each prefix collision in result (a path
// that is an entry while other paths sit below it), and each path in
// also, into one type conflict on that path whose sides are what base,
// ours and theirs hold there: an entry, the complete subtree below it,
// or nothing. Everything result held at or below the path is replaced.
// It returns the paths folded, sorted.
func FoldPrefixCollisions(result, base, ours, theirs Manifest, also []string) ([]string, error) {
	roots := CollisionRoots(result)
	for _, a := range also {
		if !slices.Contains(roots, a) {
			roots = append(roots, a)
		}
	}
	slices.Sort(roots)
	// An outer root takes in the inner ones.
	var outer []string
	isRoot := map[string]bool{}
	for _, r := range roots {
		isRoot[r] = true
	}
	for _, r := range roots {
		if slices.ContainsFunc(ancestors(r), func(a string) bool { return isRoot[a] }) {
			continue
		}
		outer = append(outer, r)
	}
	for _, r := range outer {
		var sides [3]*Entry
		for i, m := range []Manifest{base, ours, theirs} {
			side, err := SideAt(m, r)
			if err != nil {
				return nil, fmt.Errorf("%s would be a type conflict, but %w: resolve that first", r, err)
			}
			sides[i] = side
		}
		for p := range result {
			if under(p, r) {
				delete(result, p)
			}
		}
		result[r] = Entry{Type: TypeConflict, Kind: ConflictType, Base: sides[0], Ours: sides[1], Theirs: sides[2]}
	}
	return outer, nil
}

// ConflictDisk is a conflict's disk form: see docs/DESIGN.md,
// "Conflicts". Files are the entries written in a checkout's files, by
// path (the marker file, ours, or each file of ours's subtree); Theirs
// are the entries written below .pairtree/conflicts/, by path relative
// to the checkout (the file .pairtree/conflicts/<path>, or the files of
// the folder there).
type ConflictDisk struct {
	Files  Manifest
	Theirs Manifest
}

// ConflictsDir is the folder in a checkout that holds the other side of
// its conflicts.
const ConflictsDir = PairtreeDir + "/conflicts"

// TheirsPath returns where a conflict on p keeps its theirs side:
// .pairtree/conflicts/<p>. A worktree's conflict paths never sit one
// below another (each is an entry, with nothing below it), so no two
// conflicts' places overlap, and the names are the worktree's own.
func TheirsPath(p string) string { return ConflictsDir + "/" + p }

// DiskForm returns the disk form of the conflict c on the path p: a pure
// function of the entry, so every checkout shows a conflict the same way.
func DiskForm(p string, c Entry) ConflictDisk {
	out := ConflictDisk{Files: Manifest{}, Theirs: Manifest{}}
	if c.Kind == ConflictText {
		mode, _ := mergeMode(c.Base, c.Ours, c.Theirs)
		out.Files[p] = File(mode, c.Merged)
		return out
	}
	place := func(dst Manifest, at string, side *Entry) {
		switch {
		case side == nil:
		case side.Type == TypeTree:
			for q, ent := range side.Tree {
				dst[at+"/"+q] = ent
			}
		default:
			dst[at] = *side
		}
	}
	place(out.Files, p, c.Ours)
	place(out.Theirs, TheirsPath(p), c.Theirs)
	// A gitlink side is never written in the conflicts folder: no
	// alternate submodule is set up there.
	maps.DeleteFunc(out.Theirs, func(_ string, ent Entry) bool { return ent.Type == TypeGitlink })
	return out
}

// DiskEntry is a path a conflict's disk form wrote in a checkout: the
// entry written, and the path of the conflict it belongs to.
type DiskEntry struct {
	Entry    Entry  `json:"entry"`
	Conflict string `json:"conflict"`
}

// diskFiles returns the files a checkout shows for the manifest m: every
// entry that isn't a conflict, and each conflict's disk form (without
// its theirs side, which is kept apart); and, for each path a conflict's
// disk form wrote, the entry and the conflict it belongs to.
func diskFiles(m Manifest) (Manifest, map[string]DiskEntry) {
	out := make(Manifest, len(m))
	var owned map[string]DiskEntry
	for p, ent := range m {
		if ent.Type != TypeConflict {
			out[p] = ent
			continue
		}
		if owned == nil {
			owned = map[string]DiskEntry{}
		}
		for q, f := range DiskForm(p, ent).Files {
			out[q] = f
			owned[q] = DiskEntry{Entry: f, Conflict: p}
		}
	}
	return out, owned
}

// conflictOwner returns, for a path, the path of m's conflict entry it is
// at or below, or "".
func conflictOwner(m Manifest) func(string) string {
	var conflicts map[string]bool
	for p, ent := range m {
		if ent.Type == TypeConflict {
			if conflicts == nil {
				conflicts = map[string]bool{}
			}
			conflicts[p] = true
		}
	}
	return func(p string) string {
		if conflicts == nil {
			return ""
		}
		for a := p; a != ""; a = parentPath(a) {
			if conflicts[a] {
				return a
			}
		}
		return ""
	}
}
