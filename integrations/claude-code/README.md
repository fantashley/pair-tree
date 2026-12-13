# Pairtree for Claude Code

This plugin records every Claude Code session in a Pairtree thread: your
prompts, Claude's replies, and every edit, attributed to Claude or to you.
Its hooks call `pair-tree hook claude-code`; see
[DESIGN.md, Claude Code integration](../../docs/DESIGN.md#claude-code-integration).

## Install

1. Install the `pair-tree` binary. The hooks find it as `$PAIRTREE_BIN`,
   else on `PATH`, else in `$GOBIN`, `$GOPATH/bin` or `~/go/bin`
   (where `go install` puts it):

   ```sh
   go install ./cmd/pair-tree       # in a clone of the repository
   ```

2. Add this folder as a plugin marketplace and install the plugin from it.
   From a clone of the repository:

   ```sh
   claude plugin marketplace add ./integrations/claude-code
   claude plugin install pair-tree@pair-tree
   ```

   Both write to your user settings (`--scope project` or `--scope local`
   puts them in the project's instead). A marketplace added from a folder
   is read in place, so pulling a new version of the repository updates
   the plugin; run `/reload-plugins` or start a new session to load it.
   To try it for one session without installing it, run
   `claude --plugin-dir ./integrations/claude-code`.

   **With Nix**, the package (see the [README](../../README.md#install))
   installs this folder as `share/pair-tree/claude-code`, and its hooks
   run the package's own binary (unless `$PAIRTREE_BIN` names another),
   so step 1 isn't needed. Add that folder as the marketplace instead: after
   `nix profile install github:fantashley/pair-tree`, that is
   `claude plugin marketplace add ~/.nix-profile/share/pair-tree/claude-code`
   (a path that follows profile upgrades); in a Nix configuration that
   writes Claude Code's settings, a directory marketplace whose path is
   `"${pair-tree.packages.${system}.default}/share/pair-tree/claude-code"`.

3. Make sure Claude Code starts where Pairtree records:

   * in a **checkout** (`pair-tree worktree mount`), or a folder adopted
     as one (`pair-tree worktree mount WT DIR --existing-checkout`); or
   * in a project whose `.pairtree/settings.json` says
     `{"adopt": true}`: the first session there records a worktree from
     the working copy and adopts the folder as its checkout.

   Anywhere else the hooks do nothing.

To remove it: `claude plugin uninstall pair-tree@pair-tree`, then
`claude plugin marketplace remove pair-tree`.

## What it does

| Hook | What Pairtree does |
|---|---|
| `SessionStart` | Binds the session to the checkout's owner thread (making one for a detached worktree), with a lease on the Claude Code process. A second live session on the same thread isn't recorded, and says so, naming `pair-tree workspace add` for a folder of its own (with `"shared_checkout": "deny"` in `.pairtree/settings.json`, its tools are denied instead). A new conversation (a session Pairtree hasn't seen before) records nothing until its first prompt, which starts a thread of its own that takes the checkout over from the one before, unless that thread is still waiting for its first prompt; a resumed session continues its own thread (see the main README). |
| `UserPromptSubmit` | Syncs your edits, then records the prompt. A background task's notification, or a background subagent's hand-back of its report, which Claude Code submits as a prompt, is recorded as a system message, not as yours, and marks that subagent finished. |
| `PreToolUse` | Opens a tool window (syncing your edits first). Denies the tool if a revert of the thread revoked this session, or while the thread (or a checkout it writes in) is being reverted. A `Write`, `Edit`, `MultiEdit` or `NotebookEdit` of a file in another adopted repository opens a guest window there too, so the edit is recorded in that repository's worktree, credited to this thread (see the main README, "Guest checkouts"). |
| `PostToolUse`, `PostToolUseFailure` | Records the tool's changes as Claude's and closes its window. |
| `PermissionDenied` | Closes the window of a tool that didn't run. |
| `Stop` | Syncs your edits, then records Claude's reply. |
| `SessionEnd` | Releases the lease. |

While a tool runs, `pair-tree sync` and `pair-tree watch` don't record:
the hooks do, when it finishes. A tool you cancel, or deny at a
permission prompt, runs no hook after it, so its window stays open
until the turn ends: meanwhile your own edits may be attributed to
Claude, and what the turn's end finds is recorded as `unknown`.

`pair-tree status` shows the session, its lease and any open tool
window; `pair-tree session list` lists sessions, and
`pair-tree session release SESSION` frees a thread a session holds.

Hooks never stop your session: when something fails, they warn on
stderr (shown in Claude Code's hook debug output), record a failed sync
in the thread as a system message, and exit 0.

## Settings

`.pairtree/settings.json` in the project (a file you commit):

```json
{
  "adopt": true,
  "tool_window_limit": "10m"
}
```

* `adopt`: adopt the project folder when a session starts in it.
* `tool_window_limit`: how long a tool may run before its window is
  treated as abandoned (default `10m`). Raise it if you let Bash commands
  run longer.
* `shared_checkout`: `"warn"` (default) lets a session refused because
  another live session records the checkout's thread run unrecorded;
  `"deny"` blocks all of its tools, so it can't change files no one
  records. `pair-tree workspace add` gives it a folder of its own.
* `edit_notes`: `"on"` (default) tells Claude, the first time a session
  edits a file, who last wrote the lines the edit changes when another
  conversation did: the agent or person, the thread and turn, and the
  `pair-tree blame FILE -L A,B --why` command that shows what asked
  for them. Once per file and session; `"off"` turns it off.

`PAIRTREE_AGENT_PID` overrides the process the session's lease names,
should Pairtree fail to find Claude Code among the hook's parent
processes; without either, a lease lasts 12 hours after the last hook.
