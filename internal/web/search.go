package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// Search limits. They are variables so tests can lower them.
var (
	// MaxQuery is the longest query, in bytes.
	MaxQuery = 500
	// SearchTime bounds the reading of files for one search.
	SearchTime = 5 * time.Second
	// MaxSearchBytes is the largest file whose text is searched.
	MaxSearchBytes = 1 << 20
	// SearchPreview is how many results of each kind the page of all
	// kinds shows, and SearchResults how many a kind's own page shows:
	// conversations, files and matching lines of code.
	SearchPreview = [3]int{8, 15, 30}
	SearchResults = [3]int{100, 500, 500}
	// MaxFileHits is how many matching lines are shown of one file,
	// and MaxThreadHits how many matching messages of one conversation.
	MaxFileHits   = 10
	MaxThreadHits = 3
)

const (
	kindThreads = "threads"
	kindFiles   = "files"
	kindCode    = "code"
)

// scope is where a search starts: a worktree, a project, or neither
// (everything). A worktree's scope names its project too.
type scope struct {
	project, worktree string
}

// searchBox is a search form: the one in every page's header, and the
// search page's own.
type searchBox struct {
	Action      string
	Placeholder string
	Hidden      []field
}

type field struct {
	Name, Value string
}

func (s *Server) projectName(id string) string {
	if p, err := s.eng.Project(id); err == nil {
		return p.ShortName()
	}
	return id
}

// searchBox returns the header's form for a page in sc.
func (s *Server) searchBox(sc scope) *searchBox {
	b := &searchBox{Action: s.u("search"), Placeholder: "Search everything"}
	switch {
	case sc.worktree != "":
		b.Placeholder = "Search this worktree"
		b.Hidden = []field{{"w", sc.worktree}}
	case sc.project != "":
		b.Placeholder = "Search " + s.projectName(sc.project)
		b.Hidden = []field{{"p", sc.project}}
	}
	return b
}

// seg is a piece of shown text, marked where it matched.
type seg struct {
	Text string
	Mark bool
}

// msgHit is a matching message of a conversation, or a turn that wrote
// a path the query names.
type msgHit struct {
	Label   string
	Who     who
	When    when
	URL     string
	Turn    int64
	Excerpt []seg
	Hidden  bool
}

type threadHit struct {
	threadRow
	Hits []msgHit
	// More is how many more messages match than are shown.
	More int
}

// fileHit is a file whose path matched.
type fileHit struct {
	Path     []seg
	URL      string
	Kind     string
	Worktree string
	Project  string
	// Also is how many more worktrees hold the same file at this path.
	Also int
}

type lineHit struct {
	N    int
	URL  string
	Text []seg
}

// codeHit is a file with the lines that matched.
type codeHit struct {
	Path     string
	URL      string
	Worktree string
	Project  string
	Lines    []lineHit
	More     int
}

type searchTab struct {
	Text, URL string
	On        bool
}

// section is one kind's results.
type section struct {
	Kind, Title string
	// Skipped says why the kind wasn't searched; Error what went wrong.
	Skipped, Error string
	Threads        []threadHit
	Files          []fileHit
	Code           []codeHit
	// Shown and Total count results (conversations, files, lines);
	// AtLeast says the search stopped at Total, so there may be more.
	Shown, Total int
	AtLeast      bool
	// MoreURL is the kind's own page, when this one shows fewer.
	MoreURL string
	Notes   []string
}

type searchBody struct {
	Box        searchBox
	Query      string
	IgnoreCase bool
	Asked      bool
	Scope      string
	Widen      []link
	Tabs       []searchTab
	Sections   []section
}

// searchRun is one search being answered.
type searchRun struct {
	rq    *request
	v     *engine.HistoryView
	sc    scope
	kind  string
	fold  bool
	query string
	// files is the request's context until reading files ends.
	fctx context.Context
	// states caches the files of the worktrees' heads.
	states   map[string]engine.Manifest
	projects map[string]string
}

