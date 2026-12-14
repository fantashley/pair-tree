// Package store implements PairDB, Pairtree's on-disk database: a folder of
// plain files holding JSON documents, append-only framed JSON Lines logs, a
// content-addressed blob store and advisory lock files.
//
// See docs/DESIGN.md, "PairDB layout" and "Durability and locking".
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
)

// Store is an opened PairDB folder.
//
// The root folder and its top-level folders are created and fsynced by
// Open, and are never removed. Every write below them fsyncs the folders
// it depends on, so a handle keeps no state about what is durable.
type Store struct {
	root  string
	guard guard
	// outside counts the locks outside lock sets this handle holds (a
	// remote's, the automatic worker's, the automatic state's), so that
	// recovering a pull at the lock-taking boundary (PullRecovery) runs
	// only while it holds nothing.
	outside atomic.Int64
	// recovery is the PullRecovery set by SetPullRecovery.
	recovery atomic.Pointer[PullRecovery]
	// joining is set while this handle runs a project join: its locks
	// pass the join journal's gate (SetJoining).
	joining atomic.Bool
	// readOnly marks a handle from OpenReadOnly: every write refuses.
	readOnly bool
}

// ErrReadOnly is returned by every operation that would change PairDB
// through a handle OpenReadOnly gave.
var ErrReadOnly = errors.New("PairDB is open read-only")

// ErrNeverWritten is returned, by a read-only handle, for the blob
// guard of a PairDB whose guard's lock file doesn't exist: nothing has
// ever taken a lock there, so it holds no history.
var ErrNeverWritten = errors.New("PairDB holds no history yet")

// OpenReadOnly opens the PairDB folder at root as OpenExisting does,
// for a reader that must never change it: writes of documents, blobs
// and logs, and every lock but the shared blob guard, fail with
// ErrReadOnly. Lock (with no keys) takes the guard through a
// descriptor opened read-only on its existing lock file, creating
// nothing; without that file it fails with ErrNeverWritten.
func OpenReadOnly(root string) (*Store, error) {
	s, err := OpenExisting(root)
	if err != nil {
		return nil, err
	}
	s.readOnly = true
	return s, nil
}

// ReadOnly says whether the handle is from OpenReadOnly.
func (s *Store) ReadOnly() bool { return s.readOnly }

// writable returns ErrReadOnly for a read-only handle.
func (s *Store) writable() error {
	if s.readOnly {
		return ErrReadOnly
	}
	return nil
}

// PullRecovery is called when taking a lock set or the blob guard alone
// meets a pull's journal, or a project join's, while the handle holds
// no other lock. It returns nil if it finished the journal, so the
// locks are taken again; an error (wrapping ErrPullPending or
// ErrJoinPending for a journal it leaves) is the refusal. The engine
// sets it to finish automatic pulls, and the joins the automatic worker
// started: see docs/DESIGN.md, "Automatic push and pull" and
// "Publishing a join".
type PullRecovery func(ctx context.Context) error

// SetPullRecovery sets the handle's PullRecovery (nil: none). Several
// engines may share a handle: the last one set is used.
func (s *Store) SetPullRecovery(fn PullRecovery) {
	if fn == nil {
		s.recovery.Store(nil)
		return
	}
	s.recovery.Store(&fn)
}

// DefaultHome returns the PairDB folder to use: $PAIRTREE_HOME, else
// $XDG_DATA_HOME/pairtree, else ~/.local/share/pairtree.
func DefaultHome() (string, error) {
	if h := os.Getenv("PAIRTREE_HOME"); h != "" {
		return filepath.Abs(h)
	}
	if x := os.Getenv("XDG_DATA_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "pairtree"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding the PairDB folder: %w", err)
	}
	return filepath.Join(home, ".local", "share", "pairtree"), nil
}

// topDirs are PairDB's top-level folders.
var topDirs = []string{"blobs", "projects", "threads", "worktrees", "checkouts", "sessions", "adopt", "workspaces", "claims", "locks", "remotes", "endpoints", "joined"}

// Open opens the PairDB folder at root, creating it and its top-level
// folders durably if they don't exist.
func Open(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := mkdirDurable(abs); err != nil {
		return nil, fmt.Errorf("opening PairDB at %s: %w", abs, err)
	}
	for _, d := range topDirs {
		if err := os.Mkdir(filepath.Join(abs, d), 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("opening PairDB at %s: %w", abs, err)
		}
	}
	if err := SyncDir(abs); err != nil {
		return nil, fmt.Errorf("opening PairDB at %s: %w", abs, err)
	}
	return &Store{root: abs}, nil
}

