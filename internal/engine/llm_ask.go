package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// thread ask (docs/DESIGN.md, "Model-backed commands"): a question is
// answered from the messages of a project's threads that hold its
// words. The search is local; only the excerpts found are sent.

// The limits of a question.
const (
	MaxQuestion       = 2 << 10
	MaxAskTerms       = 32
	DefaultAskThreads = 8
)

const askTask = "Answer the question in the task from the sources. They were found by searching several conversations " +
	"for the question's words, so they may hold only part of the answer, or none of it."

// AskOptions say what a question is asked of.
type AskOptions struct {
	// Project is the project whose threads are searched: those that
	// own, attached or had one of its worktrees, archived ones aside.
	Project string
	// Question is the person's question.
	Question string
	// Terms are the words to search for; nil means the question's
	// significant words.
	Terms []string
	// Threads limits the search to these threads, which must be the
	// project's; nil means all of them.
	Threads []string
	// MaxThreads is how many threads the sources may come from (0:
	// DefaultAskThreads).
	MaxThreads             int
	MaxBytes, ExcerptBytes int
}

// askStop are words too common to find anything by.
var askStop = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields("a about after all also an and any are as at be because been before but by can could did do does " +
		"for from had has have how if in into is it its just more most not of on or other our out over should so some such than that " +
		"the their them then there these they this those to under up us was we were what when where which while who why will with would you your") {
		m[w] = true
	}
	return m
}()

// AskTerms returns the words a question is searched by: its words of
// three characters or more that aren't among the commonest, in lower
// case, each once, in the question's order.
func AskTerms(question string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(question), func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.')
	}) {
		w = strings.Trim(w, "-._")
		if utf8.RuneCountInString(w) < 3 || askStop[w] || slices.Contains(out, w) {
			continue
		}
		out = append(out, w)
	}
	if len(out) > MaxAskTerms {
		out = out[:MaxAskTerms]
	}
	return out
}

// clipAround returns n bytes of s around the byte at, cut between
// characters, and whether it cut.
func clipAround(s string, at, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	start := max(at-n/3, 0)
	if start+n > len(s) {
		start = len(s) - n
	}
	for start > 0 && !utf8.RuneStart(s[start]) {
		start--
	}
	end := start + n
	for end < len(s) && end > start && !utf8.RuneStart(s[end]) {
		end--
	}
	if end > len(s) {
		end = len(s)
	}
	return s[start:end], true
}

// minSource is less than any source takes in a request.
const minSource = 64

// unlowered returns the place in s of the byte that is at i in
// strings.ToLower(s): lower case can take more or fewer bytes.
func unlowered(s string, i int) int {
	low := 0
	for at, r := range s {
		if low >= i {
			return at
		}
		low += utf8.RuneLen(unicode.ToLower(r))
	}
	return len(s)
}

// askHit is a message that holds one of the terms.
type askHit struct {
	thread string
	// i is the message's place among the thread's sendable messages.
	i     int
	score int
	at    int
	time  time.Time
}

