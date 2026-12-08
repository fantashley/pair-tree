# Working on Pairtree

Start here. This file tells you what to work on next and how, so you only
need to read the parts of [docs/DESIGN.md](docs/DESIGN.md) that your task
touches. Keep it current: the commit that finishes an issue also updates the
status table below.

## What Pairtree is

A local-first CLI (`pair-tree`, Go) that records every edit an agent or a
person makes to a Git project, together with the conversation that caused
it, in plain files under `$PAIRTREE_HOME` (PairDB). Threads (conversations)
own worktrees (recorded file histories), which are materialized as checkouts
(real folders) and kept in sync both ways.

## Status and what to do next

GitHub issues are the source of truth (`gh issue list --label mvp`); this
table is the map. Each issue links the design sections it implements: read
those, not the whole design.

The order puts dog-fooding first (see below): issues 2, 3, 4, 6 and 10 let
us record our own work, so they come before 5, 7, 8 and 9.

| Order | # | Issue | Needs | Status |
|---|---|---|---|---|
| 1 | 1 | PairDB store: blobs, framed logs, atomic documents, locks | | done |
| 2 | 2 | Projects and `worktree create` | 1 | done |
| 3 | 3 | Checkouts: mount, adopt, prepare, linked files | 2 | done |
| 4 | 4 | Sync engine: scan, transactions, displacement, recovery | 3 | done |
| 5 | 6 | Threads: create, list, show, append, archive, delete, search | 1, 2 | done |
| 6 | 10 | Claude Code integration: hooks, tool windows, leases | 4, 6 | done |
| 6a | 26 | Don't store credentials embedded in remote URLs | 2 | done |
| 7 | 5 | Merge policy and conflicts, `resolve` | 4 | done |
| 8 | 7 | Revert a thread | 4, 5, 6 | **next** |
| 9 | 8 | Fork threads; diff and merge worktrees | 5, 6 | |
| 10 | 9 | Agent blame and commit tracking | 4, 8 | |

Issues labelled `roadmap` are out of scope until the MVP is done.

## Dog-fooding

Develop Pairtree with Pairtree as soon as it can record anything. Each
stage starts when the issues it needs have landed; the change that lands
the last of them switches this section's status to "active" and says how
to set it up.

