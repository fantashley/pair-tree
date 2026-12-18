package web

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/highlight"
)

// view returns the history index, checked against PairDB.
func (rq *request) view() (*engine.HistoryView, error) {
	return rq.s.hist.View(rq.ctx)
}

// when is a time as pages show it: how long ago, and in full.
type when struct {
	Ago, Full string
}

func (s *Server) when(t time.Time) when {
	if t.IsZero() {
		return when{}
	}
	d := s.Now().Sub(t)
	var ago string
	switch {
	case d < 0:
		ago = t.Local().Format("2006-01-02")
	case d < time.Minute:
		ago = "just now"
	case d < time.Hour:
		ago = fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 24*time.Hour:
		ago = fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d < 30*24*time.Hour:
		ago = fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	default:
		ago = t.Local().Format("2006-01-02")
	}
	return when{Ago: ago, Full: t.Local().Format("2006-01-02 15:04:05 MST")}
}

// who is an author as pages show it.
type who struct {
	// Kind is agent, human, unknown, git or system: the colour.
	Kind, Name, Model string
}

func authorOf(a engine.Author) who {
	w := who{Kind: a.Kind, Name: a.Name, Model: a.Model}
	switch a.Kind {
	case engine.AuthorAgent, engine.AuthorHuman:
	default:
		w.Kind = engine.AuthorUnknown
	}
	if w.Name == "" {
		w.Name = w.Kind
	}
	return w
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// firstLine is the first non-empty line of s, cut to n runes.
func firstLine(s string, n int) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			r := []rune(l)
			if len(r) > n {
				return string(r[:n]) + "…"
			}
			return l
		}
	}
	return ""
}

// threads caches what a request reads of threads.
type threadInfo struct {
	ID     string
	Thread *engine.Thread
	Title  string
	events map[int64]*engine.Event
}

func (rq *request) threadInfo(cache map[string]*threadInfo, id string) *threadInfo {
	if ti, ok := cache[id]; ok {
		return ti
	}
	ti := &threadInfo{ID: id, Title: id}
	if t, err := rq.s.eng.Thread(id); err == nil {
		ti.Thread = t
		ti.Title = threadTitle(t.Title, id)
		if evs, err := rq.s.eng.EventsContext(rq.ctx, id); err == nil {
			ti.events = make(map[int64]*engine.Event, len(evs))
			for i := range evs {
				ti.events[evs[i].Seq] = &evs[i]
			}
		}
	}
	cache[id] = ti
	return ti
}

func threadTitle(title, id string) string {
	if t := promptTitle(title, 90); t != "" {
		return t
	}
	return id
}

// turnURL is the URL of a thread's turn, naming its opening event's
// batch.
func (s *Server) turnURL(thread string, ev *engine.Event) string {
	return s.u("t/"+thread+"/turn/"+strconv.FormatInt(ev.Seq, 10), "b", ev.Batch)
}

func (s *Server) editURL(v *engine.HistoryView, wt string, seq int64) string {
	return s.u("w/"+wt+"/edit/"+strconv.FormatInt(seq, 10), "b", v.BatchOf(wt, seq))
}

func (s *Server) stateURL(v *engine.HistoryView, kind, wt string, seq int64, key, val string) string {
	return s.u("w/"+wt+"/"+kind, "seq", strconv.FormatInt(seq, 10), key, val, "b", v.BatchOf(wt, seq))
}

// --- projects ---

type projectRow struct {
	Name, URL, Root, Identity, Note string
	Worktrees                       int
	Threads                         []threadRow
}

type threadRow struct {
	Title, URL, ID string
	Updated        when
	Archived       bool
	Folders        string
	Worktrees      int
}

type projectsBody struct {
	Projects []projectRow
	Empty    bool
}

// projectThreads maps each project to the threads that own one of its
// worktrees or are credited by an edit in one.
func projectThreads(v *engine.HistoryView) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, w := range v.Worktrees() {
		m := out[w.Project]
		if m == nil {
			m = map[string]bool{}
			out[w.Project] = m
		}
		if w.Owner != "" {
			m[w.Owner] = true
		}
		for _, t := range v.Threads(w.ID) {
			m[t] = true
		}
	}
	return out
}

func (s *Server) threadRows(sums []engine.ThreadSummary, only map[string]bool, limit int) []threadRow {
	var out []threadRow
	for _, t := range sums {
		if only != nil && !only[t.ID] {
			continue
		}
		if limit > 0 && len(out) == limit {
			break
		}
		title := threadTitle(t.Title, "")
		if title == "" && len(t.Folders) > 0 {
			title = filepath.Base(t.Folders[0])
		}
		if title == "" {
			title = t.ID
		}
		out = append(out, threadRow{Title: title, URL: s.u("t/" + t.ID), ID: t.ID, Updated: s.when(t.Updated), Archived: t.Archived,
			Folders: strings.Join(t.Folders, ", "), Worktrees: len(t.Worktrees)})
	}
	return out
}

func (rq *request) projects() {
	s := rq.s
	// A folder PairDB was never made in has none of its folders.
	if _, err := os.Stat(filepath.Join(s.eng.Store().Root(), "worktrees")); errors.Is(err, fs.ErrNotExist) {
		rq.render(http.StatusOK, "projects", "Projects", nil, nil, projectsBody{Empty: true})
		return
	}
	list, err := s.eng.ListProjects()
	if err != nil {
		rq.failErr(err)
		return
	}
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	sums, err := s.allThreads()
	if err != nil {
		rq.failErr(err)
		return
	}
	pt := projectThreads(v)
	body := projectsBody{}
	for _, p := range list.Projects {
		row := projectRow{Name: p.Name, URL: s.u("p/" + p.ID), Root: p.Root, Worktrees: p.Worktrees}
		if p.Identity != p.Root {
			row.Identity = p.Identity
		}
		if p.JoinedInto != "" {
			row.Note = "joined into " + p.JoinedInto
		}
		row.Threads = s.threadRows(sums, nonNil(pt[p.ID]), 3)
		body.Projects = append(body.Projects, row)
	}
	// The projects worked in most recently first.
	latest := func(r projectRow) string {
		if len(r.Threads) == 0 {
			return ""
		}
		return r.Threads[0].Updated.Full
	}
	sort.SliceStable(body.Projects, func(i, j int) bool { return latest(body.Projects[i]) > latest(body.Projects[j]) })
	body.Empty = len(body.Projects) == 0
	rq.render(http.StatusOK, "projects", "Projects", nil, v.Warnings, body)
}

// allThreads lists every thread, archived ones too, the most recently
// updated first.
func (s *Server) allThreads() ([]engine.ThreadSummary, error) {
	sums, err := s.eng.ListThreads(false)
	if err != nil {
		return nil, err
	}
	archived, err := s.eng.ListThreads(true)
	if err != nil {
		return nil, err
	}
	sums = append(sums, archived...)
	sort.SliceStable(sums, func(i, j int) bool { return sums[i].Updated.After(sums[j].Updated) })
	return sums, nil
}

