package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fantashley/pair-tree/internal/store"
)

// Query is a parsed thread search. Every part must match.
//
//   - Words: each word is in the title or in a message.
//   - Title, Body: each is in the title, or in a message's text.
//   - Model: each is in the model of a message (Event.Model).
//   - Repo: each matches a worktree the thread owns or ever attached:
//     its project's ID or identity, or the folder it was recorded from.
//   - Archived: search archived threads instead of the others.
//   - After, Before: the thread was created, or recorded an event,
//     after After and before Before (both at once).
//   - Wrote: the thread's recorded edits touched each path, and, with a
//     line range, changed lines in it (see WroteFilter).
//
// Text matches ignore case.
type Query struct {
	Words    []string
	Title    []string
	Body     []string
	Model    []string
	Repo     []string
	Archived bool
	After    time.Time
	Before   time.Time
	Wrote    []WroteFilter
	// InProject and InWorktree limit the search to the threads tied to
	// a worktree of that project, or to that worktree: one the thread
	// owns or ever attached, or has guest edits in. No qualifier sets
	// them: the caller does (the web UI's scoped search).
	InProject  string
	InWorktree string
}

// WroteFilter is a wrote:PATH#La-Lb qualifier. From and To are 1-based
// lines, both 0 for the whole file.
//
// An edit matches if it is the thread's and wrote, deleted or renamed
// Path (from or to). With a line range, a write or rename must also
// change a line in it: Pairtree takes the edit's changed span, from the
// first to the last line of the new contents that differ from the old
// (found by trimming the lines both share at the start and the end), and
// matches when that span meets the range. A deletion of lines counts as
// a change at the line that follows it. Deleting the file matches any
// range.
type WroteFilter struct {
	Path     string
	From, To int
}

// ParseQuery parses a search query: words and qualifiers separated by
// spaces, where "double quotes" group words. Qualifiers are title:,
// body:, model:, repo:, is:archived, after:DATE, before:DATE and
// wrote:PATH[#La[-Lb]]. A DATE is YYYY-MM-DD, in local time, or an
// RFC 3339 time; after: a date means after that day ends, and before:
// means before it starts.
func ParseQuery(q string) (*Query, error) {
	toks, err := tokenize(q)
	if err != nil {
		return nil, err
	}
	out := &Query{}
	for _, tok := range toks {
		key, val, ok := strings.Cut(tok.text, ":")
		if !ok || tok.quotedKey {
			out.Words = append(out.Words, tok.text)
			continue
		}
		switch key {
		case "title", "body", "model", "repo", "is", "after", "before", "wrote":
			if val == "" {
				return nil, fmt.Errorf("%s needs a value", tok.text)
			}
		}
		switch key {
		case "title":
			out.Title = append(out.Title, val)
		case "body":
			out.Body = append(out.Body, val)
		case "model":
			out.Model = append(out.Model, val)
		case "repo":
			out.Repo = append(out.Repo, val)
		case "is":
			if val != "archived" {
				return nil, fmt.Errorf("is:%s: only is:archived is supported", val)
			}
			out.Archived = true
		case "after", "before":
			t, err := parseDate(val, key == "after")
			if err != nil {
				return nil, fmt.Errorf("%s:%s: %w", key, val, err)
			}
			if key == "after" && t.After(out.After) {
				out.After = t
			}
			if key == "before" && (out.Before.IsZero() || t.Before(out.Before)) {
				out.Before = t
			}
		case "wrote":
			f, err := parseWrote(val)
			if err != nil {
				return nil, fmt.Errorf("wrote:%s: %w", val, err)
			}
			out.Wrote = append(out.Wrote, f)
		default:
			out.Words = append(out.Words, tok.text)
		}
	}
	return out, nil
}

type token struct {
	text string
	// quotedKey says a quote began before the first colon, so the token
	// is a phrase, not a qualifier.
	quotedKey bool
}