1. **Manual recording** (needs 2, 3, 4; status: **active** since
   2026-12-08: the lead's local clone, `/home/ashley/src/pair-tree`, is
   adopted as checkout `co_43ly8881ue5m` of worktree `wt_ddu26z81abp8` in
   the default `$PAIRTREE_HOME`). An agent working in any other clone or
   worktree must first adopt its folder with the setup steps below.
   What every agent does now:
   * Find the binary one way everywhere: `go install` puts it in
     `$GOBIN` when that is set, else in `$(go env GOPATH)/bin`, and
     neither may be on `PATH`. So run
     `PT="$(go env GOBIN)"; PT="${PT:-$(go env GOPATH)/bin}/pair-tree"`
     and use `"$PT"`.
   * Run `"$PT" sync --agent claude-code` (or your agent's name) before
     every `jj describe`, `jj new` and `jj squash`. Once stage 2 is set
     up, a Claude Code session with the plugin skips this: its hooks sync
     around every tool call, and a `pair-tree sync` run by its own Bash
     tool refuses, since that tool's window is open ("an agent's tool is
     running").
   * After landing a change to Pairtree's code, reinstall with
     `go install ./cmd/pair-tree`. A change to an on-disk format must
     read the existing PairDB, or say in AGENTS.md how to recreate the
     dog-fooding worktree.
   * Never point tests or experiments at the default `$PAIRTREE_HOME`.

   Setup steps (done once for the lead's clone; do them once in any
   other clone or worktree you work in): adopt the folder as a checkout,
   so jj keeps working as usual. From its top folder, with the default
   `$PAIRTREE_HOME` (never a test's):

   ```sh
   go install ./cmd/pair-tree       # into $GOBIN, else $(go env GOPATH)/bin
   PT="$(go env GOBIN)"; PT="${PT:-$(go env GOPATH)/bin}/pair-tree"
   WT=$("$PT" worktree create --from-working-copy)
   "$PT" worktree mount "$WT" . --existing-checkout
   "$PT" sync                       # records nothing: nothing differs yet
   ```

   Then run `"$PT" watch` while you work (Ctrl-C stops it), or
   `"$PT" sync` before every `jj describe` / `jj new`; add
   `--agent claude-code` when an agent made the changes, since edits are
   otherwise attributed to Git's `user.name`. `pair-tree status` shows what
   the next sync would record. `internal/cli/sync_test.go`
   (`TestDogfoodSetup`) runs these commands on a jj-colocated repository.
2. **Automatic recording** (needs 6 and 10; status: **ready**, waiting
   for the lead to install the plugin, which changes their Claude Code
   settings). Install it once, from the lead's clone:

   ```sh
   go install ./cmd/pair-tree       # the hooks need the new `hook` command
   claude plugin marketplace add ./integrations/claude-code
   claude plugin install pair-tree@pair-tree
   ```

   These write the user settings (`extraKnownMarketplaces` and
   `enabledPlugins`); the marketplace is read in place, so the clone's
   plugin files are the ones used. They were tested against an isolated
   `CLAUDE_CONFIG_DIR`, and a real session (`claude --plugin-dir
   ./integrations/claude-code -p …`) in an adopted temporary repository
   recorded the prompt, the reply, and the `Write` tool's file as
   `claude-code`'s. Start a new session (or `/reload-plugins`) afterwards.
   Then commit this `.pairtree/settings.json`:

   ```json
   {"adopt": true}
   ```

   In the lead's clone it changes nothing: the folder is already checkout
   `co_43ly8881ue5m` of `wt_ddu26z81abp8`, so the first session binds to
   that worktree's owner thread, making one (and attaching the worktree)
   since `wt_ddu26z81abp8` is detached; later sessions bind to the same
   thread, one live session at a time. In a fresh clone, or a Git or jj
   worktree of this repository, the first session adopts the folder
   (recording a new worktree from its working copy), replacing stage 1's
   setup steps there. `pair-tree status` shows the bound session and its
   lease; a second live session in the same checkout is told it isn't
   recorded. Codex, Antigravity and other agents without the plugin keep
   stage 1's manual sync.
3. **Using the history** (needs 7, 8, 9): use `thread revert`, `thread
   fork` and `blame` in real work instead of jj equivalents where they fit.

Anything that breaks, loses an edit or gets in the way while dog-fooding
is a bug: open an issue labelled `dogfood` with what you ran and what
happened, then carry on without Pairtree if it blocks you.

## What already exists

`internal/store` (issue 1):

* `store.Open(root)`, `store.OpenDefault()` (`$PAIRTREE_HOME`, else
  `$XDG_DATA_HOME/pairtree`, else `~/.local/share/pairtree`); path helpers
  `ProjectDir`, `ThreadDir`, `WorktreeDir`, `CheckoutPath`, `SessionPath`.
  Pairtree's own IDs and agent names must pass `CheckObjectID` (lowercase
  ASCII, so IDs can't collide on a case-insensitive file system); session
  IDs and file names pass `CheckID`.
* `NewID(PrefixThread)` → `thread_7k2m9q4x1c0p`; prefixes `thread`, `wt`,
  `b`, `proj`, `co`, `op`.
* `s.WriteJSON` / `s.WriteFile` / `s.RemoveFile` (paths inside the store
  only), `ReadJSON`, `SyncDir`: whole-document replacement (temp, fsync,
  rename, folder fsync), with new folders made durable.
* `PutBlob` / `GetBlob` / `HasBlob`: SHA-256-named, zlib-compressed,
  verified on read. For many blobs (an import, a sync) use
  `s.NewBlobBatch()`, `Put` each, then `Commit` once before appending the
  log record that names them: it fsyncs each folder once.
* The store keeps no in-memory state about what is durable: every write
  fsyncs the folders it depends on, and the root and top-level folders are
  never removed.
* Framed logs: `s.WorktreeLog(id, "edits.jsonl")`, `ThreadLog`,
  `ProjectLog`. `Append(held, batchID, records)` requires the log's lock,
  taken in the same store, in `held`; it adds the `batch` field to each
  record, checks each line reads back, writes the `batch_end` line,
  truncates a torn tail first and fsyncs. `End` reads only the tail and
  returns the offset after the last complete batch (what `head.json`
  records). `ReadBatches` / `ReadAll` return
  complete batches only, and report damage a torn append can't explain
  as `ErrLogCorrupt`. `Append` reads only the tail: it truncates nothing
  but a torn append, and refuses (changing nothing) when the tail itself
  is damaged. `HasBatch` is for sync and revert recovery.
* Locks: `s.Lock(ctx, keys...)` (none if `ctx` is done) takes a whole set in the global order
  (checkout → worktree → thread → project, ascending ID). Never call `Lock`
  while holding another set. `s.WithLocks(ctx, plan, fn)` implements
  compute, lock, re-read, retry.

`internal/gitx` (issue 2): every call takes a `ctx` and runs `git -C dir`,
with `GIT_DIR` and friends removed from the environment. `gitx.Open`
refuses anything but a working tree's top level (`ErrNotRepo`,
`ErrNotTopLevel`); `Remotes` (local paths anchored at the top level, symlinks resolved if they exist), `Head`
(`ErrNoCommits` on an unborn branch), `ResolveCommit`, `LsTree` (gitlinks
have type `commit`), `LsFiles` (index entries with their mode, then
untracked non-ignored paths with none; sorted), `ReadBlobs` (one
`cat-file --batch`).

`internal/engine` (issue 2), `engine.New(store)`:

* `manifest.go`: `Entry` (`File`, `Symlink`, conflicts; strict JSON),
  `Manifest`, `CheckPath`, `Edit` / `RecordHead` / `Author` / `StateRef`
  and the op, origin and kind constants, `Manifest.Apply(edit)` (checks
  `before`). Reuse these for sync, merge and blame.
* `project.go`: `ProjectIdentity` (origin URL, else the only remote's,
  else the path; URLs without credentials, `gitx.StripUserinfo`) and
  `ProjectID`, derived from the identity, so a create finds its project
  without a search: hold `ProjectLock(id)`. `project.json` stores remote
  URLs stripped too (`storedRemotes`); mount reads the real ones from the
  project folder's Git config (`RemoteURLs`), never from `project.json`.
* `CreateWorktree(ctx, CreateOptions{Repo, Rev, FromWorkingCopy})`: blobs
  committed, then a new `project.json`, `start.json`, `head.json`, and
  `worktree.json`, which publishes it (every reader, `Head` included,
  treats a folder without it as missing); only then is an existing
  project's root and remotes updated (a failure there is a `Warnings`
  entry, not an error). No `edits.jsonl` until the first edit. A repository with no commits needs `FromWorkingCopy`; its
  `BaseCommit` is then empty. The working copy is read through `os.Root`
  folder by folder, checking each is the folder `Lstat` saw, so no link
  is followed even if one is swapped in; a path that can't be read fails
  the create. Tests stop it at each step with the unexported `Engine.step`
  hook.
