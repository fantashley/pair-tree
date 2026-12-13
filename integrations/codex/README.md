# Pairtree for Codex

This plugin records every Codex CLI session in a Pairtree thread: your
prompts, Codex's replies, its subagents' reports, and every edit,
attributed to Codex (with its model) or to you. Its hooks call
`pair-tree hook codex`; see
[DESIGN.md, Codex integration](../../docs/DESIGN.md#codex-integration).
It was built and checked against Codex CLI 0.174.0.

## Install

1. Install the `pair-tree` binary. The hooks find it as `$PAIRTREE_BIN`,
   else on `PATH`, else in `$GOBIN`, `$GOPATH/bin` or `~/go/bin`
   (where `go install` puts it):

   ```sh
   go install ./cmd/pair-tree       # in a clone of the repository
   ```

2. Add this folder as a plugin marketplace and install the plugin from
   it. From a clone of the repository:

   ```sh
   codex plugin marketplace add ./integrations/codex
   codex plugin add pair-tree@pair-tree
   ```

   Both write to `$CODEX_HOME/config.toml` (`~/.codex/config.toml`):
   a `[marketplaces.pair-tree]` table and `[plugins."pair-tree@pair-tree"]
   enabled = true`. Codex copies the plugin into its cache
   (`$CODEX_HOME/plugins/cache/pair-tree/`), so after pulling a new
   version run `codex plugin add pair-tree@pair-tree` again.

   **With Nix**, the package (see the [README](../../README.md#install))
   installs this folder as `share/pair-tree/codex`, and its hooks run the
   package's own binary (unless `$PAIRTREE_BIN` names another), so step 1
   isn't needed. Add that folder as the marketplace instead, e.g.
   `codex plugin marketplace add ~/.nix-profile/share/pair-tree/codex`.

3. **Trust the hooks.** Codex runs a plugin's hooks only once you have
   reviewed them: start `codex`, and at "Hooks need review" choose
   "Trust all and continue", or open `/hooks` and trust the nine
   `pair-tree` hooks. Codex records the trust in `config.toml`
   (`[hooks.state."pair-tree@pair-tree:hooks/hooks.json:…"]`, by hash),
   and asks again whenever the plugin's hooks or script change.
   `codex exec --dangerously-bypass-hook-trust` runs them untrusted for
   one invocation.

4. Make sure Codex starts where Pairtree records:

   * in a **checkout** (`pair-tree worktree mount`), or a folder adopted
     as one (`pair-tree worktree mount WT DIR --existing-checkout`); or
   * in a project whose `.pairtree/settings.json` says
     `{"adopt": true}`: the first session there records a worktree from
     the working copy and adopts the folder as its checkout.

   Anywhere else the hooks do nothing. A new conversation that Codex runs
   in a "new Git worktree" (its own folder under `$CODEX_HOME/worktrees/`)
   is recorded only if that folder is set up too.

To remove it: `codex plugin remove pair-tree@pair-tree`, then
`codex plugin marketplace remove pair-tree`.

## What it does

| Hook | What Pairtree does |
|---|---|
| `SessionStart` | Binds the session to the checkout's owner thread (making one for a detached worktree), with a lease on the Codex process that runs it. A new session from the same process (`/new`, `/clear`, `/resume`) takes the lease over if the one before is idle (no turn open, no subagent or tool running); a session from another process, or while the one before is still working, isn't recorded, and says so, naming `pair-tree workspace add` for a folder of its own. A new conversation (a session Pairtree hasn't seen before) records nothing until its first prompt, which starts a thread of its own that takes the checkout over from the one before, unless that thread is still waiting for its first prompt; a resumed session continues its own thread (see the main README). |
| `UserPromptSubmit` | Syncs your edits, then records the prompt. |
| `PreToolUse` | Opens a tool window (syncing your edits first). Denies the tool if a revert of the thread revoked this session, or while the thread (or a checkout it writes in) is being reverted. An `apply_patch` of files in another adopted repository opens a guest window there too, so its edits are recorded in that repository's worktree, credited to this thread (see the main README, "Guest checkouts"). Shell commands are recorded in another repository only once the session joined it (`pair-tree session join DIR`). |
| `PostToolUse` | Records the tool's changes as Codex's, with its model, and closes its window. |
| `SubagentStart`, `SubagentStop` | Credits a subagent's edits to the turn whose spawn tool launched it (even if that turn has ended; to no turn when spawns from several turns are pending and Codex doesn't say which one it came from), and records its final report as an agent message. |
| `Stop` | Syncs your edits, then records Codex's reply. |
| `Interrupt` | Closes the turn. A shell command it was running keeps running, so its window stays open past the turn (`pair-tree status` says so) until the tool window limit: what changes meanwhile is recorded as `unknown`, since it can't be told from your edits or the next turn's, and the session keeps its lease until then (`pair-tree session release` frees it sooner). |
| `SessionEnd` | Releases the lease. |

While a tool runs, `pair-tree sync` and `pair-tree watch` don't record:
the hooks do, when it finishes. Some tools run no `PostToolUse`: an
`apply_patch` that doesn't apply, a tool you deny at an approval prompt,
and a shell command still running when you interrupt the turn (Esc),
which Codex leaves running. Their windows stay open until the turn ends,
the next prompt, or (for an interrupted command) the tool window limit:
meanwhile your own edits may be attributed to Codex, and what is found
then is recorded as `unknown`.

`pair-tree status` shows the session, its lease and any open tool
window; `pair-tree session list` lists sessions, and
`pair-tree session release SESSION` frees a thread a session holds.

Hooks never stop your session: when something fails, they warn on
stderr, record a failed sync in the thread as a system message, and exit
0. Codex shows a successful hook's stderr nowhere, so check
`pair-tree status` (step "Live check" below) after installing.

## Codex's processes and leases

Codex runs hooks outside its sandbox, as children of the process that
runs the session, so they can write `$PAIRTREE_HOME` wherever it is.
That process is `codex exec`'s, or the TUI's when it runs the session
itself, or else Codex's **app server**: by default the TUI starts a
shared app-server daemon (`$CODEX_HOME/packages/app-server-daemon/…`),
which runs every TUI's sessions and keeps running after the TUI exits.
So:

* The lease names the daemon, which outlives the session: quitting the
  TUI runs no `SessionEnd` until Codex unloads the session (when the
  conversation has been idle and open in no client for 30 minutes, or the
  daemon restarts). Until then the session holds the thread: another
  agent's session on it isn't recorded. `pair-tree session release
  SESSION` frees it at once; a new Codex session in the checkout takes it
  over by itself once the session is idle.
* Hooks get the daemon's environment, not the TUI's: `PAIRTREE_HOME`,
  `PAIRTREE_BIN` and `PAIRTREE_AGENT_PID` must be set where the daemon
  started (normally your login environment), not only in the shell that
  runs `codex`.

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
  treated as abandoned (default `10m`). Raise it if you let shell
  commands run longer.
* `shared_checkout`: `"warn"` (default) lets a session refused because
  another live session records the checkout's thread run unrecorded;
  `"deny"` blocks all of its tools, so it can't change files no one
  records. `pair-tree workspace add` gives it a folder of its own.
* `edit_notes`: `"on"` (default) tells Codex, the first time a session
  edits a file, who last wrote the lines the edit changes when another
  conversation did: the agent or person, the thread and turn, and the
  `pair-tree blame FILE -L A,B --why` command that shows what asked
  for them. Once per file and session; `"off"` turns it off.

`PAIRTREE_AGENT_PID` overrides the process the session's lease names,
should Pairtree fail to find Codex among the hook's parent processes;
without either, a lease lasts 12 hours after the last hook.

## Live check (Codex CLI 0.174.0)

In an adopted temporary repository, with a throwaway `PAIRTREE_HOME`:

```sh
export PAIRTREE_HOME=$(mktemp -d)
repo=$(mktemp -d) && cd "$repo" && git init -q
mkdir .pairtree && echo '{"adopt": true}' > .pairtree/settings.json
echo a > a.txt && git add . && git commit -qm one
codex exec --dangerously-bypass-hook-trust \
  "Use apply_patch to create notes.txt containing 'written by codex'. Then reply: notes written"
pair-tree thread list
pair-tree thread show THREAD   # the prompt, and "agent (codex, MODEL)": notes written
pair-tree blame notes.txt      # codex (MODEL)  THREAD#2 …
pair-tree session list         # the session, released
```

Then, to see a revoked session's tool denied: start `codex` in the
repository, ask it to create a file, revert its turn with `pair-tree
thread revert THREAD --to EVENT`, and ask for another edit: the tool is
denied with a message that the session was revoked.