func nonNil(m map[string]bool) map[string]bool {
	if m == nil {
		return map[string]bool{}
	}
	return m
}

type worktreeRow struct {
	ID, URL   string
	History   string
	Head      int64
	Owner     *link
	Checkouts []string
	Fork      *link
	// Since compares a fork with the state it was forked at, and
	// Merge previews merging it into the worktree it was forked from.
	Since, Merge string
	Tombstone    bool
	Base         string
	Updated      when
}

type projectBody struct {
	Name, ID, Root, Identity string
	Worktrees                []worktreeRow
	Threads                  []threadRow
}

func (rq *request) project(id string) {
	s := rq.s
	p, err := s.eng.Project(id)
	if err != nil {
		rq.failErr(err)
		return
	}
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	sums, err := s.allThreads()
	if err != nil {
		rq.failErr(err)
		return
	}
	titles := map[string]string{}
	for _, t := range sums {
		titles[t.ID] = threadTitle(t.Title, t.ID)
	}
	rq.scope = scope{project: p.ID}
	body := projectBody{Name: p.Name(), ID: p.ID, Root: p.Root, Identity: p.Identity}
	wts := v.Worktrees()
	slices.Reverse(wts)
	for _, w := range wts {
		if w.Project != id {
			continue
		}
		head, _ := v.Head(w.ID)
		row := worktreeRow{ID: w.ID, URL: s.stateURL(v, "tree", w.ID, head, "", ""), Head: head, Tombstone: w.Tombstone, Base: short(w.BaseCommit), History: s.historyURL(v, w.ID, 0)}
		if w.Owner != "" {
			l := link{Text: w.Owner, URL: s.u("t/" + w.Owner)}
			if t, ok := titles[w.Owner]; ok {
				l.Text = t
			} else {
				l.Note = "conversation deleted"
			}
			row.Owner = &l
		}
		for _, c := range w.Checkouts {
			row.Checkouts = append(row.Checkouts, c.Path)
		}
		if f := w.ForkOrigin; f != nil {
			row.Fork = &link{Text: fmt.Sprintf("%s at %d", f.Worktree, f.Seq), URL: s.stateURL(v, "tree", f.Worktree, f.Seq, "", "")}
			// What the fork changed since it split, and what merging
			// it back would change.
			row.Since = s.compareURL(v, w.ID, 0, head, "", "")
			if parent, ok := v.Worktree(f.Worktree); ok && !parent.Tombstone && !w.Tombstone && parent.Project == w.Project {
				ph, _ := v.Head(f.Worktree)
				row.Merge = s.mergeURL(v, f.Worktree, ph, w.ID, head, "", "")
			}
		}
		if r, ok := v.Record(w.ID, head); ok {
			row.Updated = s.when(r.Time())
		} else {
			row.Updated = s.when(w.Created)
		}
		body.Worktrees = append(body.Worktrees, row)
	}
	// Worktrees with a folder on this machine first.
	sort.SliceStable(body.Worktrees, func(i, j int) bool {
		return len(body.Worktrees[i].Checkouts) > 0 && len(body.Worktrees[j].Checkouts) == 0
	})
	body.Threads = s.threadRows(sums, nonNil(projectThreads(v)[id]), 0)
	rq.watchProject(v, id)
	rq.render(http.StatusOK, "project", body.Name, []link{{Text: body.Name}}, v.Warnings, body)
}

func (rq *request) threads() {
	s := rq.s
	sums, err := s.allThreads()
	if err != nil {
		rq.failErr(err)
		return
	}
	rq.render(http.StatusOK, "threads", "Threads", []link{{Text: "Threads"}}, nil, s.threadRows(sums, nil, 0))
}

// --- states: tree and file ---

// state resolves a tree or file request's worktree and sequence. A
// request without seq is redirected to the head's; one whose record
// isn't in the batch it names is answered as stale. ok is false when it
// has answered.
func (rq *request) state(wt, kind string) (v *engine.HistoryView, w *engine.Worktree, seq int64, ok bool) {
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return nil, nil, 0, false
	}
	w, found := v.Worktree(wt)
	if !found {
		rq.fail(http.StatusNotFound, "Not found", "There is no worktree "+wt+" here.")
		return nil, nil, 0, false
	}
	rq.scope = scope{project: w.Project, worktree: wt}
	head, _ := v.Head(wt)
	latest := link{Text: "The worktree as it is now", URL: s.stateURL(v, "tree", wt, head, "", "")}
	raw := rq.q.Get("seq")
	if raw == "" {
		key := "dir"
		if kind == "file" {
			key = "path"
		}
		// A file's "go to the latest" says which state it came from
		// (was, wb), for the page of a file the head no longer has.
		http.Redirect(rq.w, rq.r, s.u("w/"+wt+"/"+kind, "seq", strconv.FormatInt(head, 10), key, rq.q.Get(key), "b", v.BatchOf(wt, head),
			"was", rq.q.Get("was"), "wb", rq.q.Get("wb")), http.StatusFound)
		return nil, nil, 0, false
	}
	seq, err = strconv.ParseInt(raw, 10, 64)
	if err != nil || seq < 0 {
		rq.fail(http.StatusNotFound, "Not found", "seq must be a record's number.")
		return nil, nil, 0, false
	}
	if b := rq.q.Get("b"); b != "" && v.BatchOf(wt, seq) != b {
		rq.stale("state", latest)
		return nil, nil, 0, false
	}
	if seq > head {
		rq.fail(http.StatusNotFound, "Not found", fmt.Sprintf("Worktree %s has no record %d: its head is %d.", wt, seq, head), latest)
		return nil, nil, 0, false
	}
	if s.checked != nil {
		s.checked()
	}
	return v, w, seq, true
}

// stateCrumbs are the breadcrumbs of a path in a state.
func (rq *request) stateCrumbs(v *engine.HistoryView, w *engine.Worktree, seq int64, p string, file bool) []link {
	s := rq.s
	name := w.Project
	if proj, err := s.eng.Project(w.Project); err == nil {
		name = proj.ShortName()
	}
	crumbs := []link{{Text: name, URL: s.u("p/" + w.Project)}, {Text: w.ID, URL: s.stateURL(v, "tree", w.ID, seq, "", "")}}
	if p == "" {
		return crumbs
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		l := link{Text: part}
		if i < len(parts)-1 || !file {
			l.URL = s.stateURL(v, "tree", w.ID, seq, "dir", strings.Join(parts[:i+1], "/"))
		}
		crumbs = append(crumbs, l)
	}
	return crumbs
}

type treeEntry struct {
	Name, URL, Kind string
}

