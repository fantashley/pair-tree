package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// MaxUntrackedSize is the largest untracked file a sync records unless the
// worktree's included list names it (see Engine.Include). Larger ones are
// skipped with a warning.
const MaxUntrackedSize = 10 << 20

// RacyMargin widens the racy-Git rule (see StatCache): a cached file is
// read again if its modification or change time is less than this before
// the start of the sync that cached it, so that a file system whose
// clock is coarse, or slightly behind the system's, can't hide a change.
const RacyMargin = 2 * time.Second

// Why a scanned path holds something a sync can't record.
const (
	OccupiedFolder  = "folder"
	OccupiedSpecial = "special file"
	OccupiedLarge   = "untracked file over 10 MiB"
)

// rescuedDir and displacedDir are the rescue and displacement slots'
// folders in a checkout.
const (
	displacedDir = PairtreeDir + "/displaced"
	rescuedDir   = PairtreeDir + "/rescued"
)

// keptFile marks a rescue slot whose save no sync records: it was made
// to a conflicted path.
const keptFile = "kept"

// rescue is a save that raced a writeback, kept in a rescue slot.
type rescue struct {
	// Slot is the slot's folder below .pairtree/rescued/:
	// "<batch>/<slot>".
	Slot  string
	Path  string
	Entry Entry
	Time  time.Time
}

// rescueMeta is a rescue slot's meta.json. It is written and fsynced
// before the entry is moved in beside it as data, so a slot with data
// always says where it belongs.
type rescueMeta struct {
	Path  string    `json:"path"`
	Type  string    `json:"type"`
	Mode  string    `json:"mode,omitempty"`
	Batch string    `json:"batch"`
	Op    int       `json:"op"`
	Time  time.Time `json:"time"`
}

// scanned is what a scan found.
type scanned struct {
	// paths are the paths looked at, sorted.
	paths []string
	// disk holds the paths with a file or symbolic link on disk.
	disk Manifest
	// occupied holds the paths that hold something a sync can't record
	// (OccupiedFolder and so on).
	occupied map[string]string
	// stat is the new stat cache: every file looked at.
	stat *StatCache
	// rescues are the saves in rescue slots, oldest first.
	rescues []rescue
	// excluded are the submodules and nested repositories in the
	// checkout: nothing below them is looked at or written.
	excluded map[string]bool
	// gitlinks are the submodule paths read as gitlinks (see
	// readGitlinks): what is there, for the plan and status. Each is
	// also excluded, and its entry, if any, in disk.
	gitlinks map[string]gitlinkSeen
	warnings []string
}

// gitlinkSeen is what a scan found at a submodule's path.
type gitlinkSeen struct {
	// State is gitlinkInitialized, gitlinkEmpty, gitlinkNoHead or
	// gitlinkOther (obstructed).
	State int
	// Index is the commit the index holds there at stage 0, or "".
	Index string
	// Obstructed says the path's entry is the view's because what is
	// there can't be read as a gitlink.
	Obstructed bool
}

// underExcluded reports whether p is one of the excluded roots or below
// one.
func (sc *scanned) underExcluded(p string) bool {
	if len(sc.excluded) == 0 {
		return false
	}
	for d := p; d != ""; d = parentPath(d) {
		if sc.excluded[d] {
			return true
		}
	}
	return false
}

type scanInput struct {
	repo     *gitx.Repo
	dir      string // the checkout's folder
	synced   Manifest
	head     Manifest
	included []string
	cache    *StatCache
	// blobs stores what the scan reads; nil only hashes it.
	blobs *store.BlobBatch
	// consumed are rescue slots finished syncs recorded, not read again.
	consumed map[string]bool
	// gitlinks says the worktree records submodules (Worktree.Gitlinks);
	// view and want are then the checkout's last-synced view and the
	// files the worktree head gives it (diskFiles).
	gitlinks   bool
	view, want Manifest
}

