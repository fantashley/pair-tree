package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/store"
)

// PairDB remotes: see docs/DESIGN.md, "Remotes". This file holds what
// push, pull and status share: configuration, receipts, the remote's
// state (its generations replayed), portable documents and the local
// snapshot they are compared with.

// RemoteFormat is the object format this version reads and writes.
const RemoteFormat = 1

// Remote kinds.
const (
	// RemoteKindFolder is a folder remote.
	RemoteKindFolder = "folder"
	// RemoteKindGCS is a Google Cloud Storage bucket, or a prefix in one.
	RemoteKindGCS = "gcs"
	// remoteKindGCS2 is how remote.json stores a GCS remote with an
	// endpoint or a user project, so older versions refuse it rather
	// than ignore them (docs/DESIGN.md, "GCS backend", Older versions).
	remoteKindGCS2 = "gcs2"
)

// RemoteKindOf returns the kind of remote a remote add target names: a
// gs:// URL is a GCS remote, anything else a folder.
func RemoteKindOf(target string) string {
	if strings.HasPrefix(target, "gs://") {
		return RemoteKindGCS
	}
	return RemoteKindFolder
}

// Files in remotes/<name>/.
const (
	remoteConfigFile  = "remote.json"
	remoteReceiptFile = "receipt.json"
	remoteViewFile    = "view.json"
	// remoteView2File caches a view holding format-2 state, which an
	// older version mustn't read.
	remoteView2File = "view-2.json"
	// remoteView3File caches a view past a fence (format 3).
	remoteView3File = "view-3.json"
	// remoteView4File caches a view past the first format-4 generation.
	remoteView4File = "view-4.json"
	// remoteView5File caches a view past the first format-5 generation.
	remoteView5File = "view-5.json"
	// remoteView6File caches a view past the first format-6 generation.
	remoteView6File = "view-6.json"
	// remoteView7File caches a view past the first format-7 generation.
	remoteView7File = "view-7.json"
)

// Errors of remote commands.
var (
	// ErrRemoteExists is returned by RemoteAdd for a name in use.
	ErrRemoteExists = errors.New("a remote with that name exists")
	// ErrNoRemote is returned for a remote name that isn't configured,
	// or when none is given and there isn't exactly one.
	ErrNoRemote = errors.New("no such remote")
	// ErrRemoteAhead is returned by push when what it would publish
	// over is behind the remote (RemoteBehindError names it), or another
	// machine created the generation it was about to.
	ErrRemoteAhead = errors.New("the remote has history this machine hasn't pulled: run pair-tree remote pull first")
	// ErrRemoteRefused is wrapped by a RemoteRefusal.
	ErrRemoteRefused = errors.New("refused")
	// ErrRemoteChanged is returned when the remote's history doesn't
	// match what this machine read from it before, or is damaged.
	ErrRemoteChanged = errors.New("the remote's history doesn't match what this machine read from it")
	// ErrPushChanged is returned when PairDB changed under a push in a
	// way it can't publish: run it again.
	ErrPushChanged = errors.New("PairDB changed during the push: run it again")
)

// RemoteRefusal is the error of a push or pull that refuses, writing
// nothing: what diverged, conflicted, is busy or missing.
type RemoteRefusal struct {
	Op        string   `json:"op"`
	Diverged  []string `json:"diverged,omitempty"`
	Conflicts []string `json:"conflicts,omitempty"`
	Busy      []string `json:"busy,omitempty"`
	Missing   []string `json:"missing,omitempty"`
	Damaged   []string `json:"damaged,omitempty"`
	// Crossing are worktrees of projects a selection didn't name that
	// its references would publish (push) or bring in (pull), each with
	// the chain that reached it.
	Crossing []string `json:"crossing,omitempty"`
	// OutOfScope are objects a restricted remote's list doesn't allow
	// that the push or pull would need, each with why and the chain that
	// reached it (docs/DESIGN.md, "Restricted remotes").
	OutOfScope []string `json:"out_of_scope,omitempty"`
	// DeletedRemote are objects deleted on the remote that what the push
	// would publish needs, each with the reference and its chain.
	DeletedRemote []string `json:"deleted_remote,omitempty"`
	// Tombstoned are the remote's tombstones a pull needs at a position
	// that a copy here doesn't hold as the remote does, each with what
	// names it (docs/DESIGN.md, "Remote tombstones").
	Tombstoned []string `json:"tombstoned,omitempty"`
	// Joins are the remote's project joins not applied here, when a
	// reference crossed into another project or out of scope: pulling
	// either project of one applies it (docs/DESIGN.md, "Publishing a
	// join").
	Joins []string `json:"joins,omitempty"`
}

func (r *RemoteRefusal) empty() bool {
	return len(r.Diverged)+len(r.Conflicts)+len(r.Busy)+len(r.Missing)+len(r.Damaged)+len(r.Crossing)+len(r.OutOfScope)+len(r.DeletedRemote)+len(r.Tombstoned) == 0
}

// onlyBusy reports whether the refusal is for busy objects alone, which
// a later try may not meet.
func (r *RemoteRefusal) onlyBusy() bool {
	return len(r.Busy) > 0 && len(r.Diverged)+len(r.Conflicts)+len(r.Missing)+len(r.Damaged)+len(r.Crossing)+len(r.OutOfScope)+len(r.DeletedRemote)+len(r.Tombstoned) == 0
}

func (r *RemoteRefusal) Error() string {
	var parts []string
	add := func(what string, items []string) {
		if len(items) > 0 {
			parts = append(parts, what+": "+strings.Join(items, ", "))
		}
	}
	add("diverged", r.Diverged)
	add("conflicting fields", r.Conflicts)
	add("busy", r.Busy)
	add("missing", r.Missing)
	add("damaged", r.Damaged)
	add("other projects' worktrees", r.Crossing)
	add("outside the remote's projects", r.OutOfScope)
	add("deleted on the remote", r.DeletedRemote)
	add("tombstoned on the remote, and the copy here doesn't hold the history needed (thread delete its owner here, or thread create --worktree it and delete that thread; then pull)", r.Tombstoned)
	add("the remote joined projects, which pulling either of them applies here", r.Joins)
	return fmt.Sprintf("remote %s %s; %s", r.Op, ErrRemoteRefused, strings.Join(parts, "; "))
}

func (r *RemoteRefusal) Unwrap() error { return ErrRemoteRefused }

// RemoteConfig is remotes/<name>/remote.json.
type RemoteConfig struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Path is a folder remote's folder.
	Path string `json:"path,omitempty"`
	// Bucket and Prefix are a GCS remote's. No credentials are kept: they
	// come from CredentialsFile when it is set, else from Application
	// Default Credentials, when it is opened.
	Bucket string `json:"bucket,omitempty"`
	Prefix string `json:"prefix,omitempty"`
	// CredentialsFile is the absolute path of a GCS remote's own
	// credentials file, read at every open; never its contents
	// (docs/DESIGN.md, "GCS backend").
	CredentialsFile string `json:"credentials_file,omitempty"`
	// Endpoint is a GCS remote's endpoint, canonical ("" for the
	// default); TokenEndpointConsent the origin, not one of Google's, the
	// person allowed to receive its tokens; UserProject the project
	// billed for its requests (docs/DESIGN.md, "GCS backend", Endpoint
	// and billing project).
	Endpoint             string `json:"endpoint,omitempty"`
	TokenEndpointConsent string `json:"token_endpoint_consent,omitempty"`
	UserProject          string `json:"user_project,omitempty"`
	// Projects, if set, are the only projects whose history the remote
	// takes and gives (docs/DESIGN.md, "Restricted remotes"); never
	// empty. Unset, it is unrestricted.
	Projects []string `json:"projects,omitempty"`
	// ConfigID names this configuration for the remote's automatic
	// maintenance setting, which is good for one ID only
	// (docs/DESIGN.md, "Automatic maintenance"): RemoteMaintain gives
	// it, and saveRemote clears it whenever what the setting relies on
	// changes, so changing that back restores nothing. A version
	// without it drops it at any write, to the same effect.
	ConfigID string `json:"config_id,omitempty"`
	// lost is set for a remote stored as gcs2 whose settings an older
	// version dropped: it isn't opened until they are set again.
	lost bool
}

// hasGCSSettings reports whether the remote has an endpoint, a consent
// or a user project.
func (c *RemoteConfig) hasGCSSettings() bool {
	return c.Endpoint != "" || c.TokenEndpointConsent != "" || c.UserProject != ""
}

// Location returns where the remote is: its folder, or its gs:// URL.
func (c *RemoteConfig) Location() string {
	if c.Kind == RemoteKindGCS {
		return remote.GCSURL(c.Bucket, c.Prefix)
	}
	return c.Path
}

// doc is an object's portable fields, by JSON name: the values compare
// as bytes. An absent field and null are the same.
type doc map[string]json.RawMessage

