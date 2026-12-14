package engine

import (
	"encoding/json"
	"fmt"
	"slices"
)

// Placing a deleted parent: a delete records, for a thread a kept thread
// was forked from, the projects the remote's history tied it to, so a
// restricted remote can still place the fork. See docs/DESIGN.md,
// "Placing a deleted parent".

// RemoteFormat7 is the format of a delete that records where a deleted
// thread was placed. A version that doesn't know it refuses the remote
// there.
const RemoteFormat7 = 7

// validPlaced reports whether ps is a placement as a delete writes it:
// project IDs, sorted, none twice, at least one.
func validPlaced(ps []string) bool {
	if len(ps) == 0 || !slices.IsSorted(ps) || len(slices.Compact(slices.Clone(ps))) != len(ps) {
		return false
	}
	for _, p := range ps {
		if !validProjectID(p) {
			return false
		}
	}
	return true
}

// placedSound reports whether the placements of a state read from a
// checkpoint are what generations leave: well formed, on threads, and
// only past a format-7 generation.
func (v *remoteView) placedSound() bool {
	for k, d := range v.Deleted {
		if d.Placed == nil {
			continue
		}
		if kind, _, err := parseObjectKey(k); err != nil || kind != objThread || v.Format7 <= 0 || d.Gen < v.Format7 || !validPlaced(d.Placed) {
			return false
		}
	}
	return true
}

// placedOf returns where the remote's deletion of thread id placed it,
// if the delete recorded that and its record is sound.
func (v *remoteView) placedOf(id string) ([]string, bool) {
	d, ok := v.Deleted[threadKey(id)]
	if !ok || len(d.Placed) == 0 || d.Proof == nil || !d.Proof.OK {
		return nil, false
	}
	return d.Placed, true
}

// remoteParent returns the parent the remote's document of thread id
// names, or nil.
func (v *remoteView) remoteParent(id string) *ThreadParent {
	d, ok := v.Docs[threadKey(id)]
	if !ok {
		return nil
	}
	raw, ok := d["parent"]
	if !ok || isNull(raw) {
		return nil
	}
	var p ThreadParent
	if json.Unmarshal(raw, &p) != nil || p.Thread == "" {
		return nil
	}
	return &p
}

// placing reports whether g records a placement: what makes a delete
// one of format 7.
func (g *generation) placing() bool {
	for _, d := range g.Deleted {
		if len(d.Placed) > 0 {
			return true
		}
	}
	return false
}

// placeDeleted returns the projects the remote's history ties thread id
// to, before a delete removes it: those of every worktree its events
// name, it owns or shares, and its parents', as a restricted remote
// places a live thread, from the remote's state alone. It returns nil
// when the thread can't be placed: a worktree whose project the remote
// doesn't know, a parent it doesn't hold or deleted without a
// placement, parents that loop, or no project at all.
func placeDeleted(view *remoteView, rr *remoteReader, id string) ([]string, error) {
	owned := map[string][]string{}
	for k, d := range view.Docs {
		if kind, wid, err := parseObjectKey(k); err == nil && kind == objWorktree {
			if o := docString(d, "owner"); o != "" {
				owned[o] = append(owned[o], wid)
			}
		}
	}
	project := func(w string) string {
		k := worktreeKey(w)
		d, ok := view.heldDoc(k)
		if !ok {
			del, gone := view.Deleted[k]
			if !gone || del.Proof == nil || !del.Proof.OK {
				return ""
			}
			d = del.Proof.Doc
		}
		p := docString(d, "project")
		if j := view.Joined[p]; j != nil {
			p = j.Into
		}
		if !validProjectID(p) {
			return ""
		}
		return p
	}
	// place returns the projects of thread id and its parents, or nil
	// when it can't be placed. Each thread on the chain must be placed
	// on its own account, as the scope of a live thread asks of its
	// parent: a parent tied to no project, with its own parents, places
	// none of its forks, whatever they are tied to themselves.
	seen := map[string]bool{}
	var place func(id string) (map[string]bool, error)
	place = func(id string) (map[string]bool, error) {
		if seen[id] {
			return nil, nil // a loop
		}
		seen[id] = true
		projs := map[string]bool{}
		k := threadKey(id)
		d, ok := view.Docs[k]
		if !ok {
			ps, placed := view.placedOf(id)
			if !placed {
				return nil, nil
			}
			for _, p := range ps {
				if j := view.Joined[p]; j != nil {
					p = j.Into
				}
				projs[p] = true
			}
			return projs, nil
		}
		wts := map[string]bool{}
		err := rr.each(k, func(raw json.RawMessage) error {
			var ev Event
			if err := json.Unmarshal(raw, &ev); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			for _, w := range tiedTo(ev) {
				wts[w] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		for _, w := range owned[id] {
			wts[w] = true
		}
		var shares []string
		if raw, ok := d["shares"]; ok && !isNull(raw) {
			_ = json.Unmarshal(raw, &shares)
		}
		for _, w := range shares {
			wts[w] = true
		}
		for w := range wts {
			p := project(w)
			if p == "" {
				return nil, nil
			}
			projs[p] = true
		}
		if p := view.remoteParent(id); p != nil {
			pp, err := place(p.Thread)
			if err != nil || len(pp) == 0 {
				return nil, err
			}
			for q := range pp {
				projs[q] = true
			}
		}
		if len(projs) == 0 {
			return nil, nil
		}
		return projs, nil
	}
	projs, err := place(id)
	if err != nil || len(projs) == 0 {
		return nil, err
	}
	return slices.Sorted(mapsKeys(projs)), nil
}
