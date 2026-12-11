package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// Checkout kinds.
const (
	// CheckoutManaged is a Git clone of the project that Pairtree made and
	// filled with the worktree's files.
	CheckoutManaged = "managed"
	// CheckoutAdopted is an existing folder that Pairtree took on as it
	// was, without writing to it.
	CheckoutAdopted = "adopted"
)

// PairtreeDir is Pairtree's folder inside a project or checkout. Managed
// checkouts live in <project>/.pairtree/worktrees/<name>.
const PairtreeDir = ".pairtree"

// CheckoutRef is a worktree's entry for one of its checkouts, in
// worktree.json. The list of these is the record of which checkouts exist
// (see Checkout). A checkout's path never changes, so it is kept here
// too: finding the checkout at a folder reads no checkout record.
type CheckoutRef struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// Synced is the state a checkout last agreed on with its worktree: the
// worktree's manifest after record Seq, and the files its conflicts'
// disk forms wrote. Paths where the files on disk differ from View()
// are local changes; paths where the worktree's head differs from
// Manifest are remote changes.
type Synced struct {
	Seq      int64    `json:"seq"`
	Manifest Manifest `json:"manifest"`
	// Disk holds, for each path the disk form of one of Manifest's
	// conflicts wrote, the entry written and the conflict it belongs to.
	// A scan compares the disk with these, so a conflict's files are
	// never taken for new ones. Records written before conflicts
	// existed have none.
	Disk map[string]DiskEntry `json:"disk,omitempty"`
	// Awaiting holds, for each submodule path where the checkout doesn't
	// show what the files the worktree gives it have there, the commit
	// it was last observed to have ("" for no submodule): a sync never
	// switches a submodule, so the path awaits the person. See
	// docs/DESIGN.md, "Submodules". Commit ids only: no blob.
	Awaiting map[string]string `json:"awaiting,omitempty"`
}

// View returns the files the checkout held after its last sync: the
// manifest's entries that aren't conflicts, the disk entries, and the
// submodules it awaits as last observed.
func (s Synced) View() Manifest {
	out := make(Manifest, len(s.Manifest)+len(s.Disk))
	for p, ent := range s.Manifest {
		if ent.Type != TypeConflict {
			out[p] = ent
		}
	}
	for p, d := range s.Disk {
		out[p] = d.Entry
	}
	for p, oid := range s.Awaiting {
		if oid == "" {
			delete(out, p)
		} else {
			out[p] = Gitlink(oid)
		}
	}
	return out
}

// newSynced returns the last-synced state of a checkout that holds the
// worktree's state m after record seq, conflicts in their disk form.
func newSynced(seq int64, m Manifest) Synced {
	_, owned := diskFiles(m)
	return Synced{Seq: seq, Manifest: m, Disk: owned}
}

// Pending is an unfinished sync transaction's plan, saved in the checkout
// record before its batch is appended. See docs/DESIGN.md, "Sync
// transactions" and "Displacement".
type Pending struct {
	// Batch is the id of the batch the sync appends to edits.jsonl. It
	// may hold no edits (only its batch_end), so recovery always has a
	// batch to look for.
	Batch string `json:"batch"`
	// Synced is the checkout's last-synced state once the transaction
	// finishes: the worktree's state after the batch.
	Synced Synced `json:"synced"`
	// Ops are the writeback's operations, in the order they run:
	// removals deepest first, then creations shallowest first.
	Ops []PendingOp `json:"ops"`
	// Folders are the folders the operations empty, deepest first. They
	// are removed with rmdir after the removals, before the creations,
	// and stay if they still hold anything (an ignored file, say).
	Folders []string `json:"folders,omitempty"`
	// Rescued are the rescue slots whose saves this sync records, as
	// "<batch>/<slot>" below .pairtree/rescued/. They are deleted only
	// when it finishes.
	Rescued []string `json:"rescued,omitempty"`
	// Kept are rescue slots holding saves to conflicted paths, which
	// no sync records: the writeback marks each with a kept file, and
	// they stay for the person to deal with.
	Kept []string `json:"kept,omitempty"`
}

// PendingOp is one file or symlink path the writeback changes: operation
// N displaces whatever is at Path into its own slot,
// .pairtree/displaced/<batch>/<N>, and installs To there. From is the
// entry on disk the plan expects to displace; a displaced entry that
// isn't From was saved during the sync and is rescued. nil is absent: a
// removal has no To, and a creation no From.
type PendingOp struct {
	N    int    `json:"n"`
	Path string `json:"path"`
	From *Entry `json:"from"`
	To   *Entry `json:"to"`
	// Keep marks the rescue of anything else displaced kept: the path
	// is conflicted, so what the person saved there is never recorded.
	Keep bool `json:"keep,omitempty"`
}

