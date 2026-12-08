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
| 4 | 4 | Sync engine: scan, transactions, displacement, recovery | 3 | **next** |
| 5 | 6 | Threads: create, list, show, append, archive, delete, search | 1, 2 | can run in parallel with 3 and 4 |
| 6 | 10 | Claude Code integration: hooks, tool windows, leases | 4, 6 | |
| 7 | 5 | Merge policy and conflicts, `resolve` | 4 | |
| 8 | 7 | Revert a thread | 4, 5, 6 | |
| 9 | 8 | Fork threads; diff and merge worktrees | 5, 6 | |
| 10 | 9 | Agent blame and commit tracking | 4, 8 | |

Until issue 5 lands, a sync that finds a path changed both on disk and in
the worktree must refuse with a clear error rather than guess: with one
checkout per worktree, as when dog-fooding, that case only comes from a
bug.

Issues labelled `roadmap` are out of scope until the MVP is done.

## Dog-fooding

Develop Pairtree with Pairtree as soon as it can record anything. Each
stage starts when the issues it needs have landed; the change that lands
the last of them switches this section's status to "active" and says how
to set it up.

1. **Manual recording** (needs 2, 3, 4; status: not yet). Adopt the repo
   folder as a checkout, so jj keeps working as usual:
   `pair-tree worktree create --from-working-copy`, then
   `pair-tree worktree mount REF . --existing-checkout`. Run
   `pair-tree watch` while you work, or `pair-tree sync` before every
   `jj describe` / `jj new`. Use the default `$PAIRTREE_HOME`, never a
   test's.
2. **Automatic recording** (needs 6 and 10; status: not yet). Install the
   plugin from `integrations/claude-code/` and set `"adopt": true` in
   `.pairtree/settings.json`, so every agent session is a thread with its
   edits recorded.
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
  else the path) and `ProjectID`, derived from the identity, so a create
  finds its project without a search: hold `ProjectLock(id)`.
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
  (`ErrOwned`). They check only that the thread ID is well formed:
  **issue 6 must add the check that the thread exists and the `attach` /
  `detach` events in the thread log.**

`internal/cli` (cobra) and `cmd/pair-tree`: `worktree create|mount|list|attach|
detach`, `--json` on every command; the root opens `store.OpenDefault()`.
`--thread` defaults to `$PAIRTREE_THREAD`. `internal/gittest` builds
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
  Synced{Seq, Manifest}, Pending}`; `Pending{Batch, Synced, Ops[]{Path,
  From, To}}` is a placeholder for issue 4 to fill in and change as
  needed. **`Worktree.Checkouts` (`[]CheckoutRef{ID, Path}`) is the
  source of truth**: a record no worktree lists is ignored. Read with
  `Checkout(id)`, `Checkouts(w)`, `CheckoutAt(path)` (path absolute,
  symlinks resolved); lock sets with `WorktreeLocks(ids...)`.
* `EnsureExcluded(ctx, repo)` adds `/.pairtree/` to info/exclude. Adopt
  doesn't call it: sync must, before it creates `.pairtree/` in a
  checkout.
* The `tree` writer in `materialize.go` creates entries without following
  links (`os.Root` per folder, checked against `Lstat`) and fsyncs them.
* gitx: `Clone`, `AddRemote`, `RemoveRemote`, `RenameRemote`,
  `RemoteURLs` (effective fetch and push URLs), `AddURL`, `AddPushURL`, `Fetch`, `HasCommit`, `DetachAt`, `SetUnborn`,
  `GitPath`, `Ignored` (check-ignore), `Env`. store: `Locks.Retain`
  releases all but some held locks.
* CLI: `worktree mount REF [DIR] [--existing-checkout]` prints the
  folder; `worktree list` shows checkouts.

Not written yet: `internal/difftext`, `internal/hooks`,
`integrations/claude-code/`. The planned layout is in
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
* **Design changes:** if the implementation needs the design to change,
  change `docs/DESIGN.md` in the same commit and say why in the message.
* **Writing:** describe Pairtree's features on their own terms. Don't
  compare it to, or say it is modelled on, other products, in repo files,
  commit messages, issues, PRs or review threads.