type stateInfo struct {
	Worktree  string
	Seq, Head int64
	IsHead    bool
	LatestURL string
	// History is the worktree's timeline from this state down.
	History string
	// Compare is the timeline, choosing a state to compare this one
	// with.
	Compare   string
	Owner     *link
	Tombstone bool
	When      when
}

type treeBody struct {
	State   stateInfo
	Dir     string
	Entries []treeEntry
	Empty   bool
}

func (rq *request) stateInfo(v *engine.HistoryView, w *engine.Worktree, seq int64, kind, key, val string) stateInfo {
	s := rq.s
	head, _ := v.Head(w.ID)
	si := stateInfo{Worktree: w.ID, Seq: seq, Head: head, IsHead: seq == head, Tombstone: w.Tombstone, History: s.historyURL(v, w.ID, seq)}
	if head > 0 {
		si.Compare = s.pickURL(v, w.ID, seq)
	}
	if !si.IsHead {
		si.LatestURL = s.u("w/"+w.ID+"/"+kind, key, val)
		if kind == "file" {
			si.LatestURL = s.u("w/"+w.ID+"/"+kind, key, val, "was", strconv.FormatInt(seq, 10), "wb", v.BatchOf(w.ID, seq))
		}
	}
	if r, ok := v.Record(w.ID, seq); ok {
		si.When = s.when(r.Time())
	}
	if w.Owner != "" {
		ti := rq.threadInfo(map[string]*threadInfo{}, w.Owner)
		si.Owner = &link{Text: ti.Title, URL: s.u("t/" + w.Owner)}
	}
	return si
}

func (rq *request) tree(wt string) {
	v, w, seq, ok := rq.state(wt, "tree")
	if !ok {
		return
	}
	s := rq.s
	dir := strings.Trim(rq.q.Get("dir"), "/")
	files, _, err := s.eng.StateFiles(engine.StateRef{Worktree: wt, Seq: seq})
	if err != nil {
		rq.failErr(err)
		return
	}
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	seen := map[string]bool{}
	body := treeBody{State: rq.stateInfo(v, w, seq, "tree", "dir", dir), Dir: dir}
	var dirs, leaves []treeEntry
	for p, ent := range files {
		rest, ok := strings.CutPrefix(p, prefix)
		if !ok {
			continue
		}
		name, _, below := strings.Cut(rest, "/")
		if seen[name] {
			continue
		}
		seen[name] = true
		if below {
			dirs = append(dirs, treeEntry{Name: name, Kind: "dir", URL: s.stateURL(v, "tree", wt, seq, "dir", prefix+name)})
			continue
		}
		kind := "file"
		switch ent.Type {
		case engine.TypeSymlink:
			kind = "symlink"
		case engine.TypeGitlink:
			kind = "submodule"
		}
		leaves = append(leaves, treeEntry{Name: name, Kind: kind, URL: s.stateURL(v, "file", wt, seq, "path", p)})
	}
	if dir != "" && len(dirs)+len(leaves) == 0 {
		rq.fail(http.StatusNotFound, "Not found", fmt.Sprintf("%s has no folder %s at record %d.", wt, dir, seq))
		return
	}
	byName := func(a, b treeEntry) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(dirs, byName)
	slices.SortFunc(leaves, byName)
	body.Entries = append(dirs, leaves...)
	body.Empty = len(body.Entries) == 0
	title := wt
	if dir != "" {
		title = dir + " · " + wt
	}
	rq.render(http.StatusOK, "tree", title, rq.stateCrumbs(v, w, seq, dir, false), nil, body)
}

type codeLine struct {
	N    int
	Text string
	// Toks are the line's text in pieces, with its syntax marked; nil
	// when it isn't highlighted.
	Toks []highlight.Token
}

// run is a run of a file's lines with one origin.
type run struct {
	// Kind is agent, human, unknown, git or unrecorded.
	Kind  string
	Who   who
	Title string
	When  when
	URL   string
	// Panel says URL is a turn, which the script opens beside the code.
	Panel bool
	// Key names the turn (or edit, or commit), to mark its other runs.
	Key   string
	Note  string
	Lines []codeLine
}

type share struct {
	Kind, Label string
	Lines       int
	Percent     int
}

type fileBody struct {
	State   stateInfo
	Path    string
	TreeURL string
	// Kind is text, plain (shown without blame), binary, submodule.
	Kind   string
	Note   string
	Target string
	Runs   []run
	Lines  []codeLine
	Total  int
	Shares []share
}

func (rq *request) file(wt string) {
	v, w, seq, ok := rq.state(wt, "file")
	if !ok {
		return
	}
	s := rq.s
	p := rq.q.Get("path")
	ref := engine.StateRef{Worktree: wt, Seq: seq}
	body := fileBody{State: rq.stateInfo(v, w, seq, "file", "path", p), Path: p,
		TreeURL: s.stateURL(v, "tree", wt, seq, "dir", parentDir(p))}
	var warnings []string
	err := rq.withGuard(func() error {
		files, _, err := s.eng.StateFiles(ref)
		if err != nil {
			return err
		}
		ent, ok := files[p]
		if !ok {
			return errNoFile
		}
		if ent.Type == engine.TypeGitlink {
			body.Kind, body.Note = "submodule", "A submodule at commit "+ent.OID+"."
			return nil
		}
		data, err := s.eng.Store().GetBlob(ent.Hash)
		if err != nil {
			return err
		}
		if ent.Type == engine.TypeSymlink {
			body.Target = string(data)
		}
		if ent.Type == engine.TypeFile && difftext.IsBinary(data) {
			body.Kind, body.Note = "binary", fmt.Sprintf("A binary file of %d bytes.", len(data))
			return nil
		}
		lines := difftext.Lines(data)
		body.Total = len(lines)
		if len(data) > MaxBlameBytes || len(lines) > MaxLines {
			body.Kind = "plain"
			body.Note = fmt.Sprintf("This file is large (%d bytes, %d lines): it is shown without blame.", len(data), len(lines))
			for i, l := range lines[:min(len(lines), MaxLines)] {
				body.Lines = append(body.Lines, codeLine{N: i + 1, Text: strings.TrimSuffix(l, "\n")})
			}
			return nil
		}
		res, err := rq.blameState(v, ref, p)
		if errors.Is(err, engine.ErrTooLarge) && rq.ctx.Err() == nil {
			// Git would read more than the budget for a commit the
			// file's lines came from: the file is shown without blame.
			body.Kind = "plain"
			body.Note = "Who wrote this file's lines can't be shown here: its history is more of the repository than a page reads."
			for i, l := range lines[:min(len(lines), MaxLines)] {
				body.Lines = append(body.Lines, codeLine{N: i + 1, Text: strings.TrimSuffix(l, "\n")})
			}
			return nil
		}
		if err != nil {
			return err
		}
		warnings = res.Warnings
		body.Kind = "text"
		body.Runs, body.Shares = rq.runs(v, res, w.Project)
		return nil
	})
	if errors.Is(err, errNoFile) {
		rq.noFile(v, wt, seq, p)
		return
	}
	if err != nil {
		rq.failErr(err)
		return
	}
	if body.Target == "" {
		highlightFile(p, body.Lines, body.Runs)
	}
	rq.render(http.StatusOK, "file", path.Base(p)+" · "+wt, rq.stateCrumbs(v, w, seq, p, true), warnings, body)
}

