package engine

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/store"
)

// gc deletes the blobs nothing references. See docs/DESIGN.md, "Garbage
// collection".

// DefaultGCWait is how long gc waits for the exclusive blob guard.
const DefaultGCWait = 30 * time.Second

// ErrGCBusy is returned by GC when it couldn't take the blob guard
// exclusive in time: commands held it. Nothing was deleted.
var ErrGCBusy = errors.New("PairDB is busy (commands hold the blob guard); try again")

// ErrGCDamaged is wrapped by the error GC returns when it can't know every
// root: a damaged log or document, or a missing blob a root needs.
// Nothing was deleted.
var ErrGCDamaged = errors.New("gc found damage and deleted nothing")

// GCOptions control GC.
type GCOptions struct {
	// DryRun marks and lists without the exclusive guard and deletes
	// nothing: its numbers are an estimate.
	DryRun bool
	// Grace keeps unreferenced blobs modified less than Grace ago.
	Grace time.Duration
	// Wait bounds the wait for the exclusive guard (DefaultGCWait if 0).
	Wait time.Duration
}

// GCResult is what GC found and did.
type GCResult struct {
	DryRun bool `json:"dry_run,omitempty"`
	// Worktrees and Tombstones are the published worktrees read, live
	// and tombstoned; Checkouts the checkout records they list, and
	// PendingSyncs how many of those hold an unfinished sync.
	Worktrees    int `json:"worktrees"`
	Tombstones   int `json:"tombstones"`
	Checkouts    int `json:"checkouts"`
	PendingSyncs int `json:"pending_syncs"`
	// Blobs is how many blobs the store held, Referenced how many the
	// roots name.
	Blobs      int `json:"blobs"`
	Referenced int `json:"referenced"`
	// Removed blobs (with --dry-run, those that would go) and their size
	// on disk.
	Removed      int   `json:"removed"`
	RemovedBytes int64 `json:"removed_bytes"`
	// KeptByGrace are unreferenced blobs younger than the grace period.
	KeptByGrace int `json:"kept_by_grace,omitempty"`
	// TempRemoved are temporary files left in blobs/ by writers that
	// died (with --dry-run, those found).
	TempRemoved int `json:"temp_removed,omitempty"`
	// Missing are blobs a root names that the store doesn't hold.
	Missing  []MissingBlob `json:"missing,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
	// Remarked says the exclusive part marked again from scratch, since
	// a marked blob was missing.
	Remarked bool `json:"remarked,omitempty"`
	// Locked is how long gc held the blob guard exclusive.
	Locked time.Duration `json:"locked_ns"`
}

// MissingBlob is a blob a root names that the store doesn't hold, and
// where it is named.
type MissingBlob struct {
	Hash string `json:"hash"`
	// Source is start (a worktree's start.json), edit (a record of its
	// log, Seq), or a checkout's synced, pending or stat (its stat
	// cache, which is only a warning).
	Source   string `json:"source"`
	Worktree string `json:"worktree,omitempty"`
	Seq      int64  `json:"seq,omitempty"`
	Checkout string `json:"checkout,omitempty"`
	Path     string `json:"path"`
}

// Mark flags: what kind of root names a blob.
const (
	gcRequired uint8 = 1 << iota // a log, a start.json, a checkout's synced or pending state
	gcStat                       // a checkout's stat cache only
)

type gcKey [32]byte

func gcKeyOf(h string) (gcKey, bool) {
	var k gcKey
	if len(h) != 64 || !validHash(h) {
		return k, false
	}
	if _, err := hex.Decode(k[:], []byte(h)); err != nil {
		return k, false
	}
	return k, true
}

func (k gcKey) String() string { return hex.EncodeToString(k[:]) }

// gcSource says where a root names a blob, for MissingBlob.
type gcSource struct {
	source, worktree, checkout, path string
	seq                              int64
}

// gcWorktree is what gc knows about a published worktree's history.
type gcWorktree struct {
	w *Worktree
	// offset is the end of the last complete batch read; state is
	// start.json with the log's records to there applied (its Seq the
	// last record's).
	offset int64
	state  State
	// refs is the state its fork origin names, logRefs those its
	// records name.
	refs, logRefs []StateRef
}

// gcCheckout is a listed checkout record gc read.
type gcCheckout struct {
	ident    FileStat // of the file decoded
	read     time.Time
	worktree string
	synced   int64
	pending  bool
}

// gcMarker marks the blobs the roots name.
type gcMarker struct {
	e      *Engine
	marks  map[gcKey]uint8
	locked bool // under the exclusive guard: nothing may vanish
	// final says a missing checkout record is decided now: under the
	// guard, or in a dry run's second look.
	final bool
	// want are blobs whose sources are recorded in found.
	want  map[gcKey]bool
	found map[gcKey][]MissingBlob
	wts   map[string]*gcWorktree
	cos   map[string]*gcCheckout
	// unpublished are worktree folders without worktree.json.
	unpublished map[string]bool
	warnings    []string
}

func (e *Engine) newGCMarker(locked bool, want map[gcKey]bool) *gcMarker {
	return &gcMarker{
		e: e, marks: map[gcKey]uint8{}, locked: locked, want: want, found: map[gcKey][]MissingBlob{},
		wts: map[string]*gcWorktree{}, cos: map[string]*gcCheckout{},
	}
}

func gcDamage(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrGCDamaged, fmt.Sprintf(format, a...))
}

func (m *gcMarker) hash(h string, flag uint8, src gcSource) error {
	k, ok := gcKeyOf(h)
	if !ok {
		return gcDamage("%s names an invalid blob hash %q", src.where(), h)
	}
	m.marks[k] |= flag
	if m.want[k] {
		m.found[k] = append(m.found[k], MissingBlob{
			Hash: h, Source: src.source, Worktree: src.worktree, Seq: src.seq, Checkout: src.checkout, Path: src.path,
		})
	}
	return nil
}

func (s gcSource) where() string {
	switch {
	case s.checkout != "":
		return fmt.Sprintf("checkout %s (%s, %s)", s.checkout, s.source, s.path)
	case s.seq > 0:
		return fmt.Sprintf("worktree %s record %d (%s)", s.worktree, s.seq, s.path)
	}
	return fmt.Sprintf("worktree %s %s (%s)", s.worktree, s.source, s.path)
}

// entry marks every blob ent names: a file's or symlink's, and a
// conflict's merged file and sides, a tree side's every entry.
func (m *gcMarker) entry(ent *Entry, flag uint8, src gcSource) error {
	if ent == nil {
		return nil
	}
	switch ent.Type {
	case TypeFile, TypeSymlink:
		return m.hash(ent.Hash, flag, src)
	case TypeConflict:
		if ent.Merged != "" {
			if err := m.hash(ent.Merged, flag, src); err != nil {
				return err
			}
		}
		for _, side := range []*Entry{ent.Base, ent.Ours, ent.Theirs} {
			if err := m.entry(side, flag, src); err != nil {
				return err
			}
		}
	case TypeGitlink:
		// A submodule's commit: a Git object, kept by its repositories.
		return nil
	case TypeTree:
		for p, sub := range ent.Tree {
			s := src
			s.path = src.path + "/" + p
			if err := m.entry(&sub, flag, s); err != nil {
				return err
			}
		}
	default:
		return gcDamage("%s holds an entry of unknown type %q", src.where(), ent.Type)
	}
	return nil
}

func (m *gcMarker) manifest(man Manifest, flag uint8, src gcSource) error {
	for p, ent := range man {
		s := src
		s.path = p
		if err := m.entry(&ent, flag, s); err != nil {
			return err
		}
	}
	return nil
}

func (m *gcMarker) synced(sy *Synced, flag uint8, src gcSource) error {
	if err := m.manifest(sy.Manifest, flag, src); err != nil {
		return err
	}
	for p, de := range sy.Disk {
		s := src
		s.path = p
		if err := m.entry(&de.Entry, flag, s); err != nil {
			return err
		}
	}
	return nil
}

// vanished reports whether path is gone: a concurrent delete removed it.
// Under the exclusive guard nothing vanishes.
func (m *gcMarker) vanished(path string) bool {
	if m.locked {
		return false
	}
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// markAll reads every root: every worktree folder, then the checkouts the
// published ones list. Called again on the same marker, it catches up:
// worktree documents are read again, a log again if it grew, and checkout
// records again if they changed.
func (m *gcMarker) markAll() error {
	root := filepath.Join(m.e.s.Root(), "worktrees")
	ents, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	m.unpublished = map[string]bool{}
	seen := map[string]bool{}
	for _, ent := range ents {
		name := ent.Name()
		if store.IsTemp(name) || !store.HasPrefix(name, store.PrefixWorktree) {
			continue
		}
		if !ent.IsDir() {
			// A link (or anything else) where a worktree's folder
			// belongs: reads by ID would follow it, so it can't be
			// skipped.
			return gcDamage("worktrees/%s is not a folder", name)
		}
		seen[name] = true
		if err := m.readWorktree(name, filepath.Join(root, name)); err != nil {
			return err
		}
	}
	for id := range m.wts {
		if !seen[id] {
			delete(m.wts, id) // deleted since: its marks stay
		}
	}
	return m.readCheckouts()
}

// readWorktree reads a worktree folder: worktree.json, and, for one not
// read before or whose log grew since, head.json (before the log, so a
// head saved after an append the read didn't see can't look like a
// longer log), start.json and the whole log, replayed, so a log that
// doesn't fit its start (or its head) is damage, as it is to every reader.
func (m *gcMarker) readWorktree(id, dir string) error {
	var w Worktree
	if err := store.ReadJSON(filepath.Join(dir, WorktreeFile), &w); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if m.vanished(dir) {
				return nil
			}
			delete(m.wts, id)
			m.unpublished[id] = true
			return nil
		}
		if m.vanished(dir) {
			return nil
		}
		return gcDamage("worktree %s: %v", id, err)
	}
	if w.ID != id {
		return gcDamage("worktree %s: its worktree.json names %q", id, w.ID)
	}
	var refs []StateRef
	if w.ForkOrigin != nil {
		refs = append(refs, *w.ForkOrigin)
	}
	gw := m.wts[id]
	if gw == nil {
		var err error
		if gw, err = m.readStart(id, dir); err != nil || gw == nil {
			return err
		}
	}
	if err := m.readHistory(id, dir, gw); err != nil || m.vanished(dir) {
		return err
	}
	gw.w, gw.refs = &w, refs
	m.wts[id] = gw
	return nil
}

// readStart reads and marks start.json, the state a replay starts from.
// It returns nil if the folder vanished meanwhile (a concurrent delete;
// not under the exclusive guard).
func (m *gcMarker) readStart(id, dir string) (*gcWorktree, error) {
	var raw struct {
		Manifest json.RawMessage `json:"manifest"`
	}
	if err := store.ReadJSON(filepath.Join(dir, StartFile), &raw); err != nil {
		if m.vanished(dir) {
			return nil, nil
		}
		return nil, gcDamage("worktree %s: start.json: %v", id, err)
	}
	// Create and fork write an object, even for an empty snapshot: a
	// missing or null manifest is damage, not an empty one.
	var start Manifest
	if err := json.Unmarshal(raw.Manifest, &start); err != nil || start == nil {
		if err == nil {
			err = errors.New("no manifest")
		}
		return nil, gcDamage("worktree %s: start.json: %v", id, err)
	}
	if err := m.manifest(start, gcRequired, gcSource{source: "start", worktree: id}); err != nil {
		return nil, err
	}
	return &gcWorktree{state: State{Manifest: start}}, nil
}

// readHistory reads head.json, then the log from where gc read it to
// (all of it the first time), marking its records and applying its
// edits to gw.state, as a replay does; head.json is read first, so a
// head saved after an append the read didn't see can't look like a
// longer log. A log shorter than gc read it, or than head.json says, lost
// records; a head.json at the log's end must equal the replay.
func (m *gcMarker) readHistory(id, dir string, gw *gcWorktree) error {
	var head *State
	var st State
	switch err := store.ReadJSON(filepath.Join(dir, HeadFile), &st); {
	case err == nil:
		head = &st
	case errors.Is(err, fs.ErrNotExist):
	default:
		m.warnings = append(m.warnings, fmt.Sprintf("worktree %s: head.json, a cache, is unreadable: %v", id, err))
	}
	log, err := m.e.s.WorktreeLog(id, EditsLog)
	if err != nil {
		return err
	}
	end, err := log.End()
	if err != nil {
		if m.vanished(dir) {
			return nil
		}
		return gcDamage("worktree %s: %v", id, err)
	}
	if end < gw.offset {
		if m.vanished(dir) {
			return nil
		}
		return gcDamage("worktree %s: its log ends at offset %d, before offset %d, where gc read it to: the log lost records", id, end, gw.offset)
	}
	if end > gw.offset {
		if err := m.readLog(id, log, gw); err != nil {
			if m.vanished(dir) {
				return nil
			}
			return err
		}
	}
	if head == nil {
		return nil
	}
	switch {
	case head.Offset > gw.offset || head.Seq > gw.state.Seq:
		if m.vanished(dir) {
			return nil
		}
		return gcDamage("worktree %s: its log ends at record %d (offset %d), but head.json is at record %d (offset %d): the log lost records",
			id, gw.state.Seq, gw.offset, head.Seq, head.Offset)
	case head.Offset == gw.offset && (head.Seq != gw.state.Seq || !manifestsEqual(head.Manifest, gw.state.Manifest)):
		return gcDamage("worktree %s: head.json differs from start.json and the log replayed (record %d)", id, gw.state.Seq)
	}
	return nil
}

func manifestsEqual(a, b Manifest) bool {
	if len(a) != len(b) {
		return false
	}
	for p, x := range a {
		y, ok := b[p]
		if !ok || !x.Equal(&y) {
			return false
		}
	}
	return true
}

// readLog marks the blobs of the log's records from gw.offset on,
// applying its edits to gw.state, as a replay does. On an error gw is
// left part-applied: gc stops.
func (m *gcMarker) readLog(id string, log *store.Log, gw *gcWorktree) error {
	state := &gw.state
	err := log.ReadBatchesFrom(gw.offset, func(b store.Batch) error {
		for _, raw := range b.Records {
			var h RecordHead
			if err := json.Unmarshal(raw, &h); err != nil {
				return gcDamage("worktree %s: record after %d: %v", id, state.Seq, err)
			}
			if h.Seq != state.Seq+1 {
				return gcDamage("worktree %s: record %d follows record %d", id, h.Seq, state.Seq)
			}
			switch h.Kind {
			case KindEdit:
				var ed Edit
				if err := json.Unmarshal(raw, &ed); err != nil {
					return gcDamage("worktree %s, record %d: %v", id, h.Seq, err)
				}
				src := gcSource{source: "edit", worktree: id, seq: h.Seq, path: ed.Path}
				if err := m.entry(ed.Before, gcRequired, src); err != nil {
					return err
				}
				if err := m.entry(ed.After, gcRequired, src); err != nil {
					return err
				}
				if err := state.Manifest.Apply(ed); err != nil {
					return gcDamage("worktree %s: %v", id, err)
				}
				if ed.Src != nil {
					gw.logRefs = append(gw.logRefs, *ed.Src)
				}
			case KindMerge:
				var mr MergeRecord
				if err := json.Unmarshal(raw, &mr); err != nil {
					return gcDamage("worktree %s, record %d: %v", id, h.Seq, err)
				}
				gw.logRefs = append(gw.logRefs, mr.Src)
			case KindCommit:
			default:
				return gcDamage("worktree %s: record %d has unknown kind %q", id, h.Seq, h.Kind)
			}
			state.Seq = h.Seq
		}
		gw.offset = b.End
		return nil
	})
	if errors.Is(err, store.ErrLogCorrupt) {
		return gcDamage("worktree %s: %v", id, err)
	}
	return err
}

// readCheckouts reads the checkout records the published worktrees list:
// each for the first time, or again if its file changed (or changed so
// recently that a stat can't tell).
func (m *gcMarker) readCheckouts() error {
	listed := map[string]string{}
	for id, gw := range m.wts {
		for _, ref := range gw.w.Checkouts {
			if other, ok := listed[ref.ID]; ok && other != id {
				return gcDamage("checkout %s is listed by worktrees %s and %s", ref.ID, min(id, other), max(id, other))
			}
			listed[ref.ID] = id
		}
	}
	for id := range m.cos {
		if _, ok := listed[id]; !ok {
			delete(m.cos, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(listed)) {
		wt := listed[id]
		path, err := m.e.s.CheckoutPath(id)
		if err != nil {
			return gcDamage("worktree %s lists checkout %q: %v", wt, id, err)
		}
		if prev := m.cos[id]; prev != nil {
			if st, err := os.Lstat(path); err == nil {
				fst := fileStatOf(st)
				fst.Hash = prev.ident.Hash
				if fst == prev.ident && !racy(fst, prev.read) {
					prev.worktree = wt
					continue
				}
			}
		}
		if err := m.readCheckout(id, wt, path); err != nil {
			return err
		}
	}
	return nil
}

func (m *gcMarker) readCheckout(id, wt, path string) error {
	read := m.e.now()
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		delete(m.cos, id)
		// An interrupted delete removes checkout records before the
		// worktree stops listing them.
		owner := m.wts[wt].w.Owner
		if owner != "" {
			if dir, err := m.e.s.ThreadDir(owner); err == nil {
				if _, err := os.Lstat(filepath.Join(dir, DeleteFile)); err == nil {
					return nil
				}
			}
		}
		if !m.locked && !m.final {
			return nil // a concurrent delete, maybe: the exclusive part decides
		}
		return gcDamage("worktree %s lists checkout %s, whose record is missing", wt, id)
	}
	if err != nil {
		return gcDamage("checkout %s: %v", id, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return gcDamage("checkout %s: %v", id, err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return gcDamage("checkout %s: %v", id, err)
	}
	var co Checkout
	if err := json.Unmarshal(data, &co); err != nil {
		return gcDamage("checkout %s: %v", id, err)
	}
	if co.ID != id || co.Worktree != wt {
		return gcDamage("checkout %s: its record names checkout %q of worktree %q, but worktree %s lists it", id, co.ID, co.Worktree, wt)
	}
	src := gcSource{source: "synced", checkout: id}
	if err := m.synced(&co.Synced, gcRequired, src); err != nil {
		return err
	}
	if p := co.Pending; p != nil {
		src.source = "pending"
		if err := m.synced(&p.Synced, gcRequired, src); err != nil {
			return err
		}
		for _, op := range p.Ops {
			s := src
			s.path = op.Path
			if err := m.entry(op.From, gcRequired, s); err != nil {
				return err
			}
			if err := m.entry(op.To, gcRequired, s); err != nil {
				return err
			}
		}
	}
	if co.Stat != nil {
		for p, fst := range co.Stat.Files {
			// lookup takes an invalid hash as a miss.
			if !validHash(fst.Hash) {
				continue
			}
			if err := m.hash(fst.Hash, gcStat, gcSource{source: "stat", checkout: id, path: p}); err != nil {
				return err
			}
		}
	}
	m.cos[id] = &gcCheckout{ident: fileStatOf(st), read: read, worktree: wt, synced: co.Synced.Seq, pending: co.Pending != nil}
	return nil
}

// check refuses what shows records lost: a folder without worktree.json
// that had history, and a state named past the end of its worktree's log.
func (m *gcMarker) check() error {
	named := map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(m.wts)) {
		gw := m.wts[id]
		for _, ref := range append(slices.Clone(gw.refs), gw.logRefs...) {
			named[ref.Worktree] = true
			if m.unpublished[ref.Worktree] {
				return gcDamage("worktree %s names worktree %s at record %d, which has no worktree.json", id, ref.Worktree, ref.Seq)
			}
			t := m.wts[ref.Worktree]
			if t == nil {
				m.warnings = append(m.warnings, fmt.Sprintf("worktree %s names worktree %s, which is gone", id, ref.Worktree))
				continue
			}
			if ref.Seq > t.state.Seq {
				return gcDamage("worktree %s names worktree %s at record %d, but its log ends at record %d: the log lost records",
					id, ref.Worktree, ref.Seq, t.state.Seq)
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.cos)) {
		co := m.cos[id]
		if t := m.wts[co.worktree]; t != nil && co.synced > t.state.Seq {
			return gcDamage("checkout %s was synced to record %d of worktree %s, whose log ends at record %d: the log lost records",
				id, co.synced, co.worktree, t.state.Seq)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(m.unpublished)) {
		dir, err := m.e.s.WorktreeDir(id)
		if err != nil {
			return err
		}
		if named[id] {
			continue // refused above
		}
		if _, err := os.Lstat(filepath.Join(dir, EditsLog)); err == nil {
			return gcDamage("worktree folder %s has a log but no worktree.json", id)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return gcDamage("worktree folder %s: %v", id, err)
		}
		var st State
		if err := store.ReadJSON(filepath.Join(dir, HeadFile), &st); err == nil && st.Seq > 0 {
			return gcDamage("worktree folder %s has a head at record %d but no worktree.json", id, st.Seq)
		}
	}
	return nil
}

// gcListing is what blobs/ holds.
type gcListing struct {
	blobs map[gcKey]bool
	temps []string // paths
	warns []string
}

func (e *Engine) listBlobs() (*gcListing, error) {
	root := filepath.Join(e.s.Root(), "blobs")
	l := &gcListing{blobs: map[gcKey]bool{}}
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, ent := range ents {
		name := ent.Name()
		switch {
		case store.IsTemp(name) && ent.Type().IsRegular():
			l.temps = append(l.temps, filepath.Join(root, name))
		case ent.IsDir() && len(name) == 2 && validHash(name+strings.Repeat("0", 62)):
			sub, err := os.ReadDir(filepath.Join(root, name))
			if err != nil {
				return nil, err
			}
			for _, b := range sub {
				p := filepath.Join(root, name, b.Name())
				if k, ok := gcKeyOf(name + b.Name()); ok && b.Type().IsRegular() {
					l.blobs[k] = true
				} else if store.IsTemp(b.Name()) && b.Type().IsRegular() {
					l.temps = append(l.temps, p)
				} else {
					l.warns = append(l.warns, fmt.Sprintf("%s is not a blob; left alone", p))
				}
			}
		default:
			l.warns = append(l.warns, fmt.Sprintf("%s is not a blob folder; left alone", filepath.Join(root, name)))
		}
	}
	return l, nil
}

func (e *Engine) blobPath(k gcKey) string {
	h := k.String()
	return filepath.Join(e.s.Root(), "blobs", h[:2], h[2:])
}

// GC deletes the blobs nothing references: see docs/DESIGN.md, "Garbage
// collection". It marks without the exclusive blob guard, then takes it,
// catches up with what changed, makes the store's folders durable and
// sweeps. It returns what it found even with an error (ErrGCBusy,
// ErrGCDamaged), when it deleted nothing.
func (e *Engine) GC(ctx context.Context, opts GCOptions) (*GCResult, error) {
	res := &GCResult{DryRun: opts.DryRun}
	// 1. Mark.
	m := e.newGCMarker(false, nil)
	if err := m.markAll(); err != nil {
		return res, err
	}
	if err := e.atStep("gc-marked"); err != nil {
		return res, err
	}
	if opts.DryRun {
		// A checkout record missing is damage unless it is still gone
		// on a second look with its delete unfinished.
		m.final = true
		if err := m.markAll(); err != nil {
			return res, err
		}
		return res, e.gcFinish(ctx, m, opts, res)
	}
	// 2. Lock.
	wait := opts.Wait
	if wait <= 0 {
		wait = DefaultGCWait
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	lock, err := e.s.LockGCExclusive(wctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return res, ErrGCBusy
		}
		return res, err
	}
	locked := time.Now()
	defer func() {
		lock.Release()
		res.Locked = time.Since(locked)
	}()
	if err := e.atStep("gc-locked"); err != nil {
		return res, err
	}
	// 3. Catch up.
	m.locked = true
	if err := m.markAll(); err != nil {
		return res, err
	}
	return res, e.gcFinish(ctx, m, opts, res)
}

// gcFinish runs the rest of GC from a marker caught up: the checks, the
// blob listing and the missing blobs, then (unless a dry run) the
// durability barrier and the sweep.
func (e *Engine) gcFinish(ctx context.Context, m *gcMarker, opts GCOptions, res *GCResult) error {
	if err := m.check(); err != nil {
		return err
	}
	l, err := e.listBlobs()
	if err != nil {
		return err
	}
	var missing []gcKey
	for k := range m.marks {
		if !l.blobs[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		// Named by something deleted since (whose blob another gc
		// took), or damage: mark again from what is there now.
		want := map[gcKey]bool{}
		for _, k := range missing {
			want[k] = true
		}
		m2 := e.newGCMarker(m.locked, want)
		if err := m2.markAll(); err != nil {
			return err
		}
		if err := m2.check(); err != nil {
			return err
		}
		m, res.Remarked = m2, true
		required := false
		for _, k := range slices.SortedFunc(maps.Keys(want), func(a, b gcKey) int { return strings.Compare(a.String(), b.String()) }) {
			flag := m.marks[k]
			if flag == 0 || l.blobs[k] {
				continue
			}
			res.Missing = append(res.Missing, m.found[k]...)
			if flag&gcRequired != 0 {
				required = true
			} else {
				m.warnings = append(m.warnings, fmt.Sprintf("blob %s, named only by a stat cache, is missing: the next sync reads the file again", k))
			}
		}
		if required {
			e.gcCount(m, l, res)
			return gcDamage("%d blobs that history or a checkout needs are missing (see missing)", countRequired(m, res.Missing))
		}
	}
	e.gcCount(m, l, res)
	var cands []gcKey
	now := e.now()
	for k := range l.blobs {
		if m.marks[k] != 0 {
			continue
		}
		if opts.Grace > 0 {
			st, err := os.Lstat(e.blobPath(k))
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return err
			}
			if now.Sub(st.ModTime()) < opts.Grace {
				res.KeptByGrace++
				continue
			}
		}
		cands = append(cands, k)
	}
	slices.SortFunc(cands, func(a, b gcKey) int { return strings.Compare(a.String(), b.String()) })
	if opts.DryRun {
		for _, k := range cands {
			if st, err := os.Lstat(e.blobPath(k)); err == nil {
				res.Removed++
				res.RemovedBytes += st.Size()
			}
		}
		res.TempRemoved = len(l.temps)
		return nil
	}
	if err := e.atStep("gc-caught-up"); err != nil {
		return err
	}
	// 4. Make the state durable.
	if err := e.gcSyncFolders(); err != nil {
		return err
	}
	if err := e.atStep("gc-synced"); err != nil {
		return err
	}
	// 5. Sweep.
	changed := map[string]bool{}
	for _, k := range cands {
		p := e.blobPath(k)
		st, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.Remove(p); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		changed[filepath.Dir(p)] = true
		res.Removed++
		res.RemovedBytes += st.Size()
		if res.Removed == 1 {
			if err := e.atStep("gc-swept-one"); err != nil {
				return err
			}
		}
	}
	for _, p := range l.temps {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		changed[filepath.Dir(p)] = true
		res.TempRemoved++
	}
	for _, d := range slices.Sorted(maps.Keys(changed)) {
		if err := store.SyncDir(d); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func countRequired(m *gcMarker, missing []MissingBlob) int {
	n := 0
	seen := map[string]bool{}
	for _, mb := range missing {
		k, _ := gcKeyOf(mb.Hash)
		if !seen[mb.Hash] && m.marks[k]&gcRequired != 0 {
			seen[mb.Hash] = true
			n++
		}
	}
	return n
}

// gcCount fills in what the marker read and the listing holds.
func (e *Engine) gcCount(m *gcMarker, l *gcListing, res *GCResult) {
	res.Worktrees, res.Tombstones, res.Checkouts, res.PendingSyncs = 0, 0, len(m.cos), 0
	for _, gw := range m.wts {
		if gw.w.Tombstone {
			res.Tombstones++
		} else {
			res.Worktrees++
		}
	}
	for _, co := range m.cos {
		if co.pending {
			res.PendingSyncs++
		}
	}
	res.Blobs = len(l.blobs)
	res.Referenced = 0
	for k := range l.blobs {
		if m.marks[k] != 0 {
			res.Referenced++
		}
	}
	res.Warnings = append(append(res.Warnings, m.warnings...), l.warns...)
}

// gcSyncFolders fsyncs worktrees/, checkouts/ and every worktree folder,
// so no rename a dead writer left unsynced can come back after a power
// loss, with references to blobs gc deleted.
func (e *Engine) gcSyncFolders() error {
	root := e.s.Root()
	for _, d := range []string{"worktrees", "checkouts"} {
		if err := store.SyncDir(filepath.Join(root, d)); err != nil {
			return err
		}
	}
	ents, err := os.ReadDir(filepath.Join(root, "worktrees"))
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if ent.IsDir() {
			if err := store.SyncDir(filepath.Join(root, "worktrees", ent.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
