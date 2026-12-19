package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fantashley/pair-tree/internal/gitx"
	"github.com/fantashley/pair-tree/internal/store"
)

// Review threads (docs/DESIGN.md, "Review threads"). A review thread is
// an ordinary fork of the thread it reviews, with one worktree: the
// reviewed files, where suggested changes are recorded as anyone's
// edits are. What makes it a review are its records: notes (note.go)
// whose reference is a line this file writes and reads.
//
//   - start: the fork's first event of its own. It names the review
//     thread, the thread and event reviewed, the state reviewed (the
//     base) and the review's worktree (the candidate).
//   - guide: a change guide, in its writer's words. The latest is the
//     review's guide.
//   - approve, request-changes: a verdict, with the base and the state
//     of the candidate it was given on.
//
// A record's reference is in the first line of its message's text, as
// every note's is, and that line is what is read: a copy an older
// version wrote without a note's fields is read the same. Each record
// names its review thread, so a copy in another thread (a fork of the
// review) is history there and no record of that thread.

// reviewRefPrefix starts the reference of a review's record; with the
// version, reviewRefV1.
const (
	reviewRefPrefix = "pair-tree-review/"
	reviewRefV1     = reviewRefPrefix + "1"
)

// The kinds of a review's records, and the labels of their notes.
const (
	ReviewStart          = "start"
	ReviewGuide          = "guide"
	ReviewApprove        = "approve"
	ReviewRequestChanges = "request-changes"

	reviewLabel  = "review"
	guideLabel   = "guide"
	verdictLabel = "verdict"
)

// ErrNotReview is returned for a thread that isn't a review thread.
var ErrNotReview = errors.New("is not a review thread")

// ReviewRecord is a review's record, as its event's text says it.
type ReviewRecord struct {
	// Kind is ReviewStart, ReviewGuide, ReviewApprove or
	// ReviewRequestChanges.
	Kind string `json:"kind"`
	// Review is the review thread the record was written in.
	Review string `json:"review"`
	// Of is the thread and event reviewed (a start).
	Of *ThreadParent `json:"of,omitempty"`
	// Base is the state reviewed: a worktree of the reviewed thread at
	// a sequence (a start, a verdict).
	Base *StateRef `json:"base,omitempty"`
	// Candidate is the review's worktree (a start: at its start, 0),
	// and for a verdict the state of it the verdict was given on.
	Candidate *StateRef `json:"candidate,omitempty"`
}

// ref is the record's reference: one line.
func (r *ReviewRecord) ref() string {
	parts := []string{reviewRefV1, r.Kind, "review=" + r.Review}
	if r.Of != nil {
		parts = append(parts, fmt.Sprintf("of=%s#%d", r.Of.Thread, r.Of.Event))
	}
	if r.Base != nil {
		parts = append(parts, fmt.Sprintf("base=%s@%d", r.Base.Worktree, r.Base.Seq))
	}
	if r.Candidate != nil {
		parts = append(parts, fmt.Sprintf("candidate=%s@%d", r.Candidate.Worktree, r.Candidate.Seq))
	}
	return strings.Join(parts, " ")
}

// label is the label of the record's note.
func (r *ReviewRecord) label() string {
	switch r.Kind {
	case ReviewStart:
		return reviewLabel
	case ReviewGuide:
		return guideLabel
	}
	return verdictLabel
}

// IsVerdict reports whether the record is a verdict.
func (r *ReviewRecord) IsVerdict() bool {
	return r.Kind == ReviewApprove || r.Kind == ReviewRequestChanges
}

// ReviewRecordOf returns the review record the event is, or nil: a
// system message whose text starts with a record's line. It reads the
// text, not the note's fields (see the top of this file), and says
// nothing about whether the record is the containing thread's: Review
// does.
func ReviewRecordOf(ev *Event) *ReviewRecord {
	if ev.Kind != EventMessage || ev.Role != RoleSystem {
		return nil
	}
	line, _, _ := strings.Cut(ev.Text, "\n")
	line, ok := strings.CutSuffix(line, noteSays)
	if !ok {
		return nil
	}
	for _, label := range []string{reviewLabel, guideLabel, verdictLabel} {
		ref, ok := strings.CutPrefix(line, "["+label+"] ")
		if !ok {
			continue
		}
		if r := parseReviewRef(ref); r != nil && r.label() == label {
			return r
		}
	}
	return nil
}