// receipt is remotes/<name>/receipt.json: the generation this machine
// has pulled to (everything the remote held then is here, or was deleted
// here), the one it has read to, and each exchanged object's portable
// fields as agreed. How far each object is pulled is derived, not
// stored (behind).
type receipt struct {
	Gen    int64  `json:"gen"`
	Digest string `json:"digest,omitempty"`
	// Read and ReadDigest are the generation read to, when it is past
	// Gen: a selected pull, or a push on top of generations not pulled,
	// moves only these. An older version reads Gen alone, and drops them.
	Read       int64          `json:"read,omitempty"`
	ReadDigest string         `json:"read_digest,omitempty"`
	Agreed     map[string]doc `json:"agreed,omitempty"`
	// Op is the op of the pull that saved it, if a pull did: a split
	// can apply a journal without moving the generation.
	Op string `json:"op,omitempty"`
	// Applied is the ID of the last apply of the remote's deletes that
	// finished (docs/DESIGN.md, "Applying a delete here").
	Applied string `json:"applied,omitempty"`
}

// readTo returns the generation read to and its digest.
func (r *receipt) readTo() (int64, string) {
	if r.Read > r.Gen {
		return r.Read, r.ReadDigest
	}
	return r.Gen, r.Digest
}

// setRead records gen (with digest) as read to; with whole, as pulled
// to as well.
func (r *receipt) setRead(gen int64, digest string, whole bool) {
	if whole || gen == r.Gen {
		r.Gen, r.Digest = gen, digest
		r.Read, r.ReadDigest = 0, ""
		return
	}
	r.Read, r.ReadDigest = gen, digest
}

// clone returns a copy of r whose Agreed map can change.
func (r *receipt) clone() *receipt {
	c := *r
	c.Agreed = make(map[string]doc, len(r.Agreed))
	for k, d := range r.Agreed {
		c.Agreed[k] = d
	}
	return &c
}

// viewBatch is a batch as a generation names it.
type viewBatch struct {
	ID  string `json:"id"`
	SHA string `json:"sha256"`
}

// remoteView is the remote's state at a generation: generations 1 to Gen
// applied in order. remotes/<name>/view.json caches it at the receipt's
// generation (view-2.json once it holds format-2 state).
type remoteView struct {
	Gen    int64                  `json:"gen"`
	Digest string                 `json:"digest,omitempty"`
	Logs   map[string][]viewBatch `json:"logs"`
	Docs   map[string]doc         `json:"docs"`
	Starts map[string]string      `json:"starts"`
	// Deleted are the objects generations deleted, for good.
	Deleted map[string]deletedObject `json:"deleted,omitempty"`
	// Retired maps a payload key to the generations that retired its
	// locations, oldest first; RetireTimes gives those generations'
	// times.
	Retired     map[string][]int64  `json:"retired,omitempty"`
	RetireTimes map[int64]time.Time `json:"retire_times,omitempty"`
	// Fence is the remote's first compaction generation: no generation
	// up to it is ever removed (docs/DESIGN.md, "Compacting the
	// generations").
	Fence int64 `json:"fence,omitempty"`
	// Format4 is the remote's first format-4 generation: from it on,
	// compaction generations and checkpoints are of format 4
	// (docs/DESIGN.md, "Remote tombstones").
	Format4 int64 `json:"format4,omitempty"`
	// Tombstoned are the worktrees generations tombstoned: frozen,
	// ownerless, and in none of Logs, Docs and Starts.
	Tombstoned map[string]*viewTombstone `json:"tombstoned,omitempty"`
	// Format5 is the remote's first format-5 generation (a published
	// join): from it on, compaction generations and checkpoints are of
	// format 5. Joined are the projects generations joined into others,
	// by dropped ID, flat (docs/DESIGN.md, "Publishing a join").
	Format5 int64                `json:"format5,omitempty"`
	Joined  map[string]*viewJoin `json:"joined,omitempty"`
	// Format6 is the remote's first format-6 generation (a trim of
	// tombstones): from it on, compaction generations and checkpoints
	// are of format 6 (docs/DESIGN.md, "Trimming tombstones").
	Format6 int64 `json:"format6,omitempty"`
	// Format7 is the remote's first format-7 generation (a delete that
	// records where a deleted thread was placed): from it on,
	// compaction generations and checkpoints are of format 7
	// (docs/DESIGN.md, "Placing a deleted parent").
	Format7 int64 `json:"format7,omitempty"`
}

func newView() *remoteView {
	return &remoteView{Logs: map[string][]viewBatch{}, Docs: map[string]doc{}, Starts: map[string]string{}}
}

func (v *remoteView) clone() *remoteView {
	c := &remoteView{Gen: v.Gen, Digest: v.Digest, Fence: v.Fence, Format4: v.Format4, Format5: v.Format5, Format6: v.Format6, Format7: v.Format7, Joined: maps.Clone(v.Joined), Tombstoned: maps.Clone(v.Tombstoned), Logs: map[string][]viewBatch{}, Docs: map[string]doc{}, Starts: map[string]string{}}
	for k, b := range v.Logs {
		c.Logs[k] = slices.Clone(b)
	}
	for k, d := range v.Docs {
		c.Docs[k] = d
	}
	for k, s := range v.Starts {
		c.Starts[k] = s
	}
	if v.Deleted != nil {
		c.Deleted = maps.Clone(v.Deleted)
	}
	if v.Retired != nil {
		c.Retired = map[string][]int64{}
		for k, rs := range v.Retired {
			c.Retired[k] = slices.Clone(rs)
		}
		c.RetireTimes = maps.Clone(v.RetireTimes)
	}
	return c
}

// generation is the object gen/<n>: what changed on the remote.
type generation struct {
	Format int               `json:"format"`
	Gen    int64             `json:"gen"`
	Prev   string            `json:"prev"`
	Time   time.Time         `json:"time"`
	Logs   map[string]genLog `json:"logs,omitempty"`
	Docs   map[string]doc    `json:"docs,omitempty"`
	Starts map[string]string `json:"starts,omitempty"`
	// Deleted and Retire are format 2's: the objects it deletes, and
	// the locations it retires.
	Deleted map[string]deletedObject `json:"deleted,omitempty"`
	Retire  []string                 `json:"retire,omitempty"`
	// Tombstoned is format 4's: the worktrees a delete freezes instead
	// of deleting.
	Tombstoned map[string]genTombstone `json:"tombstoned,omitempty"`
	// Compact is format 3's: a compaction generation carries it and
	// nothing else.
	Compact *genCompact `json:"compact,omitempty"`
	// Join is format 5's: a published project join. Such a generation
	// carries it and at most the survivor's alias log's extension.
	Join *genJoin `json:"join,omitempty"`
	// Trimmed is format 6's: the tombstones whose logs it cuts. Such a
	// generation carries nothing else.
	Trimmed map[string]genTrim `json:"trimmed,omitempty"`
}

type genLog struct {
	From    int         `json:"from"`
	Batches []viewBatch `json:"batches"`
}

