package web

import (
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/fantashley/pair-tree/internal/difftext"
	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gitx"
)

// Limits of a commit's pages. Variables so tests can lower them.
var (
	// MaxCommitFiles is how many of a commit's changed files its page
	// lists.
	MaxCommitFiles = 300
	// MaxCommitRecords is how many of the commit records that name a
	// commit its page lists and reads turns from, the latest first.
	MaxCommitRecords = 20
	// MaxCommitTurns is how many of the turns a commit holds its page
	// lists.
	MaxCommitTurns = 50
	// MaxTreeEntries is how many entries of a commit's folder its page
	// lists.
	MaxTreeEntries = 5000
)

// failCommit answers for an error of a commit's page.
func (rq *request) failCommit(err error) {
	if errors.Is(err, engine.ErrTooLarge) {
		rq.fail(http.StatusRequestEntityTooLarge, "Too large to show", "This is more of the repository than a page reads: a commit's message over 1 MiB, or a folder with too many entries.")
		return
	}
	rq.failErr(err)
}

func (s *Server) commitURL(project, commit string) string {
	return s.u("p/" + project + "/commit/" + commit)
}

func (s *Server) commitFileURL(project, commit, p string) string {
	return s.u("p/"+project+"/commit/"+commit+"/file", "path", p)
}

func (s *Server) commitTreeURL(project, commit, dir string) string {
	return s.u("p/"+project+"/commit/"+commit+"/tree", "dir", dir)
}

// commitOf resolves a commit page's project and commit. A commit named
// by a prefix of its ID is redirected to the page of the full one. ok
// is false when it has answered.
func (rq *request) commitOf(project, commit, sub string) (*engine.Project, bool) {
	s := rq.s
	p, err := s.eng.Project(project)
	if err != nil {
		rq.failErr(err)
		return nil, false
	}
	rq.scope = scope{project: p.ID}
	if engine.ValidOID(commit) {
		return p, true
	}
	full, err := s.eng.ResolveCommitPrefix(rq.ctx, p.ID, commit)
	if err != nil {
		rq.failErr(err)
		return nil, false
	}
	to := "p/" + p.ID + "/commit/" + full
	if sub != "" {
		to += "/" + sub
	}
	http.Redirect(rq.w, rq.r, s.u(to, "path", rq.q.Get("path"), "dir", rq.q.Get("dir")), http.StatusFound)
	return nil, false
}

// commitCrumbs are the breadcrumbs of a path in a commit.
func (rq *request) commitCrumbs(p *engine.Project, commit, at string, file bool) []link {
	s := rq.s
	crumbs := []link{{Text: p.ShortName(), URL: s.u("p/" + p.ID)}, {Text: "commit " + short(commit), URL: s.commitURL(p.ID, commit)}}
	if at == "" {
		return crumbs
	}
	parts := strings.Split(at, "/")
	for i, part := range parts {
		l := link{Text: part}
		if i < len(parts)-1 || !file {
			l.URL = s.commitTreeURL(p.ID, commit, strings.Join(parts[:i+1], "/"))
		}
		crumbs = append(crumbs, l)
	}
	return crumbs
}

type commitRecordRow struct {
	Worktree link
	History  string
	Seq      int64
	When     when
	Brought  bool
	Files    int
}

type commitFileRow struct {
	Path, Status     string
	FileURL, DiffURL string
}

type commitAlias struct {
	From  []link
	Lines int
	By    string
	When  when
}

type commitBody struct {
	Commit, Subject, Message string
	Author, Committer        string
	AuthorWhen, CommitWhen   when
	Parents                  []link
	TreeURL                  string
	Records                  []commitRecordRow
	MoreRecords              int
	Alias                    *commitAlias
	Turns                    []link
	MoreTurns                int
	Outside                  int
	Files                    []commitFileRow
	MoreFiles                int
	Merge                    bool
	// NoParent: no repository here holds the parent to compare with.
	// TooMany: the list of changed files is too long to read.
	NoParent, TooMany bool
}

func changeStatus(c gitx.TreeChange) string {
	switch c.Status {
	case "A":
		return "added"
	case "D":
		return "deleted"
	case "T":
		return "type changed"
	}
	return "modified"
}