// scan looks at the checkout's folder: every path Git lists (tracked, and
// untracked but not ignored), every path below the worktree's included
// paths, every path in the last-synced manifest and the worktree's head,
// and the saves in rescue slots. Paths are read with lstat, never
// following a symbolic link, and a file is read only if the stat cache
// can't vouch for it. Submodules, nested repositories, .git and
// Pairtree's generated folders are skipped.
func (e *Engine) scan(ctx context.Context, in scanInput) (*scanned, error) {
	start := time.Now()
	files, err := in.repo.LsFiles(ctx)
	if err != nil {
		return nil, err
	}
	sc := &scanned{
		disk:     Manifest{},
		occupied: map[string]string{},
		excluded: map[string]bool{},
		stat:     &StatCache{Start: start, Files: map[string]FileStat{}},
	}
	set := map[string]bool{}
	tracked := map[string]bool{} // exempt from the size limit
	var gitPaths []string
	index := map[string]gitx.IndexFile{} // gitlinks in the index
	var nested []string                  // untracked nested repositories
	for _, f := range files {
		p := f.Path
		if f.Mode == gitx.ModeGitlink && in.gitlinks {
			index[p] = f
			continue
		}
		if f.Mode == "" && strings.HasSuffix(p, "/") && in.gitlinks {
			// A nested repository Git doesn't track: left alone,
			// unless it is a submodule the index no longer holds
			// (readGitlinks decides, so it is excluded after).
			nested = append(nested, strings.TrimSuffix(p, "/"))
			continue
		}
		if f.Mode == "" && strings.HasSuffix(p, "/") || f.Mode == gitx.ModeGitlink {
			// A nested repository or a submodule: left alone.
			sc.excluded[strings.TrimSuffix(p, "/")] = true
			continue
		}
		if err := CheckPath(p); err != nil {
			sc.warnings = append(sc.warnings, fmt.Sprintf("%q is not recorded: Pairtree can't record a path like it", p))
			continue
		}
		if IsGenerated(p) {
			continue
		}
		gitPaths = append(gitPaths, p)
		if f.Mode != "" {
			tracked[p] = true
		}
	}
	w, err := newWalker(in.dir)
	if err != nil {
		return nil, err
	}
	defer w.close()
	// Paths from the other sources may lie in a nested repository Git
	// didn't list (one in an ignored folder, say): look for .git above
	// each, and leave such a repository alone too.
	isRepo := map[string]bool{}
	var walkErr error
	inRepo := func(p string) bool {
		for a := parentPath(p); a != ""; a = parentPath(a) {
			yes, ok := isRepo[a]
			if !ok {
				held, err := lstatNoFollow(w, a+"/.git")
				if err != nil {
					walkErr = err
					return true
				}
				yes = held != heldAbsent
				isRepo[a] = yes
			}
			if yes {
				sc.excluded[a] = true
				return true
			}
		}
		return false
	}
	if in.gitlinks {
		if err := sc.readGitlinks(ctx, w, in, index, inRepo); err != nil {
			return nil, err
		}
		if walkErr != nil {
			return nil, walkErr
		}
	}
	for _, p := range nested {
		if _, ok := sc.gitlinks[p]; !ok {
			sc.excluded[p] = true
		}
	}
	// Git lists the files a nested repository's folder holds if the outer
	// repository tracks them: they are left alone too.
	for _, p := range gitPaths {
		if !sc.underExcluded(p) && !inRepo(p) {
			set[p] = true
		}
	}
	add := func(p string) bool {
		if IsGenerated(p) || sc.underExcluded(p) || inRepo(p) {
			return false
		}
		set[p], tracked[p] = true, true
		return true
	}
	for _, m := range []Manifest{in.synced, in.head} {
		for p := range m {
			add(p)
		}
	}
	if err := e.listIncluded(in.dir, in.included, func(p string) { add(p) }, &sc.warnings); err != nil {
		return nil, err
	}
	rescues, err := e.readRescues(in.dir, in.blobs, in.consumed, &sc.warnings)
	if err != nil {
		return nil, err
	}
	for _, r := range rescues {
		if add(r.Path) {
			sc.rescues = append(sc.rescues, r)
		} else if walkErr == nil {
			sc.warnings = append(sc.warnings, fmt.Sprintf("a save to %s, rescued in %s, is inside a nested Git repository or Pairtree's folders: it isn't recorded", r.Path, r.Slot))
		}
	}
	if walkErr != nil {
		return nil, walkErr
	}
	// On a file system that ignores case, a path may be on disk spelled
	// another way (renamed, say), which Git may list as untracked or not
	// at all: that spelling is looked at too, with the same exemption
	// from the size limit, before anything is read.
	if w.exact {
		var aliases []string
		for p := range set {
			held, err := lstatNoFollow(w, p)
			if err != nil {
				return nil, err
			}
			if held != heldAbsent {
				continue
			}
			q, ok, err := w.actual(p)
			if err != nil {
				return nil, err
			}
			if !ok || q == p {
				continue
			}
			if held, err := lstatNoFollow(w, q); err != nil {
				return nil, err
			} else if held != heldEntry {
				continue
			}
			if !IsGenerated(q) && !sc.underExcluded(q) && !inRepo(q) {
				aliases = append(aliases, q)
				tracked[q] = tracked[q] || tracked[p]
			}
		}
		for _, q := range aliases {
			set[q] = true
		}
	}
	if walkErr != nil {
		return nil, walkErr
	}
	for p := range set {
		if !sc.underExcluded(p) {
			sc.paths = append(sc.paths, p)
		}
	}
	for p := range sc.gitlinks {
		sc.paths = append(sc.paths, p)
	}
	slices.Sort(sc.paths)

	for _, p := range sc.paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := sc.gitlinks[p]; ok {
			continue // read already
		}
		if err := e.scanPath(w, p, tracked[p], in, sc); err != nil {
			return nil, err
		}
	}
	return sc, nil
}

