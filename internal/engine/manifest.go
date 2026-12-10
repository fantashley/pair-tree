package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"
)

// Entry types and file modes. See docs/DESIGN.md, "Manifest entries".
const (
	TypeFile     = "file"
	TypeSymlink  = "symlink"
	TypeConflict = "conflict"
	// TypeGitlink is a submodule: the commit its repository has checked
	// out. See docs/DESIGN.md, "Submodules".
	TypeGitlink = "gitlink"
	// TypeTree is a conflict side that is a whole subtree: a type
	// conflict folded from a prefix collision. It is never a manifest
	// entry itself.
	TypeTree = "tree"

	ModeFile       = "100644"
	ModeExecutable = "100755"
)

// Conflict kinds. See docs/DESIGN.md, "Merge policy".
const (
	ConflictText         = "text"
	ConflictBinary       = "binary"
	ConflictModifyDelete = "modify-delete"
	ConflictType         = "type"
	ConflictSymlink      = "symlink"
	ConflictGitlink      = "gitlink"
)

// Entry is one path's state in a manifest: a file with its mode, a symbolic
// link whose target is the blob, a submodule's commit (a gitlink), or an
// unresolved conflict.
//
// Hash names a blob in the store: the SHA-256 of the raw bytes (a file's
// contents, or a link's target).
type Entry struct {
	Type string
	Mode string // files only
	Hash string // files and symlinks
	// OID is a gitlink's commit: a Git object id, not a blob.
	OID string

	// Conflicts only. A nil side is absent. Merged is a text conflict's
	// file with conflict markers, its disk form.
	Kind               string
	Base, Ours, Theirs *Entry
	Merged             string

	// Tree is a TypeTree side's entries, by path relative to the
	// conflict's path.
	Tree Manifest
}

// Tree returns a conflict side holding the subtree m.
func Tree(m Manifest) Entry { return Entry{Type: TypeTree, Tree: m} }

// File returns a file entry.
func File(mode, hash string) Entry { return Entry{Type: TypeFile, Mode: mode, Hash: hash} }

// Symlink returns a symlink entry.
func Symlink(hash string) Entry { return Entry{Type: TypeSymlink, Hash: hash} }

// Gitlink returns a gitlink entry: a submodule at commit oid.
func Gitlink(oid string) Entry { return Entry{Type: TypeGitlink, OID: oid} }

type fileJSON struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
	Hash string `json:"hash"`
}

type symlinkJSON struct {
	Type string `json:"type"`
	Hash string `json:"hash"`
}

type gitlinkJSON struct {
	Type string `json:"type"`
	OID  string `json:"oid"`
}

type conflictJSON struct {
	Type   string `json:"type"`
	Kind   string `json:"kind"`
	Base   *Entry `json:"base"`
	Ours   *Entry `json:"ours"`
	Theirs *Entry `json:"theirs"`
	Merged string `json:"merged,omitempty"`
}

type treeJSON struct {
	Type string   `json:"type"`
	Tree Manifest `json:"tree"`
}

// MarshalJSON writes only the fields of the entry's type.
func (e Entry) MarshalJSON() ([]byte, error) {
	validate := e.Validate
	if e.Type == TypeTree {
		validate = e.validateSide // only ever a conflict's side
	}
	if err := validate(); err != nil {
		return nil, err
	}
	switch e.Type {
	case TypeFile:
		return json.Marshal(fileJSON{e.Type, e.Mode, e.Hash})
	case TypeSymlink:
		return json.Marshal(symlinkJSON{e.Type, e.Hash})
	case TypeTree:
		return json.Marshal(treeJSON{e.Type, e.Tree})
	case TypeGitlink:
		return json.Marshal(gitlinkJSON{e.Type, e.OID})
	default:
		return json.Marshal(conflictJSON{e.Type, e.Kind, e.Base, e.Ours, e.Theirs, e.Merged})
	}
}