// Cleanup is what finished syncs left to delete in a checkout.
type Cleanup struct {
	// Displaced are batches whose folders in .pairtree/displaced/ go.
	Displaced []string `json:"displaced,omitempty"`
	// Rescued are rescue slots, "<batch>/<slot>" below
	// .pairtree/rescued/, whose saves are recorded.
	Rescued []string `json:"rescued,omitempty"`
}

// StatCache remembers, for the files a sync read, the lstat facts that
// identify a file's contents without reading it again, and their hash. It
// is kept in the checkout record, saved when a sync finishes, and dropped
// by recovery. A file whose stat still matches is not read again unless it
// may have changed within the timestamps' resolution (the racy-Git rule):
// its modification or change time is not older than Start, the time the
// sync that cached it started, less RacyMargin.
type StatCache struct {
	Start time.Time           `json:"start"`
	Files map[string]FileStat `json:"files"`
}

// FileStat is a cached file: what lstat said, and the hash and mode of
// the contents read.
type FileStat struct {
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"` // nanoseconds since the epoch
	Ctime int64  `json:"ctime"`
	Ino   uint64 `json:"ino"`
	Dev   uint64 `json:"dev"`
	Perm  uint32 `json:"perm"`
	Hash  string `json:"hash"`
}

// Checkout is a worktree materialized as real files: checkouts/<id>.json.
//
// The record is written before its worktree lists it, and only the
// worktree's list (Worktree.Checkouts, under the worktree's lock) says that
// it exists: a record that no worktree lists is a mount that never
// finished. Worktree and Path never change.
type Checkout struct {
	ID       string `json:"id"`
	Worktree string `json:"worktree"`
	// Path is the checkout's folder: absolute, with symbolic links
	// resolved.
	Path string `json:"path"`
	Kind string `json:"kind"`
	// Synced is the last-synced state.
	Synced Synced `json:"synced"`
	// Pending is an unfinished sync, or nil.
	Pending *Pending `json:"pending"`
	// Stat caches what the last sync read; nil until a sync finishes.
	Stat *StatCache `json:"stat,omitempty"`
	// Cleanup lists what finished syncs left to delete: their
	// displacement slots and the rescue slots they consumed. A listed
	// rescue slot is never read again, and only listed slots are
	// deleted. The next sync deletes them, durably, before it clears the
	// list; the list may name slots already deleted (batch ids are never
	// reused, so that is harmless).
	Cleanup *Cleanup `json:"cleanup,omitempty"`
	// Commit is the commit HEAD pointed at when a sync last looked for
	// new commits: until HEAD moves, there are none. See recordCommits.
	Commit string `json:"commit,omitempty"`
	// HeadLog is a hash of HEAD's newest reflog entry when a sync saved
	// Commit, if that entry moved HEAD to Commit: where the next move's
	// proof starts. See docs/DESIGN.md, "Checked-out commits".
	HeadLog string    `json:"head_log,omitempty"`
	Created time.Time `json:"created"`
}

// Checkout reads the checkout record with the given ID. It doesn't check
// that the checkout's worktree lists it.
func (e *Engine) Checkout(id string) (*Checkout, error) {
	if !store.HasPrefix(id, store.PrefixCheckout) {
		return nil, fmt.Errorf("%q is not a checkout ID (like co_3f8h2n5r0b6d)", id)
	}
	path, err := e.s.CheckoutPath(id)
	if err != nil {
		return nil, err
	}
	var c Checkout
	if err := store.ReadJSON(path, &c); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("checkout %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	if c.ID != id {
		return nil, fmt.Errorf("%s names checkout %q", path, c.ID)
	}
	for _, sy := range []*Synced{&c.Synced, pendingSynced(c.Pending)} {
		if sy == nil {
			continue
		}
		for p, oid := range sy.Awaiting {
			if err := CheckPath(p); err != nil {
				return nil, fmt.Errorf("%s: awaiting: %w", path, err)
			}
			if oid != "" && !ValidOID(oid) {
				return nil, fmt.Errorf("%s: awaiting %q at %s, not a commit id", path, oid, p)
			}
		}
	}
	return &c, nil
}

func pendingSynced(p *Pending) *Synced {
	if p == nil {
		return nil
	}
	return &p.Synced
}

// Checkouts returns the records of the checkouts the worktree lists, in
// the order they were mounted.
func (e *Engine) Checkouts(w *Worktree) ([]Checkout, error) {
	out := make([]Checkout, 0, len(w.Checkouts))
	for _, ref := range w.Checkouts {
		c, err := e.Checkout(ref.ID)
		if err != nil {
			return nil, fmt.Errorf("worktree %s lists checkout %s: %w", w.ID, ref.ID, err)
		}
		if c.Worktree != w.ID || c.Path != ref.Path {
			return nil, fmt.Errorf("worktree %s lists checkout %s at %s, but its record says worktree %s at %s",
				w.ID, ref.ID, ref.Path, c.Worktree, c.Path)
		}
		out = append(out, *c)
	}
	return out, nil
}

