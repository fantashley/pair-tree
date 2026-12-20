# Code map

What already exists in Pairtree's code, one section per issue: the files,
the exported names, the steps tests interrupt, and the rules later work
must keep (in bold). [AGENTS.md](../AGENTS.md) points here; read the
sections your task touches, not the whole file. The change that finishes
an issue adds or updates its section here, and its line in AGENTS.md's
list. Paths are from the repository's top folder; DESIGN.md is
[docs/DESIGN.md](DESIGN.md).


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
* `PutBlob(held, data)` / `GetBlob` / `HasBlob`: SHA-256-named,
  zlib-compressed, verified on read. For many blobs (an import, a sync)
  use `s.NewBlobBatch(held)`, `Put` each, then `Commit` once before
  appending the log record that names them: it fsyncs each folder once.
  `held` must hold the blob guard (`GuardKey`) from before the first
  `Put` until that record is durable, else `Put` returns `ErrNoGuard`.
  `Keep(hash)` adds a blob already stored (a stat cache hit) to
  `Commit`'s fsyncs.
  `s.NewMemoryBlobs()` stores nothing (a diff's blobs); `BlobBatch.Get`
  reads a batch's own, else the store's.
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
  (blob guard → folder → checkout → worktree → thread → project, ascending ID). Every set
  takes the blob guard (`LockGC`, `GuardKey`, `locks/gc/gc.lock`)
  shared, counted per `*Store` so a nested set doesn't lock it again;
  `s.Lock(ctx)` with no keys takes it alone (create before reading
  files, `Blame`, `DiffWorktree`, `SearchThreads` with `wrote:`);
  `Keys()` leaves it out, `Retain` drops it unless kept.
  `s.LockGCExclusive(ctx)` (gc only; `ErrGuardHeld` if this handle
  holds it shared) takes it exclusive. Never call `Lock`
  while holding another set, except a guard-only set, and an adopt holding a folder lock
  (`FolderLock(FolderKey(path))`) takes a create's and a mount's sets in
  turn. `s.WithLocks(ctx, plan, fn)` implements
  compute, lock, re-read, retry. `s.AdoptPath(key)` → `adopt/<key>.json`.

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
  project's root and remotes refreshed (`refreshProject`: Project names
  and roots below; a failure there is a `Warnings` entry, not an error,
  and `Created.Project` stays what is on disk). No `edits.jsonl` until the first edit. A repository with no commits needs `FromWorkingCopy`; its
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
  detached by its ID. Attach and `thread create --worktree` refuse a
  worktree an unfinished revert reserves (`ErrReserved`).
  `Worktree.ForkOrigin` (`fork_origin`, a `StateRef`): set by fork
  (issue 8, below).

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
  `materialize`, `link`, `place`, `record`, `register`, `prepare`. On a
  file system that ignores case (`foundInOtherCase(staging)`), a managed
  mount refuses the head's case collisions, conflicts' other sides
  included, with `ErrCantSync` (sync's `checkCaseCollisions` and
  `checkTheirsCollisions`, which take the fix-it hint: `againSync`,
  `againMount`).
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
  batch. `Event` (`*int64`): the prompt event of the owner's open turn
  for syncs with `SyncOptions.InTurn` (hooks' syncs, abandoned-window
  captures, `MessageOptions.InTurn` for Stop's reply), or
  `SyncOptions.Event` when set (a running subagent's launching turn),
  else 0; set by
  `setTurnEvent` in sync, merge and revert; nil in edits recorded before
  it existed. Renames: a deleted and an added path with the same type and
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
  collisions (`checkCaseCollisions`, `checkOtherSpellings`,
  `walker.actual` when exact; names are compared by `foldName` /
  `sameFolded`: full Unicode case folding between canonical
  decompositions, after dropping default-ignorable code points
  (`isDefaultIgnorable`, derived from Go's `unicode` tables as
  DerivedCoreProperties says), never `strings.ToLower`; checks that a path is
  Pairtree's own keep `strings.EqualFold`). Recovery
  treats a rescued save from an op as proof its displacement ran. Test steps
  (`Engine.step`): `pending`, `append`, `head`, `rmdir`, `displace`,
  `install`, `check`, `rescue`, `rescue-data`, `fsync`, `finish`,
  `clean`, `drop`.
* `Status(ctx, dir)` (no locks, writes nothing; uses `PeekHead`, which
  replays without saving head.json): local and remote
  `Change`s, pending, rescued; `Commit` (HEAD) and `HeadMoved` (not
  `Checkout.Commit`, else the base commit), which `watch` syncs for so commits are recorded. `Include(ctx, dir, paths, force)` adds to
  `Worktree.Included` (`ErrIgnored` without force). `MaxUntrackedSize`.
* gitx: `Config(ctx, key)`. CLI: `sync`, `watch` (polls, debounced,
  `--interval`), `add [--force]`, `status`.

Threads (issue 6), `internal/engine/thread.go`, `thread_delete.go`,
`thread_search.go`; CLI `internal/cli/thread.go`:

* `Thread{ID, Title, Parent{Thread, Event}, Archived, Epoch, Created}` in
  `threads/<id>/thread.json` (`Thread(id)`, `ErrNotFound`). `Epoch` is the
  revert epoch each revert raises. `Reverting(id)` / `CheckNotReverting(id)`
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
  the revert records its event with them). `store.Log.Last()` reads only the last batch.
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
  Folders, Updated, Reverting}` (newest first; `Folders` = the owned
  worktrees' checkout paths, which `thread list` shows, `~`-abbreviated,
  with an untitled thread's folder name as its title), `SetArchived`.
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
* CLI: `thread create|list|show|append|search|rename|archive|unarchive|delete`.
  `RenameThread(ctx, id, title)` → `ThreadRenamed{Thread, Changed,
  Event}` (ThreadLocks; `rename.json` intent (`RenameFile`), the `system`
  event in its batch, log fsync, `thread.json`, intent removed; the next
  rename finishes an interrupted one; steps `rename-intent`,
  `rename-event`, `rename-title`).
  `threadFor` resolves a thread: the argument, else `$PAIRTREE_THREAD`,
  else the owner of the checkout around the current folder; `worktree
  attach|detach` use it for `--thread`. `gitx.UserConfig` reads Git
  config outside a repository.

Claude Code integration (issue 10), `internal/engine/turn.go`,
`session.go`, `settings.go`; `internal/proc`; `internal/hooks`;
`integrations/claude-code/`; CLI `internal/cli/hook.go`:

* `Turn{Open *OpenTurn, Windows map[toolUseID]Window, Subagents
  map[agentID]Subagent, Closing}` in `threads/<id>/turn.json`
  (`Turn(id)`, `SaveTurnHeld`, which removes an empty one;
  `CloseTurnHeld`, which the revert calls, also forgets subagents).
  `OpenTurn.PromptID` is Claude Code's `prompt_id`.
  `Subagent{Session, Agent, Type, PromptID, Event, Background, Lease,
  Started, Stopped, Report, ReportBatch, ReportSum}`: a subagent and the
  prompt event of the turn that launched it, kept after a stop (DESIGN,
  Subagents); `Turn.Subagent(id, s)` returns it
  only under `s`'s current lease; `PruneSubagents(thread, t)` drops the
  ones whose session's lease ended; a linked subagent's windows aren't
  abandoned by `endTurn`.
  `Window{Session, Agent, Tool, Subagent, Opened, Limit, Lease}` (a
  window from an earlier lease ID is abandoned).
  `Windows(thread, endTurn)` → `[]WindowStatus{ToolUse, Window,
  Abandoned}` (why: turn ended, over the limit, lease not live).
  `CloseAbandonedHeld(ctx, held, thread, endTurn)` (ThreadLocks) records
  its plan in `Turn.Closing`, syncs every checkout as `unknown` (or as
  the agent of a window still open), crediting the open turn, or, while
  a window of another turn (a background window, a running subagent's)
  is among those it closes or leaves open, the turn they all share,
  else none (`Turn.captureCredit` → `Closing.Event`), appends a `system` event (once, by
  batch ID), closes them, releases stale leases → `*Capture` and the
  windows still open, classified once; an interrupted capture is
  finished by the next. It does nothing while `revert.json` or
  `delete.json` exists, so the revert closes abandoned windows before
  writing its plan. `setOwnerHeld` (attach, detach) refuses with
  `ErrToolRunning` while the thread has windows or a capture open, and
  detach while a session holds a live lease on it. `SyncThreadHeld` syncs every checkout of a thread
  (failures as strings); `AppendSystemHeld` appends a `system` message
  unless the last event is the same one.
* `SyncOptions.Hook` (the caller handled windows) and `Unknown`
  (`AuthorUnknown`). Without `Hook`, `SyncHeld` on an owner with windows
  runs `CloseAbandonedHeld` (needs ThreadLocks; `Sync`'s plan adds them
  while `turn.json` has windows) and then fails with `ErrToolRunning`
  while one is open; `SyncResult.Abandoned`. **Any new caller that
  syncs (like issue 8's merge write-back; the revert's syncs do) calls
  `SyncHeld` without `Hook` so the rule holds, or handles the windows
  itself.**
  `MessageOptions.SyncAuthor`: an agent message can sync first (as the
  person), as `Stop` does. `MessageOptions.Subagent` / `Turn` →
  `Event.Subagent` / `Event.Turn` (a background subagent's report).
  `TitleFromPromptHeld` (ThreadLocks; finishes a pending `rename.json`
  instead of titling).
* Sessions: `Session{ID, Agent, Thread, Epoch, Checkout, Bound, Lease,
  Unbound, Transcript, Started, Dir, Updated}` in
  `sessions/<agent>/<id>.json` (`Dir`: the folder SessionStart ran in,
  set by `bind` and `resume`; `Updated`: set by
  `SaveSession`, else the file's time; the revert's revoke step saves
  the sessions it revokes, `touchRevoked`)
  (`Session`, `SaveSession` under the thread's lock, `Sessions`,
  `ThreadSessions`, `FindSession` (an ID or a unique prefix;
  `ErrAmbiguous`), `ListSessions` →
  `SessionStatus{Session, State, Folder, Project, Title}` (`Ended()`;
  `ProjectAt(dir)` for `--here`), `ReleaseSession`, which plans again
  when the record names a thread whose lock it doesn't hold; step
  `release-read`). `Lease{ID, PID,
  Start, Seen}` (`NewLease(p)`); `LeaseState` → live/stale/released/revoked/unbound;
  An unbound session (`Unbound` set) keeps `Thread` and `Epoch`.
  `Revoked(s, t)` is `s.Epoch < t.Epoch` (the revert raises
  `Thread.Epoch` and closes the turn; that alone revokes);
  `LeaseFallback` 12h; `Engine.ProcessAlive` (tests). `Status` adds
  `Turn`, `Windows`, `Closing`, `Sessions`, `Released`, `ToolRunning()`
  and `Abandoning()`.
* `Settings{Adopt, ToolWindowLimit}` from `.pairtree/settings.json`
  (`ReadSettings(dir)`, `WindowLimit()`, default 10m).
* `e.AdoptFolder(ctx, dir)` → `Adopted{Worktree, Checkout, Existing,
  Resumed, Warnings}` (`adopt.go`): create from the working copy and
  mount `--existing-checkout`, under the folder's lock, with an intent
  (`adopt/<key>.json`: path, worktree ID, chosen beforehand through the
  unexported `CreateOptions.id`) that lets the next adopt finish an
  interrupted one with the same worktree, if its mount (unexported
  `MountOptions.fresh`) finds it untouched under the worktree's lock
  (else `errAdoptTaken`, and it starts afresh); a never-published one's
  folder is removed (`removeUnpublished`) and it starts afresh with a new
  ID. Steps: `adopt-intent`, `adopt-remove`, `adopt-mount`, `adopt-done`
  (and create's and mount's own). The
  SessionStart hook calls it, and `SettleAdopt(ctx, dir)` in a
  checkout (removes an intent left after registration). Explicit
  `Mount{Existing}` takes the folder lock too. CLI `adopt [DIR]` runs it
  (`internal/cli/adopt.go`); `adopt --check` runs `e.AdoptStatus(dir)` →
  `AdoptState{Path, Adopted, Checkout, Worktree, Pending}`, which
  writes nothing (no lock; PairDB opened with `store.OpenExisting`, which
  creates nothing: a command annotated `opensStore` opens PairDB itself).
  `FindCheckout`'s error wraps `ErrNotCheckout` (and `ErrNotFound`);
  `cli.Execute` exits `ExitNotCheckout` (3) for it, `ExitFailure` (1)
  for anything else, and prints nothing for a `quietError` (a failure
  the command reported itself). `ResolveFolder(dir)` (absolute, links
  resolved, a folder or an error); `AdoptFolder` looks up an existing
  checkout before it needs Git.
* `proc`: `Lookup(pid)` → `Info{Process{PID, Start}, PPID, Exe, Args}`
  (`/proc/<pid>/stat` field 22 on Linux, `ps -o lstart=` on macOS),
  `Alive(Process)`, `FindAncestor`, `IsClaudeCode`.
* `hooks.Run(ctx, eng, stdin, stdout, stderr, Options{FindAgent,
  LockWait})` always returns 0; `Input`, `Output{SystemMessage,
  HookSpecificOutput}`; `AgentProcess()` (`$PAIRTREE_AGENT_PID`, else
  the nearest Claude Code ancestor); `LastAssistantText(transcript)`.
  Each bound session's hook runs under `ThreadLocks` via `WithLocks`,
  and records only from the process its lease names. `SubagentStart`,
  `SubagentStop` and the `Agent` tool's `PostToolUse`
  (`AgentLaunch{Status, AgentID}`) record subagents (`recordReport`
  with `MessageOptions.Batch` and `EventRecordedHeld`); prompt and Stop
  sync as the agent while a window is open (`syncWhileBusy`).
  `ParseTaskNotification(prompt)` → `*TaskNotification{TaskID,
  ToolUseID, Status, Summary}` recognizes the prompt Claude Code submits
  when a background task finishes (the whole prompt one
  `<task-notification>` block; the hook input doesn't mark it): the
  prompt hook records it as a `system` message by `claude-code`
  (`notificationText`: a short note when a subagent's report is already
  recorded), still syncing first as the person (`MessageOptions.Sync`
  now works for any role) and opening a turn, but not titling the
  thread. `internal/hooks/testdata/subagent-*.jsonl` and
  `background-command.jsonl` are hook inputs recorded from Claude Code
  2.1.337 (folders as `@CWD@`), replayed by `subagent_test.go` and
  `notification_test.go`.
* Subagent ends (#95, #96): Claude Code 2.1.341 sent no `SubagentStart`
  or `SubagentStop` for a background subagent that ends by handing its
  report back (2.1.351 sends both, its stop without a report); the
  report arrives as a prompt, one `<agent-message
  from="ID">` block. `ParseHandback(prompt)` → the ID (whole prompt one
  block, column-zero lines only Claude Code's, the `[Subagent hand-back]`
  frame among them); `ClaudeCodeEvent` makes it a `notification` with
  the contract's new `handback` and `stopped` (task notifications get
  `stopped` too). The core (`prompt`, `notification`) records it as a
  task notification (a short note, `Hand-back from subagent …`, if
  `SubagentStop` recorded its report), then `taskStopped` marks the
  subagent stopped. `Subagent.Seen` (its tools' starts and ends);
  `Turn.ExpireSubagents(now)` → `ExpiredSubagents{Idle, Forgot}`
  (`SubagentIdleLimit` 2h without a sign of life of its prompt's group:
  treated as stopped; past the latest `MaxStoppedSubagents` (64)
  stops, unless younger than `StopGrace` (10m): forgotten), run by the hooks' `pruneSubagents` at every prompt and
  turn end, with an `idleText` system message appended before the turn
  is saved. `taskStopped` and the idle stop clear an earlier run's
  `ReportBatch`; a hand-back (`Handback{AgentID, Report}`, its report
  in the event's `report`) is a short note only if the recorded report
  is its own. `Event.PromptID` (`prompt_id`, `MessageOptions.PromptID`,
  set on prompts, turn-opening notifications and a handover's prompt);
  `e.PromptEvent(thread, promptID)`; the hooks' `recoverSubagent`
  records a forgotten subagent again at its tool's start or end from
  the prompt its hook names; `ExpireSubagents`' `keep` callback (the
  hooks' `unrecoverable`) keeps the subagents whose launching message
  predates `prompt_id`; it may update the record it is given
  (`ExpiredSubagents.Updated`): the hooks save what they looked up
  there (`Subagent.Legacy`, `LegacyChecked` = the event looked up), so
  the thread's events (`readPromptIDs`, a var tests count) are read at
  most once per subagent (#97).
  Resumed subagents (#141): the hooks' `promptEvent(turn, s, thread,
  promptID)` resolves a prompt ID to the open turn's event (s's, same
  prompt) else `PromptEvent`. `subagentStart` re-keys a retained
  background or provisional record to the prompt its start names
  (`PromptID` and `Event` together; `NoTurn`, `Legacy`,
  `LegacyChecked` cleared; a `TopLevel` one becomes `Background`), and
  a start with no record falls back to `promptEvent` when
  `launcherEvent` finds none; a record taking `TakeForgotTopLevel` at
  a start is `Background`. Tools and stops never re-key.
  `recoverSubagent` resolves an open turn's prompt only for an ID in
  `forgot_top_level` (`Turn.ForgotTopLevelHas`, not consuming) or a
  `TopLevel` provisional record. Contract `Launched.Resumed`
  (`resumed`, only with `background`); Claude Code's `SendMessage`
  (`ResumeTool`) `PostToolUse` with `resumedAgentId` maps to it
  (`agentLaunched`), handled by `resumed`: a record with an event
  keeps it; a provisional one or none takes `promptEvent` of the tool's
  hook, else `launcherEvent`, else no turn (`NoTurn`), its held report
  dropped, `TopLevel` only from `forgot_top_level`. `toolEnd` runs it
  before closing the tool's window: a stop recorded before the window
  opened, or with no window, is undone, with the earlier run's
  `Report`/`ReportBatch`/`ReportSum`; a later one stays (a late
  result), and a report it then holds is recorded.
  `engine.Subagent.ResumedBy` (`resumed_by`) keeps the resuming call,
  so a replay of its end is a no-op. `eventPromptID` keeps a record's `PromptID` the one that
  goes with its event (the hook's prompt, the open turn's, or a
  subagent's credited to it). Tests: `resume_test.go`,
  `TestHandbackResumed` (retained and pruned).
  End signal (#98): the contract's `turn.end` takes `running_subagents`
  (`*[]string`; nil: the agent doesn't say), filled from Claude Code's
  `Stop` `background_tasks` (`runningSubagents`, `BackgroundTask`: a
  shape it doesn't know gives nil); `endedSubagents` (in `stop`, for a
  matching turn's end) marks stopped the running background subagents
  of the session under its lease with `Subagent.TopLevel` (set by
  `launched` when the launching tool's end names no subagent, or by a
  list naming it) that the list leaves out and that have no window open (`background_tasks_test.go`).
  `ExpireSubagents` remembers the forgotten `TopLevel` ones
  (`Turn.ForgotTopLevel`, `ForgotSubagent{ID, Session, Agent}`, the
  latest `MaxStoppedSubagents`); `Turn.TakeForgotTopLevel` gives the
  classification back to a subagent recorded again (`recoverSubagent`,
  a new record in `subagentStart` or `subagentStop`), and
  `RememberTopLevel` puts back one whose provisional record (a late
  stop no launch explains) `pruneSubagents` drops; `recoverSubagent`
  upgrades such a record when one of its tools names its prompt (#100).
  `status` lists running subagents and the last hour's stops, and
  counts the rest. `Session.LabelNext` (`label_next`): set at
  a session's first binding (`bind`, `bindShared`), consumed by its
  first prompt (or the handover); `fixLabel` drops a label taken from a
  hand-back or a notification (`generatedLabel`).
  `testdata/handback-handwritten.jsonl` is hand-written in 2.1.341's
  shape (no start or stop, a task notification after the hand-back),
  its prompts' text from the lead's recorded session;
  `testdata/handback.jsonl` (general-purpose, `Write`) and
  `handback-claude.jsonl` (claude, `Bash`) and `handback-resumed.jsonl`
  (resumed by `SendMessage` after its hand-back) are recorded from 2.1.351
  (#98: `claude -p` in a temporary repository with a temporary
  `$PAIRTREE_HOME` and `$PAIRTREE_HOOK_RECORD`; folders as `@CWD@`,
  transcript paths dropped). `handback_test.go`
  (`TestHandbackPayloads`, `TestHandbackRecorded`, `TestHandbackResumed`) and
  `opens_turn_test.go` replay them.
* `gitx.TopLevel(ctx, dir)`. CLI: `hook claude-code` (opens the store
  itself so it never fails), `session list [--all] [--here]|release`
  (`internal/cli/listing.go`: `shortIDs`, `homePath`, `cut`, `printable`; ended
  sessions older than `recentSessions`, 24h, hidden), `status` shows the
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
  hooks warn. Status lists `Conflicts` and `Unrecorded`
  (`classifyLocal`; `unrecordedHeld` for one checkout under its locks).
* Mount materializes conflicts (`Mounted.Conflicts`); `ErrConflicted` is
  gone.

Revert (issue 7), `internal/engine/revert.go`; CLI `thread revert`:

* `e.Revert(ctx, thread, RevertOptions{To *int64, Author})` →
  `RevertResult{Thread, Op, Target, Resumed, Abandoned, Captured, Edits
  (per worktree), Written, Failed, Event, System, Heads, Detached, Left}`.
  `To` nil resumes (`ErrNoRevert` without a plan; another target while one
  is unfinished is `ErrReverting`). Refusals: `ErrToolWindowOpen`
  (`openWindowsAdvice` explains an interrupted window: its limit or
  `session release`, not interrupting again),
  `ErrUnrecordedConflictWork`. Steps for tests (`Engine.step`, which now
  wraps a stop so callers that carry on past a failed sync stop on it,
  `isStopped`): `revert-plan`, `revert-reserve`, `revert-revoke`,
  `revert-turn`, `revert-capture`, `revert-restore`, `revert-restored`,
  `revert-writeback`, `revert-detach`, `revert-record`,
  `revert-unreserve`, `revert-clear`.
* `RevertPlan` (`revert.json`: `op`, `thread`, `target`, `heads`,
  `detach`, `left`, `epoch`, `author`, `batch`, `restored`, `failed`,
  `time`), `RevertPlanOf(thread)`. `revertLocks` = ThreadLocks plus every
  worktree the plan names (gone ones skipped) and their pending owner
  events' threads (and worktrees whose pending detach is the thread's,
  `pendingElsewhere`); a fresh revert records pending owner events first.
  `SyncOptions.Revert` (the op): `SyncHeld` refuses a reserved worktree,
  or one whose owner is reverting, unless the revert runs it
  (`checkSyncAllowed`); `watch` waits. Sync failures don't stop it: `Failed`, and a `system`
  event in the revert event's batch.
* `Worktree.ReservedBy` (`reserved_by`, the op; omitted when empty, so
  old documents read), `ErrReserved`, `CheckNotReserved(w)`: **issue 8's
  merge must call it for the worktree it merges into, and fork must
  call `CheckThreadSettled` on its source thread.**
  `CheckoutStatus.ReservedBy`; hooks deny tools in a reserved checkout and
  don't bind there.
* `OwnedAt(events, seq)` → the worktrees a thread owned after an event,
  with their heads (**issue 8's `fork --at` needs it**);
  `e.StateAt(wt, seq)` → the manifest after record `seq` (fork, diff and
  blame can use it). `revert` edits: one batch per worktree, `origin:
  revert`, the thread, the person. The `revert` event: `op`, `target`,
  `heads`, `detached`, `left`; `Visible` hides what it reverted.

Fork, diff and merge (issue 8), `internal/difftext`,
`internal/engine/fork.go`, `mergebase.go`, `worktree_merge.go`,
`diff.go`; CLI `internal/cli/merge.go` (`thread fork`, `worktree diff`,
`worktree merge`):

* `difftext`: `Lines`, `Diff(a, b []string) []Change{I1, I2, Del, Ins}`
  (Myers, linear space, a cost limit (`costLimit`) past which a box
  splits at the furthest point reached, then runs slid as `git diff
  --no-indent-heuristic` slides them; the tests compare with `git diff
  --no-index` exactly on a corpus and on shuffled distinct lines, and on
  repetitive files check the hunks apply and change no more lines),
  `Hunks(a, b, context) []Hunk{OldStart, OldLines, NewStart, NewLines,
  Section, Lines[]{Op, Text, NoNewline}}`, `Hunk.Header`, `WriteHunks`,
  `Unified(w, oldName, newName, a, b)` (binary: "Binary files … differ"),
  `IsBinary`. **Issue 9's blame** can replay a file's history with `Diff`
  over `Lines`.
* `e.ForkThread(ctx, T, ForkOptions{Name, At *int64, Author})` →
  `Forked{Thread, Events, Worktrees[]{From StateRef, Worktree}, Synced,
  Failed}`. `Thread.Parent{Thread, Event}`; each forked worktree has
  `ForkOrigin` = the parent worktree at its head then, `start.json` = that
  state in full (conflicts included), the parent's base commit, project,
  `included`. Copied events keep their numbers; forked worktrees in them
  become the fork's at seq 0 (`forkEvents`). Locks: `forkLocks`. Steps:
  `fork-start`, `fork-thread`, `fork-worktree`, `fork-events`.
* `MergeRecord{Seq, Batch, Kind: "merge", Time, Src StateRef, Base
  *MergeBase, Thread, Author}` closes a merge's batch in `edits.jsonl`;
  merge edits (`origin: merge`) carry `Src` (the source head), conflict
  edits don't. `MergeBase{Kind: state|commit|empty, State, Commit}`.
* The state DAG (`mergebase.go`): `e.newDAG()`, `dag.node(wt)`
  (`created`, `fork`, record `times`, `merges`), `ancestors(ref)` (per
  worktree, the highest sequence reached), `commonAncestor(a, b)`,
  `isAncestor(a, b)`. `e.FindMergeBase(ctx, dest, src, blobs)` → base,
  its manifest (conflicts in disk form), warnings; `reposWith` /
  `repoWith` find repositories holding commits (full history first,
  then shallow), `gitMergeBase`; `gitx.MergeBase`, `gitx.IsShallow`. **For issue 9's blame:**
  a worktree's history continues before its start in
  `ForkOrigin.Worktree` at `ForkOrigin.Seq`, and a line a `merge` edit
  took from the source continues in `Edit.Src.Worktree` at
  `Edit.Src.Seq`; tombstoned worktrees keep their logs, and `StateAt`
  works on them.
* `e.MergeWorktrees(ctx, src, dest, MergeOptions{Author, Agent})` →
  `WorktreeMerge{Src, Dest, Base, UpToDate, Synced, Batch, Edits,
  Record, Conflicts, Written, Failed, Warnings}`; `ErrMergeConflicted`;
  `mergeLocks`, `mergeable` (refuses tombstoned or reserved worktrees and
  owners being reverted or deleted). Sync failures are reported, not
  fatal, as in a revert. Steps: `merge-sync`, `merge-append`,
  `merge-writeback`.
* `e.DiffWorktree(ctx, ref, DiffOptions{Since *int64, Merge})` →
  `WorktreeDiff{Worktree, From, To DiffSide, Files []FileDiff{Path, From,
  Status, Old, New, Binary, Hunks, Conflict}, Conflicts, Merge}`;
  `WorktreeDiff.WriteText` writes Git's format (renames, modes, type
  changes as delete + add, quoted paths). With `Merge` it checks
  ancestry first, as the merge does: a source already in the head's
  history is `Merge.UpToDate`, conflicts or not.

Blame and commit tracking (issue 9), `internal/engine/blame.go`,
`commits.go`; `internal/gitx/history.go`; CLI `internal/cli/blame.go`:

* CLI `blame --why` (#137, `internal/cli/blame.go`): `blameRuns(ctx,
  res, events)` groups a result's adjacent lines by turn and author (or
  edit outside a turn, or commit) into `blameRun{First, Last, Who,
  Status, Thread, Event, Worktree, Seq, Commit, Why, More, Note}`,
  reading each thread's events once and a prompt once per run (the
  command's `events` asks `e.Thread` first: a deleted thread's log
  reads as empty, without an error); text output goes through
  `printable`; `excerpt` cuts a prompt to
  `whyLines` (3) lines of `whyWidth` (100); `writeBlameWhy` prints
  them; `--json` adds `runs`. The engine's blame is untouched. Test:
  `TestBlameWhyCLI` (a turn recorded through the hooks).
* `e.Blame(ctx, file, BlameOptions{Revision, Start, End})` →
  `BlameResult{Path, Dir, Checkout, Worktree, Seq, Revision, Lines,
  Warnings}`; `BlameLine{Line, Text, Status, Edit, Commit}` with
  `Status` `BlameRecorded` / `BlameGitOnly` / `BlameUnrecorded`,
  `BlameEdit{Worktree, Seq, Path, Line, Op, Origin, Author, Thread,
  Event, Time}`, `BlameCommit{Commit, Path, Line, Author, Time,
  Summary}`; `ErrBinary`. Internals: a `blamer` reads each worktree's
  log once (`e.readWorktreeLog` → `worktreeLog{w, start, recs[]{edit,
  merge, commit}, end, mergeSrc}`, reusable for anything that walks a
  log) and memoizes `at(wt, seq, path)` → `fileBlame{hash, lines,
  attrs}`; `carry(hash, lines, origin, sources...)` keeps a source's
  attribution for the lines a line diff matches; `source` gives a
  merge's `Src`, a merge conflict's record `Src`, a revert's `Src` (the
  state it restores: revert writes now carry it), or a resolution's
  conflict sides (`worktreeLog.resolved`, `creator`, `sides`; a side
  the resolution took whole, matched by its entry through
  `blamer.entryAt`, comes first); disk blame
  starts from `Synced.View()` (`conflictFile` for a side's subtree). Git-only lines get their commit from `git blame --contents`
  of the worktree's base commit. `blamer.event(ed, wt)`: the edit's
  `Event` (0 is none), else derived from the thread's events (the last
  user message before it, unless an agent message, a revert, or the
  worktree's attach or detach came between).
* `CommitRecord{Seq, Batch, Kind: "commit", Time, Commit, Checkout,
  Paths map[path]editSeq}`; `SyncHeld` calls `recordCommits` after its
  transactions (not for a revert's syncs; steps `commits-append`,
  `commits-save`); `Checkout.Commit` (omitted when empty) is the HEAD
  last looked at; `SyncResult.Commits`, `CommitsFailed` (the HEAD
  whose recording failed, so `watch` doesn't retry it alone); `maxNewCommits` (1000, a var
  for tests). `Engine.Fail` (exported, for tests in other packages
  too) injects a plain failure, handled as a real one, unlike
  `Engine.step`'s crashes; its one point is `commits` in
  `recordCommits`.
* `e.CommitIndex(ctx, project)` → `CommitIndex{Project, Commits
  map[sha][]CommitEntry{Commit, Worktree, Seq, Paths}, Added, Rebuilt,
  Warnings}` catches `projects/<id>/commits.jsonl` and
  `commits-index.json` (`commitsMarks{End, Worktrees{Seq, Offset}}`) up
  under the project lock, rebuilding them when they're missing, damaged
  or out of step (steps `commits-index-remove`, `-append`, `-marks`);
  `Sync` calls it after releasing its locks.
* store: `Log.ReadBatchesFrom(offset, fn)`. gitx: `HasCommits`,
  `RevList(tip, exclude, max)` → `[]Commit{ID, Parents}` oldest first,
  `CommitChanges(commits)` → `map[sha][]TreeChange` (one `diff-tree
  --stdin`), `FileAt(commit, path)`, `Blame(rev, path, contents)` →
  `[]BlameLine` (`--line-porcelain`). gittest's `Setup` and `Init`, and
  the engine tests' `newEngine`, take a `testing.TB` (benchmarks).

Hook core and contract (#52), `internal/hooks`: `contract.go`,
`hooks.go` + `session.go` (the core), `claudecode.go`, `event.go`,
`schema.json`; CLI `hook event [--schema]`:

* `Event` (the contract's fields, `V` = `ContractVersion`, event names
  `EventSessionStart` … `EventSubagentEnd`, outcomes, actors,
  `Launched`), `Event.Validate`, `Result{Deny, Context, Warning}`,
  `Schema` (embedded). An adapter's lazy fallback for a reply or report
  (Claude Code's transcript) is the unexported `Event.text`, resolved
  under the locks.
* `Adapter{Agent, Name, Match, AnyReplacement, ReplacesAny, Waits,
  SubagentOwnTurns, LegacyLauncher}`: `ClaudeCode`, `Codex`, and
  `Contract` for `hook event`
  (agent taken from the event, no matcher, takeover only on `clear`,
  `compact`, `new` with the process found). `ad.handle(ctx, eng, ev,
  opts, stderr)` runs the core. Process lookup: `Event.PID`, then
  `Options.FindAgent` (tests) or `$PAIRTREE_AGENT_PID`, then `Match`.
  **A new adapter** is a translation function like `ClaudeCodeEvent`
  plus an output writer like `claudeCodeOutput`, with golden tests in
  `testdata/golden/<agent>/` (`go test ./internal/hooks -update`).
* Turn matching (`matchesTurn`): a `turn.end`/`turn.aborted` with `turn`
  acts only on the open turn that prompt opened; a late one only appends
  its reply. Claude Code's `Stop` is sent without `turn`. Windows are
  keyed by `call` only.
* `Run` (claude-code), `RunCodex` and `RunEvent` (contract) append each payload to
  `$PAIRTREE_HOOK_RECORD` (`RecordEnv`). Contract fixtures:
  `testdata/event/*.jsonl` (`@write` lines), replayed by
  `env.replayEvents`; `env.event` runs one event.
* engine: `Author.Model` (+ `Author.String()`), `Event.Model`,
  `MessageOptions.Model`, `SyncOptions.Model`, `Session.Model`,
  `Subagent.Model` (a resume clears `ReportBatch`/`ReportSum`: a new
  run); `Turn.BackgroundFrom` also matches subagents without a prompt
  ID by their turn; `Window{Actor, Model, LaunchesSubagents, ParentCall,
  Turn}`, `ActorHuman`, `Window.IsAgent()`, `CommonModel`. A capture's
  author is the first open *agent* window's. Search: `model:TEXT`.

Codex integration (#53), `internal/hooks/codex.go`; CLI `hook codex`;
`integrations/codex/` (a local marketplace, `.codex-plugin/plugin.json`,
`hooks/hooks.json`, `scripts/pair-tree-hook`), packaged by the flake as
`share/pair-tree/codex`:

* `CodexAgent` (`codex`), `Codex` (the adapter: `ReplacesAny`, so a new
  session from the found process takes the lease from an idle one
  (`sessionBusy`: no open turn, no running subagent, no live window,
  interrupted ones included);
  `Waits` of 2s for `session.end` and `turn.aborted`;
  `SubagentOwnTurns`: launching tools' starts queue an `engine.Launch`
  in `Turn.Launches` (`liveLaunches`, `launchTurn`, `takeLaunch`,
  `startedLaunch`), and a `subagent.start` matching no turn takes one,
  credited to the turn the pending launches share, else to none
  (`engine.Subagent.NoTurn`; a report may then name no turn), else to
  the open turn; a launch from a tool in no turn, a no-turn
  subagent's, queues event -1, so its subagent is no-turn too, and
  `liveLaunches` reads a launch an older binary saved with event 0 as
  -1),
  `CodexInput`, `CodexEvent(in)` (the mapping in DESIGN.md, "Codex
  integration"; `PermissionRequest` → nil), `RunCodex` (records
  `$PAIRTREE_HOOK_RECORD`; `{}` for `Stop`, `SubagentStop` and
  `Interrupt` even without PairDB, nothing for `SessionEnd`),
  `codexOutput`. Interrupt is `turn.aborted` with the contract's new
  `running`: the turn closes and the session's windows become
  `engine.Window.Interrupted` (not a running subagent's), which a
  turn's end doesn't abandon; while one is open, hook syncs
  (`syncThread`) and captures (`engine.Closing.NoTurn`) record as
  `unknown`, in no turn.
  `proc.IsCodex` (the native `codex`, not its
  `codex-*` helpers). The Claude Code adapter's `SessionEndWait` became
  `Waits` (same one second).
* Fixtures (Codex 0.174.0, redacted: `@CWD@`, `@CODEX_HOME@`,
  `@REDACTED@`): `testdata/codex/{exec,subagent,interrupt,new-session,
  failed-patch}.jsonl` with `@write` lines, replayed by
  `env.replayCodex`; goldens in `testdata/golden/codex/`.

pi extension (#54), `integrations/pi/` (TypeScript, no dependencies;
`index.ts` is the entry pi loads, `extension.ts` the mapping, `hook.ts`
runs `pair-tree hook event`), packaged by the flake as
`share/pair-tree/pi` (its `hook.ts` names the package's binary):

* `pairtree(pi, Options{env, localBash, timeoutMs, endTimeoutMs,
  checkTimeoutMs, pid})` registers the handlers (mapping in DESIGN.md,
  "pi integration"). Events go one at a time through a queue; every
  handler is wrapped in `guard` (a failure warns, never throws), and only
  a result's `deny` blocks (`tool_call`, and the person's `!` commands,
  bracketed as `human` tools through `localBash(shellPath)`, with
  `shellPathOf(pi)`). `recorded(ctx)` asks `pair-tree --json session
  list` whether the session has a live lease held by this process (for
  `/tree`'s confirmation and cancelling `/fork` and `/clone`). Tool
  events name the model of the assistant message that made the call
  (`callModels`, `modelOf`). `session.end` is left running after
  `endTimeoutMs` only on quit. `sessionKey`, `modelName` (`provider/id`),
  `textOf`, `lastReply`, `describeEntry` are exported for tests.
* `hook.ts`: `findBinary(env)` (`$PAIRTREE_BIN`, the packaged binary,
  `PATH`, `$GOBIN`, `$GOPATH/bin`, `~/go/bin`), `run` (never rejects; its
  own process group; kills the group at the timeout, or leaves it
  running with `leaveRunning`), `sendEvent` → `Outcome{result, stderr,
  error}` (a run that exits nonzero is an error, its output ignored).
* Tests (`node --test test/*.test.ts`, Node 24 strips the types):
  `test/extension.test.ts` with a `MockPi` and `test/stub.ts`, a stub
  `pair-tree` (`STUB_MODE` ok/fail/garbage/hang, `STUB_RESULTS`,
  `STUB_SESSIONS`, `STUB_DELAY_MS`, `STUB_EXIT`). `scripts/link-pi [DIR]` links a pi's packages into
  `node_modules/` (ignored) for `tsc -p .`. `test/live.sh [PI]` is the
  live check: a real pi, offline, with `test/faux-provider.ts` (a
  scripted `faux/faux-1` model) and `test/live-rpc.ts` (RPC mode); it
  runs in `checks.pi`. Go: `internal/hooks/pi_test.go` replays
  `testdata/event/pi-1.8.0-rpc.jsonl`, events the extension sent from
  pi 1.8.0.

Antigravity integration (#55), `internal/hooks/antigravity.go`; CLI
`hook antigravity`; `integrations/antigravity/` (`plugin.json`,
`hooks.json` at the top, where Antigravity reads a native plugin's
hooks, `scripts/pair-tree-hook`, which still answers without the
binary), packaged by the flake as `share/pair-tree/antigravity`:

* `AntigravityAgent` (`antigravity`), `Antigravity` (the adapter:
  `ReplacesAny`, `proc.IsAntigravity`), `AntigravityInput` (camelCase),
  `AntigravityEvent(in, warn)` (the mapping in DESIGN.md, "Antigravity
  integration": a `PreInvocation` with `invocationNum` 0 is a `prompt`
  only if transcript step `initialNumSteps-1` is a `USER_INPUT`
  (`AntigravityUserInputAt`), its index the `turn`; `Stop` → `turn.end`
  with the reply from the transcript (`AntigravityReply`), `running`
  when `fullyIdle` is false, `turn.aborted` for `USER_CANCELED`;
  `invoke_subagent`'s `tool.end` says `running`), `RunAntigravity`
  (always prints JSON: `antigravityOutput`, `AntigravityOutput`,
  `{"decision":"allow"}` for `PreToolUse`, context and warnings as an
  injected system message, warning in `metadata.user_markdown`).
  Subagents aren't recorded as such (their hooks don't name their
  parent): their sessions are refused, and their edits credited through
  the launching tool's background window.
* Contract: `tool.end` and `turn.end` take `running`;
  `engine.Window.Background` (`background`): a window a turn's end and
  the next prompt don't abandon; its `tool.end` credits the turn it
  opened in; the session's next `turn.end` without `running` closes it
  after syncing as the agent (`handler.runOn`, `keepInBackground`,
  `endBackground`). `status` says so.
* Fixtures (agy 1.5.21, redacted: `@CWD@`, `@BRAIN@`, `@TRANSCRIPTS@`):
  `testdata/antigravity/{print,session,clear,revoked,after-revert,
  interrupt,background}.jsonl` with `@write` and `{"@transcript": ID,
  "lines": N}` lines, the scrubbed transcripts in
  `testdata/antigravity/transcripts/`, replayed by
  `env.replayAntigravity`; goldens in `testdata/golden/antigravity/`.

Rewritten commits (#20), `internal/engine/rewrite.go`,
`commit_alias.go`; CLI `internal/cli/commit.go` (`commit alias --from
RANGE --to REV`, `commit alias list|remove`); DESIGN.md, "Rewritten
commits":

* `blamer.revision` now goes through `revLines(commit, path, depth)`
  (git blame, memoized per commit and path, a loop gives nothing) and
  `commitFile(commit, path, depth)`: the commit's alias (`aliasFile`,
  decides alone), else its exact record (`commitVersion(…, true)`),
  else `inferredFile` (`rewrites(c)` → `[]rewriteSource{tip, lines}`,
  memoized, nothing stored) overlaid on the nearest snapshot
  (`commitVersion(…, false)`). `BlameCommit.Followed`
  (`BlameFollow{Commit, How}`: `FollowInferred` / `FollowAlias`).
  `blamer.repo`/`idx`/`aliases` are set by `revision`.
* Correspondence: `lineHunks` (`difftext.Diff` changes with 3 lines of
  context, `rewriteContext`), `occursOnce` (a change's window must be
  unique in its old version when the old blobs differ; same old blob:
  same position), `blamer.correspond(repo, src, dst, strict)` →
  per-path `lineMap` (dest line → source tip line); strict for
  inference, partial (each change paired with its one match, in any
  order) for aliases. Inference candidates: indexed commits the repo
  holds (`rewriteFinder`), not ancestors of C's parent
  (`RevListAll`), not newer than C plus `rewriteSlack`; rebase pairs
  `(T^, T)`, squash pairs `(merge base, T)` when unique; more than
  `maxRewriteChecks` (50) after the shortlist abstains; vars for tests:
  `maxFollowDepth`, `maxRewriteUnique`.
* `CommitAlias{Kind alias|unalias, Batch, To, From, Base, Time, Author,
  Paths map[path][]AliasSpan{Line, N, Commit, Path, SrcLine, Hash,
  Worktree, Seq}}` in `projects/<id>/commit-aliases.jsonl`
  (`CommitAliasesLog`, appended under the project lock; not a cache,
  untouched by index rebuilds; no GC roots). Spans are bound to the
  record they were verified through (`bindLine`, earliest edit wins;
  `spanLine` → `recordLine` checks the hash). `e.AddCommitAlias(ctx,
  dir, CommitAliasOptions{From, To, Author})` → `CommitAliasAdded{…,
  Lines, Resolved, Replaced}` (`ErrAliasNoMatch`,
  `ErrAliasUnrecorded`), `e.CommitAliases(ctx, dir)` →
  `[]CommitAliasStatus{Alias, Lines, Unresolved}`,
  `e.RemoveCommitAlias(ctx, dir, to)` (`ErrNoAlias`); steps
  `commit-alias-append`, `commit-unalias-append`. `projectOfRepo`
  finds a folder's project as blame does.
* gitx: `CommitInfo(oids)` → `CommitMeta{Parents, CommitTime}`,
  `RevListAll(tips, exclude, max)`, `MergeBases`, `TreeDiff(from, to)`;
  `BlameLine.CommitTime`.
* Pull requests (#77), `internal/ghx` (`Exec`, the `Runner` that runs
  `gh` with prompts and colour off and `GH_REPO`/`GH_HOST` dropped;
  `GetPullRequest`, `PullRequestCommits` (`gh api --paginate`, read as a
  stream of arrays), `ParseRef`, `ParseRepository`, `RepositoryOfURL`;
  `ErrNoGH`, `ErrNotLoggedIn` (exit 4 or HTTP 401), `ErrNotFound`),
  `internal/engine/pull_request.go`: `e.AliasPullRequest(ctx, dir,
  PullRequestAliasOptions{PR, Author, AllRebased})` →
  `PullRequestAlias{…, Method (PRSquash|PRRebase|PRMerge|PRNone),
  Aliases, Skipped, Suggested}`; `githubRepos` (remotes by canonical
  URL), `rebasePairs` (metadata, committer and `rebaseWindow` checks),
  `squashSource` (strict `correspond`), `PRCommitsMissingError` (the
  `git fetch` commands), `ErrUnsafeHistory` (shallow, partial clone).
  `AddCommitAlias` is now `planAlias(ctx, b, aliasSource, author)` plus
  `appendAliases(ctx, project, planned, check)` (one batch; several
  records per batch for `--all-rebased`); `aliasBlamer`. `Engine.gh`
  (unexported) answers for GitHub in tests (`fakeGH`); ghx and CLI tests
  put a shell-script `gh` first on `PATH`. gitx: `RawCommits`
  (`RawCommit{Parents, Author, Committer, Message}`, `Ident`),
  `IsPartialClone`, `IsAncestor`; `gitx.WithoutReplacements` also turns
  grafts off (`GIT_GRAFT_FILE` = `gitx.NoGraftFile`), and a Git that
  names another grafts file refuses unless nothing or an empty regular
  file is there (`graftFileProblem`, #111, #112; tested with a
  wrapper `git` that drops the variable). CLI `commit alias
  --github PR [--all-rebased]`.

Project joins (#106), `internal/engine/project_join.go`; store
`JoinedPath`, `JoinPendingPath`, `ErrJoinPending`, `SetJoining`; CLI
`internal/cli/project.go` (`project join [A B] [--clone DIR]
[--dry-run]`, `project list`); DESIGN.md, "Joining two projects":

* `e.JoinProjects(ctx, ProjectJoinOptions{A, B, Clone, DryRun})` →
  `ProjectJoin{Dropped, Survivor, Evidence (canonical|clone|redirect),
  Resumed, Worktrees, AliasBatches, AliasSkipped, Overlaps, Records,
  Remotes []JoinRemote, Auto}`; both IDs empty finishes an interrupted
  join (`ErrNoJoin`). `joinPair` decides eligibility and the survivor
  (canonically identified, else the smaller ID; an existing redirect
  fixes it); `ErrNotJoinable`, `ErrJoinRefused` (a restricted list with
  exactly one of the two, a live push intent on a remote whose list
  changes, one automatic mapping only or two that differ:
  `sameMapping`). `planJoin` → `joinJournal` (`join-pending.json`: the
  redirect, worktrees, alias batches `joinBatch{Source, Identity, New}`,
  record files, lists before/after, the mapping), written before the
  first change; `joinApply` (aliases under the survivor's project lock,
  identity kept with `movedAlias`; redirect; worktrees and adopt and
  workspace records through `setProjectField`; survivor's root and
  commit index; lists), `joinAuto` (under `LockAutoState`, guard
  released), `joinRemove` (the dropped folder, then the journal). Steps:
  `join-journal`, `join-aliases`, `join-alias-append`, `join-redirect`,
  `join-worktree` (each), `join-records`, `join-index`, `join-remotes`,
  `join-auto`, `join-remove`, `join-clear`. Locks: `LockAuto`, every
  remote's (`lockAllRemotes`), the guard exclusive.
* **The gate:** while `join-pending.json` exists every lock set, the
  guard alone, `LockRemote`, `LockAuto` and `LockAutoState` fail with
  `store.ErrJoinPending` (`checkJoinPending`, `gated`), except on the
  handle that joins (`SetJoining`); hooks deny tools with the advice.
* **Redirects:** `joined/<id>.json` (`Redirect{ID, Into, IdentityKind,
  Identity, Time, Aliases}`; `Aliases` = the dropped alias log's batch
  IDs consumed), `e.redirects()` → `redirects` (`resolve`,
  `resolveList`), `e.Redirects()`, `e.ResolveProject(id)`.
  **Wherever a project ID is compared or looked up, read it through
  them:** `lookupProject` (`derived`, `Member`, `choose`; a dropped
  project that came back is no candidate), `e.Remote` (a list's
  entries; `remoteRaw` is the file as written), `localDB.joined` /
  `projectOf` (scope, push and pull selections, `projectOfWorktree`,
  `checkAllowed`), the CLI's `projectRef` (`rawProjectRef` for `project
  join`). A list is resolved and saved holding the blob guard
  (`RemoteAddWith`, `RemoteProjects`).
* Pull: `localDB.refersProject` (a worktree here whose remote document
  still names the dropped project needs nothing), `localDB.returned`
  (dropped projects whose remote alias log has batches the redirect
  doesn't list: a whole pull, and a pull of the survivor's aliases,
  import them again; a selection of the survivor takes them, and the
  dropped projects here again, as roots: `localDB.droppedInto`);
  `ProjectDuplicate.Joined`. `e.operationalProject(id)` (automatic
  dispatch and status of a checkout still under a dropped ID use the
  survivor's mapping). `e.ListProjects()` →
  `ProjectList{Projects []ProjectInfo, Redirects, Joining}`.
* Tests: `project_join_test.go` (`duplicate`: a machine with the old
  spelling's project and the canonical one; `startIn`, `stepAt`; every
  step interrupted and finished from another handle, survivors,
  clone evidence, refusals, two machines on a folder remote and the GCS
  fake with a restricted list, a dropped project coming back by an
  alias and by a worktree), `TestProjectJoinCLI`,
  `TestEventJoinPending`.

Published joins (#117), `internal/engine/remote_join.go`; CLI `remote
publish-join NAME DROPPED SURVIVOR [DROPPED SURVIVOR]… [--dry-run]
[--jobs N]` (`internal/cli/remote.go`); DESIGN.md, "Publishing a join":

* Format 5 (`RemoteFormat5`): `generation.Join` (`genJoin{From, Into,
  IdentityKind, Identity, Aliases *logPos}`) with at most the
  survivor's alias log extension. `remoteView.applyJoin` (before the
  generation's logs): the dropped project's doc and alias log leave
  the state, every worktree doc naming it (tombstones' too, on copies)
  names the survivor, earlier joins into it are flattened;
  `remoteView.Joined` (`map[dropped]*viewJoin{Into, IdentityKind,
  Identity, Gen}`), `Format5` (the first join's generation),
  `joinedSound`. `apply` refuses a later generation naming the dropped
  project, its alias log or a worktree under it, and after `Format5`
  wants compaction generations of format 5 (`ckptFormat`); the
  checkpoint's state carries `format5` and `joined` (`ckptJoin`,
  omitted when unset, so `TestCheckpointEncoding` keeps its bytes); a
  view past it is cached only as `view-5.json` (`remoteView5File`).
* `e.RemotePublishJoin(ctx, name, dropped, survivor,
  RemotePublishJoinOptions{DryRun, Jobs})` → `RemoteJoinPublished{…,
  Already, Read, Gen, Worktrees, AliasBatches, AliasSkipped}` under the
  remote's lock (no pull journal, `finishPush` first): `publishJoin`
  checks the redirect, `hereUnder` (nothing here under the dropped
  ID), the remote's other unapplied joins, the list, the survivor's
  doc and that its alias log there is this machine's batch for batch;
  stages the dropped log's batches the redirect hasn't consumed and
  uploads those whose identity the survivor's log lacks under new IDs
  (`movedAlias`, `encodeBatch`); saves `read`, the push intent
  (`pushIntent.Moved`: the worktree keys whose agreed `project`
  moves), creates the generation (a lost number starts over,
  `maxJoinRaces` 8), then the receipt. `advanceReceipt(rec, g, digest,
  moved)`: a join generation moves only `read`, and the agreed
  `project` of `moved`. Steps `remote-join-objects`, `-intent`, `-gen`,
  `-receipt`; `finishPush` settles the intent like a push's.
  `e.RemotePublishJoins(ctx, name, []JoinPair{Dropped, Survivor},
  opts)` → `RemoteJoinsPublished{Published, Stopped, Left}`: checks
  every pair against the redirects here and `hereUnder` first, then
  calls `RemotePublishJoin` for each in order and stops at the first
  error, **returning the result with the error** (what was published,
  the pair that stopped as `JoinStopped{JoinPair, State, Gen}`, the
  pairs not tried). `publishJoin` wraps every error from saving the
  intent on in `*JoinPublishStopped{…, Gen, State}` (`JoinNotPublished`,
  `JoinPublished` once `createGen` succeeded, `JoinMaybePublished` when
  `createGen` itself failed; `Unwrap` keeps `errors.Is` working), and
  `RemotePublishJoin` a `finishPush` error in `*PushUnsettled` (the
  batch then sets `Unsettled` and no `Stopped`: not that pair's). The
  CLI prints both, and as JSON several pairs always print the batch
  result, one pair alone `RemoteJoinPublished` (nothing on an error). `publishJoin`
  refuses a pair whose dropped project the remote joined into one this
  machine joined further, naming the pair to publish instead.
* Applying: `e.remoteJoins(view)` → `[]RemoteJoin{Dropped, Into, Gen,
  Applied}` (applied: a redirect here, both lead to one project,
  nothing here under the dropped ID), `unappliedJoins`,
  `transferProjects(db, view, c, sel, allow, more)` (the projects a
  transfer may write, raw and through redirects; all for an
  unrestricted whole one), `relevantJoins`. `pullFrom` returns
  `*joinsNeeded` (after saving `read` and the view, `upToDate`) when a
  relevant join is unapplied; `RemotePull` (now a loop around
  `remotePull`, `maxJoinRounds`) runs `applyRemoteJoins` (one join per
  pass, chains wait, `ErrJoinConflict` when nothing is applicable),
  resolves the selection again and pulls again; an automatic pull
  returns `ErrJoinUnapplied` (`classifyOutcome`: skipped), a dry run
  the join's dry run (`PullResult.JoinFirst`). It first finishes a
  join journal a pull started (`joinJournal.Remote`).
  `PullResult.Joined`, `JoinsLeft` (unapplied, irrelevant),
  `RemoteRefusal.Joins` (with a crossing or out-of-scope refusal).
  `JoinProjects` with `ProjectJoinOptions.Remote`: `joinPairRemote` →
  `remoteJoinEvidence` (the cached view at the receipt's `read`, under
  the join's locks; the direction is the remote's), evidence
  `"remote"`; a project missing here is synthesized, the survivor's
  `project.json` written from the remote's doc (`joinJournal.Install`,
  step `join-install`). Push refuses relevant unapplied joins
  (`unappliedAdvice`), checked for the selection and again for what it
  publishes.
* `mismatch` (applying a delete) compares a proof's `project` through
  the redirects. `RemoteStatusResult.Joins` / `Unpublished`.
* Tests: `remote_join_test.go` (`joinedScene`, `plainJoin`,
  `publishJoin`, `writeRedirect`; folder and GCS fake: a round trip
  with a fresh machine ending with one project, the generation moving
  worktrees and agreed values, every publication step interrupted and
  finished by a publication, a push, a pull, and behind a compaction,
  every step of the join a pull applies interrupted, a lost race,
  chains and conflicts, consent, irrelevant joins, a project that came
  back, automatic transfers, compaction and gc, apply rules and
  damage), `TestRemotePublishJoinCLI`; `remote_joins_test.go`
  (`threeSpellings`; several pairs on both backends, the checks before
  anything is published (a project that came back included), a second
  pair that needs a pull first, each step of a later pair interrupted,
  its state reported, and finished by the same run again, a chain), `TestRemotePublishJoinsCLI`.
* **A join the worker applies** (#121; DESIGN.md, "Applying a join in
  an automatic pull"). `runTransfer` gives a fetch's pull of one
  project `AutoConsent.join` (`autoJoin{project, req, guardWait}`);
  `pullFrom` then saves what it read before returning `*joinsNeeded`,
  and `RemotePull` calls `applyRemoteJoins(…, auto)`, which applies one
  join (`ProjectJoinOptions.auto`) and stops; the pull returns
  `*autoJoined` as its error, `runTransfer` the outcome `AutoJoined`,
  and `autoTransfer` records nothing (**the join wrote the survivor's
  state; the request's project may be gone**). With `auto`,
  `JoinProjects` doesn't take `LockAuto`, bounds its first wait for the
  guard, and `planJoin` adds `autoJoinable` (the pull's project is one
  of the two; its mapping is the request's, pulls, isn't `PullAll`,
  names this remote, `AutoUsable`: else `ErrAutoStale`) and reads the
  mapping rule strictly (both nil: stale; a project that came back:
  `autoManual`, wrapping `ErrJoinUnapplied`). The journal gets `Worker`
  and `Continue *AutoRequest`; `joinAuto` writes the survivor's state
  (`Pull: Continue`, `LastPull` `AutoJoined`) **before** the mapping
  (step `join-auto-state`). `classifyOutcome` skips
  `ErrPushIntentHere`; `retryable` is false for `ErrJoinRefused` and
  `ErrJoinConflict` (failed, request dropped). Recovery:
  `e.recoverAuto` is the store's `PullRecovery` now (`recoverAutoJoin`,
  then `recoverAutoPull`), and `store.Lock`, `LockExclusive` and
  `LockGCExclusive` call it for `ErrJoinPending` too
  (`journalPending`); `recoverAutoJoin` finishes only a `Worker`
  journal (`ProjectJoinOptions.worker`), waits `autoJoinWait` while the
  worker's lock is held (`errAutoBusy`), and `AutoRun` calls it
  whenever `LockAuto` returns `ErrJoinPending`, then takes the lock
  again. `applyRemoteJoins` with `auto` passes over joins of two other
  projects (`others`; nothing else to apply: `autoManual`). Tests: `remote_join_auto_test.go` (`publishedScene`,
  `askPull`, `checkAutoJoined`; both projects' pulls, a chain, every
  refusal and skip, every step interrupted and finished by the next
  worker or by a lock, a worker still running, a person's journal left
  alone).

jj checkouts (#18), `internal/engine/jj.go`; `internal/jjx`:

* A managed mount of a project with a top-level `.jj` folder runs
  `jjFor(ctx, proj, files, base)` (jj on PATH, `jjx.MinVersion` 0.38.0,
  `jj git root` = the project's `gitx.CommonDir`, no `.jj` in the head
  or the base commit's top level (`gitx.TopLevelNames`); else a warning
  and plain Git), then after `link` (step `jj`) `e.setupJJ`: `/.jj/` in
  the clone's info/exclude (`ensureExcluded`), `jj git init --colocate`
  with `--config` overrides (project identity, `local` auto-tracked,
  every other remote `"~*"`, `git.auto-local-bookmark=false`), and each
  of `jjCarried` the project lists (`ConfigListed`, not defaults) set
  with `config set --repo` (step `jj-config`; a `trunk()` that doesn't
  resolve is unset with a warning). jj's init warnings are mount
  warnings (`jjx.Warnings`). After the rename, `jj root` in the checkout
  refreshes jj's config record. `Mounted.JJ`. Project-side jj calls
  pass `--ignore-working-copy`; values go through `jjx.TOMLString`.
  `findJJ` is a var for tests.
* `.jj` is reserved: `IsJJ(p)` (top-level, any case) is part of
  `IsGenerated`, so create, scan, writeback, status, include, blame and
  rescues skip it; `SkipJJ`; `.pairtree/linked` refuses it.
* Tests: `gittest.Setup` points `JJ_CONFIG` and `XDG_CONFIG_HOME` at a
  temp folder; `gittest.RequireJJ(t)` (temp `HOME` too, a user config
  `gittest.JJConfig`, returns its path) skips without jj unless
  `PAIRTREE_TEST_JJ=1` (set in the flake's test check and CI, which
  installs jj with Homebrew); `gittest.JJ(t, dir, args...)`. Stub-jj
  tests use `onlyGitOnPath` in `jj_test.go`.

Garbage collection (#14), `internal/engine/gc.go`; CLI `internal/cli/gc.go`
(`gc [--dry-run] [--grace DUR] [--wait DUR] [--json]`):

* `e.GC(ctx, GCOptions{DryRun, Grace, Wait})` → `GCResult{Worktrees,
  Tombstones, Checkouts, PendingSyncs, Blobs, Referenced, Removed,
  RemovedBytes, KeptByGrace, TempRemoved, Missing []MissingBlob,
  Warnings, Remarked, Locked}` (returned with the error too);
  `ErrGCBusy`, `ErrGCDamaged` (nothing deleted). DESIGN.md, "Garbage
  collection", has the roots and steps. A `gcMarker` (`markAll`, called
  again to catch up: worktree documents again, logs from the offset
  it stopped at, checkout records whose `fileStatOf` identity changed or was
  racy) marks `gcKey`s with `gcRequired` or `gcStat`, replaying each log onto `start.json` (`readStart`, `readHistory`; a catch-up applies only the new tail to `gcWorktree.state`) and comparing a `head.json` at its end; `check` refuses
  what shows lost records (a `head.json`, a checkout's `synced.seq`, a
  fork origin or merge `src` past a log's end; a folder without
  `worktree.json` that has a log, a head past 0, or is named); a marked
  blob missing from `listBlobs` makes a fresh marker under the guard
  (`want`/`found` record its sources). Steps: `gc-marked`, `gc-locked`,
  `gc-caught-up`, `gc-synced`, `gc-swept-one`.
* **A new persisted field holding an `Entry`, `Manifest` or `FileStat`**
  fails `TestGCRootCoverage`: make the marker read it (or say why not)
  and list it there.
* A stat cache hit whose blob is missing is a miss (`cachedBlob`), and
  the no-op sync commits its blobs before saving a stat cache.
  `worktree diff` stores nothing (`NewMemoryBlobs`; type changes are
  diffed up front, so `WriteText(w)` reads no blob); `NewMerger(nil, …)`
  keeps its results in memory.

Cloned files (#17), `internal/engine/clone.go`, `clone_linux.go`,
`clone_darwin.go`; DESIGN.md, "Cloned files":

* `mountManaged` makes a `cloner` (`e.newCloner(w, projDir, files,
  umasked)`: sources by hash from the `Synced.Manifest` of registered,
  settled checkouts of the worktree, its `ForkOrigin` chain, the project
  folder's worktree and the project's others) and passes it to
  `materialize`, which tries `tree.cloneEntry` for files that aren't
  conflicts' disk forms before writing the blob. `cloneMinSize` (64 KiB,
  a var), `HasBlob` first, the source opened through a no-follow
  `dirTree`, the clone kept only once `checkClone` hashes it right;
  per-device give-up on `EXDEV`/`EOPNOTSUPP`/`ENOTSUP`, off on `ENOSYS`.
  `cloneFile`: `FICLONE` into a file created as `writeEntry` does
  (Linux), `fclonefileat` then flags, extended attributes, mode and times
  normalized (macOS; `afterFlagCheck` is its test hook).
  `Engine.clone` (unexported) replaces it in tests; `Mounted.Cloned`;
  `PAIRTREE_NO_REFLINK=1` (`NoReflinkEnv`) turns it off.
* Tests: `clone_test.go` (a fake cloner on any file system), and
  `TestMountClonesForReal`, which skips where the file system can't clone
  unless `PAIRTREE_TEST_COW=1` (macOS CI sets it), with
  `PAIRTREE_TEST_COW_DIR` for a local reflink folder (a ZFS dataset with
  block cloning works).

Workspaces (#68), `internal/engine/workspace.go`; `gitx/worktree.go`;
`jjx` (workspaces); CLI `internal/cli/workspace.go` (`workspace
add|remove`); hooks' `refuse`, `sharedDenied`, `displacedDenied`
(`internal/hooks/session.go`):

* `e.WorkspaceAdd(ctx, WorkspaceAddOptions{Dir, Name, Target, Revision,
  Git, OnPath})` → `WorkspaceAdded`; `e.ResolveWorkspace(ctx, target,
  cwd)`, `e.WorkspaceRemove(ctx, path, WorkspaceRemoveOptions{Force,
  Cwd})` → `WorkspaceRemoved{…, Dropped}`. A record
  `workspaces/<folder-key>.json` (`workspaceRecord`, `store.WorkspacePath`)
  with `op` add (phases "", `creating`, `created`) or remove (token file
  `.pairtree/staging/remove-<token>` first, then phases `unlisted`,
  `staged`, `forgotten`) makes each retryable. Steps: `workspace-record`,
  `-create`, `-created`, `-adopt`, `-done`; `workspace-token`,
  `-remove-record`, `-project` (moves a legacy project root off the
  folder, `moveProjectRoot`), `-unlist`, `-unrecord`, `-stage`, `-staged`,
  `-forget`, `-delete`, `-removed`. `checkNotRemoving` (adopt, mount
  `--existing-checkout`) refuses a folder being removed
  (`ErrWorkspaceRemoving`) or half made (`ErrWorkspaceHalfMade`).
  `removeGitAdmin(admin, op, id, path)` moves a registration aside per
  operation (`gitAside`: `.pairtree-aside-<op>-<name>`) and deletes a
  proved one from `gitDeleting` (`.pairtree-delete-<op>-<name>`,
  `finishDeleting` on retry); an older version's
  `.pairtree-forget-<name>` is deleted only if meant, other operations'
  asides never touched. A resumed add picks its VCS from the record
  before resolving `--revision`, and runs jj in the source folder if it
  is a jj workspace, else in `rec.Main`;
  `register` refuses a checkout inside a folder being removed
  (`checkNoRemoveAbove`), and remove checks for nested checkouts last
  under every worktree's lock (`checkNoNestedLocked`). `hasRemoveToken`
  and `deleteStaged` follow no symbolic link (folder descriptors).
  `AdoptFolder` = folder lock + `adoptHeld`; `settleHeld`.
* `ProjectRoot(ctx, repo)`: a linked worktree's project folder and
  identity are its main working copy's (`gitx.MainWorkTree`), and
  `projectFolder` mounts managed checkouts there. `localStatus` is
  `Status`'s per-checkout part.
* gitx: `Worktrees`, `MainWorkTree`, `AddWorktree`, `RemoveWorktree`,
  `StatusPorcelain`, `IgnoredFiles` (`--ignored=matching`),
  `ReachableFromRef`, `GitDirFile`. jjx: `MinWorkspaceVersion` (0.46),
  `Commits`, `Empty`, `Workspaces`, `AddWorkspace` (`--colocate`),
  `ForgetWorkspace`.
* `Session.Shared` (`with`, `agent`, `thread`, `checkout`, `pid`,
  `start`, `time`), cleared by `SaveSession` whenever a lease is set;
  `SharedLive`; `CheckoutStatus.Shared`. `Settings.SharedCheckout`
  (`DenyShared`: `warn` | `deny`). The refusal names `pair-tree
  workspace add`; a same-process session while the holder has a
  `LaunchesSubagents` window open (Antigravity's subagents) isn't marked.

Guest checkouts (#67), `internal/engine/guest.go`, `guest_join.go`;
`internal/hooks/guest.go`; CLI `session join|leave`
(`internal/cli/hook.go`); DESIGN.md, "Guest checkouts":

* Contract: `Event.Paths` (absolute) and `Event.Scoped` on `tool.start`
  and `tool.end` (`Validate` checks both). Adapters fill them:
  `claudeCodePaths` (`Write`, `Edit`, `MultiEdit`, `NotebookEdit`;
  readers scoped with none), `codexPaths` (`apply_patch`'s `*** Add/
  Update/Delete File:` and `*** Move to:` lines), `antigravityTool`
  (file tools' `Path`/`TargetFile`, `read_file`, `run_command`'s `Cwd`),
  pi's `scopeOf` (`write`, `edit`; readers), kept per call for
  `tool.end` (`callScopes`). The translation goldens use `/@CWD@` as the
  folder so relative paths resolve, written back as `@CWD@`.
* `worktrees/<wt>/guests.json` = `Guests{Windows map[key]GuestWindow,
  Suspects map[key]Suspect, Dirty []checkout}` (`e.Guests`,
  `saveGuestsHeld` under the worktree lock; removed when empty; no
  blobs, so gc ignores it). Key `GuestKey(checkout, agent, session,
  call)`. `GuestWindow{Checkout, Thread, Session, Agent, Call, Lease,
  Actor, Model, Turn, Opened}`; its session's own `Window.Guests`
  (`[]GuestRef{Worktree, Checkout}`) is written first. `guestStatus`
  judges a guest window by that window (gone or abandoned: abandoned).
  `Window.PID`/`Start` record the lease's process at open.
* Suspects (`Suspect{…, Lease, Since, Guests}`): an abandoned agent
  window whose recorded process still runs, unless abandoned by a
  turn's end (`reasonTurnEnded`; a next prompt uses
  `CloseReplacedHeld`, `reasonTurnReplaced`, which leaves suspects).
  Owner suspects in `Turn.Suspects` (dropped by `SyncThreadHeld` only
  after every checkout synced), guest ones in `guests.json` (retired
  into `Dirty`). A late `tool.end` without `running` clears its own
  (`ClearSuspectHeld`). `Turn.Settled` remembers the last 64
  `agent/session/call`s whose guest windows settled (`GuestSettled`,
  `MarkGuestSettledHeld`), so a repeated end syncs no guest target;
  an end that failed some targets is kept in `Turn.Unsettled` with them
  instead (`UnsettledCall`, `GuestUnsettled`; `MarkGuestSettledHeld`'s
  `failed`), which a retried end settles and locks (`guestKeys`, by the
  full `agent/session/call`); **never cut by a count: only a retry or
  `pruneSuspects` (its lease's process gone, judged by the session's
  lease now while it is the same one: `unsettledLive`) removes one, and
  `settleGuests` fails, before the window closes, if it can't record
  them** (`Engine.Fail` point `guest-unsettled`);
  `Guests.Settled` keeps the last 64 settled guest keys whose sync
  succeeded, written with
  the window's removal (`settleGuestKeyHeld`), and `GuestWindow.Ending`
  is set before an end's sync, so a retried end credits nothing
  (`Engine.Fail` point `guest-settle` stops between them).
  `SettleGuestHeld(…, SettleMode)`: `SettleClose`, `SettleKeep` (a kept
  background window), `SettleSuspect` (a running end whose window can't
  stay: guest suspects, plus the session's own suspect with the targets,
  `AddSuspectHeld`). A claimed window's sync leaves author, model and
  turn to `decideGuests` (the session's windows on that checkout), and
  a suspect's late end marks the checkout dirty only if its sync failed.
* Attribution: `SyncHeld` → `decideGuests` (fast path when no guest
  window, suspect or dirty mark is in play) → `writerView`/`writer`
  (`owns`: same session under a lease its windows opened under);
  `guestSync.finish` marks dirty when a sync with guests in play fails.
  `SyncOptions.GuestThread`/`Session` (a guest's sync), `Edit.Guest`,
  `SyncResult.Guest`. A non-hook sync refuses (`ErrToolRunning`) while
  a live guest window is open.
* Hooks: `prepareTargets(s, adopt, joins)` → `h.targets`
  (`ResolveTargets`; adopts a repository whose settings say `adopt`;
  else `warnUnadopted` once per repository, `Session.GuestWarned`);
  `guestKeys` adds `GuestLocks` to the hook's set; `toolStart` denies
  for reserved/reverting targets and strict mode (`OtherWriters`,
  `denyGuestsOpen`, again under the locks with `revalidateTargets`;
  `strictUnrecorded` denies when the windows couldn't be recorded),
  pre-syncs (`openGuests`, crediting the windows already open), saves
  the window, then `recordGuests`; `toolEnd` → `settleGuests` (`SettleGuestHeld`
  credits only a guest window present under the lease, else unknown);
  `endBackground` settles first; `closeGuestsOfHeld` in captures.
* `session join|leave`: `e.JoinGuest(ctx, dir, JoinOptions{Session,
  PID, Leave})` → `Joined`; `JoinSession` finds the live session whose
  lease process is an ancestor (`ErrSessionAmbiguous`, `ErrNoSession`);
  joins in `Session.Guests` (`GuestJoin{…, Lease}`,
  `Session.JoinedGuests()` = those under the current lease).
* Refusals while a live guest window is open: attach/detach
  (`CheckNoGuests`), delete (`checkLiveGuests`), merge into the worktree
  and the owner's revert (`checkNoGuestsHeld`), `workspace remove`.
  `Status`: `Guests`, `Suspects`, `Dirty`; `ToolRunning`/`Abandoning`
  count guest windows, so `watch` waits.
* History: `GuestEditsOf(thread, since)` → `[]GuestEdits` (`thread
  show`, and the revert's `RevertPlan.Guests` / `Event.Guests`: guest
  edits after the target's time in worktrees it neither restores nor
  detaches); `thread search repo:` matches guest worktrees
  (`guestWorktrees`); `BlameEdit.Guest`.

Submodules (#13), `internal/engine/gitlink.go`; `gitx/submodule.go`;
DESIGN.md, "Submodules":

* `TypeGitlink` entries (`Gitlink(oid)`, `Entry.OID`, `ValidOID`: 40 or
  64 lowercase hex; no blob) and the `ConflictGitlink` kind (both sides
  gitlinks; `DiskForm` never writes a gitlink theirs side;
  `ConflictStatus.Commits` = `GitlinkSides`). `Worktree.Gitlinks`
  (`gitlinks`, omitted when false) is the policy: new creates and adopts
  set it, forks copy it, legacy worktrees keep skipping submodules
  (`recordCommit(…, gitlinks, …)`, the scan's `scanInput.gitlinks`);
  merge and `diff --merge` across policies are `ErrGitlinkPolicy`
  (`checkSamePolicy`). Unmerged index gitlinks: `SkipUnmerged`.
* Scan: `scanned.readGitlinks` reads candidates (index gitlinks, the
  view's, `wantFiles(head)`'s) with `readGitlink` (`gitx.SubmoduleHead`
  under `GIT_CEILING_DIRECTORIES`) into `scanned.gitlinks`
  (`gitlinkSeen{State, Index, Obstructed}`): initialized → its HEAD;
  uninitialized/obstructed keep the view's entry; no index gitlink →
  removed (or ordinary paths). Only paths below one read as a submodule
  are left out.
* A sync never switches a submodule: `Synced.Awaiting` (`awaiting`,
  path → the commit observed, "" none) is folded into `View()`; an
  awaiting path whose disk matches the wanted entry reconciles (no
  batch); a real change merges three ways (observation, disk, worktree).
  `AwaitingStatus{Path, Has, Uninitialized, Index, Wants}` with
  `Advice()` (the git commands) in `SyncResult.Awaiting` /
  `NewlyAwaiting` (hooks warn on the new ones), `CheckoutStatus.Awaiting`.
* Writeback and recovery skip an op below a folder holding `.git`:
  `writeback.guard` runs right before each displace, install (and its
  mkdirs) and folder removal, through the open folder fds, returning
  `*belowRepoError`; `writeback.skip` checks the slot (rescue) and gives
  the baseline (`skippedOp`): `From`, or nil if the op displaced
  anything.
* Mount: step `submodules` (`setupSubmodules`, after materialize and
  conflicts, before link): stages the head's gitlinks in the clone's
  index (`SetIndexGitlinks`), clones each from a local source (project
  folder, then the worktree's checkouts), fetches the commit, checks it
  out detached, `submodule init`, origin URL, `absorbgitdirs`; a failure
  leaves it uninitialized with a warning; a wrong-length OID is
  `ErrCantSync`. `link` skips paths at or below gitlinks; `jjFor` falls
  back to Git when the head or base commit has gitlinks.
* Elsewhere: diff (`160000`, `Subproject commit X`), blame
  (`ErrSubmodule`), commit records (gitlinks matched by OID), gc (no
  blob). Tests: `gitlink_test.go` (`submoduleProject`, `-c
  protocol.file.allow=always`).

Workspace forks (#70), `internal/engine/workspace_fork.go`; hooks'
`waitForForkAdd`, `forkContext` (`internal/hooks/session.go`); CLI
`workspace add --fork`; DESIGN.md, "Workspaces", Fork:

* `WorkspaceAddOptions.Fork`; `WorkspaceAdded.Thread`/`ForkedFrom`.
  The add record's `Fork` (`workspaceFork{From, FromWorktree, At,
  Thread, Worktree, Batch, Title, Created, Events}`) is planned under
  the source thread's `ThreadLocks` (`planWorkspaceFork`: rechecks the
  source checkout, syncs, `forkEvents` with WT mapped to W, the
  `forkNote` system event from `gitx.ChangedSince`) and written with
  it. After the workspace is made, `writeWorkspaceFork` writes F under
  its lock, log first (`EventRecordedHeld` on retry), then
  `thread.json`; then `adoptHeld(…, adoptAs{worktree, owner, rev})`
  creates W from the base commit (`CreateOptions.owner`, `.id`) owned
  by F and mounts it (`MountOptions.owner`). Steps
  `workspace-fork-plan`, `workspace-fork-events`,
  `workspace-fork-thread`.
* While the record exists: `checkNotRemoving(path, forking)` refuses
  adopt and `mount --existing-checkout` (`ErrWorkspaceForking`),
  `DeleteThread` and a fresh `Revert` refuse F (`checkNoForkAdd`,
  `forkAddOf`), `setOwnerHeld` refuses W (`checkNotForking`; both scan
  with `findForkAdd`), and
  SessionStart in or below the folder waits for the add
  (`PendingForkAdd`, `WaitForAdd`). A cancel (`workspace remove --force`)
  removes F only while unpublished (`dropDraftFork`), and the folder's
  adopt intent naming W, with W's folder while unpublished
  (`dropForkAdopt`; the remove's plan takes W's lock); `adoptHeld`
  resumes a fork's published W that no intent names. `forkSource`
  takes the repository's top level and refuses a checkout around it (a
  nested repository isn't the checkout's).
* The first session bound to a fork as its checkout's owner (no session
  record names the thread) gets `forkContext` (workspace or forked
  worktree wording, by `ForkOrigin`); after a revert,
  `transcriptContext` wins.

Shared worktrees (#12), `internal/engine/share.go`, `undo.go`;
`internal/hooks/share.go`; CLI `internal/cli/share.go` (`thread claim`,
`thread undo`), `thread fork --share`:

* No co-ownership: a **shared fork** (`ForkOptions.Share`) owns no
  worktree; `Thread.Shares` (`shares`) lists the worktrees it works in
  as a guest (the parent's owned and shared ones, now, after a sync
  under `ThreadLocks`, whatever `At` is). Copied events go through
  `forkEvents` with no forks, so they give it no claim on them. With
  `At` before the last event (#75), `sharedForkNote` (`changedPaths`
  per shared worktree, T's head at `At` from `OwnedAt`, `PeekHead`
  now) is a `system` event after the copies in their batch; the
  hooks' `sharedContext` names `parent.event`. `e.Shares(t, wt)` (a
  share that exists and isn't tombstoned), `liveShares`.
* **Claims**: `claims/<checkout>.json` (`store.ClaimPath`, top-level
  `claims/`), `Claim{Thread, Checkout, Time, Expires}`, `ClaimTTL` (10m,
  a var), `e.ClaimCheckout(ctx, F, dir)` (checkout + F locks;
  `ErrNotShared`; under them it refuses a checkout its worktree no
  longer lists, an unregister stopped before deleting its record;
  `Engine.step` point `claim-lock` runs before the locks are taken), `ClaimAt`, `RemoveClaimHeld` (checkout lock);
  `CheckoutStatus.Claim`; `removeCheckoutRecords` removes claims too.
  Hooks: `bind` calls `bindShared` first: an unexpired claim (or, for a
  replacing session in the same process and checkout, the shared fork
  its predecessor was bound to: `sharedThread`) binds the session to the
  fork, removing the claim before saving the session, with
  `sharedContext` as context; `checkoutOwned` accepts a shared worktree.
  The fork's tools record through the guest machinery unchanged.
* **Undo**: `e.UndoGuestEdits(ctx, T, UndoOptions{Since, Worktree,
  Edits, Author})` → `UndoResult{Thread, Worktrees []WorktreeUndo{…,
  Undone, Batch, Edits, Refused []UndoRefusal}}`, `Refused()`;
  `ErrOwnWorktree`. Per worktree under `mergeLocks` + T's lock: guards
  and syncs as a merge (a failed sync refuses that worktree), then a
  walk per path (`undoHeld`: edits an undo edit of T lists are done,
  `rewoundUndo` refuses a done one a later non-undo revert may have
  brought back; the selected rest are outstanding, `undoPath{undone,
  earliest, replay}`; `revertedSince` refuses a path whose earliest
  outstanding edit the worktree was reverted after: `Worktree.Reverts`
  (`reverts`, the heads when reverts that restored it released their
  reservation, `setReservation(…, restored)`; a portable field that
  `merge3` merges as a union (`unionField`, `unionSeqs`); a split's
  `memberDoc` takes the remote's plus this machine's in the common
  prefix and its fork gets the rest, rebased), a revert edit at any
  path, or any thread's revert event whose heads put the worktree at or
  after the edit (`revertHead`, by log position; reverts from before
  the field), then the replay (#75): from the entry before the
  earliest outstanding edit, every later record of the path that
  `undoReplay` keeps (not outstanding, not an undo pair of any thread
  wholly inside the range; it refuses a straddling undo edit and a
  rename it would replay), each through
  `Merger.MergeEntry(before, acc, after)` (a conflict,
  nested conflict or mode warning refuses the path; merged blobs in a
  `BlobBatch` committed before the append; `WorktreeUndo.Replayed`),
  `checkUndoResult` (prefix, case, nested
  repos), one batch of `origin: revert` edits with `Edit.Undo` (the
  sequences compensated) and `src` = before the earliest; no intent
  file (a rerun finds the pairs). Steps `undo-sync`, `undo-append`,
  `undo-writeback`. Blame: a plain undo edit restores its `src`; a
  replayed one (`replayedUndo`, by `undoReplay` over `src`+1 to it,
  returns the skipped records) takes the previous version first with
  the skipped records' lines masked (`unskipped`), then `src` and each
  listed edit's before-state (`blamer.apply`). Tests:
  `undo_replay_test.go`.

New conversations (#89), `internal/engine/handover.go`; hooks'
`bind`, `displaced`, `handOver`, `withSession` (`internal/hooks/`);
DESIGN.md, "New conversations":

* **A deleted thread's sessions keep its epoch** (#148):
  `markDeletedSessions` / `markDeletedThread` (`session.go`) write
  `Session.Deleted` (`DeletedBinding{Thread, Epoch}`, never lowered)
  on every session bound to the thread, from `deleteHeld` before the
  thread's folder goes and from an apply's thread removal
  (`remote-apply-sessions`), each save behind step `delete-session`.
  `Revoked(s, t)` checks it with the live epoch, and counts it only
  while `Deleted.Thread == s.Thread`; `DeletedCurrent` is its
  not-revoked side. Every revocation check in the hooks passes `nil`
  for a thread that is gone (`LeaseState` too). `resume` decides under
  the thread's locks: gone and revoked → `revokedContext`; gone,
  pending and `DeletedCurrent` → `clearDeletedBinding` (bound afresh);
  otherwise `displaced`, which decides again under its lock.
  `continueSession` copies `Deleted`. Tests: `session_deleted_test.go`,
  hooks' `deleted_test.go`, `TestAutoStaleAfterRefusedPush`.

* A session never bound before is a new conversation, whatever its
  `source`; one bound before continues its own thread (or stays unbound,
  `displaced`, if its thread lost the checkout or is gone: no
  process-based following, shared forks included: a new ID needs a new
  claim). `bind` marks a new session pending (`Session.Handover`, a
  pre-generated thread ID) unless the owner `WaitingForConversation`
  (no user message since its creation, fork point or last revert). A
  pending session gets no context and records nothing (`withSessionOnce`
  returns early; guest targets skipped) until its first user `prompt`
  (not a notification), which runs `handOver` → `e.HandOverHeld(ctx,
  held, HandoverOptions{Worktree, From, To, Agent, Session, Prompt
  HandoverPrompt})`: closes abandoned windows, refuses with
  `ErrHandoverBlocked` (a window or capture, another live session, a
  guest window, a failed boundary sync; the hook retries every
  `handoverRetry` for its lock wait, then warns the prompt wasn't
  recorded), syncs as the person, then commits `Worktree.Handover`
  (`Handover{From, To, Head, Time, Detach, Attach, Agent, Session,
  Prompt}`) with the new owner in one write. `finishHandover`: From's
  detach (`Event.To`), To's attach (`Event.From`) and first message
  (`appendOnce`; `appendEvents(…, mustExist=false)` before thread.json
  exists), thread.json titled by the prompt, the session moved (thread,
  epoch, lease kept, `Session.Label`), its turn opened (not for a
  session whose lease was released meanwhile), the record cleared. Steps `handover-commit`, `-detach`, `-attach`, `-prompt`,
  `-thread`, `-session`, `-turn`, `-clear` (`handoverStep`: also
  `Engine.Fail` points of the same names, for hook tests). Abandoned
  guest windows are closed (`checkNoGuestsHeld`); live ones block.
* Whoever finds a committed handover (or pending owner event) finishes
  it: owner changes (`ownerLocks`), sync (`syncPlan` adds
  `ownerEventLocks`), `AppendMessage`, delete and revert
  (`OwnerEventLocks(thread)`, `FinishOwnerEventsHeld(held, thread)`,
  `pendingElsewhere` matches `Handover.From`), the hooks (then
  `errSessionMoved` reruns on the new thread; SessionStart first, through
  `finishHandovers` → `e.FinishOwnerEvents(ctx, wt)`, and again under
  `resume`'s and `bind`'s locks: `resume` returns `errSessionMoved`,
  `bind` binds again (`handler.binds`) if the owner changed), `GuestLocks`
  (adds `ownerEventLocks`). A `SyncHeld` without both threads' locks
  refuses (`ErrHandoverPending`). A forced delete finishes it (a preview
  writes nothing), and `planDelete` keeps (tombstones) worktrees a
  surviving thread handed over (`handedOverBy`). Adopt, mount and remote
  push/pull treat it as a pending owner event.
* Pending sessions resolve their tools' targets without adopting and
  are denied in strict mode (`strictOthers`, `strictOther`); a pending
  session resumed after its thread lost the checkout binds afresh.
  `displaced`'s advice is `thread fork T --at E` (`lastOwnedEvent`).
  `SessionStatus.ThreadTitle` keeps the thread's title.
* Revert: a worktree detached after the target (`detachedSince`) is
  left alone even if the thread owns it again, its current head kept in
  the event's heads. `session list`'s TITLE is `Session.Label`, else
  `engine.NewConversation` while pending, else the thread's title;
  `thread show` says "handed over to/from"; `status` marks a pending
  session.
* Continuations under a new ID (#94): the contract's `session.start`
  takes `continues` (`Event.Continues`, validated with `store.CheckID`,
  only on `session.start`; in `schema.json`). No adapter sends it (no
  agent's payloads say so: DESIGN.md, "New conversations"). The hooks'
  `continueSession` (from `sessionStart`, for a session with no record)
  copies the predecessor's thread, epoch, checkout, label and model into
  the new record (`Session.Continues`), under the thread's locks, unless
  the predecessor is unknown, never bound, or pending and not revoked
  (finishing the predecessor's committed handover first; retrying if
  one moves it). That record commits it; `resume` then judges the new
  session as it would the predecessor, and `retirePredecessor` (in
  `resume` and `holdLease`, once the lease rules let it take a lease,
  every time; before them when `predecessorHere`: the predecessor's
  lease is this process's) unbinds the predecessor, clearing its lease
  in the same write, then closes its open turn: so a refused
  continuation changes nothing and an interrupted one is finished at
  the next binding. A returning continuation takes its lease in
  `finishHandover`, which retires the predecessor there (before the
  session's save, so a finish after a crash does it again; a
  returning predecessor's `Return` and `Shared` cleared too, as in
  `retirePredecessor`); `returnCheckout` takes the predecessor's lease
  over unless it is live in another process, which blocks.
  Tests: `continues_test.go`, `testdata/event/continues.jsonl`,
  `TestReturnRetiresPredecessor`.
* Returns (#93), `internal/hooks/return.go`; engine `handover.go`;
  DESIGN.md, "New conversations" (returning, the return): a resumed
  session whose checkout's worktree left its thread only by handovers
  (`e.LeftByHandovers(w, thread)`: the walk back through paired
  attach/detach events, per-thread points, `maxReturnSteps` 64; a
  manual attach or detach or a revert's `detached` breaks it) and that
  starts in that checkout is returning: `Session.Return` (`Return{
  Worktree, PID, Start}`, the process it was resumed in), unbound, no
  lease, `Shared` while the owner's live session records there
  (`returnShared`, refreshed at every hook, so strict mode denies its
  tools). `returnable` / `markReturning` run from `resume` (SessionStart)
  and `holdLease` (Antigravity: its first hook after its lease ended).
  Its hooks take the owner's locks too (`returnLocks`); `returning` (in
  `withSessionOnce`) records nothing but its first user prompt from that
  process (`returnPrompting`), which runs `returnCheckout`, after
  finishing the worktree's other pending owner change
  (`Worktree.PendingOwnerLocks`, in `returnLocks` with the worktree's
  own; `e.FinishOwnerEventHeld(held, w)`): blocked
  (`ErrHandoverBlocked`, retried, warned) while its thread is unsettled
  or the worktree reserved; displaced if the walk no longer holds; else
  a preflight (live sessions of both threads: `canTakeOver`, same
  process, the adapter's takeover rules: no running subagent, and with
  `ReplacesAny` alone idle, `sessionBusy`; else `ErrHandoverBlocked`) and `HandOverHeld(…, HandoverOptions{Back, Lease,
  Takeover})`: both threads' windows and sessions checked, the
  returning thread's other checkouts synced, `HandoverPrompt.Heads` over
  every worktree it owns (no capture starts before both threads are
  free of running tools and unfinished captures); `Handover.Back`/`Lease`/`Takeover`
  (`SessionRef`). `finishHandover` runs `takeOverHeld` (step
  `handover-leases`) first, keeps the existing thread.json, gives the
  session the recorded lease (clearing `Return`, `Unbound`, `Shared`),
  and replaces a stale open turn. A SessionEnd from the return's
  process ends the return (finishing a committed one first, then
  ending the session as any); a shared fork's claim binding the session
  clears it. `CheckoutStatus.Returning` (the checkout's worktree, not
  revoked), shown by `status`. Tests: `return_test.go` (each step interrupted, finished by
  a SessionStart or a sync).

PairDB remotes, first slice of #11 (a folder backend only),
`internal/remote` (+ `remotetest`), `internal/engine/remote.go`,
`remote_push.go`, `remote_pull.go`, `remote_status.go`; CLI
`internal/cli/remote.go` (`remote add|list|remove|push|pull|status`);
DESIGN.md, "Remotes":

* `remote.Remote` {`PutIfAbsent` (created or not), `Get`, `Exists`,
  `List(prefix)`}: immutable objects; whatever a call reports is
  durable. `CheckKey` (segments of `[a-z0-9_.-]`), `ErrNotFound`.
  `remote.NewMemory()`; `remote.CreateFolder` / `OpenFolder` (`DIR/o/`
  objects, `DIR/tmp/` temps, link-into-place, fsyncs up to `DIR`;
  `ErrNotRemote`). **A new backend runs `remotetest.Run(t, newRemote)`.**
* Remote keys: `format.json`, `blobs/<sha>`, `w/<wt>/start`,
  `w/<wt>/b/<batch>`, `t/<thread>/b/<batch>`, `p/<proj>/aliases/b/…`,
  `gen/<%012d>`: a `generation` (`prev` = SHA of the previous one's
  bytes, `logs{key:{from, batches[{id,sha256}]}}`, `docs` = portable
  fields, `starts`) is the only commit point; `remoteView` replays them
  (cached in `remotes/<name>/view.json`). Portable fields: `worktreeFields`,
  `threadFields`, `projectFields` (identity only when `portableIdentity`:
  a URL with a host, or `host:path` with a plain host, never Git's
  `TRANSPORT::ADDRESS` or a drive letter). **A local project without an
  identity takes the remote's in `localDocFor` when it derives the ID
  (`remoteIdentityFor`), and pull writes that into the project: the
  only project field a pull changes.**
  Everything else (checkouts, sessions, leases, turn.json, claims,
  intents, `reserved_by`, tombstones, roots) stays local.
* `remotes/<name>/remote.json` (`RemoteConfig`), `receipt.json`
  (`receipt{Gen, Digest, Agreed}`: per-object, per-field values both
  sides agreed on, the base of `merge3`). `store.LockRemote(name)`
  (before the guard) serializes add/remove/push/pull of one remote.
* Push (`RemotePush`; `--all`, or a selection: Push selections below): refuses `ErrRemoteAhead` while the
  remote has generations past the receipt; snapshots under
  `store.LockExclusive` (`checkPushable`: no unfinished revert, delete,
  rename, pending owner event, reservation), uploads blobs, starts,
  batches, saves the intent (`remotes/<name>/push-pending.json`, the
  generation's bytes), creates the generation, saves the receipt (steps
  `remote-push-blobs`, `-objects`, `-intent`, `-gen`, `-receipt`);
  `finishPush` (first thing in push and pull) creates or recognizes an
  intent's generation and advances the receipt, so its fields are
  agreed. `loadView` checks the receipt's generation on the remote even
  on a cache hit.
* Pull (`RemotePull`): downloads without locks, plans under the
  exclusive guard (`planPull`: prefixes, `merge3`, local deletes
  skipped unless a pulled object needs them, judged by the owner the
  pull keeps, `pulledOwner`; `checkPullBusy`, whose turn test,
  `threadBusy`, the applied delete shares), errors
  as `*RemoteRefusal{Op, Diverged, Conflicts, Busy, Missing, Damaged}`;
  then blobs, the journal `remotes/pull-pending.json`
  (`store.PullPendingPath`), appends, docs, receipt, journal removed
  (steps `remote-pull-blobs`, `-journal`, `-append`, `-docs`,
  `-receipt`, `-clear`). **While the journal exists every guard taker
  fails with `store.ErrPullPending`** (hooks deny tools with the
  advice, an unbound session's in a checkout too: `journalPendingHere`, which
  takes the blob guard alone once it sees a journal); `RemotePull` recovers it first (`recoverPull(ctx, name)`,
  `LockExclusive(ctx, true)`, under the journal's remote's lock; a
  journal whose receipt is saved is dropped, not reapplied). **A manual
  pull finishes only its own remote's journal** (and an automatic
  pull's, any remote's): another remote's refuses with
  `*PullPendingError{Remote}` (it `Is` `store.ErrPullPending`), decided
  again under the locks in `recoverPullFrom`; likewise the join a pull
  started (`*JoinPendingError`, `ProjectJoinOptions{Remote}` with no
  projects, checked in `joinHistory`). `PendingPull` names the
  journal's remote (the CLI's nameless pull and the hooks' advice use
  it; #132). Download
  rounds don't count against the retry limit; `planPull` also lists
  blobs found here (`kept`), fsynced with `BlobBatch.Keep`. `findProject` fills a pulled project's
  identity (pulled with no root) at the first create.
* `RemoteStatus` (no locks, writes nothing) → per-object states
  `in sync`, `ahead`, `behind`, `ahead, behind`, `diverged`, `deleted
  here`.
* Tests: `remote_test.go` (`twoMachines`: two PairDBs, two clones of
  one origin, a folder remote), each push and pull step interrupted.

Remote divergence (#78), `internal/engine/remote_split.go`; CLI `remote
pull --fork`, `--ours SPEC`, `--theirs SPEC`; DESIGN.md, "Divergence" and
"Conflicting fields":

* `PullOptions{Fork, Ours, Theirs}`; `PullResult.Forked`
  (`[]RemoteFork{Object, Fork, At}`), `Rewritten`, `Moved`, `Settled`.
  `planPull` calls `planSplit(db, nv, rec, strict, ref)` → `*split`
  (nil when nothing diverged): seeds (diverged logs, `owner`/`epoch`
  conflicts), the closure (owner, owned, ownership events both ways,
  worktrees the remote says a member thread owns: `follow` when
  `followable`, unforked, taking the remote's owner,
  shares), `forked` members (on the remote) with `keep`/`pseq` (common
  prefix), `wt`/`th` maps; `split.db` is `db` with forked members' logs
  cut to their prefix, so the pull's own plan appends the remote's
  batches. `planForks` (fork start = `StateAt(W, P)`, records through
  `mapRecord(raw, *ownLog)`: renumbered, `undo` ≤ P → 0, commit `paths`
  ≤ P → 0 or dropped (`samePrefixWrite`); thread copies through
  `mapEvent(ev, copy)`), `planRewrites` (in place: local-only members
  and referrers, new batch IDs; alias spans through `mapAlias` /
  `commitBinding`), `planMoves` (checkouts with `synced.seq ≥ P`,
  sessions follow their checkout or are unbound with `UnboundSplit`
  (a returning session whose return's worktree splits: `sessionMove.Return`
  names the fork when its thread forks or is a member rewritten in
  place, else `Why: UnboundSplitReturn`; an unbind clears `Return` and
  `Shared`),
  claims removed, `guests.json` dirty marks; busy: guest windows,
  adopt/workspace intents). `split.addTo` puts it in the journal:
  `journalLog.Cut` (the batches after `From` to truncate), `Forks`
  (`journalFork`), `Moves` (`journalMoves`), rewritten docs.
* `applySplit` (forks, moves, head.json and commit index removal, cuts
  with `store.Log.Truncate`), then `completeLog` per log (the batches
  past `From` must be a prefix of the planned ones). Steps
  `remote-split-forks`, `remote-split-moves`, `remote-split-cut`.
* Pull now plans whenever a local log doesn't extend the remote's (not
  only on new generations); `pullJournal.Op` and `receipt.Op` tell a
  split at an unchanged generation from an applied one in
  `recoverPullFrom`. `settler` (`newSettler`, `side`, `unused`):
  `--ours`/`--theirs` set the agreed value to the remote's; owner,
  epoch and project fields refuse. `spanLine` requires the path key.
* Tests: `remote_split_test.go` (`diverge`: both machines record after
  a pull), each split step interrupted (and finished with the remote
  gone), merges both ways, push and pull after, settling both ways, a
  second remote split at an unchanged generation.
* Diverged alias logs (#86), `internal/engine/remote_aliases.go`;
  DESIGN.md, "Diverged commit aliases": `planPull` hands a project's
  diverged `p/<id>/aliases` log to `combineAliases` (plain pull and
  `--fork`; `planRewrites` skips it): one `journalLog` with `From` the
  common prefix, `Cut` the local batches, then the remote's batches
  and the local ones re-encoded under new IDs (`movedAlias`, or
  `mapAlias` against the unsplit `db` with a split; both keep the
  record's identity, `CommitAlias.FirstBatch`, via `keepAliasIdentity`),
  skipping local batches whose identity (`batchIdentity`) the remote
  already holds. The fold
  (`liveAliases`) is unchanged, so the local last record wins;
  `PullResult.Aliases` (`[]AliasOverlap{Project, To, Kind}`) lists
  commits both sides changed. An alias log's cut is step
  `remote-aliases-cut`. Tests: `remote_aliases_test.go` (`addAlias`,
  `divergeAliases`), every step interrupted, plain and `--fork`, and
  two remotes bridged by one machine.

Checked-out commits (#76), `internal/engine/move.go`; DESIGN.md,
"Checked-out commits":

* A sync (not a revert's) reads HEAD once (`pinned`, also passed to
  `recordCommits`); when it moved from `Checkout.Commit`, `findMove` /
  `proveMove` → `*headMove{from, to, local, paths}` or nil (unproved:
  ordinary sync, today's behaviour). Git: `gitLocal` walks HEAD's
  reflog (`gitx.HeadReflog`, `ReflogEntry{Old, New, Message, Time,
  Line}`) back to `Checkout.HeadLog` (`head_log`, the hash of the newest
  entry when `commit` was saved: `headLogAnchor`), allowing only commit
  entries and moves (`reflogKind`: checkout, `isFastForward`; a reset
  proves nothing), and marks local any range commit some non-move
  entry created (the whole last MiB read, one chain with no gap, which
  must reach HEAD's creation or predate the range; the anchor and the range
  must be newer than gc's cutoff, `gitx.ReflogExpiry`) or that this repository's
  committer (`gitx.CommitterEmail`, `CommitMeta.Committer`) made no
  later than the `head_log` entry (expiry leaves no gap); local range
  commits count with their first-parent change (amends). jj (`isJJCheckout`): `jjLocal` reads
  each range commit's creating operation (`jjx.CommitOrigins`, jj's
  evolog, skipping predecessors no operation made: from before `jj git
  init` or a clone; `jjWorkspaceName`, `sameWorkspace`): another workspace's or a
  fetch's is brought, this workspace's local, an import or unknown
  unproved (`maxMoveCommits` 200). Paths a local commit touched are left
  out of `headMove.paths`.
* `planOnce` records a purely local change at a moved path as an
  `OriginCheckout` edit (`Edit.Commit`, unknown author, no thread,
  event 0; `setTurnEvent` and guest marking skip it) only when the
  last-synced entry is O's and the disk H's (`headMove.load`,
  `checkoutEdit`); renames pair same-origin edits only. `transact`
  drops the move when HEAD changed during the scan.
* Commit records: `CommitRecord.Brought` / `CommitEntry.Brought`. The
  brought commits are appended first (`recordNewCommits(…,
  broughtOnly)`, steps `brought-append`, `brought-save`); the walk
  excludes non-brought records and skips this checkout's brought ones
  by id; `newest` never takes a checkout edit.
* Blame: `apply` follows a checkout edit's commit with `revLines`
  (`checkoutLines`; lazily loads the index and aliases, `idxTried`;
  `disk` sets `b.repo` first); `atNested` / `blamer.nested` (in
  `blameKey`) makes checkout edits git-only with their commit inside a
  commit record's replay (`commitVersion`, `recordLine`);
  `commitVersion` skips brought entries, and rewrite inference
  (`finder`) commits with only brought records.
* Tests: `move_test.go` (`moveScene`, `upstream` for another
  committer's commits; Git, jj, fallbacks, every step interrupted).

GCS backend (#84), `internal/remote/gcs.go`, `internal/remote/gcsfake`;
DESIGN.md, "GCS backend":

* `remote.OpenGCS(ctx, GCSOptions{Bucket, Prefix, Client, Endpoint,
  Retry})` → `*GCS` (nil `Client` finds Application Default
  Credentials, `ErrNoCredentials`); the JSON API over `net/http` with
  `golang.org/x/oauth2/google` (the only new modules: x/oauth2 and
  `cloud.google.com/go/compute/metadata`). `CheckBucket`,
  `ParseGCSURL`, `GCSURL`, `GCSMaxPrefix` (256), `GCSError`,
  `GCSRetry` / `DefaultGCSRetry`, `Occupied` (a raw one-name listing,
  for `remote add`). Uploads: spooled to an unlinked temp file, one
  multipart request with `ifGenerationMatch=0`, `crc32c`, `md5Hash` and
  a per-call ID in metadata `pairtree-put`; a 412 after an attempt whose
  answer was lost is created true only if the object's ID is the
  call's (`ownObject`); a 403 counts as a 412 only if the object exists.
  Downloads: a watchdog (start, then idle per read) and CRC32C checked
  against `x-goog-hash`. `export_test.go`'s `DeleteGCSObject` cleans up
  live tests. No request follows a redirect (`CheckRedirect` returns
  the 3xx).
* Resumable transfers (#87), `internal/remote/gcs_resumable.go`:
  `GCSOptions.Resumable` (`GCSResumable{Threshold, Chunk}`,
  `DefaultGCSResumable` 8 MiB / 8 MiB, `GCSChunkUnit` 256 KiB): over the
  threshold `putResumable` → `startSession` (`checkSession`: the
  `Location` must be on the endpoint) and an `upload` (`run`, `send`,
  `ask` = the status query, `answer`, `done`, `confirmed` (308 ranges;
  no progress or every byte confirmed is a failure), `gone` (404/410:
  true only for this call's put ID), `scrub`/`scrubText` (session URI
  and `upload_id` out of errors)); chunks are `io.SectionReader`s of the
  spool file. `retrier.reset` on progress (the wait budget is kept).
  `getBody` resumes a failed body (`reopen`, `check`: `Range: bytes=N-`
  + `ifGenerationMatch`, exactly `206 bytes N-(T-1)/T`; N=0 a pinned
  full 200; `finish` settles by CRC32C), resetting after
  `resumeProgress` (256 KiB). gcsfake: `OpResumable`, `OpChunk`,
  `OpQuery`, sessions (`ExpireSessions`, `SessionURL`, `MaxChunk`),
  ranged media (`Ranged`, `Delete`), `Fault.Skip`, `Short`,
  `CutAnswer`, `Range`, `NoGeneration` (`Truncate` on a chunk persists
  part). `export_test.go`'s `WrapGCSTransport` lets `TestGCSLive`'s
  "Resumable" (`resumableScenario`, `liveFaults`; also run on the fake
  by `TestGCSLiveScenario`) lose chunk answers and cut a download on a
  real bucket.
* Credentials files (#102), `internal/remote/gcscreds.go`:
  `GCSOptions.CredentialsFile` (absolute) replaces ADC, with no
  fallback; `ReadCredentialsFile(path)` → bytes, type (local checks
  only: opened non-blocking, a regular file, no group/other write bit, types
  `authorized_user`, `service_account`, `impersonated_service_account`
  over `authorized_user`, no `installed`/`web` block, Google's token
  and IAM endpoints (`credTokenURLs`, `credImpersonationBase`;
  `AllowCredentialEndpoints` for tests in any package), the typed
  loader's offline parse and a service account's key), naming fields,
  never their values; `CredentialsFileError{Path, Problem, Missing}` wraps
  `ErrCredentialsFile`; the token source is wrapped
  (`fileTokenSource`) so a refused token is a `TokenError` whose text
  keeps only the HTTP status and a standard OAuth error code
  (`oauthErrorCodes`). gcsfake:
  `Server.Token` (the only bearer accepted). engine:
  `RemoteConfig.CredentialsFile` (`credentials_file`),
  `RemoteAddWith(ctx, name, target, RemoteAddOptions{Only,
  Credentials})` (`RemoteAdd` wraps it), `RemoteSetCredentials(ctx,
  name, path)` ("" is ADC; remote lock, local check only),
  `ErrNotGCS`, `credentialsAdvice` (the missing-file hint);
  `RemoteStatusResult.Kind` / `CredentialsFile`. CLI `remote
  credentials NAME [--file FILE | --adc]`, `remote add --credentials`,
  `credentialsPath` (`~/` expansion, absolute, links kept). Tests:
  `gcscreds_test.go` (a fake token endpoint and IAM API, generated
  keys), `remote_creds_test.go` (`newCredsScene`: two buckets, two
  accounts), `TestRemoteCredentialsCLI`.
* Endpoints and billing (#88), `internal/remote/gcs_endpoint.go`,
  `internal/engine/remote_gcs.go`; CLI `remote gcs NAME [--endpoint
  URL [--allow-token-to-endpoint]] [--user-project ID]
  [--discard-intent]`, the same flags on `remote add`; DESIGN.md, "GCS
  backend", Endpoint and billing project: `CanonicalGCSEndpoint`
  (https origin, "" for the default), `IsGoogleEndpoint` (exactly
  storage/www, `storage.L.rep`, `storage-N.p` under googleapis.com,
  port 443), `CheckGCSEndpoint(endpoint, consent)` (`ErrEndpoint`,
  `ErrEndpointNotAllowed`), `CheckUserProject`, `sameOrigin`.
  `GCSOptions.TokenEndpointConsent`, `UserProject` (sent as
  `userProject` by `g.query` on every built URL: `objectURL`,
  `mediaURL`, `uploadURL`, list; never on session chunks),
  `Transport` (the base under the token transport, tests). With
  `Client` nil, `OpenGCS` checks the endpoint before loading
  credentials; `tokenTransport.origin` refuses any request off it
  (`errOffEndpoint`); `checkSession` wants an absolute same-origin
  URL without userinfo or fragment and never quotes it; a named
  endpoint (`GCS.download`) reads media through
  `/download/storage/v1`. engine: `RemoteConfig.Endpoint`,
  `TokenEndpointConsent`, `UserProject`; stored as kind `gcs2`
  (`remoteKindGCS2`, `saveRemote`; every remote.json write goes
  through it) when any is set, so older versions refuse the remote;
  `Remote` reads `gcs2` back as `gcs`, marking one with no settings
  `lost` (`ErrGCSSettingsLost` at open, until `remote gcs` sets
  them; `SettingsLost()`; a restore needs both settings,
  `ErrRestoreBoth`, and `checkRestore` finds the receipt's read
  generation through them before saving, else `ErrRemoteChanged`; with
  none read, unsettled work refuses, `ErrRestoreUnverified`, a push
  intent unless `DiscardIntent`). `GCSSettings{Endpoint, UserProject *string,
  AllowTokenToEndpoint, DiscardIntent}.apply`, `RemoteSetGCS` →
  `GCSSettingsChanged{Config, Intent, Gen}` (an endpoint change
  refuses under a pull journal, `ErrPullPendingHere`, or a live push
  intent, `ErrPushIntentHere`, unless `DiscardIntent`, which runs
  `settleIntent`, shared with `RemoteProjects`, through the old
  endpoint); `RemoteAddOptions.Endpoint`, `AllowTokenToEndpoint`,
  `UserProject`; `ErrNotGCSSettings`, `ErrConsentNeedsEndpoint`;
  `requesterPaysAdvice` (`GCSError.Reason` `userProjectMissing`).
  `AutoMapping.RemoteEndpoint` / `RemoteUserProject`, compared by
  `AutoUsable`; `autoKind` records `gcs2` for a mapping made with
  settings, so older workers never run it.
  `RemoteStatusResult.Endpoint` / `TokenEndpointConsent` /
  `UserProject`. gcsfake: `NewTLS`, `RequesterPays(bucket, project)`,
  `Requests()` (`Request{Method, Host, Path, Query, Auth}`),
  `RefusePlainMedia`, the `/download` media route, sessions on the
  request's own origin. Tests: `gcs_endpoint_test.go` (`tlsFake`,
  `asGoogle`: the fake under Google's names through a dialer),
  `remote_gcs_settings_test.go` (`useGCSFakeSeen`, `diskKind`),
  `TestRemoteGCSSettingsCLI`.
* engine: `RemoteKindGCS`, `RemoteKindOf(target)`, `RemoteConfig.Bucket`
  / `Prefix` / `Location()`; `RemoteAdd` dispatches to `addFolder` /
  `addGCS` (`ErrRemoteOccupied`); `Engine.gcsOptions` (unexported) points
  tests at the fake (`useGCSFake`, `twoMachinesGCS` in
  `remote_gcs_test.go`). CLI `remote add [--kind folder|gcs]`.
* `gcsfake.New(t)`: an `httptest` server (multipart uploads with
  preconditions and checksums, stat, media, list with `PageSize` and
  `EmptyPages`, delete; `ForbidOverwrite`) with `Inject(Fault{Op,
  Object, Times, Status, Drop, Hang, Truncate, Corrupt, Slow, Before})`,
  `Count`, `Pending`, `Put`, `Object`, `Names`. `TestGCSLive` runs
  `remotetest.Run` against a real bucket only with
  `PAIRTREE_TEST_GCS_BUCKET=BUCKET[/PREFIX]` (README, "Google Cloud
  Storage remotes"); never point it at a bucket holding real PairDB data.

Push selections (#85), `internal/engine/remote_select.go`; CLI `remote
push --project[=REF] --thread T --worktree W` (repeatable, a union;
`--all` alone); DESIGN.md, "Push selections":

* `PushOptions.Select` (`PushSelection{All, Projects, Threads,
  Worktrees}`; nothing chosen is everything), `PushResult.Included`
  (`[]PushInclusion{Key, Why}`), `RemoteRefusal.Crossing` (another
  project's worktree a reference would add, with its chain).
  `e.ProjectOfFolder(ctx, dir)` resolves `--project` (bare is `.`).
* `e.selectPush(db, view, sel)` → `*publication{all, objs, aliases,
  why}` (`has`, `publishesLog`, `chain`, `inclusions`), computed under
  push's exclusive guard; `checkPushable` and `planPush` take it, so
  busy and divergence checks cover only the publication. A `selector`
  follows each object's new parts (`followWorktree`, `followThread`,
  `followProject`) with `refer(from, k, pos, kind, desc)`: `refReplay`
  (gone here is `Missing`), `refOwnership` (always), `refCredit` /
  `refHead` (only when not `covered`: the remote holds the object with
  its log a prefix of this one's, start digest included, reaching
  `pos`; `remoteReach`). Ownership ties both ways through
  `indexChanges` (`ownershipChange`: attach/detach with a head, revert
  `detached`, past the common prefix); revert edits name their revert
  event (`revertEvent`); alias spans their binding commit record
  (`binding`).
* `RemoteLocalOnly` ("local only"): status for an object the remote
  never held. `split.mapEvent` maps handover `from`/`to`.
* Tests: `remote_select_test.go` (`pushSel`, `wantIncluded`,
  `otherProject`), each push step interrupted under a selection, the
  GCS fake; `internal/cli/remote_test.go` (`TestRemotePushSelectionCLI`).

Parallel transfers (#91), `internal/engine/remote_transfer.go`; CLI
`remote push|pull --jobs N`:

* `transfer(ctx, jobs, items, fn)` runs `fn` at most `jobs` at once;
  the first failure cancels the rest and is the one returned (failures
  from that cancellation aren't). `DefaultRemoteJobs` (16),
  `PushOptions.Jobs` / `PullOptions.Jobs` (0 is the default). Push
  uploads blobs (exists, read, compress, put per task), then start and
  batch objects (bytes made in the task), each phase a `transfer`, the
  step hooks and the intent after; `genComplete(…, jobs)` (and
  `finishPush(…, jobs)`) reads objects, then checks blobs, in parallel
  (`errIncomplete` stops early); pull's `download(…, jobs)` fetches
  batches, starts and blobs in one pool into `dl` under a mutex.
* GCS: calls are concurrent-safe; the ADC client's transport keeps
  `gcsIdleConns` (64) idle connections. gcsfake: `SetLatency(d)`,
  `MaxInFlight()`, `ClearFaults()`. remotetest: `ConcurrentKeys`.
* Tests: `remote_transfer_test.go` (`TestTransfer`, faults spread over
  concurrent GCS transfers, a hard failure cancelling hung uploads,
  `TestRemotePushIntentIncomplete`, `TestRemoteGCSParallelSpeedup`,
  which logs the times and skips with `-short`).
* Alias overlaps (#90): `combineAliases` counts a remote batch as the
  remote's change only when its identity isn't in the local log
  (`TestRemoteAliasesOverlapOwnCopy`).

Automatic push and pull (#92), `internal/engine/auto.go`,
`auto_worker.go`; `internal/gitx/tracking.go`; jjx `OpLog`,
`RemoteBookmarksAt`; CLI `internal/cli/auto.go` (`remote auto`, hidden
`remote auto-run`); DESIGN.md, "Automatic push and pull":

* Local only, off by default: `projects/<id>/auto.json`
  (`AutoMapping{ID, Remote, Kind, Location, GitRemotes, Push, Pull,
  PullAll}`, a new random `ID` per write; `AutoMappingOf`,
  `AutoUsable`), written by `e.AutoConfigure(ctx, AutoOptions{…})` under
  the remote's lock (`Off` removes it), with a baseline of the folder
  `Dir`'s refs in the mapping itself (`AutoMapping.Baseline`,
  `AutoState.cursor`). `projects/<id>/auto-state.json` (`AutoState{Repos
  map[commonDir]*AutoCursor, Inspect, Push, Pull, LastPush, LastPull,
  Trigger, Gaps}`, outcomes marked `Reported` once warned) changes
  only through `updateAutoState` (`store.LockAutoState`, taken last,
  never with a lock set or the guard held).
* `e.AutoDispatch(ctx, project, dir)` (after `Engine.Sync`, a hook
  handler's syncs, owned and guest (`handler.synced`, `autoDispatch`,
  after its locks are released), and every idle `watch` tick): no
  mapping → nothing (one stat);
  else `autoSignature` (tracking ref tips plus reflog sizes) against the
  cursor → an `AutoInspect` request, and `startAuto` (`Engine.StartAuto`,
  set by the CLI's `newEngine` to `spawnAuto`: a detached `pair-tree
  remote auto-run`; tests run `AutoRun` in place) when something is due
  and no worker holds `store.LockAuto`; returns unreported failures once
  (`reportAuto`).
* `e.AutoRun(ctx)`: one worker per PairDB (`LockAuto`, nonblocking,
  `ErrLockBusy`); passes over projects until nothing is due, rechecking
  after releasing. `autoInspect` (which keeps a request a sync renewed
  meanwhile, and drops one whose folder is another repository now)
  observes (`observe`: refs, reflogs
  (`gitx.ReadReflogFile`, with old oids; `RefReflog` for reftables,
  whose moves are gaps),
  jj's operation log, bracketed) and `classify`s each ref's new reflog
  entries after its anchor (`RefAnchor{Tip, Count, Entry}`; the chain
  checked by `brokenChain`): "update by push" is
  a push, fetch/pull a pull, "export from jj" tied to jj operations
  (`classifyJJ`, in order per ref), anything else unexplained (young:
  retried; else an `AutoGap`). An observation under a replaced mapping
  is dropped and made again; a cursor of another mapping is a baseline.
  `AutoConfigure` → `configureLocked` (locks the old and new remotes'
  names, existing or not; retries while the mapping changes).
  `autoTransfer` claims a request (durable), then runs pull before push
  (`runTransfer`) with `PushOptions.Auto` / `PullOptions.Auto`
  (`AutoConsent{Project, Mapping, Check, GuardWait}`, checked under the
  remote's lock before it is opened, `autoSession`: `ErrAutoStale`);
  push `Select` is the project; pull `Select` and `Allow` the project
  unless `PullAll` (a push refusal's `RemoteBehindError.Keys` join the
  retry's selection, not `Allow`). An
  automatic push settles only its own interrupted intent
  (`pushIntent.Auto`, else `ErrForeignIntent`); an automatic pull none
  (`ErrPushIntentPending`, skipped). The guard wait is bounded
  (`ErrGuardBusy`, skipped). Outcomes `AutoOK` / `AutoSkipped` /
  `AutoFailed`; retries back off 1m → 1h; a pull polls again after 1, 2,
  4 and 8 minutes (`autoPollDelays`) within `autoPullWindow`. A run
  that ends in `ErrAutoStale` (also the pull after a push refused as
  behind, when the mapping changed between them, #148) records no
  outcome: `autoTransfer` drops the claimed request and keeps one asked
  meanwhile. Steps `auto-inspect`, `auto-claim`, `auto-pull-after-push`,
  `auto-record`.
* An automatic pull's journal (`pullJournal.Auto`) is finished by the
  next lock taker that holds nothing (`store.SetPullRecovery`:
  `recoverAutoPull`, from `Lock`, `LockExclusive`, `LockGCExclusive`);
  a manual one still refuses with `ErrPullPending`, and an automatic
  pull never applies one.
* `CheckoutStatus.Auto` (`ProjectAutoStatus` → `AutoStatus{Mapping,
  Disabled, Running, …}`), shown by `status` and `remote auto`.
* Tests: `auto_test.go` (`autoScene`: a bare origin, two adopted
  clones, two PairDBs, a folder remote; Git and jj pushes and fetches, a
  round trip, consent, each step interrupted, intents, scope, busy,
  journal recovery, the GCS fake), `internal/hooks/auto_test.go`,
  `internal/cli/auto_test.go`.

Pull selections (#99), `internal/engine/remote_pullsel.go`; CLI `remote
pull --all|--project[=REF]|--thread T|--worktree W` (`app.selection`,
shared with push); DESIGN.md, "Pull selections" and "The receipt":

* `PullOptions.Select` (a `PushSelection`), `PullOptions.Allow` (the
  only projects allowed, else the roots' projects: the automatic pull's
  mapping), `PullResult.Included`. How far an object is pulled is
  derived (`localDB.behind`, `behindSet`): its remote log not a prefix of
  the local one, its remote fields not the agreed ones, or never here.
* `receipt.Gen`/`Digest` = pulled to (only a whole pull moves it; a push
  only when `Gen` was the generation it read); `Read`/`ReadDigest`
  (`read`, `read_digest`, omitted when equal) = read to; `readTo()`,
  `setRead(gen, digest, whole)`, `clone()`. `loadView`, `finishPush`,
  `livePushIntent` and `recoverPullFrom` use `readTo`. A whole pull adds
  `behindSet` to what it plans; up to date saves the receipt only when
  no journal exists (`upToDate`).
* Ownership index `remotes/<name>/owners.json` (`ownerIndex{Threads
  map[id]*ownerThread{Batches, Changes []ownerChange{Batch,
  Worktree}}}`, `loadOwners`: reused while its batches prefix the
  remote's, local batches read, the rest downloaded; `names(wt)`,
  `unpulled(wt, db, nv)`). Only selections load it.
* `selectRoots` → `pullRoots{keys, allowed, aliases}`; `selectPull` (a
  `pullSelector`: `refer`, `followWorktree`/`Thread`/`Project` over the
  remote's records past the common prefix, `eachNew` asks the rest in
  `need`; coverage by `localReach` (same start, common prefix), `atEnd`
  for revert edits and alias spans, `ownBehind` for ownership) →
  `publication`. `planPull` loops `selectPull` and `planSplit(…, only)`
  to a fixed point (split joins outside the allowed projects cross);
  `checkAllowed` refuses a journal writing elsewhere.
* Push: `checkNotBehind` → `RemoteBehindError{Keys}` (unwraps to
  `ErrRemoteAhead`) for the publication and the same selection's pull
  roots (`--all`: every object); `remoteReach` covers a remote log that
  extends the local one; push saves `read` before its intent.
  `RemoteRefusal.Scope` and `checkScope` are gone; `Crossing` serves
  both directions. `RemoteStatusResult.Read`.
* Tests: `remote_pullsel_test.go` (`newTwoProjects`, `pullSel`: a
  project, a worktree's ownership, crossing and `Allow`, dry run, each
  pull step interrupted under a selection, the GCS fake, a split),
  `TestAutoSharedRemote`, `TestAutoScope`, `TestRemotePullSelectionCLI`.

Staged pulls (#80), `internal/engine/remote_stage.go`; DESIGN.md,
"Staging":

* `remotes/<name>/staging/` (`stagingFolder`; `blobs/<sha>` in stored
  zlib form, `objects/<sha>` batch and start objects by digest, `tmp/`),
  used only under the remote's lock. `pullStage` (`e.stagingOf`,
  `e.openStage` clears `tmp/`, `e.removeStage`) replaces the in-memory
  `downloads`: `e.download` stages what a `pullNeed` names
  (`fetchObject` checks the digest as it streams; `fetchBlob` inflates
  through `teeReader`, a `flate.Reader` that copies only consumed
  bytes, into a SHA-256, refusing bytes after the zlib end; fsync, then
  rename; `st.place` fsyncs the folder, those above once per folder), step
  `remote-pull-staged` after each. `checkBlobs` (a pull, before
  planning, outside locks) checks staged blobs an earlier attempt left
  (`checkStagedBlob`), removing failures; `hasBlob` counts only checked
  or downloaded ones (`pullStage.blobs`). Reads: `batch`,
  `records(journalBatch)` (a batch without `Records` is staged),
  `eachRecord`, `count`, `start` (digest checked again; a mismatch is
  removed, `errUnstaged`). Push's `loadOwners` stages too.
* Planning holds batches by reference (`newBatches`): `stagedSources`,
  `stagedStart`, `checkEventSeqs(…, dl, bs)`, the replay one batch at a
  time; `selectPull`'s `eachNew`; `combineAliases` returns the log only.
  Derived batches and starts are staged as made (`stageBatch`,
  `putObject`; `split.stage`: forks, rewrites; combined alias batches),
  so `pullJournal` holds no payload: `Staged` (wire: `logs` as
  `{"staged": [...]}`, which older versions refuse), `StartRefs`,
  `journalFork.StartSHA`; inline journals (`Starts`, `Records`) still
  apply (`j.loader(st)`, `j.start`). `pullHeld`: `spool` (stages what
  is left, reads whole every staged batch planning didn't
  (`check`, `pullStage.parsed`: alias logs), checks start digests, fsyncs
  `blobs/`, `objects/` and up; step `remote-pull-spool`), then
  `BlobBatch.PutStaged(hash, path)` (store: rename into `blobs/` under
  the guard, or keep the stored one), `Commit`, the journal.
  `completeLog` takes a loader.
* Cleanup: `applyPull` removes the staging folder after the journal's
  removal (step `remote-pull-unstage`), and so does `recoverPull` when
  it drops a journal whose receipt is saved; `upToDate` only when no journal
  of the remote exists; refusals, failed downloads and dry runs keep it
  for the next pull. `RemoteStatusResult.Staged` / `StagedBytes`
  (`stageSize`), shown by `remote status`.
* Tests: `remote_stage_test.go` (resume after a cut blob on the GCS
  fake with the staged objects refused, each new step interrupted,
  kept on refusal and dry run and under a journal, journal forms (an
  older reader refuses; an inline journal recovers), a missing staged
  object is damage, trailing bytes, a 24 MiB blob's `TotalAlloc`, the
  heap while pulling 48 MiB of events, a forged alias batch refused
  before any journal (import and fast-forward), a truncated staged blob
  downloaded again).

On-demand local history (#101), `internal/engine/remote.go`; DESIGN.md,
"Staging", The local snapshot:

* `localBatch{ID, SHA, Count, Start, End, log}` holds no records:
  `readLog` streams a log once for the digests. `readBatches(bs, fn(i,
  recs))` reads a run of a snapshot's batches again (one
  `store.Log.ReadRange(from, to, fn)` pass per contiguous run: only that
  range is read, never the tail) and checks each against the snapshot
  (ID, offsets, count, digest), else `errLocalChanged`; `eachRecord`,
  `eachEvent`, `maxSeq`; `errStopScan` ends a scan early. Use
  `recordCount` / `Count`, never the records, for counts.
* Push: `RemotePush` wraps `remotePush` and turns `errLocalChanged` into
  `ErrPushChanged` (wrapping both); `localBatchObject(b)` makes a batch's
  object in its upload task. Pull: the unlocked plan plans again on
  `errLocalChanged` (counted against `maxRetries`); under the guard it is
  damage. `loadOwners` (before both) downloads the batches it couldn't
  read here again (`Engine.Fail` point `owners-local` lets a test change
  the log first).
* Planners keep compact indexes only: `selector.reverts`
  (`threadReverts`: revert events' seq and heads, the last seq; the old
  `threadEvents` cache is gone), `split.bindings` (per worktree, commit
  bindings → first and last batch, used by `commitBinding`),
  `prefixWrites(start, atP, bs)` (only the writes that still hold at the
  split point); `planRewrites` maps twice (find the first changed batch,
  then map, encode and stage from it). A split's thread fork still holds
  that thread's events (its copies are one batch).
* Tests: `remote_snapshot_test.go` (`heapGrowth`, `bigThread`: the heap
  of a selected and a whole push, status, a selected and a whole pull
  with 48 MiB of local events; an append after the snapshot; a batch
  replaced, cut or removed before upload; a log cut while the ownership
  index reads it), `TestLogReadRange`.

Restricted remotes (#103), `internal/engine/remote_scope.go`; CLI
`remote add --only-project REF`, `remote projects NAME
[--only-project REF]... [--unrestricted] [--discard-intent]`;
DESIGN.md, "Restricted remotes":

* `RemoteConfig.Projects` (`projects`, sorted, never empty; unset is
  unrestricted and changes nothing anywhere); `RemoteAdd(ctx, name,
  target, only...)`, `checkProjectList`. `e.RemoteProjects(ctx, name,
  RemoteProjectsOptions{Projects, Unrestricted, DiscardIntent})` →
  `RemoteProjectsResult{Projects, Intent, Gen, AutoOff}` under the
  remote's lock: refuses a pull journal naming it (`ErrPullPendingHere`)
  and a live push intent (`ErrPushIntentHere`) unless `DiscardIntent`
  (finished if its generation is on the remote, else removed); removes
  dropped projects' auto mappings first (`autoOffExcept`), then writes
  the list. Steps `remote-projects-intent`, `remote-projects-auto`.
* `remoteScope` (`newScope(c, db, nv)`, nil when unrestricted):
  `check(k)` → `scopeVerdict{in, why, complete}`; a thread's
  (`thread`, `threadIn`, `tie`) are the projects of every worktree
  `tiedTo` its events (any `worktree`, `heads`, `detached`, `left`),
  owned by it (either side's docs) or shared, and its parent must be in
  scope too (cycles and unknowns fail closed). `more` adds remote
  events not here (pull: `eachRemoteTie` over staged batches, asking
  `need`; push and status: `allHere`, push `strict`, so an incomplete
  verdict is out, naming `lackingFrom`). A pull defers what it can't
  place yet (`publication.deferred`: roots, references, forks) to the
  round after its downloads, and checks named objects the remote
  doesn't have too. `selection(remoteToo)` is `--all` (listed projects plus
  optional thread roots, `optional`; for a pull unchecked, reading no
  log: `selectPull` checks each with the plan's PairDB and `more`,
  leaving out one gone or out of scope before its worktrees become
  roots, deferring one whose events aren't staged; only those kept
  are in `sc.optional`, so one left out that a project's ownership
  roots again refuses out of scope).
* Selections: `selectPush(…, scope)`, `selectPull(…, opts, extra)`
  (`PullOptions.scoped`/`optional`, set by `RemotePull`, which also
  caps `Allow` at the list); `scopeRoots`, `scopeRefer` (before
  coverage; a `refCredit` to an out-of-scope thread is withheld,
  `publication.withheld`, if the other side holds no other history of
  it, else refused), `scopeCheck` (every object once closed);
  `refTie` (push: a published thread's shares and every worktree its
  whole log names; pull: new events), `refParent`, `refRevert` (were
  `refCredit`). `RemoteRefusal.OutOfScope`; `PushResult.Withheld`,
  `PullResult.Withheld`; pull's `scopedForks` (whole pull: the remote's
  forks of what it brings in); `checkAllowed(…, scope)` checks docs and
  thread logs too, forks as what they fork: off the list is
  `OutOfScope`, off the selection's `allowed` `Crossing` (so is
  `planPull`'s split, by `pub.scope.projects`).
* Auto: `configureLocked` refuses a project off the list
  (`ErrNotAllowed`), `AutoUsable` says why (`scopeNote`), and
  `autoSession` makes it `ErrAutoStale`. `RemoteStatusResult.Projects`
  / `LeftOut`.
* Tests: `remote_scope_test.go` (`newScopeScene`: projects P and Q, a
  guest edit of Q's thread in P; `guestEdit`), `TestRemoteProjectsCLI`.

Project spellings (#104), `internal/gitx/canonical.go`,
`internal/engine/project_lookup.go`; CLI `internal/cli/project.go`
(`project endpoint [DIR] [--ssh|--url URL|--remove]`), `adopt
--project`, `worktree create --project`; DESIGN.md, "One repository,
many spellings":

* gitx: `ParseRemoteURL` → `RemoteURL{Scheme, User, Host, Port, Path,
  SCP, Resolved}`, `Canonical()`, `CanonicalRemote(raw)` (forges →
  `https://HOST/PATH` only with no port written, or `Resolved` 22, or
  ssh.github.com:443; elsewhere a conservative URL; none for paths,
  helpers, queries, relative scp paths off forges), `ResolveSSH` (`ssh
  -G`, `SSHTimeout`).
* engine: `lookupProject(root, remotes)` → `ProjectLookup{Root, Kind,
  Identity, Canonical, Endpoint, StaleEndpoint, Candidates, Project,
  New, Ambiguous}` (own spelling unless an endpoint applies, the
  canonical URL's ID, the only equivalent by stored identity; reads
  every `project.json`, runs nothing); `Member(id)` replaces
  `ProjectID(ProjectIdentity(…)) == w.Project` everywhere a folder is
  checked against a project (`memberAt`); `choose(project)`;
  `lockIDs` (a create locks the chosen and the canonical ID, then looks
  again). New projects take the canonical URL as identity;
  `findProject(held, id, kind, ident, …)`. `CreateOptions.Project`,
  `AdoptFolderWith(ctx, dir, AdoptOptions{Project})`, `adoptIntent.Project`
  (checked before it is recorded; a retry keeps it; another
  `--project` replaces it until the worktree is published, then is
  refused); `workspaceRecord.Project` (the source checkout's, or the
  forked worktree's; `workspaceProject`). `RemoteURL.Escaped`: a git or
  HTTP(S) URL's path is kept as written; an ssh:// URL's is decoded.
  `ErrProjectAmbiguous`, `ErrNotCandidate`. Endpoints:
  `endpoints/<folder-key>.json` (`store.EndpointPath`), `Endpoint{Path,
  Origin, URL, Via, Time}`, `e.ProjectEndpoint`, `e.SetProjectEndpoint(ctx,
  dir, EndpointOptions{SSH, URL, Remove})` (folder lock; `ErrNoEndpoint`
  refusals: not SSH, `GIT_SSH_COMMAND`/`GIT_SSH`/`core.sshCommand`, ssh
  failing, no canonical form), `resolveSSH` (a var for tests).
  Duplicates: `ProjectDuplicate{Remote, Local, Canonical}` in
  `PullResult.Duplicates` (imported projects) and
  `RemoteStatusResult.Duplicates` (`projectDuplicates`). Tests:
  `canonical_test.go` (a fake `ssh` on PATH), `project_lookup_test.go`
  (legacy identities, ambiguity, endpoint, adopt intent interrupted,
  two machines), `TestProjectEndpointCLI`.

Project names and roots (#131), `internal/engine/project.go`,
`project_root.go`; `gitx.RepositoryName`; CLI `project root [DIR]`;
DESIGN.md, "The root":

* `Project.Name()` / `ShortName()` (derived, never stored):
  `gitx.RepositoryName(identity)` → the canonical form's path without
  `.git`, whole on a forge (`OWNER/REPO`), the last two segments
  elsewhere, short the last segment; else the root folder's base name,
  the identity, the ID. `ProjectInfo.Name` / `ShortName` (`name`,
  `short_name`); `project list` shows the name and a `root:` line; the
  web UI's project pages use `Name`, breadcrumbs and edit notes
  `ShortName`.
* A create no longer moves a root that holds: `e.rootHolds(ctx, p)` →
  the root's remotes, or why not (only what is known: gone, not a
  folder, `ErrNotRepo`/`ErrNotTopLevel`, a linked worktree, not a
  `Member` of p by `memberAt`), or an error when it can't be judged
  (then nothing is written: a warning); `refreshProject(ctx, held, p,
  root, remotes)` (create's `update-project` step) keeps such a root
  and rewrites `remotes` from its Git config, else takes the create's
  folder. Create's candidate is `candidateRoot(ctx, repo, root,
  remotes)` (`rootCandidate{root, remotes, err}`: the main working
  copy's own remotes for a linked worktree; one that can't be read or
  recorded is never written: a new project then has no root, with a
  warning). A folder Git calls no repository counts as one only with
  no `.git` in it. `updateProject` is still the
  one write, and refuses non-UTF-8 (`checkRecordable`).
  `moveProjectRoot` (workspace remove) and a join's root choice are
  unchanged.
* `e.ProjectRootOf(ctx, dir)` (no lock) and `e.SetProjectRoot(ctx,
  dir)` → `ProjectRootInfo{Project, Name, Root, Remotes, Problem,
  Previous, Changed}`: the project is a checkout's worktree's, else the
  folder's lookup, through the redirects (`projectOfTop`, which fails
  on a `FindCheckout` error other than `ErrNotCheckout`); the set runs
  `settableRoot(ctx, dir)` before the project's lock and again under
  it (steps `project-root-locked`, `project-root`), writes that second
  reading once; `ProjectRootInfo.Unchecked`; `ErrNotProjectFolder`
  (not a top level, a linked worktree, a managed checkout, no project
  recorded, not a working copy of it). Tests: `project_root_test.go`,
  `TestRepositoryName`, `TestProjectRootCLI`, web `TestProjectNames`.

Remote deletes and remote gc (#79), `internal/engine/remote_gc.go`; CLI
`remote delete [NAME] (--thread T | --worktree W)... [--dry-run]`,
`remote gc [NAME] [--grace DUR] [--dry-run] [--jobs N]`; DESIGN.md,
"Deleting on a remote" and "Remote garbage collection":

* `remote.Remote.Delete(ctx, key)` (exact, idempotent, durable; folder:
  each folder from `DIR/o` down opened with `O_NOFOLLOW` (`unix.Openat`),
  `Unlinkat` + that folder's fsync even when already gone, a folder key deletes
  nothing; `exists` opens the file once, and a put makes the object
  durable through its temp file, so a delete meanwhile is absence; GCS: `DELETE` retried as a read, 404 done; memory);
  conformance subtest `Delete`. gcsfake's `OpDelete` faults apply.
* Format 2 (`RemoteFormat2`): `generation.Deleted`
  (`map[objectKey]deletedObject{Logs map[log]logPos{Batches, SHA},
  Start}`) and `generation.Retire` (locations). `remoteView.Deleted`
  (with the deleting `Gen`), `Retired` (key → retiring generations),
  `RetireTimes`; `apply` → `applyDeleted` (drops logs, doc, start; later
  generations naming it are ignored for it), `applyRetire` (each must be
  the key's current location). `v.loc(key)` (`rehomeKey(gen, key)`,
  `rehome/<%012d>/<key>`, `parseRehome`, `ParseRehome`), `isDeleted`,
  `format2`, `retiredBy(key, loc)`, `payloadKind`. The view cache is
  `view-2.json` once `format2()` (`saveView` removes the other file;
  `loadView` tries both).
* Every payload read or write goes through `loc`: push's blob checks
  and uploads, `putImmutable`, `genComplete(…, loc)` (`finishPush`
  loads the receipt's view), `download(…, loc)`, `fetchObject(…, key,
  loc, …)`, `fetchBlob(…, h, loc)`. A missing object is a `staleError`
  (`notFound`); `e.movedOn(ctx, name, r, rec, err)` reads the
  generations again and says whether its key moved: `RemotePull` reruns
  `pullFrom`, `RemotePush` reruns `remotePush` (`movedError` from
  `loadOwners`), delete and gc rerun, at most `maxStale` (3) times;
  otherwise it is damage.
* `e.RemoteDelete(ctx, name, RemoteDeleteOptions{Threads, Worktrees,
  DryRun, Jobs})` → `RemoteDeleteResult{Read, Gen, Objs
  []RemoteDeleted{Key, Batches, Here}, PushPending}`;
  `*RemoteDeleteRefusal{Needed}`; `ErrDeletedOnRemote`,
  `ErrRemoteRestricted`. `remoteMaintenance` (lock, unrestricted, no
  journal, `finishPush` or, dry, `livePushIntent`). `remoteReader`
  (`newRemoteReader`, `fetch`, `each`, `start`: local batches by ID and
  digest, else staged). Step `remote-delete-gen`.
  `putImmutable(ctx, r, key, loc, data)` reports an object gone after
  `PutIfAbsent` found it as a `staleError`, and push's uploads rerun
  through `movedOn`. Push checks a thread's shares and the worktrees its
  new events name (`tiedTo`) against the remote's deletions on any
  remote, not only a restricted one.
* `e.RemoteGC(ctx, name, RemoteGCOptions{Grace, DryRun, Jobs})` →
  `RemoteGCResult{Read, Gen, Reachable, Retired, Deleted, Kept
  []RemoteGCKept{Key, Until}, Unknown, PushPending}`;
  `remoteReachable` (live batches, starts and the blobs they name, at
  their locations); `DefaultRemoteGCGrace` (24h). Steps
  `remote-gc-retire`, `remote-gc-delete`.
* Push: `publication.skip` (deleted objects: `has`/`publishesLog`
  false), roots skip them, `--thread`/`--worktree` naming one is
  `ErrDeletedOnRemote`, `selector.refer` lets `refCredit`, the new
  `refHandover` and `refAlias` stay IDs and refuses the rest
  (`RemoteRefusal.DeletedRemote`); a whole push with deletions runs
  `checkDeletedRefs` (a selector with `onlyDeleted`).
  `PushResult.DeletedRemote`. Status: `RemoteDeletedRemote` ("deleted on
  the remote").
* Tests: `remote_gc_test.go` (delete and gc round trip with the grace,
  refusals, an unpublished push's objects retired under it, a pull made
  stale by a delete and gc, every step interrupted, gc concurrent with
  two machines' pushes and pulls on a folder and the GCS fake, a lost
  delete answer on GCS, format-2 view rules), `TestRemoteDeleteGCCLI`.
* Left out of a push (#108), `internal/engine/remote_leftout.go`;
  DESIGN.md, "Left out of a push": `e.leftOutOf(db, view, scope)` →
  `*leftOut{objs (key → chain), aliases (project → reason), withheld,
  diverged}` (nil when the remote deleted nothing): a `selector` with
  `edges` set records every reference (`record`, `depEdge`; deleted
  targets only when they don't `stayID`) instead of following it, over
  every local object, its `newBatches` being everything past the common
  prefix (a diverged suffix too); then a breadth-first fixed point from
  the deleted objects (`leftOutEdge`: coverage first; handovers stay
  IDs; credits and spans withheld unless `divergedOn`, then the
  referrer joins, a span leaving out its project's alias log).
  `publication.left`/`omitted`, `isLeft`, `aliasLeft`, `leftOutList`;
  `selectPush` drops left-out project and list roots (listed), refuses
  named ones (`RemoteRefusal.DeletedRemote`, "selected; it needs …");
  `selector.referLeft`; `checkDeletedRefs` is gone. `checkNotBehind`
  skips left-out objects (a left-out alias log is compared by fields
  only; the ownership index's threads too). `PushResult.LeftOut`,
  `RemoteObjectStatus.LeftOut`, `AutoOutcome.LeftOut` (`runTransfer`
  returns it). Tests: `remote_leftout_test.go` (forks, a merge's
  cascade with a covered fork and a withheld credit, a diverged credit,
  alias spans (another machine's alias append too), another machine's
  ownership change in a left-out thread, a restricted remote, an
  automatic push).

* Applying a remote delete here (#107), `internal/engine/remote_apply.go`;
  CLI `remote pull --apply-deletes [--dry-run]`; DESIGN.md, "Applying a
  delete here": `PullOptions.ApplyDeletes` (`checkApply`:
  `ErrApplyNotWhole` for a selection, an automatic pull or a restricted
  remote, before any recovery, and again under the remote's lock);
  after the pull (`PullResult.view`, the
  state it read to) `e.applyDeletes` takes the guard exclusive and
  `planApply`s: units (`DeleteUnit{Thread, Worktrees, Why,
  Checkouts}`: a deleted thread here with the worktrees it owns here,
  or a deleted ownerless worktree), each member checked by
  `e.mismatch` against `deletedObject.Proof` (`deletedProof{OK, Logs,
  Start, Doc}`, recorded by `remoteView.proofOf` when the view applies
  a delete; a cached view without proofs, `proved()`, is replayed
  again), `checkApplyBusy` (checkouts, reservations, guest windows,
  turn/revert/delete/rename files, live leases, fork adds naming a
  member thread or worktree, adopt intents (`adoptIntents`), pending
  owner events and handovers, revert plans, other threads' windows'
  guests; in a dry run, `pullChanges`: what the pull would change
  first), then the needs: `docNeeds` / `logNeeds` (the remote
  delete's step-3 rules as edges from→to, which `remoteDelete` now
  uses too) over every local object, kept to a fixed point (an edge
  keeps only if its source is here, tombstones included).
  `PullResult.Applied` / `Kept`. The apply's journal is the pull
  journal (`pullJournal.Op` `opApplyDeletes`, `Remove` keys in order,
  `ID`; wire `logs` the string `"apply-deletes"`, which older versions
  refuse); `finishApply` removes each folder (`RemoveTree`), records
  `receipt.Applied` = the ID, removes the journal; `recoverPullFrom`
  runs it (only the journal's removal when the receipt has the ID).
  Steps `remote-apply-plan`, `-journal`, `-remove`, `-done`, `-clear`.
  `RemoteObjectStatus.MatchesDeleted`. Tests: `remote_apply_test.go`
  (apply and keep with a checkout, changed and busy copies, a kept
  child keeping its parent, a local fork, an ownerless worktree,
  refusals, an old cached view, each step interrupted, a journal a
  crash brought back after a reimport, a restriction found under the
  lock, a dry run's pull changes, an adopt intent, history of a
  worktree already gone), `TestRemoteDeleteGCCLI`. **Tombstones**
  (#119): `DeleteUnit.Tombstoned` are a deleted thread's worktrees the
  view holds as tombstones (`members()` = those + `keys()`, which
  stays what is removed); `mismatch` checks such a member against
  `viewTombstone` (`Logs`, `Start`, `Doc` with `owner` left out of both
  sides) instead of a deletion proof; `planApply`'s edges carry their
  `needKind` and `needed(ed)` decides (`going`: removed; `freezing`:
  becomes a tombstone; a freezing target is kept only by a need that
  isn't `needReplay`/`needName`; a freezing source needs only
  `needReplay`; `needParent` into a unit with a tombstone passes when
  `sameFork`: the view holds the thread with an equal `parent`). The
  journal then has `Op` and wire `logs` `opApplyTombstones`
  (`"apply-deletes-tombstones"`, `isApply`), and
  `pullJournal.Tombstone` (`journalTomb{Key, Doc}`: `worktree.json` as
  it will be); `UnmarshalJSON` refuses marks that disagree with each
  other or with the list. `finishApply` writes the documents (step
  `remote-apply-tombstone`) before any removal. **A journal that
  rewrites a document must not be readable by a version that only
  removes.** Tests: `remote_apply_tomb_test.go` (`frozenUnits`: apply
  on folder and GCS fake, a copy behind, recorded since, a checkout, a
  local-only fork, each step interrupted, the journal's marks),
  `TestRemoteTombstoneCovered`.

* Remote compaction (#109), `internal/engine/remote_compact.go`; CLI
  `remote compact [NAME] [--grace DUR] [--dry-run] [--jobs N]`;
  DESIGN.md, "Compacting the generations": format 3
  (`RemoteFormat3`): a compaction generation carries only
  `generation.Compact` (`genCompact{ForgetBefore, Checkpoint}`: the
  SHA-256 of its checkpoint's bytes); `remoteView.applyCompact` sets
  `Fence` (the first one; generations 1 to it are never removed) and
  forgets `Retired[key]` for batch and start keys under a deleted
  object (`payloadOwner`) when every retiring generation's time is
  before the cutoff, keeping the latest in `deletedObject.Forgot`
  (blob retirements stay), and, **for a compaction generation of
  format 6 only** (earlier formats are replayed by versions without
  this rule; `RemoteCompactOptions.Format`, CLI `--format 6`, writes
  one before the state asks for it, also on an idle remote and, by a
  second pass (`again`), after finishing an interrupted earlier one,
  and that generation is then `Format6`; `TestCompactForgetsByFormat`), the same for the alias
  batches of a project in `Joined` (`joinedOwner`; #123), keeping the latest in a
  copy of its `viewJoin` with `Forgot` set (`ckptJoin.forgot`, left
  out when unset; clones of a view share their joins); gc counts an
  object under such a key at a rehomed location that isn't the key's
  current one as dead, retired then (`remoteView.forgotAt`, whatever
  the key's own retirements), and **retires one at its current
  location (`view.loc(key) == loc`, checked first) from now**. The checkpoint
  `ckpt/<%012d K>` (`ckptKey`, `ckptBytes(view, history)`: canonical
  bytes through the `ckpt*` structs, members in name order, document
  field values as written, pinned by `TestCheckpointEncoding`'s golden
  bytes and digest; **a change to those structs or to the view's
  fields must keep them**) holds `history` (digests of generations 1
  to K-1) and the state after K. `newestCheckpoint` (lists `ckpt/`),
  `loadCheckpoint(k)` → `*checkpoint{Gen, History, State}` checked
  against `gen/<k>` (nil: a newer one replaced it; `digestOf(n)`).
  `loadView` and `intentFate` first run `soundChain`: the newest
  checkpoint checked, and no generation from it to the last listed
  missing (`checkChain`: a cached view or an intent mustn't cross a
  lost checkpoint's gap); `loadView`
  recognizes a receipt
  behind it by its history, and returns the state at the receipt
  (`cachedView`), or the checkpoint's when the receipt is behind it
  with no cache (a whole pull then counts every object deleted here as
  changed, for `Skipped`); `fetchGens` lists again when the next
  generation is missing or doesn't follow, and jumps to a newer
  checkpoint; past a fence the chain's end is checked by
  `chainGoesOn` (a later generation with no checkpoint past the reader
  is a lost checkpoint: damage; `replay` too). **Every generation
  is created through `createGen(ctx, r, n, data)`** (push, intent
  recovery, delete, gc's retirement, compact): after a create it
  checks `coveredGen` (a checkpoint past n: won only if its history
  gives n that digest; else the stray is removed, best effort, and the
  number is lost). `intentFate(r, intent)` → `intentOpen|Won|Lost`
  (reads `gen/<g>`, then the checkpoints) settles intents in
  `finishPush` and `settleIntent`. A view past a fence is cached only
  as `view-3.json` (`remoteView3File`; `saveView` removes the other
  two first, so an older binary replays from generation 1 and refuses
  at the fence). `e.RemoteCompact(ctx, name, RemoteCompactOptions{Grace,
  DryRun, Jobs})` → `RemoteCompactResult{Read, Gen, Checkpoint,
  Written, Fence, Forgot, Deleted, Unknown, PushPending}`:
  `remoteMaintenance(…, restricted=true)` (a restricted remote may
  compact), `replay` (from the newest checkpoint, keeping digests; an
  open compaction generation and its bytes if they match its pin),
  finish or create the compaction generation, put the checkpoint,
  save the receipt, `behindCheckpoint` (generations after the fence
  and before K, older checkpoints) deleted. Steps
  `remote-compact-gen`, `-ckpt`, `-receipt`, `-delete`. Tests:
  `remote_compact_test.go` (`onBoth`: folder and GCS fake;
  `compactScene`, `numbered`, `oldVersionReads`; each step interrupted
  and finished by either machine, a stale create, intents won and lost
  (with a stray), an offline journal, compaction and gc concurrent
  with two machines, forgetting and gc's grace, damage, an
  unreproducible pin, a stale read, a wrong or lost checkpoint under a
  cached view, a checkpoint read across a compaction (`getHook`),
  skipped objects across a checkpoint), `TestRemoteCompactCLI`.

* Automatic maintenance (#115; DESIGN.md, "Automatic maintenance"),
  `internal/engine/remote_maintain.go`, CLI `internal/cli/maintain.go`
  (`remote maintain`, `writeMaintenance`, also printed by `remote
  status`). `RemoteMaintenance` is `remotes/<name>/maintain.json`
  (`maintainFile`; ID `mt_…`, the remote's kind, location, endpoint and
  user project as pins, `GC`, `Compact`, `Every`, `Grace`);
  `MaintenanceState` is `maintain-state.json` (`Setting` = the ID; a
  `MaintenanceRun{Next, Attempts, Last}` per operation, `OpGC`,
  `OpCompact`). `e.RemoteMaintain(ctx, name, MaintainOptions{GC,
  Compact, Every, Grace, Off})` writes or removes both under the remote
  name's lock and `LockAutoState`, contacting no remote;
  `e.MaintenanceOf`, `e.RemoteMaintenanceStatus` (also
  `RemoteStatusResult.Maintenance`), `e.MaintainUsable` /
  `maintainUsable(c, m)` (pins match, remote unrestricted, and
  `RemoteConfig.ConfigID` is the one the setting holds: `saveRemote`
  clears it when `maintainPins` change, so a change undone restores
  nothing). `maintainDispatch` starts the worker at most once per
  remote and `maintainRestart`, writing `MaintenanceState.Started`
  first; `maintainPass` writes it too before running, and passes over
  a remote whose state can't be written; the run that records clears
  it. Behind a join's journal nothing is started, except, through
  `startForJoin` (stamp `locks/maintain-join-start.json`), for a
  journal a worker left.
  `maintainDue(now)` lists due operations from local files;
  `maintainDispatch` (called by `AutoDispatch`, which now starts the
  worker for maintenance whatever the project) returns the warnings
  (`maintainReport`, once per outcome) and whether any is due;
  `autoDue` counts maintenance too. `AutoRun` calls
  `maintainPass` when `autoPass` did nothing: one operation, through
  `RemoteGCOptions.auto` / `RemoteCompactOptions.auto` (a
  `*maintainRun{id, lockWait}`), then `updateMaintainState` records
  outcome and next attempt together if the setting's ID is unchanged
  (`classifyMaintenance`: skipped or failed, waits for a person or
  not). **The worker's lock is the claim: no claimed mark is written.**
  `remoteMaintenance(…, auto)` is the automatic entry: `maintainSession`
  (the name's lock within `maintainLockWait`, else `ErrMaintainBusy`;
  the setting read again under it, `ErrMaintainStale`, before the
  remote is opened), a restricted remote refused for compaction too,
  an intent left alone (`ErrPushIntentPending`, never `finishPush`).
  `remoteCompact` returns `ErrNoFence` for an automatic run when the
  replayed view has no fence. **An automatic run must never settle an
  intent, finish a person's journal, make a first compaction or run
  with a grace under `MinMaintainGrace`.** Steps `maintain-run`,
  `maintain-record` (and gc's and compaction's own). Tests:
  `remote_maintain_test.go` (`clock`, `maintain`, `maintenanceOf`,
  `autoRun`, `stopAtStep`: the setting's rules, gc due and not due on
  folder and GCS fake, no fence then compaction, an intent, a journal
  and a busy lock left alone, a setting replaced, turned off or
  restricted after it was chosen, every step interrupted, transfers
  first, a fence without its checkpoint, two machines maintaining one
  remote), `TestRemoteMaintainCLI`.

* Remote tombstones (#110), `internal/engine/remote_tombstone.go`
  (the rest in `remote_gc.go`, `remote.go`, `remote_pull.go`,
  `remote_select.go`, `remote_leftout.go`); CLI `remote delete …
  --tombstone`; DESIGN.md, "Remote tombstones":
  `RemoteDeleteOptions.Tombstone`; `RemoteDeleteResult.Tombstoned`,
  `Descendants` (`RemoteDescendant{Key, Chain}`: kept threads whose
  parent chain reaches a deleted thread, through kept threads and
  earlier deletions' `Proof.Doc`), `RemoteDeleted.WasTombstone` (an
  earlier tombstone nothing reaches any more, deleted outright by any
  later delete), `RemoteDeleteRefusal.Tombstone` (the flag would let it
  through). `docNeeds`/`logNeeds` emit a `needKind` (`needReplay`,
  `needName`, `needShare`, `needOwner`, `needParent`, `needOwnership`,
  `needRevert`); `remoteDelete` closes over them (`reached`: set
  worktrees, with the flag, and existing tombstones that live kept
  objects need by replay or name, then by tombstones' own replay; a
  share keeps only an existing tombstone). Format 4 (`RemoteFormat4`):
  `generation.Tombstoned` (`genTombstone{Logs, Start}`: the position
  the view must hold), written when a delete tombstones or leaves a
  kept direct child's parent deleted. **In the view a tombstone lives
  only in `remoteView.Tombstoned`** (`viewTombstone{Doc (owner ""),
  Gen, Logs, Start}`), out of `Logs`/`Docs`/`Starts`, so code that asks
  those sees it as absent, and later generations naming it change
  nothing: `applyTombstoned`, `isTombstoned`, `isGone` (deleted or
  tombstoned), `anyGone`, `heldLog`/`heldStart`/`heldDoc`/`heldLogs`
  (live or tombstoned), `revive(k)` (back into the live maps: a full
  delete's `applyDeleted`, and `planPull`'s private clone of the view
  for a tombstone it imports or fast-forwards). `remoteView.Format4`
  (the first format-4 generation, for good): every later compaction
  generation and checkpoint is format 4 (`ckptFormat`; `ckptState`
  gains `format4` and `tombstoned`, `ckptTomb`, both left out when
  unset so `TestCheckpointEncoding`'s bytes stand;
  `TestCheckpointEncodingFormat4` pins the new ones), and the view is
  cached only as `view-4.json` (`remoteView4File`). gc's
  `remoteReachable` and `remoteReader` read tombstones; compaction
  forgets none of their retirements. Push: roots and `skip` leave a
  tombstone out (`PushResult.TombstonedRemote`), naming it is
  `ErrTombstonedOnRemote`, `selector.refer` asks `tombCovers(k, pos,
  kind)` (credits, handovers, alias spans and ties: yes; ownership: no;
  else `e.frozenReach(db, view, k)` ≥ pos: the same start and the
  common prefix's last sequence), else `RemoteRefusal.DeletedRemote`
  or, unnamed, the left-out set (`leftOutOf` starts from `anyGone`);
  `followThread` skips a parent `sameDeletedParent` (the remote's
  document of that thread already names it), so a kept fork publishes
  and a new fork of a deleted thread stays left out. Pull: `planPull`'s
  `refer(from, k, pos)` → `referTomb` for fork origins (unless the
  local worktree already has that origin), edit and merge sources and
  bases, and new thread events' numbered heads: absent here → imported
  through `asTombstone` (a local tombstone, no owner); a local
  tombstone that is a prefix → fast-forwarded; any other copy must
  satisfy the position (`frozenReach`) else `RemoteRefusal.Tombstoned`
  before any journal; a selection checks the tombstone's project
  (`Crossing`, `OutOfScope`); `selectRoots` refuses a named tombstone
  and roots, for a project, the threads the owner index says owned its
  tombstones; `planPull`'s `takes(k)` (absent here, or a shorter
  prefix tombstone: revive in the plan's view, once) is shared with
  the selection (`selectPull(db, nv, frozen, takes, …)`,
  `pullSelector.referTomb`: a replay or head reference takes it into
  the pull set and follows its own references; others name it only),
  and `reachOf` caches `frozenReach` per plan. Push's project roots
  count a local tombstone the remote keeps too when finding the
  project's earlier conversations. Local `thread delete` keeps a
  tombstone a surviving thread's events name at a head
  (`handedOverBy`).
  Scope: a thread the remote holds whose parent it deleted is out of
  scope (`threadIn`). Status: `RemoteTombstonedRemote`,
  `RemoteObjectStatus.Frozen` / `LocalMore`; `mismatch` says a unit's
  worktree is tombstoned, not deleted. Tests:
  `remote_tombstone_test.go` (`tombScene`, `isLocalTombstone`; folder
  and GCS fake; the view's rules, refusals, heads, live, detached and
  diverged copies, each delete and pull step interrupted, gc and each
  compaction step with a tombstone's start at a rehomed location, a
  stale writer, restricted remotes, descendants),
  `TestRemoteTombstoneCLI`.
* Placing a deleted parent (#120), `internal/engine/remote_placed.go`;
  DESIGN.md, "Placing a deleted parent": `remoteDelete` records
  `deletedObject.Placed` (sorted project IDs) for each thread of its
  set that a kept thread's remote `parent` names (`forked`), computed
  by `placeDeleted(view, rr, id)` from the pre-delete view alone (the
  thread's events through `tiedTo`, remote owners, `shares`, worktree
  projects by `heldDoc` or a deleted worktree's sound `Proof.Doc`
  through `view.Joined`, the parent recursively or its own
  `placedOf`; nil when unplaceable, **and each thread on the chain
  must place on its own account**: a parent with no projects places
  none of its forks), shown as `RemoteDeleted.Placed`.
  **A delete that records one is of format 7** (`RemoteFormat7`,
  `generation.placing()`; `applyDeleted` refuses `placed` in any
  other format, off a thread, or not `validPlaced`); it sets
  `remoteView.Format7` and, if unset, `Format4`; `ckptFormat` is 7
  from then on (`ckptState.format7`, `ckptDeleted.placed`;
  `placedSound` in `parseCheckpoint`), the cache `view-7.json`
  (`remoteView7File`). **Non-compaction generations are told apart
  by their format, compaction ones follow `ckptFormat`** (a format-6
  compaction is accepted early only while `ckptFormat` < 6). Scope:
  `remoteScope.threadIn` → `placedParent(id, p, projs)` for a held
  fork of a deleted parent: `placedOf` (needs `Proof.OK`),
  `remoteParent(id)` naming `p` and agreeing with a local copy's
  parent and event, no recorded project joined on the remote but
  unapplied here; else out of scope with the reason.
  `transferProjects` follows the parents (local and remote, as
  `parentsOf`) of each thread a transfer names or that owns a
  worktree of its projects, adding each deleted parent's recorded
  projects, so `relevantJoins` finds their joins before the transfer.
  `parseCheckpoint` refuses negative format marks. Tests:
  `remote_placed_test.go` (the generation's and checkpoint's rules; a
  chain of two deletes; a thread tied to nothing stays format 4; a
  parent tied to nothing places no fork that is),
  `TestRemoteTombstoneRestricted` (no record refuses; a record lets a
  restricted pull and push through, also where the parent's copy is;
  the scope's rules for a doctored record), `TestRemoteTombstoneCLI`.
* Trimming tombstones (#118), `internal/engine/remote_trim.go`; CLI
  `remote trim-tombstones [NAME] [--dry-run] [--jobs N]`
  (`remoteTrimCommand`); DESIGN.md, "Trimming tombstones":
  `RemoteTrim(ctx, name, RemoteTrimOptions{DryRun, Jobs})` →
  `RemoteTrimResult{Read, Gen, Tombstones, Trimmed []RemoteTrimmed{Key,
  Log, Was, Batches, Seq, By}}`; `ErrTrimMissing` (a reference past a
  tombstone's frozen end). It opens the remote through
  `remoteMaintenance` (unrestricted, an interrupted push settled),
  reads every held log (`remoteReader.each`, and `eachOf(lk, batches,
  fn)` for one batch), and plans: `docRefs` (a worktree's
  `fork_origin`) and `recordRefs` (a record's `src`, merge `base`, an
  event's numbered heads; returns the record's sequence) emit
  `posRef{to, seq, why}`; live objects first, then each tombstone's
  kept batches to a fixed point. **A cut is after a whole batch, and
  the references of every record that batch keeps count.** Format 6
  (`RemoteFormat6`): `generation.Trimmed` (`genTrim{Logs}`,
  `trimPos{Was logPos, Batches, SHA}`), nothing else in the
  generation; `applyTrimmed` checks both ends and **replaces the
  `viewTombstone` with a copy** (clones of a view share their
  tombstones), setting `viewTombstone.Whole[log]` (`wholeDigest` of
  the batch list as frozen) the first time a log is cut.
  `remoteView.Format6` (for good): `ckptFormat` is 6 from then on
  (`ckptState.format6`, `ckptTomb.whole`, left out when unset;
  `parseCheckpoint` refuses `whole` without `format6` and a null
  tombstone, `trimSound`), the view is
  cached only as `view-6.json` (`remoteView6File`). Losing the
  generation number plans again (`maxRelist` times). `mismatch`
  (`--apply-deletes`) accepts a copy whose batch list is the kept one
  or hashes to `Whole`. Steps: `remote-trim-plan` (before the
  generation), `remote-trim-gen` (after it). Tests:
  `remote_trim_test.go` (`trimScene`, `machine.trim`; folder and GCS
  fake: the cut, gc, a new machine, a whole copy applied, a format-6
  checkpoint; a chain of two tombstones; a lost number and a stop
  after the generation; refusals; the view's rules),
  `TestRemoteTrimCLI`.

Web UI (#124), `internal/web` (`server.go`, `pages.go`, `render.go`,
`templates/*.html`, `static/app.css`, `static/app.js`, all embedded);
`internal/engine/history.go`, `turns.go`, `blame_state.go`; CLI
`internal/cli/serve.go` (`serve [--addr 127.0.0.1:0] [--open]`);
DESIGN.md, "Browsing the history":

* store: `store.OpenReadOnly(root)` (creates nothing; `ReadOnly()`):
  every write (`WriteJSON`/`WriteFile`/`RemoveFile`/`RemoveTree`, blob
  puts, `Log.Append`/`Sync`/`Truncate`, every lock but the guard)
  returns `ErrReadOnly`; `Lock(ctx)` with no keys takes the blob guard
  shared through a read-only descriptor on the existing lock file
  (`readGuard`; `ErrNeverWritten` when there is none), and still
  refuses under a pull's or join's journal, recovering nothing. **A new
  store write path must call `s.writable()`** (`TestOpenReadOnly`).
* gitx: `gitx.ReadOnly(ctx)` makes every Git run under that context set
  `GIT_OPTIONAL_LOCKS=0`, `GIT_NO_LAZY_FETCH=1`, `GIT_TERMINAL_PROMPT=0`.
* engine: `e.BlameState(ctx, StateRef, path, maxBytes)` → `*BlameResult` for a
  recorded state (no checkout; conflicts in disk form; `ErrNotFound`,
  `ErrSubmodule`, `ErrBinary`; Git under `stateContext`, a commit
  page's `gitx.Budget` (#133): the base commit's blame over it is a
  warning, its lines without commits; a checked-out commit's is
  `ErrTooLarge`, and the page shows the file without blame;
  `TestBlameStateBudget`, `TestStateBlameBudget`; `blamer.maxBlob`,
  read through `blamer.blob`: a recorded version over `maxBytes`,
  an earlier one too, is `ErrTooLarge`, #128), with `blamer.memIndex`: checked-out
  commits are followed through `memoryCommitIndex(project)` (built from
  the worktree logs' commit records), never `CommitIndex`.
  `e.StateFiles(ref)` → the state's manifest and conflict disk entries.
  With `memIndex`, `gitBlame` uses `blameFromBase` (the base commit's
  own blame matched by a line diff), never `git blame --contents`,
  which runs the path's clean filter (`TestBlameStateRunsNoFilter`).
  `derivedEvent(evs, wt, seq)` is `blamer.event`'s rule, shared.
  `decodeLogRecord(kind, raw)`.
* `e.NewHistory()` → `*History`; `View(ctx)` → `*HistoryView`, an
  in-memory index of every worktree's log, revalidated per call (the
  last batch's ID and offsets: unchanged, extended, or read again):
  `Worktrees`, `Worktree(id)`, `Head(wt)`, `BatchOf(wt, seq)`,
  `Record(wt, seq)` (`Record{Seq, Batch, Edit, Merge, Commit}`),
  `BatchRecords`, `Threads(wt)`, `GroupEdits([]TurnEdit)` →
  `[]EditGroup` (a turn's consecutive edits at a path by one author
  fold into one while nothing else wrote it; `SingleEdits` folds
  nothing), `Warnings`. `e.DiffEntries(ctx, path, from, before, after,
  maxBytes)` → `[]FileDiff` (memory blobs; `ErrTooLarge`).
  `v.ThreadHistory(id)` → `ThreadHistory{Thread (nil: deleted), Events,
  Items []ThreadItem{Turn, Event, Unmatched, Hidden}, Outside, Orphans}`
  with `Turn(seq)`, `OrphanTurn(seq)`, `HiddenEvent(seq)`; `ThreadTurn{Opening, Replies,
  Reports, Hidden, Edits}`. Openings are marked (#125):
  `Event.OpensTurn` (`opens_turn`, a `*bool`: absent in old logs and
  on every event the hooks record for no prompt; `ev.Opens()`,
  `engine.OpensTurn(b)`), set through `MessageOptions.OpensTurn`: true
  by the hooks' `prompt` (prompts and turn-opening notifications) and
  by `finishHandover`'s prompt message, false by the hooks'
  `notification` (one that opens no turn). `ThreadHistory`: true opens
  a turn; false opens none and ends none; an agent's `system` message
  that says nothing opens a turn only on evidence (`prompt_id`, an
  edit's `event`, a report's `turn`) and otherwise ends the turn (a
  reply after it is `Unmatched`), wherever it is in the log
  (`TestThreadHistoryMarkedOpenings`,
  `internal/hooks/opens_turn_test.go`). **A new hook path that records
  an agent's `system` message must say which it is.**
* Turn titles, `internal/web/titles.go`: `promptTitle(text, n)` names
  a turn everywhere one is named (a file's gutter, `turnLink`, a
  `wrote:` hit, `threadTitle`): the first line, or for a hand-back or
  task notification (`generatedTitle`: `hooks.ParseHandback`,
  `hooks.ParseTaskNotification`, by text whatever the role; a bare
  opening tag, or text from the opening tag to the closing one, too) "Report from subagent ID: …" / "Background task
  finished: SUMMARY"; `turnBody.Title` shows it above the message
  (`turn-title`), `openingLabel` labels the message
  (`TestPromptTitle`, `TestGeneratedTurnTitles`).
* web: `web.Listen(addr)` (loopback IPv4 only), `web.NewToken()`,
  `web.New(eng, addr, token)` (needs a read-only store) → `*Server`
  (`URL()`, `HTTPServer()`, `ServeHTTP`: headers, method, Host, Origin,
  token, then `route`). Limits are vars: `RequestTimeout`, `GuardWait`,
  `MaxBlames`, `MaxBlameBytes`, `MaxLines`, `MaxMessage`. Handlers are
  `request` methods in `pages.go` (`projects`, `project`, `threads`,
  `tree`, `file`, `edit`, `turn`, `turnDiff`, `thread`; `search` in
  `search.go`, `timeline` in `timeline.go`, `mark` in `watch.go`); pages that read
  blobs run inside `withGuard`, and `tree` and `file` wholly inside it
  (`guarded`: the link's batch check and the state's read under one
  hold); `render` buffers, and `?fragment=1`
  renders a page's `fragment` template. **Pages have no inline script or
  style** (the CSP forbids them: `TestAccess` checks), and every link
  goes through `s.u(path, kv...)`, which adds the token. A new page: a
  template in `templates/` listed in `parseTemplates`, a route, and a
  line in `TestPagesRender` (its crawl follows every link).
* Tests: `internal/web/web_test.go` (`newScene`: an agent's turns
  through `hooks.RunEvent`, a person's sync, a fork, a revert; every
  page, a crawl, PairDB and `.git` unchanged byte for byte; access
  refusals; stale links; a deleted thread; gc holding the guard and a
  pull journal → 503; serving while syncs run),
  `internal/engine/history_test.go`, `TestOpenReadOnly`,
  `TestServeCLI`.
* To look at it: build a demo PairDB under a temporary `PAIRTREE_HOME`
  (never the default) and run `pair-tree serve` there; against the
  default PairDB it only reads.
* Syntax highlighting and noticing new history (#130);
  DESIGN.md, "Syntax highlighting" and "Noticing new history".
  `internal/highlight`: `highlight.For(name)` → `*Lang` (nil: none; by
  extension or whole name, tables in `langs.go`), `lang.Line(State,
  line)` → `[]Token{Class, Text}` (classes `Comment`, `String`,
  `Number`, `Keyword`; "" plain) and the state after, `lang.Lines`;
  `MaxLine` (4096: longer lines plain). A table-driven scanner, linear
  time (`TestBounds`); **a new language is an entry in `langs`, a case
  in `TestLanguages`**. web: `highlightFile(name, lines, runs)` (file
  and commit-file pages) and `highlightDiff(*diffFile)` (in
  `diffFiles`: per hunk, old and new sides apart) fill
  `codeLine.Toks` / `diffLine.Toks`, rendered by `{{template "src"}}`
  as `<span class="t-c|s|n|k">`; `MaxHighlightBytes` (512 KiB, a var).
  Tests that look for code in a page compare after `code(body)` strips
  the spans (`sc.page` does). Watching (`watch.go`): `rq.watchThread(th)`,
  `rq.watchWorktree(v, wt)`, `rq.watchProject(v, project)` set
  `request.watch` (`watch{URL, Mark}`), which `render` puts in the
  layout's hidden `#grown` bar on a 200 page that isn't a fragment.
  Marks: `threadMark(v, thread, last event batch)` (plus the count of
  the thread's edits in every worktree, guest edits too,
  `HistoryView.ThreadEdits`, and the last batch of each of
  `HistoryView.ThreadWorktrees`: commit records), `worktreeMark` (`HistoryView.LastBatch`),
  `projectMark` (its worktrees and their last batches). `/mark?t=T |
  w=W | p=P` (`request.mark`, no lock): `Server.polled` runs one poll
  at a time and makes a new view only when
  `e.HistorySignature()` (stats of every worktree's document and log:
  size, modification and change times, device and inode, so a
  same-size replacement within one tick shows; `TestHistorySignatureReplaced`)
  changed since the last poll's (`History.refresh` skips a log whose
  file is the one it read: `historyLog.stat`, trusted once older than
  `HistoryRacy`; `TestHistoryViewStat`); a thread's last event batch comes
  from `e.LastEventBatch` → `store.Log.TailID(window)` (the last
  closing line in the log's last `EventsTail` 64 KiB, nothing
  validated). `app.js` polls every 15 s while visible, one request at
  a time. Tests: `highlight_test.go` (both packages), `watch_test.go`
  (`watched(page)`, `sc.poll`; under gc and a pull journal; a guest
  edit; a new worktree of a project), `TestLogTailID`.
* Search (#129), `internal/web/search.go`, `templates/search.html`;
  DESIGN.md, "Search": `/search?q=…[&p=PROJECT|&w=WT][&kind=threads|
  files|code][&i=1]` (`request.search` → `searchPage`, wholly inside
  `guarded` when it reads states or blobs: files, code, `wrote:`).
  `request.scope` (`scope{project, worktree}`, set by `project`,
  `state` and `edit`) gives the header's box (`page.Search`,
  `s.searchBox`) its hidden field; the search page has its own form.
  A `searchRun` makes the sections: `threads` (`ParseQuery`,
  `SearchThreadsContext`, then `messageHits` per thread shown: `wrote:`
  turns through `e.EditTouches`, then the messages holding a word, each
  with its turn's URL), `files` (words in the path, the same entry at
  the same path listed once: `entryKey`), `code` (the query as one
  literal string per line, exactly as sent, `GetBlobMax`, binary
  skipped, lines past `MaxLines` not searched, results by blob hash
  reused; stops at its limit of lines shown or at `run.out()`, the
  five-second `run.fctx`). `worktrees()`
  orders the heads read. Marking: `markAll`, `excerpt`, `foldIndex`
  (segments, `{{template "segs"}}`; never `template.HTML`). Limits are
  vars: `MaxQuery`, `SearchTime`, `MaxSearchBytes`, `SearchPreview`,
  `SearchResults`, `MaxFileHits`, `MaxThreadHits`. The CSP's
  `form-action` is `'self'` for this form. engine:
  `SearchThreadsContext(ctx, q)` (`SearchThreads` wraps it; checks the
  context between threads and log batches), `EventsContext`,
  `StateAtContext`, `StateFilesContext`, `ThreadHistoryContext` (each
  stops between a log's batches; the plain ones wrap them), `Query.InProject` /
  `InWorktree` (set by callers only; `tiedWorktrees`, `inScope`),
  `EditTouches` (exported). Tests: `internal/web/search_test.go` (each
  kind, scopes and widening with a second project, every limit, the
  guard held exclusive → 503, the access checks on the form's request,
  PairDB unchanged, `TestMarking`), `TestSearchThreads`.
* Timeline (#126), `internal/web/timeline.go`,
  `templates/history.html`; `internal/engine/timeline.go`; DESIGN.md,
  "A worktree's timeline": `/w/WT/history[?to=SEQ&b=BATCH]`
  (`request.timeline`; no guard: the index alone). engine:
  `v.Timeline(ctx, wt, to, limit)` → `[]TimelineEntry{Kind
  (TimelineEdits|TimelineMerge|TimelineCommit), First, Last, Batch,
  Batches, Start, End, Author, Origin, Thread, Event, Guest, Edits,
  Paths []TimelinePath{Path, From, Op, Seq, Count}, Src, Merge, Commit, Turns,
  Outside}`, newest first, and the record to continue from (entries are
  runs of edits with one `timelineKey`; a merge record joins the edits
  before it in its batch); `v.CommitTurns(ctx, wt, rec)` → `[]CommitTurn{
  Thread, Event, Paths, Last}` and the edits outside any turn (per
  matched path, the edits back to the latest earlier version a commit
  record matched before the *first* record that matched the same edit,
  so a later record changes nothing and a same-content rewrite holds
  the same turns:
  `pathIndex`, `held`, `after`, built once per view); `v.eventOf(ctx,
  wt, ed)` (the edit's turn; for old edits `turnSteps`, derivedEvent's
  answer by binary search, `v.steps` caches per thread and worktree).
  `e.CommitSummaries(ctx, project, commits)` → `map[sha]CommitSummary{
  Commit, Subject, Author, Time}` under `gitx.ReadOnly` and
  `gitx.WithoutReplacements` from `e.projectFolders(project)` (root,
  then checkouts; `maxSummaryRepos` 6; objects over `maxSummaryBytes`
  skipped by `gitx.ObjectSizes` before reading; text cut to
  `maxSummaryText`). web limits: `HistoryPage`, `HistoryPaths`, `HistoryTurns`, `SummaryWait`;
  `s.historyURL(v, wt, to)`, `rq.turnLink`, `rq.threadLink`. Tests:
  `internal/web/timeline_test.go` (`newHistory`: commits, a merge, a
  brought commit on top of `newOpenScene`), `internal/engine/
  timeline_test.go`.
* Commit pages (#127), `internal/web/commit.go`, `templates/
  commit.html`, `ctree.html`, `cfile.html` (the blame table is the
  shared `code` define in `parts.html`); `internal/engine/
  commit_view.go`; DESIGN.md, "Commits in the browser":
  `/p/P/commit/SHA` (`request.commit`), `/tree?dir=` (`commitTree`),
  `/file?path=` (`commitFile`: a blame slot, then `withGuard` around
  the blame only), `/diff?path=` (`commitDiff`, the `diff` page);
  `commitOf` redirects a hex prefix. engine, all under
  `commitContext(ctx, maxObject)` (`gitx.ReadOnly` +
  `gitx.WithoutReplacements` + a new `gitx.Budget`: `maxCommitBytes`
  1 MiB per object, `maxCommitOutput`, `maxCommitRead`) in
  `e.commitRepo(ctx, project, commit)` → `heldCommit{repo, raw,
  parent}` (first of `projectFolders` holding it and its first parent,
  else holding it; `maxCommitRepos` 12): `e.GitCommit` →
  `GitCommit{Project, Commit, Parents, Author, Committer, AuthorTime,
  CommitTime, Message, Changes, NoParent, TooMany}` (`ErrTooLarge`),
  `e.ResolveCommitPrefix` (one commit across the folders),
  `e.CommitTree(ctx, project, commit, dir)` (one folder),
  `e.CommitBlob(…, path, maxBytes)` → `CommitBlob{Entry, Size, Data}`,
  `e.CommitDiff(…, path, maxBytes)` (the path's two entries by
  `PathAt`, the diff through memory blobs and `diffFiles`; no lock, no
  `git diff`; `ErrNoParent`), `e.CommitAliasOf`; `gitPath` (a commit's
  paths, not `CheckPath`); `tooLarge(err)` (budget → `ErrTooLarge`);
  `v.CommitRecords(project, commit)` (`historyLog.commits`; latest
  first), `v.CommitIndex(project)` (in memory), `v.TurnCommits(ctx,
  edits)` → `[]TurnCommit{Commit, Worktree, Project, Seq, Paths}` (the
  reverse of `CommitTurns` through `pathIndex.boundary`),
  `v.BlameCommit(ctx, project, commit, path, maxBytes)` (a `blamer`
  with the view's index and live aliases; `blamer.revisionLines`,
  shared with `revision`; under a budget `gitText` returns
  `gitx.ErrBudget`, never remembered, and `blamer.rewrites` turns it
  into a warning, the commit not followed, instead of failing). gitx:
  `PathAt`, `LsDir`, `ObjectSizes`; `Budget{Object, Output, Total, Alloc}`,
  `WithBudget`, `ErrBudget` (checked in `runCmd`'s output writer and
  `readObjects` before an object is allocated; `Alloc` is
  `GIT_ALLOC_LIMIT`, the engine's `maxCommitAlloc`, a var); `ReadOnly`
  now also overrides `log.showSignature` and clears `core.fsmonitor`
  (`readOnlyConfig`, as `-c` on the command line: **empty, never
  "false", which Git up to 2.35 runs as a hook**) and makes `Blame` pass `--no-ignore-revs-file
  --no-ignore-rev`; `Blame` reads `--porcelain` (`parseBlame` keeps
  each commit's metadata from its first mention). web:
  `rq.runs(v, res, project)` (Git runs link to commit pages, followed
  lines noted), `rq.turnCommits`, `failCommit`; limits `MaxCommitFiles`,
  `MaxCommitRecords`, `MaxCommitTurns`, `MaxTreeEntries`,
  `MaxTurnCommits`. Tests: `internal/web/commit_test.go` (`newCommits`:
  `newHistory` plus an unrecorded rewritten copy and an aliased copy of
  its second commit), `internal/engine/commit_view_test.go` (a shallow
  clone, the budget), `TestReadOnlyRunsNoVerifier` (a fake `gpg`).
* Comparisons (#128), `internal/web/compare.go`, `templates/
  compare.html`; `internal/engine/state_diff.go`; DESIGN.md,
  "Comparing states": `/w/WT/diff?from=A&to=B[&fb=&tb=]`
  (`request.compare`; `from` defaults to 0, a fork's origin state; no
  `to`: a redirect to the head's), `/w/WT/diff/file?…&path=`
  (`compareFile`, the `diff` page), `/w/DEST/merge?src=SRC[&seq=&b=
  &sseq=&sb=]` (`mergePreview`; SRC in DEST's project) and
  `/merge/file?…&path=` (`mergeFile`), all inside `guarded`;
  `/w/WT/history?pick=SEQ&pb=BATCH` chooses a state (`pickBody`,
  entries' `PickURL` / `CompareURL`). `rq.compared` / `rq.merged`
  resolve and pin the states (`rq.pinned`, `rq.seqParam`);
  `s.compareURL`, `s.mergeURL`, `s.pickURL`, `s.stateLink`.
  `rq.credit(v, project, ref, fds, out, only)` gives a diff's added
  lines their runs from `BlameState` of `ref` (`diffLine.Kind` / `Run`,
  `diffFile.Credited` / `Credit`; the `diffs` template's gutter); with
  `only` (a merge: the source's files) just the paths whose new entry
  is the source's. Limits: `MaxDiffFiles`, `MaxMerges`,
  `MaxBlameBytes`; a merge preview takes a blame slot. engine:
  `e.DiffStates(ctx, from, to StateRef, StateDiffOptions{Path,
  MaxBytes, MaxMerges})` and `e.DiffMergeStates(ctx, dest, src, opts)`
  → `*WorktreeDiff` (no `Path`: the changed paths by their entries, no
  contents read, no hunks; with it: that path's `FileDiff`s with
  hunks, `ErrNotFound` if it doesn't differ, `ErrTooLarge` over
  `MaxBytes`); `DiffWorktree`'s merge case and they share
  `e.mergeDiff`; `diffFiles(ctx, …)` = `changedFiles(ctx, a, b)` (renames
  paired through queues per contents and per contents and name;
  stops with `ctx`) + `diffHunks`; `e.newDAGContext(ctx)` and
  `e.findMergeBase(ctx, dag, …)` (one DAG for the ancestry check and
  the base, read under the context);
  `previewMerge(…, mergeLimits)` sets `Merger.limits` (content merges
  counted, blobs read through `e.blobWithin`), and with `MaxBytes`
  Git reads under `stateContext`. Tests: `internal/web/
  compare_test.go` (`newCompared`: a rename, a binary file, a fork
  with edits on both sides, a conflict), `internal/engine/
  state_diff_test.go`.
* Long files (large-file pages); DESIGN.md, "Reading without
  writing" (kept blames) and "Turns and their edits" (the index's
  count): `internal/web/kept.go`: `rq.blameState(v, ref, path)` is
  how a page blames a state's file (**never `BlameState` directly**):
  from `Server.kept` (`kept.get` / `put` / `expire`; `KeepBlames` 16,
  `KeepBlameBytes` 64 MiB by `blameSize` (text + `blameLineBytes` a
  line), `KeepBlameFor` 5m, vars) when the same `(worktree, seq,
  path)` was blamed while `HistoryView.Replaced()` hasn't moved, else
  made in a blame slot and kept, tagged by a view made **after** the
  blame (`keepable`: not when either view has warnings, the count
  moved meanwhile, or that view lacks a log the blame read,
  `BlameResult.Read`). **Its caller must be inside `rq.guarded`** (the
  argument is in its comment). The result is shared: read it, never
  change it. `Server.blamed` (tests) runs before a blame is made.
  engine: `History.replaced` / `historyLog.origin` (a new one
  whenever a log is read from its start); `History.View` stops with
  `ctx` inside a log too (`store.Log.ReadBatchesFromContext`: asked
  before each line; `expiring` in `history_test.go` and `doneAfter`
  in `log_test.go` are contexts done after N checks).
  `blamer.prefetch(lg, ahead)` reads the next `prefetchWindow` (32)
  versions of the walk, in its order, up to `prefetchWorkers` (8) at
  a time into `b.lines`, for a chain of `prefetchMin` (8) or more,
  reporting nothing (`content` fails as before); `fileOf(path,
  ent)`. **`b.memo` is a cache, written only by `blamer.keep(key, fb)`**:
  a walk (`blamer.at`) keeps its last version and one in `memoEvery`
  (32) on the way, all within `memoBudget` (64 MiB by the engine's
  `blameSize`; plus `memoKeyBytes` a key; `b.kept`, `b.keepBudget`,
  `b.order`, `b.refs`); past it `keep` drops every other key, least
  lately kept or used first (`b.used`: a memo hit, a walk's start),
  never the keys of the last `memoKeep` (2) distinct versions,
  whatever their size. **`b.lines` holds a version only while
  `b.need` counts a walk's step still to apply it**: `at` adds each
  window's hashes (`blamer.needed`), gives each back once applied and
  the rest however it ends (nested walks share the counts); `content`
  and `prefetch` store only a needed hash (`startOf` needs its own
  while it follows its parent, so a chain of forks shares one copy; a
  conflict's read is never held), and nothing is left after a blame.
  `at`'s walk back stops at
  any kept version, so nothing may rely on a record of a chain being
  in `b.memo`, or on one edit having one `*lineOrigin` (a start's
  does: `b.starts`). `b.reads` counts versions read, for tests (#135;
  `TestBlameKeepsFewVersions`, `TestBlameKeepsWhereItStarted`,
  `TestBlameSameContentAgain`). `difftext.Diff` numbers only the
  lines between the common start and end of the two files (the
  others on demand, for `slideRuns`, which takes a `line(i)`
  function), and `store.getBlob` starts its buffer from the stored
  size. Tests: `internal/web/large_test.go` (`largeScene(tb, lines,
  edits)`, `serveHome`, `fetch`; `BenchmarkLargeFile` and
  `BenchmarkLargeFileKept`: 9,000 lines, 600 edits),
  `TestBlameStateLongHistory`, `TestBlamePrefetchWindow`,
  `TestHistoryViewStops`, `TestLogReadContext`.
* Comparison follow-ups (#134): `rq.credit(v, project, from, to,
  fds, out, only)` credits added lines from the blame of `to` and
  removed lines from the blame of `from` (the old name for a rename),
  each through `rq.creditLines(v, project, ref, path, df, op,
  lineOf)` (`op` "add" or "del"; returns the note when it can't);
  in a merge preview a file merged from both sides goes through
  `rq.creditMerged` (the merged file rebuilt from the destination's
  blob and the engine's hunks, checked line by line; its added lines
  credited where a `difftext.Diff` of exact lines against the
  source's file matches them; in a conflict, lines that read as
  markers, `conflictMarker`, take no part); a preview's file is the
  source's when its type and hash are (not `Equal`: the mode may be
  the destination's).
  `rq.noFile(v, wt, seq, path)` is the page for a path a state lacks
  (`errNoFile`): of the earlier records of the path or a folder
  above it, the latest whose state before shows the file names the
  record that took it away, with links; one
  `Engine.StateShows(ctx, wt, path, seqs)` answers for all of them
  from one replay (`replayVisit`; `shows(m, path)` is
  `diskFiles(m)[path]` without making it), under `rq.withGuard`; `was` / `wb` (set by a
  file page's `stateInfo.LatestURL`, kept by `rq.state`'s redirect)
  add the comparison. Not done, with reasons in #134: keeping merge
  previews (one costs 0.14 s on real data), a total bound on a
  blame's history. Tests: `TestFileGone`, `TestMergeCreditExact`, `TestCompareStates`,
  `TestMergePreview`, `TestCompareCreditLimit`.

## Exports

`pair-tree worktree export` and `worktree exec` (#136; DESIGN.md,
"Exports: a state's files without a checkout").

* `internal/engine/export.go`: `Engine.ExportState(ctx,
  ExportOptions{Worktree, Seq *int64, Dir})` → `*Exported{Worktree,
  Seq, Path, Files, Symlinks, Conflicts, Submodules}`: the state's
  `diskFiles` through `materialize` (no cloner), under the blob guard,
  `PeekHead` for the head. **Only through a read-only handle
  (`ErrExportWritable`).** **It only makes the folder: Dir must not
  exist and its parent must; the files go into a sibling
  `.NAME.exporting-RANDOM` made, chmodded 0700 and opened through an
  `os.Root` on the parent (`exportOpen`), written by `materializeIn`
  (materialize into an open root), then `renameNoReplace` on the
  parent's descriptor (step `export-rename`; no fallback); the sibling
  is renamed or removed (`root.RemoveAll`) only while it is still at
  its name (`at`), and the result's path must still name it.**
  **An `*Exported` holds its folder open until `Close`; `Is(path)`
  says whether a path still names it, which exec asks before
  removing: close every export.** `exportPlace` refuses (`ErrExportDir`),
  with symbolic links resolved, a place inside PairDB (`os.SameFile`
  up the ancestors), a checkout (`FindCheckout`), a Git repository
  (`gitx.GitDir`: working tree, bare, Git directory) or a jj one
  (`.jj/repo` above), and a recorded checkout's path at or below it
  (`listWorktrees`: one whose folder is gone; `recordedIn` finds its
  nearest ancestor that is the export's parent by `os.SameFile`, then
  compares the next name, with `sameFolded` where `foundInOtherCase`
  says the file system ignores case: of the folder itself when it is
  there (`AskLLM`'s), else of `ExportState`'s staging folder, checked
  again by `goneCheckoutAt` right after it is made). It writes nothing in PairDB and registers
  nothing. **`engine.New` installs automatic pull recovery only on a
  writable store**: a read-only handle's locks refuse a journal.
* `internal/cli/export.go`: `worktreeExportCommand`,
  `worktreeExecCommand` (`stateFlags`: `--worktree`, `--at`;
  `SetInterspersed(false)` so the command's flags are its own). **Both
  open PairDB read-only** (`a.openReadOnly`, `opensStore`). `execIn`:
  the command in its own process group (`Setpgid`; `Foreground` when
  pair-tree is the terminal's foreground group, handed back after,
  a failed start included; `gitx.Env()` for its environment),
  SIGTERM to the group on the context's end, SIGKILL after `execGrace`
  (10 s), the group killed when the command ends, the folder removed
  only if `os.SameFile` with the one made, and at once when the
  command can't start. The exit status is `ProcessState`'s, 128+signal
  for a signalled one. **`exitError{code}` makes `Execute` return a
  command's own exit status, printing nothing.**
* Tests: `TestExportState`, `TestExportStateReadOnly` (engine),
  `TestWorktreeExportExec`, `TestWorktreeExecTerminated` (cli).

## Thread notes

Thread notes (#138), `internal/engine/note.go`; CLI `thread note`
(`internal/cli/thread.go`); DESIGN.md, "Thread notes":

* **A note is a `system` message with `Event.Label` (and `Event.Ref`)
  and `opens_turn: false`, not an event kind of its own**, so older
  versions and every reader of messages treat it as a notification
  that opened no turn. `Event.IsNote()` tells. `e.AddNote(ctx, thread,
  NoteOptions{Label, Ref, Text, Author})` → `*Event` goes through
  `AppendMessage` (`MessageOptions.Label`, `.Ref`): the thread's locks,
  heads as they are, no sync. `checkNote` holds the shape and the
  limits (`MaxNoteLabel` 64 characters, `MaxNoteRef` 2048 bytes,
  `MaxNoteText` 64 KiB, `DefaultNoteLabel`), and `appendEvents` calls
  it for every message with a label or a reference. **A note's text
  starts with `noteHeader` (`[LABEL] REF` and a clause saying it is a
  note from outside the conversation), quotes what the note says line
  by line (`noteQuote`) and holds no control characters but line ends
  and tabs, so it is complete, safe and plain about its origin
  without its fields (an older version drops them from copies it
  writes); `Event.NoteBody()` is what the note says: readers of notes
  use it, not `Text`.**
* **Nothing derives state from a note's label, reference or text
  (but a review's records, whose reference starts with
  `reviewRefPrefix` and which only review.go writes: `newNote` refuses
  that prefix, and `appendEvents` any message whose text reads as a
  record unless `Event.record` is set), and Pairtree names no tool a
  note may come from: keep both.** `noteText(label, ref, says)` is a
  note's message text.
* Shown by `thread show` in every format (`noteHead`, `noteBody`:
  control characters escaped, tabs kept), the web thread page
  (`pages.go`: a `message` with `Ref`/`RefURL`, linked only for
  http(s), not cut), and `blame --why` (`blameRuns`' `notes`: from the
  turn's prompt to its reply, up to the run's latest edit, the last
  `whyNotes`). The CLI reads a text from stdin through a limit and
  refuses one past it before trimming. `hooks.transcriptWith` quotes a
  note as outside material, with its label, author and reference.
* Tests: `TestThreadNote` (engine), `TestThreadNoteCLI`,
  `TestBlameWhyCLI` (cli), `TestThreadNotePage` (web),
  `TestWorkspaceForkSession` (hooks).

## Edit notes

#139. docs/DESIGN.md, "Edit notes".

* `internal/hooks/editnote.go`: `handler.editNote`, called by
  `toolStart` after its locks are released when the window was opened
  and nothing denied the tool. Through `within` (`editNoteBudget`), for
  the first three files a scoped agent tool's paths have that are
  looked at (counted after the checks, not cut before): `realFile`, `showable`,
  `Engine.EditNoted`, the checkout's settings, `Engine.MarkEditNoted`,
  then `editNoteFor` (`editRanges`, `Engine.Blame` with
  `BlameOptions.Recorded`, lines of other threads' `sync` edits grouped
  by author and turn); the texts are added to `Result.Context`. Each
  note and warning is kept, under a mutex, as it is made, so those made
  before the limit stand when it passes (`editNoteLooking` is a test's
  hook into each path).
* **Everything a note costs runs through `within`: in a goroutine,
  under the limit, abandoned when it passes. Nothing for a note may run
  on the hook's own path, under its locks or as a synced write. The
  work gets copies of what it reads and touches nothing of the
  handler's (its warnings come back as values).** `handler.editBusy`
  says leftover work still runs; `handle` then skips `autoDispatch` (an
  automatic pull takes the blob guard alone, which a leftover blame may
  hold).
* Marks: `Engine.EditNoted`, `Engine.MarkEditNoted`
  (`internal/engine/session.go`): files in
  `sessions/AGENT/SESSION.edit-noted/`, created with `O_EXCL`, no lock,
  no fsync, at most `MaxEditNoted`. `Engine.Sessions` skips the folder
  (it isn't a `.json` file).
* **Lines are found lazily**: `Event.lines` (unexported, set by
  `claudeCodeLines` and `codexPatchLines`) is called per file being
  looked at; a contract event names them in `Event.Lines`. Claude
  Code: `editLines` applies an `Edit`'s or `MultiEdit`'s `textEdit`s
  in turn, keeping which stretches of the text are still the file's
  (`TestEditLinesInTurn`). Codex:
  `codexHunks` parses the patch, `placeHunks` / `seekLines` place
  hunks as Codex's apply_patch does and name removed lines only.
  **When lines can't be told exactly, name none (the whole file): a
  note must not claim lines it isn't sure of.**
* **A note is asked for by `Adapter.EditNotes` (Claude Code, Codex) or
  an event's `edit_notes`; set neither for an agent whose tool-start
  hook can't give the model context: files would be marked for notes
  nobody reads.** The recorded fixtures' events carry neither
  `edit_notes` nor `lines`, which is why the native adapters use the
  flag and the lazy lines.
* **A note quotes nothing a person or another machine wrote but
  authors' names (`oneLine`) and the file's paths (`showable`,
  `shellQuote`). Keep it so: it goes into an agent's context.**
* Contract: `Event.EditNotes`, `Event.Lines` (`LineRange`; tool.start
  only, at most `maxLineRanges`), in `schema.json`. Settings:
  `Settings.EditNotes` (**a `json.RawMessage`, so that a value of the
  wrong type can't fail the whole file's decoding and with it strict
  mode**), `NoteEdits()`. `BlameOptions.Recorded` skips the git blame
  for git-only lines.
* Tests: `TestEditNote` (who gets one, once, own lines, git-only
  lines, whole file, settings), `TestEditNoteBudget` (and marks),
  `TestEditNoteWithin`, `TestEditNoteNames` (links, unshowable paths),
  `TestEditNoteLines` (locate, both adapters, Codex's hunk placing),
  `TestEditNoteEvent`, `TestEditNoteText`; `TestSettingsEditNotes`
  (engine).

## Review threads

Review threads (#16), `internal/engine/review.go`; CLI `thread review
start|guide|verdict|apply|show` (`internal/cli/review.go`); DESIGN.md,
"Review threads":

* A review thread is a fork (`ForkOptions.review`, a `*reviewFork`):
  `forkHeld` refuses a failed sync and anything but one source
  worktree before it writes, appends `reviewFork.events` (the start
  record, then the guide) **in the batch of the copied events**, and
  only then (step `review-title`) titles the thread "(review)": a
  start that stops earlier leaves an interrupted fork, no review, and
  a title that can't be written is `Forked.Warnings`, not an error. `e.StartReview(ctx, thread,
  ReviewOptions{At, Name, Author, Guide, HasGuide})` → `*Forked` checks
  the records with trial IDs first, so a bad guide makes nothing.
* **Records are notes whose reference is `ReviewRecord.ref()`
  (`pair-tree-review/1 KIND review=R [of=T#E] [base=WT@SEQ]
  [candidate=WT@SEQ]`); `ReviewRecordOf(ev)` reads one from the first
  line of the message's text (`noteSays` ends it), never from `Label`
  or `Ref`, and `ReviewBody` its text the same way: a copy without
  the fields reads the same. A record counts only in the thread its
  `review=` names. `parseReviewRef` takes only the exact line `ref()`
  writes (known fields, those of its kind, in order, re-rendered and
  compared), and `appendEvents` refuses a message that reads as a
  record without `Event.record` (unexported, not stored: set by
  review.go, `MessageOptions.record`, and `forkEvents`' copies): keep
  both, since the text is all a record is.** Kinds `ReviewStart`, `ReviewGuide`,
  `ReviewApprove`, `ReviewRequestChanges`; labels `review`, `guide`,
  `verdict`. Another version's reference (`pair-tree-review/2`) is no
  record.
* `e.Review(thread)` → `*Review{Thread, Of, Base, Candidate, Start,
  Guide, Verdicts, Head, BaseHead}` from the visible events, or
  `ErrNotReview`: no fork, no start record of its own, a start that
  disagrees with `Thread.Parent`, or a candidate whose `ForkOrigin`
  isn't the base. `Head` and `BaseHead` are -1 for a worktree that is
  gone.
* `reviewAppend(ctx, review, author, record)` appends a record
  **under `ThreadLocks` and `OwnerEventLocks`, after
  `FinishOwnerEventsHeld`, reading the review and calling `record`
  for the kind, pins and text there**. `e.AddReviewGuide(ctx, review,
  text, author)`; `e.AddVerdict(ctx, review, VerdictOptions{Decision,
  At, Text, Author, NoNote})` → `*VerdictAdded{Event, Base, Candidate,
  Of, Note, NoteError, NoteRef, NoteText}`: the candidate must be
  owned by the review; without `At` it pins the recorded head and
  refuses unless every checkout holds exactly it (`aheadOrBehind`:
  `localStatus` under the held locks; local changes, rescued saves,
  unrecorded conflict work, remote changes, awaiting submodules, a
  pending sync, or a checkout that can't be read); **the verdict is
  appended first and decides the result**, then step `review-note`,
  then `AddNote` in the reviewed thread (label `review`, reference
  `R#EVENT`, the reasons' first line cut at `maxVerdictLine`), whose
  failure, a cancelled context included, is `NoteError` and no error.
* `split.mapReview` (remote_split.go, from `mapEvent`) maps a
  record's `of=` as `planRewrites` maps `Thread.Parent` and its states
  with `mapState`, in the text and, if set, `Ref`; `review=` stays.
  **A review here only whose reviewed thread and base both fork maps
  as one** (`split.reviewJoint`, before `planForks`: `split.joint`,
  review thread → start record, when its event or base is past the
  prefix and the base isn't before it): `of=` and the thread's
  `Parent` to the thread's fork, `base=` and the candidate's
  `ForkOrigin` (`jointCandidate`) to the worktree's
  (`TestReviewRemoteSplitJoint`).
  `split.mapVerdictNote` maps the `R#EVENT` reference of a `review`
  note when R forked and the event is past its prefix.
* `e.ApplyVerdict(ctx, review, event, MergeOptions)` →
  `*VerdictApplied{Review, Of, Verdict, Merge}` (event 0: the last
  verdict): the destination is `verdictDest` (the base's worktree,
  unless `OwnedAt` the reviewed event doesn't name it, as after a
  split, whoever owns it now: then the worktree there,
  not the candidate, that `forksAfter` the base, at a state strictly
  after it; ambiguous refuses), resolved again under
  `mergeLocks(candidate, destination)` and the review thread's lock,
  where it reads the review again, finds the verdict among
  `Review.Verdicts`, checks the reviewed thread owns the destination
  (no tombstone), and calls `mergeHeld` with **`MergeOptions.srcSeq`
  (unexported): the source is `StateAt(src, seq)`, its checkouts
  aren't synced and `mergeIncluded` is skipped**. It appends no event.
  CLI `reportMerge` (merge.go) prints a merge for `worktree merge` and
  `thread review apply` alike.
* CLI: `noteHead` prints a record by its kind and `isNote` takes one
  without a label for a note, `thread show` starts a review with
  `reviewLine`; `readText` (an argument or stdin through
  the note limit), `indentText` (shared with `noteBody`).
* Tests: `TestReviewStart`, `TestReviewStartRefuses`,
  `TestReviewStartInterrupted` (every fork step and `review-title`),
  `TestReviewVerdict` (pins, record parsing, forged records),
  `TestReviewVerdictCheckout` (behind, conflict work),
  `TestReviewVerdictNote` (interrupted at `review-note`, cancelled,
  a long reason, the reviewed thread gone), `TestReviewStartUntitled`,
  `TestReviewRemoteSplit`, `TestReviewRemoteSplitOwn` (two machines),
  `TestReviewApply` (the pinned record, not the head; blame; twice;
  the last verdict; a copied verdict; the reviewed thread detached),
  `TestReviewApplyNone`; `TestThreadReviewCLI`,
  `TestThreadReviewApplyCLI`.

## Model-backed commands

Summaries and answers by a language model (#15),
`internal/engine/llm.go`, `llm_ask.go`; CLI `llm set|show|unset`,
`thread show --format summarize|highlights` and `thread ask`
(`internal/cli/llm.go`, `tty_linux.go`, `tty_darwin.go`); DESIGN.md,
"Model-backed commands":

* Providers: `$PAIRTREE_HOME/llm.json` (`store.LLMPath`, `llmFile`: by
  project ID), updated under `store.LockLLM` (`locks/llm.lock`, taken
  alone), written by `writeLLM` with mode 0600. `LLMProvider{Name,
  Argv}`; `e.SetLLMProvider(ctx, project, name, argv)` (finds the
  executable now, stores an absolute path), `e.llmExecutable` (it
  follows the path one name at a time; **every link's folder and the
  final file's must be outside PairDB, checkouts and Git or jj
  repositories, and the file executable:
  `ErrLLMExecutable`; called by set and by every run, which executes
  the resolved file**; `e.placeIn` in export.go says what a folder is
  inside, for it and for `exportPlace`), `e.LLMProviderOf(project)`
  (`ErrNoLLM`; `check` refuses a stored entry without an absolute
  command), `e.LLMProviders()`, `e.UnsetLLMProvider` (the ID as
  written). **Nothing in a repository and no remote sets a provider; a
  project join carries none over.**
* `e.ThreadProjects(thread)`: the projects of the worktrees a thread
  owns, attached or had at an event (`tiedWorktrees` without guests).
* `e.ThreadLLMRequest(ctx, thread, LLMRequestOptions{Kind, From, To,
  MaxBytes, ExcerptBytes})` → `*LLMRequest{Format, Task, Coverage,
  Sources, Bytes}`: **only visible user and agent message text, with
  `THREAD#EVENT` and role**; `clipUTF8`; the latest sources that fit:
  from the last event back, each sized alone (`LLMSource.size`, an
  upper bound) against what the empty request leaves, stopping at the
  first that doesn't fit, so **nothing larger than the limit is ever
  encoded**. `ErrNothingToSend`. The
  task's text is `llmRules` plus `llmTasks[kind]`: Pairtree's own,
  never recorded text. It reads only.
* `e.AskLLM(ctx, provider, request, timeout)` → `*LLMAnswer{Text,
  Truncated, Stderr, StderrTruncated, Unknown}`: runs argv directly in
  a new temporary folder that `exportPlace` accepts (`os.TempDir()`,
  resolved by `resolveDir`, which puts a relative path after the
  working folder uncleaned so `..` after a link follows the link, is checked with `exportAround` before the folder is
  made, since checkouts recorded below it are no concern; then the
  folder itself with `exportPlace`; outside PairDB, checkouts and
  repositories), `req.Bytes` on stdin, `gitx.Env()`
  plus `PWD` as its environment, output through `capped` writers
  (`LLMAnswerBytes`, `LLMStderrBytes`; never blocks the command), **in
  a process group of its own that is killed on cancellation, at the
  timeout and when the command has ended, always before `cmd.Wait`
  reaps it** (`awaitExit` in `procwait_linux.go`, `waitid` with
  `WNOWAIT`, and `procwait_darwin.go`, a kqueue `NOTE_EXIT`; if it
  fails the group is killed all the same and its error returned;
  `Cancel` does nothing once `waited` is set); `citationRE` finds the citations no source has.
  A failure returns the answer so far with the error.
* `e.AskLLMRequest(ctx, AskOptions{Project, Question, Terms, Threads,
  MaxThreads, MaxBytes, ExcerptBytes})`: `AskTerms(question)`
  (`askStop`); every unarchived thread of the project (`tiedWorktrees`
  without guests; a named thread may be archived and must be the
  project's) is scanned for sendable messages holding a term; hits
  are ranked by distinct terms, then time; each is taken with its
  neighbours (`clipAround` for any message that is a hit, at
  `unlowered`'s place in the recorded text, `clipUTF8` for the
  others) where `LLMSource.size` fits, a hit that doesn't being
  passed over, from at most `MaxThreads` threads that gave a source;
  sources
  are sorted thread by thread. `LLMTask.Question`, `LLMCoverage{
  Project, Threads, Terms}`. `llmLimits` and `LLMRequest.seal` are
  shared with `ThreadLLMRequest`. No hit: `ErrNothingToSend`.
* CLI: `sendModel(cmd, flags, modelRun{req, what, part, provider,
  thread})` is the one path from a request to an answer (preview,
  approval, run, printing) for `showModel` and `threadAskCommand`.
* CLI: `thread show` and `llm show` open PairDB themselves
  (`opensStore`): **the two model formats and `llm show` with
  `a.openReadOnly()`**, the other formats with `a.openDefault()`.
  `showModel` (thread.go sends the two formats there before any
  other format's work): `--preview` writes `req.Bytes` to stdout and
  the notice to stderr; else `threadProvider` picks the project
  (`--project`, the only one, or the current folder's among several);
  without `--send` it asks on `askTerminal()` (nil unless stdin and
  stderr are terminals, `unix.IoctlGetTermios`; a variable tests
  replace) after writing the request to stderr as `termJSON` gives it
  (the same JSON, with DEL, 8-bit controls and the characters that
  reorder a line as `\u` escapes, which encoding/json leaves raw;
  `TestTermJSON`; `--preview` writes the exact bytes). `termText` escapes
  what is printed from the command (`commandLine` for its argv).
  `modelFlags.set` refuses the flags with other formats; `--all` is
  refused with these two.
* Tests: `TestLLMProvider` (executables in a repository or a
  checkout, links into and out of one, the file's mode),
  `TestThreadLLMRequest` (what is left out, clipping, the latest that
  fit, text that grows when encoded, a range, reading only),
  `TestAskLLM` (exact stdin, the folder, caps on both streams, invalid
  UTF-8, failure, silence, timeout, a child left running, `GIT_DIR`, a
  link retargeted into a repository, cancellation, `$TMPDIR` in a
  repository);
  `TestThreadShowByModel` (no provider, no terminal, declined,
  approved with the previewed bytes, `--send`, `--json`, escapes,
  citations, other projects, a failing provider, a tracked script,
  nothing created in or as PairDB, unset, history unchanged);
  `TestAskLLMRequest` (ranking, neighbours, order, what is left out,
  other projects, archived and named threads, terms, limits, nothing
  found), `TestClipAround`, `TestThreadAsk`. They run shell scripts as providers: no network.