// fileStatOf returns the stat cache's facts about the file st describes.
func fileStatOf(st fs.FileInfo) FileStat {
	fst := FileStat{Size: st.Size(), Perm: uint32(st.Mode().Perm())}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		fst.Mtime, fst.Ctime = statTimes(sys)
		fst.Ino, fst.Dev = uint64(sys.Ino), uint64(sys.Dev)
	} else {
		fst.Mtime, fst.Ctime = st.ModTime().UnixNano(), st.ModTime().UnixNano()
	}
	return fst
}

// racy reports whether a cached file may have changed without its stat
// changing: its modification or change time is not older than the start
// of the sync that cached it, less RacyMargin.
func racy(fst FileStat, start time.Time) bool {
	limit := start.Add(-RacyMargin).UnixNano()
	return fst.Mtime >= limit || fst.Ctime >= limit
}

// lookup returns the cached hash of the file at p if its stat is the one
// cached and the racy-Git rule doesn't apply.
func (c *StatCache) lookup(p string, fst FileStat) (string, bool) {
	if c == nil {
		return "", false
	}
	got, ok := c.Files[p]
	if !ok || !validHash(got.Hash) {
		return "", false
	}
	want := fst
	want.Hash = got.Hash
	if got != want || racy(got, c.Start) {
		return "", false
	}
	return got.Hash, true
}

// scanPath looks at one path and adds what it holds to sc.
func (e *Engine) scanPath(w *walker, p string, tracked bool, in scanInput, sc *scanned) error {
	d, name := splitPath(p)
	w.evict(d)
	r, _, err := w.dir(d)
	if err != nil {
		return err
	}
	if r == nil {
		return nil // no folder there (or a link to one): absent
	}
	for attempt := 1; ; attempt++ {
		st, err := r.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
		if err != nil {
			return err
		}
		if ok, err := w.spelled(d, name); err != nil {
			return err
		} else if !ok {
			return nil // another spelling's entry: not this path
		}
		switch {
		case st.Mode().IsRegular():
			if !tracked && st.Size() > MaxUntrackedSize {
				sc.occupied[p] = OccupiedLarge
				sc.warnings = append(sc.warnings, fmt.Sprintf("%s is not recorded: an untracked file over 10 MiB (%d MiB); pair-tree add %s records it", p, st.Size()>>20, p))
				return nil
			}
			fst := fileStatOf(st)
			mode := ModeFile
			if fst.Perm&0o100 != 0 {
				mode = ModeExecutable
			}
			if hash, ok := in.cache.lookup(p, fst); ok && e.cachedBlob(in, p, hash) {
				fst.Hash = hash
				sc.stat.Files[p] = fst
				sc.disk[p] = File(mode, hash)
				return nil
			}
			ent, data, err := readFile(r, name, st)
			if errors.Is(err, errChanged) && attempt < maxAttempts {
				continue
			}
			if err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			hash, err := e.putBlob(in.blobs, data)
			if err != nil {
				return err
			}
			fst.Hash = hash
			ent.Hash = hash
			sc.stat.Files[p] = fst
			sc.disk[p] = *ent
			return nil
		case st.Mode()&fs.ModeSymlink != 0:
			target, err := r.Readlink(name)
			if err != nil {
				if attempt < maxAttempts && changed(r, name, st) {
					continue
				}
				return fmt.Errorf("%s: %w", p, err)
			}
			hash, err := e.putBlob(in.blobs, []byte(target))
			if err != nil {
				return err
			}
			sc.disk[p] = Symlink(hash)
			return nil
		case st.IsDir():
			sc.occupied[p] = OccupiedFolder
			return nil
		default:
			sc.occupied[p] = OccupiedSpecial
			return nil
		}
	}
}

