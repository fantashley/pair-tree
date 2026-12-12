package engine

import (
	"fmt"
	"slices"
)

// Left out of a push: local history that needs an object the remote
// deleted can never be published there, so whole and project pushes
// leave it out instead of refusing (docs/DESIGN.md, "Left out of a
// push").

// leftOut is what a push to a remote leaves out because it needs history
// the remote deleted.
type leftOut struct {
	// objs maps each left-out thread or worktree to the chain of
	// references that reached a deleted object.
	objs map[string]string
	// aliases maps a project whose alias-log append is left out (a span
	// naming a left-out worktree the remote holds with another history)
	// to its reason.
	aliases map[string]string
	// withheld maps a left-out object a credit or alias span of
	// published history names, which stays an ID, to that reference
	// (whole pushes only: a selection withholds as it meets them).
	withheld map[string]string
	// diverged caches whether the remote holds a left-out object with
	// another history.
	diverged map[string]bool
}

// depEdge is a reference of one object's new parts to another: from at
// k's position pos.
type depEdge struct {
	from, k string
	pos     int64
	kind    refKind
	desc    string
}

// stayID reports whether a reference of kind stays an ID when it names a
// deleted object.
func stayID(kind refKind) bool {
	return kind == refCredit || kind == refHandover || kind == refAlias
}

// leftOutOf computes the left-out set of a push to the remote of view: the
// fixed point of the selector's references, from the remote's deleted
// objects and tombstones back. It returns nil when the remote deleted
// and tombstoned nothing.
func (e *Engine) leftOutOf(db *localDB, view *remoteView, scope *remoteScope) (*leftOut, error) {
	if !view.anyGone() {
		return nil, nil
	}
	s := &selector{
		e: e, db: db, view: view, scope: scope,
		pub:     emptyPublication(nil),
		ref:     &RemoteRefusal{Op: "push"},
		allowed: map[string]bool{},
		reach:   map[string]int64{},
		reverts: map[string]*threadReverts{},
		binds:   map[string]map[string]int64{},
		crossed: map[string]bool{},
		edges:   map[string][]depEdge{},
	}
	if err := s.indexChanges(); err != nil {
		return nil, err
	}
	var keys []string
	for id := range db.projects {
		keys = append(keys, projectKey(id))
		s.pub.aliases[id] = true
	}
	for id := range db.threads {
		keys = append(keys, threadKey(id))
	}
	for id := range db.worktrees {
		keys = append(keys, worktreeKey(id))
	}
	slices.Sort(keys)
	for _, k := range keys {
		if view.isGone(k) {
			continue
		}
		if err := s.follow(k); err != nil {
			return nil, err
		}
	}
	// s.pub stays empty: covered below means the remote holds it.
	lo := &leftOut{objs: map[string]string{}, aliases: map[string]string{}, withheld: map[string]string{}, diverged: map[string]bool{}}
	// Breadth first from the deleted objects, so each member's chain is
	// a shortest one.
	var queue []string
	for _, k := range slices.Sorted(mapsKeys(s.edges)) {
		if view.isGone(k) {
			queue = append(queue, k)
		}
	}
	tail := func(k string) string {
		if view.isTombstoned(k) {
			return "tombstoned on the remote"
		}
		if view.isDeleted(k) {
			return "deleted on the remote"
		}
		return lo.objs[k]
	}
	var ids []depEdge // credits and spans into left-out objects
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		for _, ed := range s.edges[k] {
			if _, out := lo.objs[ed.from]; out || view.isGone(ed.from) {
				continue
			}
			join, withheld, err := s.leftOutEdge(lo, ed)
			if err != nil {
				return nil, err
			}
			if withheld {
				ids = append(ids, ed)
			}
			if !join {
				continue
			}
			why := fmt.Sprintf("%s (%s) → %s", k, ed.desc, tail(k))
			if kind, id, _ := parseObjectKey(ed.from); kind == objProject {
				// A span: the project's alias-log append is left out,
				// not the project.
				if _, ok := lo.aliases[id]; !ok {
					lo.aliases[id] = why
				}
				continue
			}
			lo.objs[ed.from] = why
			queue = append(queue, ed.from)
		}
	}
	for _, ed := range ids {
		if _, out := lo.objs[ed.from]; out {
			continue
		}
		if kind, id, _ := parseObjectKey(ed.from); kind == objProject && lo.aliases[id] != "" {
			continue
		}
		if _, ok := lo.withheld[ed.k]; !ok {
			lo.withheld[ed.k] = ed.desc
		}
	}
	return lo, nil
}