// parseReviewRef reads a record's reference, or returns nil: another
// version's, one that lacks what its kind has or has more, or one not
// spelled as ref spells it. Only the exact line this version writes is
// a record, so nothing a label or a reference of another note holds
// reads as one.
func parseReviewRef(ref string) *ReviewRecord {
	f := strings.Fields(ref)
	if len(f) < 3 || f[0] != reviewRefV1 {
		return nil
	}
	r := &ReviewRecord{Kind: f[1]}
	state := func(v, sep string) *StateRef {
		id, n, ok := strings.Cut(v, sep)
		seq, err := strconv.ParseInt(n, 10, 64)
		if !ok || err != nil || seq < 0 || !store.HasPrefix(id, store.PrefixWorktree) {
			return nil
		}
		return &StateRef{Worktree: id, Seq: seq}
	}
	for _, kv := range f[2:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return nil
		}
		switch k {
		case "review":
			if CheckThreadID(v) != nil {
				return nil
			}
			r.Review = v
		case "of":
			id, n, ok := strings.Cut(v, "#")
			ev, err := strconv.ParseInt(n, 10, 64)
			if !ok || err != nil || ev < 0 || CheckThreadID(id) != nil {
				return nil
			}
			r.Of = &ThreadParent{Thread: id, Event: ev}
		case "base":
			if r.Base = state(v, "@"); r.Base == nil {
				return nil
			}
		case "candidate":
			if r.Candidate = state(v, "@"); r.Candidate == nil {
				return nil
			}
		default:
			return nil
		}
	}
	if r.Review == "" {
		return nil
	}
	switch r.Kind {
	case ReviewStart:
		if r.Of == nil || r.Base == nil || r.Candidate == nil {
			return nil
		}
	case ReviewGuide:
		if r.Of != nil || r.Base != nil || r.Candidate != nil {
			return nil
		}
	case ReviewApprove, ReviewRequestChanges:
		if r.Of != nil || r.Base == nil || r.Candidate == nil {
			return nil
		}
	default:
		return nil
	}
	if r.ref() != ref {
		return nil
	}
	return r
}

// event returns the record's note, by author, saying text.
func (r *ReviewRecord) event(author, text string, heads Heads) (*Event, error) {
	label, ref := r.label(), r.ref()
	ev := &Event{Kind: EventMessage, Role: RoleSystem, Author: author, Text: noteText(label, ref, text),
		OpensTurn: OpensTurn(false), Label: label, Ref: ref, Heads: heads, record: true}
	if err := checkNote(ev); err != nil {
		return nil, err
	}
	return ev, nil
}

// reviewAuthor is the author of a review's record: the one given, else
// Git's user.name, else $USER.
func reviewAuthor(ctx context.Context, author string) (string, error) {
	if author = strings.TrimSpace(author); author != "" {
		return author, nil
	}
	if author = defaultUserName(ctx); author == "" {
		return "", errors.New("a review's record has an author: name one (--author), since Git's user.name and $USER are not set")
	}
	return author, nil
}

// reviewFork is what makes a fork a review thread (ForkOptions.review).
type reviewFork struct {
	author   string
	guide    string
	hasGuide bool
}

// events returns the review's first events of its own: the start, and
// the guide if it was given one.
func (rv *reviewFork) events(t *Thread, fw ForkedWorktree) ([]*Event, error) {
	heads := Heads{fw.Worktree: 0}
	start := &ReviewRecord{Kind: ReviewStart, Review: t.ID, Of: t.Parent, Base: &fw.From,
		Candidate: &StateRef{Worktree: fw.Worktree}}
	ev, err := start.event(rv.author, "", heads)
	if err != nil {
		return nil, err
	}
	evs := []*Event{ev}
	if rv.hasGuide {
		g, err := (&ReviewRecord{Kind: ReviewGuide, Review: t.ID}).event(rv.author, rv.guide, heads)
		if err != nil {
			return nil, err
		}
		evs = append(evs, g)
	}
	return evs, nil
}

// ReviewOptions say what StartReview makes.
type ReviewOptions struct {
	// At is the event of the thread to review at; nil means now, after
	// a sync of its checkouts.
	At *int64
	// Name is the review thread's title; "" means the reviewed
	// thread's, marked as a review.
	Name string
	// Author names who starts the review, and writes the guide; ""
	// means Git's user.name, else $USER.
	Author string
	// Guide is the change guide, if HasGuide.
	Guide    string
	HasGuide bool
}