* `Worktree(id)`, `ListWorktrees(thread)`, `Head(id)` (uses `head.json`
  when its `offset` equals `Log.End`, else `Replay`s and saves it).
* `Attach` / `Detach(ctx, wt, thread)`: `owner` in `worktree.json` is the
  only ownership record; attach refuses another thread's worktree
  (`ErrOwned`). Both need the thread to exist (`ErrNotFound`), refuse
  while it has an unfinished revert (`ErrReverting`), write the owner,
  then append an `attach` / `detach` event (see Threads below). The owner
  and `PendingEvent` (`OwnerEvent`) are written together, then the event
  appended and the record cleared; the next owner change of the worktree
  finishes a pending one (`ownerLocks` adds its thread's lock). A legacy owner with no `thread.json` can be
  detached by its ID. **Issue 7's revert detaches while `revert.json`
  exists, so it needs a path around `setOwnerHeld`'s refusal.**
  `Worktree.ForkOrigin` (`fork_origin`, a `StateRef`) is there for issue
  8 to fill in.

`internal/cli` (cobra) and `cmd/pair-tree`: `worktree create|mount|list|attach|
detach`, `--json` on every command; the root opens `store.OpenDefault()`.
`--thread` defaults to `$PAIRTREE_THREAD`, else the current checkout's
owner thread. `internal/gittest` builds
temporary repositories and isolates git config and `$PAIRTREE_HOME`
(`gittest.Setup`).

Checkouts (issue 3), `internal/engine/checkout.go`, `setup.go`,
`materialize.go`:

* `Mount(ctx, MountOptions{Worktree, Dir, Existing, Output})`: a managed
  clone (remotes, `local`, detached at the base commit with its tree as
  the index, files = head manifest) or an adopted folder (nothing
  written). Built in a staging folder, linked files included, then
  renamed onto `DIR` (fails unless empty); then published; then prepare,
  holding only the checkout's lock (`Locks.Retain`): its failure returns
  the result and an error wrapping `ErrSetup`. Steps for tests: `clone`,
  `materialize`, `link`, `place`, `record`, `register`, `prepare`.
* Record `checkouts/<id>.json` = `Checkout{ID, Worktree, Path, Kind,
  Synced{Seq, Manifest}, Pending, Stat}` (see Sync below).
  **`Worktree.Checkouts` (`[]CheckoutRef{ID, Path}`) is the source of
  truth**: a record no worktree lists is ignored. Read with
  `Checkout(id)`, `Checkouts(w)`, `CheckoutAt(path)` (path absolute,
  symlinks resolved); lock sets with `WorktreeLocks(ids...)`.
* `EnsureExcluded(ctx, repo)` puts a line per generated folder
  (`ExcludeLines`: `/.pairtree/worktrees/`, `staging/`, `displaced/`,
  `rescued/`, `conflicts/`) in info/exclude, replacing an old
  `/.pairtree/` line in place; `IsGenerated(path)` says whether a path is
  in one. The rest of `.pairtree/` (`prepare`, `linked`,
  `settings.json`) is project files, recorded like any other. Adopt
  doesn't call it; every sync does, first.
* The `tree` writer in `materialize.go` creates entries without following
  links (`os.Root` per folder, checked against `Lstat`) and fsyncs them.
* gitx: `Clone`, `AddRemote`, `RemoveRemote`, `RenameRemote`,
  `RemoteURLs` (effective fetch and push URLs), `AddURL`, `AddPushURL`, `Fetch`, `HasCommit`, `DetachAt`, `SetUnborn`,
  `GitPath`, `Ignored` (check-ignore), `Env`. store: `Locks.Retain`
  releases all but some held locks.
* CLI: `worktree mount REF [DIR] [--existing-checkout]` prints the
  folder; `worktree list` shows checkouts.

Sync (issue 4), `internal/engine/sync.go`, `scan.go`, `dirtree.go`,
`status.go`:

* `Sync(ctx, dir, SyncOptions{Author, Agent, IfChanged})` finds the
  checkout at or above `dir` (`FindCheckout`), takes `SyncLocks(wt, co)`
  (checkout, worktree, owner thread) with `WithLocks`, and calls
  `SyncHeld(ctx, held, co, opts)`, which **issue 10's hooks call
  directly** under their larger lock set (it checks the locks are held).
  It recovers a `pending` sync, then runs transactions until no save was
  rescued. Result: `SyncResult{Recovered, Batches[]{Batch, Edits,
  Written, Kept, Rescued}, UpToDate, Seq, Warnings}`. `IfChanged` (watch)
  skips a sync with nothing to do instead of appending an empty batch.
  While the owner thread has a tool window open, only hook syncs capture
  (see the Claude Code integration below).
* Edits: `op` write/delete/rename (`From`), `Before`/`After`, `Thread` =
  the worktree's owner (or none), `Author{human, --author or Git
  user.name}` or `{agent, --agent}`, `Origin: sync`, one `Time` per
  batch. Renames: a deleted and an added path with the same type and
  hash (same basename preferred).
* `Pending{Batch, Synced{Seq, Manifest}, Ops[]{N, Path, From, To},
  Folders, Rescued}`: ops are removals deepest first, then creations
  shallowest first; `Folders` are rmdir'd between them; `Rescued` are
  rescue slots (`<batch>/<slot>` below `.pairtree/rescued/`) the sync
  consumes. Rescue slots hold `meta.json` (`rescueMeta`: path, type,
  mode, batch, op, time) and `data`.
* Refusals left (`ErrCantSync`, nothing written): a file or link in the
  way of a folder, writes below nested repositories, `.pairtree` not a
  folder, case collisions. Both-sides changes merge (issue 5, below).
* Stat cache: `Checkout.Stat` (`StatCache{Start, Files}`), saved at
  finish, dropped by recovery; racy-Git rule with `RacyMargin` (2s).
* `Checkout.Cleanup{Displaced, Rescued}`: set in the save that clears
  `pending`; listed rescue slots are never read again; the next sync
  deletes only what is listed (fsynced), then forgets it. Recovery
  `Log.Sync(held)`s the log before acting on a found batch, and fsyncs
  every folder the plan touches.
* Writeback goes through `dirTree` (folder fds, `O_NOFOLLOW`, `*at`
  calls), reset before each op so folders are reopened from the top; on a
  case-insensitive file system names must match a directory entry
  exactly. Displacement and rescue use plain `renameat` into fresh slots;
  install uses `renameNoReplace` (`renameat2(RENAME_NOREPLACE)` on Linux,
  `renameatx_np(RENAME_EXCL)` on macOS, else link + unlink of the temp).
  Plans refuse a file or link at `.pairtree` and writes below nested
  repositories/submodules (skipped from every scan source, found by a
  `.git` above a path), and on a case-insensitive file system case
  collisions (`checkCaseCollisions`, `checkOtherSpellings`). Recovery
  treats a rescued save from an op as proof its displacement ran. Test steps
  (`Engine.step`): `pending`, `append`, `head`, `rmdir`, `displace`,
  `install`, `check`, `rescue`, `rescue-data`, `fsync`, `finish`,
  `clean`, `drop`.
* `Status(ctx, dir)` (no locks, writes nothing; uses `PeekHead`, which
  replays without saving head.json): local and remote
  `Change`s, pending, rescued. `Include(ctx, dir, paths, force)` adds to
  `Worktree.Included` (`ErrIgnored` without force). `MaxUntrackedSize`.
* gitx: `Config(ctx, key)`. CLI: `sync`, `watch` (polls, debounced,
  `--interval`), `add [--force]`, `status`.

Threads (issue 6), `internal/engine/thread.go`, `thread_delete.go`,
`thread_search.go`; CLI `internal/cli/thread.go`:

* `Thread{ID, Title, Parent{Thread, Event}, Archived, Epoch, Created}` in
  `threads/<id>/thread.json` (`Thread(id)`, `ErrNotFound`). `Epoch` is the
  revert epoch issue 7 raises. `Reverting(id)` / `CheckNotReverting(id)`
  (`ErrReverting`) look for `revert.json` (`RevertFile`): append, attach,
  detach and delete refuse while it exists, and **issue 8's fork must
  call it (or `CheckThreadSettled`) too**; `status`, `thread show` and `thread list` say so.
* Events in `events.jsonl`, one per batch: `Event{Seq, Batch, Time, Kind,
  Role, Author, Text, Heads, Worktree, Head, Op, Target, Detached, Left}`;
  kinds `message` / `attach` / `detach` / `revert`, roles `user` /
  `agent` / `system`. `Heads` is `map[worktree]seq` of the worktrees the
  thread owned. `Events(id)` reads them all; `Visible(events)` drops what
  reverts hid (DESIGN, Thread events). `AppendEventHeld(held, thread,
  *Event)` numbers, stamps and appends one, `AppendEventsHeld` several in
  one batch (thread lock required; they don't check `revert.json`, so
  **issue 7's revert records its event with them**). `store.Log.Last()` reads only the last batch.
* Locking: `ThreadLocks(id)` = every checkout of every worktree the
  thread owns, those worktrees, the thread. `AppendMessage(ctx, thread,
  MessageOptions{Role, Author, Text, Sync})` takes them with `WithLocks`
  and calls `AppendMessageHeld(ctx, held, …)`, which **issue 10's hooks
  call under their own set**: with `Sync` (user only) it `SyncHeld`s
  every checkout (`IfChanged`) as the person, then reads heads; a failed
  sync still records the message, then a `system` event. Result
  `Appended{Event, Syncs, Failed, System}`.
* `CreateThread(ctx, ThreadOptions{Title, Prompt, Author, Worktree})`
  (attach + first user message; the title defaults to the prompt's first
  line), `ListThreads(archived)` → `[]ThreadSummary{Thread, Worktrees,
  Updated, Reverting}` (newest first), `SetArchived`.
* `DeleteThread(ctx, id, force)` → `DeletePlan{Deleted, Tombstoned,
  Removed, Checkouts, Done}`: reachability from surviving worktrees over
  `fork_origin` and the `src` of records in `edits.jsonl`; checkouts are
  unregistered, folders left; refuses a checkout with an unfinished sync
  or unrecorded rescues (`ErrUnsettled`); `delete.json` and an ordered,
  repeatable sequence make a retry finish an interrupted delete, and
  while it exists `CheckThreadSettled` (`ErrDeleting`, also covering
  `ErrReverting`) refuses append, attach, detach and archive. **Issue 8's fork and merge must hold the
  source worktree's lock** so a delete can't race a new edge.
  `store.RemoveTree` removes a folder with one rename first
  (`RemoveTreeTemp`), finishing a leftover of the same name.
* `ParseQuery` / `SearchThreads(*Query)`: see DESIGN, Command surface, for
  the qualifiers and how `wrote:PATH#La-Lb` approximates changed lines
  (`changedSpan`).
