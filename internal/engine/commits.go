package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Files of a project's commit index. See docs/DESIGN.md, "Commits".
const (
	CommitsLog       = "commits.jsonl"
	CommitsIndexFile = "commits-index.json"
)

// maxNewCommits bounds how many new commits one sync records: the walk
// stops there, with a warning.
var maxNewCommits = 1000

// CommitRecord is a commit record in edits.jsonl: a commit a sync found in
// a checkout, and, for each path the commit added or changed whose
// committed content the worktree has recorded, the sequence of the
// newest edit that wrote that content there. See docs/DESIGN.md,
// "Commits".
type CommitRecord struct {
	Seq      int64            `json:"seq"`
	Batch    string           `json:"batch,omitempty"`
	Kind     string           `json:"kind"`
	Time     time.Time        `json:"time"`
	Commit   string           `json:"commit"`
	Checkout string           `json:"checkout,omitempty"`
	Paths    map[string]int64 `json:"paths,omitempty"`
	// Brought marks a commit a proved move of HEAD brought: it has no
	// paths. See docs/DESIGN.md, "Checked-out commits".
	Brought bool `json:"brought,omitempty"`
}

// logRecord is one record of edits.jsonl, decoded: an edit, a merge
// record or a commit record.
type logRecord struct {
	kind   string
	edit   *Edit
	merge  *MergeRecord
	commit *CommitRecord
}

// worktreeLog is a worktree's document, start and records, read whole.
type worktreeLog struct {
	w     *Worktree
	start Manifest
	// recs[i] is record i+1.
	recs []logRecord
	// end is the log offset after the last complete batch.
	end int64
	// mergeSrc maps a merge's batch to the source it merged.
	mergeSrc map[string]StateRef
}

// readWorktreeLog reads a worktree's document, start.json and every
// record of its log.
func (e *Engine) readWorktreeLog(id string) (*worktreeLog, error) {
	w, err := e.Worktree(id)
	if err != nil {
		return nil, err
	}
	startPath, err := e.worktreePath(id, StartFile)
	if err != nil {
		return nil, err
	}
	var start Start
	if err := store.ReadJSON(startPath, &start); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("worktree %s: %w", id, ErrNotFound)
		}
		return nil, err
	}
	lg := &worktreeLog{w: w, start: start.Manifest, mergeSrc: map[string]StateRef{}}
	if lg.start == nil {
		lg.start = Manifest{}
	}
	log, err := e.s.WorktreeLog(id, EditsLog)
	if err != nil {
		return nil, err
	}
	err = log.ReadBatches(func(b store.Batch) error {
		for _, raw := range b.Records {
			var h RecordHead
			if err := json.Unmarshal(raw, &h); err != nil {
				return fmt.Errorf("worktree %s: record after %d: %w", id, len(lg.recs), err)
			}
			if h.Seq != int64(len(lg.recs))+1 {
				return fmt.Errorf("worktree %s: record %d follows record %d", id, h.Seq, len(lg.recs))
			}
			r, err := decodeLogRecord(h.Kind, raw)
			if r.merge != nil {
				lg.mergeSrc[r.merge.Batch] = r.merge.Src
			}
			if err != nil {
				return fmt.Errorf("worktree %s, record %d: %w", id, h.Seq, err)
			}
			lg.recs = append(lg.recs, r)
		}
		lg.end = b.End
		return nil
	})
	if err != nil {
		return nil, err
	}
	return lg, nil
}

// decodeLogRecord decodes one record of edits.jsonl of the given kind.
func decodeLogRecord(kind string, raw json.RawMessage) (logRecord, error) {
	r := logRecord{kind: kind}
	var err error
	switch kind {
	case KindEdit:
		r.edit = &Edit{}
		err = json.Unmarshal(raw, r.edit)
	case KindMerge:
		r.merge = &MergeRecord{}
		err = json.Unmarshal(raw, r.merge)
	case KindCommit:
		r.commit = &CommitRecord{}
		err = json.Unmarshal(raw, r.commit)
	default:
		err = fmt.Errorf("unknown kind %q", kind)
	}
	if err != nil {
		return logRecord{kind: kind}, err
	}
	return r, nil
}