func (rq *request) commit(project, commit string) {
	p, ok := rq.commitOf(project, commit, "")
	if !ok {
		return
	}
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	gc, err := s.eng.GitCommit(rq.ctx, p.ID, commit)
	if err != nil {
		rq.failCommit(err)
		return
	}
	subject, rest, _ := strings.Cut(gc.Message, "\n")
	body := commitBody{Commit: commit, Subject: subject, Message: strings.Trim(rest, "\n"), Author: gc.Author, Committer: gc.Committer,
		AuthorWhen: s.when(gc.AuthorTime), CommitWhen: s.when(gc.CommitTime), TreeURL: s.commitTreeURL(p.ID, commit, ""), Merge: len(gc.Parents) > 1, NoParent: gc.NoParent, TooMany: gc.TooMany}
	for _, par := range gc.Parents {
		body.Parents = append(body.Parents, link{Text: short(par), URL: s.commitURL(p.ID, par)})
	}
	cache := map[string]*threadInfo{}
	type turnKey struct {
		thread string
		event  int64
	}
	seen := map[turnKey]bool{}
	addTurn := func(thread string, event int64, files int) {
		k := turnKey{thread, event}
		if seen[k] {
			return
		}
		seen[k] = true
		if len(body.Turns) == MaxCommitTurns {
			body.MoreTurns++
			return
		}
		body.Turns = append(body.Turns, rq.turnLink(cache, thread, event, files))
	}
	// holds adds the turns the commit records of a commit hold, the
	// latest record first: its turns are the ones listed first.
	holds := func(of string, list bool) bool {
		recs := v.CommitRecords(p.ID, of)
		if len(recs) > MaxCommitRecords {
			if list {
				body.MoreRecords = len(recs) - MaxCommitRecords
			}
			recs = recs[:MaxCommitRecords]
		}
		for i, r := range recs {
			c := r.Commit
			if list {
				body.Records = append(body.Records, commitRecordRow{Worktree: link{Text: r.Worktree, URL: s.stateURL(v, "tree", r.Worktree, r.Seq, "", "")},
					History: s.historyURL(v, r.Worktree, r.Seq), Seq: r.Seq, When: s.when(c.Time), Brought: c.Brought, Files: len(c.Paths)})
			}
			turns, outside, err := v.CommitTurns(rq.ctx, r.Worktree, c)
			if err != nil {
				rq.failErr(err)
				return false
			}
			for _, t := range turns {
				addTurn(t.Thread, t.Event, len(t.Paths))
			}
			if list && (i == 0 || outside > body.Outside) {
				body.Outside = outside
			}
		}
		return true
	}
	if !holds(commit, true) {
		return
	}
	var warnings []string
	al, err := s.eng.CommitAliasOf(p.ID, commit)
	if err != nil {
		warnings = append(warnings, "The project's commit aliases couldn't be read: "+err.Error())
	}
	if al != nil {
		ca := &commitAlias{Lines: al.Lines(), By: al.Author, When: s.when(al.Time)}
		// An aliased commit holds what the commits its alias maps its
		// lines from hold.
		from := map[string]bool{}
		for _, spans := range al.Paths {
			for _, sp := range spans {
				if !from[sp.Commit] {
					from[sp.Commit] = true
					ca.From = append(ca.From, link{Text: short(sp.Commit), URL: s.commitURL(p.ID, sp.Commit)})
				}
			}
		}
		slices.SortFunc(ca.From, func(a, b link) int { return strings.Compare(a.Text, b.Text) })
		body.Alias = ca
		for i, l := range ca.From {
			if i == MaxCommitRecords {
				break
			}
			for c := range from {
				if short(c) == l.Text && !holds(c, false) {
					return
				}
			}
		}
	}
	for i, c := range gc.Changes {
		if i == MaxCommitFiles {
			body.MoreFiles = len(gc.Changes) - i
			break
		}
		row := commitFileRow{Path: c.Path, Status: changeStatus(c), DiffURL: s.u("p/"+p.ID+"/commit/"+commit+"/diff", "path", c.Path)}
		if !c.Absent() {
			row.FileURL = s.commitFileURL(p.ID, commit, c.Path)
		}
		body.Files = append(body.Files, row)
	}
	title := subject
	if title == "" {
		title = "commit " + short(commit)
	}
	if err := rq.ctx.Err(); err != nil {
		rq.failErr(err)
		return
	}
	rq.render(http.StatusOK, "commit", title, rq.commitCrumbs(p, commit, "", false), append(v.Warnings, warnings...), body)
}

func (rq *request) commitDiff(project, commit string) {
	p, ok := rq.commitOf(project, commit, "diff")
	if !ok {
		return
	}
	s := rq.s
	at := rq.q.Get("path")
	body := diffBody{Path: at, Back: link{Text: "The commit", URL: s.commitURL(p.ID, commit)}}
	fds, err := s.eng.CommitDiff(rq.ctx, p.ID, commit, at, MaxBlameBytes)
	switch {
	case errors.Is(err, engine.ErrTooLarge):
		body.Note, err = tooLarge, nil
	case errors.Is(err, engine.ErrNoParent):
		body.Note, err = "The commit's parent isn't in a repository here (a shallow clone): there is nothing to compare with.", nil
	}
	if err != nil {
		rq.failErr(err)
		return
	}
	body.Files = diffFiles(fds)
	rq.render(http.StatusOK, "diff", at+" · commit "+short(commit), append(rq.commitCrumbs(p, commit, "", false), link{Text: at}), nil, body)
}

type commitInfo struct {
	Commit, Short, URL string
	Subject            string
}

type commitTreeBody struct {
	Info    commitInfo
	Dir     string
	Entries []treeEntry
	More    int
}