func (rq *request) search() {
	// The query as it was sent: a code search is for exactly that text,
	// its spaces included.
	query := rq.q.Get("q")
	if len(query) > MaxQuery {
		rq.fail(http.StatusBadRequest, "The query is too long", fmt.Sprintf("A query has at most %d bytes.", MaxQuery))
		return
	}
	kind := rq.q.Get("kind")
	switch kind {
	case "", kindThreads, kindFiles, kindCode:
	default:
		rq.fail(http.StatusNotFound, "Not found", "There is no such kind of search.")
		return
	}
	// A folder PairDB was never made in has nothing to search.
	if _, err := os.Stat(filepath.Join(rq.s.eng.Store().Root(), "worktrees")); errors.Is(err, fs.ErrNotExist) {
		rq.failErr(store.ErrNeverWritten)
		return
	}
	pq, perr := engine.ParseQuery(query)
	// A query with qualifiers (wrote:, model:, …) is about
	// conversations: the page of all kinds searches only them.
	qualified := perr == nil && !wordsOnly(pq)
	files := kind == kindFiles || kind == kindCode || kind == "" && !qualified
	if query != "" && (files || perr == nil && len(pq.Wrote) > 0) {
		// Files, code and wrote: read recorded states and blobs.
		rq.guarded(func() { rq.searchPage(query, kind, pq, perr, qualified) })
		return
	}
	rq.searchPage(query, kind, pq, perr, qualified)
}

// wordsOnly says a query has no qualifier.
func wordsOnly(q *engine.Query) bool {
	return len(q.Title)+len(q.Body)+len(q.Model)+len(q.Repo)+len(q.Wrote) == 0 && !q.Archived && q.After.IsZero() && q.Before.IsZero()
}

func (rq *request) searchPage(query, kind string, pq *engine.Query, perr error, qualified bool) {
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	sc := scope{project: rq.q.Get("p"), worktree: rq.q.Get("w")}
	if sc.worktree != "" {
		w, ok := v.Worktree(sc.worktree)
		if !ok {
			rq.fail(http.StatusNotFound, "Not found", "There is no worktree "+sc.worktree+" here.", link{Text: "Search everything", URL: s.u("search", "q", query)})
			return
		}
		sc.project = w.Project
	} else if sc.project != "" {
		if _, err := s.eng.Project(sc.project); err != nil {
			rq.fail(http.StatusNotFound, "Not found", "There is no project "+sc.project+" here.", link{Text: "Search everything", URL: s.u("search", "q", query)})
			return
		}
	}
	rq.scope = sc
	fctx, cancel := context.WithTimeout(rq.ctx, SearchTime)
	defer cancel()
	run := &searchRun{rq: rq, v: v, sc: sc, kind: kind, fold: rq.q.Get("i") != "", query: query,
		fctx: fctx, states: map[string]engine.Manifest{}, projects: map[string]string{}}
	body := searchBody{Query: query, IgnoreCase: run.fold, Asked: query != "", Box: *s.searchBox(sc)}
	if kind != "" {
		body.Box.Hidden = append(body.Box.Hidden, field{"kind", kind})
	}
	// Where it searches, and the wider places.
	everything := link{Text: "everything", URL: run.url(scope{}, kind)}
	switch {
	case sc.worktree != "":
		body.Scope = "worktree " + sc.worktree
		body.Widen = []link{{Text: "all of " + s.projectName(sc.project), URL: run.url(scope{project: sc.project}, kind)}, everything}
	case sc.project != "":
		body.Scope = s.projectName(sc.project)
		body.Widen = []link{everything}
	default:
		body.Scope = "everything"
	}
	for _, t := range []struct{ kind, text string }{{"", "All"}, {kindThreads, "Conversations"}, {kindFiles, "Files"}, {kindCode, "Code"}} {
		body.Tabs = append(body.Tabs, searchTab{Text: t.text, URL: run.url(sc, t.kind), On: t.kind == kind})
	}
	title := "Search"
	if query != "" {
		title = query + " · Search"
		limits := SearchResults
		if kind == "" {
			limits = SearchPreview
		}
		if kind == "" || kind == kindThreads {
			body.Sections = append(body.Sections, run.threads(pq, perr, limits[0]))
		}
		skipped := ""
		if kind == "" && qualified {
			skipped = "Not searched: a query with qualifiers (like wrote: or model:) is about conversations. Open this tab to search for the query's text as it is."
		}
		if kind == "" || kind == kindFiles {
			if skipped != "" {
				body.Sections = append(body.Sections, section{Kind: kindFiles, Title: "Files", Skipped: skipped, MoreURL: run.url(sc, kindFiles)})
			} else {
				body.Sections = append(body.Sections, run.files(limits[1]))
			}
		}
		if kind == "" || kind == kindCode {
			if skipped != "" {
				body.Sections = append(body.Sections, section{Kind: kindCode, Title: "Code", Skipped: skipped, MoreURL: run.url(sc, kindCode)})
			} else {
				body.Sections = append(body.Sections, run.code(limits[2]))
			}
		}
		if err := rq.ctx.Err(); err != nil {
			rq.failErr(err)
			return
		}
	}
	rq.render(http.StatusOK, "search", title, []link{{Text: "Search"}}, v.Warnings, body)
}