// errNoFile is a state without the file asked for.
var errNoFile = errors.New("the state has no such file")

// noFile is the page for a path the state doesn't have. When the
// worktree showed a file there before, it says which record took it
// away (a delete, a rename away, or an edit of a path above it: a
// conflict made or resolved there, whose disk form held the file),
// with links to that edit, to the file as it last was and, for a
// rename, to the file under its new name; and when the request says
// which state its reader came from (was, wb: a file page's "go to the
// latest"), to the comparison of that state with this one.
//
// What a state shows isn't in its path's edits alone (a conflict's
// disk form shows its own side's subtree; the other side's files,
// kept apart, are no state's files), so the record is found by
// looking: of the records before the state that may bear on the path,
// the latest that the state before it shows the file. One replay of
// the worktree's log answers for all of them (engine.StateShows),
// however many times the path changed.
func (rq *request) noFile(v *engine.HistoryView, wt string, seq int64, p string) {
	s := rq.s
	text := fmt.Sprintf("%s has no file %s at record %d.", wt, p, seq)
	var links []link
	// The paths whose edits may show or hide p: p and the folders
	// above it.
	bears := func(q string) bool {
		return q != "" && (q == p || strings.HasPrefix(p, q+"/"))
	}
	var gone *engine.Edit
	var at int64
	err := rq.withGuard(func() error {
		// The records that bear on the path, and the states before
		// them, oldest first.
		var bearing, before []int64
		for i := int64(1); i <= seq; i++ {
			if i%4096 == 0 && rq.ctx.Err() != nil {
				return rq.ctx.Err()
			}
			rec, _ := v.Record(wt, i)
			if ed := rec.Edit; ed != nil && (bears(ed.Path) || bears(ed.From)) {
				bearing, before = append(bearing, i), append(before, i-1)
			}
		}
		shown, err := s.eng.StateShows(rq.ctx, wt, p, before)
		if err != nil {
			return err
		}
		for k := len(bearing) - 1; k >= 0; k-- {
			if shown[k] {
				rec, _ := v.Record(wt, bearing[k])
				gone, at = rec.Edit, bearing[k]
				break
			}
		}
		return nil
	})
	if err != nil {
		rq.failErr(err)
		return
	}
	if gone != nil {
		switch {
		case gone.Op == engine.OpRename && gone.From == p:
			text += fmt.Sprintf(" It was renamed to %s at record %d.", gone.Path, at)
			links = append(links, link{Text: "The edit that renamed it", URL: s.editURL(v, wt, at)},
				link{Text: gone.Path + " after the rename", URL: s.stateURL(v, "file", wt, at, "path", gone.Path)})
		case gone.Op == engine.OpDelete && gone.Path == p:
			text += fmt.Sprintf(" It was deleted at record %d.", at)
			links = append(links, link{Text: "The edit that deleted it", URL: s.editURL(v, wt, at)})
		default:
			text += fmt.Sprintf(" It was last there at record %d: record %d, an edit of %s, took it away.", at-1, at, gone.Path)
			links = append(links, link{Text: "The edit that took it away", URL: s.editURL(v, wt, at)})
		}
		links = append(links, link{Text: fmt.Sprintf("The file as it last was, at record %d", at-1), URL: s.stateURL(v, "file", wt, at-1, "path", p)})
	}
	if was, ok, err := rq.seqParam("was"); err == nil && ok && was != seq {
		if head, _ := v.Head(wt); was <= head && (rq.q.Get("wb") == "" || v.BatchOf(wt, was) == rq.q.Get("wb")) {
			links = append(links, link{Text: fmt.Sprintf("What changed between record %d and record %d", was, seq), URL: s.compareURL(v, wt, was, seq, "", "")})
		}
	}
	links = append(links, link{Text: "The worktree's files at record " + strconv.FormatInt(seq, 10), URL: s.stateURL(v, "tree", wt, seq, "", "")})
	rq.fail(http.StatusNotFound, "Not found", text, links...)
}

// runs groups a blamed file's lines: adjacent lines of the same turn
// (or, outside any turn, of the same edit; or of the same Git commit)
// are one run. A Git commit's run links to the commit's page in
// project.
func (rq *request) runs(v *engine.HistoryView, res *engine.BlameResult, project string) ([]run, []share) {
	s := rq.s
	cache := map[string]*threadInfo{}
	counts := map[string]int{}
	var out []run
	last := ""
	for _, l := range res.Lines {
		r := run{}
		switch {
		case l.Edit != nil:
			ed := l.Edit
			r.Who = authorOf(ed.Author)
			r.Kind = r.Who.Kind
			r.When = s.when(ed.Time)
			r.Key = fmt.Sprintf("e/%s/%d", ed.Worktree, ed.Seq)
			r.URL = s.editURL(v, ed.Worktree, ed.Seq)
			r.Title = "outside any turn"
			if ed.Origin != engine.OriginSync {
				r.Title = ed.Origin + ", outside any turn"
			}
			if ed.Thread != "" {
				ti := rq.threadInfo(cache, ed.Thread)
				r.Title = ti.Title
				switch {
				case ti.Thread == nil:
					r.Note = "conversation deleted"
				case ed.Event != nil && ti.events[*ed.Event] != nil:
					// The prompt says more about a line than its
					// thread's title, which every turn shares.
					ev := ti.events[*ed.Event]
					r.Key = fmt.Sprintf("t/%s/%d", ed.Thread, *ed.Event)
					r.URL, r.Panel = s.turnURL(ed.Thread, ev), true
					if p := promptTitle(ev.Text, 120); p != "" {
						r.Title = p
					}
				case ed.Event != nil && *ed.Event != 0:
					r.Note = "its turn isn't in the conversation"
				default:
					// The thread's title would read as the prompt
					// behind the line: there was none.
					r.Title, r.Note = "outside any turn", "in "+ti.Title
				}
				if ed.Guest {
					r.Note = strings.TrimPrefix(r.Note+", as a guest", ", ")
				}
			}
			// At a commit: the edit was found by following the commit
			// to one it rewrote.
			if c := l.Commit; c != nil && c.Followed != nil {
				how := "found through commit "
				if c.Followed.How == engine.FollowAlias {
					how = "by an alias, through commit "
				}
				r.Note = strings.TrimPrefix(r.Note+", "+how+short(c.Followed.Commit), ", ")
			}
		case l.Commit != nil:
			r.Kind = "git"
			r.Who = who{Kind: "git", Name: l.Commit.Author}
			r.Title = l.Commit.Summary
			r.When = s.when(l.Commit.Time)
			r.Key = "c/" + l.Commit.Commit
			r.Note = "Git commit " + short(l.Commit.Commit)
			if l.Commit.Followed != nil {
				r.Note += ", followed"
			}
			if project != "" && engine.ValidOID(l.Commit.Commit) {
				r.URL = s.commitURL(project, l.Commit.Commit)
			}
		case l.Status == engine.BlameGitOnly:
			r.Kind, r.Key, r.Title = "git", "g", "from Git, before recording began"
			r.Who = who{Kind: "git"}
		default:
			r.Kind, r.Key, r.Title = "unrecorded", "u", "not recorded"
			r.Who = who{Kind: "unknown"}
		}
		counts[r.Kind]++
		if r.Key == last && len(out) > 0 {
			out[len(out)-1].Lines = append(out[len(out)-1].Lines, codeLine{N: l.Line, Text: l.Text})
			continue
		}
		last = r.Key
		r.Lines = []codeLine{{N: l.Line, Text: l.Text}}
		out = append(out, r)
	}
	var shares []share
	for _, k := range []struct{ kind, label string }{{"agent", "agents"}, {"human", "people"}, {"unknown", "unknown"}, {"git", "from Git"}, {"unrecorded", "not recorded"}} {
		if n := counts[k.kind]; n > 0 {
			shares = append(shares, share{Kind: k.kind, Label: k.label, Lines: n, Percent: (n*100 + len(res.Lines)/2) / len(res.Lines)})
		}
	}
	return out, shares
}