// apply applies generation g, whose bytes hash to digest, to v.
func (v *remoteView) apply(g *generation, digest string) error {
	switch g.Format {
	case RemoteFormat:
		if len(g.Deleted) > 0 || len(g.Retire) > 0 || g.Compact != nil || len(g.Tombstoned) > 0 || g.Join != nil || len(g.Trimmed) > 0 {
			return fmt.Errorf("%w: generation %d of format %d deletes, retires, compacts or joins", ErrRemoteChanged, g.Gen, g.Format)
		}
	case RemoteFormat2:
		if g.Compact != nil || len(g.Tombstoned) > 0 || g.Join != nil || len(g.Trimmed) > 0 {
			return fmt.Errorf("%w: generation %d of format %d compacts, tombstones, joins or trims", ErrRemoteChanged, g.Gen, g.Format)
		}
	case RemoteFormat3, RemoteFormat4, RemoteFormat5, RemoteFormat6, RemoteFormat7:
		payload := len(g.Logs) + len(g.Docs) + len(g.Starts) + len(g.Retire)
		switch {
		case g.Compact != nil:
			// A compaction generation: of the format the state's
			// history asks for (4 once it has seen a format-4 delete,
			// 5 once it has seen a join).
			// A person may ask for format 6 before the state does
			// (remote compact --format 6).
			if !validSHA(g.Compact.Checkpoint) || payload+len(g.Deleted)+len(g.Tombstoned)+len(g.Trimmed) > 0 || g.Join != nil || g.Format != v.ckptFormat() && !(g.Format == RemoteFormat6 && v.ckptFormat() < RemoteFormat6) {
				return fmt.Errorf("%w: generation %d of format %d isn't a compaction generation", ErrRemoteChanged, g.Gen, g.Format)
			}
		case g.Format == RemoteFormat3:
			return fmt.Errorf("%w: generation %d of format %d isn't a compaction generation", ErrRemoteChanged, g.Gen, g.Format)
		case g.Format == RemoteFormat6:
			// A trim: nothing else.
			if len(g.Trimmed) == 0 || payload+len(g.Deleted)+len(g.Tombstoned) > 0 || g.Join != nil {
				return fmt.Errorf("%w: generation %d of format %d isn't a trim", ErrRemoteChanged, g.Gen, g.Format)
			}
		case g.Format == RemoteFormat5:
			// A join: nothing else but the survivor's alias log.
			if g.Join == nil || len(g.Docs)+len(g.Starts)+len(g.Retire)+len(g.Deleted)+len(g.Tombstoned)+len(g.Trimmed) > 0 {
				return fmt.Errorf("%w: generation %d of format %d isn't a join", ErrRemoteChanged, g.Gen, g.Format)
			}
		case payload > 0 || len(g.Deleted)+len(g.Tombstoned) == 0 || g.Join != nil || len(g.Trimmed) > 0 || g.Format == RemoteFormat7 && !g.placing():
			return fmt.Errorf("%w: generation %d of format %d isn't a delete", ErrRemoteChanged, g.Gen, g.Format)
		}
	default:
		return fmt.Errorf("%w: generation %d has format %d, which this version doesn't read", ErrRemoteChanged, g.Gen, g.Format)
	}
	if g.Gen != v.Gen+1 || g.Prev != v.Digest {
		return fmt.Errorf("%w: generation %d doesn't follow generation %d", ErrRemoteChanged, g.Gen, v.Gen)
	}
	if g.Join != nil {
		if err := v.applyJoin(g); err != nil {
			return err
		}
	}
	for k, l := range g.Logs {
		kind, id, err := parseLogKey(k)
		if err != nil {
			return fmt.Errorf("%w: generation %d: %v", ErrRemoteChanged, g.Gen, err)
		}
		if kind == objProject && v.Joined[id] != nil {
			return fmt.Errorf("%w: generation %d extends the alias log of project %s, which generation %d joined into %s", ErrRemoteChanged, g.Gen, id, v.Joined[id].Gen, v.Joined[id].Into)
		}
		for _, b := range l.Batches {
			if err := remote.CheckKey(b.ID); err != nil || !validSHA(b.SHA) {
				return fmt.Errorf("%w: generation %d names batch %q", ErrRemoteChanged, g.Gen, b.ID)
			}
		}
		if v.isGone(objectOfLog(k)) {
			continue // a deleted object stays deleted, a tombstone frozen
		}
		if len(v.Logs[k]) != l.From {
			return fmt.Errorf("%w: generation %d extends %s from batch %d, but it has %d", ErrRemoteChanged, g.Gen, k, l.From, len(v.Logs[k]))
		}
		v.Logs[k] = append(v.Logs[k], l.Batches...)
	}
	for k, d := range g.Docs {
		kind, id, err := parseObjectKey(k)
		if err != nil {
			return fmt.Errorf("%w: generation %d: %v", ErrRemoteChanged, g.Gen, err)
		}
		if len(v.Joined) > 0 {
			// A joined project is gone from the remote for good.
			if kind == objProject && v.Joined[id] != nil {
				return fmt.Errorf("%w: generation %d publishes project %s, which generation %d joined into %s", ErrRemoteChanged, g.Gen, id, v.Joined[id].Gen, v.Joined[id].Into)
			}
			if p := docString(d, "project"); kind == objWorktree && v.Joined[p] != nil {
				return fmt.Errorf("%w: generation %d publishes worktree %s under project %s, which generation %d joined into %s", ErrRemoteChanged, g.Gen, id, p, v.Joined[p].Gen, v.Joined[p].Into)
			}
		}
		if v.isGone(k) {
			continue
		}
		v.Docs[k] = d
	}
	for wt, sha := range g.Starts {
		if !store.HasPrefix(wt, store.PrefixWorktree) || store.CheckObjectID(wt) != nil || !validSHA(sha) {
			return fmt.Errorf("%w: generation %d names start %q", ErrRemoteChanged, g.Gen, wt)
		}
		if v.isGone(worktreeKey(wt)) {
			continue
		}
		if old, ok := v.Starts[wt]; ok && old != sha {
			return fmt.Errorf("%w: generation %d replaces the start of %s", ErrRemoteChanged, g.Gen, wt)
		}
		v.Starts[wt] = sha
	}
	if err := v.applyTombstoned(g); err != nil {
		return err
	}
	if err := v.applyTrimmed(g); err != nil {
		return err
	}
	if err := v.applyDeleted(g); err != nil {
		return err
	}
	if g.Format == RemoteFormat4 && v.Format4 == 0 {
		v.Format4 = g.Gen
	}
	if g.Format == RemoteFormat5 && v.Format5 == 0 {
		v.Format5 = g.Gen
	}
	if g.Format == RemoteFormat6 && v.Format6 == 0 {
		v.Format6 = g.Gen
	}
	if g.Format == RemoteFormat7 && g.Compact == nil {
		// A placing delete: one of format 4 as well.
		if v.Format7 == 0 {
			v.Format7 = g.Gen
		}
		if v.Format4 == 0 {
			v.Format4 = g.Gen
		}
	}
	if err := v.applyRetire(g); err != nil {
		return err
	}
	if g.Compact != nil {
		v.applyCompact(g)
	}
	v.Gen, v.Digest = g.Gen, digest
	return nil
}

func validSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Object keys. Objects are "w/<worktree>", "t/<thread>" and "p/<project>";
// their logs are "w/<worktree>", "t/<thread>" and "p/<project>/aliases".
func worktreeKey(id string) string { return "w/" + id }
func threadKey(id string) string   { return "t/" + id }
func projectKey(id string) string  { return "p/" + id }
func aliasesKey(id string) string  { return "p/" + id + "/aliases" }
func startKey(wt string) string    { return "w/" + wt + "/start" }
func blobKey(h string) string      { return "blobs/" + h }
func genKey(n int64) string        { return fmt.Sprintf("gen/%012d", n) }
func batchKey(log, id string) string {
	return log + "/b/" + id
}

const remoteFormatKey = "format.json"

// Object kinds.
const (
	objWorktree = "w"
	objThread   = "t"
	objProject  = "p"
)

// parseObjectKey splits an object key into its kind and ID.
func parseObjectKey(k string) (kind, id string, err error) {
	kind, id, ok := strings.Cut(k, "/")
	if !ok || strings.Contains(id, "/") {
		return "", "", fmt.Errorf("bad object key %q", k)
	}
	prefix := map[string]string{objWorktree: store.PrefixWorktree, objThread: store.PrefixThread, objProject: store.PrefixProject}[kind]
	if prefix == "" || !store.HasPrefix(id, prefix) || store.CheckObjectID(id) != nil {
		return "", "", fmt.Errorf("bad object key %q", k)
	}
	return kind, id, nil
}

// parseLogKey returns the object a log key belongs to.
func parseLogKey(k string) (kind, id string, err error) {
	if p, ok := strings.CutSuffix(k, "/aliases"); ok {
		kind, id, err := parseObjectKey(p)
		if err != nil || kind != objProject {
			return "", "", fmt.Errorf("bad log key %q", k)
		}
		return kind, id, nil
	}
	kind, id, err = parseObjectKey(k)
	if err != nil || kind == objProject {
		return "", "", fmt.Errorf("bad log key %q", k)
	}
	return kind, id, nil
}

// objectOfLog returns the object key a log key belongs to.
func objectOfLog(k string) string {
	return strings.TrimSuffix(k, "/aliases")
}

// Portable fields: see docs/DESIGN.md, "What replicates".
var (
	worktreeFields = []string{"project", "source", "rev", "base_commit", "fork_origin", "gitlinks", "created", "owner", "included", "reverts"}
	threadFields   = []string{"title", "parent", "archived", "epoch", "created", "shares"}
	projectFields  = []string{"identity_kind", "identity"}
)

func fieldsOf(kind string) []string {
	switch kind {
	case objWorktree:
		return worktreeFields
	case objThread:
		return threadFields
	}
	return projectFields
}

// portable returns v's portable fields.
func portable(v any, fields []string) (doc, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	d := doc{}
	for _, f := range fields {
		if raw, ok := all[f]; ok && !isNull(raw) {
			d[f] = raw
		}
	}
	return d, nil
}

