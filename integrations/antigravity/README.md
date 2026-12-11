# Pairtree for the Antigravity CLI

This plugin records every Antigravity CLI (`agy`) session in a Pairtree
thread: your prompts, Antigravity's replies, and every edit, attributed
to Antigravity (with its model) or to you. Its hooks call
`pair-tree hook antigravity`; see
[DESIGN.md, Antigravity integration](../../docs/DESIGN.md#antigravity-integration).
It was built and checked against Antigravity CLI 1.5.21.

## Install

1. Install the `pair-tree` binary. The hooks find it as `$PAIRTREE_BIN`,
   else on `PATH`, else in `$GOBIN`, `$GOPATH/bin` or `~/go/bin`
   (where `go install` puts it):

   ```sh
   go install ./cmd/pair-tree       # in a clone of the repository
   ```

2. Put this folder where Antigravity finds plugins for every project,
   `~/.gemini/config/plugins/pair-tree`: `agy plugin install
   ./integrations/antigravity` from a clone installs a copy. Antigravity
   reads `hooks.json` from the plugin's top folder and runs the hooks
   there, so the folder must keep `scripts/` beside it. After pulling a
   new version, install it again.

   A project can carry it too, as `.agents/plugins/pair-tree` (a copy:
   Antigravity doesn't follow a link, or a `plugins.json` entry, that
   leads out of the project).

   **With Nix**, the package (see the [README](../../README.md#install))
   installs this folder as `share/pair-tree/antigravity`, and its hooks
   run the package's own binary (unless `$PAIRTREE_BIN` names another),
   so step 1 isn't needed. Link that folder as
   `~/.gemini/config/plugins/pair-tree`; with Home Manager:

   ```nix
   home.file.".gemini/config/plugins/pair-tree".source =
     "${pair-tree.packages.${pkgs.system}.default}/share/pair-tree/antigravity";
   ```

   `agy plugin list` then shows `pair-tree`; `agy plugin disable
   pair-tree` turns it off.

3. Make sure `agy` starts where Pairtree records:

   * in a **checkout** (`pair-tree worktree mount`), or a folder adopted
     as one (`pair-tree worktree mount WT DIR --existing-checkout`); or
   * in a project whose `.pairtree/settings.json` says
     `{"adopt": true}`: the first session there records a worktree from
     the working copy and adopts the folder as its checkout.

   Anywhere else the hooks do nothing.

## What it does

| Hook | What Pairtree does |
|---|---|
| `SessionStart` | Runs with a conversation's first message. Binds the session to the checkout's owner thread (making one for a detached worktree), with a lease on the `agy` process. A new conversation from the same process (`/clear`) takes the lease over if the one before is idle; a conversation from another process, or while the one before is still working (a subagent's), isn't recorded, and says so (naming `pair-tree workspace add` for a folder of its own, except for a subagent's conversation). A new conversation (a session Pairtree hasn't seen before) records nothing until its first prompt, which starts a thread of its own that takes the checkout over from the one before, unless that thread is still waiting for its first prompt; a resumed session continues its own thread (see the main README). |
| `PreInvocation` | On the first model call after your message (Antigravity has no prompt hook: the transcript says whether a message is yours), syncs your edits, then records the prompt. |
| `PreToolUse` | Opens a tool window (syncing your edits first). Denies the tool if a revert of the thread revoked this session, or while the thread is being reverted; otherwise answers `allow`, which leaves Antigravity's own permission prompts as they are. A file tool (`write_file`, `write_to_file`, `replace_file_content`, `multi_replace_file_content`) writing in another adopted repository opens a guest window there too, so the edit is recorded in that repository's worktree, credited to this thread (see the main README, "Guest checkouts"). |
| `PostToolUse` | Records the tool's changes as Antigravity's, with its model, and closes its window. `invoke_subagent`'s window stays open while the subagent works (see below). |
| `Stop` | Syncs your edits, then records Antigravity's reply, read from the conversation's transcript. If a command or subagent still runs in the background, its window stays open past the turn, and closes at the next `Stop` once nothing runs. |

There is no session end: the lease ends when `agy` exits, and a
conversation you resume later (`agy --conversation ID`) takes it back
at its first hook.

**Subagents** (`invoke_subagent`) run as conversations of their own,
whose hooks don't say which conversation launched them, so Pairtree
doesn't record them as subagents: their reports aren't recorded, and
their sessions are told they aren't recorded. Their edits are
Antigravity's all the same, credited to the turn that launched them,
since the launching tool's window stays open while they work.

**Interrupts.** Pressing Esc, or declining a permission prompt, runs no
hook: the turn, and the window of a tool it was running, stay open
(`pair-tree status` shows them, and `watch` waits) until your next
prompt in that conversation, which records what changed meanwhile as
`unknown`, or until the tool window limit. A `/clear` right after an
interrupt isn't recorded: send the interrupted conversation one more
prompt first, or restart `agy`.

`pair-tree status` shows the session, its lease and any open tool
window; `pair-tree session list` lists sessions, and
`pair-tree session release SESSION` frees a thread a session holds.

Hooks never stop your session: when something fails, they warn on
stderr, record a failed sync in the thread as a system message, and
answer Antigravity as if nothing happened. Check `pair-tree status`
(step "Live check" below) after installing.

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
  treated as abandoned (default `10m`). Raise it if you let commands or
  subagents run longer.
* `shared_checkout`: `"warn"` (default) lets a session refused because
  another live session records the checkout's thread run unrecorded;
  `"deny"` blocks all of its tools, so it can't change files no one
  records. `pair-tree workspace add` gives it a folder of its own.

`PAIRTREE_AGENT_PID` overrides the process the session's lease names,
should Pairtree fail to find `agy` among the hook's parent processes;
without either, a lease lasts 12 hours after the last hook.

## Live check (Antigravity CLI 1.5.21)

In an adopted temporary repository, with a throwaway `PAIRTREE_HOME`.
This loads the plugin from the repository alone: `--settings` trusts the
folder for this run without saving anything.

```sh
export PAIRTREE_HOME=$(mktemp -d)
repo=$(mktemp -d) && cd "$repo" && git init -q
mkdir -p .pairtree .agents/plugins && echo '{"adopt": true}' > .pairtree/settings.json
cp -r PATH/TO/pair-tree/integrations/antigravity .agents/plugins/pair-tree
echo a > a.txt && git add . && git commit -qm one
agy -p "Create notes.txt containing the line 'from agy'. Then reply with just: notes written" \
  --mode accept-edits --settings "{\"trustedWorkspaces\": [\"$repo\"]}"
pair-tree thread list
pair-tree thread show THREAD   # the prompt, and "agent (antigravity, MODEL)": notes written
pair-tree blame notes.txt      # antigravity (MODEL)  THREAD#2 …
pair-tree session list         # the session, no longer live once agy has exited
```

Then, to see a revoked session's tool denied: start `agy --mode
accept-edits` in the repository, ask it to create a file, revert its
turn with `pair-tree thread revert THREAD --to EVENT`, and ask for
another edit in the same conversation: the tool is denied with a message
that the session was revoked. A new `agy` started there afterwards is
recorded again, and is told the thread's conversation as it stands.
