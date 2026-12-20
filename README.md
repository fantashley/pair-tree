<p align="center">
  <img src="docs/assets/logo.jpg" alt="Pairtree logo: a pear tree whose branches are a commit graph" width="240">
</p>

# Pairtree

Pairtree records every edit an agent or a person makes to a Git project,
together with the conversation that caused it. You can run agents in parallel
on isolated copies of a project, rewind a thread to any earlier point, fork
and merge threads, and see which agent wrote each line.

The CLI is `pair-tree`. It is local-first: all state lives in plain files on
your machine, and your project stays an ordinary Git repository.

```console
$ pair-tree blame greet.py
Ashley       git 44211dda962b       2026-12-09 07:18 1) def hello(name):
Ashley       wt_ql6ed2i3mb5j@2      2026-12-09 07:18 2)     return f"Hi, {name}!"
claude-code  thread_qtbp5xngbksg#2  2026-12-09 07:18 3)
claude-code  thread_qtbp5xngbksg#2  2026-12-09 07:18 4) def goodbye(name):
claude-code  thread_qtbp5xngbksg#4  2026-12-09 07:18 5)     return f"GOODBYE, {name.upper()}!"
```

Each line names who wrote it, and where: a Git commit, a recorded edit, or
the thread and turn of the conversation that asked for it
(`thread show thread_qtbp5xngbksg --messages 4` shows that prompt).