// cachedBlob reports whether a stat cache hit's hash can be used without
// storing the file again: always when only hashing (blobs nil), else when
// the store holds the blob (a missing one, say one lost to damage, is
// taken as a miss, so the file is read and stored again). A blob no
// record names yet (a file under a conflict, which no sync records) is
// added to the batch's Commit, since whoever stored it may not have
// synced it; one the head or the last sync has is durable.
func (e *Engine) cachedBlob(in scanInput, p, hash string) bool {
	if in.blobs == nil {
		return true
	}
	if ok, err := e.s.HasBlob(hash); err != nil || !ok {
		return false
	}
	for _, m := range []Manifest{in.head, in.synced} {
		if ent, ok := m[p]; ok && ent.Type == TypeFile && ent.Hash == hash {
			return true
		}
	}
	return in.blobs.Keep(hash) == nil
}

// putBlob stores data in blobs, or only hashes it if blobs is nil.
func (e *Engine) putBlob(blobs *store.BlobBatch, data []byte) (string, error) {
	if blobs == nil {
		return store.HashBytes(data), nil
	}
	return blobs.Put(data)
}

// listIncluded calls add with every path the included list names: a file
// or symbolic link itself, and for a folder every file and symbolic link
// below it, without following links. A path in Pairtree's generated
// folders, or that a manifest can't hold, is skipped.
func (e *Engine) listIncluded(dir string, included []string, add func(string), warnings *[]string) error {
	if len(included) == 0 {
		return nil
	}
	w, err := newWalker(dir)
	if err != nil {
		return err
	}
	defer w.close()
	var walk func(p string) error
	walk = func(p string) error {
		r, _, err := w.dir(p)
		if err != nil || r == nil {
			return err
		}
		f, err := r.Open(".")
		if err != nil {
			return err
		}
		ents, err := f.ReadDir(-1)
		f.Close()
		if err != nil {
			return err
		}
		for _, ent := range ents {
			if strings.EqualFold(ent.Name(), ".git") {
				// A nested repository: none of it is recorded.
				*warnings = append(*warnings, fmt.Sprintf("%s is a Git repository inside the included %s: not recorded", p, p))
				return nil
			}
		}
		for _, ent := range ents {
			child := p + "/" + ent.Name()
			if IsGenerated(child) {
				continue
			}
			if CheckPath(child) != nil {
				*warnings = append(*warnings, fmt.Sprintf("%q is not recorded: Pairtree can't record a path like it", child))
				continue
			}
			if ent.IsDir() {
				if err := walk(child); err != nil {
					return err
				}
				continue
			}
			add(child)
		}
		// Done with this folder and the ones below it.
		for k, r := range w.roots {
			if k == p || strings.HasPrefix(k, p+"/") {
				r.Close()
				delete(w.roots, k)
			}
		}
		return nil
	}
	for _, inc := range included {
		if CheckPath(inc) != nil || IsGenerated(inc) {
			continue
		}
		d, name := splitPath(inc)
		r, _, err := w.dir(d)
		if err != nil {
			return err
		}
		if r == nil {
			continue
		}
		st, err := r.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			continue
		case err != nil:
			return err
		case st.IsDir():
			if err := walk(inc); err != nil {
				return err
			}
		default:
			add(inc)
		}
	}
	return nil
}