// recordCommits writes a commit record for each commit the checkout's
// HEAD has that the worktree hasn't recorded, holding the sync's locks,
// after its transactions: the new commits are those of
// `git rev-list HEAD --not <base commit> <recorded commits>`, at most
// maxNewCommits. It does nothing while HEAD is the commit the checkout's
// last look saw (Checkout.Commit). It returns the records it appended;
// warnings are for what it couldn't do, which doesn't fail the sync.
// head is the commit HEAD pointed at ("" if it couldn't be read).
//
// pinned is HEAD as the sync read it before its transactions ("" to read
// it now); mv the move it proved (nil for none), whose brought commits
// are recorded as such; anchor the hash of HEAD's newest reflog entry
// then (see headLogAnchor), saved with the new HEAD.
func (e *Engine) recordCommits(ctx context.Context, held *store.Locks, co *Checkout, w *Worktree, repo *gitx.Repo, pinned string, mv *headMove, anchor string) (head string, recs []CommitRecord, warnings []string, err error) {
	head = pinned
	if head == "" {
		head, err = repo.Head(ctx)
		if errors.Is(err, gitx.ErrNoCommits) {
			return "", nil, nil, nil
		}
		if err != nil {
			return "", nil, nil, err
		}
	}
	if head == co.Commit {
		return head, nil, nil, nil
	}
	if err := e.failAt("commits"); err != nil {
		return head, nil, nil, err
	}
	if pinned == "" {
		anchor = headLogAnchor(ctx, repo, head)
	}
	recs, warnings, err = e.recordNewCommits(ctx, held, co, w, repo, head, mv, anchor, false)
	return head, recs, warnings, err
}