* [How it works](#how-it-works)
* [Install](#install)
* [Getting started](#getting-started)
* [Recording Claude Code](#recording-claude-code)
* [Recording Codex](#recording-codex)
* [Recording pi](#recording-pi)
* [Recording the Antigravity CLI](#recording-the-antigravity-cli)
* [Threads](#threads)
* [Conflicts](#conflicts)
* [Using the history](#using-the-history): [blame](#blame),
  [revert](#revert-a-thread), [fork](#fork-a-thread),
  [diff and merge](#diff-and-merge-worktrees)
* [Browsing the history](#browsing-the-history)
* [Safety](#safety)
* [Status](#status)

## How it works

* A **project** is a Git repository's top folder. Pairtree records the
  files Git tracks plus the untracked files Git doesn't ignore.
* A **worktree** is a copy of a project's files whose history Pairtree
  records edit by edit: every write, delete and rename, who made it (a
  person or an agent), and when. It is not a `git worktree`.
* A **checkout** is a worktree as real files in a folder, so your editor,
  terminal and build tools use it as usual. It can be your existing clone
  (adopted as it is) or a fresh clone Pairtree makes. Pairtree keeps
  checkouts and worktrees in sync both ways; a worktree can have several
  checkouts.
* A **thread** is a conversation with an agent: the person's prompts, the
  agent's replies, and the worktrees it owns. Each worktree has one owner
  thread at a time, so every edit belongs to a thread and every message
  records how far each of its worktrees had got.

```
thread (conversation with an agent)
  └─ works on ─▶ project (a Git repository folder)
                   └─ via ─▶ Pairtree worktree (files + history, in PairDB)
                               └─ mounted as ─▶ checkout (real files on disk)
```

Everything lives in **PairDB**, a folder of plain files:
`$PAIRTREE_HOME`, by default `$XDG_DATA_HOME/pairtree`
(`~/.local/share/pairtree`). It holds JSON documents, append-only JSON
Lines logs and a content-addressed blob store. There is no server or
account: nothing leaves your machine, and a Git remote is optional.
Pairtree never commits: commits, branches and pushes stay yours, and
it follows the commits you make.

## Install

With Go (the version in `go.mod`), from a clone:

```sh
go install ./cmd/pair-tree
```

With Nix (flakes enabled), run it without installing:

```sh
nix run github:fantashley/pair-tree -- --help
```

or install it into your profile:

```sh
nix profile install github:fantashley/pair-tree
```

or add the flake as an input of your own (a NixOS, nix-darwin or Home
Manager configuration) and use its package:

```nix
{
  inputs.pair-tree.url = "github:fantashley/pair-tree";
  # Optional: build it with your own nixpkgs.
  # inputs.pair-tree.inputs.nixpkgs.follows = "nixpkgs";

  outputs = { pair-tree, ... }: {
    # e.g. in a module:
    # environment.systemPackages = [ pair-tree.packages.${system}.default ];
    # home.packages = [ pair-tree.packages.${system}.default ];
  };
}
```

The package runs the `git` on your `PATH`, falling back to its own when
there is none. It also installs the Claude Code plugin under
`share/pair-tree/claude-code`, the Codex plugin under
`share/pair-tree/codex`, the pi extension under `share/pair-tree/pi` and
the Antigravity CLI plugin under `share/pair-tree/antigravity`, which
run the packaged binary: see
[integrations/claude-code](integrations/claude-code/README.md),
[integrations/codex](integrations/codex/README.md),
[integrations/pi](integrations/pi/README.md) and
[integrations/antigravity](integrations/antigravity/README.md).

`nix develop` gives a shell with Go, `git`, `gopls`, `jj`, Node.js,
TypeScript and pi, and `nix flake check` runs `go vet` and the tests,
and the pi extension's tests and live check.

## Getting started

Every command takes `--json` for machine-readable output, and `--help`
explains it in full.

### Adopt the folder you work in

The quickest start records your existing clone as it is, uncommitted
changes included, and adopts the folder as a checkout without writing to
it:

```console
$ cd ~/src/greeter
$ pair-tree adopt
adopted ~/src/greeter as checkout co_efcndvbif2i5 of worktree wt_ql6ed2i3mb5j
```

Git keeps working as before. The first sync adds Pairtree's generated
folders under `.pairtree/` to `.git/info/exclude`.

`pair-tree adopt [DIR]` is safe to run from scripts: run again, it says
the folder is a checkout already and exits 0; adopts of one folder
running at once record one worktree between them; and an interrupted
adopt is finished by the next. `pair-tree adopt --check [DIR]` only asks,
writing nothing: it exits 0 if the folder is a checkout and 3 if it
isn't. Every command exits 3 when the folder it needs to be in a
checkout isn't, and 1 for any other failure.

The same in two steps, choosing the worktree to adopt the folder as:
`pair-tree worktree create --from-working-copy` prints a new worktree's
ID, and `pair-tree worktree mount WT . --existing-checkout` adopts the
folder as its checkout.

### Or make a separate checkout

`pair-tree worktree create` without `--from-working-copy` records a
commit (`HEAD` by default). `pair-tree worktree mount WT [DIR]` makes a
checkout of any worktree: a Git clone of the project (with its remotes,
plus one named `local` for the project folder), detached at the
worktree's base commit, holding exactly the worktree's files. `DIR`
defaults to `.pairtree/worktrees/<worktree>` inside the project. If the
project is a colocated jj repository (and jj 0.38 or later is on `PATH`),
the checkout is one too: its working-copy commit sits on the base
commit, the project's bookmarks are tracked through `local`, and it
keeps the project's `user.name`, `user.email` and `trunk()`. Two
optional project files set a new checkout up: `.pairtree/linked` lists
ignored files (say `.env`) to symlink from the project, and
`.pairtree/prepare` is a script run in the new checkout (say, to install
dependencies).

### A folder per agent: workspaces

A thread records one live agent session at a time, so a second agent
started in the same folder isn't recorded. Give each parallel agent a
folder of its own:

```sh
cd "$(pair-tree workspace add)"   # ../<repo>-2, adopted as a checkout
claude                            # recorded in a thread of its own
```

`pair-tree workspace add [NAME]` makes another working copy of the
repository beside the main one (`<parent>/<repo>-NAME`, or `--dir DIR`):
a jj workspace in a colocated jj repository (jj 0.46 or later), else a
Git worktree (`--git` forces one). It starts at jj's `@-` or Git's
`HEAD` (`--revision REV` picks another); uncommitted changes stay
behind. It prints only the folder's path on stdout. When the agent is
done, run `pair-tree workspace remove NAME` from another folder: it
removes the folder and its jj or Git registration and keeps everything
recorded. It refuses while a session runs there, or while there is work
nothing keeps (changes not synced or not committed, conflicts, ignored
files) unless `--force`. Both commands finish an interrupted run when
run again.

To start the parallel agent from the current conversation, add
`--fork`: the new folder's worktree belongs to a fork of the current
checkout's thread, and the first agent session started there continues
it, with its conversation as context (the folder still starts at `@-`
or `HEAD`, and a note at the end of the fork's conversation lists the
uncommitted changes left behind):

```sh
cd "$(pair-tree workspace add --fork)" && claude
```

A session refused for sharing a checkout says which command to run, and
`pair-tree status` lists such sessions. To have their tools blocked
instead of running unrecorded, put `"shared_checkout": "deny"` in
`.pairtree/settings.json`.

### Sync, watch and status

Edits on disk are recorded when a checkout syncs:

```console
$ pair-tree status
checkout co_efcndvbif2i5 (adopted) at ~/src/greeter
worktree wt_ql6ed2i3mb5j, owned by thread_qtbp5xngbksg
last synced at seq 1; the worktree is at seq 1
changes on disk (the next sync records them):
  M greet.py
$ pair-tree sync
M greet.py
synced co_efcndvbif2i5 with wt_ql6ed2i3mb5j at seq 2: 1 edit recorded, 0 paths written
```

* `pair-tree sync` records the checkout's changes and writes back what the
  worktree gained elsewhere (another checkout, a merge, a revert). Changes
  are credited to Git's `user.name`, or `--author NAME`; `--agent NAME`
  credits them to an agent, and `--unknown` to no one (for changes no
  one can vouch for, like an unrecorded agent session's).
* `pair-tree watch` syncs whenever the checkout or its worktree changes,
  until you stop it with Ctrl-C.
* `pair-tree status` shows what the next sync would record and write,
  conflicts, and the owner thread's agent sessions. It leaves files and
  history alone (it only releases the leases of sessions whose process is
  gone).
* `pair-tree add PATH` adds an ignored path (with `--force`) or an
  untracked file over 10 MiB, which sync otherwise skips, to the
  worktree's included paths; the next sync records it.
* Submodules are recorded by the commit they are at: a commit in one
  is an edit of its path, and a mount checks each out at its recorded
  commit. Files inside a submodule are its own repository's, not
  recorded. A sync never switches a submodule: when the worktree moved
  one elsewhere, `status` and `sync` say how to check out its commit.

With the Claude Code plugin you rarely run these yourself: its hooks sync
around every prompt and tool call.

## Recording Claude Code

The Claude Code plugin in
[integrations/claude-code](integrations/claude-code/README.md) records a
session in a thread as it happens:

* your prompts, as `user` messages, after syncing your own edits;
* each tool call's changes, credited to `claude-code` and to the turn
  (the prompt) it ran in, including a background subagent's, even after
  its turn has ended;
* Claude's replies, and a background subagent's final report, as `agent`
  messages; a background task's notification, or a subagent's hand-back
  of its report, as a `system` message.

To enable it, install `pair-tree` (above), then from a clone:

```sh
claude plugin marketplace add ./integrations/claude-code
claude plugin install pair-tree@pair-tree
```

With Nix, add the packaged copy instead, e.g.
`claude plugin marketplace add ~/.nix-profile/share/pair-tree/claude-code`.

The hooks record only where Pairtree is set up: in a checkout (or an
adopted folder), or in a project whose `.pairtree/settings.json` asks to
adopt the folder when a session starts there. That file is meant to be
committed:

```json
{
  "adopt": true,
  "tool_window_limit": "10m"
}
```

`tool_window_limit` is how long a tool may run before Pairtree treats it as
abandoned and records what it changed as `unknown` (default `10m`); raise
it if you let commands run longer.
`"shared_checkout": "deny"` blocks the tools of a second session the
checkout's thread can't record (default `"warn"`: it runs unrecorded).
`"edit_notes": "off"` turns off the note Claude Code and Codex get the
first time a session edits a file whose lines another conversation
wrote: who wrote the lines the edit changes, in which thread and turn,
and the `pair-tree blame … --why` command that shows what asked for
them (default `"on"`; a value that is neither warns and counts as on).

A session binds to the checkout's owner thread (creating one if the
worktree has none) and holds a **lease** on it, tied to the Claude Code
process. One live session records a thread at a time: a second session in
the same checkout is told it isn't recorded, and to run `pair-tree
workspace add` for a folder of its own (see
[workspaces](#a-folder-per-agent-workspaces)). While a tool runs, a manual `sync` records
nothing and `watch` waits; the hooks record the tool's changes when it
finishes.

Each conversation is a thread of its own. A session Pairtree hasn't seen
before (a fresh start, `/clear`, Codex's `/new`, pi's `/new`) is a new
conversation: unless the checkout's thread is still waiting for its first
prompt, the session's first prompt starts a new thread, titled by that
prompt, which takes the checkout over from the old one (`thread show`
says "handed over to" and "handed over from"). The old thread keeps its
conversation and edits, and reverting it leaves the checkout alone. A
resumed or compacted session continues its own thread; one whose thread
has since lost the checkout to another conversation isn't recorded, and
says how to fork its thread into a folder of its own.

```console
$ pair-tree session list
SESSION   AGENT        THREAD               STATE     PROCESS     STARTED           FOLDER          TITLE
4c1f9a2e  claude-code  thread_qtbp5xngbksg  live      pid 176258  2026-12-09 07:18  ~/greeter       Add a goodbye function
9d03b7c1  codex        -                    unbound   -           2026-12-09 07:20  ~/greeter       -
e57a0d44  claude-code  thread_8wd2k4ms0x1n  released  -           2026-12-09 08:02  ~/greeter-docs  (greeter-docs)
```

FOLDER is the checkout the session is bound in, or for one that isn't
bound (here a second session in a checkout another live session
records), the folder it started in; TITLE is the session's own
conversation's (its first prompt's first line), `(new conversation)`
while a new session waits for its first prompt, else its thread's title,
or the folder's name in parentheses until a prompt titles it. Session IDs are
shortened to the shortest prefix of 8 characters or more no other ID
shares (`--json` has them whole). By default the list shows sessions
holding a lease and those that ended in the last day; `--all` shows
every one, and `--here` only those in the current checkout's project.

A lease whose process is gone is released by the next hook, sync or
status; `pair-tree session release SESSION` frees a thread by hand
(`SESSION` may be any prefix of the ID no other session's starts with).

### Editing another repository: guest checkouts

A session often edits a second repository too (your dotfiles beside the
project, say). If that repository is adopted, what the session writes
there is recorded in its own worktree, credited to the session's thread
and turn, while the worktree keeps its owner: an agent started in that
repository still binds to its own thread. File-writing tools (Claude
Code's `Write` and `Edit`, Codex's `apply_patch`, pi's `write` and
`edit`, Antigravity's file tools) are recorded in the checkout of the
file they write. Shell commands are recorded only in the checkout the
command runs in and the ones the session joined:

```console
$ pair-tree session join ~/dotfiles      # from the agent's own shell
session sess-1 joined /home/me/dotfiles (checkout co_…): its tools are recorded there from its next call
$ pair-tree session leave ~/dotfiles
```

`--adopt` adopts the folder first; `--session ID` names the session when
it can't be found from the command's process. A repository that isn't
adopted isn't recorded: the session warns once, unless its
`.pairtree/settings.json` has `"adopt": true`, which adopts it on the
first write. When two sessions write in one checkout at once, what
changes there is recorded as `unknown` rather than credited to either;
`pair-tree status` there lists the guest windows. `thread show` lists a
thread's guest edits, `thread search repo:` finds them, and `blame`
marks them `(guest)`. Reverting a thread leaves its guest edits where
they are (the revert names those worktrees, and the command that undoes
them); reverting the owner rewinds them like any edit.

`pair-tree thread undo [T] [--since EVENT] [--worktree W]` undoes a
thread's guest edits, path by path, leaving what others wrote: each path
goes back to what it was before the thread changed it. A path someone
else changed afterwards isn't undone; the worktree's undo is then
refused, naming the paths, and nothing is recorded there.

## Recording Codex

The Codex plugin in [integrations/codex](integrations/codex/README.md)
records Codex CLI sessions the same way, through `pair-tree hook codex`:
prompts, replies, each tool call's changes credited to `codex` with its
model (`codex (gpt-6.2-sol)` in `blame`), and each subagent's edits and
final report, credited to the turn that spawned it.

```sh
codex plugin marketplace add ./integrations/codex
codex plugin add pair-tree@pair-tree
```

Then trust its hooks once in `codex` ("Trust all and continue", or
`/hooks`). With Nix, add `~/.nix-profile/share/pair-tree/codex` as the
marketplace instead. Leases follow the Codex process that runs the
session, often its shared app-server daemon: see the plugin's README.

## Recording pi

The pi extension in [integrations/pi](integrations/pi/README.md) records
pi sessions from inside pi, sending each event to `pair-tree hook event`:
prompts (queued ones too), replies, each tool call's changes credited to
`pi` with its model (`pi (anthropic/claude-sonnet-5)` in `blame`), and
your own `!` commands as yours.

```sh
pi install ./integrations/pi
```

With Nix, install `~/.nix-profile/share/pair-tree/pi` instead. Because
Pairtree never rewinds files when the conversation moves, `/tree` asks
you to confirm that it rewinds only the conversation, and `/fork` and
`/clone` are turned off in a recorded session: use `pair-tree thread
fork` instead.

## Recording the Antigravity CLI

The plugin in [integrations/antigravity](integrations/antigravity/README.md)
records Antigravity CLI (`agy`) sessions through `pair-tree hook
antigravity`: prompts, replies (read from the conversation's
transcript), and each tool call's changes credited to `antigravity` with
its model (`antigravity (gemini-4-neon-high)` in `blame`). Install it as
`~/.gemini/config/plugins/pair-tree`:

```sh
agy plugin install ./integrations/antigravity
```

With Nix, link `~/.nix-profile/share/pair-tree/antigravity` there
instead. Subagents' edits are credited to the turn that launched them,
but subagents aren't recorded as such: their hooks don't say which
conversation launched them.

## Threads

```console
$ pair-tree thread show
thread thread_qtbp5xngbksg: Add a goodbye function

#1 attached wt_ql6ed2i3mb5j at seq 0 · 2026-12-09 07:18:48

#2 user (Ashley) · 2026-12-09 07:18:48 · heads wt_ql6ed2i3mb5j@0
    Add a goodbye function

#3 agent (claude-code) · 2026-12-09 07:18:48 · heads wt_ql6ed2i3mb5j@1
    Added goodbye() to greet.py.

#4 user (Ashley) · 2026-12-09 07:18:48 · heads wt_ql6ed2i3mb5j@2
    Make goodbye shout

#5 agent (claude-code) · 2026-12-09 07:18:48 · heads wt_ql6ed2i3mb5j@3
    goodbye() now shouts.
```

Events are numbered in order. Each message records its **heads**: how far
each of the thread's worktrees had got (`wt…@3` is record 3), so the files
at any point of the conversation are known.

| Command | What it does |
|---|---|
| `thread create [--title T] [--prompt P] [--worktree WT]` | Make a thread, optionally owning a worktree and starting with a prompt. |
| `thread list [--archived]` | List threads, most recently updated first, with their checkouts' folders (`--json` and `thread show` name the worktrees). A thread with no title yet shows its folder's name, as `(greeter)`. |
| `thread show [T] [--format transcript\|messages\|prose\|json] [--messages A-B] [--all]` | Show the conversation; `--all` includes events a revert hid. |
| `thread show [T] --format summarize\|highlights [--preview\|--send]` | Have a language model summarize the conversation, through a command you chose (below). |
| `thread ask QUESTION [--project REF] [--terms WORDS] [--preview\|--send]` | Have a language model answer a question from a project's conversations (below). |
| `llm set [--project REF] --name NAME -- EXECUTABLE [ARGS…]`, `llm show`, `llm unset` | Choose the command a project's conversations may be sent to, on this machine. |
| `thread append [T] --role user\|agent [TEXT]` | Add a message (a `user` message syncs first). |
| `thread note [T] [--kind LABEL] [--ref REF] [TEXT]` | Record something from outside Pairtree that shaped the work (below). |
| `thread review start [T] [--at EVENT] [--guide FILE\|-]` | Start a review of a thread: a fork with a guide and verdicts (below). |
| `thread review guide [R] [TEXT\|-]`, `thread review verdict [R] approve\|request-changes [--at SEQ] [TEXT\|-]`, `thread review show [R]` | Add a review's change guide, give a verdict, show the review. |
| `thread review apply [R\|R#EVENT]` | Merge the changes a verdict was given on into the reviewed thread's worktree. |
| `thread rename`, `thread archive`, `thread unarchive` | Retitle a thread, or hide it from list and search. |
| `thread search QUERY` | Find threads (below). |
| `thread delete [T] [--force]` | Delete a thread and its worktrees; without `--force`, print what would go. |
| `worktree attach` / `worktree detach` | Give a worktree an owner thread, or leave it without one. |

`T` defaults to `$PAIRTREE_THREAD`, else the owner of the checkout you are
in.

`thread note` records what the conversation doesn't say: a review's
verdict, a failed CI run, a ticket, a decision made elsewhere.

```console
$ pair-tree thread note --kind review --ref https://example.com/r/12 \
    "changes requested: the cache must be bounded"
noted #6 in thread_qtbp5xngbksg
```

The label (`--kind`) and the reference are your own words: Pairtree
knows no review tool, CI system or tracker, and gives a note no meaning.
It shows in `thread show`, on the web UI's conversation page, and under
`blame --why` for the lines the turn wrote after it; `thread search`
finds its text.

`thread review` reviews a thread's work in a thread of its own: a fork
whose worktree holds the reviewed files, where the reviewer's suggested
changes are recorded like any edits. A person or an agent writes the
guide and the verdicts; Pairtree records them with the exact states
they are about.

```console
$ pair-tree thread review start --guide guide.md
reviewing thread_qtbp5xngbksg at #6 as thread_x2v0c1hd8r4e: wt_ddu26z81abp8 at record 41, forked as wt_p0m4k8s1tq7z
thread_x2v0c1hd8r4e
$ pair-tree thread review verdict thread_x2v0c1hd8r4e request-changes "the cache is never bounded"
request-changes recorded as thread_x2v0c1hd8r4e#9: on wt_p0m4k8s1tq7z@0, reviewing wt_ddu26z81abp8@41
```

A verdict pins the reviewed state and the state of the review's
worktree it was given on (`--at SEQ`, or its recorded head), and leaves
a note in the reviewed thread that points at it. `thread review show`
prints the guide and the verdicts. `thread review apply` merges the
review's worktree into the reviewed thread's as the verdict saw it,
leaving out whatever the reviewer recorded there afterwards:

```console
$ pair-tree thread review apply thread_x2v0c1hd8r4e#9
merged wt_p0m4k8s1tq7z (seq 3) into wt_ddu26z81abp8 at seq 44, base wt_ddu26z81abp8 (seq 41): 1 edit
M cache.go
```

`thread show --format summarize` (or `highlights`) has a language model
write about a conversation. Pairtree knows no model: it hands a request
to a command you set for the project on this machine, and prints what
the command prints. The command can be a local model's command line, an
agent's command line in a mode that only prints text, or a script of
yours that calls a hosted model; what it does with the request is up to
it, so choose one you trust with the project's conversations, and keep
it outside every repository (a tracked script could be replaced by an
update). Until you
set one, nothing is sent anywhere, and nothing in a repository can set
it.

```console
$ pair-tree llm set --name "my model" -- ~/bin/summarize-with-my-model
$ pair-tree thread show --format summarize --preview   # the exact request; sends nothing
$ pair-tree thread show --format summarize             # shows the request, asks, then sends
```

The request holds the text of the thread's messages by you and by
agents (the latest that fit `--max-bytes`, each cut to
`--excerpt-bytes`): no notes, nothing a revert hid, no files, no names.
Without a terminal to ask on, `--send` is needed. The answer is printed
as text, each `THREAD#EVENT` it cites is checked against what was sent,
and nothing is stored.

`thread ask` answers a question from several conversations. It searches
the project's threads here, for the question's words (or `--terms`),
and sends only the messages found, each with the one before and after
it, under the same rules:

```console
$ pair-tree thread ask "why is the blame cache bounded at 64 MiB?" --preview
$ pair-tree thread ask "why is the blame cache bounded at 64 MiB?"
```

`thread search` matches words against titles and messages, and takes
qualifiers: `title:`, `body:`, `model:`, `repo:`, `is:archived`, `after:DATE`,
`before:DATE`, and `wrote:PATH` or `wrote:PATH#La-Lb` for threads whose
edits changed a file, or those lines of it:

```console
$ pair-tree thread search 'wrote:greet.py#L5-5'
THREAD               UPDATED           FOLDER       TITLE
thread_qtbp5xngbksg  2026-12-09 07:18  ~/greeter    Add a goodbye function
```

## Conflicts

When a path changed both on disk and in the worktree since the last sync
(say, in two checkouts of one worktree), the sync merges them: text files
line by line, as Git does. What can't be merged becomes a **conflict**,
recorded in the worktree and written the same way in every checkout.
Here a second checkout of the same worktree (`pair-tree worktree mount
wt_ql6ed2i3mb5j ../greeter-2`) changed a line that the first had already
recorded differently:

```console
$ pair-tree sync
C greet.py (text conflict)
wrote greet.py
synced co_d7qcrc8agymq with wt_ql6ed2i3mb5j at seq 8: 1 edit recorded, 1 path written
pair-tree: 1 conflict: greet.py; edit the files, then sync (a text conflict's file without markers resolves it), or run pair-tree resolve
$ cat greet.py
def hello(name):
    return f"Hallo, {name}!"

def goodbye(name):
<<<<<<< disk (co_d7qcrc8agymq):greet.py
    return f"Farewell, {name}."
=======
    return f"Bye, {name}."
>>>>>>> worktree (seq 7):greet.py
```

* A text conflict is a file with conflict markers. Saving it without
  markers and syncing resolves it.
* Any other conflict (binary files, a file against a folder, a change
  against a delete) keeps one side at the path and the other in
  `.pairtree/conflicts/PATH`.
* `pair-tree resolve PATH...` records the file as it is on disk, or one
  side with `--ours` or `--theirs`. `pair-tree status` lists unresolved
  conflicts.
* Until a conflict is resolved, changes to its files stay on disk and
  aren't recorded, and a sync that makes a conflict exits 1.

```console
$ pair-tree resolve greet.py --theirs
resolved greet.py
wrote greet.py
synced co_d7qcrc8agymq with wt_ql6ed2i3mb5j at seq 9: 1 edit recorded, 1 path written
```

## Using the history

### Blame

`pair-tree blame FILE [-L A,B]` shows, for each line on disk, the
recorded edit that last wrote it: the agent or person, and the thread
and turn (`thread#event`, the prompt it answered), or the worktree and
record (`wt…@seq`) for an edit made outside a turn. Lines from before
Pairtree recorded the file get their Git commit, and lines no sync has
recorded yet are marked `unrecorded`. Renames, forks, merges and reverts
are followed back to the edit that first wrote a line.

`--revision REV` blames a Git commit (`main`, a commit ID) from any folder
of the project: each line's commit leads to the edit that wrote it, once
a sync has seen that commit.

`--why` shows the lines in runs, each under who wrote it and why: the
start of the prompt that opened the turn (with the command that shows
the rest) and the thread's notes from that turn, or the commit's
subject.

```console
$ pair-tree blame greet.py --why -L 4,5
claude-code  thread_qtbp5xngbksg#2  2026-12-09 07:18  line 4
  > Add a goodbye function next to greet.
4) def goodbye(name):

Ashley  wt_ql6ed2i3mb5j@7  2026-12-09 07:19  line 5
  (outside any turn)
5)     return f"Bye, {name}."
```

```console
$ git add greet.py && git commit -qm "Add goodbye" && pair-tree sync
recorded 1 new commit, matching 1 committed file to edits
synced co_efcndvbif2i5 with wt_ql6ed2i3mb5j at seq 10: 0 edits recorded, 0 paths written
$ pair-tree blame --revision main greet.py -L 4,5
claude-code  thread_qtbp5xngbksg#2  2026-12-09 07:18 4) def goodbye(name):
Ashley       wt_ql6ed2i3mb5j@7      2026-12-09 07:19 5)     return f"Bye, {name}."
```

Commits that copy recorded work under a new ID are followed to the
commits they copied: a squash or rebase merge made on GitHub, or a
cherry-pick, credits its lines to the edits that wrote them, when its
changes match the recorded commits' exactly (found locally, from the
commits a sync recorded and the repository; nothing is sent anywhere).
For what that can't show, such as an edited cherry-pick, say so by hand:

```console
$ git cherry-pick -n 3f2a91c && $EDITOR greet.py && git commit -qm "Pick goodbye"
$ pair-tree commit alias --from 3f2a91c^..3f2a91c --to HEAD
aliased 9c41d07be2a8 to 1b7e0c33a9d4..3f2a91c5e8b0: 2 of 2 matched lines lead to recorded edits
$ pair-tree commit alias list
9c41d07be2a8  1b7e0c33a9d4..3f2a91c5e8b0  2 lines  by Ashley  greet.py
```

The lines the cherry-pick changed itself stay `git-only`, and the alias
keeps working once the original commits are gone from the repository.
`commit alias remove --to REV` drops one.

For a pull request merged on GitHub, `commit alias --github PR` asks the
GitHub CLI (`gh`, with your login; only the repository and the number
are sent) how it was merged and records the aliases it needs: a squash
merge's commit rewrites the pull request's commits, and a rebase
merge's last commit rewrites the last of them (`--all-rebased` records
the earlier pairs too; without it they are listed with the commands
that record them). A merge commit needs none. The pull request's
commits must be in your repository; it never fetches them and says
what to fetch:

```console
$ git fetch -- origin refs/pull/12/head main
$ pair-tree commit alias --github 12
aliased 5d0c2e7f9a11 to 1b7e0c33a9d4..3f2a91c5e8b0 (squash of acme/greeter#12): 7 of 7 matched lines lead to recorded edits
```

### Revert a thread

`pair-tree thread revert [T] --to EVENT` rewinds a thread and its
worktrees to an event: the files go back to what they were then, and the
later events are hidden. It syncs first, so nothing on disk is lost: the
reverted work stays in the history.

```console
$ pair-tree thread revert --to 3
wrote greet.py
reverted thread_qtbp5xngbksg to #3 (event #6)
restored wt_ql6ed2i3mb5j at seq 4 (1 edit)
sessions started before the revert are revoked; start a new one to continue
$ pair-tree thread show --all --messages 4-
thread thread_qtbp5xngbksg: Add a goodbye function

#4 user (Ashley) · 2026-12-09 07:18:48 · heads wt_ql6ed2i3mb5j@2 (hidden by a revert)
    Make goodbye shout

#5 agent (claude-code) · 2026-12-09 07:18:48 · heads wt_ql6ed2i3mb5j@3 (hidden by a revert)
    goodbye() now shouts.

#6 reverted to #3 · 2026-12-09 07:18:54 · heads wt_ql6ed2i3mb5j@4
```

Agent sessions bound to the thread are revoked: their tools are denied,
and a new session continues from the reverted conversation. A revert
refuses while an agent's tool runs; an interrupted one is finished by
running `thread revert` again without `--to`. Blame credits restored lines
to the edits that first wrote them.

### Fork a thread

`pair-tree thread fork [T] [--at EVENT | --share] [--name N]` copies a thread's
conversation up to an event (default: now) into a new thread, with a new
worktree for each one it owned, starting from its state then. Mount the
new worktree to work on it in parallel:

```console
$ pair-tree thread fork --name "Try a German greeting"
forked thread_qtbp5xngbksg at #6 as thread_sh54x1mfdw49: 6 events copied
forked wt_ql6ed2i3mb5j (seq 4) as wt_hv9t9dygjotz; pair-tree worktree mount wt_hv9t9dygjotz makes a checkout
thread_sh54x1mfdw49
$ pair-tree worktree mount wt_hv9t9dygjotz
mounted wt_hv9t9dygjotz at ~/src/greeter/.pairtree/worktrees/wt_hv9t9dygjotz as checkout co_iyygxmwaqoy9: 1 file and 0 symlinks
~/src/greeter/.pairtree/worktrees/wt_hv9t9dygjotz
```

`--share` makes a **shared fork** instead: it copies the conversation but
no worktree, and works on the same files as its parent, recording its
edits there as its own guest edits. Run it in the parent's checkout: it
claims that checkout for ten minutes, so the next agent session started
there continues the fork (with its conversation as context) instead of
the parent; `pair-tree thread claim F [DIR]` claims one again. A shared
fork's edits are undone with `pair-tree thread undo F`.

```console
$ pair-tree thread fork --share --name "Ask about the tests"
forked thread_qtbp5xngbksg at #6 as thread_k2bq0n8w3xd1: 6 events copied
it shares wt_ql6ed2i3mb5j
claimed the checkout at ~/src/greeter: the next agent session started there (until 3:04PM) records thread thread_k2bq0n8w3xd1
thread_k2bq0n8w3xd1
```

### Diff and merge worktrees

`pair-tree worktree diff WT` shows a worktree's changes since its base
commit as a unified diff, `--since SEQ` since one of its records, and
`--merge SRC` previews merging worktree `SRC` into it. `pair-tree worktree
merge SRC --into DEST` merges, by the same rules as a sync, from the most
recent state both share; it records the merge in `DEST` and writes its
checkouts.

```console
$ pair-tree worktree diff wt_ql6ed2i3mb5j --merge wt_hv9t9dygjotz
merge of wt_hv9t9dygjotz (seq 1) into wt_ql6ed2i3mb5j (seq 4), base wt_ql6ed2i3mb5j (seq 4)
diff --git a/greet.py b/greet.py
--- a/greet.py
+++ b/greet.py
@@ -1,5 +1,5 @@
 def hello(name):
-    return f"Hello, {name}!"
+    return f"Hallo, {name}!"
 
 def goodbye(name):
     return f"Goodbye, {name}."
$ pair-tree worktree merge wt_hv9t9dygjotz --into wt_ql6ed2i3mb5j
wrote greet.py
merged wt_hv9t9dygjotz (seq 1) into wt_ql6ed2i3mb5j at seq 6, base wt_ql6ed2i3mb5j (seq 4): 1 edit
M greet.py
```

### Run a command on a recorded state

`pair-tree worktree exec -- COMMAND` writes the files the worktree's
last sync recorded into a folder of its own, runs the command there, and
removes the folder. Its exit status is the command's. The checkout isn't
touched and can go on changing meanwhile, so a long test run tests
exactly one recorded state:

```console
$ pair-tree worktree exec -- go test ./...
$ pair-tree worktree exec --at 41 --dir /tmp/at41 -- make check
```

`--at SEQ` picks an earlier record, `--worktree REF` another worktree
(the default is the current folder's checkout's), `--dir DIR` a folder
of your choosing (a fixed one lets build tools reuse caches they key by
path) and `--keep` leaves it in place. DIR must not exist yet, and must
be outside PairDB, every checkout and every Git or jj repository. The
folder is not a checkout or a repository: there is no `.git`, and
nothing the command writes there is recorded. The command runs in a
process group of its own: interrupting pair-tree ends the command and
whatever it started before the folder is removed, and a command ended
by a signal exits 128 plus the signal's number. `pair-tree worktree
export DIR` only makes the folder, for you to use and remove.

## Browsing the history

`pair-tree serve` shows the history in your browser: a project's files
with a blame margin, and behind each run of lines the prompt that asked
for it, the agent's reply and what else that turn changed.

```console
$ pair-tree serve
http://127.0.0.1:40529/weH4nRszYNJtAsNhFzNjZnMogfWuUYW7GPv-CkZUsTQ/
serving /home/you/.local/share/pairtree read-only; Ctrl-C stops it
```

Open the URL (or run `pair-tree serve --open`), pick a project, a
worktree and a file:

* **A file** has a margin that says who wrote each run of lines: an agent
  (with its model), a person, or Git, for lines from before recording
  began. Click a run and the turn behind it opens beside the code: the
  prompt, the reply, and every file that turn changed, each with its
  diff. The other lines of the same turn are marked in the file. A link
  to a line (`…#L42`) opens the turn behind that line.
* **A thread** is the conversation: each turn's prompt, reply and edits,
  the edits made outside any turn, reverts and what they hid, forks and
  handovers. A turn an agent started itself is named by what started
  it: "Report from subagent a5d07610f838: …" for a subagent handing its
  report back, "Background task finished: …" for a background task's
  notification.
* **A worktree's history** (the "history" link beside a worktree, or
  on any file or folder page) lists what was recorded in it, newest
  first: each turn's edits as one entry (who, which model, the prompt,
  the files), people's edits, merges, and the Git commits made in its
  checkouts, each with the turns whose edits it holds.
* **A commit's page** (from a worktree's history, or
  `/p/PROJECT/commit/SHA`) shows its message, the files it changed with
  their diffs, where it was recorded and the turns whose edits it
  holds; "browse its files" shows the project as of that commit, each
  file with who wrote its lines, in which turn, also for a commit that
  was rebased, squashed or aliased since. A turn's page lists the
  commits that hold its edits.
* **Comparing two states**: in a worktree's history, "compare with…"
  on an entry chooses the state after it, and "compare with this" on
  another shows what changed between the two (a file or folder page's
  bar has "compare with…" too): the files added, changed, renamed and
  deleted, each with its diff, and beside every added line who wrote
  it and in which turn.
* **A fork against its parent**: beside a forked worktree, on its
  project's page, "what it changed since" shows the fork against the
  state it was forked at, and "preview merging it back" shows what
  `pair-tree worktree merge` would change in the parent, with the
  conflicts it would make, as `pair-tree worktree diff PARENT --merge
  FORK` does. The lines a merge takes whole from the fork keep their
  turns. Nothing is merged or stored.
* File and folder pages name one recorded state (`seq` in the URL), so a
  link keeps showing what it showed while agents carry on working.
  Pages that show history as it is now (a thread, a turn, a worktree's
  history, a project) say "New history was recorded since this page
  was made" with a reload link when an agent or a person has recorded
  more.
* Code is shown with its syntax coloured (comments, strings, numbers,
  keywords), in files and in diffs, in light and dark, for the common
  languages (Go, JavaScript and TypeScript, Python, Rust, C and C++,
  Java and its relatives, shell, Nix, JSON, YAML, TOML, CSS, HTML, SQL,
  Ruby, Lua, Makefiles, Dockerfiles, Markdown).
* **The search box** at the top of every page (press `/`) searches
  three things at once:
  * conversations, as `pair-tree thread search` does (`retry backoff`,
    `"exact phrase"`, `wrote:internal/web/search.go#L10-L40`,
    `model:NAME`, `after:2026-12-01`), each matching message with a link
    to its turn;
  * file names (`web test` finds `internal/web/web_test.go`);
  * code, for the query as typed on one line (`func (rq *request)`),
    each hit a link to that line of the file, where the turn that wrote
    it is one click away. It matches case unless you tick "ignore
    case".

  It searches where you are (the worktree of a file or folder page, a
  project's page, else everything), and the results page links to the
  same search one step wider. Files and code are searched as they are
  at each worktree's latest record.

The server only reads: it opens PairDB without being able to write to
it, takes no lock an agent's hooks wait for, and makes no request to
anywhere else. It listens on 127.0.0.1 only, on a free port (`--addr
127.0.0.1:PORT` picks one), and every page needs the random token in the
URL, which lasts until the server stops: treat the URL as a password
while it runs. Not there yet: search of older states.

## Carrying history between machines: remotes

A PairDB remote holds a copy of your threads and worktrees, with the file
contents they name, so another machine can pull them. A remote is a
folder (on a shared or network file system, or a disk you carry) or a
Google Cloud Storage bucket (see [below](#google-cloud-storage-remotes)).
(It is a PairDB remote, not a Git remote; commits still travel with
Git.)

```console
$ pair-tree remote add shared /mnt/team/pairtree
added remote shared at /mnt/team/pairtree
$ pair-tree remote push --all
published 12 batches in 3 logs and 3 objects' fields to shared as generation 1 (41 blobs uploaded, 0 present)
```

On the other machine, add the same folder and pull:

```console
$ pair-tree remote add shared /mnt/team/pairtree
$ pair-tree remote pull
pulled shared to generation 1: 12 batches in 3 logs, 3 new objects, 0 changed
$ pair-tree remote status
remote shared: generation 1, pulled to 1
all 3 objects in sync
```

Pulled threads read like local ones (`thread show`, `blame`, `fork`). A
pulled worktree has no checkout yet: in your clone of the project, adopt
the folder or `worktree create` once (so the project has a folder here),
then `pair-tree worktree mount WT DIR`. A pulled edit reaches an existing
checkout at its next sync.

**One project, whatever the URL's spelling.** A clone finds its project
by its origin URL's canonical form, so `git@github.com:o/r`,
`git@github.com:o/r.git`, `https://github.com/o/r` and
`ssh://git@github.com/o/r` are one project on every machine (on GitHub,
GitLab, Bitbucket and Codeberg; elsewhere only trivially different
spellings are). An SSH host alias from `~/.ssh/config`
(`github-personal:o/r`) isn't resolved by itself: say what it stands for
before the clone is first adopted:

```console
$ pair-tree project endpoint ~/dotfiles --ssh    # ssh -G resolves the alias
folder: /home/me/dotfiles
identity: remote github-personal:o/r
canonical: https://github.com/o/r
endpoint: https://github.com/o/r (ssh)
project: proj_2d4tn0xk8wqa
$ pair-tree project endpoint ~/dotfiles --url https://github.com/o/r   # or by hand
```

Projects recorded before this keep their IDs: a clone finds the project
recorded under its own spelling first, else the canonical URL's, else
the only project whose URL is the same repository. Where several are,
`adopt` and `worktree create` refuse, naming them, and `--project ID`
chooses one. `remote pull` and `remote status` name a remote's project
that is a local project's repository under another ID.

**A project's name and root.** A project is shown, in `project list`
and in the web UI, by its repository (`o/r`, from its URL's canonical
form), or by its root folder's name if it has no such URL. Its **root**
is the working copy its managed checkouts are cloned from. The first
`adopt` or `worktree create` of a repository records its folder; later
ones in other clones leave the root alone while it is still a working
copy of the project (so a throwaway clone never takes it), and move it
only once it is gone or no longer the project's. Show it, or choose
another clone:

```console
$ pair-tree project root                 # the current folder's project
project: proj_2d4tn0xk8wqa (o/r)
root: /home/me/src/r
remote origin: git@github.com:o/r.git
$ pair-tree project root ~/work/r        # make this clone the root
project: proj_2d4tn0xk8wqa (o/r)
root: /home/me/work/r (was /home/me/src/r)
remote origin: git@github.com:o/r.git
```

**Joining two projects of one repository.** `pair-tree project list`
shows the projects recorded here and which of them are one repository
recorded twice; `project join` makes them one:

```console
$ pair-tree project join proj_9f31c0aa72de proj_2d4tn0xk8wqa --dry-run
would join proj_9f31c0aa72de into proj_2d4tn0xk8wqa (their URLs have the same canonical form)
worktrees moved: 3
$ pair-tree project join proj_9f31c0aa72de proj_2d4tn0xk8wqa
```

Every worktree, commit record and commit alias of one moves under the
other's ID; which one survives is computed (the project whose ID its
URL's canonical form gives, else the one whose ID sorts first), so every
machine joins the same way round. The two must have URLs with the same
canonical form, or be connected by a clone's endpoint (`--clone DIR`,
for the project an SSH alias made before it had one). Afterwards the
dropped ID leads to the survivor: a clone with the old spelling finds
it, and `--project` and `--only-project` given the old ID use it. A join
refuses, changing nothing, when a restricted remote takes exactly one of
the two (`remote projects`: allow both or neither first) or their
automatic mappings aren't the same (`remote auto`). If a join is
interrupted, nothing else is recorded until `pair-tree project join`
(no arguments) has finished it.

A join contacts no remote: the next push publishes the moved worktrees,
and each other machine runs the same join. History another machine
publishes under the old ID later brings that project back on a pull,
which says so; run the join again.

To make a remote say the two are one project, publish the join to it
(after pushing the survivor):

```console
$ pair-tree remote push shared --project=proj_2d4tn0xk8wqa
$ pair-tree remote publish-join shared proj_9f31c0aa72de proj_2d4tn0xk8wqa --dry-run
$ pair-tree remote publish-join shared proj_9f31c0aa72de proj_2d4tn0xk8wqa
published the join of proj_9f31c0aa72de into proj_2d4tn0xk8wqa to shared: generation 12
moved 1 worktree of the remote's to proj_2d4tn0xk8wqa
older versions of pair-tree no longer read shared
```

Several joins can be published in one run, each named by its two IDs
(`publish-join shared OLD1 NEW OLD2 NEW`): they go one after the other,
and one the remote refuses stops the run, saying which were published
and which weren't tried.

From then on the old ID is gone from the remote: every other machine's
next `remote pull` joins the two projects the same way before it brings
anything in (refusing where `project join` would, and saying what to
change), a machine pulling for the first time gets one project, and
`remote gc` removes the old project's commit alias objects. Nothing
else publishes a join: not a push, and not automatic push and pull.
An automatic pull applies a published join by itself only where both
projects have the same automatic mapping to that remote, with pull on,
and then pulls; otherwise it skips the project until a manual pull has
applied the join, or fails saying which setting to change. `remote status` lists the remote's joins and the joins made
here that it doesn't hold. The first join published to a remote makes
older versions of pair-tree refuse it, so upgrade every machine that
uses the remote first.

**Pushing part of your history.** `--all` publishes every thread and
worktree. To publish only what a project, thread or worktree needs, so
unrelated (private) threads stay on this machine, select it instead:

```console
$ pair-tree remote push --project            # the project of the current folder
$ pair-tree remote push --project=proj_3k8d2m1x9q0p
$ pair-tree remote push --thread thread_4h7d2k9m1x0q --worktree wt_5p2n8r3c6v1b
$ pair-tree remote push --project --dry-run  # what it would publish, and why
```

A project brings its worktrees, its commit aliases, and the threads that
own or owned its worktrees (each new conversation of a worktree is its own
thread). A thread brings the worktrees it owns. Either brings what that
history refers to: owners, fork origins, merge sources, the threads
credited with its edits, the worktrees its events record. A push that would
reach another project's worktree that way refuses, naming the references
that led there: add that project to the selection (`--project=ID`) to
publish it. `remote status` shows objects never pushed as `local only`.

**Pulling part of a remote.** A remote several projects push to holds
more than you may want here. Pull takes the same selections, and brings
in what they need the same way, leaving the rest on the remote for a
later pull:

```console
$ pair-tree remote pull --project            # the project of the current folder
$ pair-tree remote pull --thread thread_4h7d2k9m1x0q
$ pair-tree remote pull --project --dry-run  # what it would bring in, and why
$ pair-tree remote status
remote shared: generation 7, pulled to 3, read to 7
```

A project can be named by an ID only the remote has. `remote status`
shows what you left on the remote as `behind`; `pulled to` is the last
generation pulled whole, `read to` the newest a selection read. A pull
with no selection (or `--all`) brings in everything behind.

What stays local: checkouts, sessions and their leases, open turns and
tool windows, locks and caches, and anything mid-change. Push refuses
while a revert, delete or rename is unfinished, and while what it would
publish over is behind the remote: it names those objects (pull them
first). A selected push looks only at what it and the same selection's
pull cover, so other projects' history on the remote doesn't stop it. Remote objects are written once
and never changed, so a push interrupted anywhere is finished by running
it again.

**Deleting from a remote.** Deleting a thread here never touches a
remote. `remote delete` removes threads (with the worktrees they own
there) or worktrees from the remote, leaving every machine's copy alone;
`remote gc` then removes their history, and anything a push uploaded but
never published, from the remote:

```console
$ pair-tree remote delete --thread thread_4h7d2k9m1x0q --dry-run
would delete t/thread_4h7d2k9m1x0q (12 batches in 1 log; kept here)
would delete w/wt_5p2n8r3c6v1b (40 batches in 1 log; kept here)
$ pair-tree remote delete --thread thread_4h7d2k9m1x0q
$ pair-tree remote gc --dry-run
$ pair-tree remote gc
```

After a delete, no machine pushes those objects there again (`remote
status` shows a copy as `deleted on the remote`), and pull ignores
them. Delete refuses while what the remote keeps needs what it would
delete (a fork of the thread, a merge from its worktree): it names each,
so you can add them or leave the thread; or pass `--tombstone`, which
deletes the conversation and keeps each worktree that kept history
still needs as a tombstone on the remote: whole, without an owner, and
frozen, so forks and merges still replay and blame still works, while
the messages are gone. It lists the kept forks of what it deletes:
a fork holds its own copies of its parent's messages up to the point it
forked at, so delete those threads too to remove them. No machine
pushes a tombstoned worktree again (`remote status` shows a copy as
`tombstoned on the remote`); a new machine gets it only with what needs
it; and a later `remote delete` removes it once nothing kept does. From
the first `--tombstone` delete on, a version of Pairtree without
tombstones refuses the remote. Such a delete also records which
projects the deleted thread belonged to, so a machine that restricts
the remote to some projects still knows where the kept fork belongs
(a version of Pairtree from before that record refuses the remote from
then on; a fork whose parent was deleted before stays out of scope on
restricted machines). A tombstone keeps its whole history;
`pair-tree remote trim-tombstones` (`--dry-run` first) cuts each one's
log after the last state that kept history refers to (a fork's origin,
a merge's source or base), so the next gc reclaims the rest. States up
to the cut replay and blame as before; a machine holding the longer
history keeps it, but can no longer publish anything that refers past
the cut, so trim once the work that builds on those later states is
pushed. The first trim makes versions of Pairtree without it refuse the
remote. gc runs while other machines
push and pull: it first retires what it will remove, with a new
generation, then removes it once `--grace` (24 hours by default) has
passed, so a pull that read the remote just before still finds what it
downloads. Both need a version of Pairtree with remote delete on every
machine using the remote: an older one refuses the remote from the first
delete or gc on (update it, then push and pull as usual). Neither runs on
a remote this machine restricts to some projects.

**Compacting a remote.** Every push, delete and gc adds a generation to
the remote, and a machine reading it for the first time reads them all.
`remote compact` writes a checkpoint, the remote's whole state in one
object, and removes the generations behind it:

```console
$ pair-tree remote compact --dry-run
$ pair-tree remote compact
```

It runs while other machines push and pull. The first compaction of a
remote writes its *fence*: a version of Pairtree without `remote
compact` stops there and refuses the remote, so update every machine
that uses it first. The generations up to the fence are kept for good;
later compactions remove everything between the fence and the newest
checkpoint. Compaction also forgets what gc recorded about the keys of
deleted threads and worktrees once it is older than `--grace`. With
`--format 6` (or on a remote already trimmed with `remote
trim-tombstones`) it forgets the same about projects joined into
others; versions of Pairtree from before that format then refuse the
remote, so update every machine first.

**Maintaining a remote automatically.** `remote maintain` has the
worker that does automatic push and pull run gc, compaction or both on
a remote, every seven days unless `--every` says otherwise:

```console
$ pair-tree remote maintain shared --gc --compact
$ pair-tree remote maintain shared          # the setting and its last runs
$ pair-tree remote maintain shared --off
```

It is off until you turn it on, for each remote name on each machine,
and is refused for a remote the machine restricts to some projects. The
worker starts at a sync, a watch or an agent's hook, and maintains only
when no push or pull is due. It never finishes an interrupted push or
pull (a manual one does), keeps a grace of at least 24 hours, and never
makes a remote's first compaction: run `remote compact` once yourself,
after updating every machine. A failure is a warning at the next sync,
once. On Google Cloud Storage, turn it on for the remote name whose
credentials may delete objects.

**Divergence is never merged silently.** If both machines record in the
same thread or worktree between a push and a pull, their logs diverge:
pull refuses, naming them, and changes nothing; each machine keeps its
own history. `pair-tree remote pull --fork` keeps both lines: the remote's
keeps the IDs, and this machine's becomes forks (new threads and
worktrees, forked where the lines part). Your checkouts and sessions
follow the forks, so you go on working in the same folders; push
(`--all`, a project, or the forks by name) publishes the forks, and `worktree merge` brings the lines together:

```console
$ pair-tree remote pull --fork
pulled shared to generation 4: 2 batches in 2 logs, 0 new objects, 2 changed
forked t/thread_4h7d2k9m1x0q at 6: this machine's line is now thread_k2m9q4x1c0p
forked w/wt_5p2n8r3c6v1b at 3: this machine's line is now wt_7k2m9q4x1c0p
  bring them together: pair-tree worktree merge wt_5p2n8r3c6v1b --into wt_7k2m9q4x1c0p
checkout co_9w3e6t1y4u8i → wt_7k2m9q4x1c0p
$ pair-tree worktree merge wt_5p2n8r3c6v1b --into wt_7k2m9q4x1c0p
$ pair-tree remote push --all
```

Fields such as a title or the archived flag merge when only one side
changed them, and refuse when both changed them differently: settle them
with `--ours ID.FIELD` (keep this machine's value; the next push
publishes it) or `--theirs ID.FIELD` (take the remote's), or `ID` or
`all` for every conflicting field there. A worktree's owner changed on
both sides is settled with `--fork`. Pull also refuses while what it
would change is busy (an agent's turn or tool open, a live session, an
unfinished sync). A thread deleted on this machine isn't brought back,
unless something pulled needs its worktree. An interrupted manual pull
blocks every other command until a pull from the same remote finishes it
(`pair-tree remote pull NAME`; a pull from another remote refuses, naming
the remote to pull). An interrupted automatic pull is finished by the
next command that takes PairDB's locks (a sync, a hook, a push or pull),
whichever remote it names; a command that only reads, or a `--dry-run`,
leaves it.

A pull downloads into a staging folder in PairDB, checking each object as
it arrives, and never holds file contents in memory, so a large pull
runs in little memory. If a pull fails part way, is refused, or is a dry
run, what it downloaded stays there, and the next pull uses it instead
of downloading it again; `remote status` shows it, and the folder is
removed once a pull completes.

`remote push --dry-run` and `remote pull --dry-run` say what would
change. Push and pull transfer 16 objects at a time; `--jobs N` changes
that. `remote list` and `remote remove NAME` manage the remotes
(removing one leaves its folder or bucket alone). `pair-tree gc` doesn't
delete the remote's copy of anything (`remote delete` and `remote gc`
do). See [docs/DESIGN.md, "Remotes"](docs/DESIGN.md#remotes).

### Following your code: automatic push and pull

A project can carry its history whenever its code moves: after you push
the code, Pairtree pushes the project's history to a PairDB remote; after
you fetch, it pulls. It is **off** until you turn it on, per project and
only on this machine (nothing is committed, so a clone elsewhere does
nothing until it is set up there too):

```console
$ cd ~/src/proj
$ pair-tree remote auto shared --push --pull
proj_3k8d2m1x9q0p: automatic push and pull with remote shared, watching every Git remote
a push publishes the project's whole recorded history to shared, its conversations and uncommitted edits included
$ pair-tree remote auto            # show the setting
$ pair-tree remote auto --off      # turn it off
```

An automatic push publishes what `remote push --project` would: the
project's whole recorded history, not only what the pushed commits
contain. `--git-remote NAME` (repeatable) watches only those Git remotes;
`--project=ID` names another project. An automatic pull is a `remote
pull --project` of the project: other projects' history stays on the
remote, unless you add `--pull-all` (a whole pull). When an automatic
push finds the project's history behind the remote, it pulls the project
(and what the refusal named) and pushes again; it never brings in another
project's worktrees that way, so a reference to one waits for a manual
pull.

There are no Git hooks or wrappers: whenever Pairtree syncs (`sync`, each
`watch` tick, an agent's hooks) it checks whether the repository's
remote-tracking refs moved, and tells a push from a fetch by Git's reflog
(and, in a jj repository, jj's operation log; a repository whose refs
are stored as reftables can't be read this way, and its moves are only
reported). The transfer then runs in
a background `pair-tree` process, one at a time, so neither your code
push nor an agent's tool call waits for it. It never makes a command
fail: a failure is a warning, shown once, and `pair-tree status` shows
the last push and pull, anything pending or retried, and moves it
couldn't tell apart (which it leaves for you to push or pull by hand). A
pull that would touch something busy (an agent mid-turn, a live
session) is skipped and retried; one that finds the remote diverged
waits for you (`remote pull --fork`). After a fetch it pulls again for a
few minutes, for history the other machine is still pushing. See
[docs/DESIGN.md, "Automatic push and pull"](docs/DESIGN.md#automatic-push-and-pull).

### Google Cloud Storage remotes

A remote can be a bucket, or a prefix in one, that every machine can
reach:

```console
$ pair-tree remote add shared gs://my-pairtree/ashley
added remote shared at gs://my-pairtree/ashley
```

The prefix is optional (up to 256 bytes of lowercase letters, digits,
`_`, `.`, `-` and `/`). A prefix with nothing under it becomes a remote;
one that is a remote already (another machine's) is used as it is; one
holding anything else is refused. `--kind gcs` may be given, but the
`gs://` URL already says so. Objects are only ever created, with a
condition that refuses an existing name, so no write replaces another.

**The bucket.** Create it once, private, in a project you control:

```console
$ gcloud storage buckets create gs://my-pairtree --location=us-central1 \
    --uniform-bucket-level-access --public-access-prevention
```

Threads hold your conversations, so keep it private, and keep the prefix
out of any lifecycle rule that deletes objects: only `remote gc` and
`remote compact` may delete, and an object missing otherwise breaks every machine's pull. The
storage class doesn't matter; object versioning and soft delete (on by
default, for seven days) keep what `remote gc` removes, and bill for it,
until their retention ends.

**Permissions.** Whoever uses the remote needs to create, read and list
objects: `roles/storage.objectCreator` and `roles/storage.objectViewer`
on the bucket. Neither can delete or overwrite, so a principal holding
only these can add to the remote but never damage it. `remote gc` and
`remote compact` also need to delete objects (`storage.objects.delete`,
in `roles/storage.objectAdmin`): give that to one principal, and on the
machine that runs them, add the bucket a second time under another name
with that principal's `--credentials`, used only for `remote gc` and
`remote compact`.

```console
$ gcloud storage buckets add-iam-policy-binding gs://my-pairtree \
    --member=user:you@example.com --role=roles/storage.objectCreator
$ gcloud storage buckets add-iam-policy-binding gs://my-pairtree \
    --member=user:you@example.com --role=roles/storage.objectViewer
```

**Credentials** are Google's Application Default Credentials, found when
a command uses the remote, and never written to PairDB (`remote.json`
names only the bucket and prefix): run `gcloud auth application-default
login` on each machine, or set `GOOGLE_APPLICATION_CREDENTIALS` to a
service account's key file, or run on Google Cloud, where the metadata
server provides them.

**A credentials file per remote.** When this machine's default Google
account isn't the one that may use the bucket (a work laptop syncing
personal history), give the remote a credentials file of its own
instead of changing Application Default Credentials for every tool.
Make one for the other account with gcloud under a separate
configuration folder, so your default login is untouched, and name it
when you add the remote, or later:

```console
$ CLOUDSDK_CONFIG=~/.config/pairtree/gcloud gcloud auth application-default login
$ pair-tree remote add personal gs://my-pairtree/pairdb \
    --credentials ~/.config/pairtree/gcloud/application_default_credentials.json
$ pair-tree remote credentials personal --file ~/.config/pairtree/gcloud/application_default_credentials.json
$ pair-tree remote credentials personal          # prints it; --adc goes back to ADC
```

Every use of that remote (push, pull, status, and the automatic worker
that agent hooks start) reads the file; other remotes keep Application
Default Credentials. PairDB keeps only the path (`~/` expanded, symbolic
links kept as written), never the credentials, and the file is checked
each time without falling back to ADC: a regular file no group or other
may write (`0600`), of type `authorized_user` (what the command above
writes), `service_account` (a key), or `impersonated_service_account`
(what `gcloud auth application-default login
--impersonate-service-account SA` writes), naming only Google's token
and IAM endpoints. `remote list` and `remote status` show which
credentials each GCS remote uses.

Transient failures (rate limits, server errors,
dropped connections, timeouts) are retried with backoff, and a create
whose answer was lost is recognized as this machine's on the retry.
Objects over 8 MiB are uploaded in 8 MiB chunks that pick up where the
bucket says the upload stopped, and a download cut part way continues
from the byte it reached, so a large blob on a flaky link isn't sent or
fetched again from the start.

**Trying it against your bucket.** The backend's tests run against an
in-process fake; one more runs the conformance suite against a real
bucket when you name one, along with a chunked upload whose answers it
loses on purpose and a download it cuts part way, so the bucket itself
settles both. It works under a fresh random prefix
(`pairtree-test-…`) and deletes what it wrote afterwards, which needs
delete permission (`roles/storage.objectUser`, or remove the objects
yourself):

```console
$ gcloud auth application-default login
$ PAIRTREE_TEST_GCS_BUCKET=my-pairtree/tests go test ./internal/remote -run TestGCSLive -v
```

## Safety

Pairtree is built so that recording your work can't destroy it:

* **Nothing on disk is overwritten.** When a sync writes a file, it moves
  the old one aside first and installs the new one only if nothing has
  taken its place. A file saved while a sync writes is kept: it is moved
  to `.pairtree/rescued/` and recorded by the next sync.
* **Unrecorded work is kept.** A revert, a merge and a fork of the
  present sync first, so edits on disk enter the history before anything
  changes. A revert refuses while an agent's tool runs; a fork or a merge
  goes on past a checkout it can't sync (an agent's tool running there,
  say), reporting it: its edits stay on disk, unrecorded. Edits to a file in conflict, which no sync
  records until it is resolved, are rescued rather than discarded.
* **Crashes are recoverable.** Logs are append-only and fsynced batch by
  batch; a torn write is detected and dropped, and every other file is
  replaced atomically. An interrupted sync is finished (or dropped, if it
  published nothing) by the next one; an interrupted revert or delete is
  finished by running it again.
* **Concurrent commands don't interleave.** Syncs, hooks, `watch`, reverts
  and merges take locks in one global order.
* **Deleting is explicit.** `thread delete` only prints what would go
  until you add `--force`, and keeps the history that a surviving
  worktree still came from. The file contents it leaves unreferenced stay
  in PairDB until `pair-tree gc` deletes them (`--dry-run` says what would
  go); gc never deletes history, and deletes nothing when it finds
  damage. Run it once no older `pair-tree` (a long-running `watch`, say)
  is running.
* **No credentials in remote URLs' userinfo.** Remote URLs are stored
  without the user name, password or token written before the host
  (`https://TOKEN@host/…`); an `ssh://` URL keeps its user name. A
  credential in a URL's path or query is kept as it is.

## Status

The first full set of features (everything above) has landed and is used
to develop Pairtree itself, but the formats may still change. Planned
work, such as more hosted remote backends and sharing with other people, is tracked in the issues labelled
[`roadmap`](https://github.com/fantashley/pair-tree/issues?q=is%3Aopen+label%3Aroadmap).

* [docs/DESIGN.md](docs/DESIGN.md): the model, the on-disk formats and
  every command's exact behaviour.
* [integrations/claude-code](integrations/claude-code/README.md),
  [integrations/codex](integrations/codex/README.md),
  [integrations/pi](integrations/pi/README.md) and
  [integrations/antigravity](integrations/antigravity/README.md): the
  Claude Code, Codex and Antigravity CLI plugins and the pi extension.
* [AGENTS.md](AGENTS.md): how to work on Pairtree, for contributors and
  their agents.