// --- edits and diffs ---

type diffLine struct {
	Old, New  string
	Op        string
	Text      string
	Toks      []highlight.Token
	NoNewline bool
	// Kind is who wrote an added line (a run's kind), and Run its run,
	// set on the first of the run's adjacent added lines: a
	// comparison's diffs (credit).
	Kind string
	Run  *run
}

type diffHunk struct {
	Header string
	Lines  []diffLine
}

type diffFile struct {
	Path, From, Status string
	Note               string
	Hunks              []diffHunk
	Added, Removed     int
	// Credited says the added lines name who wrote them; Credit says
	// why they don't.
	Credited bool
	Credit   string
}

func diffFiles(fds []engine.FileDiff) []diffFile {
	var out []diffFile
	for _, fd := range fds {
		df := diffFile{Path: fd.Path, From: fd.From, Status: fd.Status}
		shown := 0
		for _, h := range fd.Hunks {
			dh := diffHunk{Header: h.Header()}
			o, n := h.OldStart, h.NewStart
			if h.OldLines == 0 {
				o++
			}
			if h.NewLines == 0 {
				n++
			}
			for _, l := range h.Lines {
				dl := diffLine{Text: strings.TrimSuffix(l.Text, "\n"), NoNewline: l.NoNewline}
				switch l.Op {
				case difftext.OpDelete:
					dl.Op, dl.Old = "del", strconv.Itoa(o)
					o++
					df.Removed++
				case difftext.OpInsert:
					dl.Op, dl.New = "add", strconv.Itoa(n)
					n++
					df.Added++
				default:
					dl.Op, dl.Old, dl.New = "ctx", strconv.Itoa(o), strconv.Itoa(n)
					o++
					n++
				}
				if shown < MaxLines {
					dh.Lines = append(dh.Lines, dl)
				}
				shown++
			}
			if len(dh.Lines) > 0 {
				df.Hunks = append(df.Hunks, dh)
			}
		}
		switch {
		case fd.Binary:
			df.Note = "A binary file: no lines to show."
		case shown > MaxLines:
			df.Note = fmt.Sprintf("The diff is long: %d more lines aren't shown.", shown-MaxLines)
		case len(fd.Hunks) == 0 && fd.Status == engine.DiffRenamed:
			df.Note = "Renamed with the same contents."
		case len(fd.Hunks) == 0:
			df.Note = "No lines changed (an empty file, or its mode or type changed)."
		}
		highlightDiff(&df)
		out = append(out, df)
	}
	return out
}

// editRow is one change of a turn, or one edit, in a list.
type editRow struct {
	Path, From, Op string
	Count          int
	Who            who
	When           when
	FileURL        string
	DiffURL        string
	EditURL        string
	Seq            int64
	// Guest: recorded as a guest's edit in another thread's worktree.
	Guest bool
}

type worktreeEdits struct {
	Worktree link
	Rows     []editRow
}

type editBody struct {
	Worktree link
	Seq      int64
	Kind     string
	Row      editRow
	Origin   string
	Credit   *link
	Event    int64
	Guest    bool
	Commit   string
	// CommitURL is the commit's page.
	CommitURL string
	Src       string
	Diff      []diffFile
	DiffNote  string
	Others    []editRow
	Text      string
	// History is the worktree's timeline from this record down.
	History string
}

func (s *Server) fileURLAfter(v *engine.HistoryView, wt string, seq int64, ed *engine.Edit) string {
	if ed.Op == engine.OpDelete || ed.After == nil {
		return ""
	}
	return s.stateURL(v, "file", wt, seq, "path", ed.Path)
}