// StartReview starts a review of the thread at opts.At, or now: a fork
// (ForkThread) that is a review thread. The thread must own exactly one
// worktree at that point; the review's worktree starts from its state
// there, which is the state reviewed. Reviewing now syncs the thread's
// checkouts first and refuses if one of those syncs fails, so the
// state reviewed never silently misses edits on disk.
//
// The review thread's first event of its own is its start record, and
// the guide follows if one is given; they are appended with the copied
// events, so a review exists whole or not at all.
func (e *Engine) StartReview(ctx context.Context, thread string, opts ReviewOptions) (*Forked, error) {
	author, err := reviewAuthor(ctx, opts.Author)
	if err != nil {
		return nil, err
	}
	rv := &reviewFork{author: author, guide: opts.Guide, hasGuide: opts.HasGuide}
	if opts.HasGuide && strings.TrimSpace(opts.Guide) == "" {
		return nil, errors.New("a change guide says something: it is empty")
	}
	// The records are checked before anything is made, with IDs of the
	// kind the fork will make.
	trial := &Thread{ID: store.NewID(store.PrefixThread), Parent: &ThreadParent{Thread: thread}}
	if _, err := rv.events(trial, ForkedWorktree{From: StateRef{Worktree: store.NewID(store.PrefixWorktree)},
		Worktree: store.NewID(store.PrefixWorktree)}); err != nil {
		return nil, err
	}
	return e.ForkThread(ctx, thread, ForkOptions{Name: opts.Name, At: opts.At, Author: opts.Author, review: rv})
}

// ReviewNote is a guide or a verdict of a review: who wrote it, when,
// and what it says.
type ReviewNote struct {
	Event  int64     `json:"event"`
	Author string    `json:"author"`
	Time   time.Time `json:"time"`
	Text   string    `json:"text,omitempty"`
	// Decision, Base and Candidate are a verdict's: ReviewApprove or
	// ReviewRequestChanges, the state reviewed and the state of the
	// review's worktree it was given on.
	Decision  string    `json:"decision,omitempty"`
	Base      *StateRef `json:"base,omitempty"`
	Candidate *StateRef `json:"candidate,omitempty"`
}

// Review is a review thread, read from its records.
type Review struct {
	Thread string `json:"thread"`
	// Of is the thread and event reviewed.
	Of ThreadParent `json:"of"`
	// Base is the state reviewed, and Candidate the review's worktree.
	Base      StateRef `json:"base"`
	Candidate string   `json:"candidate"`
	// Start is the start record's event.
	Start int64 `json:"start"`
	// Guide is the latest guide, if there is one.
	Guide *ReviewNote `json:"guide,omitempty"`
	// Verdicts are the verdicts, oldest first: the last one stands.
	Verdicts []ReviewNote `json:"verdicts"`
	// Head is the candidate's latest record, and BaseHead the reviewed
	// worktree's: more than Base.Seq when it changed since the review
	// started. Each is -1 when its worktree is gone.
	Head     int64 `json:"head"`
	BaseHead int64 `json:"base_head"`
}

