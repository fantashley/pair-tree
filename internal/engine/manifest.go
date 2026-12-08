package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Entry types and file modes. See docs/DESIGN.md, "Manifest entries".
const (
	TypeFile     = "file"
	TypeSymlink  = "symlink"
	TypeConflict = "conflict"

	ModeFile       = "100644"
	ModeExecutable = "100755"
)

// Entry is one path's state in a manifest: a file with its mode, a symbolic
// link whose target is the blob, or an unresolved conflict.
//
// Hash names a blob in the store: the SHA-256 of the raw bytes (a file's
// contents, or a link's target).
type Entry struct {
	Type string
	Mode string // files only
	Hash string // files and symlinks

	// Conflicts only. A nil side is absent.
	Kind               string
	Base, Ours, Theirs *Entry
}

// File returns a file entry.
func File(mode, hash string) Entry { return Entry{Type: TypeFile, Mode: mode, Hash: hash} }

// Symlink returns a symlink entry.
func Symlink(hash string) Entry { return Entry{Type: TypeSymlink, Hash: hash} }

type fileJSON struct {
	Type string `json:"type"`
	Mode string `json:"mode"`
	Hash string `json:"hash"`
}

type symlinkJSON struct {
	Type string `json:"type"`
	Hash string `json:"hash"`
}

type conflictJSON struct {
	Type   string `json:"type"`
	Kind   string `json:"kind"`
	Base   *Entry `json:"base"`
	Ours   *Entry `json:"ours"`
	Theirs *Entry `json:"theirs"`
}

// MarshalJSON writes only the fields of the entry's type.
func (e Entry) MarshalJSON() ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	switch e.Type {
	case TypeFile:
		return json.Marshal(fileJSON{e.Type, e.Mode, e.Hash})
	case TypeSymlink:
		return json.Marshal(symlinkJSON{e.Type, e.Hash})
	default:
		return json.Marshal(conflictJSON{e.Type, e.Kind, e.Base, e.Ours, e.Theirs})
	}
}

// UnmarshalJSON reads an entry and validates it.
func (e *Entry) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type   string `json:"type"`
		Mode   string `json:"mode"`
		Hash   string `json:"hash"`
		Kind   string `json:"kind"`
		Base   *Entry `json:"base"`
		Ours   *Entry `json:"ours"`
		Theirs *Entry `json:"theirs"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("manifest entry: %w", err)
	}
	*e = Entry(raw)
	return e.Validate()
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
		if e.Kind != "" || e.Base != nil || e.Ours != nil || e.Theirs != nil {
			return errors.New("file entry with conflict fields")
		}
	case TypeSymlink:
		if !validHash(e.Hash) {
			return fmt.Errorf("symlink entry with hash %q", e.Hash)
		}
		if e.Mode != "" || e.Kind != "" || e.Base != nil || e.Ours != nil || e.Theirs != nil {
			return errors.New("symlink entry with extra fields")
		}
	case TypeConflict:
		if e.Kind == "" {
			return errors.New("conflict entry without a kind")
		}
		if e.Mode != "" || e.Hash != "" {
			return errors.New("conflict entry with a mode or hash")
		}
		for _, side := range []*Entry{e.Base, e.Ours, e.Theirs} {
			if side == nil {
				continue
			}
			if side.Type == TypeConflict {
				return errors.New("conflict entry with a conflict as a side")
			}
			if err := side.Validate(); err != nil {
				return fmt.Errorf("conflict side: %w", err)
			}
		}
	default:
		return fmt.Errorf("manifest entry of unknown type %q", e.Type)
	}
	return nil
}

// Equal reports whether two entries, either of which may be nil (absent),
// are the same.
func (e *Entry) Equal(o *Entry) bool {
	if e == nil || o == nil {
		return e == o
	}
	return e.Type == o.Type && e.Mode == o.Mode && e.Hash == o.Hash && e.Kind == o.Kind &&
		e.Base.Equal(o.Base) && e.Ours.Equal(o.Ours) && e.Theirs.Equal(o.Theirs)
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
	for p := range raw {
		if err := CheckPath(p); err != nil {
			return err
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
// written at Path, which was absent.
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
	Author Author    `json:"author"`
	Origin string    `json:"origin"`
	Src    *StateRef `json:"src,omitempty"`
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