func isNull(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// applyPortable sets dst's portable fields to d's: each field d lacks is
// cleared. dst points to a struct.
func applyPortable(dst any, d doc, fields []string) error {
	data, err := json.Marshal(dst)
	if err != nil {
		return err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	for _, f := range fields {
		if raw, ok := d[f]; ok && !isNull(raw) {
			all[f] = raw
		} else {
			delete(all, f)
		}
	}
	out, err := json.Marshal(all)
	if err != nil {
		return err
	}
	rv := reflect.ValueOf(dst).Elem()
	rv.Set(reflect.Zero(rv.Type()))
	return json.Unmarshal(out, dst)
}

// fieldEqual compares two fields' values as JSON: documents saved
// indented (the receipt, the view) hold the same values with other
// spacing.
func fieldEqual(a, b json.RawMessage) bool {
	if isNull(a) || isNull(b) {
		return isNull(a) && isNull(b)
	}
	return bytes.Equal(compactJSON(a), compactJSON(b))
}

func compactJSON(raw json.RawMessage) []byte {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return raw
	}
	return buf.Bytes()
}

func docEqual(a, b doc) bool {
	for k, v := range a {
		if !fieldEqual(v, b[k]) {
			return false
		}
	}
	for k, v := range b {
		if !fieldEqual(v, a[k]) {
			return false
		}
	}
	return true
}

// merge3 merges local and remote fields three ways against base: a field
// one side changed takes that side's value. It returns the merged fields,
// the fields both changed differently, and the fields now agreed (the
// remote's value where the merge took it or both agree, else base's).
func merge3(base, local, rem doc) (merged doc, conflicts []string, agreed doc) {
	merged, agreed = doc{}, doc{}
	names := map[string]bool{}
	for _, d := range []doc{base, local, rem} {
		for k := range d {
			names[k] = true
		}
	}
	for _, k := range slices.Sorted(mapsKeys(names)) {
		b, l, r := base[k], local[k], rem[k]
		var m json.RawMessage
		switch {
		case fieldEqual(l, r):
			m = l
		case fieldEqual(l, b):
			m = r
		case fieldEqual(r, b):
			m = l
		case k == unionField:
			// Both sides added: both hold.
			m = unionSeqs(l, r)
		default:
			conflicts = append(conflicts, k)
			m = l
		}
		if !isNull(m) {
			merged[k] = m
		}
		a := b
		if fieldEqual(m, r) || k == unionField && !fieldEqual(l, r) && !fieldEqual(l, b) && !fieldEqual(r, b) {
			// The remote's value is what was merged in (a union holds
			// all of it): pushing the merged value over it is no
			// overwrite.
			a = r
		}
		if !isNull(a) {
			agreed[k] = a
		}
	}
	return merged, conflicts, agreed
}

// unionField is the portable field merge3 merges as a union of sorted
// sequences (a worktree's reverts: Worktree.Reverts) when both sides
// changed it.
const unionField = "reverts"

// unionSeqs returns the sorted union of two JSON lists of sequences (an
// unreadable one counts as empty).
func unionSeqs(a, b json.RawMessage) json.RawMessage {
	var x, y []int64
	if !isNull(a) {
		json.Unmarshal(a, &x)
	}
	if !isNull(b) {
		json.Unmarshal(b, &y)
	}
	u := slices.Compact(slices.Sorted(slices.Values(append(x, y...))))
	if len(u) == 0 {
		return nil
	}
	out, _ := json.Marshal(u)
	return out
}

func mapsKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// portableIdentity reports whether a project's identity names a network
// location, so it may leave the machine: a URL with a host (not file:),
// or host:path.
func portableIdentity(kind, identity string) bool {
	if kind != IdentityRemote || identity == "" || filepath.IsAbs(identity) || strings.HasPrefix(identity, "/") {
		return false
	}
	if strings.Contains(identity, "://") {
		u, err := url.Parse(identity)
		return err == nil && u.Scheme != "" && u.Scheme != "file" && u.Host != ""
	}
	// host:path, as Git takes it: a colon before any slash, after a
	// plain host name. Git's TRANSPORT::ADDRESS (a remote helper, which
	// may name a command or a local path) never is.
	if gitx.IsRemoteHelper(identity) {
		return false
	}
	from := 0
	if i := strings.Index(identity, "]:"); i >= 0 && strings.Contains(identity[:i], "[") {
		// An IPv6 address in brackets: the colon after them.
		from = i + 1
	}
	colon := strings.IndexByte(identity[from:], ':')
	if colon < 0 {
		return false
	}
	colon += from
	slash := strings.IndexByte(identity, '/')
	if colon == 0 || slash >= 0 && slash < colon || colon == len(identity)-1 {
		return false
	}
	if colon == 1 {
		// A drive letter (C:/repo, C:repo): a local path on Windows.
		return false
	}
	return plainHost(identity[:colon])
}

// plainHost reports whether s is a host name (or an IPv6 address in
// brackets), optionally after a user name: letters, digits, '.', '-'
// and '_' only.
func plainHost(s string) bool {
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		s = s[i+1:]
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && len(s) > 2 {
		return strings.Trim(s[1:len(s)-1], "0123456789abcdefABCDEF:.") == ""
	}
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Portable documents of local objects.

func worktreeDoc(w *Worktree) (doc, error) { return portable(w, worktreeFields) }
func threadDoc(t *Thread) (doc, error)     { return portable(t, threadFields) }

func projectDoc(p *Project) (doc, error) {
	q := Project{IdentityKind: p.IdentityKind}
	if portableIdentity(p.IdentityKind, p.Identity) {
		q.Identity = p.Identity
	}
	return portable(&q, projectFields)
}

// Configuration.

func (e *Engine) remoteFile(name, file string) (string, error) {
	dir, err := e.s.RemoteDir(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, file), nil
}

// Remote returns the configuration of the remote named name. Its list
// of projects is read through the redirects joins left (docs/DESIGN.md,
// "Joining two projects"): a dropped project's ID stands for its
// survivor.
func (e *Engine) Remote(name string) (*RemoteConfig, error) {
	c, err := e.remoteRaw(name)
	if err != nil || len(c.Projects) == 0 {
		return c, err
	}
	rs, err := e.redirects()
	if err != nil {
		return nil, err
	}
	c.Projects = rs.resolveList(c.Projects)
	return c, nil
}

// remoteRaw returns the remote's configuration as remote.json holds it.
func (e *Engine) remoteRaw(name string) (*RemoteConfig, error) {
	p, err := e.remoteFile(name, remoteConfigFile)
	if err != nil {
		return nil, err
	}
	var c RemoteConfig
	if err := store.ReadJSON(p, &c); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("remote %s: %w", name, ErrNoRemote)
		}
		return nil, err
	}
	if c.Kind == remoteKindGCS2 {
		c.Kind, c.lost = RemoteKindGCS, !c.hasGCSSettings()
	}
	return &c, nil
}

// saveRemote writes c as remotes/<name>/remote.json: a GCS remote with
// settings (or whose settings were lost) as kind gcs2.
func (e *Engine) saveRemote(c *RemoteConfig) error {
	p, err := e.remoteFile(c.Name, remoteConfigFile)
	if err != nil {
		return err
	}
	if c.ConfigID != "" {
		if old, err := e.remoteRaw(c.Name); err != nil || maintainPins(old) != maintainPins(c) {
			c.ConfigID = ""
		}
	}
	disk := *c
	if disk.Kind == RemoteKindGCS && (disk.hasGCSSettings() || disk.lost) {
		disk.Kind = remoteKindGCS2
	}
	return e.s.WriteJSON(p, &disk)
}

// maintainPins is what a maintenance setting relies on in a remote's
// configuration: where it is, and that it isn't restricted. Not its
// credentials.
func maintainPins(c *RemoteConfig) string {
	return strings.Join([]string{c.Kind, c.Location(), c.Endpoint, c.UserProject, strconv.FormatBool(len(c.Projects) > 0)}, "\x00")
}

// ErrGCSSettingsLost is returned for a GCS remote whose endpoint and
// user project an older version of Pairtree dropped from remote.json.
var ErrGCSSettingsLost = errors.New(`its endpoint and user project were lost (an older version of Pairtree rewrote remote.json): set both again with pair-tree remote gcs NAME --endpoint URL --user-project ID ("" for the default)`)

// SettingsLost reports whether the remote's GCS settings were lost:
// stored as kind gcs2 with none of them (ErrGCSSettingsLost).
func (c *RemoteConfig) SettingsLost() bool { return c.lost }