// Review reads the review the thread is. It returns ErrNotReview for a
// thread that isn't one: one without a start record of its own (a copy
// of another review's doesn't count), or whose start record doesn't
// agree with where the thread and its worktree were forked from.
func (e *Engine) Review(thread string) (*Review, error) {
	t, err := e.Thread(thread)
	if err != nil {
		return nil, err
	}
	notReview := func(why string) error {
		return fmt.Errorf("thread %s %w: %s", thread, ErrNotReview, why)
	}
	if t.Parent == nil {
		return nil, notReview("it is no fork")
	}
	events, err := e.Events(thread)
	if err != nil {
		return nil, err
	}
	var rv *Review
	visible := Visible(events)
	for i := range visible {
		ev := &visible[i]
		r := ReviewRecordOf(ev)
		if r == nil || r.Review != thread {
			continue
		}
		note := ReviewNote{Event: ev.Seq, Author: ev.Author, Time: ev.Time, Text: ReviewBody(ev)}
		switch {
		case r.Kind == ReviewStart && rv == nil:
			if *r.Of != *t.Parent {
				return nil, notReview(fmt.Sprintf("its start record names %s#%d, and it was forked from %s#%d",
					r.Of.Thread, r.Of.Event, t.Parent.Thread, t.Parent.Event))
			}
			rv = &Review{Thread: thread, Of: *r.Of, Base: *r.Base, Candidate: r.Candidate.Worktree, Start: ev.Seq,
				Verdicts: []ReviewNote{}, Head: -1, BaseHead: -1}
		case rv == nil:
			// Before the start: no record of this review.
		case r.Kind == ReviewGuide:
			rv.Guide = &note
		case r.IsVerdict() && *r.Base == rv.Base && r.Candidate.Worktree == rv.Candidate:
			note.Decision, note.Base, note.Candidate = r.Kind, r.Base, r.Candidate
			rv.Verdicts = append(rv.Verdicts, note)
		}
	}
	if rv == nil {
		return nil, notReview("it has no start record (pair-tree thread review start makes a review)")
	}
	// The candidate is the fork of the base that the review made.
	switch w, err := e.Worktree(rv.Candidate); {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return nil, err
	case w.ForkOrigin == nil || *w.ForkOrigin != rv.Base:
		return nil, notReview(fmt.Sprintf("its worktree %s wasn't forked from %s@%d", rv.Candidate, rv.Base.Worktree, rv.Base.Seq))
	default:
		head, err := e.PeekHead(w.ID)
		if err != nil {
			return nil, err
		}
		rv.Head = head.Seq
	}
	switch head, err := e.PeekHead(rv.Base.Worktree); {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return nil, err
	default:
		rv.BaseHead = head.Seq
	}
	return rv, nil
}

// ReviewBody is what a review's record says: its note's body, read
// from the text as ReviewRecordOf reads the record.
func ReviewBody(ev *Event) string {
	_, rest, ok := strings.Cut(ev.Text, "\n")
	if !ok {
		return ""
	}
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, noteQuote)
	}
	return strings.Join(lines, "\n")
}

// reviewAppend appends a record to the review thread: under the
// thread's locks, with its pending owner events settled, it reads the
// review, asks record for the record's kind, pins and text, and
// appends it. What record checks therefore still holds when the record
// is written.
func (e *Engine) reviewAppend(ctx context.Context, review, author string,
	record func(held *store.Locks, rv *Review) (*ReviewRecord, string, error)) (*Review, *Event, error) {
	if _, err := e.Thread(review); err != nil {
		return nil, nil, err
	}
	var rv *Review
	var ev *Event
	err := e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		keys, err := e.ThreadLocks(review)
		if err != nil {
			return nil, err
		}
		more, err := e.OwnerEventLocks(review)
		return store.SortLockKeys(append(keys, more...)), err
	}, func(held *store.Locks) error {
		if err := e.CheckThreadSettled(review); err != nil {
			return err
		}
		// A handover or a detach that committed is the thread's state.
		if err := e.FinishOwnerEventsHeld(held, review); err != nil {
			return err
		}
		var err error
		if rv, err = e.Review(review); err != nil {
			return err
		}
		rec, text, err := record(held, rv)
		if err != nil {
			return err
		}
		label, ref := rec.label(), rec.ref()
		msg := MessageOptions{Role: RoleSystem, Author: author, Text: noteText(label, ref, text), OpensTurn: OpensTurn(false),
			Label: label, Ref: ref, record: true}
		res, err := e.AppendMessageHeld(ctx, held, review, msg)
		if err != nil {
			return err
		}
		ev = &res.Event
		return nil
	})
	return rv, ev, err
}

// AddReviewGuide records a change guide in the review thread: the
// review's guide from then on. What it says is its writer's; Pairtree
// checks it as it checks any note's text.
func (e *Engine) AddReviewGuide(ctx context.Context, review, text, author string) (*Event, error) {
	author, err := reviewAuthor(ctx, author)
	if err != nil {
		return nil, err
	}
	_, ev, err := e.reviewAppend(ctx, review, author, func(*store.Locks, *Review) (*ReviewRecord, string, error) {
		if strings.TrimSpace(text) == "" {
			return nil, "", errors.New("a change guide says something: it is empty")
		}
		return &ReviewRecord{Kind: ReviewGuide, Review: review}, text, nil
	})
	return ev, err
}

