package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/hooks"
	"github.com/fantashley/pair-tree/internal/store"
)

func (a *app) hookCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Agent integration hooks",
		Long: `Entry points for agent integrations. They are run by the agent, not by
hand: see integrations/claude-code, integrations/codex, integrations/pi and
integrations/antigravity,
and docs/DESIGN.md, "Agent integrations", for the contract (hook event).`,
	}
	cc := &cobra.Command{
		Use:   "claude-code",
		Short: "Handle a Claude Code hook (reads the hook's JSON on stdin)",
		Long: `Handle one Claude Code hook: SessionStart, UserPromptSubmit, PreToolUse,
PostToolUse, PostToolUseFailure, Stop or SessionEnd, read as JSON from
stdin. It binds the session to the thread of the checkout it runs in,
records prompts and replies, and syncs around each tool call so that
changes are attributed to the agent or the person.

It always exits 0: problems are reported on stderr, and a failed sync is
also recorded in the thread. Only PreToolUse can stop the session, by
denying a tool to a session revoked by a revert, or while the thread is
being reverted.`,
		Args: cobra.NoArgs,
		// A hook must never fail the session, not even when PairDB can't
		// be opened.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			s, err := store.OpenDefault()
			if err != nil {
				a.diag("pair-tree: warning: %v", err)
				return nil
			}
			a.eng = newEngine(s)
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if a.eng == nil {
				return nil
			}
			hooks.Run(cmd.Context(), a.eng, cmd.InOrStdin(), a.stdout, a.stderr, hooks.Options{})
			return nil
		},
	}
	cx := &cobra.Command{
		Use:   "codex",
		Short: "Handle a Codex hook (reads the hook's JSON on stdin)",
		Long: `Handle one Codex CLI hook: SessionStart, UserPromptSubmit, PreToolUse,
PostToolUse, SubagentStart, SubagentStop, Stop, Interrupt or SessionEnd,
read as JSON from stdin. It binds the session to the thread of the
checkout it runs in, records prompts, replies and subagents' reports
(with the model), and syncs around each tool call so that changes are
attributed to Codex or the person.

It always exits 0: problems are reported on stderr, and a failed sync is
also recorded in the thread. Only PreToolUse can stop the session, by
denying a tool to a session revoked by a revert, or while the thread is
being reverted.`,
		Args:              cobra.NoArgs,
		PersistentPreRunE: cc.PersistentPreRunE,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Without PairDB it still answers what Codex expects.
			hooks.RunCodex(cmd.Context(), a.eng, cmd.InOrStdin(), a.stdout, a.stderr, hooks.Options{})
			return nil
		},
	}
	ag := &cobra.Command{
		Use:   "antigravity",
		Short: "Handle an Antigravity CLI hook (reads the hook's JSON on stdin)",
		Long: `Handle one Antigravity CLI (agy) hook: SessionStart, PreInvocation,
PreToolUse, PostToolUse or Stop, read as JSON from stdin. It binds the
conversation to the thread of the checkout it runs in, records prompts
and replies (with the model), and syncs around each tool call so that
changes are attributed to Antigravity or the person.

It always exits 0 and prints the JSON Antigravity expects ({"decision":
"allow"} for PreToolUse, {} at least for the others), even without
PairDB: problems are reported on stderr, and a failed sync is also
recorded in the thread. Only PreToolUse can stop the session, by denying
a tool to a session revoked by a revert, or while the thread is being
reverted.`,
		Args:              cobra.NoArgs,
		PersistentPreRunE: cc.PersistentPreRunE,
		RunE: func(cmd *cobra.Command, args []string) error {
			hooks.RunAntigravity(cmd.Context(), a.eng, cmd.InOrStdin(), a.stdout, a.stderr, hooks.Options{})
			return nil
		},
	}
	var schema bool
	ev := &cobra.Command{
		Use:   "event",
		Short: "Handle one agent integration contract event (JSON on stdin)",
		Long: `Handle one event of Pairtree's agent integration contract, read as JSON
from stdin, and print the result as JSON on stdout ({} when there is
nothing to say): {"deny": …} denies a tool.start's tool, "context" is
text for the agent's context, "warning" text for the person. Extensions
that run inside an agent, and third-party integrations, use it; see
docs/DESIGN.md, "Agent integrations".

It always exits 0: problems are reported on stderr. --schema prints the
JSON Schema of the event and the result instead.`,
		Args: cobra.NoArgs,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if schema {
				return nil
			}
			return cc.PersistentPreRunE(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if schema {
				_, err := io.WriteString(a.stdout, hooks.Schema)
				return err
			}
			hooks.RunEvent(cmd.Context(), a.eng, cmd.InOrStdin(), a.stdout, a.stderr, hooks.Options{})
			return nil
		},
	}
	ev.Flags().BoolVar(&schema, "schema", false, "print the JSON Schema of the event and the result")
	cmd.AddCommand(cc, cx, ag, ev)
	return cmd
}