// OpenExisting opens the PairDB folder at root without creating or
// changing anything, for commands that only read. It returns an error
// wrapping fs.ErrNotExist if root doesn't exist.
func OpenExisting(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("opening PairDB at %s: %w", abs, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("opening PairDB at %s: not a folder", abs)
	}
	return &Store{root: abs}, nil
}

// mkdirDurable creates dir and any missing parents, fsyncing each new
// folder's parent. Then it fsyncs the parent of dir and of every ancestor
// on the same file system: an earlier, interrupted call may have created
// any of them without making it durable, and from here an old folder and
// one created that way look the same. It stops at a mount point, and skips
// ancestors it can't open or sync (permission denied, a read-only file
// system, one that doesn't sync folders): it can't have created a folder
// in them either.
func mkdirDurable(dir string) error {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := SyncDir(filepath.Dir(missing[i])); err != nil {
			return err
		}
	}
	if st, err := os.Stat(dir); err != nil {
		return err
	} else if !st.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	for d := dir; filepath.Dir(d) != d; d = filepath.Dir(d) {
		parent := filepath.Dir(d)
		if !sameDevice(d, parent) {
			break // d is a mount point, which this process didn't create
		}
		if err := SyncDir(parent); err != nil && !ignorableSyncError(err) {
			return err
		}
	}
	return nil
}

// sameDevice reports whether a and b are on the same file system. If
// either can't be examined, it reports false.
func sameDevice(a, b string) bool {
	sa, err := os.Stat(a)
	if err != nil {
		return false
	}
	sb, err := os.Stat(b)
	if err != nil {
		return false
	}
	da, ok1 := sa.Sys().(*syscall.Stat_t)
	db, ok2 := sb.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && da.Dev == db.Dev
}

// ignorableSyncError reports whether fsyncing an existing ancestor folder
// failed in a way that means this process couldn't have created anything
// in it: no permission to open it, or a read-only file system or one that
// doesn't sync folders.
func ignorableSyncError(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP)
}

// OpenDefault opens the PairDB folder named by DefaultHome.
func OpenDefault() (*Store, error) {
	h, err := DefaultHome()
	if err != nil {
		return nil, err
	}
	return Open(h)
}

// Root returns the absolute path of the PairDB folder.
func (s *Store) Root() string { return s.root }

// rel returns p relative to the store's root, refusing paths outside it.
func (s *Store) rel(p string) (string, error) {
	r, err := filepath.Rel(s.root, p)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return "", fmt.Errorf("%s is outside PairDB at %s", p, s.root)
	}
	return r, nil
}

