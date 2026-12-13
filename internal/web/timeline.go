package web

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/fantashley/pair-tree/internal/engine"
)

// Limits of the timeline page. They are variables so tests can lower
// them.
var (
	// HistoryPage is how many entries one page of a timeline shows.
	HistoryPage = 100
	// HistoryPaths is how many of an entry's paths are listed.
	HistoryPaths = 12
	// HistoryTurns is how many of the turns a commit holds are listed.
	HistoryTurns = 20
	// SummaryWait bounds reading the commits' subjects from Git.
	SummaryWait = 5 * time.Second
)

type historyPath struct {
	// From is the path a rename moved the file from.
	Path, From, Op, URL string
	Count               int
}

// historyEntry is one entry of a worktree's timeline.
type historyEntry struct {
	// Kind is edits, merge or commit.
	Kind  string
	When  when
	Who   who
	Title link
	// In is the conversation, said after the title.
	In     *link
	Origin string
	Guest  bool
	// Records says which records the entry is.
	Records  string
	StateURL string
	EditURL  string
	// PickURL chooses the state after the entry to compare another
	// with; CompareURL, while one is chosen, compares the two.
	PickURL, CompareURL string
	Paths               []historyPath
	More                int
	// Source is the state a merge took from.
	Source *link
	// A commit record.
	Commit    string
	CommitURL string
	Subject   string
	Author    string
	Brought   bool
	Files     int
	Turns     []link
	MoreTurns int
	Outside   int
}

type historyBody struct {
	Worktree  string
	Head      int64
	To        int64
	Owner     *link
	Tombstone bool
	TreeURL   string
	Entries   []historyEntry
	OlderURL  string
	NewestURL string
	Empty     bool
	// Pick is the state chosen to compare another with.
	Pick *pickBody
}

// pickBody is the state a timeline's entries are compared with.
type pickBody struct {
	Seq int64
	// StartURL compares it with the worktree as it was made, and
	// HeadURL with its head; CancelURL is the timeline without it.
	StartURL, HeadURL, CancelURL string
}

// historyURL is the URL of a worktree's timeline from record to down
// (0: from its head).
func (s *Server) historyURL(v *engine.HistoryView, wt string, to int64) string {
	if to <= 0 {
		return s.u("w/" + wt + "/history")
	}
	return s.u("w/"+wt+"/history", "to", strconv.FormatInt(to, 10), "b", v.BatchOf(wt, to))
}