* CLI: `thread create|list|show|append|search|archive|unarchive|delete`.
  `threadFor` resolves a thread: the argument, else `$PAIRTREE_THREAD`,
  else the owner of the checkout around the current folder; `worktree
  attach|detach` use it for `--thread`. `gitx.UserConfig` reads Git
  config outside a repository.

Claude Code integration (issue 10), `internal/engine/turn.go`,
`session.go`, `settings.go`; `internal/proc`; `internal/hooks`;
`integrations/claude-code/`; CLI `internal/cli/hook.go`:

* `Turn{Open *OpenTurn, Windows map[toolUseID]Window, Closing}` in
  `threads/<id>/turn.json` (`Turn(id)`, `SaveTurnHeld`, which removes an
  empty one; `CloseTurnHeld` for **issue 7's revert**, which must also
  refuse while `Windows(thread, "")` lists one not `Abandoned`).
  `Window{Session, Agent, Tool, Subagent, Opened, Limit, Lease}` (a
  window from an earlier lease ID is abandoned).
  `Windows(thread, endTurn)` → `[]WindowStatus{ToolUse, Window,
  Abandoned}` (why: turn ended, over the limit, lease not live).
  `CloseAbandonedHeld(ctx, held, thread, endTurn)` (ThreadLocks) records
  its plan in `Turn.Closing`, syncs every checkout as `unknown` (or as
  the agent of a window still open), appends a `system` event (once, by
  batch ID), closes them, releases stale leases → `*Capture` and the
  windows still open, classified once; an interrupted capture is
  finished by the next. It does nothing while `revert.json` or
  `delete.json` exists, so **issue 7 closes abandoned windows before
  writing its plan**. `setOwnerHeld` (attach, detach) refuses with
  `ErrToolRunning` while the thread has windows or a capture open, and
  detach while a session holds a live lease on it. `SyncThreadHeld` syncs every checkout of a thread
  (failures as strings); `AppendSystemHeld` appends a `system` message
  unless the last event is the same one.