// recordNewCommits is recordCommits once HEAD (head) is known to have
// moved. With broughtOnly, it records only the commits mv brought, and
// leaves the checkout's Commit as it was: see docs/DESIGN.md,
// "Checked-out commits", Commit records.
func (e *Engine) recordNewCommits(ctx context.Context, held *store.Locks, co *Checkout, w *Worktree, repo *gitx.Repo, head string, mv *headMove, anchor string, broughtOnly bool) (recs []CommitRecord, warnings []string, err error) {
	lg, err := e.readWorktreeLog(w.ID)
	if err != nil {
		return nil, nil, err
	}
	// The newest edit that wrote each content at each path (a gitlink's
	// content is its commit).
	type content struct{ typ, hash string }
	contentOf := func(a *Entry) (content, bool) {
		switch a.Type {
		case TypeFile, TypeSymlink:
			return content{a.Type, a.Hash}, true
		case TypeGitlink:
			return content{a.Type, a.OID}, true
		}
		return content{}, false
	}
	newest := map[string]map[content]int64{}
	// Test steps: the brought commits' batch has its own.
	step := func(commits, brought string) string {
		if broughtOnly {
			return brought
		}
		return commits
	}
	recorded, ownBrought := map[string]bool{}, map[string]bool{}
	if w.ForkOrigin != nil {
		// A fork's start holds the parent's edits: blame continues there.
		for p, a := range lg.start {
			if c, ok := contentOf(&a); ok {
				newest[p] = map[content]int64{c: 0}
			}
		}
	}
	for i, r := range lg.recs {
		switch {
		case r.edit != nil && r.edit.After != nil && r.edit.Op != OpDelete && r.edit.Origin != OriginCheckout:
			// (A checkout edit's content was the commit's, not the
			// worktree's work.)
			c, ok := contentOf(r.edit.After)
			if !ok {
				continue
			}
			if newest[r.edit.Path] == nil {
				newest[r.edit.Path] = map[content]int64{}
			}
			newest[r.edit.Path][c] = int64(i) + 1
		case r.commit != nil && !r.commit.Brought:
			recorded[r.commit.Commit] = true
		case r.commit != nil && r.commit.Checkout == co.ID:
			// Skipped by its id alone: its ancestors may hold local
			// commits still to record. (A commit another checkout only
			// saw brought may have been made in this one.)
			ownBrought[r.commit.Commit] = true
		}
	}
	exclude := slices.Sorted(maps.Keys(recorded))
	if w.BaseCommit != "" {
		exclude = append(exclude, w.BaseCommit)
	}
	if co.Commit != "" {
		exclude = append(exclude, co.Commit)
	}
	have, err := repo.HasCommits(ctx, exclude)
	if err != nil {
		return nil, nil, err
	}
	exclude = slices.DeleteFunc(exclude, func(c string) bool { return !have[c] })
	commits, more, err := repo.RevList(ctx, head, exclude, maxNewCommits)
	if err != nil {
		return nil, nil, err
	}
	if more {
		warnings = append(warnings, fmt.Sprintf("%s: more than %d new commits; recorded the newest %d", co.Path, maxNewCommits, maxNewCommits))
	}
	commits = slices.DeleteFunc(commits, func(c gitx.Commit) bool { return ownBrought[c.ID] || broughtOnly && !mv.brought(c.ID) })
	if broughtOnly && len(commits) == 0 {
		return nil, warnings, nil
	}
	// Brought commits are recorded without their changes: with only
	// those, nothing is diffed or hashed.
	var changes map[string][]gitx.TreeChange
	if !broughtOnly || mv.to != head {
		if changes, err = repo.CommitChanges(ctx, commits); err != nil {
			return nil, nil, err
		}
	}
	// Hash only the committed blobs at paths the worktree has written.
	var oids []string
	for _, c := range commits {
		if mv != nil && mv.to == head && mv.brought(c.ID) {
			continue
		}
		for _, ch := range changes[c.ID] {
			if !ch.Absent() && newest[ch.Path] != nil && (ch.NewMode != gitx.ModeGitlink && ch.NewMode != gitx.ModeTree) {
				oids = append(oids, ch.NewOID)
			}
		}
	}
	slices.Sort(oids)
	oids = slices.Compact(oids)
	hashes := map[string]string{}
	if len(oids) > 0 {
		if err := repo.ReadBlobs(ctx, oids, func(oid string, data []byte) error {
			hashes[oid] = store.HashBytes(data)
			return nil
		}); err != nil {
			return nil, nil, err
		}
	}
	seq := int64(len(lg.recs))
	now := e.now()
	batch := store.NewID(store.PrefixBatch)
	for _, c := range commits {
		seq++
		rec := CommitRecord{Seq: seq, Batch: batch, Kind: KindCommit, Time: now, Commit: c.ID, Checkout: co.ID}
		if mv != nil && mv.to == head && mv.brought(c.ID) {
			rec.Brought = true
			recs = append(recs, rec)
			continue
		}
		for _, ch := range changes[c.ID] {
			if ch.Absent() {
				continue
			}
			var want content
			if ch.NewMode == gitx.ModeGitlink {
				// Matched by commit id directly.
				want = content{TypeGitlink, ch.NewOID}
			} else {
				h, ok := hashes[ch.NewOID]
				if !ok {
					continue
				}
				typ := TypeFile
				if ch.NewMode == gitx.ModeSymlink {
					typ = TypeSymlink
				}
				want = content{typ, h}
			}
			if s, ok := newest[ch.Path][want]; ok {
				if rec.Paths == nil {
					rec.Paths = map[string]int64{}
				}
				rec.Paths[ch.Path] = s
			}
		}
		recs = append(recs, rec)
	}
	before := int64(len(lg.recs))
	if len(recs) > 0 {
		st, err := e.Head(w.ID)
		if err != nil {
			return nil, warnings, err
		}
		if err := e.atStep(step("commits-append", "brought-append")); err != nil {
			return nil, warnings, err
		}
		log, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, warnings, err
		}
		records := make([]any, len(recs))
		for i := range recs {
			records[i] = &recs[i]
		}
		b, err := log.Append(held, batch, records)
		if err != nil {
			return nil, warnings, err
		}
		if st.Seq == before {
			if headPath, err := e.worktreePath(w.ID, HeadFile); err == nil {
				e.s.WriteJSON(headPath, State{Seq: seq, Offset: b.End, Manifest: st.Manifest})
			}
		}
	}
	if err := e.atStep(step("commits-save", "brought-save")); err != nil {
		return recs, warnings, err
	}
	// Commit records change no path: a checkout that was in step with
	// the head still is.
	if !broughtOnly {
		co.Commit, co.HeadLog = head, anchor
	}
	if co.Synced.Seq == before {
		co.Synced.Seq = seq
	}
	if err := e.saveCheckout(co); err != nil {
		return recs, warnings, err
	}
	return recs, warnings, nil
}