func (rq *request) timeline(wt string) {
	s := rq.s
	v, err := rq.view()
	if err != nil {
		rq.failErr(err)
		return
	}
	w, found := v.Worktree(wt)
	if !found {
		rq.fail(http.StatusNotFound, "Not found", "There is no worktree "+wt+" here.")
		return
	}
	rq.scope = scope{project: w.Project, worktree: wt}
	head, _ := v.Head(wt)
	latest := link{Text: "The worktree's history as it is now", URL: s.historyURL(v, wt, 0)}
	var to int64
	if raw := rq.q.Get("to"); raw != "" {
		to, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || to < 1 {
			rq.fail(http.StatusNotFound, "Not found", "to must be a record's number.", latest)
			return
		}
		if b := rq.q.Get("b"); b != "" && v.BatchOf(wt, to) != b {
			rq.stale("record", latest)
			return
		}
		if to > head {
			rq.fail(http.StatusNotFound, "Not found", fmt.Sprintf("Worktree %s has no record %d: its head is %d.", wt, to, head), latest)
			return
		}
	}
	// A state chosen to compare with: each entry then links to the
	// comparison of the two, the earlier first.
	pick, picking, err := rq.seqParam("pick")
	if err != nil {
		rq.fail(http.StatusNotFound, "Not found", err.Error()+".", latest)
		return
	}
	if picking && !rq.pinned(v, wt, pick, "pb", latest) {
		return
	}
	entries, next, err := v.Timeline(rq.ctx, wt, to, HistoryPage)
	if err != nil {
		rq.failErr(err)
		return
	}
	body := historyBody{Worktree: wt, Head: head, To: to, Tombstone: w.Tombstone, TreeURL: s.stateURL(v, "tree", wt, head, "", ""), Empty: len(entries) == 0}
	if to != 0 && to != head {
		body.NewestURL = latest.URL
	}
	if next > 0 {
		body.OlderURL = s.historyURL(v, wt, next)
	}
	if picking {
		body.Pick = &pickBody{Seq: pick, CancelURL: s.historyURL(v, wt, to)}
		if pick != 0 {
			body.Pick.StartURL = s.compareURL(v, wt, 0, pick, "", "")
		}
		if pick != head {
			body.Pick.HeadURL = s.compareURL(v, wt, pick, head, "", "")
		}
		pk, pb := strconv.FormatInt(pick, 10), v.BatchOf(wt, pick)
		body.NewestURL = ""
		if to != 0 && to != head {
			body.NewestURL = s.u("w/"+wt+"/history", "pick", pk, "pb", pb)
		}
		if next > 0 {
			body.OlderURL = s.u("w/"+wt+"/history", "to", strconv.FormatInt(next, 10), "b", v.BatchOf(wt, next), "pick", pk, "pb", pb)
		}
	}
	cache := map[string]*threadInfo{}
	if w.Owner != "" {
		body.Owner = &link{Text: rq.threadInfo(cache, w.Owner).Title, URL: s.u("t/" + w.Owner)}
	}
	var commits []string
	for _, e := range entries {
		if e.Commit != nil {
			commits = append(commits, e.Commit.Commit)
		}
	}
	// The commits' subjects, from a repository on this machine: without
	// one, or in time, they are listed by their IDs alone.
	var sums map[string]engine.CommitSummary
	var warnings []string
	if len(commits) > 0 {
		ctx, cancel := context.WithTimeout(rq.ctx, SummaryWait)
		sums, err = s.eng.CommitSummaries(ctx, w.Project, commits)
		cancel()
		if err != nil {
			if rq.ctx.Err() != nil {
				rq.failErr(rq.ctx.Err())
				return
			}
			warnings = append(warnings, "The commits' messages couldn't be read from Git: "+err.Error())
		}
	}
	// Titles come from the threads' events, read once per thread under
	// the request's time: out of time, the page fails, never half made.
	for _, e := range entries {
		if err := rq.ctx.Err(); err != nil {
			rq.failErr(err)
			return
		}
		he := historyEntry{Kind: e.Kind, When: s.when(e.End), StateURL: s.stateURL(v, "tree", wt, e.Last, "", ""), EditURL: s.editURL(v, wt, e.Last)}
		switch {
		case !picking:
			he.PickURL = s.pickURL(v, wt, e.Last)
		case e.Last != pick:
			he.CompareURL = s.compareURL(v, wt, min(pick, e.Last), max(pick, e.Last), "", "")
		}
		switch {
		case e.First == e.Last:
			he.Records = fmt.Sprintf("record %d", e.Last)
		case e.Batches > 1:
			he.Records = fmt.Sprintf("records %d to %d, in %d batches", e.First, e.Last, e.Batches)
		default:
			he.Records = fmt.Sprintf("records %d to %d", e.First, e.Last)
		}
		if e.Commit != nil {
			c := e.Commit
			he.Commit, he.CommitURL, he.Brought, he.Files, he.Outside = c.Commit, s.commitURL(w.Project, c.Commit), c.Brought, len(c.Paths), e.Outside
			if sum, ok := sums[c.Commit]; ok {
				he.Subject, he.Author = sum.Subject, sum.Author
			}
			for i, t := range e.Turns {
				if i == HistoryTurns {
					he.MoreTurns = len(e.Turns) - i
					break
				}
				he.Turns = append(he.Turns, rq.turnLink(cache, t.Thread, t.Event, len(t.Paths)))
			}
			body.Entries = append(body.Entries, he)
			continue
		}
		he.Who, he.Guest = authorOf(e.Author), e.Guest
		if e.Origin != engine.OriginSync {
			he.Origin = e.Origin
		}
		switch {
		case e.Thread == "":
			he.Title = link{Text: "outside any conversation"}
		case e.Event == 0:
			he.Title = link{Text: "outside any turn"}
			he.In = rq.threadLink(cache, e.Thread)
		default:
			he.Title = rq.turnLink(cache, e.Thread, e.Event, 0)
			he.In = rq.threadLink(cache, e.Thread)
		}
		// The state merged: the merge record's, or, for the merge's
		// edits in an entry that doesn't end with it (its conflicts
		// follow them, under another origin), the edits' own source.
		src := e.Src
		if e.Origin != engine.OriginMerge {
			src = nil
		}
		if e.Merge != nil {
			he.Kind, src = engine.TimelineMerge, &e.Merge.Src
		}
		if src != nil {
			he.Source = &link{Text: fmt.Sprintf("%s at %d", src.Worktree, src.Seq), URL: s.stateURL(v, "tree", src.Worktree, src.Seq, "", "")}
			if _, ok := v.Worktree(src.Worktree); !ok {
				he.Source.URL, he.Source.Note = "", "gone"
			}
		}
		for i, p := range e.Paths {
			if i == HistoryPaths {
				he.More = len(e.Paths) - i
				break
			}
			he.Paths = append(he.Paths, historyPath{Path: p.Path, From: p.From, Op: p.Op, URL: s.editURL(v, wt, p.Seq), Count: p.Count})
		}
		body.Entries = append(body.Entries, he)
	}
	// A thread's events read out of time leave its links untitled:
	// fail whole instead.
	if err := rq.ctx.Err(); err != nil {
		rq.failErr(err)
		return
	}
	if rq.q.Get("to") == "" {
		// The history as it is now; a page that starts at an older
		// record names it, and stays as it is.
		rq.watchWorktree(v, wt)
	}
	rq.render(http.StatusOK, "history", "History · "+wt, append(rq.stateCrumbs(v, w, head, "", false), link{Text: "history"}), append(v.Warnings, warnings...), body)
}

// threadLink is a link to a conversation, by its title.
func (rq *request) threadLink(cache map[string]*threadInfo, thread string) *link {
	ti := rq.threadInfo(cache, thread)
	l := &link{Text: ti.Title, URL: rq.s.u("t/" + thread)}
	if ti.Thread == nil {
		l.Note = "conversation deleted"
	}
	return l
}

// turnLink is a link to a turn, by its prompt's first line; files, if
// not 0, is said after it. A turn whose conversation or opening event
// is gone is named by its number.
func (rq *request) turnLink(cache map[string]*threadInfo, thread string, event int64, files int) link {
	ti := rq.threadInfo(cache, thread)
	l := link{Text: fmt.Sprintf("turn %d of %s", event, ti.Title), URL: rq.s.u("t/" + thread + "/turn/" + strconv.FormatInt(event, 10))}
	if ev := ti.events[event]; ev != nil {
		l.URL = rq.s.turnURL(thread, ev)
		if p := promptTitle(ev.Text, 120); p != "" {
			l.Text = p
		}
	}
	switch {
	case files == 1:
		l.Note = "1 file"
	case files > 1:
		l.Note = fmt.Sprintf("%d files", files)
	}
	return l
}