* `SyncOptions.Hook` (the caller handled windows) and `Unknown`
  (`AuthorUnknown`). Without `Hook`, `SyncHeld` on an owner with windows
  runs `CloseAbandonedHeld` (needs ThreadLocks; `Sync`'s plan adds them
  while `turn.json` has windows) and then fails with `ErrToolRunning`
  while one is open; `SyncResult.Abandoned`. **Any new caller that
  syncs (issue 7's capture step, issue 8's merge write-back) calls
  `SyncHeld` without `Hook` so the rule holds, or handles the windows
  itself.**
  `MessageOptions.SyncAuthor`: an agent message can sync first (as the
  person), as `Stop` does. `TitleFromPromptHeld`.
* Sessions: `Session{ID, Agent, Thread, Epoch, Checkout, Bound, Lease,
  Unbound, Transcript, Started}` in `sessions/<agent>/<id>.json`
  (`Session`, `SaveSession` under the thread's lock, `Sessions`,
  `ThreadSessions`, `FindSession`, `ListSessions` →
  `SessionStatus{Session, State}`, `ReleaseSession`). `Lease{ID, PID,
  Start, Seen}` (`NewLease(p)`); `LeaseState` → live/stale/released/revoked/unbound;
  An unbound session (`Unbound` set) keeps `Thread` and `Epoch`.
  `Revoked(s, t)` is `s.Epoch < t.Epoch` (**issue 7 raises
  `Thread.Epoch` and closes the turn; that alone revokes**);
  `LeaseFallback` 12h; `Engine.ProcessAlive` (tests). `Status` adds
  `Turn`, `Windows`, `Closing`, `Sessions`, `Released`, `ToolRunning()`
  and `Abandoning()`.