// readRescues returns the saves kept in the checkout's rescue slots,
// oldest first. A slot without data is incomplete and holds nothing yet.
// One whose data is a folder or a special file can't be recorded: it is
// left where it is, with a warning.
func (e *Engine) readRescues(dir string, blobs *store.BlobBatch, consumed map[string]bool, warnings *[]string) ([]rescue, error) {
	w, err := newWalker(dir)
	if err != nil {
		return nil, err
	}
	defer w.close()
	list := func(d string) ([]string, error) {
		r, _, err := w.dir(d)
		if err != nil || r == nil {
			return nil, err
		}
		f, err := r.Open(".")
		if err != nil {
			return nil, err
		}
		defer f.Close()
		ents, err := f.ReadDir(-1)
		if err != nil {
			return nil, err
		}
		var names []string
		for _, ent := range ents {
			if ent.IsDir() {
				names = append(names, ent.Name())
			}
		}
		slices.Sort(names)
		return names, nil
	}
	batches, err := list(rescuedDir)
	if err != nil {
		return nil, err
	}
	var out []rescue
	for _, b := range batches {
		slots, err := list(rescuedDir + "/" + b)
		if err != nil {
			return nil, err
		}
		for _, s := range slots {
			if consumed[b+"/"+s] {
				continue // recorded; its deletion is unfinished
			}
			slot := rescuedDir + "/" + b + "/" + s
			kept, err := lstatNoFollow(w, slot+"/"+keptFile)
			if err != nil {
				return nil, err
			}
			ent, data, reason, err := w.read(slot + "/data")
			if err != nil {
				return nil, err
			}
			if ent == nil && reason == "" {
				continue // incomplete
			}
			metaEnt, metaData, _, err := w.read(slot + "/meta.json")
			if err != nil {
				return nil, err
			}
			var meta rescueMeta
			if metaEnt == nil || metaEnt.Type != TypeFile || json.Unmarshal(metaData, &meta) != nil ||
				CheckPath(meta.Path) != nil || IsGenerated(meta.Path) {
				*warnings = append(*warnings, fmt.Sprintf("%s holds a save Pairtree can't place (its meta.json is missing or unreadable); look at it and move it yourself", slot))
				continue
			}
			if kept != heldAbsent {
				*warnings = append(*warnings, fmt.Sprintf("a save to %s, made while it was conflicted, is kept at %s/data and isn't recorded: take what you need from it, then delete %s", meta.Path, slot, slot))
				continue
			}
			if ent == nil {
				*warnings = append(*warnings, fmt.Sprintf("a %s saved at %s during a sync is kept at %s/data; move it back yourself", reason, meta.Path, slot))
				continue
			}
			hash, err := e.putBlob(blobs, data)
			if err != nil {
				return nil, err
			}
			ent.Hash = hash
			out = append(out, rescue{Slot: b + "/" + s, Path: meta.Path, Entry: *ent, Time: meta.Time})
		}
	}
	slices.SortStableFunc(out, func(a, b rescue) int { return a.Time.Compare(b.Time) })
	return out, nil
}

// lstatNoFollow reports what is at the slash-separated path p below dir,
// without following a link on the way: "" if nothing (or nothing
// reachable without following a link), else heldFolder, heldEntry (a
// file or symbolic link) or heldSpecial.
func lstatNoFollow(w *walker, p string) (string, error) {
	d, name := splitPath(p)
	r, _, err := w.dir(d)
	if err != nil || r == nil {
		return heldAbsent, err
	}
	st, err := r.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return heldAbsent, nil
	case err != nil:
		return "", err
	}
	if ok, err := w.spelled(d, name); err != nil || !ok {
		return heldAbsent, err
	}
	switch {
	case st.IsDir():
		return heldFolder, nil
	case st.Mode().IsRegular(), st.Mode()&fs.ModeSymlink != 0:
		return heldEntry, nil
	}
	return heldSpecial, nil
}

// listBelow returns every entry below the folder p, relative to the
// checkout, without following links: files and symbolic links in files,
// folders in dirs, anything else in special.
func listBelow(w *walker, p string) (files, dirs, special []string, err error) {
	var walk func(d string) error
	walk = func(d string) error {
		r, _, err := w.dir(d)
		if err != nil || r == nil {
			return err
		}
		f, err := r.Open(".")
		if err != nil {
			return err
		}
		ents, err := f.ReadDir(-1)
		f.Close()
		if err != nil {
			return err
		}
		for _, ent := range ents {
			child := d + "/" + ent.Name()
			switch {
			case ent.IsDir():
				dirs = append(dirs, child)
				if err := walk(child); err != nil {
					return err
				}
			case ent.Type().IsRegular() || ent.Type()&fs.ModeSymlink != 0:
				files = append(files, child)
			default:
				special = append(special, child)
			}
		}
		return nil
	}
	err = walk(p)
	return files, dirs, special, err
}

// caseInsensitive reports whether the folder top, a checkout's top, is on
// a file system that ignores letter case: its .git is found as .GIT too.
func caseInsensitive(top string) bool {
	return foundInOtherCase(filepath.Join(top, ".git"))
}

// foundInOtherCase reports whether the entry at path is found with its
// name in upper case too (lower case, if it is upper case already): its
// folder is on a file system that ignores letter case. A folder made in
// it is too, so mount asks this of its staging folder.
func foundInOtherCase(path string) bool {
	if assumeCaseInsensitive {
		return true
	}
	dir, name := filepath.Split(path)
	other := strings.ToUpper(name)
	if other == name {
		other = strings.ToLower(name)
	}
	if other == name {
		return false
	}
	a, err := os.Lstat(path)
	if err != nil {
		return false
	}
	b, err := os.Lstat(filepath.Join(dir, other))
	return err == nil && os.SameFile(a, b)
}