func (rq *request) edit(wt, rawSeq string) {
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	w, found := v.Worktree(wt)
	seq, perr := strconv.ParseInt(rawSeq, 10, 64)
	if !found || perr != nil {
		rq.fail(http.StatusNotFound, "Not found", "There is no such record.")
		return
	}
	rq.scope = scope{project: w.Project, worktree: wt}
	head, _ := v.Head(wt)
	latest := link{Text: "The worktree as it is now", URL: s.stateURL(v, "tree", wt, head, "", "")}
	if b := rq.q.Get("b"); b != "" && v.BatchOf(wt, seq) != b {
		rq.stale("edit", latest)
		return
	}
	rec, ok := v.Record(wt, seq)
	if !ok {
		rq.fail(http.StatusNotFound, "Not found", fmt.Sprintf("Worktree %s has no record %d.", wt, seq), latest)
		return
	}
	body := editBody{Worktree: link{Text: wt, URL: s.stateURL(v, "tree", wt, seq, "", "")}, Seq: seq, Kind: rec.Kind, History: s.historyURL(v, wt, seq)}
	body.Row.When = s.when(rec.Time())
	switch {
	case rec.Edit != nil:
		ed := rec.Edit
		body.Row = editRow{Path: ed.Path, From: ed.From, Op: ed.Op, Who: authorOf(ed.Author), When: s.when(ed.Time), FileURL: s.fileURLAfter(v, wt, seq, ed), Seq: seq}
		body.Origin, body.Guest, body.Commit = ed.Origin, ed.Guest, ed.Commit
		if ed.Src != nil {
			body.Src = fmt.Sprintf("%s at %d", ed.Src.Worktree, ed.Src.Seq)
		}
		if ed.Thread != "" {
			ti := rq.threadInfo(map[string]*threadInfo{}, ed.Thread)
			l := link{Text: ti.Title, URL: s.u("t/" + ed.Thread)}
			if ed.Event != nil {
				body.Event = max(*ed.Event, 0)
			}
			switch {
			case ti.Thread == nil:
				l.Note = "conversation deleted"
			case body.Event > 0 && ti.events[body.Event] != nil:
				l.URL = s.turnURL(ed.Thread, ti.events[body.Event])
			}
			body.Credit = &l
		}
		err = rq.withGuard(func() error {
			fds, err := s.eng.DiffEntries(rq.ctx, ed.Path, ed.From, ed.Before, ed.After, MaxBlameBytes)
			body.Diff = diffFiles(fds)
			return err
		})
		if errors.Is(err, engine.ErrTooLarge) {
			body.DiffNote, err = tooLarge, nil
		}
		if err != nil {
			rq.failErr(err)
			return
		}
	case rec.Merge != nil:
		body.Row.Who = authorOf(rec.Merge.Author)
		body.Text = fmt.Sprintf("The record that closes a merge of %s at %d into this worktree.", rec.Merge.Src.Worktree, rec.Merge.Src.Seq)
	case rec.Commit != nil:
		body.Commit = rec.Commit.Commit
		body.Text = fmt.Sprintf("A Git commit seen in a checkout: %d of its files match recorded edits.", len(rec.Commit.Paths))
	}
	if body.Commit != "" {
		body.CommitURL = s.commitURL(w.Project, body.Commit)
	}
	for _, o := range v.BatchRecords(wt, seq) {
		if o.Seq == seq || o.Edit == nil {
			continue
		}
		body.Others = append(body.Others, editRow{Path: o.Edit.Path, From: o.Edit.From, Op: o.Edit.Op, Who: authorOf(o.Edit.Author), Seq: o.Seq, EditURL: s.editURL(v, wt, o.Seq)})
	}
	title := fmt.Sprintf("Record %d · %s", seq, wt)
	rq.render(http.StatusOK, "edit", title, append(rq.stateCrumbs(v, w, seq, "", false), link{Text: fmt.Sprintf("record %d", seq)}), nil, body)
}

// --- threads and turns ---

type message struct {
	Label string
	Who   who
	When  when
	Text  string
	// More is how many characters were cut, and MoreURL where the whole
	// message is.
	More    int
	MoreURL string
	Seq     int64
	// Hidden: a revert hid this message, and not the turn it is in.
	Hidden bool
	// Ref is a note's reference, and RefURL the same when it is a web
	// address to link to.
	Ref, RefURL string
}

func (s *Server) message(ev *engine.Event, label string, limit int, more string) message {
	m := message{Label: label, When: s.when(ev.Time), Text: ev.Text, Seq: ev.Seq}
	switch ev.Role {
	case engine.RoleUser:
		m.Who = who{Kind: "human", Name: ev.Author}
	case engine.RoleAgent:
		m.Who = who{Kind: "agent", Name: ev.Author, Model: ev.Model}
	default:
		m.Who = who{Kind: "system", Name: ev.Author}
	}
	if m.Who.Name == "" {
		m.Who.Name = m.Who.Kind
	}
	if r := []rune(m.Text); limit > 0 && len(r) > limit {
		m.Text, m.More, m.MoreURL = string(r[:limit]), len(r)-limit, more
	}
	return m
}

type turnBody struct {
	Thread    link
	InThread  bool // shown on its thread's page
	Missing   bool
	Event     int64
	URL       string
	Hidden    bool
	Opening   *message
	Replies   []message
	Reports   []message
	NoReply   bool
	Worktrees []worktreeEdits
	NoEdits   bool
	Summary   string
	// Title names a turn whose opening isn't a person's prompt.
	Title string
	// Commits are the Git commits that hold the turn's edits.
	Commits     []link
	MoreCommits int
}

// turnBody builds what a turn shows. limit cuts its messages (0: whole).
func (rq *request) turnBody(v *engine.HistoryView, th *engine.ThreadHistory, title string, t *engine.ThreadTurn, limit int) turnBody {
	s := rq.s
	url := s.turnURL(th.ID, &t.Opening)
	tb := turnBody{Thread: link{Text: title, URL: s.u("t/"+th.ID) + "#e" + strconv.FormatInt(t.Opening.Seq, 10)}, Event: t.Opening.Seq, URL: url, Hidden: t.Hidden,
		Summary: promptTitle(t.Opening.Text, 100)}
	// A turn an agent's own prompt opened (a hand-back, a task
	// notification) gets a title: its text starts with a frame.
	tb.Title, _ = generatedTitle(t.Opening.Text)
	tb.Title = firstLine(tb.Title, 200)
	op := s.message(&t.Opening, openingLabel(t.Opening.Role, t.Opening.Text), limit, url)
	tb.Opening = &op
	// A revert can hide a turn's reply or a late report and leave its
	// prompt.
	for i := range t.Replies {
		m := s.message(&t.Replies[i], "Reply", limit, url)
		m.Hidden = !t.Hidden && th.HiddenEvent(t.Replies[i].Seq)
		tb.Replies = append(tb.Replies, m)
	}
	for i := range t.Reports {
		m := s.message(&t.Reports[i], "Subagent "+short(t.Reports[i].Subagent)+" reported", limit, url)
		m.Hidden = !t.Hidden && th.HiddenEvent(t.Reports[i].Seq)
		tb.Reports = append(tb.Reports, m)
	}
	tb.NoReply = len(tb.Replies) == 0
	tb.Worktrees = rq.editGroups(v.GroupEdits(t.Edits), v, func(g engine.EditGroup) string {
		return s.u("t/"+th.ID+"/turn/"+strconv.FormatInt(t.Opening.Seq, 10)+"/diff", "wt", g.Worktree, "seq", strconv.FormatInt(g.First, 10), "b", t.Opening.Batch, "eb", g.Batch)
	})
	tb.NoEdits = len(tb.Worktrees) == 0
	return tb
}

// MaxTurnCommits is how many of the commits that hold a turn's edits
// its page lists. A variable so tests can lower it.
var MaxTurnCommits = 20