func (rq *request) commitTree(project, commit string) {
	p, ok := rq.commitOf(project, commit, "tree")
	if !ok {
		return
	}
	s := rq.s
	dir := strings.Trim(rq.q.Get("dir"), "/")
	ents, err := s.eng.CommitTree(rq.ctx, p.ID, commit, dir)
	if err != nil {
		rq.failCommit(err)
		return
	}
	more := 0
	if len(ents) > MaxTreeEntries {
		more, ents = len(ents)-MaxTreeEntries, ents[:MaxTreeEntries]
	}
	var dirs, leaves []treeEntry
	for _, ent := range ents {
		name := path.Base(ent.Path)
		kind := "file"
		switch {
		case ent.Type == "tree":
			dirs = append(dirs, treeEntry{Name: name, Kind: "dir", URL: s.commitTreeURL(p.ID, commit, ent.Path)})
			continue
		case ent.Mode == gitx.ModeSymlink:
			kind = "symlink"
		case ent.Type != "blob":
			kind = "submodule"
		}
		leaves = append(leaves, treeEntry{Name: name, Kind: kind, URL: s.commitFileURL(p.ID, commit, ent.Path)})
	}
	byName := func(a, b treeEntry) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(dirs, byName)
	slices.SortFunc(leaves, byName)
	body := commitTreeBody{Info: commitInfo{Commit: commit, Short: short(commit), URL: s.commitURL(p.ID, commit)}, Dir: dir, Entries: append(dirs, leaves...), More: more}
	title := "commit " + short(commit)
	if dir != "" {
		title = dir + " · " + title
	}
	rq.render(http.StatusOK, "ctree", title, rq.commitCrumbs(p, commit, dir, false), nil, body)
}

type commitFileBody struct {
	Info    commitInfo
	Path    string
	TreeURL string
	// Kind is text, plain (shown without blame), binary, submodule or
	// large (not shown).
	Kind   string
	Note   string
	Target string
	Runs   []run
	Lines  []codeLine
	Total  int
	Shares []share
}

func (rq *request) commitFile(project, commit string) {
	p, ok := rq.commitOf(project, commit, "file")
	if !ok {
		return
	}
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	at := rq.q.Get("path")
	body := commitFileBody{Info: commitInfo{Commit: commit, Short: short(commit), URL: s.commitURL(p.ID, commit)}, Path: at,
		TreeURL: s.commitTreeURL(p.ID, commit, commitDir(at))}
	cb, err := s.eng.CommitBlob(rq.ctx, p.ID, commit, at, MaxBlameBytes)
	if err != nil {
		rq.failCommit(err)
		return
	}
	var warnings []string
	plain := func(lines []string) {
		for i, l := range lines[:min(len(lines), MaxLines)] {
			body.Lines = append(body.Lines, codeLine{N: i + 1, Text: strings.TrimSuffix(l, "\n")})
		}
	}
	switch {
	case cb.Entry.Type != "blob":
		body.Kind, body.Note = "submodule", "A submodule at commit "+cb.Entry.OID+"."
	case cb.Data == nil:
		body.Kind, body.Note = "large", fmt.Sprintf("This file is large (%d bytes): it isn't shown here.", cb.Size)
	case cb.Entry.Mode == gitx.ModeSymlink:
		body.Kind, body.Target = "plain", string(cb.Data)
		plain([]string{string(cb.Data)})
	case difftext.IsBinary(cb.Data):
		body.Kind, body.Note = "binary", fmt.Sprintf("A binary file of %d bytes.", len(cb.Data))
	default:
		lines := difftext.Lines(cb.Data)
		body.Total = len(lines)
		if len(lines) > MaxLines {
			body.Kind = "plain"
			body.Note = fmt.Sprintf("This file is long (%d lines): it is shown without blame.", len(lines))
			plain(lines)
			break
		}
		// The blame alone reads PairDB: it takes a slot, then the blob
		// guard with the bounded wait, and gives both back before the
		// page is written.
		select {
		case s.blames <- struct{}{}:
		case <-rq.ctx.Done():
			rq.failErr(rq.ctx.Err())
			return
		}
		var res *engine.BlameResult
		err := func() error {
			// Given back however the blame ends, a panic included.
			defer func() { <-s.blames }()
			return rq.withGuard(func() (err error) {
				res, err = v.BlameCommit(rq.ctx, p.ID, commit, at, MaxBlameBytes)
				return err
			})
		}()
		if errors.Is(err, engine.ErrTooLarge) && rq.ctx.Err() == nil {
			body.Kind = "plain"
			body.Note = "Who wrote this file's lines can't be shown here: its history is more of the repository than a page reads."
			plain(lines)
			break
		}
		if err != nil {
			rq.failErr(err)
			return
		}
		warnings = res.Warnings
		body.Kind = "text"
		body.Runs, body.Shares = rq.runs(v, res, p.ID)
	}
	if err := rq.ctx.Err(); err != nil {
		rq.failErr(err)
		return
	}
	if body.Target == "" {
		highlightFile(at, body.Lines, body.Runs)
	}
	rq.render(http.StatusOK, "cfile", path.Base(at)+" · commit "+short(commit), rq.commitCrumbs(p, commit, at, true), warnings, body)
}

// commitDir returns the folder of the file at, "" for the top folder.
func commitDir(at string) string {
	if dir := path.Dir(at); dir != "." {
		return dir
	}
	return ""
}