// Remotes returns every configured remote, by name.
func (e *Engine) Remotes() ([]RemoteConfig, error) {
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "remotes"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []RemoteConfig
	for _, ent := range ents {
		if !ent.IsDir() || store.CheckObjectID(ent.Name()) != nil {
			continue
		}
		c, err := e.Remote(ent.Name())
		if errors.Is(err, ErrNoRemote) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, nil
}

// RemoteName returns name, or with name empty the only remote's name.
func (e *Engine) RemoteName(name string) (string, error) {
	if name != "" {
		return name, nil
	}
	all, err := e.Remotes()
	if err != nil {
		return "", err
	}
	if len(all) != 1 {
		return "", fmt.Errorf("%w: there are %d remotes; name one", ErrNoRemote, len(all))
	}
	return all[0].Name, nil
}

// openRemote opens a configured remote and checks its format.
func (e *Engine) openRemote(ctx context.Context, c *RemoteConfig) (remote.Remote, error) {
	var r remote.Remote
	switch {
	case e.remoteOpener != nil:
		var err error
		if r, err = e.remoteOpener(c); err != nil {
			return nil, err
		}
	case c.Kind == RemoteKindFolder:
		f, err := remote.OpenFolder(c.Path)
		if err != nil {
			return nil, fmt.Errorf("remote %s: %w", c.Name, err)
		}
		r = f
	case c.Kind == RemoteKindGCS:
		g, err := e.openGCS(ctx, c)
		if err != nil {
			return nil, credentialsAdvice(c.Name, err)
		}
		r = g
	default:
		return nil, fmt.Errorf("remote %s has unknown kind %q", c.Name, c.Kind)
	}
	data, err := remote.ReadAll(ctx, r, remoteFormatKey)
	if err != nil {
		return nil, fmt.Errorf("remote %s: reading its format: %w%s", c.Name, err, requesterPaysAdvice("pair-tree remote gcs "+c.Name+" --user-project ID", err))
	}
	if err := checkFormat(data); err != nil {
		return nil, fmt.Errorf("remote %s: %w", c.Name, err)
	}
	return r, nil
}

func checkFormat(data []byte) error {
	var f struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(data, &f); err != nil || f.Format != RemoteFormat {
		return fmt.Errorf("unknown remote format %s (this version reads %d)", bytes.TrimSpace(data), RemoteFormat)
	}
	return nil
}

func formatObject() []byte {
	return []byte(fmt.Sprintf("{\"format\":%d}\n", RemoteFormat))
}

// openGCS opens the GCS remote c: its bucket and prefix, through its
// endpoint and billed to its user project, with its credentials file if
// it is set, else Application Default Credentials.
func (e *Engine) openGCS(ctx context.Context, c *RemoteConfig) (*remote.GCS, error) {
	if c.lost {
		return nil, ErrGCSSettingsLost
	}
	opts := remote.GCSOptions{Bucket: c.Bucket, Prefix: c.Prefix, CredentialsFile: c.CredentialsFile,
		Endpoint: c.Endpoint, TokenEndpointConsent: c.TokenEndpointConsent, UserProject: c.UserProject}
	if e.gcsOptions != nil {
		e.gcsOptions(&opts)
	}
	return remote.OpenGCS(ctx, opts)
}

// credentialsAdvice returns err, from opening the remote named name,
// prefixed by the remote, with how to make a missing credentials file.
func credentialsAdvice(name string, err error) error {
	var ce *remote.CredentialsFileError
	if errors.As(err, &ce) && ce.Missing {
		return fmt.Errorf("remote %s: %w: create it with CLOUDSDK_CONFIG=~/.config/pairtree/gcloud gcloud auth application-default login, or run pair-tree remote credentials %s --file FILE", name, err, name)
	}
	return fmt.Errorf("remote %s: %w", name, err)
}

// ErrNotGCS is returned for a credentials file given to a remote that
// isn't a GCS remote.
var ErrNotGCS = errors.New("only a GCS remote takes a credentials file")

// RemoteAddOptions are RemoteAddWith's options.
type RemoteAddOptions struct {
	// Only limits the remote to these projects (docs/DESIGN.md,
	// "Restricted remotes").
	Only []string
	// Credentials is a GCS remote's credentials file: an absolute path,
	// checked locally first (remote.ReadCredentialsFile).
	Credentials string
	// Endpoint, AllowTokenToEndpoint and UserProject are a GCS remote's
	// settings, as GCSSettings takes them.
	Endpoint             string
	AllowTokenToEndpoint bool
	UserProject          string
}

// ErrRemoteOccupied is returned by RemoteAdd for a bucket prefix that
// holds objects but no remote's format.
var ErrRemoteOccupied = errors.New("holds objects but isn't a PairDB remote")

// RemoteAdd adds a remote named name at target: a gs://BUCKET[/PREFIX]
// URL is a GCS remote, anything else a folder. A missing or empty folder,
// or a prefix with no objects under it, becomes a remote (its format is
// written); one that is a remote already is used as it is; anything else
// is refused.
//
// With only, the remote is limited to those projects (docs/DESIGN.md,
// "Restricted remotes").
func (e *Engine) RemoteAdd(ctx context.Context, name, target string, only ...string) (*RemoteConfig, error) {
	return e.RemoteAddWith(ctx, name, target, RemoteAddOptions{Only: only})
}

// RemoteAddWith is RemoteAdd with options: a GCS remote's credentials
// file, used for the format check too, and kept by path in remote.json.
func (e *Engine) RemoteAddWith(ctx context.Context, name, target string, opts RemoteAddOptions) (*RemoteConfig, error) {
	projects, err := checkProjectList(opts.Only)
	if err != nil {
		return nil, err
	}
	gcs := RemoteKindOf(target) == RemoteKindGCS
	if opts.Credentials != "" {
		if !gcs {
			return nil, fmt.Errorf("remote %s: %w", name, ErrNotGCS)
		}
		if _, _, err := remote.ReadCredentialsFile(opts.Credentials); err != nil {
			return nil, credentialsAdvice(name, err)
		}
	}
	settings := &RemoteConfig{Name: name, Kind: RemoteKindGCS}
	if opts.Endpoint != "" || opts.AllowTokenToEndpoint || opts.UserProject != "" {
		if !gcs {
			return nil, fmt.Errorf("remote %s: %w", name, ErrNotGCSSettings)
		}
		set := GCSSettings{AllowTokenToEndpoint: opts.AllowTokenToEndpoint}
		if opts.Endpoint != "" || opts.AllowTokenToEndpoint {
			set.Endpoint = &opts.Endpoint
		}
		if opts.UserProject != "" {
			set.UserProject = &opts.UserProject
		}
		if _, err := set.apply(settings); err != nil {
			return nil, fmt.Errorf("remote %s: %w", name, err)
		}
	}
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := e.Remote(name); err == nil {
		return nil, fmt.Errorf("remote %s: %w", name, ErrRemoteExists)
	} else if !errors.Is(err, ErrNoRemote) {
		return nil, err
	}
	// A folder without a configuration holds nothing to keep.
	if old, err := e.s.RemoteDir(name); err != nil {
		return nil, err
	} else if err := e.s.RemoveTree(old); err != nil {
		return nil, err
	}
	var c *RemoteConfig
	if gcs {
		settings.CredentialsFile = opts.Credentials
		if c, err = e.addGCS(ctx, target, settings); err != nil {
			if !strings.HasPrefix(err.Error(), "remote "+name+":") {
				err = fmt.Errorf("remote %s: %w", name, err)
			}
			return nil, err
		}
	} else if c, err = e.addFolder(ctx, name, target); err != nil {
		return nil, err
	}
	// The list is resolved through the redirects and saved holding the
	// blob guard, which a join holds exclusive while it reads the lists:
	// it sees this list, or this list sees its redirect.
	if len(projects) > 0 {
		guard, err := e.s.Lock(ctx)
		if err != nil {
			return nil, err
		}
		defer guard.Release()
		rs, err := e.redirects()
		if err != nil {
			return nil, err
		}
		c.Projects = rs.resolveList(projects)
	}
	if err := e.saveRemote(c); err != nil {
		return nil, err
	}
	return c, nil
}

// addFolder makes dir a folder remote, creating the folder and its
// format if it is missing or empty.
func (e *Engine) addFolder(ctx context.Context, name, dir string) (*RemoteConfig, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if within(abs, e.s.Root()) || within(e.s.Root(), abs) {
		return nil, fmt.Errorf("a remote can't be inside PairDB, or hold it: %s", abs)
	}
	f, err := remote.CreateFolder(abs)
	if err != nil {
		return nil, err
	}
	if _, err := f.PutIfAbsent(ctx, remoteFormatKey, bytes.NewReader(formatObject())); err != nil {
		return nil, err
	}
	data, err := remote.ReadAll(ctx, f, remoteFormatKey)
	if err != nil {
		return nil, err
	}
	if err := checkFormat(data); err != nil {
		return nil, err
	}
	return &RemoteConfig{Name: name, Kind: RemoteKindFolder, Path: f.Dir()}, nil
}

// addGCS opens the GCS remote at url, with c's name, credentials and
// settings, writing its format when nothing is under its prefix.
func (e *Engine) addGCS(ctx context.Context, url string, c *RemoteConfig) (*RemoteConfig, error) {
	bucket, prefix, err := remote.ParseGCSURL(url)
	if err != nil {
		return nil, err
	}
	c.Bucket, c.Prefix = bucket, prefix
	name := c.Name
	g, err := e.openGCS(ctx, c)
	if err != nil {
		return nil, credentialsAdvice(name, err)
	}
	data, err := remote.ReadAll(ctx, g, remoteFormatKey)
	if errors.Is(err, remote.ErrNotFound) {
		// Any object at all under the prefix, a key or not, makes it
		// someone else's, unless another machine has just made it a
		// remote: read the format again before refusing.
		occupied, oerr := g.Occupied(ctx)
		if oerr != nil {
			return nil, fmt.Errorf("%w%s", oerr, requesterPaysAdvice("--user-project ID", oerr))
		}
		if !occupied {
			if _, err := g.PutIfAbsent(ctx, remoteFormatKey, bytes.NewReader(formatObject())); err != nil {
				return nil, err
			}
		}
		data, err = remote.ReadAll(ctx, g, remoteFormatKey)
		if errors.Is(err, remote.ErrNotFound) && occupied {
			return nil, fmt.Errorf("%s %w", g.URL(), ErrRemoteOccupied)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%w%s", err, requesterPaysAdvice("--user-project ID", err))
	}
	if err := checkFormat(data); err != nil {
		return nil, fmt.Errorf("%s: %w", g.URL(), err)
	}
	return c, nil
}

// RemoteSetCredentials sets the credentials file of the GCS remote named
// name to path (absolute), or with path empty removes it, so the remote
// uses Application Default Credentials again. The file is checked
// locally, never against the remote, so a broken one can be replaced
// offline or while a transfer is interrupted; the receipt, intents,
// journal, staging folder and automatic mappings stay as they are.
func (e *Engine) RemoteSetCredentials(ctx context.Context, name, path string) (*RemoteConfig, error) {
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := e.Remote(name)
	if err != nil {
		return nil, err
	}
	if c.Kind != RemoteKindGCS {
		return nil, fmt.Errorf("remote %s: %w", name, ErrNotGCS)
	}
	if path != "" {
		if _, _, err := remote.ReadCredentialsFile(path); err != nil {
			return nil, credentialsAdvice(name, err)
		}
	}
	if c.CredentialsFile == path {
		return c, nil
	}
	c.CredentialsFile = path
	if err := e.saveRemote(c); err != nil {
		return nil, err
	}
	return c, nil
}

// ErrPullPendingHere is returned by RemoteRemove for the remote an
// unfinished pull's journal names.
var ErrPullPendingHere = errors.New("an interrupted pull from this remote must be finished first: run pair-tree remote pull")

// RemoteRemove forgets the remote named name on this machine. The remote
// keeps everything.
func (e *Engine) RemoteRemove(ctx context.Context, name string) error {
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := e.Remote(name); err != nil {
		return err
	}
	j, err := e.readJournal()
	if err != nil {
		return err
	}
	if j != nil && j.Remote == name {
		return fmt.Errorf("remote %s: %w", name, ErrPullPendingHere)
	}
	dir, err := e.s.RemoteDir(name)
	if err != nil {
		return err
	}
	// One rename hides the whole folder: the configuration, receipt and
	// cache go together.
	return e.s.RemoveTree(dir)
}

// remoteSession takes a remote's lock and opens it.
func (e *Engine) remoteSession(ctx context.Context, name string) (*RemoteConfig, remote.Remote, func() error, error) {
	return e.autoSession(ctx, name, nil)
}

// autoSession is remoteSession for a transfer that may be automatic: with
// a set, its consent is checked under the remote's lock before the
// remote is opened, so a stale request never reaches the backend.
func (e *Engine) autoSession(ctx context.Context, name string, a *AutoConsent) (*RemoteConfig, remote.Remote, func() error, error) {
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := e.Remote(name)
	if err != nil {
		unlock()
		return nil, nil, nil, err
	}
	if a != nil {
		if err := a.Check(); err != nil {
			unlock()
			return nil, nil, nil, err
		}
		if note := scopeNote(c, a.Project); note != "" {
			unlock()
			return nil, nil, nil, fmt.Errorf("%w: %s", ErrAutoStale, note)
		}
	}
	r, err := e.openRemote(ctx, c)
	if err != nil {
		unlock()
		return nil, nil, nil, err
	}
	return c, r, unlock, nil
}

func (e *Engine) readReceipt(name string) (*receipt, error) {
	p, err := e.remoteFile(name, remoteReceiptFile)
	if err != nil {
		return nil, err
	}
	var r receipt
	if err := store.ReadJSON(p, &r); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return &receipt{Agreed: map[string]doc{}}, nil
		}
		return nil, err
	}
	if r.Agreed == nil {
		r.Agreed = map[string]doc{}
	}
	return &r, nil
}