// url is the search's URL in another scope or of another kind.
func (run *searchRun) url(sc scope, kind string) string {
	i := ""
	if run.fold {
		i = "1"
	}
	if sc.worktree != "" {
		sc.project = ""
	}
	return run.rq.s.u("search", "q", run.query, "p", sc.project, "w", sc.worktree, "kind", kind, "i", i)
}

func (run *searchRun) project(id string) string {
	if n, ok := run.projects[id]; ok {
		return n
	}
	n := run.rq.s.projectName(id)
	run.projects[id] = n
	return n
}

// more sets a section's link to the kind's own page when it shows only
// some of the results.
func (run *searchRun) more(sec *section) {
	if run.kind == "" && (sec.Shown < sec.Total || sec.AtLeast) {
		sec.MoreURL = run.url(run.sc, sec.Kind)
	}
}

// --- conversations ---

func (run *searchRun) threads(pq *engine.Query, perr error, limit int) section {
	rq, s := run.rq, run.rq.s
	sec := section{Kind: kindThreads, Title: "Conversations"}
	if perr != nil {
		sec.Error = "The query can't be read as a conversation search: " + perr.Error() + "."
		return sec
	}
	if wordsOnly(pq) && len(pq.Words) == 0 {
		sec.Skipped = "Not searched: the query has no word."
		return sec
	}
	q := *pq
	q.InProject, q.InWorktree = run.sc.project, run.sc.worktree
	if q.InWorktree != "" {
		q.InProject = ""
	}
	sums, err := s.eng.SearchThreadsContext(rq.ctx, &q)
	if err != nil {
		// Out of time: the page says so, in place of the results.
		sec.Error = searchError(err)
		return sec
	}
	sec.Total = len(sums)
	terms := append(slices.Clone(pq.Words), pq.Body...)
	rows := s.threadRows(sums, nil, limit)
	for i, row := range rows {
		hit := threadHit{threadRow: row}
		th, err := run.v.ThreadHistoryContext(rq.ctx, sums[i].ID)
		if cerr := rq.ctx.Err(); cerr != nil {
			sec.Error = searchError(cerr)
			return sec
		}
		if err != nil {
			sec.Notes = append(sec.Notes, fmt.Sprintf("thread %s: %v", sums[i].ID, err))
		} else if hit.Hits, hit.More, err = run.messageHits(th, terms, pq.Wrote); err != nil {
			sec.Error = searchError(err)
			return sec
		}
		sec.Threads = append(sec.Threads, hit)
	}
	sec.Shown = len(sec.Threads)
	run.more(&sec)
	return sec
}