func tokenize(q string) ([]token, error) {
	var out []token
	var cur strings.Builder
	inQuote, have, quotedKey := false, false, false
	for _, r := range q {
		switch {
		case r == '"':
			if !have || !strings.Contains(cur.String(), ":") {
				quotedKey = true
			}
			inQuote, have = !inQuote, true
		case unicode.IsSpace(r) && !inQuote:
			if have {
				out = append(out, token{cur.String(), quotedKey})
			}
			cur.Reset()
			have, quotedKey = false, false
		default:
			cur.WriteRune(r)
			have = true
		}
	}
	if inQuote {
		return nil, errors.New("unclosed quote")
	}
	if have {
		out = append(out, token{cur.String(), quotedKey})
	}
	return out, nil
}

func parseDate(s string, endOfDay bool) (time.Time, error) {
	if t, err := time.ParseInLocation(time.DateOnly, s, time.Local); err == nil {
		if endOfDay {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, errors.New("not a date (YYYY-MM-DD) or an RFC 3339 time")
	}
	return t, nil
}

// lineSuffix matches the line range that may end a wrote: value.
var lineSuffix = regexp.MustCompile(`^(.*)#L([0-9]+)(?:-L?([0-9]+))?$`)

// parseWrote parses PATH, PATH#La or PATH#La-Lb. Only a suffix of that
// form is a line range, so a path may hold '#' (notes#2.md).
func parseWrote(s string) (WroteFilter, error) {
	p := s
	m := lineSuffix.FindStringSubmatch(s)
	if m != nil {
		p = m[1]
	}
	p = strings.TrimPrefix(p, "./")
	if err := CheckPath(p); err != nil {
		return WroteFilter{}, err
	}
	f := WroteFilter{Path: p}
	if m == nil {
		return f, nil
	}
	var err error
	if f.From, err = strconv.Atoi(m[2]); err != nil || f.From < 1 {
		return WroteFilter{}, fmt.Errorf("line %q: lines start at 1", m[2])
	}
	f.To = f.From
	if m[3] != "" {
		if f.To, err = strconv.Atoi(m[3]); err != nil || f.To < 1 {
			return WroteFilter{}, fmt.Errorf("line %q: lines start at 1", m[3])
		}
	}
	if f.To < f.From {
		return WroteFilter{}, fmt.Errorf("lines %d-%d run backwards", f.From, f.To)
	}
	return f, nil
}

// SearchThreads returns the threads that match the query, most recently
// updated first. See ParseQuery and Query.
func (e *Engine) SearchThreads(q *Query) ([]ThreadSummary, error) {
	return e.SearchThreadsContext(context.Background(), q)
}

// SearchThreadsContext is SearchThreads for a caller with a deadline:
// it stops with the context's error between threads and between the
// batches of the logs it scans, and waits for the blob guard (wrote:)
// only as long.
func (e *Engine) SearchThreadsContext(ctx context.Context, q *Query) ([]ThreadSummary, error) {
	threads, err := e.readThreads()
	if err != nil {
		return nil, err
	}
	var wrote map[string][]bool
	if len(q.Wrote) > 0 {
		// wrote: reads blobs: the guard keeps gc from deleting one
		// meanwhile.
		guard, err := e.s.Lock(ctx)
		if err != nil {
			return nil, err
		}
		defer guard.Release()
		if wrote, err = e.wroteBy(ctx, q.Wrote); err != nil {
			return nil, err
		}
	}
	var repos map[string]*Project
	var wts map[string]*Worktree
	var guests map[string]map[string]bool
	scoped := q.InProject != "" || q.InWorktree != ""
	if len(q.Repo) > 0 || scoped {
		all, err := e.listWorktrees("", true)
		if err != nil {
			return nil, err
		}
		if guests, err = e.guestWorktrees(ctx, all); err != nil {
			return nil, err
		}
		wts = map[string]*Worktree{}
		repos = map[string]*Project{}
		for i := range all {
			w := &all[i]
			wts[w.ID] = w
			if _, ok := repos[w.Project]; !ok {
				p, err := e.Project(w.Project)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return nil, err
				}
				repos[w.Project] = p
			}
		}
	}
	var keep []Thread
	for _, t := range threads {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if t.Archived != q.Archived {
			continue
		}
		if len(q.Wrote) > 0 {
			hits := wrote[t.ID]
			ok := len(hits) == len(q.Wrote)
			for _, h := range hits {
				ok = ok && h
			}
			if !ok {
				continue
			}
		}
		if !containsAll(t.Title, q.Title) {
			continue
		}
		events, err := e.EventsContext(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		if !matchText(t, events, q) || !matchTime(t, events, q) {
			continue
		}
		if len(q.Repo) > 0 || scoped {
			ids := tiedWorktrees(t, events, wts, guests[t.ID])
			if !matchRepo(ids, q.Repo, wts, repos) || !inScope(ids, q, wts) {
				continue
			}
		}
		keep = append(keep, t)
	}
	return e.summariesContext(ctx, keep)
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !containsFold(s, sub) {
			return false
		}
	}
	return true
}