// turnCommits lists the commits that hold the edits, each by its
// subject where a repository here has it.
func (rq *request) turnCommits(v *engine.HistoryView, edits []engine.TurnEdit) (out []link, more int) {
	s := rq.s
	tcs, err := v.TurnCommits(rq.ctx, edits)
	if err != nil {
		return nil, 0
	}
	if len(tcs) > MaxTurnCommits {
		tcs, more = tcs[:MaxTurnCommits], len(tcs)-MaxTurnCommits
	}
	byProject := map[string][]string{}
	for _, tc := range tcs {
		byProject[tc.Project] = append(byProject[tc.Project], tc.Commit)
	}
	sums := map[string]engine.CommitSummary{}
	ctx, cancel := context.WithTimeout(rq.ctx, SummaryWait)
	defer cancel()
	for project, commits := range byProject {
		if got, err := s.eng.CommitSummaries(ctx, project, commits); err == nil {
			for c, sum := range got {
				sums[c] = sum
			}
		}
	}
	for _, tc := range tcs {
		l := link{Text: short(tc.Commit), URL: s.commitURL(tc.Project, tc.Commit)}
		if sum, ok := sums[tc.Commit]; ok && sum.Subject != "" {
			l.Note = sum.Subject
		}
		out = append(out, l)
	}
	return out, more
}

// editGroups lists edits as the changes to show, by worktree.
func (rq *request) editGroups(groups []engine.EditGroup, v *engine.HistoryView, diffURL func(engine.EditGroup) string) []worktreeEdits {
	s := rq.s
	var out []worktreeEdits
	for _, g := range groups {
		if len(out) == 0 || out[len(out)-1].Worktree.Text != g.Worktree {
			we := worktreeEdits{Worktree: link{Text: g.Worktree, URL: s.u("w/" + g.Worktree + "/tree")}}
			if w, ok := v.Worktree(g.Worktree); ok {
				if p, err := s.eng.Project(w.Project); err == nil {
					we.Worktree.Note = p.ShortName()
				}
			}
			out = append(out, we)
		}
		row := editRow{Path: g.Path, From: g.From, Op: g.Op, Count: g.Count, Who: authorOf(g.Author), Seq: g.First, EditURL: s.editURL(v, g.Worktree, g.First), Guest: g.Guest}
		if g.After != nil && g.Op != engine.OpDelete {
			row.FileURL = s.stateURL(v, "file", g.Worktree, g.Last, "path", g.Path)
		}
		if diffURL != nil {
			row.DiffURL = diffURL(g)
		}
		we := &out[len(out)-1]
		we.Rows = append(we.Rows, row)
	}
	return out
}

func (rq *request) history(thread string) (*engine.HistoryView, *engine.ThreadHistory, bool) {
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return nil, nil, false
	}
	th, err := v.ThreadHistory(thread)
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			rq.failErr(err)
		} else {
			rq.fail(http.StatusNotFound, "Not found", err.Error())
		}
		return nil, nil, false
	}
	return v, th, true
}

func historyTitle(th *engine.ThreadHistory) string {
	if th.Thread == nil {
		return th.ID
	}
	return threadTitle(th.Thread.Title, th.ID)
}

// orphanBody is the page of a turn whose conversation is gone.
func (rq *request) orphanTurn(v *engine.HistoryView, th *engine.ThreadHistory, event int64) {
	edits := th.OrphanTurn(event)
	if len(edits) == 0 {
		rq.fail(http.StatusNotFound, "Not found", fmt.Sprintf("Thread %s has no turn %d, and no edit names one.", th.ID, event))
		return
	}
	tb := turnBody{Thread: link{Text: th.ID, URL: rq.s.u("t/" + th.ID)}, Missing: true, Event: event}
	tb.Worktrees = rq.editGroups(v.SingleEdits(edits), v, nil)
	rq.render(http.StatusOK, "turn", fmt.Sprintf("Turn %d · %s", event, th.ID), []link{{Text: th.ID, URL: rq.s.u("t/" + th.ID)}, {Text: fmt.Sprintf("turn %d", event)}}, nil, tb)
}

// turnOf finds the turn a request names. ok is false when it answered.
func (rq *request) turnOf(thread, rawEvent string) (*engine.HistoryView, *engine.ThreadHistory, *engine.ThreadTurn, bool) {
	event, err := strconv.ParseInt(rawEvent, 10, 64)
	if err != nil || event < 1 {
		rq.fail(http.StatusNotFound, "Not found", "There is no such turn.")
		return nil, nil, nil, false
	}
	v, th, ok := rq.history(thread)
	if !ok {
		return nil, nil, nil, false
	}
	t, ok := th.Turn(event)
	// A link made for a turn of a thread that is still here names its
	// opening's batch: without that opening, the history was replaced.
	if b := rq.q.Get("b"); b != "" && th.Thread != nil && (!ok || t.Opening.Batch != b) {
		rq.stale("turn", link{Text: "The conversation as it is now", URL: rq.s.u("t/" + thread)})
		return nil, nil, nil, false
	}
	if !ok {
		rq.orphanTurn(v, th, event)
		return nil, nil, nil, false
	}
	if b := rq.q.Get("b"); b != "" && t.Opening.Batch != b {
		rq.stale("turn", link{Text: "The conversation as it is now", URL: rq.s.u("t/" + thread)})
		return nil, nil, nil, false
	}
	return v, th, t, true
}

func (rq *request) turn(thread, rawEvent string) {
	v, th, t, ok := rq.turnOf(thread, rawEvent)
	if !ok {
		return
	}
	title := historyTitle(th)
	tb := rq.turnBody(v, th, title, t, 0)
	tb.Commits, tb.MoreCommits = rq.turnCommits(v, t.Edits)
	if err := rq.ctx.Err(); err != nil {
		rq.failErr(err)
		return
	}
	rq.watchThread(v, th)
	rq.render(http.StatusOK, "turn", fmt.Sprintf("Turn %d · %s", t.Opening.Seq, title),
		[]link{{Text: title, URL: rq.s.u("t/" + thread)}, {Text: fmt.Sprintf("turn %d", t.Opening.Seq)}}, v.Warnings, tb)
}

// tooLarge is said in place of a diff that isn't computed.
const tooLarge = "This change is too large to show as a diff here: a version of the file is over 1 MiB."

type diffBody struct {
	Note  string
	Path  string
	Back  link
	Files []diffFile
}