// VerdictOptions describe a verdict.
type VerdictOptions struct {
	// Decision is ReviewApprove or ReviewRequestChanges.
	Decision string
	// At is the state of the review's worktree the verdict is given
	// on: the sequence its writer looked at. Nil means its recorded
	// head, which is refused while a checkout of it holds changes no
	// sync has recorded.
	At *int64
	// Text is the verdict's reasons; it may be empty.
	Text string
	// Author names who gives the verdict; "" means Git's user.name,
	// else $USER.
	Author string
	// NoNote leaves the reviewed thread without its note.
	NoNote bool
}

// VerdictAdded is what AddVerdict did.
type VerdictAdded struct {
	Review string `json:"review"`
	Event  Event  `json:"event"`
	// Base and Candidate are the states the verdict pins.
	Base      StateRef `json:"base"`
	Candidate StateRef `json:"candidate"`
	// Of is the reviewed thread, and Note its note of the verdict:
	// nil with NoNote, and when adding it failed, which NoteError says.
	// NoteRef and NoteText are that note's reference and text, to add
	// it later (pair-tree thread note).
	Of        string `json:"of"`
	Note      *Event `json:"note,omitempty"`
	NoteError string `json:"note_error,omitempty"`
	NoteRef   string `json:"note_ref"`
	NoteText  string `json:"note_text"`
}

// maxVerdictLine is the most characters of a verdict's reasons its
// note in the reviewed thread quotes.
const maxVerdictLine = 200

// AddVerdict records a verdict in the review thread: a decision, its
// reasons, and the two states it is about, the state reviewed and the
// state of the review's worktree (the suggested changes) at opts.At.
// The review, its worktree's owner and head, and (without opts.At)
// its checkouts are read under the locks the verdict is appended
// under, so the state pinned is the one that was checked.
//
// The verdict is recorded first, and that alone decides whether
// AddVerdict succeeds. The reviewed thread then gets a note that points
// at it (label "review", reference REVIEW#EVENT): if that fails, or is
// cancelled, the result says why and carries the note to add later.
func (e *Engine) AddVerdict(ctx context.Context, review string, opts VerdictOptions) (*VerdictAdded, error) {
	if opts.Decision != ReviewApprove && opts.Decision != ReviewRequestChanges {
		return nil, fmt.Errorf("a verdict is %s or %s, not %q", ReviewApprove, ReviewRequestChanges, opts.Decision)
	}
	author, err := reviewAuthor(ctx, opts.Author)
	if err != nil {
		return nil, err
	}
	var pin StateRef
	rv, ev, err := e.reviewAppend(ctx, review, author, func(held *store.Locks, rv *Review) (*ReviewRecord, string, error) {
		w, err := e.Worktree(rv.Candidate)
		if errors.Is(err, ErrNotFound) {
			return nil, "", fmt.Errorf("review %s: its worktree %s is gone", review, rv.Candidate)
		}
		if err != nil {
			return nil, "", err
		}
		if w.Owner != review {
			return nil, "", fmt.Errorf("review %s no longer owns its worktree %s: a verdict pins a state of it", review, w.ID)
		}
		if err := e.checkHeld(held, "giving a verdict on "+w.ID, []store.LockKey{store.WorktreeLock(w.ID)}); err != nil {
			return nil, "", err
		}
		head, err := e.PeekHead(w.ID)
		if err != nil {
			return nil, "", err
		}
		pin = StateRef{Worktree: w.ID, Seq: head.Seq}
		if opts.At != nil {
			if pin.Seq = *opts.At; pin.Seq < 0 || pin.Seq > head.Seq {
				return nil, "", fmt.Errorf("worktree %s has no record %d (its records end at %d)", w.ID, pin.Seq, head.Seq)
			}
		} else {
			// The head is what was looked at only if every checkout
			// holds exactly it.
			for _, ref := range w.Checkouts {
				why, err := e.aheadOrBehind(ctx, ref.ID, w, head)
				if err != nil {
					why = fmt.Sprintf("can't be compared with what is recorded (%v)", err)
				}
				if why != "" {
					return nil, "", fmt.Errorf("the checkout of %s at %s %s: run pair-tree sync there to give the verdict on what it holds, or name the recorded state the verdict is on (--at SEQ; the recorded head is %d)",
						w.ID, ref.Path, why, head.Seq)
				}
			}
		}
		return &ReviewRecord{Kind: opts.Decision, Review: review, Base: &rv.Base, Candidate: &pin}, opts.Text, nil
	})
	if err != nil {
		return nil, err
	}
	res := &VerdictAdded{Review: review, Event: *ev, Base: rv.Base, Candidate: pin, Of: rv.Of.Thread,
		NoteRef: fmt.Sprintf("%s#%d", review, ev.Seq), NoteText: opts.Decision}
	for line := range strings.SplitSeq(opts.Text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if r := []rune(line); len(r) > maxVerdictLine {
				line = string(r[:maxVerdictLine]) + "…"
			}
			res.NoteText += ": " + line
			break
		}
	}
	if opts.NoNote {
		return res, nil
	}
	if err := e.atStep("review-note"); err != nil {
		return res, err
	}
	// The verdict is recorded: whatever happens to the note, cancelling
	// included, the result says so and the verdict's event with it.
	note, err := e.AddNote(ctx, rv.Of.Thread, NoteOptions{Label: reviewLabel, Ref: res.NoteRef, Text: res.NoteText, Author: author})
	if err != nil {
		res.NoteError = err.Error()
		return res, nil
	}
	res.Note = note
	return res, nil
}

