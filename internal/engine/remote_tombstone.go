package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
)

// Remote tombstones: see docs/DESIGN.md, "Remote tombstones".

// RemoteFormat4 is the format of a delete generation that tombstones a
// worktree or leaves a kept thread's parent deleted, and of every
// compaction generation and checkpoint after the first such delete.
const RemoteFormat4 = 4

// ErrTombstonedOnRemote is returned when a command names a worktree the
// remote keeps only as a tombstone.
var ErrTombstonedOnRemote = errors.New("tombstoned on the remote")

// genTombstone is a worktree a format-4 generation tombstones: the
// position of its log and its start in the remote's state then.
type genTombstone struct {
	Logs  map[string]logPos `json:"logs,omitempty"`
	Start string            `json:"start,omitempty"`
}

// viewTombstone is a tombstoned worktree in the remote's state: frozen
// by generation Gen, its document (without an owner), log and start kept
// for what refers to it. It is in none of the view's Logs, Docs and
// Starts, so nothing takes it for an object the remote still holds.
type viewTombstone struct {
	Doc   doc                    `json:"doc"`
	Gen   int64                  `json:"gen"`
	Logs  map[string][]viewBatch `json:"logs"`
	Start string                 `json:"start"`
	// Whole names, for each log a trim cut, the batch list it had when
	// it was frozen (wholeDigest): a copy holding all of that is still
	// the worktree the remote froze.
	Whole map[string]string `json:"whole,omitempty"`
}

// isTombstoned reports whether the remote keeps worktree k only as a
// tombstone.
func (v *remoteView) isTombstoned(k string) bool {
	_, ok := v.Tombstoned[k]
	return ok
}

// isGone reports whether a generation deleted or tombstoned k: no later
// generation changes it, and nothing publishes it again.
func (v *remoteView) isGone(k string) bool {
	return v.isDeleted(k) || v.isTombstoned(k)
}

// anyGone reports whether the remote deleted or tombstoned anything.
func (v *remoteView) anyGone() bool {
	return len(v.Deleted)+len(v.Tombstoned) > 0
}

// heldLog returns the batches of the log lk the remote holds: an
// object's, or a tombstone's.
func (v *remoteView) heldLog(lk string) []viewBatch {
	if t := v.Tombstoned[objectOfLog(lk)]; t != nil {
		return t.Logs[lk]
	}
	return v.Logs[lk]
}

// heldStart returns the digest of the start of worktree wt the remote
// holds: an object's, or a tombstone's.
func (v *remoteView) heldStart(wt string) string {
	if t := v.Tombstoned[worktreeKey(wt)]; t != nil {
		return t.Start
	}
	return v.Starts[wt]
}

// heldDoc returns the document of k the remote holds: an object's, or a
// tombstone's.
func (v *remoteView) heldDoc(k string) (doc, bool) {
	if t := v.Tombstoned[k]; t != nil {
		return t.Doc, true
	}
	d, ok := v.Docs[k]
	return d, ok
}

// heldLogs returns the keys of every worktree and thread log the remote
// holds, tombstones' included, sorted.
func (v *remoteView) heldLogs() []string {
	var out []string
	for lk := range v.Logs {
		if kind, _, _ := parseLogKey(lk); kind != objProject {
			out = append(out, lk)
		}
	}
	for _, t := range v.Tombstoned {
		out = append(out, slices.Collect(maps.Keys(t.Logs))...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// revive puts the tombstone k back among the view's objects (a delete
// then removes it like any; a pull's plan brings it in like any).
func (v *remoteView) revive(k string) {
	t := v.Tombstoned[k]
	if t == nil {
		return
	}
	_, id, _ := parseObjectKey(k)
	v.Docs[k] = t.Doc
	for lk, bs := range t.Logs {
		v.Logs[lk] = bs
	}
	v.Starts[id] = t.Start
	delete(v.Tombstoned, k)
	if len(v.Tombstoned) == 0 {
		v.Tombstoned = nil
	}
}

// applyTombstoned freezes the worktrees g tombstones: each must be in
// the state exactly as g says, and leaves its objects for its
// tombstones, without an owner.
func (v *remoteView) applyTombstoned(g *generation) error {
	for _, k := range slices.Sorted(maps.Keys(g.Tombstoned)) {
		bad := func(what string) error {
			return fmt.Errorf("%w: generation %d tombstones %q: %s", ErrRemoteChanged, g.Gen, k, what)
		}
		kind, id, err := parseObjectKey(k)
		if err != nil || kind != objWorktree {
			return bad("not a worktree")
		}
		if _, both := g.Deleted[k]; both {
			return bad("it deletes it too")
		}
		d, ok := v.Docs[k]
		if !ok {
			return bad("the remote doesn't hold it")
		}
		t := g.Tombstoned[k]
		logs := map[string][]viewBatch{}
		for lk := range t.Logs {
			if !slices.Contains(logsOf(k), lk) {
				return bad("a log of another object")
			}
		}
		for _, lk := range logsOf(k) {
			bs, pos := v.Logs[lk], t.Logs[lk]
			if len(bs) != pos.Batches || len(bs) > 0 && bs[len(bs)-1].SHA != pos.SHA || len(bs) == 0 && pos.SHA != "" {
				return bad("its log isn't at that position")
			}
			logs[lk] = slices.Clone(bs)
			if logs[lk] == nil {
				logs[lk] = []viewBatch{}
			}
		}
		if !validSHA(t.Start) || v.Starts[id] != t.Start {
			return bad("its start isn't that one")
		}
		d = maps.Clone(d)
		if _, ok := d["owner"]; ok {
			d["owner"] = json.RawMessage(`""`)
		}
		if v.Tombstoned == nil {
			v.Tombstoned = map[string]*viewTombstone{}
		}
		v.Tombstoned[k] = &viewTombstone{Doc: d, Gen: g.Gen, Logs: logs, Start: t.Start}
		delete(v.Docs, k)
		for _, lk := range logsOf(k) {
			delete(v.Logs, lk)
		}
		delete(v.Starts, id)
	}
	return nil
}

// frozenReach returns the highest sequence of the tombstone k's frozen
// history that this machine's copy holds as the remote does: the records
// of the two logs' common prefix, given the same start; -1 without a
// copy or with another start.
func (e *Engine) frozenReach(db *localDB, v *remoteView, k string) (int64, error) {
	t := v.Tombstoned[k]
	_, id, _ := parseObjectKey(k)
	if t == nil || db.worktrees[id] == nil {
		return -1, nil
	}
	p, err := e.worktreePath(id, StartFile)
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	if sha(data) != t.Start {
		return -1, nil
	}
	local := db.logs[k]
	return maxSeq(k, local[:commonPrefix(local, t.Logs[k])])
}
