package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/jjx"
	"github.com/fantashley/pair-tree/internal/store"
)

// OriginCheckout marks an edit a move of HEAD onto others' commits
// brought. See docs/DESIGN.md, "Checked-out commits".
const OriginCheckout = "checkout"

// maxMoveReflog bounds how many of HEAD's reflog entries a sync reads to
// prove a move.
const maxMoveReflog = 100

// maxMoveCommits bounds the commits of a jj move whose creating
// operations a sync looks up.
var maxMoveCommits = 200

// headMove is a move of a checkout's HEAD from the commit a sync last
// looked at (from) to the one it points at now (to), proved: which
// commits are the person's own, and which moved paths none of them
// touched. See docs/DESIGN.md, "Checked-out commits".
type headMove struct {
	from, to string
	repo     *gitx.Repo
	// local are the person's own commits in the move.
	local map[string]bool
	// paths are the moved paths no local commit touched: O's and H's
	// tree entries there.
	paths map[string]gitx.TreeChange
	// Loaded by load: O's and H's entries at candidate paths.
	old, new map[string]*Entry
	ok       map[string]bool // paths whose entries are files or symlinks
}

// brought reports whether commit is one the proved move brought, nil
// for no move.
func (m *headMove) brought(commit string) bool {
	return m != nil && !m.local[commit]
}

// isJJCheckout reports whether the checkout's folder has a top-level .jj
// folder.
func isJJCheckout(dir string) bool {
	fi, err := os.Lstat(filepath.Join(dir, ".jj"))
	return err == nil && fi.IsDir()
}

// headLogAnchor returns the hash of HEAD's newest reflog entry, if that
// entry moved HEAD to head ("" otherwise): what the checkout record
// keeps with Commit, for the next move's proof.
func headLogAnchor(ctx context.Context, repo *gitx.Repo, head string) string {
	entries, err := repo.HeadReflog(ctx, 1)
	if err != nil || len(entries) == 0 || entries[0].New != head {
		return ""
	}
	return store.HashBytes([]byte(entries[0].Line))
}

// findMove proves the move of the checkout's HEAD to head, if there is
// one: nil when there is none, or when it can't be proved (then the sync
// records the moved paths as it always has). Only a done ctx is an
// error.
func (e *Engine) findMove(ctx context.Context, co *Checkout, repo *gitx.Repo, head string) (*headMove, error) {
	m, err := e.proveMove(ctx, co, repo, head)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, nil
	}
	return m, nil
}

func (e *Engine) proveMove(ctx context.Context, co *Checkout, repo *gitx.Repo, head string) (*headMove, error) {
	from := co.Commit
	if from == "" || head == "" || head == from {
		return nil, nil
	}
	if has, err := repo.HasCommit(ctx, from); err != nil || !has {
		return nil, err
	}
	m := &headMove{from: from, to: head, repo: repo, local: map[string]bool{}}
	var local []gitx.Commit
	var err error
	if isJJCheckout(co.Path) {
		local, err = e.jjLocal(ctx, co, repo, from, head)
	} else {
		local, err = e.gitLocal(ctx, co, repo, from, head)
	}
	if err != nil || local == nil {
		return nil, err
	}
	for _, c := range local {
		m.local[c.ID] = true
	}
	touched := map[string]bool{}
	if len(local) > 0 {
		changes, err := repo.CommitChanges(ctx, local)
		if err != nil {
			return nil, err
		}
		for _, chs := range changes {
			for _, ch := range chs {
				touched[ch.Path] = true
			}
		}
	}
	moved, err := repo.TreeDiff(ctx, from, head)
	if err != nil {
		return nil, err
	}
	m.paths = map[string]gitx.TreeChange{}
	for _, ch := range moved {
		if touched[ch.Path] || IsGenerated(ch.Path) || CheckPath(ch.Path) != nil {
			continue
		}
		m.paths[ch.Path] = ch
	}
	return m, nil
}

const (
	reflogOther = iota
	reflogCommit
	reflogMove
)

// reflogKind classifies a HEAD reflog entry's message: a commit made
// here, a move of HEAD that writes the files it changes (a checkout, a
// fast-forward), or anything else (a reset, which may leave the files as
// they were, among them).
func reflogKind(msg string) int {
	switch {
	case strings.HasPrefix(msg, "commit: "), strings.HasPrefix(msg, "commit (amend): "),
		strings.HasPrefix(msg, "commit (merge): "), strings.HasPrefix(msg, "commit (initial): "):
		return reflogCommit
	case strings.HasPrefix(msg, "checkout: moving from "), isFastForward(msg):
		return reflogMove
	}
	return reflogOther
}

