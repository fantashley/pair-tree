package web

import (
	"sync"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

// What the server keeps of the blames it made. They are variables so
// tests can lower them.
var (
	// KeepBlames is how many blames are kept, and KeepBlameBytes how
	// much memory they may hold together, as blameSize counts it.
	KeepBlames     = 16
	KeepBlameBytes = 64 << 20
	// KeepBlameFor is how long one is kept.
	KeepBlameFor = 5 * time.Minute
)

// blameLineBytes is what a blamed line is counted as holding besides
// its text: the line's record, and the edit or commit it is credited
// to, which a blame makes for each line (an edit's is some 250 bytes
// with its strings' headers; the strings themselves are mostly shared
// with the other lines of the edit).
const blameLineBytes = 512

// blameSize is the memory a blame is counted as holding.
func blameSize(res *engine.BlameResult) int {
	size := len(res.Lines) * blameLineBytes
	for _, l := range res.Lines {
		size += len(l.Text)
	}
	for _, w := range res.Warnings {
		size += len(w)
	}
	return size
}

// blameKey names a state's file.
type blameKey struct {
	wt   string
	seq  int64
	path string
}

// keptBlame is a blame as one request made it, and what it was made
// from: how often the index had seen history replaced, and when.
type keptBlame struct {
	key      blameKey
	res      *engine.BlameResult
	replaced int64
	made     time.Time
	size     int
}

// kept holds the blames of the files last shown, so that going back
// to a long file (or opening the diffs of a comparison that credit its
// lines) doesn't walk its whole history again. Nothing is stored
// anywhere else. A blame is served again only for the same state and
// path, while the index has seen no record replaced since a view made
// after the blame was (engine.HistoryView.Replaced; see blameState),
// and for KeepBlameFor at most, which bounds what the index doesn't
// see: an alias made since, a commit recorded since that a
// checked-out commit's lines would be followed through, a repository
// that came or went. Every use drops the ones whose time is up. See
// docs/DESIGN.md, "Reading without writing".
type kept struct {
	mu sync.Mutex
	// blames are the kept ones, the last used last.
	blames []*keptBlame
	bytes  int
}

// get returns the blame kept for key, if it may still be served.
func (k *kept) get(key blameKey, replaced int64, now time.Time) *engine.BlameResult {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expire(now)
	for i, b := range k.blames {
		if b.key != key {
			continue
		}
		k.blames = append(k.blames[:i], k.blames[i+1:]...)
		if b.replaced != replaced {
			k.bytes -= b.size
			return nil
		}
		k.blames = append(k.blames, b)
		return b.res
	}
	return nil
}

// expire drops the blames whose time is up (or that were made after
// now: the clock went back).
func (k *kept) expire(now time.Time) {
	live := k.blames[:0]
	for _, b := range k.blames {
		if now.Sub(b.made) >= KeepBlameFor || now.Before(b.made) {
			k.bytes -= b.size
			continue
		}
		live = append(live, b)
	}
	clear(k.blames[len(live):])
	k.blames = live
}

// put keeps a blame, dropping the ones used longest ago to make room.
// The result is shared from here on: nobody may change it.
func (k *kept) put(key blameKey, res *engine.BlameResult, replaced int64, now time.Time) {
	size := blameSize(res)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expire(now)
	if size > KeepBlameBytes || KeepBlames <= 0 {
		return
	}
	for i, b := range k.blames {
		if b.key == key {
			k.blames = append(k.blames[:i], k.blames[i+1:]...)
			k.bytes -= b.size
			break
		}
	}
	k.blames = append(k.blames, &keptBlame{key: key, res: res, replaced: replaced, made: now, size: size})
	k.bytes += size
	for len(k.blames) > KeepBlames || k.bytes > KeepBlameBytes {
		k.bytes -= k.blames[0].size
		k.blames = k.blames[1:]
	}
}

// blameState is the blame of a file in a recorded state
// (engine.BlameState), from the ones kept if it is there, else made in
// a blame slot and kept. The result is shared: it must not be changed.
//
// The caller holds the blob guard (rq.guarded) since before v, its
// view of the index, was made: so no record is replaced between v and
// the end of this call (replacing takes the guard exclusive), though
// records are appended. A blame reads the logs itself, and may read
// more than v has: a commit recorded after v through which a
// checked-out commit's lines are followed. So what is kept is tagged
// by a view made after the blame, still under the guard: that view
// has read every log to an end at or past what the blame read, and a
// later cut below any record the blame read is a cut below what the
// index holds, which its next view counts (HistoryView.Replaced). A
// worktree made and deleted between the two views is in neither: so
// the view must hold every log the blame read (keepable).
func (rq *request) blameState(v *engine.HistoryView, ref engine.StateRef, p string) (*engine.BlameResult, error) {
	s := rq.s
	key := blameKey{wt: ref.Worktree, seq: ref.Seq, path: p}
	if res := s.kept.get(key, v.Replaced(), s.Now()); res != nil {
		return res, nil
	}
	select {
	case s.blames <- struct{}{}:
	case <-rq.ctx.Done():
		return nil, rq.ctx.Err()
	}
	if s.blamed != nil {
		s.blamed()
	}
	res, err := s.eng.BlameState(rq.ctx, ref, p, MaxBlameBytes)
	<-s.blames
	if err != nil {
		return nil, err
	}
	if after, err := s.hist.View(rq.ctx); err == nil && keepable(v, after, res) {
		// What the blame read was for this check alone: a kept blame
		// doesn't hold it (a project's every worktree, when a
		// checked-out commit was followed).
		res.Read = nil
		s.kept.put(key, res, after.Replaced(), s.Now())
	}
	return res, nil
}

// keepable says whether a blame made between the views before and
// after may be kept as of after: both views read every log (one that
// couldn't doesn't say what was replaced in it), the index gave up
// nothing between them (a worktree deleted while the blame was made),
// and after holds every log the blame read, each at least as far as
// the blame read it (one it doesn't hold was made and deleted between
// the two views, and no later view would notice it gone).
func keepable(before, after *engine.HistoryView, res *engine.BlameResult) bool {
	if len(before.Warnings) > 0 || len(after.Warnings) > 0 || after.Replaced() != before.Replaced() {
		return false
	}
	for wt, n := range res.Read {
		if head, ok := after.Head(wt); !ok || head < n {
			return false
		}
	}
	return true
}