* `Settings{Adopt, ToolWindowLimit}` from `.pairtree/settings.json`
  (`ReadSettings(dir)`, `WindowLimit()`, default 10m).
* `proc`: `Lookup(pid)` → `Info{Process{PID, Start}, PPID, Exe, Args}`
  (`/proc/<pid>/stat` field 22 on Linux, `ps -o lstart=` on macOS),
  `Alive(Process)`, `FindAncestor`, `IsClaudeCode`.
* `hooks.Run(ctx, eng, stdin, stdout, stderr, Options{FindAgent,
  LockWait})` always returns 0; `Input`, `Output{SystemMessage,
  HookSpecificOutput}`; `AgentProcess()` (`$PAIRTREE_AGENT_PID`, else
  the nearest Claude Code ancestor); `LastAssistantText(transcript)`.
  Each bound session's hook runs under `ThreadLocks` via `WithLocks`,
  and records only from the process its lease names.
* `gitx.TopLevel(ctx, dir)`. CLI: `hook claude-code` (opens the store
  itself so it never fails), `session list|release`, `status` shows the
  turn, windows and sessions, `watch` waits while a window is open.

Merge policy and conflicts (issue 5), `internal/engine/merge.go`,
`conflict.go`, the plan in `sync.go`; CLI `resolve`:

