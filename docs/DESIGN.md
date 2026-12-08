# Pairtree design

Pairtree is a local-first tool for working with coding agents on a Git
project. It records every edit an agent or a person makes, in order, alongside
the conversation that caused it. The CLI is `pair-tree`.

This document describes the model and the on-disk formats. The
[README](../README.md) covers usage.

## Concepts

### Thread: where work happens

A **thread** is a conversation with an agent. It can stand alone, or it can
work on one or more projects. When it works on a project, the thread owns a
Pairtree worktree for that project. Messages and file edits are recorded
together, in order, so the thread is the basic unit of work.

* **Persistent.** Leave and come back; the conversation and files are kept.
* **Parallel.** Each thread gets its own isolated worktree by default, so
  several agents can work on one project at the same time.
* **Revertible.** A thread can be rewound to an earlier point. The
  conversation and the thread's worktrees rewind together.
* **Forkable.** A fork copies the conversation and the worktrees at a point,
  and then evolves on its own until you merge it back.

### Project: what you give the agent

A **project** is a folder that is the top level of a Git repository with a
configured remote. If there are several remotes, one must be named `origin`.
Pairtree imports every file Git tracks, plus untracked files Git does not
ignore. Ignored files (build output, `.env`) stay where they are. The
repository stays a normal Git repository.

### Pairtree worktree: where the work lives

A **Pairtree worktree** is a copy of a project's files whose history is
recorded edit by edit in **PairDB**. It is not a `git worktree`: it is the
recorded history of a set of files. A thread has one worktree per project it
works on.

A **checkout** is a worktree materialized as real files on disk, so terminals,
editors and build tools can use it. Pairtree keeps checkouts and worktrees in
sync in both directions. A worktree can have several checkouts.

```
thread (conversation with an agent)
  └─ works on ─▶ project (a Git repository folder)
                   └─ via ─▶ Pairtree worktree (files + history, in PairDB)
                               └─ mounted as ─▶ checkout (real files on disk)
```

## PairDB layout

PairDB lives in `$PAIRTREE_HOME`, by default `$XDG_DATA_HOME/pairtree`
(`~/.local/share/pairtree`). Everything is plain files: JSON documents,
append-only JSON Lines logs, and a content-addressed blob store.

```
$PAIRTREE_HOME/
  blobs/ab/cdef…            zlib-compressed file contents, named by SHA-256
  projects/<project-id>.json
  threads/<thread-id>/
    thread.json             title, parent, archived, attached worktrees
    events.jsonl            messages, attaches, reverts (append-only)
  worktrees/<worktree-id>/
    worktree.json           project, base commit, parent, checkouts
    edits.jsonl             every file edit, in order (append-only)
    head.json               cached manifest at the latest edit
  checkouts/<checkout-id>.json   path, worktree, last-synced manifest
  sessions/claude-code/<session-id>.json   session → thread mapping
  locks/                    advisory locks
```

### Edits

Every change to a worktree is an **edit**: one line in `edits.jsonl`.

```json
{"seq":12,"time":"2026-12-08T10:00:00Z","path":"src/main.go",
 "before":"3f2a…","after":"9c1d…","mode":"100644",
 "thread":"thread_…","author":{"kind":"agent","name":"claude-code"},
 "origin":"sync"}
```

`before`/`after` are blob hashes; an empty `after` is a delete. `origin`
records how the edit was captured: `import`, `sync`, `merge`, `revert` or
`fork`. A worktree's state at sequence `n` is the base manifest with edits
`1..n` applied. `head.json` caches the latest state.

Commits made in a checkout are recorded as `commit` entries holding the
commit SHA and the edit sequence at that moment, so attribution can follow
code into Git history.

### Thread events

`events.jsonl` holds messages (`role`: `user`, `agent`, `system`), worktree
attach and detach, and reverts. Each message records the **heads** of the
thread's worktrees at the moment it was recorded. That is what makes revert
exact: the files at any point of the conversation are known.

Reverting appends a `revert` event naming the target event. Later messages are
hidden from the default transcript but stay in the log. Worktrees are restored
by appending `revert` edits, so file history is never rewritten.

## Sync

A checkout remembers the manifest it last agreed on with its worktree. A sync:

1. Scans the checkout: `git ls-files -co --exclude-standard`, plus paths added
   with `pair-tree add`. Size and mtime short-circuit rehashing.
2. Local changes (disk ≠ last-synced) become edits in the worktree, attributed
   to the current author and thread.
3. Remote changes (worktree head ≠ last-synced) are written to disk.
4. If both sides changed a path, a three-way merge runs (`git merge-file`).
   Conflicts are written with markers and reported.

`pair-tree watch` runs syncs continuously. Hooks such as the Claude Code
integration call sync after each tool call, so every agent edit is recorded
with the agent's name.

## Checkouts

Managed checkouts live in `<project>/.pairtree/worktrees/<name>`. Pairtree adds
`/.pairtree/` to `.git/info/exclude`. Each managed checkout is its own Git
clone, not a `git worktree`:

* the source remote keeps its original name (e.g. `origin`), and
* a `local` remote points back at your project folder, so an agent can
  `git push local <branch>` to hand you a branch.

When a checkout is created Pairtree runs `.pairtree/prepare` (or
`.agents/prepare`) and symlinks the ignored files listed in `.pairtree/linked`
(or `.agents/linked`) from the project folder.

A project folder can also be **adopted** as a checkout with
`pair-tree worktree mount REF DIR --existing-checkout`. That is not isolated.

## Merging worktrees

`pair-tree worktree diff DEST --merge SRC` previews and
`pair-tree worktree merge SRC --into DEST` applies. The merge base is the
nearest common state in the worktrees' fork ancestry, or the shared base
commit. Clean merges become `merge` edits in the destination. Conflicting text
files get conflict markers; conflicts are listed and the command exits 1.

## Agent blame

`pair-tree blame FILE` attributes each line to the thread, person or agent, and
time of the edit that last wrote it. It replays the file's edits with a line
diff. Lines with no Pairtree record are reported as `git-only`, with the
commit from `git blame`. `--revision REV` uses recorded `commit` entries to
map a committed file back to the edit history.

## Out of scope for now

Hosted sync between machines, sharing and organizations, cloud runners,
review threads and LLM-backed commands (`thread ask`, summaries) are tracked as
roadmap issues on GitHub.