// UnmarshalJSON reads an entry and validates it.
func (e *Entry) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type   string   `json:"type"`
		Mode   string   `json:"mode"`
		Hash   string   `json:"hash"`
		OID    string   `json:"oid"`
		Kind   string   `json:"kind"`
		Base   *Entry   `json:"base"`
		Ours   *Entry   `json:"ours"`
		Theirs *Entry   `json:"theirs"`
		Merged string   `json:"merged"`
		Tree   Manifest `json:"tree"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("manifest entry: %w", err)
	}
	*e = Entry(raw)
	if e.Type == TypeTree {
		// Only a conflict's side, which validates it as one.
		return e.validateSide()
	}
	return e.Validate()
}

func (e Entry) hasConflictFields() bool {
	return e.Kind != "" || e.Base != nil || e.Ours != nil || e.Theirs != nil || e.Merged != ""
}

// Validate checks that the entry is well formed: a known type with exactly
// the fields that type has.
func (e Entry) Validate() error {
	switch e.Type {
	case TypeFile:
		if e.Mode != ModeFile && e.Mode != ModeExecutable {
			return fmt.Errorf("file entry with mode %q", e.Mode)
		}
		if !validHash(e.Hash) {
			return fmt.Errorf("file entry with hash %q", e.Hash)
		}
		if e.hasConflictFields() || e.Tree != nil || e.OID != "" {
			return errors.New("file entry with extra fields")
		}
	case TypeSymlink:
		if !validHash(e.Hash) {
			return fmt.Errorf("symlink entry with hash %q", e.Hash)
		}
		if e.Mode != "" || e.OID != "" || e.hasConflictFields() || e.Tree != nil {
			return errors.New("symlink entry with extra fields")
		}
	case TypeGitlink:
		if !ValidOID(e.OID) {
			return fmt.Errorf("gitlink entry with oid %q", e.OID)
		}
		if e.Mode != "" || e.Hash != "" || e.hasConflictFields() || e.Tree != nil {
			return errors.New("gitlink entry with extra fields")
		}
	case TypeConflict:
		switch e.Kind {
		case ConflictText, ConflictBinary, ConflictModifyDelete, ConflictType, ConflictSymlink, ConflictGitlink:
		case "":
			return errors.New("conflict entry without a kind")
		default:
			return fmt.Errorf("conflict entry of unknown kind %q", e.Kind)
		}
		if e.Mode != "" || e.Hash != "" || e.OID != "" || e.Tree != nil {
			return errors.New("conflict entry with a mode, hash, oid or tree")
		}
		if (e.Kind == ConflictText) != (e.Merged != "") {
			return errors.New("a text conflict, and only one, has a merged file")
		}
		if e.Merged != "" && !validHash(e.Merged) {
			return fmt.Errorf("conflict entry with merged hash %q", e.Merged)
		}
		if e.Kind == ConflictText && (e.Ours == nil || e.Ours.Type != TypeFile || e.Theirs == nil || e.Theirs.Type != TypeFile) {
			return errors.New("text conflict whose sides aren't both files")
		}
		if e.Kind == ConflictGitlink && (e.Ours == nil || e.Ours.Type != TypeGitlink || e.Theirs == nil || e.Theirs.Type != TypeGitlink) {
			return errors.New("gitlink conflict whose sides aren't both gitlinks")
		}
		for _, side := range []*Entry{e.Base, e.Ours, e.Theirs} {
			if side == nil {
				continue
			}
			if err := side.validateSide(); err != nil {
				return fmt.Errorf("conflict side: %w", err)
			}
		}
	default:
		return fmt.Errorf("manifest entry of unknown type %q", e.Type)
	}
	return nil
}

// validateSide checks a conflict's side: a file, a symbolic link, or a
// subtree of them.
func (e Entry) validateSide() error {
	switch e.Type {
	case TypeConflict:
		return errors.New("a conflict as a side")
	case TypeTree:
		if e.Mode != "" || e.Hash != "" || e.OID != "" || e.hasConflictFields() {
			return errors.New("tree side with extra fields")
		}
		if len(e.Tree) == 0 {
			return errors.New("empty tree side")
		}
		for p, ent := range e.Tree {
			if err := CheckPath(p); err != nil {
				return err
			}
			if ent.Type != TypeFile && ent.Type != TypeSymlink && ent.Type != TypeGitlink {
				return fmt.Errorf("tree side holding a %s at %s", ent.Type, p)
			}
			if err := ent.Validate(); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		}
		// A side can't hold a file with paths below it either.
		for p := range e.Tree {
			for a := parentPath(p); a != ""; a = parentPath(a) {
				if _, ok := e.Tree[a]; ok {
					return fmt.Errorf("tree side with a file at %s and %s below it", a, p)
				}
			}
		}
		return nil
	}
	return e.Validate()
}

// Equal reports whether two entries, either of which may be nil (absent),
// are the same.
func (e *Entry) Equal(o *Entry) bool {
	if e == nil || o == nil {
		return e == o
	}
	return e.Type == o.Type && e.Mode == o.Mode && e.Hash == o.Hash && e.OID == o.OID && e.Kind == o.Kind &&
		e.Merged == o.Merged && e.Base.Equal(o.Base) && e.Ours.Equal(o.Ours) && e.Theirs.Equal(o.Theirs) &&
		maps.EqualFunc(e.Tree, o.Tree, func(a, b Entry) bool { return (&a).Equal(&b) })
}

// ValidOID reports whether oid is a full Git object id: 40 (SHA-1) or 64
// (SHA-256) lowercase hex digits.
func ValidOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Manifest maps a worktree's paths to their entries. Paths are relative,
// slash-separated and pass CheckPath.
type Manifest map[string]Entry

// UnmarshalJSON reads a manifest and checks every path.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	var raw map[string]Entry
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for p, ent := range raw {
		if err := CheckPath(p); err != nil {
			return err
		}
		if ent.Type == TypeTree {
			return fmt.Errorf("manifest entry of type %s at %s: only a conflict's side can be one", ent.Type, p)
		}
	}
	*m = raw
	return nil
}

// Clone returns a copy of m. Entries share their conflict sides, which are
// never modified in place.
func (m Manifest) Clone() Manifest {
	out := make(Manifest, len(m))
	for p, e := range m {
		out[p] = e
	}
	return out
}

// ErrBadPath is returned for a path a manifest can't hold.
var ErrBadPath = errors.New("bad path")

// CheckPath reports whether p can be a manifest path: non-empty, valid
// UTF-8 (so it survives JSON unchanged), relative and slash-separated, with
// no empty, "." or ".." component, no NUL or backslash, and no component
// that is ".git" in any letter case, so that writing it can never land
// outside a checkout or inside its repository.
func CheckPath(p string) error {
	if p == "" || !utf8.ValidString(p) || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") {
		return fmt.Errorf("%w: %q", ErrBadPath, p)
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." || strings.EqualFold(c, ".git") {
			return fmt.Errorf("%w: %q", ErrBadPath, p)
		}
	}
	return nil
}

// Edit ops and origins. See docs/DESIGN.md, "Edits".
const (
	OpWrite  = "write"
	OpDelete = "delete"
	OpRename = "rename"

	OriginImport   = "import"
	OriginSync     = "sync"
	OriginMerge    = "merge"
	OriginRevert   = "revert"
	OriginResolve  = "resolve"
	OriginConflict = "conflict"
)

// Record kinds in edits.jsonl. An edit has no kind.
const (
	KindEdit   = ""
	KindMerge  = "merge"
	KindCommit = "commit"
)

// Author kinds.
const (
	AuthorHuman   = "human"
	AuthorAgent   = "agent"
	AuthorUnknown = "unknown"
)

// Author says who made an edit.
type Author struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	// Model is the model behind an agent's edit, when the agent's
	// integration reported it (see docs/DESIGN.md, "Models").
	Model string `json:"model,omitempty"`
}

// String returns the author's name, or its kind if it has none, with
// its model after it, if known.
func (a Author) String() string {
	s := a.Name
	if s == "" {
		s = a.Kind
	}
	if a.Model != "" {
		s += " (" + a.Model + ")"
	}
	return s
}

// StateRef names a worktree's state: its contents after record Seq.
type StateRef struct {
	Worktree string `json:"worktree"`
	Seq      int64  `json:"seq"`
}

// RecordHead is the part of every edits.jsonl record that replay looks at.
type RecordHead struct {
	Seq   int64  `json:"seq"`
	Batch string `json:"batch,omitempty"`
	Kind  string `json:"kind,omitempty"`
}

// Edit is a change to one path, recorded in edits.jsonl.
//
// For a write, Before is the entry it replaced (nil if the path was absent)
// and After the new one. For a delete, Before is the entry removed. For a
// rename, From is the old path, Before its entry, and After the entry
// written at Path, which was absent. Src is, for a merge edit, the source
// state it merged, and for a revert's write, the state it restores (in
// its own worktree).
type Edit struct {
	Seq    int64     `json:"seq"`
	Batch  string    `json:"batch,omitempty"`
	Time   time.Time `json:"time"`
	Op     string    `json:"op"`
	Path   string    `json:"path"`
	From   string    `json:"from,omitempty"`
	Before *Entry    `json:"before"`
	After  *Entry    `json:"after"`
	Thread string    `json:"thread,omitempty"`
	// Event is the turn the edit was made in: the event (a user
	// message) that opened Thread's turn, or that launched the
	// background subagent that made it, or 0 when no turn was open.
	// Edits recorded before it existed have none: blame derives theirs
	// from the thread's events (see Engine.turnEvent and blamer.event).
	Event *int64 `json:"event,omitempty"`
	// Guest marks an edit a session recorded in a worktree its thread
	// doesn't own: Thread is the session's thread, not the owner. See
	// docs/DESIGN.md, "Guest checkouts".
	Guest  bool      `json:"guest,omitempty"`
	Author Author    `json:"author"`
	Origin string    `json:"origin"`
	Src    *StateRef `json:"src,omitempty"`
	// Undo lists the guest edits an undo edit (origin revert, by
	// `thread undo`) compensates. See docs/DESIGN.md, "Undoing guest
	// edits".
	Undo []int64 `json:"undo,omitempty"`
	// Commit is the commit HEAD moved to, for a checkout edit (origin
	// checkout). See docs/DESIGN.md, "Checked-out commits".
	Commit string `json:"commit,omitempty"`
}

// Apply applies e to m in place. It checks that the edit's Before matches
// m, so a log that doesn't fit its starting manifest is reported rather
// than replayed into a wrong state.
func (m Manifest) Apply(e Edit) error {
	if err := CheckPath(e.Path); err != nil {
		return fmt.Errorf("edit %d: %w", e.Seq, err)
	}
	cur, ok := m[e.Path]
	var curp *Entry
	if ok {
		curp = &cur
	}
	switch e.Op {
	case OpWrite:
		if e.After == nil {
			return fmt.Errorf("edit %d: write of %s without an entry", e.Seq, e.Path)
		}
		if !curp.Equal(e.Before) {
			return fmt.Errorf("edit %d: %s doesn't match the edit's before entry", e.Seq, e.Path)
		}
		if err := e.After.Validate(); err != nil {
			return fmt.Errorf("edit %d: %w", e.Seq, err)
		}
		m[e.Path] = *e.After
	case OpDelete:
		if curp == nil || !curp.Equal(e.Before) {
			return fmt.Errorf("edit %d: deleted path %s doesn't match the edit's before entry", e.Seq, e.Path)
		}
		delete(m, e.Path)
	case OpRename:
		if err := CheckPath(e.From); err != nil {
			return fmt.Errorf("edit %d: %w", e.Seq, err)
		}
		from, ok := m[e.From]
		if !ok || !(&from).Equal(e.Before) {
			return fmt.Errorf("edit %d: renamed path %s doesn't match the edit's before entry", e.Seq, e.From)
		}
		if curp != nil || e.From == e.Path {
			return fmt.Errorf("edit %d: rename onto %s, which exists", e.Seq, e.Path)
		}
		if e.After == nil {
			return fmt.Errorf("edit %d: rename to %s without an entry", e.Seq, e.Path)
		}
		if err := e.After.Validate(); err != nil {
			return fmt.Errorf("edit %d: %w", e.Seq, err)
		}
		delete(m, e.From)
		m[e.Path] = *e.After
	default:
		return fmt.Errorf("edit %d: unknown op %q", e.Seq, e.Op)
	}
	return nil
}