* **For issue 8's worktree merge:** `e.NewMerger(blobs, MergeLabels{Ours,
  Base, Theirs})` (blobs may be nil: stored directly).
  `Merger.MergeManifests(ctx, base, ours, theirs)` → `MergeResult{Manifest,
  Conflicts, Warnings}`: every row of the policy table, then prefix
  collisions folded. It refuses a side holding a conflict
  (`ErrNestedConflict`), which matches "merge refuses while either
  worktree has a conflict". Lower level: `Merger.MergeEntry(ctx, path,
  base, ours, theirs)` (one path; nil is absent; content and mode
  separately; `git merge-file` via `gitx.MergeFile` with labels
  `<label>:<path>`), `FoldPrefixCollisions(result, base, ours, theirs,
  also)`, `CollisionRoots`, `SideAt` (an entry, a `Tree` side, or nil),
  `IsBinary`, `HasConflictMarkers`. Record merged results with
  `origin: merge` and conflicts with `origin: conflict`.
* Entries: `ConflictText|Binary|ModifyDelete|Type|Symlink`; `Entry.Merged`
  (text only, required); `TypeTree` sides (`Tree(m)`, JSON
  `{"type":"tree","tree":{…}}`), valid only as a conflict side
  (`validateSide`). `Entry` holds a map now: compare with `Equal`, never
  `==`.
* Disk form: `DiskForm(path, conflict)` → `ConflictDisk{Files, Theirs}`;
  `TheirsPath` (`.pairtree/conflicts/<path>`), `ConflictsDir`; `diskFiles(m)` = a manifest's files with
  conflicts in disk form plus the `DiskEntry{Entry, Conflict}` map;
  `e.writeConflicts(top, m)` rewrites `.pairtree/conflicts/` where it
  differs (`conflictsWritten`), at the end of every sync and at mount.
* `Synced.Disk` (`map[path]DiskEntry`, omitted when empty, so old records
  read) and `Synced.View()` (what the last sync left on disk);
  `newSynced(seq, m)`. `synced.manifest` is still the worktree's state at
  `seq`. `Pending.Kept`: rescue slots to mark `kept` (saves to conflicted
  paths, never recorded; `readRescues` skips them with a warning).
* Sync: `plan` → `planOnce` (forced type conflicts for folders with stray
  contents). Changes at or below a conflict of the last-synced manifest
  aren't recorded (`planned.unrecorded`, `SyncResult.Unrecorded`,
  `CheckoutStatus.Unrecorded`) except a text file without markers
  (`origin: resolve`); for such "dropped" paths the op's `From` is the
  recorded disk entry and `PendingOp.Keep` marks the rescue slot `kept`
  (never recorded). Paths under a conflict the head gained since the last
  sync are dropped the same way, and once their conflict is resolved
  (even to the recorded entry) the work is set aside (`BatchResult.SetAside`).
  Adopt leaves the conflicts out of `Synced.Manifest`, so the first sync
  writes them. `ErrConflictNotShown`: resolve refuses a conflict the
  checkout's last sync didn't write (or whose files it couldn't).
  `SyncOptions.Resolve` (`map[path]ResolveDisk|ResolveOurs|ResolveTheirs`)
  resolves in the same transaction; `e.Resolve(ctx, dir, resolve, opts)`;
  `ErrNotConflicted`, `ErrConflictChanged`. `BatchResult.Conflicts` /
  `Resolved`, `SyncResult.Conflicts` (`[]ConflictStatus{Path, Kind,
  Theirs}`), `SyncResult.NewConflicts()`. CLI `sync`, `resolve` and
  `thread append` exit 1 when they made a conflict (`conflictsMade`);
  hooks warn. Status lists `Conflicts` and `Unrecorded`. **Issue 7's
  revert must refuse while `CheckoutStatus.Unrecorded`-style changes
  exist (DESIGN, Revert step 2).**
* Mount materializes conflicts (`Mounted.Conflicts`); `ErrConflicted` is
  gone.

Not written yet: `internal/difftext`. The planned layout is in
[DESIGN.md, Code layout](docs/DESIGN.md#code-layout).

## How to work

* **Build and test:** `go vet ./... && go test -race ./...`. Tests build
  temporary Git repositories and PairDB folders; never touch the real
  `$PAIRTREE_HOME`. Crash-recovery behaviour gets a test that interrupts
  each step.
* **Version control:** the repo is colocated with jj; use `jj`, not `git`.
  New files are not auto-tracked: `jj file track` them.
* **Landing changes:** one issue per change, reviewed through agent-bus
  (`request_review`) before it lands. After approval, push straight to
  `main` and put `Closes #N` in the commit message.
* **CI:** after pushing, wait for the CI run on `main`
  (`gh run watch <id> --exit-status`). It runs on Linux and macOS, and a
  change isn't done until both pass. Fix a failure at once, in a new
  reviewed change. A common macOS trap: `t.TempDir()` is under `/var`, a
  link to `/private/var`, so compare paths after `filepath.EvalSymlinks`.
* **Design changes:** if the implementation needs the design to change,
  change `docs/DESIGN.md` in the same commit and say why in the message.
* **Writing:** describe Pairtree's features on their own terms. Don't
  compare it to, or say it is modelled on, other products, in repo files,
  commit messages, issues, PRs or review threads.