func (e *Engine) saveReceipt(name string, r *receipt) error {
	p, err := e.remoteFile(name, remoteReceiptFile)
	if err != nil {
		return err
	}
	return e.s.WriteJSON(p, r)
}

// saveView caches the remote's state; a failure only costs a rebuild. A
// view holding format-2 state goes to view-2.json, and view.json is
// removed, so an older version finds no cache it could use past the
// first format-2 generation. A view past a fence goes to view-3.json,
// and the other two are removed first: an older version then replays
// the generations from the first, and refuses at the fence. A view past
// a format-4 generation goes to view-4.json the same way, one past a
// format-5 generation to view-5.json, and one past a format-6
// generation to view-6.json.
func (e *Engine) saveView(name string, v *remoteView) {
	files := []string{remoteViewFile, remoteView2File, remoteView3File, remoteView4File, remoteView5File, remoteView6File, remoteView7File}
	file := remoteViewFile
	switch {
	case v.Format7 > 0:
		file = remoteView7File
	case v.Format6 > 0:
		file = remoteView6File
	case v.Format5 > 0:
		file = remoteView5File
	case v.Format4 > 0:
		file = remoteView4File
	case v.Fence > 0:
		file = remoteView3File
	case v.format2():
		file = remoteView2File
	}
	remove := func() bool {
		for _, other := range files {
			if other == file {
				continue
			}
			q, err := e.remoteFile(name, other)
			if err != nil {
				return false
			}
			if err := e.s.RemoveFile(q); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return false
			}
		}
		return true
	}
	if (v.Fence > 0 || v.Format4 > 0 || v.Format5 > 0 || v.Format6 > 0 || v.Format7 > 0) && !remove() {
		return
	}
	p, err := e.remoteFile(name, file)
	if err != nil {
		return
	}
	if e.s.WriteJSON(p, v) != nil {
		return
	}
	remove()
}