func (a *app) sessionCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session",
		Short: "List agent sessions and release their leases",
		Long: `An agent session (a Claude Code session, say) is bound to a thread with a
lease on the agent's process. At most one live session records a thread.`,
	}
	var all, here bool
	list := &cobra.Command{
		Use:   "list [--all] [--here]",
		Short: "List sessions, their folders, threads and leases",
		Long: `List agent sessions, oldest first: by default the ones that hold a lease
(live or stale) and the ones that ended in the last day; --all lists
every session Pairtree knows. --here lists only the sessions in the
project of the checkout around the current folder.

FOLDER is the checkout the session is bound in, or the folder it started
in if it isn't bound; TITLE is the session's own conversation: its first
prompt's first line, "(new conversation)" while it waits for its first
prompt (which starts a thread of its own), else its thread's title.
SESSION is the shortest
prefix (8 characters at least) no other session's ID starts with:
session release takes it. STATE is its lease's:

  live      its process is running: it records the thread
  stale     its process is gone; the next hook, sync or status releases it
  released  it ended, or was released by hand
  revoked   its thread was reverted after it was bound; it never records again
  unbound   it isn't bound to a thread`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ss, err := a.eng.ListSessions()
			if err != nil {
				return err
			}
			ids := make([]string, len(ss))
			for i, s := range ss {
				ids[i] = s.ID
			}
			short := shortIDs(ids)
			project := ""
			if here {
				if project, err = a.eng.ProjectAt("."); err != nil {
					return err
				}
			}
			since := time.Now().Add(-recentSessions)
			ss = slices.DeleteFunc(ss, func(s engine.SessionStatus) bool {
				return here && s.Project != project || !all && s.Ended() && s.Updated.Before(since)
			})
			if a.json {
				if ss == nil {
					ss = []engine.SessionStatus{}
				}
				return a.printJSON(ss)
			}
			if len(ss) == 0 {
				return nil
			}
			tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "SESSION\tAGENT\tTHREAD\tSTATE\tPROCESS\tSTARTED\tFOLDER\tTITLE")
			for _, s := range ss {
				title := cut(s.Title, maxTitle)
				if title == "" && s.Thread != "" && s.Folder != "" {
					title = printable(untitled([]string{s.Folder}))
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", short[s.ID], s.Agent, orDash(s.Thread), s.State,
					orDash(leaseProcess(s.Lease)), s.Started.Local().Format("2006-01-02 15:04"),
					orDash(printable(homePath(s.Folder))), orDash(title))
			}
			return tw.Flush()
		},
	}
	list.Flags().BoolVar(&all, "all", false, "list every session, however long ago it ended")
	list.Flags().BoolVar(&here, "here", false, "list only the sessions in the current checkout's project")
	release := &cobra.Command{
		Use:   "release SESSION",
		Short: "Release a session's lease by hand",
		Long: `Release a session's lease, so another session can record its thread.
SESSION is its ID, or a prefix of it no other session's ID starts with
(as session list shows it).
The session's record stays (a revert can still revoke it), and its open
tool windows are abandoned: the next sync records what they changed as
unknown.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := a.eng.FindSession(args[0])
			if err != nil {
				return err
			}
			s, changed, err := a.eng.ReleaseSession(cmd.Context(), s.Agent, s.ID)
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(struct {
					Session  *engine.Session `json:"session"`
					Released bool            `json:"released"`
				}{s, changed})
			}
			if !changed {
				_, err = fmt.Fprintf(a.stdout, "session %s holds no lease\n", s.ID)
				return err
			}
			_, err = fmt.Fprintf(a.stdout, "released session %s's lease on %s\n", s.ID, s.Thread)
			return err
		},
	}
	cmd.AddCommand(list, release, a.joinCommand(false), a.joinCommand(true))
	return cmd
}

// joinCommand is session join, or with leave, session leave.
func (a *app) joinCommand(leave bool) *cobra.Command {
	var session string
	var adopt bool
	cmd := &cobra.Command{
		Use:   "join [DIR] [--adopt] [--session ID]",
		Short: "Record a session's shell commands in another checkout too",
		Long: `Join the checkout around DIR (default: the current folder) for an agent
session: from its next tool call, what the session's shell commands (and
other tools not scoped to files) change there is recorded in that
checkout's worktree, credited to the session's thread and turn, while the
worktree keeps its owner. File-writing tools need no join: they are
recorded in the checkout of the file they write. The join lasts as long
as the session's current lease.