func searchError(err error) string {
	switch {
	case errors.Is(err, store.ErrPullPending), errors.Is(err, store.ErrJoinPending):
		return err.Error() + "."
	}
	return "The search failed: " + err.Error() + "."
}

// messageHits finds what of a matching conversation to show: the turns
// that wrote the paths the query names, then the messages holding its
// words, each with the turn to open.
func (run *searchRun) messageHits(th *engine.ThreadHistory, terms []string, wrote []engine.WroteFilter) ([]msgHit, int, error) {
	s, ctx := run.rq.s, run.rq.ctx
	var hits []msgHit
	total := 0
	// The turn each message belongs to.
	turnOf := map[int64]*engine.ThreadTurn{}
	var turns []*engine.ThreadTurn
	for i := range th.Items {
		t := th.Items[i].Turn
		if t == nil {
			continue
		}
		turns = append(turns, t)
		turnOf[t.Opening.Seq] = t
		for _, ev := range t.Replies {
			turnOf[ev.Seq] = t
		}
		for _, ev := range t.Reports {
			turnOf[ev.Seq] = t
		}
	}
	add := func(h msgHit) {
		total++
		if len(hits) < MaxThreadHits {
			hits = append(hits, h)
		}
	}
	for _, f := range wrote {
		for _, t := range turns {
			touched := false
			for _, te := range t.Edits {
				if err := ctx.Err(); err != nil {
					return nil, 0, err
				}
				ed := te.Edit
				if ed.Path != f.Path && ed.From != f.Path {
					continue
				}
				ok, err := s.eng.EditTouches(*ed, f)
				if err != nil {
					return nil, 0, err
				}
				if ok {
					touched = true
					break
				}
			}
			if !touched {
				continue
			}
			label := "Wrote " + f.Path
			if f.From > 0 {
				label += fmt.Sprintf(" lines %d-%d", f.From, f.To)
			}
			m := s.message(&t.Opening, label, 0, "")
			add(msgHit{Label: label, Who: m.Who, When: m.When, URL: s.turnURL(th.ID, &t.Opening), Turn: t.Opening.Seq,
				Excerpt: []seg{{Text: promptTitle(t.Opening.Text, 200)}}, Hidden: t.Hidden})
		}
	}
	if len(terms) == 0 {
		return hits, total - len(hits), nil
	}
	lower := make([]string, len(terms))
	for i, t := range terms {
		lower[i] = strings.ToLower(t)
	}
	for i := range th.Events {
		ev := &th.Events[i]
		if ev.Kind != engine.EventMessage {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		// The first of the words in the message, as the engine's search
		// reads it.
		low := strings.ToLower(ev.Text)
		found := false
		for _, t := range lower {
			if strings.Contains(low, t) {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		total++
		if len(hits) >= MaxThreadHits {
			continue
		}
		label := "Reply"
		switch {
		case ev.Role == engine.RoleUser:
			label = openingLabel(ev.Role, ev.Text)
		case ev.Role == engine.RoleAgent && ev.Subagent != "":
			label = "Subagent report"
		case ev.Role == engine.RoleSystem && ev.Author != "" && ev.Author != "pair-tree":
			label = openingLabel(ev.Role, ev.Text)
		case ev.Role == engine.RoleSystem:
			label = "System"
		}
		m := s.message(ev, label, 0, "")
		h := msgHit{Label: label, Who: m.Who, When: m.When, Hidden: th.HiddenEvent(ev.Seq), Excerpt: excerpt(ev.Text, terms, true, 240, true)}
		if t := turnOf[ev.Seq]; t != nil {
			h.URL, h.Turn = s.turnURL(th.ID, &t.Opening), t.Opening.Seq
		} else {
			h.URL = s.u("t/"+th.ID) + "#e" + strconv.FormatInt(ev.Seq, 10)
		}
		hits = append(hits, h)
	}
	return hits, total - len(hits), nil
}

// --- files and code ---

// worktrees lists the worktrees a search reads, the ones to show first
// first: the scope's worktree; else the project's (or every project's)
// that aren't kept for history only, those with a folder on this
// machine first, then the most recently recorded.
func (run *searchRun) worktrees() []engine.Worktree {
	v := run.v
	if run.sc.worktree != "" {
		w, _ := v.Worktree(run.sc.worktree)
		return []engine.Worktree{*w}
	}
	var out []engine.Worktree
	latest := map[string]time.Time{}
	for _, w := range v.Worktrees() {
		if w.Tombstone || run.sc.project != "" && w.Project != run.sc.project {
			continue
		}
		latest[w.ID] = w.Created
		if head, _ := v.Head(w.ID); head > 0 {
			if r, ok := v.Record(w.ID, head); ok {
				latest[w.ID] = r.Time()
			}
		}
		out = append(out, w)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (len(a.Checkouts) > 0) != (len(b.Checkouts) > 0) {
			return len(a.Checkouts) > 0
		}
		return latest[a.ID].After(latest[b.ID])
	})
	return out
}

// state returns the files of a worktree's head, as the index has it.
func (run *searchRun) state(wt string) (engine.Manifest, int64, error) {
	head, _ := run.v.Head(wt)
	if m, ok := run.states[wt]; ok {
		return m, head, nil
	}
	m, _, err := run.rq.s.eng.StateFilesContext(run.fctx, engine.StateRef{Worktree: wt, Seq: head})
	if err != nil {
		return nil, 0, err
	}
	run.states[wt] = m
	return m, head, nil
}

// out says the time for reading files is over.
func (run *searchRun) out() bool {
	return run.fctx.Err() != nil
}

const outOfTime = "The search ran out of time: what it found so far is shown."

func entryKey(p string, ent engine.Entry) string {
	return p + "\x00" + ent.Type + "\x00" + ent.Mode + "\x00" + ent.Hash + ent.OID + ent.Merged
}

func (run *searchRun) files(limit int) section {
	s := run.rq.s
	sec := section{Kind: kindFiles, Title: "Files"}
	words := strings.Fields(strings.ToLower(run.query))
	if len(words) == 0 {
		sec.Skipped = "Not searched: the query has no word."
		return sec
	}
	type found struct {
		hit  fileHit
		path string
		base bool
		wt   int
	}
	var all []*found
	seen := map[string]*found{}
scan:
	for i, w := range run.worktrees() {
		if run.out() {
			sec.Notes = append(sec.Notes, outOfTime)
			break
		}
		files, head, err := run.state(w.ID)
		if run.out() {
			sec.Notes = append(sec.Notes, outOfTime)
			break
		}
		if err != nil {
			sec.Notes = append(sec.Notes, fmt.Sprintf("worktree %s: %v", w.ID, err))
			continue
		}
		n := 0
		for p, ent := range files {
			if n++; n%512 == 0 && run.out() {
				sec.Notes = append(sec.Notes, outOfTime)
				break scan
			}
			low := strings.ToLower(p)
			ok := true
			for _, word := range words {
				ok = ok && strings.Contains(low, word)
			}
			if !ok {
				continue
			}
			key := entryKey(p, ent)
			if f := seen[key]; f != nil {
				f.hit.Also++
				continue
			}
			f := &found{path: p, wt: i, base: true}
			lowBase := path.Base(low)
			for _, word := range words {
				f.base = f.base && strings.Contains(lowBase, word)
			}
			kind := "file"
			switch ent.Type {
			case engine.TypeSymlink:
				kind = "symlink"
			case engine.TypeGitlink:
				kind = "submodule"
			}
			f.hit = fileHit{Path: markAll(p, words, true), URL: s.stateURL(run.v, "file", w.ID, head, "path", p), Kind: kind, Worktree: w.ID}
			if run.sc.project == "" {
				f.hit.Project = run.project(w.Project)
			}
			seen[key] = f
			all = append(all, f)
		}
	}
	// A match in the file's own name first, then the shorter path.
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		switch {
		case a.base != b.base:
			return a.base
		case a.path != b.path:
			if da, db := strings.Count(a.path, "/"), strings.Count(b.path, "/"); da != db {
				return da < db
			}
			return a.path < b.path
		}
		return a.wt < b.wt
	})
	sec.Total = len(all)
	sec.AtLeast = run.out()
	for _, f := range all[:min(len(all), limit)] {
		sec.Files = append(sec.Files, f.hit)
	}
	sec.Shown = len(sec.Files)
	run.more(&sec)
	return sec
}