// CheckoutAt returns the worktree and checkout whose folder is path, which
// must be absolute with symbolic links resolved, or ErrNotFound.
func (e *Engine) CheckoutAt(path string) (*Worktree, *CheckoutRef, error) {
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, nil, err
	}
	for i := range wts {
		for _, ref := range wts[i].Checkouts {
			if ref.Path == path {
				return &wts[i], &ref, nil
			}
		}
	}
	return nil, nil, fmt.Errorf("checkout at %s: %w", path, ErrNotFound)
}

// WorktreeLocks returns the locks a command needs to work on every
// checkout of the given worktrees: each worktree's lock and the lock of
// each checkout it lists. Checkouts are listed and unlisted only under the
// worktree's lock, so a store.WithLocks plan built on it sees a checkout
// mounted while it waited.
func (e *Engine) WorktreeLocks(ids ...string) ([]store.LockKey, error) {
	var keys []store.LockKey
	for _, id := range ids {
		w, err := e.Worktree(id)
		if err != nil {
			return nil, err
		}
		keys = append(keys, store.WorktreeLock(id))
		for _, ref := range w.Checkouts {
			keys = append(keys, store.CheckoutLock(ref.ID))
		}
	}
	return store.SortLockKeys(keys), nil
}

// MountOptions say what Mount does.
type MountOptions struct {
	// Worktree is the worktree's ID.
	Worktree string
	// Dir is the checkout's folder. "" means a managed checkout in
	// <project>/.pairtree/worktrees/<name>: <name> is the worktree's ID,
	// or the new checkout's ID if that folder is taken.
	Dir string
	// Existing adopts Dir, the top level of a Git repository of the same
	// project, as it is, without writing to it.
	Existing bool
	// Output receives the prepare script's output. nil discards it.
	Output io.Writer
	// fresh is set by AdoptFolder, which holds Dir's folder lock: the
	// worktree must be as its create left it (see errAdoptTaken), owned
	// by owner (a `workspace add --fork`'s fork), else by no one.
	fresh bool
	owner string
}