func (rq *request) turnDiff(thread, rawEvent string) {
	v, th, t, ok := rq.turnOf(thread, rawEvent)
	if !ok {
		return
	}
	s := rq.s
	wt := rq.q.Get("wt")
	seq, _ := strconv.ParseInt(rq.q.Get("seq"), 10, 64)
	back := link{Text: "The turn", URL: s.turnURL(thread, &t.Opening)}
	if b := rq.q.Get("eb"); b != "" && v.BatchOf(wt, seq) != b {
		rq.stale("edit", back)
		return
	}
	var group *engine.EditGroup
	for _, g := range v.GroupEdits(t.Edits) {
		if g.Worktree == wt && g.First == seq {
			group = &g
			break
		}
	}
	if group == nil {
		rq.fail(http.StatusNotFound, "Not found", "This turn has no such change.", back)
		return
	}
	body := diffBody{Path: group.Path, Back: back}
	err := rq.withGuard(func() error {
		fds, err := s.eng.DiffEntries(rq.ctx, group.Path, group.From, group.Before, group.After, MaxBlameBytes)
		body.Files = diffFiles(fds)
		return err
	})
	if errors.Is(err, engine.ErrTooLarge) {
		body.Note, err = tooLarge, nil
	}
	if err != nil {
		if rq.q.Get("fragment") != "" {
			// A fragment's failure is said in place, briefly.
			rq.q.Del("fragment")
		}
		rq.failErr(err)
		return
	}
	title := historyTitle(th)
	rq.render(http.StatusOK, "diff", group.Path+" · turn "+rawEvent,
		[]link{{Text: title, URL: s.u("t/" + thread)}, {Text: "turn " + rawEvent, URL: back.URL}, {Text: group.Path}}, nil, body)
}

type threadItem struct {
	Turn      *turnBody
	Event     *message
	Unmatched bool
	Hidden    bool
	// Line is a one-line event: an attach, a detach, a revert.
	Line  string
	Links []link
	When  when
	Seq   int64
}

type threadBody struct {
	ID, Title string
	Missing   bool
	Archived  bool
	Created   when
	Parent    *link
	Forks     []link
	Worktrees []link
	Shares    []link
	Items     []threadItem
	Outside   []worktreeEdits
	Orphans   []worktreeEdits
	Empty     bool
}

func (rq *request) thread(id string) {
	v, th, ok := rq.history(id)
	if !ok {
		return
	}
	s := rq.s
	if th.Thread == nil && len(th.Orphans) == 0 {
		rq.fail(http.StatusNotFound, "Not found", "There is no thread "+id+" here, and no edit credits one.")
		return
	}
	title := historyTitle(th)
	cache := map[string]*threadInfo{}
	body := threadBody{ID: id, Title: title, Missing: th.Thread == nil}
	wtLink := func(wt string) link {
		return link{Text: wt, URL: s.u("w/" + wt + "/tree")}
	}
	if t := th.Thread; t != nil {
		body.Archived, body.Created = t.Archived, s.when(t.Created)
		if p := t.Parent; p != nil {
			ti := rq.threadInfo(cache, p.Thread)
			l := link{Text: ti.Title, URL: s.u("t/"+p.Thread) + "#e" + strconv.FormatInt(p.Event, 10), Note: fmt.Sprintf("at event %d", p.Event)}
			if ti.Thread == nil {
				l.Note = "conversation deleted"
			}
			body.Parent = &l
		}
		for _, wt := range t.Shares {
			body.Shares = append(body.Shares, wtLink(wt))
		}
		if sums, err := s.allThreads(); err == nil {
			for _, o := range sums {
				if o.Parent != nil && o.Parent.Thread == id {
					body.Forks = append(body.Forks, link{Text: threadTitle(o.Title, o.ID), URL: s.u("t/" + o.ID), Note: fmt.Sprintf("from event %d", o.Parent.Event)})
				}
			}
		}
		for _, w := range v.Worktrees() {
			if w.Owner == id {
				body.Worktrees = append(body.Worktrees, wtLink(w.ID))
			}
		}
	}
	for i := range th.Items {
		it := &th.Items[i]
		ti := threadItem{Hidden: it.Hidden, Unmatched: it.Unmatched}
		if it.Turn != nil {
			tb := rq.turnBody(v, th, title, it.Turn, MaxMessage)
			tb.InThread = true
			ti.Turn, ti.Seq, ti.When = &tb, it.Turn.Opening.Seq, s.when(it.Turn.Opening.Time)
			body.Items = append(body.Items, ti)
			continue
		}
		ev := it.Event
		ti.Seq, ti.When = ev.Seq, s.when(ev.Time)
		if ev.IsNote() {
			// A note reads as a message from outside: its label, who
			// wrote it, what it refers to and what it says, whole (a
			// note's text is limited when it is written).
			m := s.message(ev, "Note: "+ev.Label, 0, "")
			m.Text, m.Ref = ev.NoteBody(), ev.Ref
			if u, err := url.Parse(ev.Ref); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" {
				m.RefURL = ev.Ref
			}
			ti.Event = &m
			body.Items = append(body.Items, ti)
			continue
		}
		switch ev.Kind {
		case engine.EventMessage:
			label := "System"
			switch {
			case ev.Role == engine.RoleAgent && ev.Subagent != "":
				label = "Subagent " + short(ev.Subagent) + " reported (its turn isn't recorded)"
			case ev.Role == engine.RoleAgent:
				label = "Reply (could not be matched to a prompt)"
			case ev.Author != "" && ev.Author != "pair-tree":
				label = openingLabel(ev.Role, ev.Text)
			}
			m := s.message(ev, label, MaxMessage, "")
			ti.Event = &m
		case engine.EventAttach:
			ti.Line = "Attached worktree"
			ti.Links = append(ti.Links, wtLink(ev.Worktree))
			if ev.From != "" {
				ti.Line = "Took over worktree"
				ti.Links = append(ti.Links, link{Text: "from " + rq.threadInfo(cache, ev.From).Title, URL: s.u("t/" + ev.From)})
			}
		case engine.EventDetach:
			ti.Line = "Detached worktree"
			ti.Links = append(ti.Links, wtLink(ev.Worktree))
			if ev.To != "" {
				ti.Line = "Handed over worktree"
				ti.Links = append(ti.Links, link{Text: "to " + rq.threadInfo(cache, ev.To).Title, URL: s.u("t/" + ev.To)})
			}
		case engine.EventRevert:
			ti.Line = fmt.Sprintf("Reverted to event %d: the turns after it are hidden", ev.Target)
			if ev.Target == 0 {
				ti.Line = "Reverted to the start: the turns before this are hidden"
			}
		default:
			ti.Line = ev.Kind
		}
		body.Items = append(body.Items, ti)
	}
	// Not folded: these share no turn, and may be several people's.
	body.Outside = rq.editGroups(v.SingleEdits(th.Outside), v, nil)
	body.Orphans = rq.editGroups(v.SingleEdits(th.Orphans), v, nil)
	body.Empty = len(body.Items) == 0 && !body.Missing
	rq.watchThread(v, th)
	rq.render(http.StatusOK, "thread", title, []link{{Text: "Threads", URL: s.u("threads")}, {Text: title}}, v.Warnings, body)
}

// parentDir returns the folder holding the file at p ("" at the top),
// keeping a folder name that ends in a dot.
func parentDir(p string) string {
	if d := path.Dir(p); d != "." {
		return d
	}
	return ""
}