// leftOutEdge reports whether the reference ed, to an object deleted on
// the remote or left out, puts its referrer in the left-out set (a
// span: its project's alias log), or else stays an ID that leaves its
// target withheld.
func (s *selector) leftOutEdge(lo *leftOut, ed depEdge) (join, withheld bool, err error) {
	if s.view.isTombstoned(ed.k) {
		// Its frozen history satisfies what it covers; nothing else of
		// it is ever published.
		ok, err := s.tombCovers(ed.k, ed.pos, ed.kind)
		return !ok, false, err
	}
	if s.view.isDeleted(ed.k) {
		return !stayID(ed.kind), false, nil // recorded only when it doesn't stay one
	}
	if ed.kind != refOwnership && ed.kind != refHandover {
		// Coverage first: the remote's matching history satisfies it.
		ok, err := s.covered(ed.k, ed.pos)
		if err != nil || ok {
			return false, false, err
		}
	}
	switch ed.kind {
	case refHandover:
		return false, false, nil
	case refCredit, refAlias:
		d, err := s.divergedOn(lo, ed.k)
		return d, !d, err
	}
	return true, false, nil
}

// divergedOn reports whether the remote holds k with another history
// than this machine's: an ID naming k there would name another
// conversation.
func (s *selector) divergedOn(lo *leftOut, k string) (bool, error) {
	if d, ok := lo.diverged[k]; ok {
		return d, nil
	}
	d := false
	if _, onRemote := s.view.Docs[k]; onRemote {
		r, err := s.remoteReach(k)
		if err != nil {
			return false, err
		}
		d = r < 0
	}
	lo.diverged[k] = d
	return d, nil
}

// record keeps a reference for leftOutOf, in place of following it.
func (s *selector) record(from, k string, pos int64, kind refKind, desc string) {
	if s.view.isGone(k) {
		if stayID(kind) {
			return
		}
	} else if !s.db.has(k) {
		return // it stays an ID, or is damage push reports
	}
	s.edges[k] = append(s.edges[k], depEdge{from: from, k: k, pos: pos, kind: kind, desc: desc})
}

// list returns the left-out objects (and alias logs) with their chains.
func (lo *leftOut) list() []PushInclusion {
	if lo == nil {
		return nil
	}
	var out []PushInclusion
	for _, k := range slices.Sorted(mapsKeys(lo.objs)) {
		out = append(out, PushInclusion{Key: k, Why: lo.objs[k]})
	}
	for _, p := range slices.Sorted(mapsKeys(lo.aliases)) {
		out = append(out, PushInclusion{Key: aliasesKey(p), Why: lo.aliases[p]})
	}
	return out
}

// referLeft follows a selection's reference to k, which the push leaves
// out for needing deleted history (why): satisfied when the remote holds
// it, an ID for a credit or a span (withheld) unless the remote holds k
// with another history, else a refusal: only a root named outright can
// reach one.
func (s *selector) referLeft(from, k string, pos int64, kind refKind, desc, why string) error {
	if kind != refOwnership && kind != refHandover {
		ok, err := s.covered(k, pos)
		if err != nil || ok {
			return err
		}
	}
	switch kind {
	case refHandover:
		return nil
	case refCredit, refAlias:
		d, err := s.divergedOn(s.left, k)
		if err != nil {
			return err
		}
		if !d {
			if _, ok := s.pub.withheld[k]; !ok {
				s.pub.withheld[k] = desc + " ← " + s.pub.chain(from)
			}
			return nil
		}
	}
	s.ref.DeletedRemote = append(s.ref.DeletedRemote, fmt.Sprintf("%s (%s ← %s; it needs %s)", k, desc, s.pub.chain(from), why))
	return nil
}

// tombCovers reports whether a reference of kind to the tombstone k at
// pos needs nothing published: an ID stays one, a tie is placed by the
// tombstone's document, and a replay or head reference is proved by its
// frozen history when this machine's copy agrees with it through pos.
// An ownership change of it never is (docs/DESIGN.md, "Remote
// tombstones").
func (s *selector) tombCovers(k string, pos int64, kind refKind) (bool, error) {
	switch kind {
	case refCredit, refHandover, refAlias, refTie:
		return true, nil
	case refOwnership:
		return false, nil
	}
	r, ok := s.tombReach[k]
	if !ok {
		var err error
		if r, err = s.e.frozenReach(s.db, s.view, k); err != nil {
			return false, err
		}
		if s.tombReach == nil {
			s.tombReach = map[string]int64{}
		}
		s.tombReach[k] = r
	}
	return r >= 0 && r >= pos, nil
}