func (run *searchRun) code(limit int) section {
	s := run.rq.s
	sec := section{Kind: kindCode, Title: "Code"}
	needle := run.query
	var lowNeedle []byte
	if run.fold {
		lowNeedle = bytes.ToLower([]byte(needle))
	}
	seen := map[string]bool{}
	searched, skipped, unread, long := 0, 0, 0, 0
	// The lines of a blob that match, kept for the same contents at
	// another path.
	type lines struct {
		hits []lineHit
		more int
	}
	byHash := map[string]*lines{}
	stopped := func() bool {
		switch {
		case sec.Shown >= limit:
		case run.out():
			sec.Notes = append(sec.Notes, outOfTime)
		default:
			return false
		}
		sec.AtLeast = true
		return true
	}
scan:
	for _, w := range run.worktrees() {
		if stopped() {
			break
		}
		files, head, err := run.state(w.ID)
		if run.out() {
			stopped()
			break
		}
		if err != nil {
			sec.Notes = append(sec.Notes, fmt.Sprintf("worktree %s: %v", w.ID, err))
			continue
		}
		paths := make([]string, 0, len(files))
		for p, ent := range files {
			if ent.Type == engine.TypeFile && ent.Hash != "" {
				paths = append(paths, p)
			}
		}
		slices.Sort(paths)
		for _, p := range paths {
			if stopped() {
				break scan
			}
			ent := files[p]
			key := entryKey(p, ent)
			if seen[key] {
				continue
			}
			seen[key] = true
			ls := byHash[ent.Hash]
			if ls == nil {
				ls = &lines{}
				byHash[ent.Hash] = ls
				data, err := s.eng.Store().GetBlobMax(ent.Hash, MaxSearchBytes)
				switch {
				case errors.Is(err, store.ErrBlobTooLarge):
					skipped++
					continue
				case err != nil:
					unread++
					continue
				case difftext.IsBinary(data):
					skipped++
					continue
				}
				searched++
				if run.fold && !bytes.Contains(bytes.ToLower(data), lowNeedle) || !run.fold && !bytes.Contains(data, []byte(needle)) {
					continue
				}
				for i, l := range difftext.Lines(data) {
					// The file page shows so many lines: a hit past
					// them would link to a line that isn't there.
					if i >= MaxLines {
						long++
						break
					}
					l = strings.TrimRight(l, "\r\n")
					if !contains(l, needle, run.fold) {
						continue
					}
					if len(ls.hits) == MaxFileHits {
						ls.more++
						continue
					}
					ls.hits = append(ls.hits, lineHit{N: i + 1, Text: excerpt(l, []string{needle}, run.fold, 200, false)})
				}
			}
			if len(ls.hits) == 0 {
				continue
			}
			file := s.stateURL(run.v, "file", w.ID, head, "path", p)
			hit := codeHit{Path: p, URL: file, Worktree: w.ID, More: ls.more}
			if run.sc.project == "" {
				hit.Project = run.project(w.Project)
			}
			// As many of the file's lines as the page still has room for.
			show := ls.hits[:min(len(ls.hits), limit-sec.Shown)]
			hit.More += len(ls.hits) - len(show)
			for _, l := range show {
				l.URL = file + "#L" + strconv.Itoa(l.N)
				hit.Lines = append(hit.Lines, l)
			}
			sec.Total += len(hit.Lines) + hit.More
			sec.Shown += len(hit.Lines)
			sec.Code = append(sec.Code, hit)
		}
	}
	note := fmt.Sprintf("%d file%s searched", searched, plural(searched))
	if skipped > 0 {
		note += fmt.Sprintf("; %d binary or over %d KiB skipped", skipped, MaxSearchBytes>>10)
	}
	if long > 0 {
		note += fmt.Sprintf("; %d searched only to line %d", long, MaxLines)
	}
	if unread > 0 {
		note += fmt.Sprintf("; %d couldn't be read", unread)
	}
	sec.Notes = append([]string{note + "."}, sec.Notes...)
	run.more(&sec)
	return sec
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// --- matching and marking ---

// foldIndex returns where sub, lowered rune by rune, first occurs in s
// compared the same way: the byte offsets of the match in s, or -1.
func foldIndex(s string, sub []rune) (int, int) {
	if len(sub) == 0 {
		return -1, -1
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.ToLower(r) == sub[0] {
			j, k := i+size, 1
			for k < len(sub) && j < len(s) {
				r2, n := utf8.DecodeRuneInString(s[j:])
				if unicode.ToLower(r2) != sub[k] {
					break
				}
				j += n
				k++
			}
			if k == len(sub) {
				return i, j
			}
		}
		i += size
	}
	return -1, -1
}

func lowerRunes(s string) []rune {
	r := []rune(s)
	for i := range r {
		r[i] = unicode.ToLower(r[i])
	}
	return r
}

// index returns the byte offsets of the first term in s, or -1.
func index(s, term string, fold bool) (int, int) {
	if term == "" {
		return -1, -1
	}
	if fold {
		return foldIndex(s, lowerRunes(term))
	}
	i := strings.Index(s, term)
	if i < 0 {
		return -1, -1
	}
	return i, i + len(term)
}

func contains(s, term string, fold bool) bool {
	i, _ := index(s, term, fold)
	return i >= 0
}

// markAll cuts s into pieces, marking every occurrence of a term.
func markAll(s string, terms []string, fold bool) []seg {
	var spans [][2]int
	for _, t := range terms {
		for from := 0; from < len(s); {
			a, b := index(s[from:], t, fold)
			if a < 0 || b == a {
				break
			}
			spans = append(spans, [2]int{from + a, from + b})
			from += b
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	// Occurrences that overlap are one mark.
	var merged [][2]int
	for _, sp := range spans {
		if n := len(merged); n > 0 && sp[0] < merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], sp[1])
			continue
		}
		merged = append(merged, sp)
	}
	var out []seg
	at := 0
	for _, sp := range merged {
		if sp[0] > at {
			out = append(out, seg{Text: s[at:sp[0]]})
		}
		out = append(out, seg{Text: s[sp[0]:sp[1]], Mark: true})
		at = sp[1]
	}
	if at < len(s) {
		out = append(out, seg{Text: s[at:]})
	}
	return out
}

var oneLine = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ")

// excerpt is about width bytes of s around the first occurrence of a
// term (all of that occurrence, however long), with the terms marked
// and "…" where it was cut; flat puts it on one line.
func excerpt(s string, terms []string, fold bool, width int, flat bool) []seg {
	first, end := -1, -1
	for _, t := range terms {
		if a, b := index(s, t, fold); a >= 0 && (first < 0 || a < first) {
			first, end = a, b
		}
	}
	from, to := 0, len(s)
	if len(s) > width {
		// A third of the window before the match, and the whole match
		// in it, however long.
		from = max(first-width/3, 0)
		to = min(max(from+width, end), len(s))
		from = max(min(from, to-width), 0)
		for from > 0 && !utf8.RuneStart(s[from]) {
			from--
		}
		for to < len(s) && !utf8.RuneStart(s[to]) {
			to++
		}
	}
	segs := markAll(s[from:to], terms, fold)
	for i := range segs {
		if flat {
			segs[i].Text = oneLine.Replace(segs[i].Text)
		}
	}
	if from > 0 {
		segs = append([]seg{{Text: "…"}}, segs...)
	}
	if to < len(s) {
		segs = append(segs, seg{Text: "…"})
	}
	return segs
}