// aheadOrBehind says how the checkout differs from the head of its
// worktree w, or "" if it holds exactly that: changes the next sync
// would record, changes to conflicted files that no sync records,
// records it hasn't been given yet, a submodule that isn't where the
// worktree puts it, or a sync that was interrupted. The caller holds
// the worktree's and the checkout's locks.
func (e *Engine) aheadOrBehind(ctx context.Context, checkout string, w *Worktree, head *State) (string, error) {
	co, err := e.Checkout(checkout)
	if err != nil {
		return "", err
	}
	if co.Pending != nil {
		return "has an interrupted sync", nil
	}
	repo, err := gitx.Open(ctx, co.Path)
	if err != nil {
		return "", err
	}
	st := &CheckoutStatus{}
	if err := e.localStatus(ctx, co, w, head, repo, st); err != nil {
		return "", err
	}
	switch {
	case len(st.Local) > 0 || len(st.Rescued) > 0:
		return "has changes no sync has recorded", nil
	case len(st.Unrecorded) > 0:
		return fmt.Sprintf("has changes to conflicted files, which no sync records until the conflict is resolved (%s)", strings.Join(st.Unrecorded, ", ")), nil
	case len(st.Remote) > 0:
		return "doesn't have the worktree's latest records yet", nil
	case len(st.Awaiting) > 0:
		return "has a submodule that isn't where the worktree puts it", nil
	}
	return "", nil
}

// VerdictApplied is what ApplyVerdict did.
type VerdictApplied struct {
	Review string `json:"review"`
	// Of is the reviewed thread, and Verdict the verdict applied.
	Of      string     `json:"of"`
	Verdict ReviewNote `json:"verdict"`
	// Merge is the merge of the verdict's pinned state into the
	// reviewed thread's worktree.
	Merge *WorktreeMerge `json:"merge"`
}

// ApplyVerdict merges the changes a verdict was given on into the
// reviewed thread's worktree: the review's worktree at the record the
// verdict pinned, not at its head, so what is merged is what the
// verdict's writer looked at, whatever was recorded there since. event
// is the verdict's event in the review thread; 0 means the review's
// last verdict, the one that stands.
//
// It is a worktree merge (MergeWorktrees) with a pinned source: the
// same merge base, policy, conflicts and blame, with the merged lines
// credited to whoever wrote them in the review's worktree. The
// review's checkouts aren't synced, and the reviewed thread's are, as
// any merge's destination's. Under the merge's locks and the review
// thread's it checks that the thread is a review whose lineage holds
// (Review), that the verdict is one of its own, and that the reviewed
// thread still owns the worktree reviewed.
// verdictDest is the worktree a review's verdicts are merged into,
// from what the review recorded, never from what the thread holds now:
// the worktree it pinned, unless a split of diverged history (remote
// pull --fork) moved the reviewed thread's line on without it. Such a
// split maps the reviewed event's worktrees to their forks, while a
// review whose pin can't be named in the fork keeps it exactly, now
// the remote line's. So only when the reviewed event no longer names
// the pinned worktree is the destination the worktree the event names
// that forks from the pinned one, through fork origins, after the
// pinned state (a split of a review's pin is always at a later state;
// a fork an unsplit review could have seen is at or before its pin).
// The owner check then requires the reviewed thread to hold it still.
func (e *Engine) verdictDest(rv *Review) (string, error) {
	evs, err := e.Events(rv.Of.Thread)
	if err != nil {
		return "", err
	}
	owned := OwnedAt(evs, rv.Of.Event)
	if _, ok := owned[rv.Base.Worktree]; ok {
		return rv.Base.Worktree, nil
	}
	var found []string
	for _, id := range slices.Sorted(maps.Keys(owned)) {
		if id != rv.Candidate && e.forksAfter(id, rv.Base) {
			found = append(found, id)
		}
	}
	switch len(found) {
	case 0:
		return rv.Base.Worktree, nil
	case 1:
		return found[0], nil
	}
	return "", fmt.Errorf("review %s: thread %s held %s at #%d, each forked from the state reviewed: merge one with pair-tree worktree merge %s --into WORKTREE",
		rv.Thread, rv.Of.Thread, strings.Join(found, ", "), rv.Of.Event, rv.Candidate)
}