// isFastForward reports whether msg is a fast-forward's reflog message,
// "pull[ ARGS]: Fast-forward" or "merge REV: Fast-forward": the action,
// not a commit's subject that happens to end that way (as in
// "cherry-pick: Import: Fast-forward").
func isFastForward(msg string) bool {
	action, ok := strings.CutSuffix(msg, ": Fast-forward")
	if !ok || strings.Contains(action, ": ") {
		return false
	}
	return action == "pull" || strings.HasPrefix(action, "pull ") || strings.HasPrefix(action, "merge ")
}

// gitEntry returns the manifest entry for one side of a tree change, its
// blob's hash given: nil for an absent side, ok false for a side that is
// neither a file nor a symlink.
func gitEntry(mode, oid, hash string) (*Entry, bool) {
	if gitx.IsZeroOID(oid) {
		return nil, true
	}
	switch mode {
	case gitx.ModeFile, gitx.ModeExecutable:
		ent := File(mode, hash)
		return &ent, true
	case gitx.ModeSymlink:
		ent := Symlink(hash)
		return &ent, true
	}
	return nil, false
}

// load reads O's and H's blobs at the given moved paths, so their
// entries can be compared with the checkout's.
func (m *headMove) load(ctx context.Context, paths []string) error {
	m.old, m.new = map[string]*Entry{}, map[string]*Entry{}
	m.ok = map[string]bool{}
	var oids []string
	seen := map[string]bool{}
	for _, p := range paths {
		ch := m.paths[p]
		for _, side := range [][2]string{{ch.OldMode, ch.OldOID}, {ch.NewMode, ch.NewOID}} {
			if _, ok := gitEntry(side[0], side[1], ""); ok && !gitx.IsZeroOID(side[1]) && !seen[side[1]] {
				seen[side[1]] = true
				oids = append(oids, side[1])
			}
		}
	}
	hashes := map[string]string{}
	if err := m.repo.ReadBlobs(ctx, oids, func(oid string, data []byte) error {
		hashes[oid] = store.HashBytes(data)
		return nil
	}); err != nil {
		return err
	}
	for _, p := range paths {
		ch := m.paths[p]
		o, ok1 := gitEntry(ch.OldMode, ch.OldOID, hashes[ch.OldOID])
		n, ok2 := gitEntry(ch.NewMode, ch.NewOID, hashes[ch.NewOID])
		if ok1 && ok2 {
			m.old[p], m.new[p], m.ok[p] = o, n, true
		}
	}
	return nil
}

// checkoutEdit reports whether a purely local change at a moved path p,
// from the last-synced entry sv to the disk's entry d, is the move's: sv
// is O's entry there and d is H's. See docs/DESIGN.md, "Checked-out
// commits", Recording.
func (m *headMove) checkoutEdit(p string, sv, d *Entry) bool {
	return m.ok[p] && sv.Equal(m.old[p]) && d.Equal(m.new[p])
}

// opOf is the op of an edit writing after (nil: a delete).
func opOf(after *Entry) string {
	if after == nil {
		return OpDelete
	}
	return OpWrite
}

// jjLocal returns the local commits of a jj checkout's move from from to
// head, with their parents, by the operations jj's evolution log says
// created each commit of the move: nil when the move can't be proved.
func (e *Engine) jjLocal(ctx context.Context, co *Checkout, repo *gitx.Repo, from, head string) ([]gitx.Commit, error) {
	commits, more, err := repo.RevList(ctx, head, []string{from}, maxMoveCommits)
	if err != nil || more || len(commits) == 0 {
		return nil, err
	}
	jj, err := findJJ(ctx)
	if err != nil {
		return nil, nil
	}
	ours, err := jjWorkspaceName(ctx, jj, co.Path)
	if err != nil || ours == "" {
		return nil, err
	}
	origins, err := jj.CommitOrigins(ctx, co.Path, from+".."+head)
	if err != nil {
		return nil, nil
	}
	local := []gitx.Commit{}
	for _, c := range commits {
		o, ok := origins[c.ID]
		switch {
		case !ok, strings.HasPrefix(o.Description, "import git"):
			return nil, nil // made by git: the person's, for all jj knows
		case strings.HasPrefix(o.Description, "fetch from git remote"):
		case sameWorkspace(o.Workspace, ours):
			local = append(local, c)
		case o.Workspace == "":
			return nil, nil
		}
	}
	return local, nil
}