// ensureDir creates the folder dir inside the store, and any missing
// parents, and makes their entries durable: for each folder below the
// top-level one, it creates it if needed and fsyncs its parent. It syncs
// folders that already exist too, because another process may have created
// one and been interrupted before syncing it.
func (s *Store) ensureDir(dir string) error {
	if err := s.writable(); err != nil {
		return err
	}
	r, err := s.rel(dir)
	if err != nil {
		return err
	}
	if r == "." {
		return nil
	}
	parts := strings.Split(r, string(filepath.Separator))
	if !slices.Contains(topDirs, parts[0]) {
		return fmt.Errorf("%s is not in one of PairDB's folders", dir)
	}
	cur := filepath.Join(s.root, parts[0])
	for _, part := range parts[1:] {
		next := filepath.Join(cur, part)
		if err := os.Mkdir(next, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		if err := SyncDir(cur); err != nil {
			return err
		}
		cur = next
	}
	return nil
}

// ErrInvalidID is returned for an ID that can't safely name a file.
var ErrInvalidID = errors.New("invalid id")

// objectID matches the IDs of Pairtree's own objects (projects, threads,
// worktrees, checkouts) and agent names. They are lowercase ASCII, so two
// IDs never name the same file on a case-insensitive file system.
var objectID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// externalID matches IDs that come from elsewhere, such as an agent's
// session IDs (UUIDs, for example), and file names inside an object folder.
var externalID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// CheckObjectID reports whether id can name a Pairtree object: lowercase
// letters, digits, '_' and '-', starting with a letter or digit.
func CheckObjectID(id string) error {
	if !objectID.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

// CheckID reports whether an external id (a session ID) or a file name can
// be used as a single file name in PairDB.
func CheckID(id string) error {
	if !externalID.MatchString(id) {
		return fmt.Errorf("%w: %q", ErrInvalidID, id)
	}
	return nil
}

func (s *Store) objectPath(id string, elem ...string) (string, error) {
	if err := CheckObjectID(id); err != nil {
		return "", err
	}
	return filepath.Join(append([]string{s.root}, elem...)...), nil
}

// ProjectDir returns projects/<id>.
func (s *Store) ProjectDir(id string) (string, error) {
	return s.objectPath(id, "projects", id)
}

// ThreadDir returns threads/<id>.
func (s *Store) ThreadDir(id string) (string, error) {
	return s.objectPath(id, "threads", id)
}

// WorktreeDir returns worktrees/<id>.
func (s *Store) WorktreeDir(id string) (string, error) {
	return s.objectPath(id, "worktrees", id)
}

// CheckoutPath returns checkouts/<id>.json.
func (s *Store) CheckoutPath(id string) (string, error) {
	return s.objectPath(id, "checkouts", id+".json")
}

// FolderKey returns the key that names a folder, given its absolute path
// with symbolic links resolved, in folder locks and adopt/: the SHA-256 of
// the path, in hex.
func FolderKey(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

// AdoptPath returns adopt/<key>.json, the record of an unfinished adopt
// of the folder whose FolderKey is key.
func (s *Store) AdoptPath(key string) (string, error) {
	return s.objectPath(key, "adopt", key+".json")
}

// WorkspacePath returns workspaces/<key>.json, the record of an
// unfinished `workspace add` or `workspace remove` of the folder whose
// FolderKey is key.
func (s *Store) WorkspacePath(key string) (string, error) {
	return s.objectPath(key, "workspaces", key+".json")
}

// EndpointPath returns endpoints/<key>.json, the canonical URL a clone's
// origin stands for on this machine (pair-tree project endpoint), for the
// project folder whose FolderKey is key.
func (s *Store) EndpointPath(key string) (string, error) {
	return s.objectPath(key, "endpoints", key+".json")
}

// ClaimPath returns claims/<checkout-id>.json, the claim that binds the
// next session started in the checkout to a shared fork.
func (s *Store) ClaimPath(checkout string) (string, error) {
	return s.objectPath(checkout, "claims", checkout+".json")
}

// SessionPath returns sessions/<agent>/<id>.json.
func (s *Store) SessionPath(agent, id string) (string, error) {
	if err := CheckObjectID(agent); err != nil {
		return "", err
	}
	if err := CheckID(id); err != nil {
		return "", err
	}
	return filepath.Join(s.root, "sessions", agent, id+".json"), nil
}

// RemoteDir returns the folder of the remote named name: its
// configuration and receipt. Remote names pass CheckObjectID.
func (s *Store) RemoteDir(name string) (string, error) {
	if err := CheckObjectID(name); err != nil {
		return "", fmt.Errorf("remote name: %w", err)
	}
	return filepath.Join(s.root, "remotes", name), nil
}

// JoinedPath returns joined/<id>.json, the redirect of a project ID a
// join moved to another project (docs/DESIGN.md, "Joining two
// projects").
func (s *Store) JoinedPath(id string) (string, error) {
	return s.objectPath(id, "joined", id+".json")
}

// JoinPendingPath returns the path of an unfinished project join's
// journal. While it exists every lock fails with ErrJoinPending, except
// for the handle running the join (SetJoining).
func (s *Store) JoinPendingPath() string {
	return filepath.Join(s.root, "join-pending.json")
}

// LLMPath returns the path of this machine's model providers
// (llm.json): which command each project's conversations may be sent
// to. It is never pushed to a remote.
func (s *Store) LLMPath() string {
	return filepath.Join(s.root, "llm.json")
}

// SetJoining says whether this handle is running a project join, whose
// locks pass the gate of the join's journal.
func (s *Store) SetJoining(on bool) { s.joining.Store(on) }

// PullPendingPath returns the path of an unfinished remote pull's
// journal. While it exists, taking the blob guard fails with
// ErrPullPending (see LockExclusive).
func (s *Store) PullPendingPath() string {
	return filepath.Join(s.root, "remotes", "pull-pending.json")
}
