package engine

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/fantashley/pair-tree/internal/store"
)

// combineAliases plans a project's diverged alias log (docs/DESIGN.md,
// "Diverged commit aliases"): the common prefix, then the remote's
// batches as they are, then this machine's batches past the prefix, in
// their order, under new batch IDs (their spans mapped by sp, if a split
// is planned), each record keeping its identity (first_batch). A local
// batch whose identity the remote's log already holds (it reached the
// remote through another, under its first ID or a later one) isn't
// appended again: the remote has that statement in its place. The usual
// fold, each commit's last record, then decides: for a commit both sides
// changed, this machine's. It returns nil while remote batches are still
// to download (added to need); else the log (the remote's batches
// staged, read one at a time; this machine's read again from its log and
// re-encoded one batch at a time) and
// the commits both sides changed: a remote record counts as the
// remote's change only when this machine's log doesn't hold its
// statement.
func combineAliases(project, lk string, local []localBatch, rem []viewBatch, dl *pullStage, need *pullNeed, sp *split, db *localDB, nv *remoteView) (*journalLog, []AliasOverlap, error) {
	c := commonPrefix(local, rem)
	jl := &journalLog{Key: lk, From: c}
	for _, b := range local[c:] {
		jl.Cut = append(jl.Cut, viewBatch{ID: b.ID, SHA: b.SHA})
	}
	known := map[string]bool{} // identities of the remote's batches
	mine := map[string]bool{}  // identities of this machine's
	if err := readBatches(local, func(i int, recs []json.RawMessage) error {
		b := local[i]
		id, err := batchIdentity(b.ID, recs)
		if err != nil {
			return fmt.Errorf("%s: %w", lk, err)
		}
		mine[b.ID], mine[id] = true, true
		if i < c {
			known[b.ID], known[id] = true, true
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	theirs := map[string]bool{}
	missing := false
	for _, b := range rem[c:] {
		rs, ok, err := dl.batch(b.ID, b.SHA)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			need.batches[batchKey(lk, b.ID)] = b.SHA
			missing = true
			continue
		}
		id, err := batchIdentity(b.ID, rs)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, lk, err)
		}
		known[b.ID], known[id] = true, true
		// A copy of a statement this machine holds (it reached the
		// remote through another) isn't a change the remote made.
		ownCopy := mine[id] || mine[b.ID]
		for _, raw := range rs {
			to, _, err := aliasTarget(raw)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: %s: %v", ErrRemoteChanged, lk, err)
			}
			if !ownCopy {
				theirs[to] = true
			}
		}
		jl.Batches = append(jl.Batches, journalBatch{ID: b.ID, SHA: b.SHA})
	}
	if missing {
		return nil, nil, nil
	}
	ours := map[string]string{} // commit → this machine's last record kind
	if err := readBatches(local[c:], func(i int, recs []json.RawMessage) error {
		b := local[c+i]
		id, err := batchIdentity(b.ID, recs)
		if err != nil {
			return fmt.Errorf("%s: %w", lk, err)
		}
		if known[id] || known[b.ID] {
			return nil // the remote has this statement already
		}
		var out []json.RawMessage
		for _, raw := range recs {
			to, kind, err := aliasTarget(raw)
			if err != nil {
				return fmt.Errorf("%s: %w", lk, err)
			}
			ours[to] = kind
			var mapped json.RawMessage
			if sp != nil {
				mapped, _, err = sp.mapAlias(raw, db, nv)
			} else {
				mapped, err = movedAlias(raw)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", lk, err)
			}
			out = append(out, mapped)
		}
		jb, err := encodeBatch(store.NewID(store.PrefixBatch), out)
		if err != nil {
			return err
		}
		if err := dl.stageBatch(&jb); err != nil {
			return err
		}
		jl.Batches = append(jl.Batches, jb)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	var overlap []AliasOverlap
	for _, to := range slices.Sorted(mapsKeys(ours)) {
		if theirs[to] {
			overlap = append(overlap, AliasOverlap{Project: project, To: to, Kind: ours[to]})
		}
	}
	return jl, overlap, nil
}

// aliasTarget returns an alias log record's commit and kind.
func aliasTarget(raw json.RawMessage) (to, kind string, err error) {
	var r struct {
		Kind string `json:"kind"`
		To   string `json:"to"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", "", err
	}
	if r.To == "" || (r.Kind != KindAlias && r.Kind != KindUnalias) {
		return "", "", fmt.Errorf("an alias record with kind %q and commit %q", r.Kind, r.To)
	}
	return r.To, r.Kind, nil
}

// batchIdentity returns an alias batch's identity: the batch its records
// were first appended in (their first_batch), else its own ID.
func batchIdentity(id string, recs []json.RawMessage) (string, error) {
	if len(recs) == 0 {
		return id, nil
	}
	var r struct {
		FirstBatch string `json:"first_batch"`
	}
	if err := json.Unmarshal(recs[0], &r); err != nil {
		return "", err
	}
	if r.FirstBatch != "" {
		return r.FirstBatch, nil
	}
	return id, nil
}

// keepAliasIdentity readies a decoded alias record for another batch:
// its batch field goes, and first_batch names the batch it was first
// appended in.
func keepAliasIdentity(m map[string]json.RawMessage) error {
	if fb, ok := m["first_batch"]; !ok || isNull(fb) {
		b, ok := m["batch"]
		if !ok || isNull(b) {
			return fmt.Errorf("an alias record without its batch")
		}
		m["first_batch"] = b
	}
	delete(m, "batch")
	return nil
}

// movedAlias returns an alias record ready to be encoded under another
// batch (keepAliasIdentity).
func movedAlias(raw json.RawMessage) (json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if err := keepAliasIdentity(m); err != nil {
		return nil, err
	}
	return json.Marshal(m)
}
