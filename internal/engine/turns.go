package engine

import (
	"context"
	"errors"
	"slices"
)

// ThreadTurn is one turn of a thread: the message that opened it, the
// agent's replies, the background subagents' reports that name it, and
// the edits made in it, in whatever worktree. See docs/DESIGN.md,
// "Turns and their edits".
type ThreadTurn struct {
	Thread  string
	Opening Event
	Replies []Event
	Reports []Event
	// Hidden says a revert hid the turn.
	Hidden bool
	Edits  []TurnEdit
}

// ThreadItem is one entry of a conversation, in log order: a turn, or
// an event that belongs to none.
type ThreadItem struct {
	Turn  *ThreadTurn
	Event *Event
	// Unmatched marks an agent's message that nothing recorded ties to
	// a prompt.
	Unmatched bool
	// Hidden says a revert hid it.
	Hidden bool
}

// ThreadHistory is a thread's conversation with its edits.
type ThreadHistory struct {
	ID string
	// Thread is nil for a thread that is gone (deleted): edits may
	// still credit it.
	Thread *Thread
	Events []Event
	Items  []ThreadItem
	// Outside are the edits credited to the thread outside any turn,
	// and Orphans those naming an event its log doesn't have (all of
	// them, for a thread that is gone).
	Outside []TurnEdit
	Orphans []TurnEdit
	turns   map[int64]*ThreadTurn
	hidden  map[int64]bool
}

// HiddenEvent says whether a revert hid event seq: a turn's replies and
// reports can be hidden while its opening isn't.
func (th *ThreadHistory) HiddenEvent(seq int64) bool { return th.hidden[seq] }

// Turn returns the turn the event seq opened.
func (th *ThreadHistory) Turn(seq int64) (*ThreadTurn, bool) {
	t, ok := th.turns[seq]
	return t, ok
}

// OrphanTurn returns the edits that name event seq of a thread whose
// log doesn't have it.
func (th *ThreadHistory) OrphanTurn(seq int64) []TurnEdit {
	var out []TurnEdit
	for _, te := range th.Orphans {
		if te.Event == seq {
			out = append(out, te)
		}
	}
	return out
}

// agentSystem says whether ev is a system message an agent's
// integration recorded (a notification), not one of Pairtree's own.
func agentSystem(ev *Event) bool {
	return ev.Kind == EventMessage && ev.Role == RoleSystem && ev.Author != "" && ev.Author != "pair-tree"
}

// ThreadHistory reads a thread's events and groups them into turns,
// with the edits the view credits to each. It takes no lock and writes
// nothing.
func (v *HistoryView) ThreadHistory(id string) (*ThreadHistory, error) {
	return v.ThreadHistoryContext(context.Background(), id)
}

// ThreadHistoryContext is ThreadHistory for a caller with a deadline:
// reading the events stops with the context's error between batches.
func (v *HistoryView) ThreadHistoryContext(ctx context.Context, id string) (*ThreadHistory, error) {
	if err := CheckThreadID(id); err != nil {
		return nil, err
	}
	th := &ThreadHistory{ID: id, turns: map[int64]*ThreadTurn{}, hidden: map[int64]bool{}}
	t, err := v.e.Thread(id)
	switch {
	case err == nil:
		th.Thread = t
		if th.Events, err = v.e.EventsContext(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	case !errors.Is(err, ErrNotFound):
		return nil, err
	}
	evs := th.Events
	edits := v.threadEdits(id, evs)
	bySeq := make(map[int64]int, len(evs))
	for i := range evs {
		bySeq[evs[i].Seq] = i
	}
	// A message says whether it opened a turn (Event.OpensTurn). One
	// that says nothing was recorded before that field (or by an older
	// version, or copied by one), wherever it is in the log: such a
	// system message opens a turn only on evidence: its own prompt ID,
	// or an edit or a subagent's report naming it.
	opens := map[int64]bool{}
	mark := func(seq int64) {
		if i, ok := bySeq[seq]; ok && evs[i].Kind == EventMessage && evs[i].Role == RoleSystem && evs[i].OpensTurn == nil {
			opens[seq] = true
		}
	}
	for i := range evs {
		ev := &evs[i]
		if ev.Kind != EventMessage {
			continue
		}
		if ev.Opens() || ev.OpensTurn == nil && ev.Role == RoleSystem && ev.PromptID != "" {
			opens[ev.Seq] = true
		}
		if ev.Role == RoleAgent && ev.Subagent != "" && ev.Turn > 0 {
			mark(ev.Turn)
		}
	}
	for _, te := range edits {
		if te.Event > 0 {
			mark(te.Event)
		}
	}
	visible := map[int64]bool{}
	for _, ev := range Visible(evs) {
		visible[ev.Seq] = true
	}
	// First the turns, so a report can name one that opens later in
	// the walk (it can't, but nothing here depends on that).
	for i := range evs {
		ev := &evs[i]
		if ev.Kind == EventMessage && (ev.Role == RoleUser || opens[ev.Seq]) {
			th.turns[ev.Seq] = &ThreadTurn{Thread: id, Opening: *ev, Hidden: !visible[ev.Seq]}
		}
		if !visible[ev.Seq] {
			th.hidden[ev.Seq] = true
		}
	}
	var cur *ThreadTurn
	for i := range evs {
		ev := &evs[i]
		hidden := !visible[ev.Seq]
		if t, ok := th.turns[ev.Seq]; ok {
			cur = t
			th.Items = append(th.Items, ThreadItem{Turn: t, Hidden: hidden})
			continue
		}
		switch {
		case ev.Kind == EventMessage && ev.Role == RoleAgent && ev.Subagent != "":
			if t, ok := th.turns[ev.Turn]; ok && ev.Turn > 0 {
				t.Reports = append(t.Reports, *ev)
				continue
			}
			th.Items = append(th.Items, ThreadItem{Event: ev, Unmatched: true, Hidden: hidden})
			continue
		case ev.Kind == EventMessage && ev.Role == RoleAgent:
			if cur != nil {
				cur.Replies = append(cur.Replies, *ev)
				continue
			}
			th.Items = append(th.Items, ThreadItem{Event: ev, Unmatched: true, Hidden: hidden})
			continue
		case ev.Kind == EventRevert:
			// A reply after it can't be matched to a prompt.
			cur = nil
		case agentSystem(ev) && ev.OpensTurn == nil:
			// It doesn't say whether it opened a turn, and nothing
			// shows it did: it may have, so a reply after it can't be
			// matched to a prompt either. One that says it opened none
			// ends nothing: a reply after it answers the turn before.
			cur = nil
		}
		th.Items = append(th.Items, ThreadItem{Event: ev, Hidden: hidden})
	}
	for _, te := range edits {
		switch t, ok := th.turns[te.Event]; {
		case te.Event == 0 && th.Thread != nil:
			th.Outside = append(th.Outside, te)
		case ok:
			t.Edits = append(t.Edits, te)
		default:
			th.Orphans = append(th.Orphans, te)
		}
	}
	slices.SortStableFunc(th.Outside, func(a, b TurnEdit) int { return a.Edit.Time.Compare(b.Edit.Time) })
	return th, nil
}