func matchText(t Thread, events []Event, q *Query) bool {
	inBody := func(s string) bool {
		for _, ev := range events {
			if ev.Kind == EventMessage && containsFold(ev.Text, s) {
				return true
			}
		}
		return false
	}
	for _, s := range q.Body {
		if !inBody(s) {
			return false
		}
	}
	for _, s := range q.Model {
		found := false
		for _, ev := range events {
			if ev.Kind == EventMessage && ev.Model != "" && containsFold(ev.Model, s) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	for _, s := range q.Words {
		if !containsFold(t.Title, s) && !inBody(s) {
			return false
		}
	}
	return true
}

func matchTime(t Thread, events []Event, q *Query) bool {
	if q.After.IsZero() && q.Before.IsZero() {
		return true
	}
	in := func(x time.Time) bool {
		return (q.After.IsZero() || x.After(q.After) || x.Equal(q.After)) &&
			(q.Before.IsZero() || x.Before(q.Before))
	}
	if in(t.Created) {
		return true
	}
	for _, ev := range events {
		if in(ev.Time) {
			return true
		}
	}
	return false
}

// tiedWorktrees returns the worktrees a thread owns, ever attached or
// had at an event, or has guest edits in.
func tiedWorktrees(t Thread, events []Event, wts map[string]*Worktree, guests map[string]bool) map[string]bool {
	ids := maps.Clone(guests)
	if ids == nil {
		ids = map[string]bool{}
	}
	for id, w := range wts {
		if w.Owner == t.ID {
			ids[id] = true
		}
	}
	for _, ev := range events {
		if ev.Worktree != "" {
			ids[ev.Worktree] = true
		}
		for id := range ev.Heads {
			ids[id] = true
		}
	}
	return ids
}

// inScope reports whether one of a thread's worktrees is the query's
// worktree, or in its project.
func inScope(ids map[string]bool, q *Query, wts map[string]*Worktree) bool {
	if q.InProject == "" && q.InWorktree == "" {
		return true
	}
	for id := range ids {
		w := wts[id]
		if w == nil {
			continue
		}
		if (q.InWorktree == "" || id == q.InWorktree) && (q.InProject == "" || w.Project == q.InProject) {
			return true
		}
	}
	return false
}

func matchRepo(ids map[string]bool, subs []string, wts map[string]*Worktree, projects map[string]*Project) bool {
	for _, sub := range subs {
		found := false
		for id := range ids {
			w := wts[id]
			if w == nil {
				continue
			}
			p := projects[w.Project]
			if w.Project == sub || containsFold(w.Repo, sub) ||
				p != nil && (containsFold(p.Identity, sub) || containsFold(p.Root, sub)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// wroteBy scans every worktree's edits, tombstoned ones included, and
// returns for each thread which of the filters its edits match.
func (e *Engine) wroteBy(ctx context.Context, filters []WroteFilter) (map[string][]bool, error) {
	all, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	out := map[string][]bool{}
	for _, w := range all {
		log, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, err
		}
		err = log.ReadBatches(func(b store.Batch) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, raw := range b.Records {
				var h struct {
					Kind   string `json:"kind"`
					Thread string `json:"thread"`
					Path   string `json:"path"`
					From   string `json:"from"`
				}
				if err := json.Unmarshal(raw, &h); err != nil {
					return fmt.Errorf("worktree %s: %w", w.ID, err)
				}
				if h.Kind != KindEdit || h.Thread == "" {
					continue
				}
				for i, f := range filters {
					if h.Path != f.Path && h.From != f.Path {
						continue
					}
					if hits := out[h.Thread]; hits != nil && hits[i] {
						continue
					}
					var ed Edit
					if err := json.Unmarshal(raw, &ed); err != nil {
						return fmt.Errorf("worktree %s: %w", w.ID, err)
					}
					ok, err := e.EditTouches(ed, f)
					if err != nil {
						return err
					}
					if ok {
						if out[h.Thread] == nil {
							out[h.Thread] = make([]bool, len(filters))
						}
						out[h.Thread][i] = true
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// EditTouches reports whether ed, an edit at f's path, matches f. See
// WroteFilter. It reads blobs for a line range: the caller holds the
// blob guard.
func (e *Engine) EditTouches(ed Edit, f WroteFilter) (bool, error) {
	if f.From == 0 {
		return true, nil
	}
	if ed.After != nil && ed.After.Type == TypeGitlink || ed.Op == OpDelete && ed.Before != nil && ed.Before.Type == TypeGitlink {
		return false, nil // a submodule has no lines
	}
	if ed.Op == OpDelete || ed.Op == OpRename && ed.From == f.Path {
		return true, nil // the path's lines all went
	}
	if ed.After == nil {
		return false, nil
	}
	if ed.After.Type == TypeConflict {
		return true, nil // which lines a conflict touches isn't known
	}
	var before []byte
	if ed.Before != nil && ed.Before.Type == ed.After.Type && ed.Before.Hash != "" {
		if ed.Before.Hash == ed.After.Hash {
			return false, nil // a mode change or a rename: no line changed
		}
		var err error
		if before, err = e.s.GetBlob(ed.Before.Hash); err != nil {
			return false, err
		}
	}
	after, err := e.s.GetBlob(ed.After.Hash)
	if err != nil {
		return false, err
	}
	from, to := changedSpan(before, after)
	return from <= f.To && to >= f.From, nil
}

// changedSpan returns the 1-based lines of after that differ from
// before, from the first to the last, after trimming the lines they
// share at the start and the end. When lines were only deleted, the span
// is the line after the deletion.
func changedSpan(before, after []byte) (from, to int) {
	a, b := splitLines(before), splitLines(after)
	pre := 0
	for pre < len(a) && pre < len(b) && bytes.Equal(a[pre], b[pre]) {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && bytes.Equal(a[len(a)-1-suf], b[len(b)-1-suf]) {
		suf++
	}
	from, to = pre+1, len(b)-suf
	if to < from {
		to = from
	}
	return from, to
}

func splitLines(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	lines := bytes.SplitAfter(data, []byte("\n"))
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// guestWorktrees scans the worktrees' edits for guest edits and returns,
// for each thread, the worktrees it has guest edits in.
func (e *Engine) guestWorktrees(ctx context.Context, all []Worktree) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	for _, w := range all {
		log, err := e.s.WorktreeLog(w.ID, EditsLog)
		if err != nil {
			return nil, err
		}
		err = log.ReadBatches(func(b store.Batch) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, raw := range b.Records {
				var h struct {
					Kind   string `json:"kind"`
					Thread string `json:"thread"`
					Guest  bool   `json:"guest"`
				}
				if err := json.Unmarshal(raw, &h); err != nil {
					return fmt.Errorf("worktree %s: %w", w.ID, err)
				}
				if h.Kind == KindEdit && h.Guest && h.Thread != "" {
					if out[h.Thread] == nil {
						out[h.Thread] = map[string]bool{}
					}
					out[h.Thread][w.ID] = true
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
