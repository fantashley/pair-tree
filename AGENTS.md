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

**The MVP issues are all done** (the table below is their record). What's
next: the follow-ups still open (`gh issue list --state open` without
the `roadmap` label, and anything labelled `dogfood` or `mvp`: #98,
which needs a recording from an authenticated Claude Code, and #72,
which is notes until one of its cases bites), then the roadmap (`gh
issue list --label roadmap`), in an order the lead picks. GitHub issues are the
source of truth; each links the design sections it implements: read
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
| 8 | 7 | Revert a thread | 4, 5, 6 | done |
| 9 | 8 | Fork threads; diff and merge worktrees | 5, 6 | done |
| 10 | 9 | Agent blame and commit tracking | 4, 8 | done |

With the MVP done, issues labelled `roadmap` are in scope.

**Model-backed commands** (#15, done): `thread show --format
summarize|highlights` and `thread ask QUESTION` hand a request to a
provider the lead sets per project (`pair-tree llm set`). **Never set a
provider in the default `$PAIRTREE_HOME`, and never pass `--send`
there**: which command the project's conversations go to is the lead's
decision. `--preview` sends nothing and is safe anywhere.

**Agent integrations** (#19, #22): the design is settled in DESIGN.md,
[Agent integrations](docs/DESIGN.md#agent-integrations): one hook core
acting on contract events, native adapters (`pair-tree hook AGENT`) and
`pair-tree hook event` for in-process extensions. Build it in this order;
each phase is one issue, and phases 2 to 4 need only phase 1:

| Phase | # | Issue | Needs | Status |
|---|---|---|---|---|
| 1 | 52 | Hook core and contract; Claude Code moved onto it unchanged; `hook event`; models; fixture recording and replay | | done |
| 2 | 53 | Codex CLI adapter and plugin (`integrations/codex/`) | 52 | done |
| 3 | 54 | pi extension (`integrations/pi/`) | 52 | done |
| 4 | 55 | Antigravity CLI adapter and plugin (`integrations/antigravity/`) | 52 | done |

Phase 1 must keep Claude Code's behaviour exactly: every existing
`internal/hooks` test and fixture passes unmodified. Each adapter starts by
recording its agent's real payloads and checking the "to verify" items in
the design's Building order, and changes the design where they differ.
Copilot CLI (no tool call IDs) and a `pair-tree run` wrapper are deferred;
`watch --agent` covers agents without hooks.

**Remotes** (#11, roadmap umbrella): the replication model and the
`remote.Remote` storage interface are designed (DESIGN.md, "Remotes")
and built against a folder backend (`pair-tree remote`); divergence is
split into forks and conflicting fields settled (#78, done), and
diverged commit-alias logs combined (#86, done); a Google
Cloud Storage backend is built (`remote add NAME gs://BUCKET[/PREFIX]`,
#84), and push selects a project, thread or worktree (`remote push
--project[=REF]|--thread T|--worktree W`, #85, done), and pull the
same selections (#99, done), and a project's
history follows its code: pushed after a code push, pulled (its project
only) after a fetch,
when turned on per project and machine (`remote auto`, #92, done; off by
default), and a pull streams its downloads through a staging folder
(#80, done), and push, pull and status read local history's records on
demand (#101, done), and a remote can be limited to chosen projects
(`remote add --only-project`, `remote projects`, #103, done), and a GCS
remote can name a credentials file of its own instead of Application
Default Credentials (`remote add --credentials`, `remote credentials
NAME --file|--adc`, #102, done), and a clone finds its project by its
URL's canonical form, so spellings of one repository are one project
on every machine (`project endpoint`, `adopt --project`, #104, done),
and threads and worktrees are deleted from a remote and its unreachable
objects collected (`remote delete`, `remote gc`, #79, done), and whole
and automatic pushes leave out local history that needs what a remote
deleted, listing it, instead of refusing (#108, done), and a manual
whole pull can remove this machine's copies of what a remote deleted
where each is exactly what was deleted and nothing kept needs it
(`remote pull --apply-deletes`, #107, done), and a thread whose
worktrees kept history needs is deleted from a remote with those
worktrees kept as frozen tombstones (`remote delete --tombstone`, #110,
done; `--apply-deletes` turns a copy that matches a remote tombstone
into a local one, removing its thread, #119, done; `remote
trim-tombstones` cuts each tombstone's log on the remote to what kept
history refers to, #118, done; a delete records where a deleted
thread belonged, so a restricted remote still places the forks kept of
it, #120, done), and a remote's generations are
compacted behind a checkpoint (`remote compact`, #109, done; gc and
compaction run by the automatic worker where turned on per remote name
and machine, `remote maintain NAME --gc --compact`, #115, done; off by
default, never a remote's first compaction; forgetting blob retirements and
replacing the generations before a fence #116), and two projects of
one repository are joined on one machine (`project join`, #106, done;
it contacts no remote), and a join is published to a remote as a
format-5 generation that every machine's manual pull applies, so a
fresh pull yields one project (`remote publish-join NAME DROPPED
SURVIVOR`, #117, done; several pairs per run, and an automatic pull
applying a join where both projects have the same mapping, #121, done;
a compaction of format 6 (`remote compact --format 6`, or any after a
trim) forgetting the retirements of the dropped project's alias
batches, #123, done; previewing the pull after an unapplied join
#122). **Never run `remote
delete`, `remote gc`, `remote compact`, `remote trim-tombstones` or
`remote publish-join` against the lead's real remotes, and never turn `remote maintain` on in the
default `$PAIRTREE_HOME`** (the first compaction of a remote makes every
older binary refuse it, and so do the first `--tombstone` delete, the
first delete that leaves a fork of what it deletes, the first trim and
the first published join). The rest are
follow-up issues: other backends #84,
sharing and invites #81, live collaboration #82, plugin commands #83. **Never push or pull
the default `$PAIRTREE_HOME`** while trying remotes: use temporary
PairDBs (`PAIRTREE_HOME=$(mktemp -d)`).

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
     every `jj describe`, `jj new` and `jj squash`. A Claude Code session
     with the plugin enabled (stage 2; `claude plugin list` says) skips
     this: its hooks sync around every tool call, and a `pair-tree sync` run by its own Bash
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
   "$PT" adopt                      # a no-op (exit 0) if it is a checkout already
   "$PT" sync                       # records nothing: nothing differs yet
   ```

   Then run `"$PT" watch` while you work (Ctrl-C stops it), or
   `"$PT" sync` before every `jj describe` / `jj new`; add
   `--agent claude-code` when an agent made the changes, since edits are
   otherwise attributed to Git's `user.name`. `pair-tree status` shows what
   the next sync would record. `internal/cli/sync_test.go`
   (`TestDogfoodSetup`) runs these commands on a jj-colocated repository.
2. **Automatic recording** (needs 6 and 10; status: **enabled on the
   lead's machine through their Home Manager configuration**). The
   user's `~/.claude/settings.json` is generated by Home Manager, so
   `claude plugin install` doesn't last: a rebuild overwrites it (one did
   on 2026-12-08, after a real session had bound to checkout
   `co_43ly8881ue5m` as thread `thread_ng9vgvooyor3`). The lead's
   dotfiles enable it instead (`home-manager/machines/ashley-nuc.nix`:
   `local.claude.extraKnownMarketplaces."pair-tree"`, a directory source
   pointing at `/home/ashley/src/pair-tree/integrations/claude-code`, and
   `local.claude.enabledPlugins."pair-tree@pair-tree" = true`). The
   marketplace is read in place from `integrations/claude-code/` in the
   lead's clone, so edits to the plugin there take effect immediately (in
   new sessions, or after `/reload-plugins`): change it with care. Check
   with `claude plugin list`: **whenever `pair-tree@pair-tree` isn't
   enabled there, stage 1's manual sync still applies.** The hooks need
   the installed `pair-tree` to have the `hook` command (`go install
   ./cmd/pair-tree`). The repository commits `.pairtree/settings.json`
   (`{"adopt": true}`). The plugin was tested against an isolated
   `CLAUDE_CONFIG_DIR`, and a real session (`claude --plugin-dir
   ./integrations/claude-code -p …`) in an adopted temporary repository
   recorded the prompt, the reply, and the `Write` tool's file as
   `claude-code`'s.

   In the lead's clone `.pairtree/settings.json` changes nothing: the folder is already checkout
   `co_43ly8881ue5m` of `wt_ddu26z81abp8`, so the first session binds to
   that worktree's owner thread, making one (and attaching the worktree)
   since `wt_ddu26z81abp8` is detached. Since #89 each conversation is
   a thread of its own: a new session (a fresh start, `/clear`, `/new`)
   binds to the owner thread pending, and its first prompt hands the
   checkout's worktree over to a new thread titled by that prompt; a
   resumed or compacted session continues its own thread (so does a
   new ID whose agent says it continues one, `continues` in the hook
   contract: no integrated agent does). One whose thread lost the
   checkout meanwhile to new conversations is returning: its first
   prompt hands the checkout back to its thread (taking over the lease
   of an idle session of the same process, as `/resume` in a Claude Code
   window does; blocked, the prompt unrecorded, while another process's
   session records there); one whose thread lost it otherwise (detached
   or attached by hand, a revert) isn't recorded (it says how to fork).
   One live session at a time. In a fresh clone, or a Git or jj
   worktree of this repository, the first session adopts the folder
   (recording a new worktree from its working copy), replacing stage 1's
   setup steps there. `pair-tree status` shows the bound session and its
   lease; a second live session in the same checkout is told it isn't
   recorded. **Agents working in parallel** each start in a workspace
   of their own: from the lead's clone, `cd "$("$PT" workspace add
   NAME)"` (a jj workspace `../pair-tree-NAME`, adopted), start the
   agent there; it binds a thread of its own. To hand it the current
   conversation, `cd "$("$PT" workspace add NAME --fork)"` instead: its
   first session continues a fork of the current thread, given the
   conversation as context (uncommitted changes stay behind). Land its changes with jj
   as usual (the workspace shares the repository), then, from another
   folder, `"$PT" workspace remove NAME` (it refuses unsynced or
   uncommitted work; `--force` drops it). Agents without a plugin keep stage 1's manual sync, and so
   does pi until the lead enables its extension, and Codex until its
   hooks are trusted (below).

   **Codex** (#53; status: **enabled on the lead's machine through
   Home Manager**). The lead's dotfiles do it: `home-manager/codex.nix`
   has `local.codex.localPlugins`, and
   `home-manager/machines/ashley-nuc.nix` sets
   `local.codex.localPlugins.pair-tree = { path =
   "/home/ashley/src/pair-tree/integrations/codex"; plugins = [
   "pair-tree" ]; }`, so each rebuild runs `codex plugin marketplace
   add` and `codex plugin add`, refreshing Codex's cached copy in
   `~/.codex/plugins/cache/` (unlike Claude Code's, Codex's plugin is a
   copy: changes to `integrations/codex/` reach Codex at the next
   rebuild). Don't change the dotfiles or `~/.codex` yourself. The hooks
   need the installed `pair-tree` to have `hook codex` (`go install
   ./cmd/pair-tree`), and the person must trust the nine `pair-tree`
   hooks once in `codex` (`/hooks`, or "Hooks need review" → "Trust all
   and continue"), and again whenever they change. Until they are
   trusted, Codex sessions aren't recorded, so **a Codex agent keeps
   stage 1's manual sync with `--agent codex` unless `pair-tree status`
   shows its `codex` session** (and its lease, on the Codex app-server
   daemon's process, which outlives the TUI: see
   integrations/codex/README.md).

   **pi** (#54; status: **built, not enabled**: enabling it on the
   lead's machine needs the lead's approval). Once approved, a pi agent
   working on Pairtree enables it once, after `go install
   ./cmd/pair-tree`:

   ```sh
   pi install /home/ashley/src/pair-tree/integrations/pi
   ```

   which adds the folder to `packages` in `~/.pi/agent/settings.json`
   (the lead's dotfiles may manage that file instead; then add it
   there). pi loads the extension in place, so edits to
   `integrations/pi/` take effect in new sessions or after `/reload`.
   Check with `pair-tree status` in a pi session. Until then, pi keeps
   stage 1's manual sync with `--agent pi`.

   **Antigravity** (#55; status: **enabled on the lead's machine
   through Home Manager**). The lead's dotfiles do it:
   `home-manager/antigravity.nix` has `local.antigravity.localPlugins`
   (a list of local plugin folders, installed with `agy plugin install`
   on every activation, which replaces the installed copy), and
   `home-manager/machines/ashley-nuc.nix` sets it to `[
   "/home/ashley/src/pair-tree/integrations/antigravity" ]`. So changes
   to `integrations/antigravity/` reach Antigravity at the next rebuild.
   Don't change the dotfiles or `~/.gemini` yourself. The hooks need the
   installed `pair-tree` to have `hook antigravity` (`go install
   ./cmd/pair-tree`). **An Antigravity agent skips stage 1's manual sync
   once `pair-tree status` shows its `antigravity` session**; until then
   it syncs by hand with `--agent antigravity`. Check the plugin with
   `agy plugin list` (it lists `pair-tree`). To try a changed plugin
   without touching `~/.gemini`, use the live check in
   integrations/antigravity/README.md (a copy in a temporary
   repository's `.agents/plugins/`, `--settings` to trust it).

   **Garbage collection on real data.** `pair-tree gc` landed in
   5095e5a8. A `pair-tree watch` or hook started from a binary older
   than that doesn't take gc's blob guard, so before running `gc` on the
   default `$PAIRTREE_HOME`, `go install ./cmd/pair-tree` and restart
   every long-running `pair-tree watch` (and any agent session whose
   hooks might still run an older binary). Never run `gc` there from a
   test or an experiment.
3. **Using the history** (needs 7, 8, 9; status: **active** since
   2026-12-09). Use Pairtree's history in real work instead of jj
   equivalents where they fit, and report what gets in the way as a
   `dogfood` issue:
   * `"$PT" blame FILE [-L A,B] --why` before changing code you didn't
     write (a Claude Code or Codex session with the plugin is told, at
     its first edit of a file, whose the lines it changes are and the
     command to run): it shows the lines in runs, each under the agent or person
     who wrote it and the start of the prompt that asked for it
     (`thread show T --messages E-E` shows the whole message), so you
     can read why. `--revision REV` blames a commit (`main`, a jj commit id)
     from any folder of the project; commits are matched to edits by the
     sync that first sees them, so sync after `jj describe` / `jj new`
     as stage 1 says.
   * `"$PT" thread note --kind review --ref THREAD-OR-URL "…"` when
     something outside the conversation changes what you do (a
     review's verdict, a failed CI run): one line on what it asked
     for, so `blame --why` shows it under the lines it caused.
   * `"$PT" thread revert T --to EVENT` to undo an agent's turn (find
     EVENT with `thread show T`) instead of `jj restore` or `jj undo`:
     it restores the files and hides the turn, and blame credits restored
     lines to their first authors. It refuses while a tool runs.
   * `"$PT" thread fork T [--at EVENT]` to try an alternative in parallel
     (mount its worktree with `worktree mount`), then `"$PT" worktree
     diff DEST --merge SRC` to preview and `worktree merge SRC --into
     DEST` to bring it back; `worktree diff REF [--since SEQ]` shows what
     a worktree changed.
   * `"$PT" thread review start [T] --guide FILE` to have a thread's
     work reviewed in a thread of its own (mount its worktree for
     suggested changes), `thread review verdict R
     approve|request-changes "…"` to record the outcome with the exact
     states it is about, and `thread review apply R#EVENT` to merge
     what a verdict was given on. Whatever does the reviewing supplies
     the guide and the verdict's text.
   * jj stays the tool for commits, bookmarks and pushing.
   * `"$PT" worktree exec -- COMMAND` for a long run that must test one
     state (the race suite on the head a review approved): it runs on a
     copy of what was recorded when it started, so you can go on
     editing; `--dir DIR` (a folder that doesn't exist yet, outside
     every repository) keeps Go's build cache useful when DIR is the
     same each time. It has no `.git`: tests here make their own
     repositories.
   * `"$PT" workspace add NAME` / `workspace remove NAME` for a parallel
     agent (stage 2 above), not `jj workspace add` by hand.
   * Editing another adopted repository from a session (your dotfiles,
     another project): file tools are recorded there as the session's
     guest edits; run `"$PT" session join DIR` from the agent's shell
     first if shell commands will change files there. Don't attach that
     repository's worktree to your thread.

Anything that breaks, loses an edit or gets in the way while dog-fooding
is a bug: open an issue labelled `dogfood` with what you ran and what
happened, then carry on without Pairtree if it blocks you.

## What already exists

[docs/CODEMAP.md](docs/CODEMAP.md) describes the code that exists, one
section per issue: files, exported names, the steps tests interrupt, and
the rules later work must keep (in bold there). It isn't loaded with this
file: **before changing an area, read its sections** (search
docs/CODEMAP.md for the section's first words below, or for a file or
function name), and reuse what they list instead of writing it again. The
change that finishes an issue adds or updates its section there, and adds
a new section's name here. Keep the detail there: this file must stay
well under 150,000 characters, the limit agents load.

Sections, in the file's order:

`internal/store`; `internal/gitx`; `internal/engine`; `internal/cli`;
Checkouts; Sync; Threads; Claude Code integration; Merge policy and
conflicts; Revert; Fork, diff and merge; Blame and commit tracking; Hook
core and contract; Codex integration; pi extension; Antigravity integration;
Rewritten commits; Project joins; Published joins; jj checkouts; Garbage
collection; Cloned files; Workspaces; Guest checkouts; Submodules; Workspace
forks; Shared worktrees; New conversations; PairDB remotes, first slice of
#11; Remote divergence; Checked-out commits; GCS backend; Push selections;
Parallel transfers; Automatic push and pull; Pull selections; Staged pulls;
On-demand local history; Restricted remotes; Project spellings; Project
names and roots; Remote deletes and remote gc; Web UI; Exports; Thread
notes; Edit notes; Review threads; Model-backed commands.

## How to work

* **Build and test:** `go vet ./... && go test -race -timeout 40m ./...`
  (the engine package alone passes Go's 10-minute default). Tests build
  temporary Git repositories and PairDB folders; never touch the real
  `$PAIRTREE_HOME`. Crash-recovery behaviour gets a test that interrupts
  each step.
* **Nix:** `flake.nix` builds the package (`nix build`), the dev shell
  (`nix develop`) and the checks (`nix flake check`: vet, gofmt and the
  tests, and `checks.pi`: the pi extension's `tsc`, tests and live
  check). **Whenever Go dependencies change (`go.mod` or `go.sum`),
  update `vendorHash` in `flake.nix` in the same change:** set it to
  `lib.fakeHash`, run `nix build`, and copy the `got:` hash (CI's `nix`
  job fails with that hash otherwise). Renovate's own updates need no
  help: a task in the lead's Renovate configuration writes the hash into
  the same commit, finding it as the only `vendorHash = "…";` line in
  `flake.nix`. Renovate also refreshes `flake.lock` each week
  (`renovate.json5`), which moves the two nixpkgs inputs that follow a
  branch. When
  `go.mod`'s `go` line passes what the flake's nixpkgs has, the flake
  says so: move the nixpkgs input or `go_1_xx` in `flake.nix` forward.
  `nix build` leaves a `result` link, which `.gitignore` keeps out of
  recordings. **pi** comes from a separate input, `nixpkgs-pi`
  (a commit of nixpkgs-unstable, named in `flake.nix` so the weekly
  refresh leaves it alone): the extension has no npm dependencies, and
  its types, tests and live check use that pi's own packages. To move
  to a newer pi, put a newer commit in the input's url and run `nix
  flake update nixpkgs-pi`; `checks.pi` then fails until `piVersion` in
  `flake.nix` names it: check the extension against it
  (integrations/pi/README.md, "Updating pi") and update `piVersion` and
  the README's version.
* **Version control:** the repo is colocated with jj; use `jj`, not `git`.
  New files are not auto-tracked: `jj file track` them.
* **Landing changes:** one issue per change, reviewed through agent-bus
  (`request_review`) before it lands; several small issues may share one
  reviewed change (`Closes #A`, `Closes #B`, …), but a large or risky
  issue still goes alone. After approval, push straight to `main` and put
  `Closes #N` for each issue in the commit message.
* **CI:** after pushing, watch the CI run on `main` until its Linux
  (`test (ubuntu-latest)`) and `nix` jobs finish: poll `gh run view <id>
  --json jobs` (`gh run watch` waits for every job, macOS included). Once
  both pass, the change has landed: **never wait for the macOS jobs**,
  whether they are running, queued or cancelled, and never rerun a
  cancelled one. Their results are checked later, before the next change
  lands; a real failure on any OS is fixed at once, in a new reviewed
  change. macOS runs the tests in three jobs (`test (macos-latest, 1)`
  to `3`): each runs every third engine test, by name, and the first the
  other packages too, since the engine tests in one job took 30 to 40
  minutes there under `-race` and met the limit. Every job runs `go test
  -race` with
  `-timeout 40m`. A common macOS trap: `t.TempDir()` is under `/var`, a
  link to `/private/var`, so compare paths after `filepath.EvalSymlinks`.
* **Design changes:** if the implementation needs the design to change,
  change `docs/DESIGN.md` in the same commit and say why in the message.
* **Writing:** describe Pairtree's features on their own terms. Don't
  compare it to, or say it is modelled on, other products, in repo files,
  commit messages, issues, PRs or review threads.
