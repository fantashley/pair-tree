# Pairtree for pi

This extension records every [pi](https://pi.dev) session in a Pairtree
thread: your prompts (queued steering and follow-up messages too), pi's
replies, and every edit, attributed to pi (with its model) or to you. It
runs inside pi and sends each event to `pair-tree hook event`, the agent
integration contract; see
[DESIGN.md, Agent integrations](../../docs/DESIGN.md#agent-integrations).
It is built and checked against pi 1.8.0 (`@earendil-works/pi-coding-agent`,
pinned by the flake's `nixpkgs-pi` input), and was also checked against
1.7.0.

## Install

1. Install the `pair-tree` binary. The extension finds it as
   `$PAIRTREE_BIN`, else on `PATH`, else in `$GOBIN`, `$GOPATH/bin` or
   `~/go/bin` (where `go install` puts it):

   ```sh
   go install ./cmd/pair-tree       # in a clone of the repository
   ```

2. Install this folder as a pi package. From a clone of the repository:

   ```sh
   pi install ./integrations/pi
   ```

   pi loads it in place, without copying (it adds the folder to
   `packages` in `~/.pi/agent/settings.json`), so pulling a new version
   takes effect in new sessions or after `/reload`. `pi -e
   ./integrations/pi/index.ts` loads it for one session instead.

   **With Nix**, the package (see the [README](../../README.md#install))
   installs this folder as `share/pair-tree/pi`, and the extension runs the
   package's own binary (unless `$PAIRTREE_BIN` names another), so step 1
   isn't needed: `pi install ~/.nix-profile/share/pair-tree/pi`, or list
   that folder under `packages` in pi's `settings.json` yourself.

3. Make sure pi starts where Pairtree records:

   * in a **checkout** (`pair-tree worktree mount`), or a folder adopted
     as one (`pair-tree worktree mount WT DIR --existing-checkout`); or
   * in a project whose `.pairtree/settings.json` says
     `{"adopt": true}`: the first session there records a worktree from
     the working copy and adopts the folder as its checkout.

   Anywhere else the extension sends its events and Pairtree records
   nothing.

To remove it: `pi remove ./integrations/pi` (or the folder you
installed).

## What it does

| pi event | What Pairtree does |
|---|---|
| `session_start` | Binds the session to the checkout's owner thread (making one for a detached worktree), with a lease on pi's process. After a revert, the conversation as it stands goes to the model with the next run (`before_agent_start`); a revoked session is told so. A new conversation (a session Pairtree hasn't seen before) records nothing until its first prompt, which starts a thread of its own that takes the checkout over from the one before, unless that thread is still waiting for its first prompt; a resumed session continues its own thread (see the main README). |
| `message_end` of a user message | Syncs your edits, then records the message as a prompt and opens a turn for it. Every message pi hands the model counts once: a typed prompt, and steering and follow-up messages you queued while pi was working. A message queued after pi replied ends the turn before with that reply. |
| `tool_call` | Opens a tool window (syncing your edits first). Blocks the tool if a revert of the thread revoked this session, or while the thread is being reverted. A `write` or `edit` of a file in another adopted repository opens a guest window there too, so the edit is recorded in that repository's worktree, credited to this thread (see the main README, "Guest checkouts"). |
| `tool_execution_end` | Records the tool's changes as pi's, with its model, and closes its window. A call that never ran (blocked, unknown tool, bad arguments) closes its window without a sync. |
| `agent_end`, `agent_settled` | When pi has settled, syncs your edits, then records pi's reply and closes the turn; if you interrupted it (Esc), closes the turn without a reply, recording what its tools left as `unknown`. |
| `model_select` | Later edits and replies name the new model, as `provider/id`. |
| `user_bash` | Runs your `!` and `!!` commands through pi's own shell, as a tool window of yours: what they change is recorded as yours. |
| `session_shutdown` | Releases the lease (`/quit`, `/new`, `/resume`, `/reload`, exit). |

While a tool runs, `pair-tree sync` and `pair-tree watch` don't record:
the extension does, when it finishes. `pair-tree status` shows the
session, its lease and any open tool window; `pair-tree session list`
lists sessions, and `pair-tree session release SESSION` frees a thread a
session holds.

### `/tree`, `/fork` and `/clone`

Pairtree never rewinds files because pi's conversation moved.

* **`/tree`** in a recorded session asks you to confirm that it goes
  back in the conversation only: the files stay as they are. Once you
  confirm, where it went is recorded in the thread as a system message.
  To rewind the files too, cancel, run `pair-tree thread revert THREAD
  --to EVENT` (`pair-tree thread show THREAD` lists the events), and
  start a new pi session.
* **`/fork` and `/clone`** are cancelled in a recorded session, with a
  message: a fork would hand a new session, carrying this one's history,
  the thread's lease. Fork the thread instead: `pair-tree thread fork
  THREAD --at EVENT`, mount the fork's worktree (`pair-tree worktree
  mount WORKTREE DIR`) and start pi there. (`pi --fork` at startup can't
  be cancelled: its session is a new one, recorded like any other.)

In a session Pairtree doesn't record, all three work as usual.

### Failures never stop pi

A pi extension whose `tool_call` handler fails blocks the tool, so this
one catches every failure: a missing binary, a crash, output that isn't
a result, or a `pair-tree` that takes longer than 90 seconds (the hook
core waits up to a minute for a busy lock) warns once and lets pi carry
on. Only a deliberate `deny` blocks a tool. When pi quits, the session's
end waits at most 5 seconds and leaves `pair-tree` to finish after pi
exits; `/new`, `/resume` and `/reload` wait for it, so the next session
finds the thread free. Warnings show
as pi notifications (on stderr in print mode).

Your `!` commands go through pi's local shell (with your `shellPath`
setting), as they would without the extension. An extension that runs them elsewhere (over SSH, say) by
handling `user_bash` itself takes over only if pi loads it before this
one.

## Models, processes and leases

The model is `provider/id` (`anthropic/claude-sonnet-5`), from the model
selected when the session starts and every `model_select` after. A reply,
and a tool call's edits, name the model of the response that wrote them:
with a virtual model, the model it dispatched to. `blame` shows
`pi (provider/id)`.

The lease names pi's own process (`process.pid`), so the session holds
the thread for as long as pi runs it. `/new` and `/resume` end the
session before (pi sends `session_shutdown` first), and the new one binds
afresh: after `/new`, its first prompt starts a thread of its own. A second pi in the same checkout is told it isn't recorded while
the first one's session is live, and to start it in a folder of its own
made by `pair-tree workspace add`.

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
  treated as abandoned (default `10m`).
* `shared_checkout`: `"warn"` (default) lets a session refused because
  another live session records the checkout's thread run unrecorded;
  `"deny"` blocks all of its tools, so it can't change files no one
  records. `pair-tree workspace add` gives it a folder of its own.

## Development

The extension is plain TypeScript with no dependencies of its own:
`index.ts` is what pi loads, `extension.ts` maps pi's events onto the
contract, and `hook.ts` runs `pair-tree hook event`. Node 24 runs it and
its tests as they are (type stripping):

```sh
node --test test/*.test.ts        # a mocked pi API, and a stub pair-tree that answers, fails or hangs
scripts/link-pi && tsc -p .       # check the types against the pi on PATH (links its packages into node_modules/)
test/live.sh                      # the live check, below
```

`nix develop` has Node, `tsc` and the pinned pi; `nix build
.#checks.x86_64-linux.pi` (part of `nix flake check`) runs all three
against them, the live check with the flake's own `pair-tree`.

**Updating pi.** The flake's `nixpkgs-pi` input names a commit of
nixpkgs-unstable, so nothing moves it but this: put a newer commit of
that branch in its url in `flake.nix` (`git ls-remote
https://github.com/NixOS/nixpkgs nixpkgs-unstable` prints the latest)
and run `nix flake update nixpkgs-pi`. `checks.pi` then fails until
`piVersion` in `flake.nix` names the pi that commit has. Run the checks,
read pi's changelog for changes to the events above, fix what changed,
and update `piVersion` and the version this README names.

## Live check (pi 1.8.0)

`test/live.sh [PI]` runs a real pi, offline and without credentials: a
scripted model provider (`test/faux-provider.ts`) answers, in a
temporary repository and `PAIRTREE_HOME`. It checks that a session
records a prompt, a tool's edit (`pi (faux/faux-1)` in `blame`) and the
reply; through pi's RPC mode (`test/live-rpc.ts`), that your `!` command
is yours (run through a `shellPath` setting), parallel tool calls, a follow-up and a steering message, an
aborted tool, that `/fork` and `/clone` are cancelled, that a new pi
process and `/new` each start a thread of their own, and that `/new`
ends the session before; and that after a revert, the resumed session is
told it was revoked and its tool is blocked. `/tree` needs pi's
interactive mode: in a recorded session, `/tree` to an earlier entry
asks to confirm, and once confirmed `pair-tree thread show` lists where
it went as a system message by `pi`.
