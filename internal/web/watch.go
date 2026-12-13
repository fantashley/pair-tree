package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/store"
)

// A page that shows history as it is now (a conversation, a worktree's
// timeline, a project) carries a mark of what it shows; the script
// asks now and then for the mark of what there is now, and offers a
// reload when they differ. See docs/DESIGN.md, "Noticing new history".

// watch is what a page's script polls: URL answers with the mark of
// the history as it is now, Mark is the page's.
type watch struct {
	URL, Mark string
}

func markOf(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:8])
}

// threadMark is the mark of a thread: the last batch of its events
// (last), how many edits credit it in whatever worktree (its own, a
// shared one, one where it wrote as a guest), and the last batch of
// each worktree holding one, where a commit of its edits is recorded.
func threadMark(v *engine.HistoryView, thread, last string) string {
	parts := []string{"t", last, fmt.Sprint(v.ThreadEdits(thread))}
	for _, wt := range v.ThreadWorktrees(thread) {
		parts = append(parts, wt+"="+v.LastBatch(wt))
	}
	return markOf(parts...)
}

// worktreeMark is the mark of a worktree: the last batch of its log.
func worktreeMark(v *engine.HistoryView, wt string) string {
	return markOf("w", v.LastBatch(wt))
}

// projectMark is the mark of a project: its worktrees, each with the
// last batch of its log, so a worktree made since changes it too.
func projectMark(v *engine.HistoryView, project string) string {
	parts := []string{"p"}
	for _, w := range v.Worktrees() {
		if w.Project == project {
			parts = append(parts, w.ID+"="+v.LastBatch(w.ID))
		}
	}
	return markOf(parts...)
}

// lastEvent is the batch of the last of a thread's events.
func lastEvent(evs []engine.Event) string {
	if len(evs) == 0 {
		return ""
	}
	return evs[len(evs)-1].Batch
}

// watchThread, watchWorktree and watchProject make the page being
// rendered watch what it shows: the mark is made from what the page
// read (th, v), so it is the mark of exactly that. A fragment has no
// page to offer a reload in, and a thread that is gone records nothing
// more.
func (rq *request) watchThread(v *engine.HistoryView, th *engine.ThreadHistory) {
	if th.Thread != nil {
		rq.setWatch("t", th.ID, threadMark(v, th.ID, lastEvent(th.Events)))
	}
}

func (rq *request) watchWorktree(v *engine.HistoryView, wt string) {
	rq.setWatch("w", wt, worktreeMark(v, wt))
}

func (rq *request) watchProject(v *engine.HistoryView, project string) {
	rq.setWatch("p", project, projectMark(v, project))
}

func (rq *request) setWatch(key, id, mark string) {
	if rq.q.Get("fragment") == "" {
		rq.watch = &watch{URL: rq.s.u("mark", key, id), Mark: mark}
	}
}

// polled runs fn with a view of the history for a poll, one poll at a
// time. A poll first takes the signature of the worktrees' files
// (stats only), and while that is what it was before the last poll's
// view was made, that view still stands and nothing is read. When it
// changed, the index is brought up to date as for a page: only the
// logs whose files changed are read (engine.History.View).
func (s *Server) polled(ctx context.Context, fn func(v *engine.HistoryView)) error {
	select {
	case s.polls <- struct{}{}:
		defer func() { <-s.polls }()
	case <-ctx.Done():
		return ctx.Err()
	}
	sig, err := s.eng.HistorySignature()
	if err != nil {
		return err
	}
	if s.pollView == nil || s.pollSig != sig {
		v, err := s.hist.View(ctx)
		if err != nil {
			return err
		}
		// The signature from before the view was made: a change
		// between the two only makes the next poll look again.
		s.pollSig, s.pollView = sig, v
	}
	fn(s.pollView)
	return nil
}

// mark answers a page's poll: the mark of one thread (t), worktree (w)
// or project (p) as it is now. It takes no lock, not even the blob
// guard, and reads no blob: it answers while a gc or a pull holds
// PairDB. A history caught mid-change only gives a mark that differs,
// which offers a reload.
func (rq *request) mark() {
	s := rq.s
	t, w, p := rq.q.Get("t"), rq.q.Get("w"), rq.q.Get("p")
	var mark string
	var err error
	switch {
	case t != "" && w == "" && p == "" && engine.CheckThreadID(t) == nil:
		// The events' last batch from the log's end alone; one the
		// probe can't find there is a mark no page has.
		last, ok, perr := s.eng.LastEventBatch(t)
		if perr != nil {
			err = perr
			break
		}
		if !ok {
			last = "?"
		}
		err = s.polled(rq.ctx, func(v *engine.HistoryView) { mark = threadMark(v, t, last) })
	case w != "" && t == "" && p == "" && store.HasPrefix(w, store.PrefixWorktree):
		err = s.polled(rq.ctx, func(v *engine.HistoryView) { mark = worktreeMark(v, w) })
	case p != "" && t == "" && w == "" && store.HasPrefix(p, store.PrefixProject):
		err = s.polled(rq.ctx, func(v *engine.HistoryView) { mark = projectMark(v, p) })
	default:
		rq.fail(http.StatusNotFound, "Not found", "")
		return
	}
	if err != nil {
		rq.failErr(err)
		return
	}
	rq.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if rq.r.Method != http.MethodHead {
		rq.w.Write([]byte(mark))
	}
}