// AskLLMRequest builds the request for a question: excerpts of the
// messages, by the person and by agents, of the project's threads that
// hold the most of the terms, the most recent first among equals, each
// with the messages next to it, from at most MaxThreads threads. The
// same kinds of text as ThreadLLMRequest, and no other. With no message
// found the error is ErrNothingToSend. It reads only.
func (e *Engine) AskLLMRequest(ctx context.Context, opts AskOptions) (*LLMRequest, error) {
	limit, excerpt, err := llmLimits(opts.MaxBytes, opts.ExcerptBytes)
	if err != nil {
		return nil, err
	}
	question := strings.TrimSpace(opts.Question)
	if question == "" || len(question) > MaxQuestion || !utf8.ValidString(question) {
		return nil, fmt.Errorf("a question is text of at most %d bytes", MaxQuestion)
	}
	terms := opts.Terms
	if terms == nil {
		terms = AskTerms(question)
	} else {
		var given []string
		for _, w := range terms {
			if w = strings.ToLower(strings.TrimSpace(w)); w != "" && !slices.Contains(given, w) {
				given = append(given, w)
			}
		}
		terms = given
	}
	if len(terms) == 0 {
		return nil, errors.New("the question has no word to search by: give some with --terms")
	}
	if len(terms) > MaxAskTerms {
		return nil, fmt.Errorf("at most %d words to search by, not %d", MaxAskTerms, len(terms))
	}
	maxThreads := opts.MaxThreads
	if maxThreads <= 0 {
		maxThreads = DefaultAskThreads
	}
	if _, err := e.Project(opts.Project); err != nil {
		return nil, err
	}
	threads, err := e.readThreads()
	if err != nil {
		return nil, err
	}
	all, err := e.listWorktrees("", true)
	if err != nil {
		return nil, err
	}
	wts := map[string]*Worktree{}
	for i := range all {
		wts[all[i].ID] = &all[i]
	}
	for _, id := range opts.Threads {
		if !slices.ContainsFunc(threads, func(t Thread) bool { return t.ID == id }) {
			return nil, fmt.Errorf("%w: thread %s", ErrNotFound, id)
		}
	}
	// The messages of the threads that have a hit, to take a hit's
	// neighbours from.
	messages := map[string][]Event{}
	var hits []askHit
	searched := 0
	for _, t := range threads {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		named := slices.Contains(opts.Threads, t.ID)
		if opts.Threads != nil && !named || t.Archived && !named {
			continue
		}
		events, err := e.EventsContext(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		mine := false
		for id := range tiedWorktrees(t, events, wts, nil) {
			if w := wts[id]; w != nil && w.Project == opts.Project {
				mine = true
				break
			}
		}
		if !mine {
			if named {
				return nil, fmt.Errorf("thread %s isn't project %s's: it owned or attached no worktree of it", t.ID, opts.Project)
			}
			continue
		}
		searched++
		var sendable []Event
		found := false
		for _, ev := range Visible(events) {
			if ev.Kind != EventMessage || ev.Role != RoleUser && ev.Role != RoleAgent || strings.TrimSpace(ev.Text) == "" {
				continue
			}
			low := strings.ToLower(ev.Text)
			score, at := 0, -1
			for _, w := range terms {
				if i := strings.Index(low, w); i >= 0 {
					score++
					if at < 0 || i < at {
						at = i
					}
				}
			}
			if score > 0 {
				hits = append(hits, askHit{thread: t.ID, i: len(sendable), score: score, at: unlowered(ev.Text, at), time: ev.Time})
				found = true
			}
			sendable = append(sendable, Event{Seq: ev.Seq, Role: ev.Role, Text: ev.Text})
		}
		if found {
			messages[t.ID] = sendable
		}
	}
	if len(hits) == 0 {
		return nil, fmt.Errorf("%w: no message in project %s's %d %s holds any of: %s (--terms gives other words to search by)",
			ErrNothingToSend, opts.Project, searched, pluralThreads(searched), strings.Join(terms, ", "))
	}
	sort.SliceStable(hits, func(a, b int) bool {
		x, y := hits[a], hits[b]
		switch {
		case x.score != y.score:
			return x.score > y.score
		case !x.time.Equal(y.time):
			return x.time.After(y.time)
		case x.thread != y.thread:
			return x.thread < y.thread
		}
		return x.i > y.i
	})
	req := &LLMRequest{
		Format:   llmRequestFormat,
		Task:     LLMTask{Kind: LLMAsk, Instructions: llmRules + " " + askTask, Question: question},
		Coverage: LLMCoverage{Project: opts.Project, Threads: searched, Terms: terms, Messages: len(hits), Sent: len(hits) * 3, Clipped: len(hits) * 3},
		Sources:  []LLMSource{},
	}
	if err := req.encode(); err != nil {
		return nil, err
	}
	room := limit - len(req.Bytes) - sourcesSlack
	type key struct {
		thread string
		i      int
	}
	taken := map[key]bool{}
	// Where each matching message's first word is: a message is cut
	// around it however it came to be taken.
	found := map[key]int{}
	for _, h := range hits {
		found[key{h.thread, h.i}] = h.at
	}
	var order []string // the threads sources come from, by their best hit
	type picked struct {
		key
		src LLMSource
	}
	var picks []picked
	take := func(thread string, i int) (bool, error) {
		k := key{thread, i}
		ms := messages[thread]
		if i < 0 || i >= len(ms) || taken[k] {
			return true, nil
		}
		// Cut first, at a place in the text as recorded; then made
		// valid, which can only replace bytes within the excerpt.
		text, clipped := ms[i].Text, false
		if at, ok := found[k]; ok {
			text, clipped = clipAround(text, at, excerpt)
		} else {
			text, clipped = clipUTF8(text, excerpt)
		}
		if text = strings.ToValidUTF8(text, "\uFFFD"); len(text) > excerpt {
			text, _ = clipUTF8(text, excerpt)
			clipped = true
		}
		s := LLMSource{Ref: fmt.Sprintf("%s#%d", thread, ms[i].Seq), Role: ms[i].Role, Text: text, Clipped: clipped}
		n, err := s.size()
		if err != nil || n > room {
			return false, err
		}
		room -= n
		taken[k] = true
		picks = append(picks, picked{k, s})
		return true, nil
	}
	for _, h := range hits {
		if room < minSource {
			break
		}
		known := slices.Contains(order, h.thread)
		if !known && len(order) == maxThreads {
			continue
		}
		// The message found, then what was said before and after it.
		// One that doesn't fit is passed over: a later one may.
		fit, err := take(h.thread, h.i)
		if err != nil {
			return nil, err
		}
		if !fit {
			continue
		}
		if !known {
			order = append(order, h.thread)
		}
		for _, i := range []int{h.i - 1, h.i + 1} {
			if _, err := take(h.thread, i); err != nil {
				return nil, err
			}
		}
	}
	// To read: thread by thread, each in its own order.
	sort.SliceStable(picks, func(a, b int) bool {
		x, y := picks[a], picks[b]
		if x.thread != y.thread {
			return slices.Index(order, x.thread) < slices.Index(order, y.thread)
		}
		return x.i < y.i
	})
	for _, p := range picks {
		req.Sources = append(req.Sources, p.src)
	}
	if err := req.seal(limit, false); err != nil {
		return nil, fmt.Errorf("%w with excerpts of %d", err, excerpt)
	}
	return req, nil
}

func pluralThreads(n int) string {
	if n == 1 {
		return "thread"
	}
	return "threads"
}