The session is --session, else the live session whose agent runs this
command (an ancestor process). If several live sessions share that
process, give --session.

A folder that isn't a checkout exits 3, unless --adopt adopts it first
(as pair-tree adopt does).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := dirArg(args)
			if err != nil {
				return err
			}
			if adopt && !leave {
				res, err := a.eng.AdoptFolder(cmd.Context(), dir)
				if err != nil {
					return err
				}
				for _, w := range res.Warnings {
					a.diag("warning: %s", w)
				}
			}
			res, err := a.eng.JoinGuest(cmd.Context(), dir, engine.JoinOptions{Session: session, Leave: leave})
			if err != nil {
				return err
			}
			if a.json {
				return a.printJSON(res)
			}
			var msg string
			switch {
			case res.Own:
				msg = fmt.Sprintf("%s is a checkout of thread %s, session %s's own: its edits there are recorded anyway", res.Path, res.Thread, res.Session)
			case leave && res.Changed:
				msg = fmt.Sprintf("session %s left %s", res.Session, res.Path)
			case leave:
				msg = fmt.Sprintf("session %s hadn't joined %s", res.Session, res.Path)
			case res.Changed:
				msg = fmt.Sprintf("session %s joined %s (checkout %s): its tools are recorded there from its next call", res.Session, res.Path, res.Checkout)
			default:
				msg = fmt.Sprintf("session %s has joined %s already", res.Session, res.Path)
			}
			_, err = fmt.Fprintln(a.stdout, msg)
			return err
		},
	}
	if leave {
		cmd.Use = "leave [DIR] [--session ID]"
		cmd.Short = "Stop recording a session's shell commands in a checkout it joined"
		cmd.Long = `Leave the checkout around DIR (default: the current folder), which the
session joined with pair-tree session join, from its next tool call.`
	} else {
		cmd.Flags().BoolVar(&adopt, "adopt", false, "adopt DIR first if it isn't a checkout")
	}
	cmd.Flags().StringVar(&session, "session", "", "the session (default: the one running this command)")
	return cmd
}

// recentSessions is how long ago a session may have ended for session
// list to show it without --all.
const recentSessions = 24 * time.Hour

func leaseProcess(l *engine.Lease) string {
	switch {
	case l == nil:
		return ""
	case l.PID == 0:
		return "none found (last hook " + l.Seen.Local().Format("2006-01-02 15:04") + ")"
	}
	return fmt.Sprintf("pid %d", l.PID)
}