// jjWorkspaceName returns the name of the jj workspace whose root is dir.
func jjWorkspaceName(ctx context.Context, jj *jjx.JJ, dir string) (string, error) {
	list, err := jj.Workspaces(ctx, dir)
	if err != nil {
		return "", nil
	}
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	for _, w := range list {
		if r, err := filepath.EvalSymlinks(w.Root); err == nil && r == want {
			return w.Name, nil
		}
	}
	return "", nil
}

// sameWorkspace reports whether an operation's workspace (as jj's
// templates show it, which may add "@" and more) is the workspace name.
func sameWorkspace(op, name string) bool {
	return op == name || strings.HasPrefix(op, name+"@")
}

// gitLocal returns the local commits of a Git checkout's move from from
// to head (with their parents, or the interval's commit entries' old
// values), from HEAD's reflog: nil when the move can't be proved. See
// docs/DESIGN.md, "Checked-out commits", The proof.
func (e *Engine) gitLocal(ctx context.Context, co *Checkout, repo *gitx.Repo, from, head string) ([]gitx.Commit, error) {
	if co.HeadLog == "" {
		return nil, nil
	}
	entries, err := repo.HeadReflog(ctx, 1<<20)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	local := []gitx.Commit{}
	seen := map[string]bool{}
	// The interval since the last look: the entries back to the one it
	// saw, which moved HEAD to from.
	found := false
	var anchored time.Time
	for i, ent := range entries {
		if i > maxMoveReflog {
			break
		}
		if i > 0 && store.HashBytes([]byte(ent.Line)) == co.HeadLog {
			found = ent.New == from && ent.New == entries[i-1].Old
			anchored = ent.Time
			break
		}
		if ent.New == "" || i == 0 && ent.New != head || i > 0 && ent.New != entries[i-1].Old {
			return nil, nil // a gap
		}
		switch reflogKind(ent.Message) {
		case reflogCommit:
			c := gitx.Commit{ID: ent.New}
			if !gitx.IsZeroOID(ent.Old) {
				c.Parents = []string{ent.Old}
			}
			local = append(local, c)
			seen[ent.New] = true
		case reflogMove:
		default:
			return nil, nil
		}
	}
	if !found || anchored.IsZero() {
		return nil, nil
	}
	// Commits the move reaches that were made here before the last
	// look, on a branch no sync saw.
	commits, more, err := repo.RevList(ctx, head, []string{from}, maxNewCommits)
	if err != nil || more {
		return nil, err
	}
	ids := make([]string, len(commits))
	inRange := map[string]*gitx.Commit{}
	for i := range commits {
		ids[i] = commits[i].ID
		inRange[commits[i].ID] = &commits[i]
	}
	info, err := repo.CommitInfo(ctx, ids)
	if err != nil {
		return nil, err
	}
	// Every commit made here is in what was read: an unbroken chain
	// (expiring entries leaves a gap) that starts where HEAD was
	// created, or before every commit of the range.
	for i := 1; i < len(entries); i++ {
		if entries[i].New == "" || entries[i].New != entries[i-1].Old {
			return nil, nil
		}
	}
	oldest := entries[len(entries)-1]
	if gitx.IsZeroOID(oldest.Old) && oldest.New != "" {
		oldest.Time = time.Time{}
	} else if oldest.Time.IsZero() {
		return nil, nil
	}
	for _, id := range ids {
		if ci, ok := info[id]; !ok || !oldest.Time.Before(ci.CommitTime) {
			return nil, nil // made before the reflog read: it may be local
		}
	}
	// Expiry can drop entries without leaving a gap. Git's gc expires
	// none newer than its configured cutoff, so the last look and every
	// commit of the range must be newer than that.
	cut, err := repo.ReflogExpiry(ctx, time.Now())
	if err != nil {
		return nil, nil
	}
	if !anchored.After(cut) {
		return nil, nil
	}
	for _, id := range ids {
		if !info[id].CommitTime.After(cut) {
			return nil, nil
		}
	}
	// An explicit expiry has no such cutoff: a commit by this
	// repository's committer, not made after the last look, counts as
	// local too.
	me, err := repo.CommitterEmail(ctx)
	if err != nil {
		return nil, nil
	}
	for _, id := range ids {
		if ci := info[id]; strings.EqualFold(ci.Committer, me) && !ci.CommitTime.After(anchored) {
			seen[id] = true
		}
	}
	// Commits the whole reflog read shows made here.
	for _, ent := range entries {
		if inRange[ent.New] != nil && reflogKind(ent.Message) != reflogMove {
			seen[ent.New] = true
		}
	}
	// Every local commit of the range also counts with its change from
	// its first parent (an amend's entry shows only what the amend
	// changed).
	for _, id := range ids {
		if seen[id] {
			local = append(local, *inRange[id])
		}
	}
	return local, nil
}
