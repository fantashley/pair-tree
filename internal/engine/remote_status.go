package engine

import (
	"context"
	"slices"
)

// Remote object states, as RemoteStatus reports them.
const (
	RemoteInSync      = "in sync"
	RemoteAhead       = "ahead"         // this machine has more: push
	RemoteBehind      = "behind"        // the remote has more: pull
	RemoteBoth        = "ahead, behind" // both, without diverging: pull, then push
	RemoteDiverged    = "diverged"
	RemoteDeletedHere = "deleted here"
	// RemoteDeletedRemote is an object a remote delete removed from the
	// remote that this machine still holds.
	RemoteDeletedRemote = "deleted on the remote"
	// RemoteTombstonedRemote is a worktree the remote keeps only as a
	// tombstone: its history there is frozen, and a copy here is never
	// pushed again.
	RemoteTombstonedRemote = "tombstoned on the remote"
	RemoteLocalOnly        = "local only" // the remote has never held it: push (or keep it private)
)

// RemoteObjectStatus is one thread, worktree or project compared with a
// remote.
type RemoteObjectStatus struct {
	Key   string `json:"key"`
	State string `json:"state"`
	// Diverged are its logs that diverged; Conflicts its fields changed
	// differently on both sides.
	Diverged  []string `json:"diverged,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
	// LeftOut says why pushes to the remote leave the object out (or,
	// for a project, its alias log): it needs history the remote
	// deleted (docs/DESIGN.md, "Left out of a push").
	LeftOut string `json:"left_out,omitempty"`
	// MatchesDeleted says, for a copy deleted on the remote, that it is
	// exactly what was deleted: `remote pull --apply-deletes` may remove
	// it (docs/DESIGN.md, "Applying a delete here").
	MatchesDeleted bool `json:"matches_deleted,omitempty"`
	// Frozen counts, for a worktree tombstoned on the remote, the
	// batches of its frozen log there; LocalMore says the copy here
	// holds history past it or beside it, which stays here.
	Frozen    *int `json:"frozen,omitempty"`
	LocalMore bool `json:"local_more,omitempty"`
}

// RemoteStatusResult compares PairDB with a remote.
type RemoteStatusResult struct {
	Remote string `json:"remote"`
	Kind   string `json:"kind"`
	// CredentialsFile is a GCS remote's own credentials file, if it has
	// one (else Application Default Credentials).
	CredentialsFile string `json:"credentials_file,omitempty"`
	// Endpoint, TokenEndpointConsent and UserProject are a GCS remote's
	// settings (docs/DESIGN.md, "GCS backend", Endpoint and billing
	// project).
	Endpoint             string `json:"endpoint,omitempty"`
	TokenEndpointConsent string `json:"token_endpoint_consent,omitempty"`
	UserProject          string `json:"user_project,omitempty"`
	// Pulled is the generation this machine has pulled to (everything
	// in it is here), Read the one it has read to (a selected pull's or
	// a push's, at least Pulled); Gen the remote's latest.
	Pulled int64 `json:"pulled"`
	Read   int64 `json:"read"`
	Gen    int64 `json:"gen"`
	// Pending names the remote of an interrupted pull, if any.
	Pending string `json:"pending,omitempty"`
	// Staged and StagedBytes are what the remote's staging folder holds:
	// objects an unfinished pull downloaded, which the next pull uses
	// (docs/DESIGN.md, "Staging").
	Staged      int   `json:"staged,omitempty"`
	StagedBytes int64 `json:"staged_bytes,omitempty"`
	// Projects are the remote's list, if it is restricted; LeftOut
	// counts the objects status left out as out of its scope, or whose
	// scope it couldn't tell without downloading (docs/DESIGN.md,
	// "Restricted remotes").
	Projects []string             `json:"projects,omitempty"`
	LeftOut  int                  `json:"left_out,omitempty"`
	Objects  []RemoteObjectStatus `json:"objects"`
	// Duplicates are the remote's projects whose canonical URL is a
	// local project's under another ID.
	Duplicates []ProjectDuplicate `json:"duplicates,omitempty"`
	// Joins are the project joins the remote's state holds, each with
	// whether it is applied here; Unpublished the joins made here (as
	// this machine's redirects read them now) that it doesn't hold
	// (docs/DESIGN.md, "Publishing a join").
	Joins       []RemoteJoin `json:"joins,omitempty"`
	Unpublished []RemoteJoin `json:"unpublished,omitempty"`
	// Maintenance is the remote's automatic maintenance on this
	// machine, if it has a setting (docs/DESIGN.md, "Automatic
	// maintenance").
	Maintenance *MaintenanceStatus `json:"maintenance,omitempty"`
}

// Counts returns how many objects are in each state other than in sync.
func (r *RemoteStatusResult) Counts() map[string]int {
	out := map[string]int{}
	for _, o := range r.Objects {
		if o.State != RemoteInSync {
			out[o.State]++
		}
	}
	return out
}

// RemoteStatus compares every thread, worktree and project with the
// remote named name. It reads the remote and writes nothing.
func (e *Engine) RemoteStatus(ctx context.Context, name string) (*RemoteStatusResult, error) {
	c, err := e.Remote(name)
	if err != nil {
		return nil, err
	}
	r, err := e.openRemote(ctx, c)
	if err != nil {
		return nil, err
	}
	rec, err := e.readReceipt(name)
	if err != nil {
		return nil, err
	}
	view, err := e.loadView(ctx, name, r, rec)
	if err != nil {
		return nil, err
	}
	if _, err := fetchGens(ctx, r, view); err != nil {
		return nil, err
	}
	read, _ := rec.readTo()
	res := &RemoteStatusResult{Remote: name, Kind: c.Kind, CredentialsFile: c.CredentialsFile,
		Endpoint: c.Endpoint, TokenEndpointConsent: c.TokenEndpointConsent, UserProject: c.UserProject, Pulled: rec.Gen, Read: read, Gen: view.Gen, Objects: []RemoteObjectStatus{}}
	if j, err := e.readJournal(); err != nil {
		return nil, err
	} else if j != nil {
		res.Pending = j.Remote
	}
	if res.Staged, res.StagedBytes, err = e.stageSize(name); err != nil {
		return nil, err
	}
	db, err := e.readLocal()
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for id := range db.threads {
		keys[threadKey(id)] = true
	}
	for id := range db.worktrees {
		keys[worktreeKey(id)] = true
	}
	for id := range db.projects {
		keys[projectKey(id)] = true
	}
	for k := range view.Docs {
		keys[k] = true
	}
	scope := newScope(c, db, view)
	if scope != nil {
		res.Projects = c.Projects
		scope.more = func(t string, _ func(string)) (bool, error) {
			// Only a thread whose remote events are all here can be
			// told without downloading.
			return allHere(db, view, t), nil
		}
	}
	left, err := e.leftOutOf(db, view, scope)
	if err != nil {
		return nil, err
	}
	for _, k := range slices.Sorted(mapsKeys(keys)) {
		if scope != nil {
			v, err := scope.check(k)
			if err != nil {
				return nil, err
			}
			if !v.in || !v.complete {
				res.LeftOut++
				continue
			}
		}
		o := RemoteObjectStatus{Key: k}
		rem, onRemote := view.Docs[k]
		local := db.has(k)
		var ahead, behind bool
		switch {
		case view.isTombstoned(k):
			o.State = RemoteTombstonedRemote
			t := view.Tombstoned[k]
			n := len(t.Logs[k])
			o.Frozen = &n
			o.LocalMore = local && len(db.logs[k]) > commonPrefix(db.logs[k], t.Logs[k])
		case !onRemote && view.isDeleted(k):
			o.State = RemoteDeletedRemote
			if kind, id, _ := parseObjectKey(k); kind != objProject && local && !(kind == objWorktree && db.worktrees[id].Tombstone) {
				why, err := e.mismatch(view, k, db.threads, db.worktrees)
				if err != nil {
					return nil, err
				}
				o.MatchesDeleted = why == ""
			}
		case !onRemote:
			o.State = RemoteLocalOnly
		case !local:
			if _, agreed := rec.Agreed[k]; agreed {
				o.State = RemoteDeletedHere
			} else {
				behind = true
			}
		default:
			for _, lk := range logsOf(k) {
				l, rl := db.logs[lk], view.Logs[lk]
				switch {
				case batchPrefix(rl, l):
					ahead = ahead || len(l) > len(rl)
				case localPrefix(l, rl):
					behind = true
				default:
					o.Diverged = append(o.Diverged, lk)
				}
			}
			d, err := db.localDocFor(k, rem)
			if err != nil {
				return nil, err
			}
			merged, conflicts, _ := merge3(rec.Agreed[k], d, rem)
			o.Conflicts = conflicts
			kind, _, _ := parseObjectKey(k)
			if len(conflicts) == 0 && kind != objProject {
				behind = behind || !docEqual(merged, d)
				ahead = ahead || !docEqual(merged, rem)
			}
			// What push's check and a whole pull call behind: fields
			// never agreed, or agreed before the remote's changed
			// (docs/DESIGN.md, "The receipt").
			if len(o.Diverged) == 0 && len(conflicts) == 0 {
				behind = behind || db.behind(view, rec, k, true)
			}
		}
		if o.State == "" {
			switch {
			case len(o.Diverged) > 0 || len(o.Conflicts) > 0:
				o.State = RemoteDiverged
			case ahead && behind:
				o.State = RemoteBoth
			case ahead:
				o.State = RemoteAhead
			case behind:
				o.State = RemoteBehind
			default:
				o.State = RemoteInSync
			}
		}
		if left != nil && !view.isGone(k) {
			if why, ok := left.objs[k]; ok {
				o.LeftOut = why
			} else if kind, id, _ := parseObjectKey(k); kind == objProject && left.aliases[id] != "" {
				o.LeftOut = left.aliases[id]
			}
		}
		res.Objects = append(res.Objects, o)
	}
	projs := []string{}
	for k := range view.Docs {
		if scope != nil {
			if v, err := scope.check(k); err != nil || !v.in {
				continue
			}
		}
		projs = append(projs, k)
	}
	if res.Duplicates, err = e.projectDuplicates(view, projs, false); err != nil {
		return nil, err
	}
	if res.Joins, err = e.remoteJoins(view); err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(mapsKeys(db.joined)) {
		into := db.joined.resolve(id)
		if scope != nil && !scope.projects[into] {
			continue
		}
		// Only a join of projects the remote holds something of.
		_, hasD := view.Docs[projectKey(id)]
		_, hasS := view.Docs[projectKey(into)]
		if j := view.Joined[id]; (j == nil || db.joined.resolve(j.Into) != into) && (hasD || hasS) {
			res.Unpublished = append(res.Unpublished, RemoteJoin{Dropped: id, Into: into})
		}
	}
	if res.Maintenance, err = e.RemoteMaintenanceStatus(name); err != nil {
		return nil, err
	}
	return res, nil
}