// writeThreadStatus writes the turn, tool windows and sessions of a
// status.
func writeThreadStatus(b *strings.Builder, st *engine.CheckoutStatus) {
	if t := st.Turn; t != nil {
		fmt.Fprintf(b, "turn open since %s (session %s, prompt #%d)\n", t.Started.Local().Format(time.DateTime), t.Session, t.Prompt)
	}
	if len(st.Windows) > 0 {
		fmt.Fprintf(b, "tool windows:\n")
		for _, w := range st.Windows {
			tool := w.Tool
			if tool == "" {
				tool = "tool"
			}
			state := "open: sync and watch wait for it"
			if w.Interrupted {
				state = "left running after its turn was interrupted: sync and watch wait for it until it ends or passes its limit, " +
					"and the hooks record what changes meanwhile as unknown"
			}
			if w.Background {
				state = "running in the background after its turn ended: sync and watch wait for it until it ends or passes its limit"
			}
			if w.Abandoned != "" {
				state = "abandoned (" + w.Abandoned + "): the next sync closes it, recording what changed as unknown"
			}
			who := w.Agent
			if w.Model != "" {
				who += " (" + w.Model + ")"
			}
			if !w.IsAgent() {
				who = "the person, through " + w.Agent
			}
			if w.ParentCall != "" {
				tool += " (inside " + w.ParentCall + ")"
			}
			fmt.Fprintf(b, "  %s %s, %s since %s, %s\n", tool, w.ToolUse, who, w.Opened.Local().Format(time.TimeOnly), state)
		}
	}
	// Stopped subagents are kept (so one resumed is credited to the turn
	// that launched it): only the last hour's stops are listed.
	var listed []string
	kept := 0
	for _, id := range slices.Sorted(maps.Keys(st.Subagents)) {
		if sa := st.Subagents[id]; sa.Running() || time.Since(*sa.Stopped) < time.Hour {
			listed = append(listed, id)
		} else {
			kept++
		}
	}
	if len(listed) > 0 {
		fmt.Fprintf(b, "subagents:\n")
	}
	for _, id := range listed {
		sa := st.Subagents[id]
		kind := "foreground"
		if sa.Background {
			kind = "background"
		}
		typ := ""
		if sa.Type != "" {
			typ = " " + sa.Type
		}
		state := "running since " + sa.Started.Local().Format(time.TimeOnly)
		if !sa.Running() {
			state = "stopped at " + sa.Stopped.Local().Format(time.TimeOnly)
		}
		credit := "its turn isn't known yet"
		if sa.Event > 0 {
			credit = fmt.Sprintf("its edits are credited to turn #%d", sa.Event)
		}
		fmt.Fprintf(b, "  %s%s (%s, session %s), %s: %s\n", id, typ, kind, sa.Session, state, credit)
	}
	if kept > 0 {
		fmt.Fprintf(b, "%s stopped over an hour ago kept, so a resumed one is credited to the turn that launched it\n",
			plural(kept, "1 subagent", fmt.Sprintf("%d subagents", kept)))
	}
	for _, s := range st.Sessions {
		fmt.Fprintf(b, "session %s (%s): lease %s", s.ID, s.Agent, s.State)
		if p := leaseProcess(s.Lease); p != "" && s.State == engine.LeaseLive {
			fmt.Fprintf(b, ", %s", p)
		}
		if s.Handover != "" && s.Unbound == "" && s.State == engine.LeaseLive {
			b.WriteString("; a new conversation: its first prompt starts a thread of its own, which takes this checkout over")
		}
		b.WriteString("\n")
	}
	live := false
	for _, s := range st.Sessions {
		live = live || s.State == engine.LeaseLive
	}
	for _, s := range st.Shared {
		fmt.Fprintf(b, "session %s (%s): not recorded, as session %s (%s) holds the thread\n", s.ID, s.Agent, s.Shared.With, s.Shared.Agent)
	}
	for _, s := range st.Returning {
		fmt.Fprintf(b, "session %s (%s): returning: its first prompt hands this checkout back to its thread %s\n", s.ID, s.Agent, s.Thread)
	}
	if live {
		fmt.Fprintf(b, "a second agent session here wouldn't be recorded: `pair-tree workspace add` makes it a recorded folder of its own\n")
	}
	for _, id := range st.Released {
		fmt.Fprintf(b, "released the stale lease of session %s\n", id)
	}
}

// isToolRunning reports whether err is a sync's refusal while a tool
// window is open.
func isToolRunning(err error) bool { return errors.Is(err, engine.ErrToolRunning) }

// writeGuestStatus writes the guest windows, suspects and dirty mark of
// a status's checkout.
func writeGuestStatus(b *strings.Builder, st *engine.CheckoutStatus) {
	if len(st.Guests) > 0 {
		fmt.Fprintf(b, "guest tool windows (other threads' sessions writing here):\n")
		for _, g := range st.Guests {
			tool := g.Call
			state := "open: sync and watch wait for it"
			if g.Interrupted {
				state = "left running after its turn was interrupted: syncs record what changes meanwhile as unknown"
			}
			if g.Abandoned != "" {
				state = "abandoned (" + g.Abandoned + "): the next sync closes it, recording what changed as unknown"
			}
			who := g.Agent
			if g.Model != "" {
				who += " (" + g.Model + ")"
			}
			if g.Actor == engine.ActorHuman {
				who = "the person, through " + g.Agent
			}
			fmt.Fprintf(b, "  %s, %s session %s of thread %s, since %s, %s\n", tool, who, g.Session, g.Thread, g.Opened.Local().Format(time.TimeOnly), state)
		}
	}
	for _, su := range st.Suspects {
		fmt.Fprintf(b, "a guest tool (%s, %s session %s of thread %s) may still be writing here since %s: syncs record what changes as unknown until it ends\n",
			su.Call, su.Agent, su.Session, su.Thread, su.Since.Local().Format(time.TimeOnly))
	}
	if st.Dirty {
		fmt.Fprintf(b, "changes here can't be credited to anyone: the next sync records them as unknown\n")
	}
}
