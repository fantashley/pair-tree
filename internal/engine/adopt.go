package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// adoptIntent is an unfinished adopt's record, adopt/<key>.json: the
// folder and the ID of the worktree it records from it. It is written
// before the create and removed once the folder is a checkout, so an
// adopt that was interrupted in between is finished by the next one
// with the same worktree. See docs/DESIGN.md, "Adopting a folder".
type adoptIntent struct {
	Path     string `json:"path"`
	Worktree string `json:"worktree"`
	// Project is the project the adopt was given (--project), kept so a
	// retry makes the same choice; empty otherwise (and in an older
	// version's intent).
	Project string    `json:"project,omitempty"`
	Time    time.Time `json:"time"`
}

// Adopted is the result of AdoptFolder.
type Adopted struct {
	Worktree Worktree    `json:"worktree"`
	Checkout CheckoutRef `json:"checkout"`
	// Existing is true if the folder was a checkout already: another
	// adopt got there first.
	Existing bool `json:"existing,omitempty"`
	// Resumed is true if it finished an interrupted adopt, with the
	// worktree that one recorded.
	Resumed  bool     `json:"resumed,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// AdoptFolder adopts the top-level folder of the Git repository dir as
// a checkout of a worktree recorded from its working copy, as
// `worktree create --from-working-copy` and `worktree mount WT DIR
// --existing-checkout` would, unless it is a checkout already. It holds
// the folder's lock throughout (and an explicit mount of the folder takes
// it too), so of two adopts of one folder only one records a worktree,
// and the other returns its checkout (Existing). An adopt interrupted
// between the create and the mount left its intent: the next one
// finishes it with the same worktree, unless something else took that
// worktree up meanwhile (then it is left as it is, and the adopt starts
// afresh).
func (e *Engine) AdoptFolder(ctx context.Context, dir string) (*Adopted, error) {
	return e.AdoptFolderWith(ctx, dir, AdoptOptions{})
}

// AdoptOptions are AdoptFolderWith's options.
type AdoptOptions struct {
	// Project chooses the project among the repository's (docs/DESIGN.md,
	// "One repository, many spellings").
	Project string
}

// AdoptFolderWith is AdoptFolder with options.
func (e *Engine) AdoptFolderWith(ctx context.Context, dir string, opts AdoptOptions) (*Adopted, error) {
	// A folder that is a checkout already needs nothing of Git: an adopt
	// of it says so even if its repository can't be read just now.
	real, err := ResolveFolder(dir)
	if err != nil {
		return nil, err
	}
	if _, _, err := e.CheckoutAt(real); err == nil {
		if out, done, err := e.adoptedAt(ctx, real); err != nil || done {
			return out, err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	repo, err := gitx.Open(ctx, real)
	if err != nil {
		return nil, err
	}
	held, err := e.s.Lock(ctx, store.FolderLock(store.FolderKey(repo.Dir)))
	if err != nil {
		return nil, err
	}
	defer held.Release()
	return e.adoptHeld(ctx, repo, adoptAs{project: opts.Project})
}

// adoptAs is how a `workspace add --fork` adopts its folder: as the
// worktree it planned (worktree), owned by its fork (owner) from its
// first worktree.json, recorded from the commit rev. The zero value is
// an ordinary adopt: a new detached worktree from the working copy.
type adoptAs struct {
	worktree, owner, rev string
	// project is the project chosen (--project), if any.
	project string
}

// adoptHeld is AdoptFolder once the folder's lock is held: workspace
// add calls it under the lock it holds already.
func (e *Engine) adoptHeld(ctx context.Context, repo *gitx.Repo, as adoptAs) (*Adopted, error) {
	top := repo.Dir
	key := store.FolderKey(top)
	intentPath, err := e.s.AdoptPath(key)
	if err != nil {
		return nil, err
	}
	if err := e.checkNotRemoving(top, as.worktree != ""); err != nil {
		return nil, err
	}
	intent, hasIntent, err := e.readAdoptIntent(intentPath, top)
	if err != nil {
		return nil, err
	}
	out := &Adopted{}
	var pending *adoptIntent
	if hasIntent {
		pending = &intent
	}
	if done, err := e.adoptedAlready(ctx, top, intentPath, pending, out); err != nil {
		return nil, err
	} else if done {
		return out, nil
	}

	synthetic := false // an intent no file holds
	if as.worktree != "" && !hasIntent {
		// A fork's worktree published with no intent naming it: a
		// cancel of the add removed the intent and stopped, refused or
		// was abandoned for this retry. It is resumed as if the intent
		// were there (resumeAdopt checks it is still the add's).
		if _, err := e.Worktree(as.worktree); err == nil {
			intent, hasIntent, synthetic = adoptIntent{Path: top, Worktree: as.worktree, Project: as.project, Time: e.now()}, true, true
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	reuse := false
	if as.worktree != "" && hasIntent && intent.Worktree != as.worktree {
		return nil, fmt.Errorf("%s: an adopt of it planned worktree %s, not the fork's %s; `pair-tree workspace remove --force %s` cancels the add", top, intent.Worktree, as.worktree, top)
	}
	if hasIntent && intent.Project != "" || as.project != "" {
		look, _, err := e.folderLookup(ctx, repo)
		if err != nil {
			return nil, err
		}
		if hasIntent && intent.Project != "" && look.Member(intent.Project) {
			// The interrupted adopt's choice holds once its worktree is
			// published; before, another choice replaces it.
			_, werr := e.Worktree(intent.Worktree)
			published := werr == nil
			if werr != nil && !errors.Is(werr, ErrNotFound) {
				return nil, werr
			}
			// Both read through the redirects: a join since may have
			// moved the project either names.
			as.project = look.rs.resolve(as.project)
			switch chosen := look.rs.resolve(intent.Project); {
			case as.project == "":
				as.project = chosen
			case as.project != chosen && published:
				return nil, fmt.Errorf("%s: an interrupted adopt of it chose project %s, not %s, and recorded worktree %s there: run pair-tree adopt --project %s to finish it", top, intent.Project, as.project, intent.Worktree, intent.Project)
			}
		}
		// Checked before an intent records it, so a choice that isn't
		// the folder's never sticks.
		if as.project != "" {
			// The project it leads to is what the intent records.
			if as.project, _, _, err = look.choose(as.project); err != nil {
				return nil, err
			}
		}
	} else if !hasIntent {
		// A folder that finds no single project is refused before an
		// intent is written, so it leaves no pending adopt.
		look, _, err := e.folderLookup(ctx, repo)
		if err != nil {
			return nil, err
		}
		if len(look.Ambiguous) > 0 {
			return nil, look.ambiguousError()
		}
	}
	if hasIntent {
		// The interrupted adopt may have stopped before its intent was
		// durable: make it so before anything relies on it.
		if !synthetic {
			if err := store.SyncDir(filepath.Dir(intentPath)); err != nil {
				return nil, err
			}
		}
		var warning string
		reuse, warning, err = e.resumeAdopt(ctx, repo, intent, as.owner, as.project)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			if as.worktree != "" {
				// The fork's events name this worktree: never another.
				return nil, fmt.Errorf("%s; `pair-tree workspace remove --force %s` cancels the add", warning, top)
			}
			out.Warnings = append(out.Warnings, warning)
		}
		out.Resumed = reuse
	}
	for attempt := 0; ; attempt++ {
		if !reuse {
			intent = adoptIntent{Path: top, Worktree: store.NewID(store.PrefixWorktree), Project: as.project, Time: e.now()}
			if as.worktree != "" {
				intent.Worktree = as.worktree
			}
			if err := e.atStep("adopt-intent"); err != nil {
				return nil, err
			}
			if err := e.s.WriteJSON(intentPath, &intent); err != nil {
				return nil, err
			}
			copts := CreateOptions{Repo: top, FromWorkingCopy: true, Project: as.project, id: intent.Worktree}
			if as.worktree != "" {
				copts = CreateOptions{Repo: top, Rev: as.rev, Project: as.project, id: intent.Worktree, owner: as.owner}
			}
			created, err := e.CreateWorktree(ctx, copts)
			if err != nil {
				return nil, err
			}
			out.Warnings = append(out.Warnings, created.Warnings...)
		}
		if err := e.atStep("adopt-mount"); err != nil {
			return nil, err
		}
		m, err := e.Mount(ctx, MountOptions{Worktree: intent.Worktree, Dir: top, Existing: true, fresh: true, owner: as.owner})
		if (errors.Is(err, errAdoptTaken) || errors.Is(err, ErrNotFound)) && attempt < 2 && as.worktree == "" {
			// Taken up (or tombstoned, or deleted) between its create (or
			// the check above) and this mount: leave it, and start afresh.
			out.Warnings = append(out.Warnings, fmt.Sprintf("worktree %s, from an adopt of %s, %v; left as it is", intent.Worktree, top, errAdoptTaken))
			reuse, out.Resumed = false, false
			continue
		}
		if err != nil {
			// The intent stays: the next adopt mounts the same worktree.
			return nil, err
		}
		out.Warnings = append(out.Warnings, m.Warnings...)
		if err := e.atStep("adopt-done"); err != nil {
			return nil, err
		}
		// The folder is a checkout now, durably (register syncs its
		// folders): a failure here leaves the intent for the next adopt
		// to remove.
		if err := e.s.RemoveFile(intentPath); err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("removing %s: %v", intentPath, err))
		}
		w, err := e.Worktree(intent.Worktree)
		if err != nil {
			return nil, err
		}
		out.Worktree, out.Checkout = *w, CheckoutRef{ID: m.ID, Path: m.Path}
		return out, nil
	}
}

// SettleAdopt settles the intent an interrupted adopt of the folder dir
// left, if the folder is a checkout now: registered by that adopt, or by
// an explicit mount, of its worktree or another (see adoptedAlready). It
// returns the warnings as its error. SessionStart calls it in a
// checkout: it reads nothing but the intent's file unless there is one.
func (e *Engine) SettleAdopt(ctx context.Context, dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	key := store.FolderKey(dir)
	intentPath, err := e.s.AdoptPath(key)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(intentPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	held, err := e.s.Lock(ctx, store.FolderLock(key))
	if err != nil {
		return err
	}
	defer held.Release()
	intent, hasIntent, err := e.readAdoptIntent(intentPath, dir)
	if err != nil || !hasIntent {
		return err
	}
	out := &Adopted{}
	if _, err := e.adoptedAlready(ctx, dir, intentPath, &intent, out); err != nil {
		return err
	}
	return errors.Join(warningErrors(out.Warnings)...)
}

// AdoptState says whether a folder is a checkout, as AdoptStatus finds
// it.
type AdoptState struct {
	// Path is the folder: absolute, symbolic links resolved.
	Path string `json:"path"`
	// Adopted is true if the folder is a checkout: Checkout and Worktree
	// say which. An adopt of it would change nothing.
	Adopted  bool         `json:"adopted"`
	Checkout *CheckoutRef `json:"checkout,omitempty"`
	Worktree string       `json:"worktree,omitempty"`
	// Pending is true if an adopt of the folder left its intent: one is
	// running, or one was interrupted, and the next adopt finishes it
	// (or, if the folder is a checkout, settles it).
	Pending bool `json:"pending,omitempty"`
}

// AdoptStatus says whether the folder dir is a checkout (the folder
// itself, not one below a checkout's), without writing anything: it
// takes no lock and runs no Git command, so it is safe to call anywhere,
// any time, as a dry run of AdoptFolder. Its answer can be out of date
// by the time it returns, if an adopt or a mount runs meanwhile.
func (e *Engine) AdoptStatus(dir string) (*AdoptState, error) {
	real, err := ResolveFolder(dir)
	if err != nil {
		return nil, err
	}
	st := &AdoptState{Path: real}
	w, ref, err := e.CheckoutAt(real)
	switch {
	case err == nil:
		st.Adopted, st.Checkout, st.Worktree = true, ref, w.ID
	case errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrNotExist):
		// Not a checkout (or a PairDB without a worktrees folder yet).
	default:
		return nil, err
	}
	intentPath, err := e.s.AdoptPath(store.FolderKey(real))
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(intentPath); err == nil {
		st.Pending = true
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return st, nil
}

// adoptedAt returns the checkout at the folder top, under the folder's
// lock, settling an intent left there (see adoptedAlready); done is false
// if it isn't a checkout (any more).
func (e *Engine) adoptedAt(ctx context.Context, top string) (out *Adopted, done bool, err error) {
	held, err := e.s.Lock(ctx, store.FolderLock(store.FolderKey(top)))
	if err != nil {
		return nil, false, err
	}
	defer held.Release()
	return e.settleHeld(ctx, top)
}

// settleHeld is adoptedAt once the folder's lock is held.
func (e *Engine) settleHeld(ctx context.Context, top string) (out *Adopted, done bool, err error) {
	intentPath, err := e.s.AdoptPath(store.FolderKey(top))
	if err != nil {
		return nil, false, err
	}
	intent, hasIntent, err := e.readAdoptIntent(intentPath, top)
	if err != nil {
		return nil, false, err
	}
	var pending *adoptIntent
	if hasIntent {
		pending = &intent
	}
	out = &Adopted{}
	done, err = e.adoptedAlready(ctx, top, intentPath, pending, out)
	if err != nil || !done {
		return nil, done, err
	}
	return out, true, nil
}

// ResolveFolder returns the folder dir absolute, with symbolic links
// resolved, or an error if it isn't a folder.
func ResolveFolder(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(real); err != nil {
		return "", err
	} else if !st.IsDir() {
		return "", fmt.Errorf("%s is not a folder", abs)
	}
	return real, nil
}

func warningErrors(ws []string) []error {
	var errs []error
	for _, w := range ws {
		errs = append(errs, errors.New(w))
	}
	return errs
}

func (e *Engine) readAdoptIntent(intentPath, top string) (intent adoptIntent, ok bool, err error) {
	if err := store.ReadJSON(intentPath, &intent); errors.Is(err, fs.ErrNotExist) {
		return intent, false, nil
	} else if err != nil {
		return intent, false, err
	}
	if intent.Path != top || !store.HasPrefix(intent.Worktree, store.PrefixWorktree) {
		return intent, false, fmt.Errorf("%s doesn't record an adopt of %s", intentPath, top)
	}
	return intent, true, nil
}

// adoptedAlready reports whether the folder top is a checkout already,
// filling out: adopted by another adopt, by an interrupted one that got
// as far as registering it, or by an explicit mount. Then it settles the
// intent, if any: if the checkout isn't of the intent's worktree, a
// never-published worktree's folder is removed, and a published one is
// left as it is, unchecked, with a warning; then, once the registration is durable
// (an interrupted adopt may not have synced its folders), the intent is
// removed. The caller holds the folder's lock.
func (e *Engine) adoptedAlready(ctx context.Context, top, intentPath string, intent *adoptIntent, out *Adopted) (bool, error) {
	w, ref, err := e.CheckoutAt(top)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	out.Worktree, out.Checkout, out.Existing = *w, *ref, true
	if intent == nil {
		return true, nil
	}
	if intent.Worktree != w.ID {
		switch _, err := e.Worktree(intent.Worktree); {
		case errors.Is(err, ErrNotFound):
			if err := e.removeUnpublished(ctx, intent.Worktree); err != nil {
				return true, err
			}
		case err != nil:
			return true, err
		default:
			out.Warnings = append(out.Warnings, fmt.Sprintf("worktree %s, from an interrupted adopt of %s, is left as it is: the folder is checkout %s of worktree %s now",
				intent.Worktree, top, ref.ID, w.ID))
		}
	}
	wdir, err := e.s.WorktreeDir(w.ID)
	if err != nil {
		return true, err
	}
	for _, d := range []string{filepath.Join(e.s.Root(), "checkouts"), wdir} {
		if err := store.SyncDir(d); err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("leaving %s: syncing %s: %v", intentPath, d, err))
			return true, nil
		}
	}
	if err := e.s.RemoveFile(intentPath); err != nil {
		out.Warnings = append(out.Warnings, fmt.Sprintf("removing %s: %v", intentPath, err))
	}
	return true, nil
}

// resumeAdopt decides how to finish the interrupted adopt intent, the
// caller holding the folder's lock: reuse is true if its worktree can be
// mounted as it is. A worktree that was never published is removed (its
// unpublished folder, if any: no one reads it), and the adopt starts
// afresh with a new ID, so an ID is never used twice. If something else
// took the worktree up since (an owner, a checkout, a revert holding
// it), or it belongs to another project now, it is left alone: warning
// says so, and the adopt starts afresh too.
func (e *Engine) resumeAdopt(ctx context.Context, repo *gitx.Repo, intent adoptIntent, owner, project string) (reuse bool, warning string, err error) {
	w, err := e.Worktree(intent.Worktree)
	if errors.Is(err, ErrNotFound) {
		return false, "", e.removeUnpublished(ctx, intent.Worktree)
	}
	if err != nil {
		return false, "", err
	}
	remotes, err := repo.Remotes(ctx)
	if err != nil {
		return false, "", err
	}
	root, err := ProjectRoot(ctx, repo)
	if err != nil {
		return false, "", err
	}
	look, err := e.lookupProject(root, remotes)
	if err != nil {
		return false, "", err
	}
	switch {
	case w.Tombstone || w.Owner != owner || len(w.Checkouts) > 0 || w.PendingEvent != nil || w.Handover != nil || w.ReservedBy != "":
		return false, fmt.Sprintf("worktree %s, from an interrupted adopt of %s, is in use elsewhere now; left as it is", w.ID, repo.Dir), nil
	case !look.Member(w.Project) || project != "" && look.rs.resolve(w.Project) != look.rs.resolve(project):
		return false, fmt.Sprintf("worktree %s, from an interrupted adopt of %s, belongs to another project now; left as it is", w.ID, repo.Dir), nil
	}
	return true, "", nil
}

// removeUnpublished removes the folder of an interrupted create of the
// worktree id, if there is one, holding its lock: without worktree.json,
// no one reads it.
func (e *Engine) removeUnpublished(ctx context.Context, id string) error {
	dir, err := e.s.WorktreeDir(id)
	if err != nil {
		return err
	}
	held, err := e.s.Lock(ctx, store.WorktreeLock(id))
	if err != nil {
		return err
	}
	defer held.Release()
	if _, err := e.Worktree(id); err == nil {
		return fmt.Errorf("worktree %s was published meanwhile", id)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := e.atStep("adopt-remove"); err != nil {
		return err
	}
	return e.s.RemoveTree(dir)
}