// forksAfter reports whether worktree id forks, through its fork
// origins, from base's worktree at a state after base's.
func (e *Engine) forksAfter(id string, base StateRef) bool {
	seen := map[string]bool{}
	for cur := id; !seen[cur] && cur != base.Worktree; {
		seen[cur] = true
		w, err := e.Worktree(cur)
		if err != nil || w.ForkOrigin == nil {
			return false
		}
		if w.ForkOrigin.Worktree == base.Worktree {
			return w.ForkOrigin.Seq > base.Seq
		}
		cur = w.ForkOrigin.Worktree
	}
	return false
}

func (e *Engine) ApplyVerdict(ctx context.Context, review string, event int64, opts MergeOptions) (*VerdictApplied, error) {
	if opts.Author != "" && opts.Agent != "" {
		return nil, errors.New("a merge is attributed to a person (--author) or an agent (--agent), not both")
	}
	// Read once for the locks, and again under them.
	first, err := e.Review(review)
	if err != nil {
		return nil, err
	}
	src := first.Candidate
	dest, err := e.verdictDest(first)
	if err != nil {
		return nil, err
	}
	var res *VerdictApplied
	err = e.s.WithLocks(ctx, func() ([]store.LockKey, error) {
		for _, id := range []string{src, dest} {
			if _, err := e.Worktree(id); errors.Is(err, ErrNotFound) {
				return nil, fmt.Errorf("review %s: worktree %s is gone", review, id)
			} else if err != nil {
				return nil, err
			}
		}
		keys, err := e.mergeLocks(src, dest)
		if err != nil {
			return nil, err
		}
		return store.SortLockKeys(append(keys, store.ThreadLock(review))), nil
	}, func(held *store.Locks) error {
		rv, err := e.Review(review)
		if err != nil {
			return err
		}
		again, err := e.verdictDest(rv)
		if err != nil {
			return err
		}
		if rv.Candidate != src || again != dest {
			return fmt.Errorf("review %s changed while its verdict was being applied: try again", review)
		}
		var v *ReviewNote
		for i := range rv.Verdicts {
			if rv.Verdicts[i].Event == event || event == 0 {
				v = &rv.Verdicts[i]
			}
		}
		if v == nil && event == 0 {
			return fmt.Errorf("review %s has no verdict to apply", review)
		}
		if v == nil {
			return fmt.Errorf("event #%d of review %s is no verdict of it (pair-tree thread review show %s lists them)", event, review, review)
		}
		dw, err := e.Worktree(dest)
		if err != nil {
			return err
		}
		if dw.Owner != rv.Of.Thread || dw.Tombstone {
			return fmt.Errorf("thread %s, which review %s reviews, no longer owns worktree %s: the verdict's changes are for that thread's files (pair-tree worktree merge %s --into WORKTREE merges the review's worktree, at its head, anywhere)",
				rv.Of.Thread, review, dest, src)
		}
		res = &VerdictApplied{Review: review, Of: rv.Of.Thread, Verdict: *v}
		mo := opts
		mo.srcSeq = &v.Candidate.Seq
		res.Merge, err = e.mergeHeld(ctx, held, src, dest, mo)
		return err
	})
	if err != nil && (res == nil || res.Merge == nil) {
		return nil, err
	}
	return res, err
}