// readGen reads generation n, or nil if it doesn't exist.
func readGen(ctx context.Context, r remote.Remote, n int64) (*generation, string, error) {
	data, err := remote.ReadAll(ctx, r, genKey(n))
	if errors.Is(err, remote.ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var g generation
	if err := json.Unmarshal(data, &g); err != nil {
		return nil, "", fmt.Errorf("%w: generation %d: %v", ErrRemoteChanged, n, err)
	}
	return &g, sha(data), nil
}

// loadView returns the remote's state at the receipt's generation read
// to: the cache if it matches, else replayed from the newest checkpoint
// (from generation 1 without one); with a receipt behind the newest
// checkpoint and no cache of its state, the checkpoint's state. It first
// recognizes the remote as the one the receipt read, and checks the
// newest checkpoint against its generation whatever is cached: see
// docs/DESIGN.md, "Compacting the generations", Readers.
func (e *Engine) loadView(ctx context.Context, name string, r remote.Remote, rec *receipt) (*remoteView, error) {
	gen, want := rec.readTo()
	for range maxRelist {
		cp, err := soundChain(ctx, r)
		if err != nil {
			return nil, err
		}
		var k int64
		if cp != nil {
			k = cp.Gen
		}
		if gen < k {
			// Behind a checkpoint: its history recognizes the receipt.
			if gen > 0 && cp.History[gen-1] != want {
				return nil, fmt.Errorf("%w: generation %d isn't the one this machine read", ErrRemoteChanged, gen)
			}
			// The state this machine read, if it kept it, says what
			// changed since; reading on from it reaches the checkpoint.
			if gen > 0 {
				if v, err := e.cachedView(name, gen, want); err != nil {
					return nil, err
				} else if v != nil {
					return v, nil
				}
			}
			return cp.State, nil
		}
		// The remote must still hold the generation this machine last
		// read: a folder replaced by another remote mustn't pass for
		// this one.
		if gen > 0 {
			g, digest, err := readGen(ctx, r, gen)
			if err != nil {
				return nil, err
			}
			if g == nil || digest != want {
				// A checkpoint made since may cover it.
				k2, err := newestCheckpoint(ctx, r)
				if err != nil {
					return nil, err
				}
				if k2 > gen {
					continue
				}
				if g == nil {
					return nil, fmt.Errorf("%w: generation %d is gone", ErrRemoteChanged, gen)
				}
				return nil, fmt.Errorf("%w: generation %d isn't the one this machine read", ErrRemoteChanged, gen)
			}
		}
		if v, err := e.cachedView(name, gen, want); err != nil {
			return nil, err
		} else if v != nil {
			return v, nil
		}
		nv := newView()
		if cp != nil {
			nv = cp.State
		}
		moved := false
		for n := nv.Gen + 1; n <= gen; n++ {
			g, digest, err := readGen(ctx, r, n)
			if err != nil {
				return nil, err
			}
			if g == nil {
				k2, err := newestCheckpoint(ctx, r)
				if err != nil {
					return nil, err
				}
				if k2 > k {
					moved = true
					break
				}
				return nil, fmt.Errorf("%w: generation %d is gone", ErrRemoteChanged, n)
			}
			if err := nv.apply(g, digest); err != nil {
				if k2, lerr := newestCheckpoint(ctx, r); lerr == nil && k2 > k {
					moved = true
					break
				}
				return nil, err
			}
		}
		if moved {
			continue
		}
		if nv.Digest != want {
			return nil, fmt.Errorf("%w: generation %d isn't the one this machine read", ErrRemoteChanged, gen)
		}
		return nv, nil
	}
	return nil, fmt.Errorf("%w: its checkpoints kept changing; try again", ErrRemoteChanged)
}

// cachedView returns the cached view of the remote at generation gen
// with that digest, or nil without one.
func (e *Engine) cachedView(name string, gen int64, digest string) (*remoteView, error) {
	for _, file := range []string{remoteView7File, remoteView6File, remoteView5File, remoteView4File, remoteView3File, remoteView2File, remoteViewFile} {
		p, err := e.remoteFile(name, file)
		if err != nil {
			return nil, err
		}
		var v remoteView
		// A view an older version cached holds its deletions without
		// their proofs: it is replayed again.
		if err := store.ReadJSON(p, &v); err == nil && v.Gen == gen && v.Digest == digest && v.Logs != nil && v.Docs != nil && v.Starts != nil && v.proved() {
			return &v, nil
		}
	}
	return nil, nil
}

// fetchGens applies to v every generation after its own, and returns how
// many there were. A generation read counts only if no checkpoint is
// past it afterwards: when the next one is missing, or doesn't follow,
// and a checkpoint newer than v exists, v becomes that checkpoint's
// state and the reading goes on from there.
func fetchGens(ctx context.Context, r remote.Remote, v *remoteView) (int, error) {
	n := 0
	for jumps := 0; ; {
		g, digest, err := readGen(ctx, r, v.Gen+1)
		if err != nil {
			return n, err
		}
		var aerr error
		if g != nil {
			if aerr = v.apply(g, digest); aerr == nil {
				n++
				continue
			}
		}
		k, err := newestCheckpoint(ctx, r)
		if err != nil {
			return n, err
		}
		if k <= v.Gen {
			if aerr != nil {
				return n, aerr // damage
			}
			again, err := chainGoesOn(ctx, r, v)
			if err != nil {
				return n, err
			}
			if !again {
				return n, nil // the end of the chain
			}
		}
		if jumps++; jumps > maxRelist {
			return n, fmt.Errorf("%w: its checkpoints kept changing; try again", ErrRemoteChanged)
		}
		if k <= v.Gen {
			continue
		}
		cp, err := loadCheckpoint(ctx, r, k)
		if err != nil {
			return n, err
		}
		if cp == nil {
			continue // replaced again: look once more
		}
		n += int(cp.State.Gen - v.Gen)
		*v = *cp.State
	}
}

// soundChain reads the newest checkpoint (nil without one) and checks
// the chain a reader or a writer is about to trust. The newest
// checkpoint is what a machine new to the remote starts from, so every
// reader refuses a remote whose checkpoint isn't the one its generation
// names, a cached view or not; and no generation after it may be
// missing: a cached state or an interrupted push's intent mustn't carry
// a machine over a gap a lost checkpoint left.
func soundChain(ctx context.Context, r remote.Remote) (*checkpoint, error) {
	for range maxRelist {
		k, err := newestCheckpoint(ctx, r)
		if err != nil {
			return nil, err
		}
		var cp *checkpoint
		if k > 0 {
			if cp, err = loadCheckpoint(ctx, r, k); err != nil {
				return nil, err
			}
			if cp == nil {
				continue // a newer one replaced it
			}
		}
		if again, err := checkChain(ctx, r, k); err != nil {
			return nil, err
		} else if again {
			continue
		}
		return cp, nil
	}
	return nil, fmt.Errorf("%w: its checkpoints kept changing; try again", ErrRemoteChanged)
}

// checkChain checks that the remote holds every generation from the
// newest checkpoint k (from the first without one) to the last one
// listed: generations are created in order and removed only behind a
// checkpoint, so a gap there means a checkpoint is lost. It reports
// whether to look again (a newer checkpoint appeared meanwhile).
func checkChain(ctx context.Context, r remote.Remote, k int64) (bool, error) {
	keys, err := r.List(ctx, "gen")
	if err != nil {
		return false, err
	}
	have := map[int64]bool{}
	var last int64
	for _, key := range keys {
		if n, ok := parseNumbered(key, "gen/"); ok {
			have[n] = true
			last = max(last, n)
		}
	}
	for n := max(k, 1); n < last; n++ {
		if have[n] {
			continue
		}
		// A listing isn't a snapshot: one created while it ran may be
		// left out though a later one is in.
		if ok, err := r.Exists(ctx, genKey(n)); err != nil {
			return false, err
		} else if ok {
			continue
		}
		k2, err := newestCheckpoint(ctx, r)
		if err != nil {
			return false, err
		}
		if k2 > k {
			return true, nil
		}
		return false, fmt.Errorf("%w: generation %d exists, but generation %d doesn't and no checkpoint is past it: a checkpoint is lost", ErrRemoteChanged, last, n)
	}
	return false, nil
}

// chainGoesOn is asked when a reader at v found no generation after v's
// and no checkpoint past it. Before a fence that is the chain's end.
// Past one, generations are removed, so a missing one is the end only
// if no later generation exists: with one, and still neither the next
// generation nor a checkpoint past v, the checkpoint that replaced the
// missing ones is lost, and reading v as the remote's state would roll
// it back. It reports whether to read again.
func chainGoesOn(ctx context.Context, r remote.Remote, v *remoteView) (bool, error) {
	if v.Fence == 0 {
		return false, nil
	}
	keys, err := r.List(ctx, "gen")
	if err != nil {
		return false, err
	}
	var later int64
	for _, key := range keys {
		if n, ok := parseNumbered(key, "gen/"); ok && n > v.Gen && (later == 0 || n < later) {
			later = n
		}
	}
	if later == 0 {
		return false, nil
	}
	// Generations are created in order, and one is removed only behind
	// a checkpoint: what was listed arrived since the read, or one of
	// these explains it.
	if later == v.Gen+1 {
		return true, nil
	}
	if ok, err := r.Exists(ctx, genKey(v.Gen+1)); err != nil || ok {
		return ok, err
	}
	k, err := newestCheckpoint(ctx, r)
	if err != nil {
		return false, err
	}
	if k > v.Gen {
		return true, nil
	}
	return false, fmt.Errorf("%w: generation %d exists, but neither generation %d nor a checkpoint past it: a checkpoint is lost", ErrRemoteChanged, later, v.Gen+1)
}

// The local snapshot.

// localBatch is a complete batch of a local log, as the snapshot read
// it: what the planners compare, without its records, which readBatches
// reads again when one needs them (docs/DESIGN.md, "Staging", Memory).
type localBatch struct {
	ID         string
	SHA        string
	Count      int   // its records
	Start, End int64 // its offsets in the log
	log        *store.Log
}

// errLocalChanged is returned when a batch of the snapshot isn't in its
// log as the snapshot read it any more: a split or a delete ran since.
var errLocalChanged = errors.New("PairDB changed since it was read")

// readBatches calls fn with the records of each of the batches bs, a run
// of one log's snapshot, in order, read from the log one at a time: each
// must be the batch the snapshot read (its ID, offsets, record count and
// digest), else errLocalChanged.
func readBatches(bs []localBatch, fn func(i int, recs []json.RawMessage) error) error {
	for i := 0; i < len(bs); {
		// A contiguous run is read in one pass.
		j := i + 1
		for j < len(bs) && bs[j].log == bs[i].log && bs[j].Start == bs[j-1].End {
			j++
		}
		n := i
		var fnErr error // fn's own, passed on as it is
		err := bs[i].log.ReadRange(bs[i].Start, bs[j-1].End, func(b store.Batch) error {
			if n >= j {
				return fmt.Errorf("%w: %s: batch %s follows the range read", errLocalChanged, bs[i].log.Path(), b.ID)
			}
			want := bs[n]
			if b.ID != want.ID || b.Start != want.Start || b.End != want.End || len(b.Records) != want.Count {
				return fmt.Errorf("%w: %s: batch %s isn't where it was", errLocalChanged, want.log.Path(), want.ID)
			}
			obj, err := batchObject(b.ID, b.Records)
			if err != nil {
				return err
			}
			if sha(obj) != want.SHA {
				return fmt.Errorf("%w: %s: batch %s isn't the one read", errLocalChanged, want.log.Path(), want.ID)
			}
			if err := fn(n, b.Records); err != nil {
				fnErr = err
				return err
			}
			n++
			return nil
		})
		if fnErr != nil {
			return fnErr
		}
		if errors.Is(err, store.ErrLogCorrupt) {
			return fmt.Errorf("%w: %v", errLocalChanged, err)
		}
		if err != nil {
			return err
		}
		if n != j {
			return fmt.Errorf("%w: %s: batch %s is gone", errLocalChanged, bs[n].log.Path(), bs[n].ID)
		}
		i = j
	}
	return nil
}

// eachRecord calls fn with each record of the batches bs (readBatches).
func eachRecord(bs []localBatch, fn func(json.RawMessage) error) error {
	return readBatches(bs, func(_ int, recs []json.RawMessage) error {
		for _, raw := range recs {
			if err := fn(raw); err != nil {
				return err
			}
		}
		return nil
	})
}

// localDB is what push, pull and status compare with a remote: every
// published thread, worktree and project, and their logs' batches (by
// ID and digest: readBatches reads their records).
type localDB struct {
	threads   map[string]*Thread
	worktrees map[string]*Worktree
	projects  map[string]*Project
	logs      map[string][]localBatch
	// joined are the redirects joins left: scope and selections read a
	// project ID through them (docs/DESIGN.md, "Joining two projects").
	joined redirects
}

// projectOf returns the project the ID p leads to through the
// redirects.
func (db *localDB) projectOf(p string) string { return db.joined.resolve(p) }

// droppedInto lists the projects the redirects lead to p, sorted.
func (db *localDB) droppedInto(p string) []string {
	var out []string
	for id := range db.joined {
		if id != p && db.projectOf(id) == p {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// returned lists the keys of the dropped projects that aren't here and
// whose alias log on the remote holds a batch their redirect doesn't
// list as consumed: an alias or unalias recorded elsewhere since the
// join.
func (db *localDB) returned(nv *remoteView) []string {
	var out []string
	for id, r := range db.joined {
		k := projectKey(id)
		if _, onRemote := nv.Docs[k]; !onRemote || db.projects[id] != nil {
			continue
		}
		for _, b := range nv.Logs[aliasesKey(id)] {
			if !slices.Contains(r.Aliases, b.ID) {
				out = append(out, k)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// refersProject returns the project key the worktree key k's remote
// document refers to as project p: none ("") when p is a dropped
// project whose survivor is here and the worktree is too, since this
// machine's document, which names the survivor, decides.
func (db *localDB) refersProject(k, p string) string {
	if _, id, err := parseObjectKey(k); err == nil && db.keepsProject(id, p) {
		return ""
	}
	return projectKey(p)
}

// keepsProject reports whether the worktree id here keeps its project
// when a remote document names p for it: p is a dropped project and the
// worktree is in the project p leads to, so a join here moved it. Every
// document a pull writes for a worktree goes through keptProject.
func (db *localDB) keepsProject(id, p string) bool {
	w := db.worktrees[id]
	return w != nil && p != w.Project && db.projectOf(p) == w.Project && db.projects[w.Project] != nil
}

// keptProject undoes, in the document w a pull is about to write for
// the worktree id, a move back to the project a join dropped.
func (db *localDB) keptProject(id string, w *Worktree) {
	if db.keepsProject(id, w.Project) {
		w.Project = db.worktrees[id].Project
	}
}

// batchObject returns the remote object of a batch.
func batchObject(id string, records []json.RawMessage) ([]byte, error) {
	if records == nil {
		records = []json.RawMessage{}
	}
	return json.Marshal(struct {
		Batch   string            `json:"batch"`
		Records []json.RawMessage `json:"records"`
	}{id, records})
}

// parseBatchObject decodes a batch object, checking it names batch id.
func parseBatchObject(data []byte, id string) ([]json.RawMessage, error) {
	var b struct {
		Batch   string            `json:"batch"`
		Records []json.RawMessage `json:"records"`
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, err
	}
	if b.Batch != id {
		return nil, fmt.Errorf("batch object names batch %q, not %q", b.Batch, id)
	}
	for _, r := range b.Records {
		line, err := store.EncodeRecord(id, r)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(line, r) {
			return nil, fmt.Errorf("batch %s holds a record that isn't a log line", id)
		}
	}
	return b.Records, nil
}

// errStopScan ends a readBatches or eachRecord scan early, from fn.
var errStopScan = errors.New("scan stopped")

// maxSeq returns the highest seq of the records of the batches bs of log
// lk, or 0 if they hold none.
func maxSeq(lk string, bs []localBatch) (int64, error) {
	var r int64
	err := eachRecord(bs, func(raw json.RawMessage) error {
		var rec struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return fmt.Errorf("%s: %w", lk, err)
		}
		r = max(r, rec.Seq)
		return nil
	})
	return r, err
}

// readLog reads a log's batches into the snapshot: each batch's records
// are read to compute its digest, one batch at a time, and only what
// localBatch holds is kept.
func (e *Engine) readLog(log *store.Log) ([]localBatch, error) {
	var out []localBatch
	err := log.ReadBatches(func(b store.Batch) error {
		obj, err := batchObject(b.ID, b.Records)
		if err != nil {
			return err
		}
		out = append(out, localBatch{ID: b.ID, SHA: sha(obj), Count: len(b.Records), Start: b.Start, End: b.End, log: log})
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return out, err
}

// readLocal reads every published thread, worktree and project and their
// logs.
func (e *Engine) readLocal() (*localDB, error) {
	db := &localDB{threads: map[string]*Thread{}, worktrees: map[string]*Worktree{}, projects: map[string]*Project{}, logs: map[string][]localBatch{}}
	var err error
	if db.joined, err = e.redirects(); err != nil {
		return nil, err
	}
	threads, err := e.readThreads()
	if err != nil {
		return nil, err
	}
	for i := range threads {
		t := &threads[i]
		db.threads[t.ID] = t
		log, err := e.eventsLog(t.ID)
		if err != nil {
			return nil, err
		}
		if db.logs[threadKey(t.ID)], err = e.readLog(log); err != nil {
			return nil, err
		}
	}
	wts, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	for i := range wts {
		w := &wts[i]
		db.worktrees[w.ID] = w
		log, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, err
		}
		if db.logs[worktreeKey(w.ID)], err = e.readLog(log); err != nil {
			return nil, err
		}
	}
	ents, err := os.ReadDir(filepath.Join(e.s.Root(), "projects"))
	if err != nil {
		return nil, err
	}
	for _, ent := range ents {
		if !ent.IsDir() || !store.HasPrefix(ent.Name(), store.PrefixProject) {
			continue
		}
		p, err := e.Project(ent.Name())
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		db.projects[p.ID] = p
		log, err := e.s.ProjectLog(p.ID, CommitAliasesLog)
		if err != nil {
			return nil, err
		}
		if db.logs[aliasesKey(p.ID)], err = e.readLog(log); err != nil {
			return nil, err
		}
	}
	for k, b := range db.logs {
		if len(b) == 0 {
			delete(db.logs, k)
		}
	}
	return db, nil
}

// has reports whether the object key exists locally.
func (db *localDB) has(k string) bool {
	kind, id, err := parseObjectKey(k)
	if err != nil {
		return false
	}
	switch kind {
	case objWorktree:
		return db.worktrees[id] != nil
	case objThread:
		return db.threads[id] != nil
	}
	return db.projects[id] != nil
}

// docOf returns the local object's portable fields.
func (db *localDB) docOf(k string) (doc, error) {
	kind, id, err := parseObjectKey(k)
	if err != nil {
		return nil, err
	}
	switch kind {
	case objWorktree:
		return worktreeDoc(db.worktrees[id])
	case objThread:
		return threadDoc(db.threads[id])
	}
	return projectDoc(db.projects[id])
}

// logsOf returns the log keys of an object.
func logsOf(k string) []string {
	kind, id, _ := parseObjectKey(k)
	if kind == objProject {
		return []string{aliasesKey(id)}
	}
	return []string{k}
}

// recordHashes returns the blobs a worktree log's records name.
func recordHashes(records []json.RawMessage, into map[string]bool) error {
	for _, raw := range records {
		var r struct {
			Kind   string `json:"kind"`
			Before *Entry `json:"before"`
			After  *Entry `json:"after"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Kind != KindEdit {
			continue
		}
		entryHashes(r.Before, into)
		entryHashes(r.After, into)
	}
	return nil
}

// entryHashes adds the blobs an entry names: as gc marks them.
func entryHashes(ent *Entry, into map[string]bool) {
	if ent == nil {
		return
	}
	switch ent.Type {
	case TypeFile, TypeSymlink:
		into[ent.Hash] = true
	case TypeConflict:
		if ent.Merged != "" {
			into[ent.Merged] = true
		}
		for _, side := range []*Entry{ent.Base, ent.Ours, ent.Theirs} {
			entryHashes(side, into)
		}
	case TypeTree:
		for _, sub := range ent.Tree {
			entryHashes(&sub, into)
		}
	}
}

// readJournal reads an unfinished pull's journal, or nil.
func (e *Engine) readJournal() (*pullJournal, error) {
	var j pullJournal
	if err := store.ReadJSON(e.s.PullPendingPath(), &j); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &j, nil
}