// CommitEntry is an entry of a project's commit index (commits.jsonl):
// a commit record of one of the project's worktrees.
type CommitEntry struct {
	Commit   string           `json:"commit"`
	Worktree string           `json:"worktree"`
	Seq      int64            `json:"seq"`
	Paths    map[string]int64 `json:"paths,omitempty"`
	Brought  bool             `json:"brought,omitempty"`
}

// commitsMarks is commits-index.json: the end of commits.jsonl it
// describes and, for each of the project's worktrees, how far the index
// has covered its log.
type commitsMarks struct {
	End       int64                  `json:"end"`
	Worktrees map[string]commitsMark `json:"worktrees"`
}

type commitsMark struct {
	Seq    int64 `json:"seq"`
	Offset int64 `json:"offset"`
}

// CommitIndex maps commit IDs to the commit records of a project's
// worktrees that name them.
type CommitIndex struct {
	Project string
	Commits map[string][]CommitEntry
	// Added counts the entries the catch-up appended; Rebuilt says it
	// started over.
	Added    int
	Rebuilt  bool
	Warnings []string
}

// CommitIndex catches the project's commit index up with its worktrees'
// logs, holding the project's lock, and returns it. The index is a cache:
// one that is missing, damaged or out of step with its marks is rebuilt
// from the logs. See docs/DESIGN.md, "Commits".
func (e *Engine) CommitIndex(ctx context.Context, project string) (*CommitIndex, error) {
	var idx *CommitIndex
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		return []store.LockKey{store.ProjectLock(project)}, nil
	}, func(held *store.Locks) error {
		var err error
		idx, err = e.catchUpCommits(held, project, false)
		if err != nil && !isStopped(err) {
			// Whatever went wrong, the logs can say it again.
			idx, err = e.catchUpCommits(held, project, true)
		}
		return err
	})
	return idx, err
}