// Mounted is the result of Mount.
type Mounted struct {
	ID       string `json:"id"`
	Worktree string `json:"worktree"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	// Seq is the worktree record the checkout's last-synced state is at.
	Seq      int64 `json:"seq"`
	Files    int   `json:"files"`
	Symlinks int   `json:"symlinks"`
	// Cloned counts the files cloned from other checkouts (see DESIGN.md,
	// "Cloned files") rather than written; Files counts them too.
	Cloned int `json:"cloned,omitempty"`
	// Linked lists the paths symlinked to the project's copies.
	Linked []string `json:"linked,omitempty"`
	// Conflicts are the worktree's unresolved conflicts, written in
	// their disk form.
	Conflicts []string `json:"conflicts,omitempty"`
	// JJ says the checkout is a jj repository colocated with its Git
	// repository, as the project is.
	JJ bool `json:"jj,omitempty"`
	// Prepare is the prepare script that ran, relative to the project.
	Prepare string `json:"prepare,omitempty"`
	// Warnings are problems that didn't stop the mount.
	Warnings []string `json:"warnings,omitempty"`
}

// ErrSetup is wrapped by the error Mount returns, together with a result,
// when the checkout was made and listed but its prepare script failed.
// The checkout exists and can be synced.
var ErrSetup = errors.New("setting up the checkout failed")

// ErrDirNotEmpty is returned for a managed checkout's folder that already
// holds something.
var ErrDirNotEmpty = errors.New("exists and is not empty; pass an empty or new folder, or --existing-checkout to adopt it as it is")

// Mount makes a checkout of a worktree.
//
// A managed checkout (the default) is a new Git clone of the project
// folder in opts.Dir, which must be absent or empty. The clone keeps the
// project's remotes under their names, fetching from and pushing to where
// they do in the project, and gets a
// remote named local that points at the project folder. Its HEAD is
// detached at the worktree's base commit, with the base commit's tree as
// its index (or unborn, for a worktree without one), and its files are
// exactly the worktree head's manifest. Pairtree's generated folders
// (ExcludeLines) are added to .git/info/exclude in the project and the
// clone (the clone's starts as a copy of the project's). The ignored files the project's
// .pairtree/linked (else .agents/linked) lists are symlinked to the
// project's copies. A project that is a jj repository colocated with its
// Git repository gets a jj checkout too (jjFor, setupJJ), if jj is on
// PATH and new enough. All this happens in a staging folder that is renamed
// into place, which fails if the folder isn't empty by then; a failure
// before that removes only the staging folder. The record is then
// published, and the project's .pairtree/prepare (else .agents/prepare)
// runs in the checkout holding only the checkout's lock: if it fails,
// Mount returns the result and an error wrapping ErrSetup.
//
// Adopting (opts.Existing) writes nothing to opts.Dir, which must be the
// top level of a Git repository of the worktree's project: anything there
// that differs from the worktree's head becomes a local change on the
// first sync.
//
// Either way the checkout's last-synced state is the worktree's head, and
// the record is written under the checkout's, worktree's and project's
// locks and published by listing it in worktree.json.
func (e *Engine) Mount(ctx context.Context, opts MountOptions) (*Mounted, error) {
	w, err := e.Worktree(opts.Worktree)
	if err != nil {
		return nil, err
	}
	if w.Tombstone {
		return nil, fmt.Errorf("worktree %s: %w", w.ID, ErrNotFound)
	}
	p, err := e.Project(w.Project)
	if err != nil {
		return nil, err
	}
	if opts.Existing {
		if opts.Dir == "" {
			return nil, errors.New("--existing-checkout needs the folder to adopt")
		}
		return e.adopt(ctx, w, opts.Dir, opts.fresh, opts.owner)
	}
	return e.mountManaged(ctx, w, p, opts)
}

// lockedWorktree re-reads the worktree and its head under its lock.
func (e *Engine) lockedWorktree(id string) (*Worktree, *State, error) {
	w, err := e.Worktree(id)
	if err != nil {
		return nil, nil, err
	}
	if w.Tombstone {
		return nil, nil, fmt.Errorf("worktree %s: %w", id, ErrNotFound)
	}
	st, err := e.Head(id)
	if err != nil {
		return nil, nil, err
	}
	return w, st, nil
}

// errAdoptTaken is returned by an AdoptFolder's mount for a worktree
// that something else took up since its create: an owner, a checkout, a
// pending owner event, a revert holding it, or records (edits, a merge)
// that moved its head past the folder's files.
var errAdoptTaken = errors.New("was taken up since the adopt created it")

// adopt adopts dir as a checkout of w. Unless fresh (an AdoptFolder,
// which holds it already), it takes dir's folder lock with the others,
// so it never races an adopt of the same folder.
func (e *Engine) adopt(ctx context.Context, w *Worktree, dir string, fresh bool, owner string) (*Mounted, error) {
	repo, err := gitx.Open(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("adopting %s: %w", dir, err)
	}
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return nil, err
	}
	look, err := e.lookupProject(root, remotes)
	if err != nil {
		return nil, err
	}
	if !look.Member(w.Project) {
		return nil, fmt.Errorf("%s belongs to project %s (%s %s), not to worktree %s's project %s",
			repo.Dir, look.listMembers(), look.Kind, look.describe(), w.ID, w.Project)
	}
	co := Checkout{ID: store.NewID(store.PrefixCheckout), Worktree: w.ID, Path: repo.Dir, Kind: CheckoutAdopted}
	keys := []store.LockKey{store.CheckoutLock(co.ID), store.WorktreeLock(w.ID), store.ProjectLock(w.Project)}
	if !fresh {
		keys = append(keys, store.FolderLock(store.FolderKey(co.Path)))
	}
	held, err := e.s.Lock(ctx, keys...)
	if err != nil {
		return nil, err
	}
	defer held.Release()
	w, st, err := e.lockedWorktree(w.ID)
	if err != nil {
		return nil, err
	}
	if err := e.checkPathFree(co.Path); err != nil {
		return nil, err
	}
	if !fresh {
		// AdoptFolder checked it under the same folder lock.
		if err := e.checkNotRemoving(co.Path, false); err != nil {
			return nil, err
		}
	}
	if fresh && (w.Owner != owner || len(w.Checkouts) > 0 || w.PendingEvent != nil || w.Handover != nil || w.ReservedBy != "" || st.Seq != 0) {
		return nil, fmt.Errorf("worktree %s %w", w.ID, errAdoptTaken)
	}
	// Nothing is written, so no conflict's disk form is on disk yet: the
	// record leaves the conflicts out, so the first sync sees them as the
	// worktree's changes, writes them, and moves aside (keeps) whatever
	// of the folder's own is in their way.
	co.Synced = Synced{Seq: st.Seq, Manifest: Manifest{}}
	for p, ent := range st.Manifest {
		if ent.Type != TypeConflict {
			co.Synced.Manifest[p] = ent
		}
	}
	if err := e.register(ctx, w, &co); err != nil {
		return nil, err
	}
	// An interrupted adopt's intent, if any, is settled by the next
	// adopt or SessionStart here (see SettleAdopt).
	return &Mounted{ID: co.ID, Worktree: w.ID, Path: co.Path, Kind: co.Kind, Seq: st.Seq, Conflicts: conflictPaths(st.Manifest)}, nil
}

// checkPathFree refuses a folder that is already a checkout.
func (e *Engine) checkPathFree(path string) error {
	w, ref, err := e.CheckoutAt(path)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	return fmt.Errorf("%s is already checkout %s of worktree %s", path, ref.ID, w.ID)
}

// register writes the checkout's record and publishes it by listing it in
// its worktree. The caller holds the checkout's and worktree's locks and
// read w under them.
//
// A record is never removed on failure: a write that fails may still have
// landed (the rename done, the folder sync failed), so a worktree.json
// that lists the checkout always has its record. A record no worktree
// lists is ignored.
func (e *Engine) register(ctx context.Context, w *Worktree, co *Checkout) error {
	co.Created = e.now()
	recPath, err := e.s.CheckoutPath(co.ID)
	if err != nil {
		return err
	}
	wtPath, err := e.worktreePath(w.ID, WorktreeFile)
	if err != nil {
		return err
	}
	if err := e.atStep("record"); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.s.WriteJSON(recPath, co); err != nil {
		return err
	}
	if err := e.atStep("register"); err != nil {
		return err
	}
	if err := e.checkNoRemoveAbove(co.Path); err != nil {
		return err
	}
	listed := *w
	listed.Checkouts = append(slices.Clone(w.Checkouts), CheckoutRef{ID: co.ID, Path: co.Path})
	if err := e.s.WriteJSON(wtPath, &listed); err != nil {
		return err
	}
	*w = listed
	return nil
}

// projectFolder returns the folder to clone a worktree's project from: the
// folder the worktree was recorded from, else the project's latest folder,
// whichever is still the top level of a repository of the project.
func (e *Engine) projectFolder(ctx context.Context, w *Worktree, p *Project) (*gitx.Repo, []gitx.Remote, error) {
	var errs []error
	for i, dir := range []string{w.Repo, p.Root} {
		if i == 1 && dir == w.Repo {
			break
		}
		repo, err := gitx.Open(ctx, dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		remotes, err := repo.Remotes(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		root, err := ProjectRoot(ctx, repo)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// A worktree recorded in a linked worktree of a repository
		// without remotes before linked worktrees shared their main's
		// project has the linked folder's identity.
		inRoot, err := e.memberAt(root, remotes, w.Project)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		inDir := inRoot
		if !inRoot && root != repo.Dir {
			if inDir, err = e.memberAt(repo.Dir, remotes, w.Project); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if !inRoot && !inDir {
			errs = append(errs, fmt.Errorf("%s is no longer a repository of project %s", repo.Dir, w.Project))
			continue
		}
		if root != repo.Dir {
			// Managed checkouts go in the main working copy, never in a
			// workspace, which `workspace remove` deletes.
			main, err := gitx.Open(ctx, root)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if remotes, err = main.Remotes(ctx); err != nil {
				errs = append(errs, err)
				continue
			}
			repo = main
		}
		return repo, remotes, nil
	}
	return nil, nil, fmt.Errorf("can't find worktree %s's project folder: %w", w.ID, errors.Join(errs...))
}

func (e *Engine) mountManaged(ctx context.Context, w *Worktree, p *Project, opts MountOptions) (*Mounted, error) {
	proj, remotes, err := e.projectFolder(ctx, w, p)
	if err != nil {
		return nil, err
	}
	// An unsafe linked list refuses the mount before anything is written.
	linkedFile, linked, err := readLinked(proj.Dir)
	if err != nil {
		return nil, err
	}
	co := Checkout{ID: store.NewID(store.PrefixCheckout), Worktree: w.ID, Kind: CheckoutManaged}
	coLock := store.CheckoutLock(co.ID)
	held, err := e.s.Lock(ctx, coLock, store.WorktreeLock(w.ID), store.ProjectLock(w.Project))
	if err != nil {
		return nil, err
	}
	defer held.Release()
	w, st, err := e.lockedWorktree(w.ID)
	if err != nil {
		return nil, err
	}
	res := &Mounted{ID: co.ID, Worktree: w.ID, Kind: co.Kind, Seq: st.Seq}
	// Conflicts in their disk form, every checkout alike. Paths spelled
	// alike but for letter case, the conflicts' other sides included,
	// refuse the mount once the staging folder shows the file system
	// ignores case, as they refuse a sync.
	files, owned := diskFiles(st.Manifest)
	collision := checkCaseCollisions(files, againMount)
	if collision == nil {
		collision = checkTheirsCollisions(files, st.Manifest, againMount)
	}

	// A jj project's checkout is a jj repository too, if it can be.
	jj, jjWarn, err := jjFor(ctx, proj, st.Manifest, w.BaseCommit, w.Gitlinks)
	if err != nil {
		return nil, err
	}
	if jjWarn != "" {
		res.Warnings = append(res.Warnings, jjWarn)
	}

	// Excluded before a checkout's folder appears below the project.
	if _, err := EnsureExcluded(ctx, proj); err != nil {
		return nil, fmt.Errorf("excluding Pairtree's generated folders in %s: %w", proj.Dir, err)
	}
	dir := opts.Dir
	if dir == "" {
		dir, err = e.defaultDir(proj.Dir, w.ID, co.ID)
		if err != nil {
			return nil, err
		}
	}
	co.Path, err = checkoutTarget(dir)
	if err != nil {
		return nil, err
	}
	res.Path = co.Path
	if err := e.checkPathFree(co.Path); err != nil {
		return nil, err
	}
	if err := checkExcludedIn(ctx, proj, co.Path); err != nil {
		return nil, err
	}

	// Everything is made in a staging folder this mount creates, and so
	// owns: a failure removes only that. It is moved into place with a
	// rename that fails if the target holds anything, so nothing anyone
	// else put there is ever replaced or removed.
	staging, err := stagingDir(proj.Dir, co)
	if err != nil {
		return nil, err
	}
	// Made with the umask's permissions, which the checkout gets unless
	// it replaces a folder, whose permissions it keeps. Until then only
	// the owner can look inside.
	if err := os.Mkdir(staging, 0o777); err != nil {
		return nil, err
	}
	placed := false
	defer func() {
		if !placed {
			os.RemoveAll(staging)
		}
	}()
	// The permissions mkdir gave: what a cloned file's are made from.
	stagingSt, err := os.Stat(staging)
	if err != nil {
		return nil, err
	}
	umasked := stagingSt.Mode().Perm()
	perm, err := stagingPerm(staging, co.Path)
	if err != nil {
		return nil, err
	}
	if collision != nil && foundInOtherCase(staging) {
		return nil, fmt.Errorf("can't mount worktree %s at %s: %w", w.ID, co.Path, collision)
	}
	if err := os.Chmod(staging, 0o700); err != nil {
		return nil, err
	}
	if err := checkExcludedIn(ctx, proj, staging); err != nil {
		return nil, err
	}
	if err := e.atStep("clone"); err != nil {
		return nil, err
	}
	clone, err := gitx.Clone(ctx, proj.Dir, staging)
	if err != nil {
		return nil, err
	}
	warn, err := setupClone(ctx, clone, proj, remotes, w)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, warn...)
	if err := e.atStep("materialize"); err != nil {
		return nil, err
	}
	cl := e.newCloner(w, proj.Dir, files, umasked)
	res.Files, res.Symlinks, res.Cloned, err = e.materialize(ctx, clone.Dir, files, owned, cl)
	if err != nil {
		return nil, err
	}
	if err := e.writeConflicts(clone.Dir, st.Manifest); err != nil {
		return nil, err
	}
	res.Conflicts = conflictPaths(st.Manifest)
	if err := e.atStep("submodules"); err != nil {
		return nil, err
	}
	warn, err = e.setupSubmodules(ctx, clone, proj, w, files)
	if err != nil {
		return nil, fmt.Errorf("setting up submodules: %w", err)
	}
	res.Warnings = append(res.Warnings, warn...)
	// Links are made and checked before the checkout is published, so
	// one Git doesn't ignore never survives in a checkout.
	if err := e.atStep("link"); err != nil {
		return nil, err
	}
	res.Linked, err = link(ctx, proj, clone, linkedFile, linked, files, &res.Warnings)
	if err != nil {
		return nil, fmt.Errorf("linking the files %s lists: %w", linkedFile, err)
	}
	if jj != nil {
		if err := e.atStep("jj"); err != nil {
			return nil, err
		}
		warn, err := e.setupJJ(ctx, jj, proj, clone, remotes)
		if err != nil {
			return nil, fmt.Errorf("making the checkout a jj repository: %w", err)
		}
		res.Warnings = append(res.Warnings, warn...)
		res.JJ = true
	}
	if err := e.atStep("place"); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Chmod(staging, perm); err != nil {
		return nil, err
	}
	// rename(2), unlike os.Rename, replaces an empty folder, and only an
	// empty one.
	if err := syscall.Rename(staging, co.Path); err != nil {
		if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOTDIR) {
			return nil, fmt.Errorf("%s %w", co.Path, ErrDirNotEmpty)
		}
		return nil, &os.LinkError{Op: "rename", Old: staging, New: co.Path, Err: err}
	}
	placed = true
	if jj != nil {
		res.Warnings = append(res.Warnings, placedJJ(ctx, jj, co.Path)...)
	}
	if err := store.SyncDir(filepath.Dir(co.Path)); err != nil {
		return nil, fmt.Errorf("%w; the checkout's files were left at %s, unregistered: remove them before mounting there again", err, co.Path)
	}
	co.Synced = newSynced(st.Seq, st.Manifest)
	if err := e.register(ctx, w, &co); err != nil {
		return nil, fmt.Errorf("%w; the checkout's files were left at %s, unregistered unless worktree %s lists %s: remove them before mounting there again",
			err, co.Path, w.ID, co.ID)
	}

	// The checkout exists. Prepare runs holding only its lock, so a long
	// prepare doesn't hold up the worktree's other checkouts, and no
	// sync of this one starts before it ends.
	if err := held.Retain(coLock); err != nil {
		return res, fmt.Errorf("checkout %s was created at %s, but %w: %w", co.ID, co.Path, ErrSetup, err)
	}
	if err := e.prepare(ctx, &co, proj, opts.Output, res); err != nil {
		return res, fmt.Errorf("checkout %s was created at %s, but %w: %w", co.ID, co.Path, ErrSetup, err)
	}
	return res, nil
}

// defaultDir returns <project>/.pairtree/worktrees/<worktree ID>, or
// <checkout ID> instead if that folder is taken: anything but absent or
// an empty folder, or already a checkout.
func (e *Engine) defaultDir(project, wt, co string) (string, error) {
	base := filepath.Join(project, PairtreeDir, "worktrees")
	cand := filepath.Join(base, wt)
	real, err := checkoutTarget(cand)
	if errors.Is(err, ErrDirNotEmpty) {
		return filepath.Join(base, co), nil
	}
	if err != nil {
		return "", err
	}
	if _, _, err := e.CheckoutAt(real); errors.Is(err, ErrNotFound) {
		return cand, nil
	} else if err != nil {
		return "", err
	}
	return filepath.Join(base, co), nil
}

// checkoutTarget returns the absolute path, with symbolic links resolved,
// that a managed checkout in dir goes to. dir must be absent or an empty
// folder (or a link to one), else the error wraps ErrDirNotEmpty. Missing
// folders above it are created. Nothing that isn't a folder is opened, so
// a FIFO can't block it.
func checkoutTarget(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lerr := os.Lstat(abs); lerr == nil {
			return "", fmt.Errorf("%s is a dangling symbolic link: %w", abs, ErrDirNotEmpty)
		}
		parent := filepath.Dir(abs)
		if err := mkdirAllDurable(parent); err != nil {
			return "", err
		}
		realParent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			return "", err
		}
		return filepath.Join(realParent, filepath.Base(abs)), nil
	}
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a folder: %w", abs, ErrDirNotEmpty)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(real, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if len(names) > 0 {
		return "", fmt.Errorf("%s %w", abs, ErrDirNotEmpty)
	}
	return real, nil
}

// stagingDir returns the folder a managed checkout is built in before it
// is renamed onto co.Path. It must be on the same file system as co.Path,
// and for a checkout inside the project Git must ignore it there (the
// caller checks), so a staging folder, or one a killed mount left behind,
// never shows in the project. Outside the project it is next to co.Path.
// Inside, it is in the project's .pairtree/staging, unless that is on
// another file system (co.Path is below a mount point); then it is next
// to co.Path too.
func stagingDir(project string, co Checkout) (string, error) {
	parent := filepath.Dir(co.Path)
	sibling := filepath.Join(parent, "."+filepath.Base(co.Path)+".pairtree-"+co.ID)
	rel, err := filepath.Rel(project, co.Path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return sibling, nil
	}
	dir := filepath.Join(project, PairtreeDir, "staging")
	if err := mkdirAllDurable(dir); err != nil {
		return "", err
	}
	same, err := sameFileSystem(dir, parent)
	if err != nil {
		return "", err
	}
	if !same {
		return sibling, nil
	}
	return filepath.Join(dir, co.ID), nil
}

// sameFileSystem reports whether the folders a and b are on the same file
// system, so a rename can move an entry from one to the other.
func sameFileSystem(a, b string) (bool, error) {
	sa, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	da, ok1 := sa.Sys().(*syscall.Stat_t)
	db, ok2 := sb.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return false, fmt.Errorf("can't tell which file system %s and %s are on", a, b)
	}
	return da.Dev == db.Dev, nil
}

// stagingPerm returns the permissions the checkout's folder gets: those
// of the empty folder at target if there is one, else those that staging,
// just made, got from the umask.
func stagingPerm(staging, target string) (fs.FileMode, error) {
	st, err := os.Stat(target)
	if errors.Is(err, fs.ErrNotExist) {
		st, err = os.Stat(staging)
	}
	if err != nil {
		return 0, err
	}
	return st.Mode().Perm(), nil
}

// checkExcludedIn refuses a checkout folder inside the project that Git
// wouldn't ignore there despite the exclude line (a later "!" pattern,
// say): the project would show it, and a broad add would take it in.
func checkExcludedIn(ctx context.Context, proj *gitx.Repo, path string) error {
	rel, err := filepath.Rel(proj.Dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	rel = filepath.ToSlash(rel)
	// Git decides by what is on disk whether a pattern ending in "/"
	// matches, so the folder must exist as one while it looks. One made
	// here is removed with rmdir, which removes only an empty folder.
	if err := os.Mkdir(path, 0o777); err == nil {
		defer os.Remove(path)
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	ignored, err := proj.Ignored(ctx, []string{rel})
	if err != nil {
		return err
	}
	if !ignored[rel] {
		return fmt.Errorf("Git doesn't ignore %s in %s, so the project would show the checkout: mount in .pairtree/worktrees/ (unless another ignore rule un-ignores it there), in a folder Git ignores, or outside the project", rel, proj.Dir)
	}
	return nil
}

// mkdirAllDurable creates dir and any missing parents, fsyncing the folder
// each new one is in.
func mkdirAllDurable(dir string) error {
	if _, err := os.Lstat(dir); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := mkdirAllDurable(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return store.SyncDir(parent)
}

// setupClone gives a new managed clone the project's remotes (with their
// push URLs) and remote-tracking branches, a remote named local for the
// project folder, the project's info/exclude, and a detached HEAD at the
// worktree's base commit with its tree as the index. A worktree without a
// base commit gets an unborn HEAD and an empty index.
func setupClone(ctx context.Context, clone, proj *gitx.Repo, remotes []gitx.Remote, w *Worktree) (warnings []string, err error) {
	hasLocal := false
	for _, r := range remotes {
		hasLocal = hasLocal || r.Name == "local"
	}
	// The clone's origin is the project folder: it becomes local, with
	// its remote-tracking branches (the project's own branches).
	if hasLocal {
		if err := clone.RemoveRemote(ctx, "origin"); err != nil {
			return nil, err
		}
		warnings = append(warnings, "the project has a remote named local, so the checkout keeps it and has no remote for the project folder")
	} else if err := clone.RenameRemote(ctx, "origin", "local"); err != nil {
		return nil, err
	}
	var refspecs []string
	for _, r := range remotes {
		// Where the project fetches from and pushes to, with every
		// rewrite rule it sees applied (its own config's too), as
		// explicit URLs and push URLs.
		urls, push, err := proj.RemoteURLs(ctx, r.Name)
		if err != nil {
			return nil, err
		}
		if len(urls) == 0 {
			return nil, fmt.Errorf("remote %s in %s has no URL", r.Name, proj.Dir)
		}
		if err := clone.AddRemote(ctx, r.Name, urls[0]); err != nil {
			return nil, err
		}
		for _, u := range urls[1:] {
			if err := clone.AddURL(ctx, r.Name, u); err != nil {
				return nil, err
			}
		}
		for _, u := range push {
			if err := clone.AddPushURL(ctx, r.Name, u); err != nil {
				return nil, err
			}
		}
		// The checkout's rewrite rules apply to those again; say so if
		// that sends it anywhere else.
		gotURLs, gotPush, err := clone.RemoteURLs(ctx, r.Name)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(gotURLs, urls) || !slices.Equal(gotPush, push) {
			// URLs can hold credentials: name the remote only.
			warnings = append(warnings, fmt.Sprintf("remote %s fetches from or pushes to other URLs in the checkout than in the project, because of URL rewrite rules; check git remote -v there",
				r.Name))
		}
		refspecs = append(refspecs, "+refs/remotes/"+r.Name+"/*:refs/remotes/"+r.Name+"/*",
			"^refs/remotes/"+r.Name+"/HEAD")
	}
	if len(refspecs) > 0 {
		if err := clone.Fetch(ctx, proj.Dir, refspecs...); err != nil {
			return nil, err
		}
	}

	// The project's own ignore rules hold in the clone too, so the same
	// files are ignored in both.
	src, err := proj.GitPath(ctx, "info/exclude")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(src)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		dst, err := clone.GitPath(ctx, "info/exclude")
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o777); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, data, 0o666); err != nil {
			return nil, err
		}
	}
	if _, err := EnsureExcluded(ctx, clone); err != nil {
		return nil, err
	}

	base := w.BaseCommit
	if base == "" {
		// A worktree recorded before the project had commits. If the
		// project has some now, HEAD moves to a new, unborn branch named
		// after the worktree, so that Git still sees no base.
		_, err := clone.Head(ctx)
		if errors.Is(err, gitx.ErrNoCommits) {
			return warnings, nil
		}
		if err != nil {
			return nil, err
		}
		if err := clone.SetUnborn(ctx, w.ID); err != nil {
			return nil, err
		}
		return warnings, nil
	}
	if ok, err := clone.HasCommit(ctx, base); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("the worktree's base commit %s is not in %s", base, proj.Dir)
	}
	if err := clone.DetachAt(ctx, base); err != nil {
		return nil, err
	}
	return warnings, nil
}