func (e *Engine) catchUpCommits(held *store.Locks, project string, rebuild bool) (*CommitIndex, error) {
	dir, err := e.s.ProjectDir(project)
	if err != nil {
		return nil, err
	}
	marksPath := filepath.Join(dir, CommitsIndexFile)
	log, err := e.s.ProjectLog(project, CommitsLog)
	if err != nil {
		return nil, err
	}
	if _, err := e.Project(project); err != nil {
		return nil, err
	}
	idx := &CommitIndex{Project: project, Commits: map[string][]CommitEntry{}, Rebuilt: rebuild}
	var marks commitsMarks
	if !rebuild {
		end, endErr := log.End()
		if err := store.ReadJSON(marksPath, &marks); err != nil || endErr != nil || marks.End != end || marks.Worktrees == nil {
			rebuild = true
		}
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	wts = slices.DeleteFunc(wts, func(w Worktree) bool { return w.Project != project })
	if !rebuild {
		// Forget worktrees that are gone, with their entries.
		for id := range marks.Worktrees {
			if !slices.ContainsFunc(wts, func(w Worktree) bool { return w.ID == id }) {
				rebuild = true
			}
		}
	}
	if !rebuild {
		err := log.ReadBatches(func(b store.Batch) error {
			for _, raw := range b.Records {
				var ent CommitEntry
				if err := json.Unmarshal(raw, &ent); err != nil {
					return err
				}
				idx.add(ent)
			}
			return nil
		})
		if err != nil {
			rebuild = true
		}
	}
	if rebuild {
		idx = &CommitIndex{Project: project, Commits: map[string][]CommitEntry{}, Rebuilt: true}
		if err := e.atStep("commits-index-remove"); err != nil {
			return nil, err
		}
		// Marks first: a crash after this leaves no marks, so the next
		// reader rebuilds too.
		if err := e.s.RemoveFile(marksPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := e.s.RemoveFile(log.Path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		marks = commitsMarks{}
	}
	if marks.Worktrees == nil {
		marks.Worktrees = map[string]commitsMark{}
	}
	var add []any
	changed := rebuild
	for _, w := range wts {
		m := marks.Worktrees[w.ID]
		wlog, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, err
		}
		end, err := wlog.End()
		if err != nil {
			idx.Warnings = append(idx.Warnings, fmt.Sprintf("worktree %s: %v", w.ID, err))
			continue
		}
		if m.Offset < 0 || m.Offset == 0 && m.Seq != 0 {
			if idx.Rebuilt {
				m = commitsMark{}
			} else {
				return nil, fmt.Errorf("worktree %s: the index's mark %+v is impossible", w.ID, m)
			}
		}
		if end == m.Offset {
			continue
		}
		if end < m.Offset {
			// The log is shorter than the index thinks: start over.
			return nil, fmt.Errorf("worktree %s ends before the index's mark", w.ID)
		}
		n := len(add)
		err = wlog.ReadBatchesFrom(m.Offset, func(b store.Batch) error {
			for _, raw := range b.Records {
				var r struct {
					RecordHead
					Commit  string           `json:"commit"`
					Paths   map[string]int64 `json:"paths"`
					Brought bool             `json:"brought"`
				}
				if err := json.Unmarshal(raw, &r); err != nil {
					return err
				}
				if r.Seq != m.Seq+1 {
					return fmt.Errorf("%w: worktree %s: record %d follows record %d", store.ErrLogCorrupt, w.ID, r.Seq, m.Seq)
				}
				m.Seq = r.Seq
				if r.Kind == KindCommit && r.Commit != "" {
					ent := CommitEntry{Commit: r.Commit, Worktree: w.ID, Seq: r.Seq, Paths: r.Paths, Brought: r.Brought}
					idx.add(ent)
					add = append(add, &ent)
				}
			}
			m.Offset = b.End
			return nil
		})
		if err != nil && !idx.Rebuilt && marks.Worktrees[w.ID] != (commitsMark{}) &&
			wlog.ReadBatches(func(store.Batch) error { return nil }) == nil {
			// The log reads from its start: the mark is wrong.
			return nil, fmt.Errorf("worktree %s: the index's mark: %w", w.ID, err)
		}
		if err != nil {
			// Index what the other logs say; this one is tried again
			// next time.
			idx.Warnings = append(idx.Warnings, fmt.Sprintf("indexing the commits of worktree %s: %v", w.ID, err))
			for _, a := range add[n:] {
				ent := a.(*CommitEntry)
				idx.Commits[ent.Commit] = slices.DeleteFunc(idx.Commits[ent.Commit], func(c CommitEntry) bool {
					return c.Worktree == ent.Worktree && c.Seq == ent.Seq
				})
			}
			add = add[:n]
			continue
		}
		marks.Worktrees[w.ID] = m
		changed = true
	}
	if !changed {
		return idx, nil
	}
	if len(add) > 0 {
		if err := e.atStep("commits-index-append"); err != nil {
			return nil, err
		}
		b, err := log.Append(held, store.NewID(store.PrefixBatch), add)
		if err != nil {
			return nil, err
		}
		marks.End = b.End
		idx.Added = len(add)
	} else if marks.End, err = log.End(); err != nil {
		return nil, err
	}
	if err := e.atStep("commits-index-marks"); err != nil {
		return nil, err
	}
	if err := e.s.WriteJSON(marksPath, &marks); err != nil {
		return nil, err
	}
	return idx, nil
}

func (idx *CommitIndex) add(ent CommitEntry) {
	for _, have := range idx.Commits[ent.Commit] {
		if have.Worktree == ent.Worktree && have.Seq == ent.Seq {
			return
		}
	}
	idx.Commits[ent.Commit] = append(idx.Commits[ent.Commit], ent)
}
