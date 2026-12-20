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

A **project** is a folder that is the top level of a Git repository.
Pairtree imports every file Git tracks, plus untracked files Git does not
ignore. Ignored files (build output, `.env`) stay where they are. The
repository stays a normal Git repository.

A remote is optional. If the project has remotes, managed checkouts get them
too. The project is identified by the URL of the remote named `origin`, or
of its only remote if it has just one; otherwise (no remote, or several and
none named `origin`) by its absolute path. A remote that is a local path is
made absolute against the project folder first, and resolved through any
symlinks if it exists, so the same spelling in two folders doesn't join two
projects. The project's ID is
derived from that identity, so every `worktree create` from a clone of the
same `origin`, or from the same folder, finds the same project; a URL is
compared by its canonical form, so other spellings of it find it too
([One repository, many
spellings](#one-repository-many-spellings)).
`project.json` keeps the project's **root**, a working copy of it, and
that folder's remotes ([The root](#the-root)).

A linked Git worktree (or jj workspace) counts as its repository's
**main working copy** (the first entry of `git worktree list
--porcelain`): its path is the identity when the project has no remote
to go by, and the folder `project.json` keeps. A repository whose main
entry is bare has no main working copy: each of its worktrees is its
own folder, as before (and `workspace add` refuses it).
So the [workspaces](#workspaces-a-folder-per-agent-session) of a
repository without remotes are one project with it, and removing a
workspace never leaves `project.json` naming a folder that is gone. (A
linked worktree adopted before this rule, in a repository without
remotes, keeps its own project: mount accepts either identity for it.)

PairDB never stores the userinfo of a remote URL, where credentials are
usually written (credentials in a URL's path or query are kept as they
are). Before a URL becomes the
identity or is written to `project.json`, its userinfo is removed: in
`scheme://user:password@host/path` and `scheme://token@host/path`, all of
the text before the host (to the last `@` before the first `/`, `?` or
`#`). A user name alone is removed too, outside ssh: Git sends it as the
user name, but a token is often written there (`https://TOKEN@host/…`)
and a server can take it as the secret, so a user name and a token can't
be told apart. An `ssh://` (or `git+ssh://`, `ssh+git://`) URL keeps its user
name, a login rather than a secret, and loses only a password. An
scp-style address (`git@host:path`), a local path and a URL without
userinfo are kept byte for byte, so their identities are the ones recorded
before this rule. Clones of the same repository with and without
credentials are therefore one project, and the next create that rewrites a
`project.json` written with credentials drops them. A project whose
identity was recorded from a credentialed URL before the rule would be
found again under a new ID; no such PairDB exists (the only one that
predates the rule, the dog-fooding one, is identified by an scp-style
address). Managed checkouts don't read remotes from `project.json`: they
take every URL and push URL from the project folder's own Git config, so a
credential configured there keeps working in the checkout.

#### The root

A project's root (`project.json`'s `root`) is the working copy that
stands for it on this machine: managed checkouts are cloned from it, and
take their remotes from its Git config. The first create or adopt of a
repository records its own project folder (a linked worktree's main
working copy, as above) and that folder's remotes: the root's own, read
from the main working copy when the create runs in a linked worktree,
whose Git config can differ (`extensions.worktreeConfig`).

A later create of the same project **keeps the root while it holds**:
the folder exists, is the top level of a Git working copy and that
repository's own project folder (not a linked worktree), and still
finds the project among its own (`Member`, as [One repository, many
spellings](#one-repository-many-spellings) defines it). The create then
only reads the root's remotes again from the root's Git config, so
`remotes` keeps describing `root`. When the root doesn't hold (the
folder is gone, is no longer a repository, or its remote now names
another repository; also a project pulled from a remote, which has no
root here), the create's own project folder and remotes take its place.
Only what is known replaces a root: when the root can't be judged (the
folder or a parent can't be read, Git fails there, as on a damaged
config file, or Git finds no repository in a folder that still has a
`.git`, which is what it says of one it can't read), the create leaves
the document as it is and warns, so a
lasting clone that is unreadable for a while isn't displaced either. A
path or a remote that isn't valid UTF-8 is never written (JSON couldn't
hold it), and a linked worktree's remotes never stand in for its main
working copy's: when the create's own project folder can't be read or
recorded, an existing project's document stays, with a warning, and a
new project is recorded without a root until a later create or
`project root` gives it one.
Before this rule the root followed the latest create, so a short-lived
clone (one made in a temporary folder for a check, and adopted there)
became the root and took managed mounts and their remotes with it when
it was deleted; a root that lasts is never displaced by one. As before,
the update comes after the worktree is published, and its failure is a
warning: the previous root and remotes stay.

`pair-tree project root [DIR]` shows or sets it. With no DIR it prints
the root of the current folder's project (a checkout's worktree's
project, else the one the folder finds) and its recorded remotes, and
says why if the root no longer holds; it takes no lock and writes
nothing; a root that can't be judged is shown as such. With DIR it
makes DIR the root of DIR's project (found the same way; a dropped
project's ID stands for its survivor), under the project's lock,
recording DIR's remotes as a create does: one atomic replacement of
`project.json`, so an interrupted set has either happened or not. DIR
is read twice, before the lock to find the project and again under it,
and what is written is the second reading; a project that changed in
between refuses. It refuses a folder that
isn't the top level of a Git working copy, a linked worktree (it names
the main working copy, which can be the root), a managed checkout (a
clone of the root), a folder no project is recorded for, and a folder
that isn't a working copy of the project; and it fails, rather than
guess, when PairDB can't say whether DIR is a checkout. The root is
local: it is never pushed.

**Names.** A project is shown by its repository: the path of its
identity URL's canonical form without a final `.git`, whole on a known
forge (`OWNER/REPO`, a group path included) and its last two segments
elsewhere; where space is short (the web UI's breadcrumbs and notes),
by the last segment alone (`REPO`). A project whose identity has no
canonical form (no remote, a local path, an unresolved host alias) is
shown by its root folder's base name, else its identity, else its ID.
`project list` and the web UI's project pages show the name first and
the root folder as secondary text. The name is derived, never stored.

#### One repository, many spellings

The same repository is often cloned under different spellings of its
URL: `git@github.com:o/r`, `git@github.com:o/r.git`,
`https://github.com/o/r`, `ssh://git@github.com/o/r`, or through an SSH
host alias (`github-personal:o/r`, on a machine with two GitHub
accounts). These are one project: a URL is compared by its **canonical
form** (`gitx.CanonicalRemote`), never by its spelling, and a project's
ID never changes once recorded.

**The canonical form** is a URL, or nothing:

* **Known forges**, where every transport names the same repository and
  the SSH login is always `git`: `github.com` (and GitHub's SSH endpoint
  `ssh.github.com` on port 443), `gitlab.com`, `bitbucket.org` and
  `codeberg.org`. An `ssh://`, `git+ssh://`, `ssh+git://`, scp-style
  (`git@host:path`), `git://`, `http://` or `https://` spelling, with the
  SSH user `git` or none and no port (or the default port of `git://`,
  `http://` or `https://`), becomes `https://HOST/PATH`: the host
  lowercased, a leading `/`, trailing `/`s and one final `.git` dropped,
  the path's case kept. A forge's name is taken to mean the forge: a
  machine whose SSH configuration sends it elsewhere (a `Host
  github.com` block with another `HostName` or `Port`) says so with an
  endpoint (below). An SSH URL that writes a port, `:22` included, is
  treated as any other host's (the configuration may give the portless
  form another port, so the two aren't known to be the same), except
  SSH to `ssh.github.com` on port 443 (and only that), which is GitHub:
  `ssh://git@ssh.github.com:443/o/r.git` becomes
  `https://github.com/o/r`. A port `--ssh` resolved (below) is the one
  SSH uses, so there 22 on a forge is the forge.
* **Other hosts** keep everything that can tell two repositories apart:
  the transport, the SSH login, the port, and the path as written, `.git`
  and trailing `/` included (a server can hold both `/srv/repo` and
  `/srv/repo.git`). Only the host is lowercased, the default port of
  `git://`, `http://` and `https://` dropped (an SSH port is kept as
  written, `:22` included: without one, the configuration may choose
  another), `git+ssh` and `ssh+git` written `ssh`, an HTTP URL's
  userinfo dropped (as PairDB always does), and an absolute scp-style
  path written as its `ssh://` URL (`me@host:/srv/r` is
  `ssh://me@host/srv/r`). A `git://`, `http://` or `https://` URL's
  path is kept as written, escapes included and never decoded (a server
  may tell `%2F` from `/`); an `ssh://` URL's path is decoded, as Git
  sends it to the server, and an scp-style path is literal.
* **Nothing** for a local path, a `file:` URL, a remote helper
  (`foo::…`), a URL with a query or fragment, or a relative scp-style
  path on a host other than a forge (`me@host:r` is relative to a home
  folder, which another login doesn't share): such a project is
  identified as before.

**SSH host aliases** are resolved only when asked, once per clone, never
during a lookup, pull or status: OpenSSH's configuration can run
commands (`Match exec`), and some machines have no `ssh` or use another
command for Git. `pair-tree project endpoint [DIR] --ssh` runs
`ssh -G` (bounded to 5 seconds, with the URL's user and port, so it
evaluates what `git fetch` would) on the clone's identity URL (Git's
effective fetch URL, `insteadOf` applied, as `git remote get-url` gives
it), takes the effective `hostname`, `port` and `user`, and stores the
canonical form of the URL they make, its port written out. It refuses,
leaving any endpoint as it was, when that URL isn't SSH, when Git
wouldn't run plain `ssh` for the clone (`GIT_SSH_COMMAND`, `GIT_SSH` or
the clone's `core.sshCommand` set: another configuration file could give
another destination), when `ssh -G` fails or is slow, and when the
result has no canonical form (a relative scp-style path that resolves to
a host other than a forge: written as an `ssh://` URL, it would name
another folder); each refusal says to use `--url`. `--url URL` stores a
URL's canonical form given by hand (no `ssh` needed); `--remove` forgets
it; with no flag it prints the clone's identity, its canonical form, any
endpoint and the project the folder finds. The endpoint is
kept on this machine only, in `endpoints/<folder-key>.json`
(`{path, origin, url}`, the folder being the project folder of the
clone, `ProjectRoot`), and applies while the clone's identity URL is
still the `origin` it was made for: a changed origin makes it stale
(ignored, and `project endpoint` says so). Two machines whose aliases
lead to different endpoints get different canonical forms, as they
should.

**New projects** are identified by their canonical form: identity kind
`remote`, identity the canonical URL (the endpoint's, if one applies),
ID `ProjectID("remote", URL)` as always, so two machines on this version
derive the same ID whatever their spellings, an older version that
clones the canonical spelling finds the same project, and pull's check
that a project's identity gives its ID still holds. A canonical URL
always names a network location, so it is published. A project whose
URL has no canonical form is identified as before.

**Existing projects** keep their identity, ID and what they published.
A folder that isn't a checkout finds its project (create, adopt and its
recovery, `--project DIR` and `--only-project DIR`, blame by folder,
`remote auto`) among the local projects, read from
`projects/*/project.json`:

1. the one whose identity is the folder's own spelling (today's
   project, so every existing clone keeps its project), or whose ID it
   gives (a pulled project without an identity), unless an endpoint
   applies: an endpoint says what the spelling stands for on this
   machine, so the spelling itself, which another machine's
   configuration may have pointed elsewhere, is then no candidate, for
   finding a project or for any check below;
2. else the one identified by the canonical URL (or whose ID it gives);
3. else the only `remote` project whose stored identity has the same
   canonical form (computed from the stored text, never through SSH);
4. else, if several do, none: the create or adopt is refused with
   `ErrProjectAmbiguous`, naming them, and `--project REF` (on `adopt`
   and `worktree create`) chooses one; an agent's hook reports the
   refusal and leaves the folder unadopted;
5. else a new project, as above.

`--project REF` accepts only one of these candidates (the folder's
spelling, the canonical URL's project, or an equal canonical form). An
adopt checks the project it was given before anything records it, then
records it in its intent (`project`), so a retry of an interrupted adopt
keeps that choice: a retry without `--project` uses it (while it is
still a candidate), and one with another `--project` replaces it until
the adopt's worktree is published there, and is refused, naming it,
after. An intent an older version wrote has none and resumes as before,
its worktree, once published, checked as below. `workspace add` records
the workspace's worktree into the source checkout's project (with
`--fork`, the forked worktree's), kept in its record, while that is a
candidate of the new folder. A
create takes the lock of the project it picked and of the canonical
URL's project ID, then looks again, and starts over if the pick changed,
so two creates of one repository under different spellings agree.
Wherever a folder is checked against a worktree's own project (mount
`--existing-checkout`, an adopt's recovery, a managed mount's source
folders, workspace removal's project folder), any candidate counts, the
legacy path fallback for linked worktrees included.

**Duplicates.** Two projects of one repository can still exist: a
machine that recorded the repository under the old rule, or whose
alias wasn't resolved, and another machine's project pulled from a
remote. Pull never merges them: objects keep their IDs, and restricted
remotes' lists, selections and automatic mappings name exact IDs. Pull
reports a project it brings in whose canonical form equals a local
project's with another ID, and `remote status` reports the remote's
projects that do, naming both, so the person picks one with `--project`
(and, to publish the other's history too, allows both IDs), or joins
the two ([Joining two projects](#joining-two-projects)).

#### Joining two projects

`pair-tree project join A B` makes two projects of one repository one:
every worktree, commit record and commit alias of one is moved under
the other's ID, and the first project is gone from this machine. A
project's ID still never changes: the **survivor** keeps its ID,
identity and `project.json`; the **dropped** project's ID becomes a
redirect to it. `pair-tree project list` shows the local projects (ID,
name, identity, worktrees, root folder, canonical form), which of them
are duplicates of
one another, the redirects and an unfinished join.

```
pair-tree project join A B [--clone DIR] [--dry-run]
pair-tree project join                 # finish an interrupted join
pair-tree project list
```

A and B are projects: an ID, taken as written (a redirect isn't
followed, so a dropped project that came back can be named), or a
folder in a clone, which names the project the folder finds.

**Which may be joined, and which survives.** The person never chooses
the direction: it is computed from the pair, the same for either
argument order and on every machine, so two machines that join the same
duplicates can't join them opposite ways.

For a first join, both projects must be identified by a remote and
have their identity stored here: a project pulled without one (its identity named no
network location, so it wasn't published) isn't joined until a create
or adopt from its clone has filled it in, so that every machine that
can join the pair reads the same two identities. The pair may then be
joined when

* their stored identities have the same canonical form (what
  Duplicates, above, reports);
* or `--clone DIR` names a clone that connects them: its endpoint
  applies (made for its current origin; a stale one proves nothing),
  the endpoint's URL is one project's canonical form, and the clone's
  own spelling is the other's identity. This is how the project an SSH host alias made before it had an
  endpoint is joined. What the alias stands for is this machine's
  knowledge: it makes the pair eligible here, never decides the
  direction, and no redirect ever leaves the machine;
* or a redirect from one to the other already exists (the dropped
  project came back, below): the join is repeated, the same way round.
  A repeat needs nothing else: the redirect holds the dropped project's
  identity, checked when it was written, so a project that came back
  without one (it isn't published when it names no network location)
  is joined again all the same.

Nothing else is evidence: not a shared commit, a folder's name, or a
project identified by its path. The evidence is checked again under the
locks, before anything is written.

The survivor depends only on the two projects' IDs and stored
identities, which every machine that can join them holds alike (an ID
is derived from its identity, and a join needs both). A project is **canonically
identified** when its ID is the one the canonical form of its own
stored identity gives (`ProjectID("remote", C)`): a project made since
canonical forms, or one whose spelling was canonical already. If
exactly one of the two is, it survives; else (neither is: two old
spellings) the one whose ID sorts first. So with a clone's endpoint as
the evidence, two machines whose endpoints connect the pair from
opposite sides still pick the same survivor. An existing redirect
between the two fixes the direction; a redirect the other way round
refuses the join.

**What a join does**, in this order, after writing its journal:

1. **Commit aliases.** The survivor's `commit-aliases.jsonl` is kept as
   it is. The dropped log's batches follow, in their order, each under a
   new batch ID chosen in the journal, each record keeping its identity
   (`first_batch`, as when [diverged logs are
   combined](#diverged-commit-aliases)); a batch whose identity the
   survivor's log already holds isn't appended again, so a repeated
   join, and a second machine's join after it pulled the first's, add
   nothing twice. Spans name a worktree and a record, never a project,
   so they stay as they are, `unalias` records included. The fold is
   unchanged (a commit's last record decides), and the result and the
   dry run are read from it: for each commit that a batch this join
   appends names and the survivor's log named already, the statement
   that holds afterwards (the appended one, being last). A batch
   skipped for its identity changes nothing and is not listed: what the
   survivor's log said after it still holds.
2. **The redirect**: `joined/<dropped-id>.json` (`{id, into,
   identity_kind, identity, time, aliases}`), outside `projects/`, so
   nothing an older version rewrites drops it. `aliases` lists the
   batch IDs of the dropped project's alias log this machine has
   consumed, appended or skipped, in this join and earlier ones (what
   came back, below, is told by it). Redirects that named the dropped
   project are rewritten to name the survivor.
3. **Worktrees.** Every worktree whose `project` is the dropped one,
   detached and tombstoned ones included, gets the survivor's. Worktree
   IDs, checkouts, edits, events and sessions name no project and are
   untouched.
4. **Records.** An adopt intent's and a workspace record's `project`
   naming the dropped project (a finished workspace's record stays for
   the workspace's lifetime) is rewritten to the survivor.
5. **The survivor's document**: if its `root` no longer exists and the
   dropped project's does, it takes the dropped one's `root` and
   `remotes`. Its `commits.jsonl` and `commits-index.json` are removed
   together and rebuilt from its worktrees' logs, the moved ones
   included, when next needed.
6. **Restricted remotes** (`remotes/<name>/remote.json`, `projects`): a
   list holding both projects keeps the survivor only; a list holding
   neither is untouched. A list holding exactly one of them refuses the
   join before anything is written, naming the remote: either answer
   would silently widen or narrow what that remote may hold, so the
   person first allows both or neither (`remote projects`). A list is
   never emptied. Lists are read through the redirects already in
   force: when a join is repeated, a list holding the survivor holds
   the dropped project too (it leads there), so the repeat goes through
   and the list stays as it is.
7. **The automatic mapping.** A mapping is consent to publish one
   project's history, and the survivor's history is now both: so the
   join goes ahead only if neither project has a mapping, or both have
   and they agree in everything but their IDs and baselines: the
   remote and what it was when each was written (kind, location,
   endpoint, billing project), the Git remotes, push, pull and other
   projects. Then the survivor's mapping is written anew with those
   same values, the remote's pinned ones included (a new mapping ID, so
   the next look at the repository is its baseline), and the queued
   requests and cursors of both are dropped. One mapping only, or two
   that differ, refuse the join before anything is written: the person
   first sets up the same mapping on both (`remote auto`), or turns it
   off (`remote auto --off`) and sets it up again after the join.
   When a join is repeated, the survivor's mapping has covered both
   since the first join (the dropped project came back without one),
   and stays as it is.
8. **The dropped project's folder** is removed, then the journal.

Endpoints are kept by folder and hold a URL, not an ID: untouched. A
remote's receipt is untouched too: keys and agreed values stay under
the IDs they were exchanged under.

**Finding the survivor.** A redirect makes the dropped ID another name
of the survivor wherever a project is looked up or named on this
machine:

* A folder's lookup (above) applies the endpoint rule first (with an
  endpoint, the spelling's own ID is no candidate, redirected or not),
  then follows redirects from each ID it derives before asking whether
  the project exists, and gives a create the survivor's stored identity.
  So a clone whose spelling gave the dropped ID finds the survivor, and
  a project of the dropped ID that reappears (below) is never picked
  for a create, nor counted among the equal canonical forms.
* `--project`, `--only-project` and `remote projects` given a dropped
  ID use the survivor, and say so (only `project join` takes an ID as
  written).
* [Restricted remotes](#restricted-remotes), selections and automatic
  consent classify by the redirected ID: a worktree's project (from
  this machine's document or the remote's), a project's document and
  alias log, and a list's own entries are all followed through the
  redirects first. So a worktree the remote still holds under the
  dropped ID is the survivor's, in scope where the survivor is, and the
  push that publishes its new `project` goes through; `--project=S`
  selects it, on push and on pull. Nothing is widened: the join refused
  unless the list held both IDs or neither.

**Crash safety.** The whole plan is one journal, `join-pending.json` at
the top of PairDB, written and made durable before the first change:
both IDs and the evidence, each worktree to move, each alias batch to
append (its identity and its new ID), the records to rewrite, each
remote's list before and after, the mapping to write. Every step
compares what it finds with the plan's old and new value and does only
what is left, so a join interrupted anywhere is rolled forward by
running `pair-tree project join` again (with no arguments, or the same
ones); another join refuses until then. While the journal exists
nothing else runs: every lock set, the blob guard alone, a remote's
lock, the automatic worker's and the automatic state's lock all refuse
with `ErrJoinPending` (an agent's hook denies its tools with the
advice, as for an interrupted pull). The journal is removed last, after
the dropped folder.

**Locks.** A join takes the automatic worker's lock without waiting (a
running worker refuses the join: try again; the worker's own join,
[Publishing a join](#publishing-a-join), holds it already), the lock
of every remote
(by name), then the blob guard exclusive, under which no lock set is
held anywhere: it plans, writes the journal and does steps 1 to 6.
Every write of a remote's list (`remote add --only-project`, `remote
projects`) holds the blob guard too, shared, from resolving its
projects through the redirects to saving the list. So a remote added
under a new name while a join runs either saved its list before the
join read the lists (a list holding one of the two refuses the join),
or resolves its projects after the join's redirect exists, or is
refused by the journal. The join
releases the guard for step 7, done under the automatic state's lock
(which is never taken with the guard), still holding the others, with
the journal keeping everyone else out; then takes the guard exclusive
again for step 8. Before the journal is written it refuses while a
pull's journal exists, and while a remote whose list it would change
has an unfinished push (finish it with a push or a pull).

**Remotes.** A join contacts no remote. What follows it by itself is
what already replicates: the next push publishes each moved worktree's
`project` (a field one side changed) and the survivor's longer alias
log. The dropped project's document and alias log stay on the remote,
untouched and still under its ID; this machine's receipt has their
agreed values, so pulls keep skipping them here. Until the join is
[published as such](#publishing-a-join) (`pair-tree remote
publish-join`), that is all:

* **Another machine** that pulls takes the worktrees' new `project`
  like any field (its restricted lists and automatic mappings still
  decide for themselves: a worktree now in a project they leave out is
  out of scope there, as always). Its own copy of the dropped project
  stays, with whatever only it recorded there; pull and `remote status`
  still report the duplicate, and the person runs the same join there.
  The survivor is the same one, and alias batches are recognized by
  identity, so the machines converge.
* **History published later under the dropped ID** (by a machine that
  hasn't joined, or an older version) brings the dropped project back:
  on a pull that needs it (a worktree recorded under it), and when the
  remote's alias log for it holds a batch the redirect's `aliases`
  doesn't list (an alias or an `unalias` recorded elsewhere since,
  which would otherwise stay skipped as a change to a project deleted
  here). A whole pull, and a pull of the survivor (`--project=S`),
  check that, and then bring back the dropped project's document and
  its whole alias log. Pull and `remote status` report it as joined
  into the survivor here, lookups keep following the redirect, and the
  join is run again (`pair-tree project join D S`, by ID); it consumes
  the log, so the same batches don't bring it back twice.
* **A machine with no history of either** still pulls both projects
  (the dropped one empty, or with only its alias log) and sees them as
  duplicates.

Publishing the join ends all three: the remote's state then holds the
redirect, pulls apply it, the dropped project can't come back from
that remote, and a fresh machine gets one project.

`worktree create` records a commit (`HEAD` by default) from Git's objects,
or with `--from-working-copy` the folder as it is on disk. Either way the
worktree records its **base commit**: the commit recorded, or `HEAD` for
the working copy. A repository with no commits yet has no `HEAD` to record:
`worktree create` refuses it unless `--from-working-copy` is given, and then
the worktree has no base commit.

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

### Forking a thread

`pair-tree thread fork T [--at EVENT]` makes a new thread from the point
right after `EVENT` (default: now, T's last event; forking now syncs T's
checkouts first, and a sync that fails, while an agent's tool runs say,
leaves that checkout's unsynced edits out, with a warning). It refuses
while T is reverting or being deleted.

* **Worktrees.** Each worktree T owned at that point (as revert works it
  out from the events; forking now, the worktrees T owns, at their heads)
  is forked into a new worktree owned by the new thread: `start.json` is
  the parent's manifest at that sequence in full, conflict entries
  included, so the fork replays without its parent; `fork_origin` names
  the parent worktree and sequence; the project, source folder, base
  commit and `included` list are the parent's. It has no checkouts until
  `worktree mount` makes one, which clones the parent's large files where
  the file system can (see [Cloned files](#cloned-files)).
* **Conversation.** The new thread's log starts with a copy of T's events
  up to `EVENT`, hidden ones included, numbered as they were, so
  `thread show` gives the transcript as it stood at `EVENT` and event
  numbers mean the same in both. In the copies, a forked worktree is
  replaced by its fork at sequence 0 (in `heads`, attach and detach
  events, and a revert's lists): before the fork point, a fork's worktree
  stands where it started, so reverting the fork to an event before the
  fork point rewinds its conversation and leaves its worktrees at their
  start. A worktree that wasn't forked (T had detached it by `EVENT`)
  leaves `heads` and a revert's lists, and its attach and detach events
  keep its ID, as history, without a head, so they give the fork no
  claim on it: a revert of the fork, or a fork of it `--at` an earlier
  event, leaves it alone. A forked worktree the copies
  don't show as owned gets an `attach` event at sequence 0 after them.
  `thread.json` names the parent thread and event (`parent`), and the
  title is `--name`, else T's title marked as a fork.
* **Sessions.** The first agent session bound to a fork as the owner of
  the checkout it starts in (a fork's mounted worktree, or a `workspace
  add --fork` folder) gets the fork's conversation as context, as a
  session after a revert does: the visible transcript, its latest
  entries up to a size bound, after an introduction saying whose fork it
  is and what the folder holds (the parent's files at the fork point,
  for a forked worktree; for a workspace, the base commit without the
  parent's uncommitted edits). "First" means no session record names
  the thread yet (records are never deleted). After a revert of the
  fork, the revert's context is given instead. The context is the hook's
  answer: a hook stopped after saving the binding leaves the session
  bound without it (`thread show` gives it). Later sessions get none, as
  for any thread. A shared fork's sessions get theirs through claims
  (below). A new conversation started in a fork's checkout continues
  the fork while it is waiting for its conversation (no `user` message
  since the fork point): see [New conversations](#new-conversations).
* **Order and locks.** The fork holds T's lock, the locks of the worktrees
  it forks (forking now: `ThreadLocks(T)`, since it syncs), and the new
  thread's. It writes each new worktree's `start.json` and `head.json`,
  then `thread.json`, then each `worktree.json` (which publishes it),
  then the copied events in one batch. An interrupted fork leaves a
  thread with fewer worktrees or events than planned, or unpublished
  folders, which every reader ignores; deleting the thread removes it.
* **Sharing instead of copying.** `thread fork T --share` copies the
  conversation but no worktree: the new thread works in T's worktrees
  as a guest (see [Sharing worktrees](#sharing-worktrees)).

### Ownership

Every worktree has exactly **one owning thread** at a time, or none while
detached. `worktree attach` refuses a worktree that another thread owns;
detach it first. Because of this, a checkout always resolves to a single
thread, and reverting or deleting a thread can only touch worktrees that
thread owns. A session can still record what its agent writes in another
thread's checkout, as a guest, without owning it (see [Guest
checkouts](#guest-checkouts)), and that is how threads share a
worktree: there is no co-ownership (see [Sharing
worktrees](#sharing-worktrees)).

Ownership is stored in one place, the `owner` field of `worktree.json`.
The thread's list of worktrees is derived from it. Attach and detach events
in the thread log are history only.

Each conversation with an agent is a thread of its own: a new
conversation in a checkout whose owner thread holds another one takes
the worktree over at its first prompt, in a **handover** (see [New
conversations](#new-conversations)).

### Sharing worktrees

A subthread or fork that works on its parent's files, rather than on a
copy of them, is a **shared fork**: a thread that owns no worktree and
records in its parent's as a guest. Co-ownership is not supported: two
threads' `heads` naming one worktree would make a revert of either
rewind the other's edits, which is what single ownership prevents. So
the owner's history, revert and delete work as before, and the shared
fork's edits are guest edits, credited to its own thread, turn, agent
and model (see [Guest checkouts](#guest-checkouts)).

* **Fork.** `pair-tree thread fork T --share [--at EVENT] [--name N]`
  syncs T's checkouts and copies T's events as any fork does (up to
  `EVENT`, default T's last event), but forks no worktree: every
  worktree in the copies is one the new thread doesn't own (it leaves
  `heads` and a revert's lists, and attaches and detaches lose their
  heads), so the fork's revert never rewinds T's worktrees.
  `thread.json` gets `shares`: the worktrees T owns, and those T itself
  shares, at that moment (IDs only), whatever `EVENT` is: a shared fork
  works on the files as they are now. So with `--at` an event before
  T's last, the conversation describes files that may have changed
  since, and the fork's copies end with one `system` event (author
  `pair-tree`, no heads, in the copies' batch) saying so: the
  conversation stops at `#EVENT` while the shared files are as they are
  now, and for each shared worktree, the paths changed since (T's head
  of it at `EVENT`, read from T's own events as a revert reads them, not
  from the copies, which lose their heads; against its head now, at most 50 paths listed and the rest counted; or that T
  didn't own it at `#EVENT`). `parent.event` is `EVENT`. The fork's
  order and recovery are an ordinary fork's: `thread.json`, then the
  events (copies and note) in one batch; an interrupted one is a thread
  with fewer events than planned, which the command never claimed for
  (it claims only once the fork is made) and `thread delete` removes.
  `shares` gives no ownership, adds no reachability edge, and names
  worktrees that may later be detached, change owner or be deleted; a
  share of a worktree that is gone or tombstoned counts for nothing.
* **Claims.** A session binds to the owner of the checkout it starts in,
  so a session of the shared fork needs to be pointed at it: a
  **claim**, `claims/<checkout-id>.json` (the thread, the time, and an
  expiry 10 minutes later), written under the checkout's lock. `thread
  fork --share` writes one for the checkout around the current folder
  when that checkout's worktree is shared; `pair-tree thread claim F
  [DIR]` writes one for the checkout around `DIR` (default: the current
  folder), whose worktree must be in `F`'s `shares`, replacing any
  claim there. Both print the checkout's folder and that the next
  agent session started there will be `F`'s. `pair-tree status`
  shows an unexpired claim on the checkout.
* **Binding.** A SessionStart that binds a session (one not already
  bound: a new session, or one unbound) in a checkout with an
  unexpired claim, holding that checkout's lock and the claimed
  thread's locks, binds it to the claimed thread instead of the owner,
  if that thread exists, isn't reverting or being deleted, has the
  checkout's worktree in its `shares`, didn't revoke the session, and
  has no other live session. It removes the claim first, then saves the
  session's binding, in the same lock set, and gives the agent the
  thread's transcript as context, after an introduction naming the
  parent thread and the event it was forked at, and saying the files
  are the shared ones as they are now. A claim is used once: a
  SessionStart stopped between the two writes leaves the claim gone and
  the session unbound (it binds as usual at its next SessionStart; claim
  again for the fork), never two sessions bound by one claim. The context is the
  hook's answer, as the transcript after a revert is: a hook stopped
  after saving the binding leaves the session bound without it (`thread
  show F` gives it). If the claim can't be used, it stays, and the
  session binds as it would without one, with a warning naming the
  reason. Any new session in that checkout can take the claim while it
  lasts, the owner's too: run the agent right after claiming. An
  expired claim is removed by the next SessionStart that finds it, and
  a delete that unregisters a checkout removes its claim. A session a
  claim bound continues the fork when it resumes or compacts under its
  own ID, or under a new ID whose `session.start` names it in
  `continues` (see [New conversations](#new-conversations)). Any other new session ID (`/clear`, `startup`, `new`) is a new
  conversation: without a claim it binds to the owner, and becomes a
  thread of its own at its first prompt (see [New
  conversations](#new-conversations)); to give it to the fork, claim
  the checkout again first. A session a claim binds continues the fork:
  it is never pending a handover.
* **Unbound sessions.** A session that was bound before but is unbound
  now (another session took its thread) is bound afresh by a claim in
  the checkout it starts in, rather than resumed on its old thread.
* **Recording.** The session's checkout is a guest target of every tool
  of the session that runs in it (its `cwd`) or writes to it (its
  `paths`), as for any guest, with guest windows, attribution (`unknown`
  while sessions of the owner and the fork write at once), strict mode
  and the revert guard unchanged. A resumed session, or one whose lease
  ended, stays bound while its checkout's worktree is owned by its
  thread or is in its thread's `shares`.
* **Revert.** Reverting the shared fork rewinds its conversation and
  revokes its sessions, like any revert; its guest edits are left as
  they are and listed in the event's `guests`. `pair-tree thread undo F`
  undoes them (see [Undoing guest edits](#undoing-guest-edits)).
* **Fork, delete, blame, gc.** A fork of the shared fork owns nothing
  (`--share` shares what it shares). Deleting it leaves its guest edits
  and removes nothing from the shared worktrees; a claim naming a
  thread that is gone is ignored and removed by the next SessionStart
  that finds it. Blame shows its edits as guest edits. A claim holds no
  blob: garbage collection ignores `claims/`.
* **Workspaces.** A shared fork shares the parent's checkout folder.
  A fork that needs a folder of its own is an ordinary fork, mounted,
  or `workspace add --fork` (see [Workspaces](#workspaces-a-folder-per-agent-session)).

## PairDB layout

PairDB lives in `$PAIRTREE_HOME`, by default `$XDG_DATA_HOME/pairtree`
(`~/.local/share/pairtree`). Everything is plain files: JSON documents,
append-only JSON Lines logs, and a content-addressed blob store.

```
$PAIRTREE_HOME/
  blobs/ab/cdef…            zlib-compressed contents, named by SHA-256 of the raw bytes
  projects/<project-id>/
    project.json            root path, remotes
    commits.jsonl           commit SHA → worktree and record (blame index, rebuildable)
    commits-index.json      per worktree, the last log sequence indexed
    commit-aliases.jsonl    commits that rewrite others, with the lines they
                            map (see Rewritten commits; not rebuildable)
  threads/<thread-id>/
    thread.json             title, parent, archived, revert epoch, created time,
                            the worktrees a shared fork shares
    events.jsonl            messages, attaches, detaches, reverts (append-only)
    turn.json               the open turn, tool windows and running subagents, if any
    revert.json             an unfinished revert's plan, if any
    delete.json             the worktrees an unfinished delete removes, if any
    rename.json             an unfinished rename (its event's batch and text,
                            the new title), if any
  worktrees/<worktree-id>/
    worktree.json           project, source folder, source (commit or working
                            copy), base commit, fork origin, owner,
                            included paths, checkouts (ID and path), tombstone,
                            pending owner event or handover, the revert that reserves it,
                            whether it records gitlinks
    start.json              the starting manifest (self-contained)
    edits.jsonl             edits, merge records, commit records (append-only)
    head.json               cache of the manifest at the latest record, with
                            its sequence and log offset
  checkouts/<checkout-id>.json   path, worktree, kind, last-synced sequence and
                                 manifest, pending sync, stat cache, the
                                 commit HEAD was at when a sync last looked
                                 (and a hash of HEAD's newest reflog entry
                                 then), submodules awaiting the worktree's
                                 commit
  sessions/<agent>/<session-id>.json   binding, epoch, lease, current model, start folder
  claims/<checkout-id>.json the thread the next session started in the checkout
                            binds to, until when (see Sharing worktrees)
  adopt/<folder-key>.json   an unfinished adopt: the folder and its worktree's id
  workspaces/<folder-key>.json   an unfinished `workspace add` or `remove`
                            of the folder (see Workspaces); an add with
                            `--fork` keeps its fork's plan and events here
  locks/                    advisory lock files; locks/gc/gc.lock is the blob
                            guard (see Garbage collection)
  remotes/<name>/           a remote's configuration and receipt;
                            remotes/pull-pending.json is an unfinished
                            pull's journal (see Remotes)
  joined/<project-id>.json  a redirect: the project a join moved this
                            ID's history to (see Joining two projects)
  join-pending.json         an unfinished join's journal
  llm.json                  this machine's model providers, by project
                            (see Model-backed commands); never pushed
```

JSON documents are always replaced whole: written to a temporary file,
fsynced, renamed over the old one, and the folder fsynced.

`turn.json` holds the open turn (`open`: session, agent, start time, the
event that recorded the prompt and `prompt_id`, the agent's own id for
the prompt), the running subagents its turns launched (`subagents`, keyed
by the subagent's id: see [Subagents](#subagents)), and the open tool windows (`windows`, keyed
by the tool call's id: session, agent, tool, subagent, open time, `limit`,
the seconds it may stay open, `lease`, the id of the session's lease
it opened under, and, when they apply, `actor: human`, `model`,
`launches_subagents`, `parent_call` and `turn`, the prompt event of the
turn its work is credited to (a running subagent's current run's turn, else
the session's open turn), which credits a subagent its `launch_call`
names), and `closing`, a capture of abandoned windows in
progress (the windows, the author, the heads before it synced, the
batch id of its `system` event, and `no_turn` or `event`, the turn it
credits), so an interrupted capture is finished as
planned. It is written under the thread's lock, and removed when all four
are empty. A session record holds the agent, the session id, the thread it
is bound to and the epoch it was bound at (kept once it is unbound, with
`unbound` saying why), the checkout, the agent's transcript path, the
last `model` its own events reported, `continues` (the session it
continues under a new ID, if its start said so), `return` (while it is
**returning**: the worktree its first prompt hands back to its thread,
and the process that resumed it; see New conversations), `shared` (while it is refused
because another session's live lease holds the thread: that session,
the checkout and the refused process; see Session leases), and `lease` (`id`,
new for each lease taken, `pid`, `start`, and `seen`, the time of the hook
that took or renewed it; none once released). A record naming a thread
is written under that thread's lock; binding it to another thread holds
both.

### Manifest entries

A worktree's state is a **manifest**: a map from path to entry.

```json
{"type":"file","mode":"100644","hash":"9c1d…"}
{"type":"file","mode":"100755","hash":"77ab…"}
{"type":"symlink","hash":"e3b0…"}
{"type":"gitlink","oid":"5f2a…"}
{"type":"conflict","kind":"binary","base":{…},"ours":{…},"theirs":{…}}
```

* `file` entries hold the raw bytes, line endings included, exactly as on
  disk. `mode` is `100644` or `100755`, as in Git.
* `symlink` entries hold the link target as the blob. Pairtree never follows
  symlinks when scanning, hashing or writing.
* `gitlink` entries record a submodule: `oid` is the commit its
  repository has checked out (lowercase hex, 40 or 64 digits), a Git
  object id, not a blob. The path is a leaf: nothing below it is
  recorded, and `.gitmodules` is an ordinary file. Only worktrees that
  record gitlinks have them: see [Submodules](#submodules).
* `conflict` entries record an unresolved conflict: its `kind` (`text`,
  `binary`, `modify-delete`, `type`, `symlink` or `gitlink`) and the three
  sides, any of which may be `null` (absent). A side is a file, symlink or
  gitlink entry, or,
  for a `type` conflict folded from a prefix collision, a whole subtree:
  `{"type":"tree","tree":{"a":{…},"sub/b":{…}}}`, paths relative to the
  conflict's path. A `text` conflict also has `merged`, the blob of its
  file with conflict markers. A subtree is never a manifest entry itself,
  and a side is never a conflict. See [Conflicts](#conflicts).
* Special files (devices, sockets, FIFOs) and nested repositories that
  aren't submodules are **not recorded**. In a worktree created before
  gitlinks were recorded, submodules aren't either (see
  [Submodules](#submodules)).
* Paths are valid UTF-8 (so JSON keeps them exactly), relative and
  slash-separated, with no empty, `.` or `..`
  component and no component that is `.git` in any letter case, so writing
  one can never land outside a checkout or inside its repository.
  `worktree create` fails on a commit or folder that holds any other path.
* Recording the working copy never follows a symlink: a path under a
  symlinked folder is not recorded (the link itself is). A path the index
  holds as a gitlink is recorded as a gitlink whatever is on disk (the
  submodule's checked-out commit, else the index's), and nothing below
  it is.

### Edits

Every change to a worktree is a record in `edits.jsonl`.

```json
{"seq":12,"batch":"b_…","time":"2026-12-08T10:00:00Z","op":"write",
 "path":"src/main.go","before":{…entry…},"after":{…entry…},
 "thread":"thread_…","event":7,"author":{"kind":"agent","name":"claude-code"},
 "origin":"sync"}
```

* `op` is `write` (create or modify, mode and type changes included),
  `delete`, or `rename` (with `from`; the content may be unchanged).
* A sync records a rename when a deleted path and an added path in the same
  batch have the same content. Any other move is a delete plus a write, and
  blame starts over for the new path.
* `author.kind` is `human`, `agent` or `unknown` (see
  [Attribution](#attribution)). An agent's edit can name its model
  (`author.model`, omitted when unknown; see [Models](#models)).
* `guest: true` marks an edit a session recorded in a worktree its
  thread doesn't own (see [Guest checkouts](#guest-checkouts)): `thread`
  is the session's thread, not the owner, and `event` is always set.
  An edit no one can be credited with (sessions of two threads writing
  in the checkout at once) has no `thread`.
* `origin` says how the edit was captured: `import`, `sync`, `merge`,
  `revert`, `resolve`, `conflict` or `checkout`. A `checkout` edit is a
  change a move of `HEAD` brought (see [Checked-out
  commits](#checked-out-commits)): it names the commit `HEAD` moved to
  (`commit`), its author is `unknown`, and it has no thread and no event.
  A `merge` edit also names its source
  state (`src`: worktree and sequence), and a `revert` edit that writes a
  path names the state it restores (`src`, in its own worktree), for blame.
  A `revert` edit made by `thread undo` also lists the sequences of the
  guest edits it compensates (`undo`; see [Undoing guest
  edits](#undoing-guest-edits)).
* `event` is the turn the edit was made in: the event of the user message
  that opened `thread`'s turn (`turn.json`'s open turn). Only the syncs
  that capture a turn's work name it: a hook's sync, the capture of
  abandoned tool windows, and the sync before the turn's reply (`Stop`).
  The sync after a running subagent's tool names the turn of its
  current run instead (the turn that launched it, or that resumed it),
  even once that turn has ended (see
  [Subagents](#subagents)).
  Every other edit has `0`: a manual or `watch` sync (even while a turn
  is open, since a session that is gone may have left it open), the sync
  before a new prompt, a merge, a revert. Edits recorded before the field
  existed have none: blame derives it (see [Agent blame](#agent-blame)).

A worktree's state at sequence `n` is `start.json` with records `1..n`
applied. `start.json` is a full copy of the manifest the worktree started
from (an import, or the parent's state at a fork), so a worktree can be
replayed without its parent. Two other record kinds share the log and the
sequence:

* `merge`: the source worktree and source sequence that a merge integrated
  (`src`), with the base it used (`base`: `{"kind":"state","state":{…}}`,
  `{"kind":"commit","commit":"…"}` or `{"kind":"empty"}`), the thread,
  author and time. It closes the merge's batch. Merge-base selection uses
  these: see [Merging worktrees](#merging-worktrees).
* `commit`: a commit made in a checkout (`commit`, and the `checkout` that
  saw it), with `paths`: for each path the commit added or changed whose
  committed content the worktree has recorded, the sequence of the newest
  edit that wrote that content there. A commit a proved move of `HEAD`
  brought has `brought: true` and no `paths`. See [Commits](#commits).

These records carry `"kind":"merge"` or `"kind":"commit"`; an edit has no
`kind`. Sequences run 1, 2, 3… in log order. Replaying checks each edit's
`before` against the state it applies to, so a log that doesn't fit its
`start.json` is reported rather than replayed into a wrong state.

### Thread events

`events.jsonl` holds messages (`role`: `user`, `agent`, `system`), worktree
attach and detach, and reverts. A [note](#thread-notes) is a `system`
message with a `label`. Each message records the **heads** (latest
sequence) of the thread's worktrees at the moment it was recorded. That makes
revert exact: the files at any point in the conversation are known.

```json
{"batch":"b_…","seq":3,"time":"2026-12-08T10:00:00Z","kind":"message",
 "role":"user","author":"Ashley","text":"…","heads":{"wt_…":12}}
{"batch":"b_…","seq":4,"time":"…","kind":"attach","worktree":"wt_…","head":0}
{"batch":"b_…","seq":9,"time":"…","kind":"revert","op":"op_…","target":3,
 "heads":{"wt_…":12},"detached":["wt_…"],"left":["wt_…"]}
```

* A background subagent's final report is an `agent` message that also
  names the subagent (`subagent`) and the prompt event of its current
  run's turn (the one that launched or resumed it; `turn`, left out when
  that turn can't be told): see
  [Subagents](#subagents).
* A message that opens a turn (a prompt, a notification that opens one)
  keeps the agent's ID for that prompt (`prompt_id`, Claude Code's),
  when it gives one: a subagent's later hooks name it.
* A message an agent's integration recorded for a prompt says whether
  a turn opened on it (`opens_turn`). `true`: the person's prompt, a
  prompt the agent submitted itself that opens a turn (a background
  task's notification, a subagent's hand-back: a `system` message by
  the agent), and the prompt that hands a checkout over to a new
  thread. `false`: a notification that opens no turn. Every other
  event has no such field, a message appended by hand (`thread
  append`) included, which opens no turn for the hooks; nor have the
  events recorded before the field, which readers treat as before,
  one by one, wherever they are in a log (see [Turns and their
  edits](#turns-and-their-edits)): the field's absence, not an event's
  place, says an older version wrote it. No reader is strict about an
  event's fields, so an older version reads a log with the field and
  ignores it; one that writes a thread's events again (a pull that
  splits a diverged thread) drops it from the copies it writes, which
  then read as events from before the field.
* Each event is its own batch, except that a message whose syncs failed
  shares its batch with the `system` message that says so. Events are numbered 1, 2, 3… (`seq`) in log
  order; `EVENT` and `--messages A-B` use these numbers. A writer holds the
  thread's lock and numbers the next event from the log's last batch.
* `heads` maps each worktree the thread owned when the event was recorded
  to its latest sequence (`0` before its first edit). A message's heads are
  read holding those worktrees' locks, after any sync that comes first.
* `attach` and `detach` name the worktree and its head (`head`) at that
  moment. A [handover](#new-conversations) records both at the same
  head, the `detach` naming the thread that took the worktree (`to`), the
  `attach` the thread it came from (`from`). They are history only (see [Ownership](#ownership)):
  The new owner and a `pending_event` (thread, kind, head, time and
  batch ID of the event) are one write of `worktree.json`; then the event
  is appended with that batch ID, and `pending_event` cleared. The next
  attach or detach of the worktree, by any thread, finishes a pending
  event first (taking that thread's lock too), appending it unless the
  log has its batch, so each change is recorded exactly once, with the
  head and time it had.
* A worktree attached before threads were recorded can name a thread
  that has no `thread.json`. Detaching it with that ID clears the owner,
  with no event, so it can be attached to a real thread.
* `revert` names its operation (`op`), the event it went back to
  (`target`), the heads it left, and the worktrees it detached or left
  alone, and (`guests`) the worktrees where the thread has guest edits
  after the target that it neither restores nor detaches. The transcript after a revert is the one that stood right after
  `target`, followed by the revert: it hides the events in between, and
  undoes the hiding of any revert among them. They stay in the log.
* `author` is a person's name for a `user` message (default: Git's
  `user.name`) and an agent's name for an `agent` one.
* A `user` message that syncs first still gets recorded if a sync fails,
  with the heads as they are, followed in the same batch by a `system`
  message that names the failed syncs.

## Durability and locking

The logs are the source of truth. Everything else is a cache or a record of
work in progress, so any interrupted command can be retried.

### Batches

Records are written in **batches**: one sync, one merge, one revert, one
thread event. A batch is a run of lines with the same `batch` id, closed by a
`{"kind":"batch_end","batch":"b_…","count":N,"start":OFFSET}` line, where
`start` is the byte offset of the batch's first line. The batch is appended
with one write and fsynced.

* Readers apply only batches that have their `batch_end` line. Anything after
  the last complete batch is ignored.
* Before appending, a writer holding the log's lock truncates the file back to
  the end of the last complete batch, so a torn write never merges into the
  next record.
* So a crash can tear only the last append, and only from its `start`: the
  bytes before it were fsynced, and must end with a complete batch. Damage
  that a torn last append can't explain is reported as corruption, and
  nothing is truncated.
* `head.json` stores the sequence it reflects and the log offset of the end
  of its last batch. Reading the end of the log tells whether it is current;
  if not, or if it is missing, it is rebuilt from `start.json` and the log.

`events.jsonl` uses the same framing.

### Sync transactions

A sync changes two things that can't be updated together: the worktree's log
and the checkout's files and record. It uses a transaction recorded in the
checkout record:

1. **Plan.** Under the locks, scan the disk, classify every path, run every
   merge and write every blob. Nothing is published yet.
2. **Save the plan** as `pending` in the checkout record: the batch id, the
   new last-synced manifest (sequence and manifest), the numbered
   operations of the writeback (below), each with the path, the entry on
   disk before (`from`) and the entry expected after (`to`; `null` is
   absent), the folders the operations empty, and the rescue slots the
   sync consumes (see Rescued saves).
3. **Append the batch** to `edits.jsonl`. A sync with nothing to record
   still appends an empty batch (only its `batch_end`), so recovery always
   has a batch to look for. (`pair-tree watch` runs a sync only when the
   checkout or its worktree has changed, so an idle checkout adds nothing
   to the log.) `head.json` is then saved for the new head, so the next
   reader doesn't replay the log.
4. **Write back** each path by [displacement](#displacement).
5. **Make it durable**: fsync the written files and their folders.
6. **Finish**: save the new last-synced manifest, clear `pending`, and
   delete the batch's displacement slots. Slots left by a sync interrupted
   after its record was saved belong to a finished batch, and the next
   sync deletes them.

#### Displacement

Editors and agents don't take Pairtree's locks, so a file can change between
the scan and the writeback. Writeback therefore never overwrites or unlinks a
path. It moves it aside, and keeps anything it didn't expect to find.

The plan in `pending` lists the writeback as numbered **operations**, one per
file or symlink path: removals deepest first, then creations shallowest first.
Operation `n` displaces into its own slot, `.pairtree/displaced/<batch>/<n>`,
so two operations never collide, whatever their paths. Every step works
through folder file descriptors, each folder opened relative to its parent
without following a symbolic link (the `*at` system calls), and each
operation opens its folders afresh from the checkout's top, so a link
swapped in for a folder during the sync, even after an earlier operation
used that folder, is never written or moved through. On a file system that
ignores letter case, a name counts only if its folder has an entry spelled
exactly so, so `foo` is never taken for `Foo`. There the scan also looks
at a missing path's spelling on disk, so a rename that changes only case
(which Git may not list) is recorded as a rename; and a plan whose result
holds two paths spelled alike but for case, that creates a path where
another spelling is on disk and stays, or that finds `.pairtree`,
`displaced` or `rescued` spelled another way, is refused before anything
is published. Should an install still find another spelling in the way (at
the path or a folder above it; a link where a folder was doesn't count),
the path is left out of the last-synced manifest, so the next sync installs it
again rather than taking its absence for a deletion.
"Spelled alike but for case" means equal under Unicode's canonical
caseless match (full case folding between canonical decompositions),
after dropping default-ignorable code points (Unicode's
`Default_Ignorable_Code_Point`: zero-width spaces and joiners, variation
selectors, soft hyphens…), as ext4's casefold drops them, so names such a
file system may take for one are refused: `Σ` and `ς`, `ß` and `ss`, a
name's composed and decomposed forms, and `a` and `a` followed by a
zero-width space. A file system that tells the last apart may see a
refusal it didn't need; it never misses a collision.

1. **Displace**: rename the file or symlink at the path into the slot,
   which is new, with a plain `rename` (never a copy, or a link and
   unlink, which a save between the two could lose). A rename is atomic,
   so a save that lands before it is moved aside intact, and a save that
   lands after it lands on top of the new entry.
2. **Install**: create the new entry (fsynced) under a temporary name,
   `<n>.new` in the batch's slot folder, so no temporary file ever appears
   among the person's files, and move it into place with a rename that
   **fails if the path exists** (`renameat2` with `RENAME_NOREPLACE` on Linux, `renamex_np` with
   `RENAME_EXCL` on macOS, else `link` then unlink the temporary name).
   Missing parent folders are created with `mkdir`, which also fails if
   something is there. If the install fails because a save recreated the path
   after step 1, the saved file wins: it stays, the planned entry is not
   installed, and the next sync records the saved file as a local change. For
   a removal there is nothing to install.
3. **Check**: if the displaced entry is not `from`, someone saved during the
   sync. Their version is moved to its **rescue slot**, the folder
   `.pairtree/rescued/<batch>/<n>/` (`<n>-<k>` if a save to that operation
   was rescued before): first `meta.json` (the path, entry type and mode,
   batch, operation and time) is written and fsynced with its folder, then
   the entry is moved in as `data` and both folders are fsynced. It is
   never moved back over the path, because the path may now hold a
   different type.

   For a path that the last-synced manifest marks as part of a conflict's
   disk form, `from` is always the **recorded disk entry**, never what a
   scan saw. Edits to unresolved conflicts are not recorded (see
   [Conflicts](#conflicts)), so this is what keeps them: any unrecorded work
   on a conflicted path, saved before or during a sync or a revert, differs
   from the recorded disk entry and is rescued instead of discarded.

Folders are never displaced whole: a displacement that finds a folder at the
path leaves it. The folders the plan empties are listed in `pending` and
removed with `rmdir`, deepest first, after the removals and before the
creations; `rmdir` fails harmlessly on one that still holds files outside
the manifest (ignored files, oversized files). If the plan needs a folder
gone, to put a file or symlink at its path, and the folder holds anything
the plan doesn't remove, Pairtree doesn't remove it: it records a `type`
conflict for the path instead, whose ours is the folder's recorded
files. Likewise a file or symlink on disk where the plan needs
a folder is never removed to make room. And since the slots are kept in
`.pairtree/`, a sync that has anything to write back refuses, before it
publishes anything, if `.pairtree`, `.pairtree/displaced` or
`.pairtree/rescued` is something other than a folder; and a sync refuses
any plan that would put a file or symlink at `.pairtree` itself.

**Rescued saves.** Rescue slots are named by batch and operation and carry
their own `meta.json`, so finding and placing them needs no other record:
Pairtree looks in `.pairtree/rescued/`, and a slot without `data` is
incomplete and holds nothing yet. Before
clearing `pending`, the rescue folder is fsynced. Right after the batch
finishes, Pairtree runs another sync whose local changes include each rescued
entry, as a write to its path in the current context. Several saves to one
path are recorded oldest first, and if the path on disk has changed again
since, that is recorded after them, so nothing is written back over it. A
rescued folder or special file can't be recorded: it stays in its slot,
and every sync warns about it. That sync's own plan
lists the rescue slots it consumes, and they are deleted only when it
finishes. Finishing lists them, with the batch's displacement slots, as
`cleanup` in the checkout record, in the same save that clears `pending`:
a listed rescue slot is never read again, and the next sync deletes what is
listed, fsyncs the folders the deletions change (even when a retry finds
them already gone), and only then forgets the list. Nothing else in
`.pairtree/displaced/` or `.pairtree/rescued/` is ever deleted. So a save that raced a writeback ends up recorded and written back
like any other local change, and the [merge policy](#merge-policy) handles it
if the path's type changed.

**Recovery.** A sync that finds `pending` first checks the log for the
batch's `batch_end`.

* If the batch is missing, nothing was published and no file was written:
  drop `pending` and start over. (The slot folder is created only after
  the append.)
* If the batch is there, first make the log durable (fsync it and its
  folder): the interrupted sync may have died before it did, and recovery
  must not act on a batch a power loss could still take away. Then finish
  each operation in order:
  1. If its displacement slot holds an entry, run the **check** on it
     first, so a racing save is rescued whether or not the crash came before
     the install. A rescue slot that already holds an entry was rescued
     before the crash and is left for the follow-up sync.
  2. Then look at the path. If it holds `to`, the operation is done. If it is
     absent, or it holds `from` and the slot is empty and holds no rescued
     save from this operation (a rescued save shows the displacement ran, so
     `from` there now is the person's), the operation hasn't finished: displace (if needed) and install, with the same no-replace
     rename. Anything else is the person's change: leave it, and it becomes
     a local change.

  The folders the plan empties are removed between the removals and the
  creations, as in a sync. Then finish steps 5 and 6, fsyncing every
  folder the plan touches, its slot folders and their ancestors, since
  the interrupted sync may have changed them without fsyncing and recovery
  may find nothing left to do there. Then sync the rescued saves. Recovery drops the stat cache, so the next scan reads
  every file.

### Locks

Locks are `flock` locks on files in `locks/`. One global order prevents
deadlocks: the blob guard, then all checkout locks, then all worktree locks,
then all thread locks, then project locks, and within each class, ascending
by id (folder locks come right after the guard, below). A command that needs several locks
computes the set, takes them in that order, then **re-reads** the state it
depends on (owners, checkouts, `turn.json`). If the set it needs has
changed, it releases everything and starts over.

A **folder lock**, keyed by the SHA-256 of a folder's path (absolute,
symlinks resolved), comes before every other class but the blob guard
(below). Adopting a folder
takes one: the Claude Code integration's adopt (see [Adopting a
folder](#adopting-a-folder)) holds it while it takes a create's set and
then a mount's, one after the other, which keeps the order since nothing
takes a folder lock while it holds another lock; `worktree mount
--existing-checkout` takes it in its own set.

A hook of a session with [guest checkouts](#guest-checkouts) adds to its
thread's set the lock of each guest checkout its event targets or its
windows list, that checkout's worktree and its owner thread.

`pair-tree session release` plans its locks from the session record and
re-reads the record under them: if it names a thread whose lock isn't held
(a SessionStart bound it in between, for the first time or to another
thread), the release plans again, so a lease is never cleared without its
thread's lock.

The **blob guard** (`locks/gc/gc.lock`) comes before every other lock.
Every lock set takes it shared, as its first lock, and so does every
command that reads or writes blobs outside a lock set; only `pair-tree gc`
takes it exclusive, holding nothing else (see [Garbage
collection](#garbage-collection)). Within one process and store the shared
hold is counted, so a set taken while the process already holds the guard
(an adopt's create and mount sets under its folder lock) doesn't lock the
file again, and can't queue behind a waiting gc while holding it.
Releasing part of a set (`Retain`) drops the guard unless it is kept, so a
mount's prepare command doesn't hold it.

`pair-tree remote pull` takes the guard exclusive too, to apply what it
pulled, and `remote push` for a moment, to read a consistent snapshot (see
[Remotes](#remotes)); unlike gc, pull then takes lock sets while it holds
it, which is safe since no other process can hold any. While an
interrupted pull's journal exists, taking the guard fails, except in the
pull that finishes it. A remote's own lock (`locks/remote/<name>.lock`) is
taken before the guard, by remote commands only. `locks/llm.lock` is
taken alone, around one update of `llm.json`.

## Sync

A checkout remembers the manifest it last agreed on with its worktree. A sync
holds the checkout's lock, its worktree's lock and the owner thread's lock.
While the owner thread has tool windows open, `sync` and `watch` take the
locks of every checkout of the thread's worktrees too, because closing
abandoned windows syncs all of them (see [Attribution](#attribution)).

1. **Scan.** The paths to look at are the union of
   `git ls-files -co --exclude-standard`, the worktree's `included` paths
   (a folder includes everything below it), every path in the last-synced
   manifest and in the worktree head, and the paths of rescued saves. The
   last-synced paths mean a path
   already recorded stays recorded when a new `.gitignore` rule matches it,
   just as Git keeps tracking a tracked file. It is deleted only when it is
   gone from disk. The head's paths mean an ignored file where the
   worktree has a change is seen, not overwritten. Paths are read with
   `lstat`, never following symlinks. A submodule's own path is read as a
   gitlink (see [Submodules](#submodules)), in a worktree that records
   them. What is below a submodule, and nested repositories,
   are skipped from every source (an included folder, the last-synced and
   head manifests, rescued saves, and files Git lists because the outer
   repository tracks them): Pairtree looks for a `.git` in each folder
   above a path, since Git doesn't list a repository inside an ignored
   folder. A sync refuses to write a change below one;
   `.git` and Pairtree's generated folders (`.pairtree/worktrees/`,
   `staging/`, `displaced/`, `rescued/` and `conflicts/`) are skipped,
   and so is a top-level `.jj` (jj's metadata; see [jj
   checkouts](#jj-checkouts));
   everything else in `.pairtree/` (`prepare`, `linked`, `settings.json`)
   is a project file, recorded like any other. A commit's or working
   copy's files in the generated folders or `.jj` are likewise never
   recorded or written.
2. **Hash only what may have changed.** Size, mtime, ctime, inode, device
   and permissions from `lstat` short-circuit rehashing, except for files
   whose mtime or ctime is not older than the previous sync's start, less
   two seconds for file systems with coarse or lagging clocks, which are
   always rehashed (the racy-Git rule). This **stat cache** is kept in the
   checkout record, saved when a sync finishes. Untracked files (not in the
   index, the last-synced manifest or the head) over 10 MiB are skipped
   with a warning unless `included`.
3. **Classify.** Local changes are disk ≠ last synced. Remote changes are
   worktree head ≠ last synced. Paths changed on both sides go through the
   [merge policy](#merge-policy); the same change on both sides needs
   nothing. A local change merged with a remote one is recorded as one
   edit from the head's entry to the result (`origin: sync`), or to the
   conflict entry (`origin: conflict`). Local changes are compared with
   what the last sync left on disk, a conflict's disk entries included;
   changes at or below a conflicted path are classified as described in
   [Conflicts](#conflicts).
4. **Commit** the result with a [sync transaction](#sync-transactions).

`pair-tree add PATH` adds paths to the worktree's `included` list: an
untracked file over the size limit, or, with `--force`, a path Git
ignores. That list is copied to forks and merged as a union.

`pair-tree watch` polls: it looks at the checkout (as `status` does, with
the stat cache) and syncs once what it sees needing a sync has stayed the
same for one polling interval, so a burst of saves becomes one batch.
`HEAD` moving needs a sync too (`status` compares it with the checkout's
`commit`, see [Commits](#commits)), so committing what was already synced
is recorded without waiting for a file change; such a sync appends only
the commit records. A move of `HEAD` onto others' commits is recorded as
[checked-out commits](#checked-out-commits).

### Checked-out commits

When `HEAD` moves onto commits made elsewhere (`git pull`, `git switch
topic`, `git reset --hard origin/main`, `jj new main` after another
workspace's change landed), the files the move changes are not the
person's work. A sync that can prove a path's change came from such a
move records it as a **checkout edit**: `origin: "checkout"`, `commit`:
the commit `HEAD` moved to, `author: {"kind": "unknown"}`, no thread, no
event (`0`), never a guest's. Blame follows its lines through that commit
(see [Agent blame](#agent-blame)). Whenever the proof is missing, the
sync records the change as it always has: an ordinary sync edit.

**The move.** A sync that isn't a revert's reads `HEAD` once, before its
first transaction (H; `recordCommits` uses the same H afterwards, so a
commit made during the sync is the next one's). O is the checkout
record's `commit`, the commit `HEAD` was at when a sync last looked. There
is a move when O is set, the repository has it, and H differs. The moved
paths are those `git diff-tree -r O H` changes, gitlinks left out. The
sync reads `HEAD` again after its first scan; if it moved meanwhile, that
sync records no checkout edit.

**The proof** says which commits of the move were made elsewhere
(*brought*) and which are the person's own (*local*), and which moved
paths a local commit touched. Every moved path a local commit touched is
ordinary, and so is every path of a move that isn't proved:

* **Git** (no top-level `.jj`): `HEAD`'s reflog in the checkout (`git
  rev-parse --git-path logs/HEAD`). When a sync saves `commit`, the
  checkout record also keeps `head_log`, a hash of the reflog's newest
  entry then, if that entry's new value is the saved commit. The proof
  walks the entries newest first, from the one that reached H back to
  that entry (at most 100; each entry's old value the next older entry's
  new one), so it covers every move of `HEAD` since the last look, even
  one that left O and came back. Every entry in that interval must be a
  local commit (`commit: …`, `commit (amend): …`, `commit (merge): …`,
  `commit (initial): …`) or a move that writes the files it changes
  (`checkout: moving from …`, and a fast-forward: `pull[ ARGS]:
  Fast-forward` or `merge REV: Fast-forward`, the action itself, not a
  commit subject that ends that way). Anything else (a reset,
  which may leave the files as they were, a cherry-pick, a rebase, a
  merge made here, `export from jj`), a gap, no `head_log`, or the entry
  not found means the move isn't proved. That interval says what
  happened since the last look, but a commit the move reaches may have
  been made here earlier, on a branch no sync saw. So the commits of
  `git rev-list H --not O` (at most 1000) are also looked up in the
  whole reflog read (its last MiB): any that is the new value of an
  entry other than a checkout or a fast-forward (a commit, a cherry-pick,
  a rebase, a merge made here, …) was made here and is local. What was
  read must be one chain (each entry's old value the next older entry's
  new one) whose oldest entry created `HEAD` or is older than every
  commit of the range (committer time), else a local one may be out of
  reach and the move isn't proved. A gap anywhere in it (`git gc`
  expires old unreachable entries without rewriting the rest) leaves the
  move unproved too, however old: a reflog entry's time is whatever
  `GIT_COMMITTER_DATE` said, so no time bounds what a gap hides. Such a
  checkout's moves fall back to ordinary sync edits until the gap is
  past the last MiB read. Expiring entries can drop a local
  commit's entry without breaking the chain. `git gc` expires none newer
  than its cutoff (the latest of `gc.reflogExpire` and
  `gc.reflogExpireUnreachable`, by default 90 and 30 days ago, and
  their `gc.<pattern>.` forms whose pattern may match `HEAD`, judged by its
  literal start), so the
  `head_log` entry and every commit of the range (committer time) must
  be newer than that, else the move isn't proved: a pull of work older
  than a month falls back. An expiry run by hand with its own cutoff is
  beyond what the reflog can show; as a guard against it, a commit of
  the range whose committer email is the one Git gives a commit made
  here now (`git var GIT_COMMITTER_IDENT`) and whose committer time
  isn't after the `head_log` entry's is local too (the person's commits
  made elsewhere and pulled fall back with it). The local
  commits are those, and the new values of the interval's commit
  entries, even ones pushed before the sync; every other commit of the
  range was brought. A path is touched by a local commit when its change
  from its first parent, or `diff-tree` of an interval commit entry's
  old and new values, changes it (an amend's entry shows only what the
  amend changed; its first-parent change shows the rest).
* **jj** (a top-level `.jj` folder; jj's exports to Git don't say what
  moved `HEAD`): jj's evolution log names the operation that created
  each commit, and the workspace it ran in. For the commits of `git
  rev-list H --not O` (at most 200), `jj evolog --ignore-working-copy`
  over that range gives each commit's creating operation. A commit
  created by an operation of another workspace, or by `jj git fetch`, is
  brought; one created by any other operation of this checkout's
  workspace (`jj commit`, `jj new` after describing, a rebase, …) is
  local, whenever it was made and wherever it was pushed since. A commit
  jj imported from Git (made by a `git` command, so the person's for all
  jj knows), one whose operation the log doesn't give, more than 200
  commits, or no jj (or one whose evolog can't name operations) means the
  move isn't proved.
  A path is touched by a local commit when the local commit's change
  from its first parent changes it.

So a `git pull` that fast-forwards, `git switch` to a branch, and `jj new
main` onto work committed in another workspace or fetched are proved; a
person's own commits stay theirs; and a reset, a cherry-pick, a rebase,
a pull that merges, and a commit jj can't place fall back.

**Recording.** A moved path P that no local commit touched gets a checkout
edit only when the sync would otherwise record a purely local change
there from the last-synced entry, with no rescued save, no remote change
(the head's entry is the last-synced one), no conflict, and no awaited
submodule, and when that last-synced entry (what the last sync left on
disk) is O's entry at P (type, mode and bytes), so nothing the move
replaced was the worktree's own work. Then:

* if the disk has H's entry at P (or nothing, where H has none), one
  checkout edit from the last-synced entry to it;
* otherwise one ordinary sync edit, as before: when the disk differs
  from H's entry, nothing tells the lines the move wrote from changes the
  person made before it (Git leaves a file alone when the index already
  has the destination's version), so none of it is the commit's.

Renames pair only edits of the same origin. A file the person made
byte for byte H's before the move (which Git then leaves as it is) can't
be told from one the move wrote: by design it is credited through the
commit, which holds those bytes, as `git blame` would credit it.

**Commit records.** A proved move's brought commits are recorded first,
before the sync's transactions, as one batch of `commit` records with
`brought: true` and no paths (see [Commits](#commits)); the local ones
are recorded after the transactions, as every commit is. So the
classification is durable before any checkout edit that relies on it: a
sync interrupted after its checkout edits, then retried after `HEAD`
moved again in a way that can't be proved, finds the brought records and
doesn't record those commits again. Brought records are skipped by their
exact commit ids, never used to exclude ancestors from the walk, so a
local commit below a brought one is still recorded, with its matches,
after the transactions or by the retry. Otherwise the move is found again
from O and H by any sync until `recordCommits` saves H as the checkout's
`commit`, and a retry finds the paths already recorded no longer
changed. With no proof, no commit is marked brought. Logs
written before checkout edits existed are read as written: whether an old
sync's change came from a move can't be told afterwards (`commit alias`
can still correct `--revision` for such commits).

### Attribution

A snapshot can't see who wrote a byte, so attribution comes from the context
of the sync. This is **best effort**, and the rules are explicit.

An agent only changes files while one of its tools runs. Integrations mark
each running tool with a **tool window**, keyed by the tool call's id and
stored in `turn.json` with the session, the agent and the time it opened.
Agents run tools in parallel, and subagents run their own, so a thread can
have several windows open at once.

* Just before a tool runs, the integration opens its window. If no other
  window is open, it first syncs as the person.
* When a tool finishes, whether it succeeded or failed, the integration
  syncs as the agent and closes that tool's window only. A tool that never
  ran because a permission check denied it is closed without a sync, when
  the agent says so (Claude Code's `PermissionDenied`, sent for its auto
  mode's denials only).
* A sync while any window is open attributes changes to the agent. A person
  who saves a file in the checkout while a tool runs is recorded as the
  agent.
* Any other sync attributes changes to the person (`--author`, else Git
  `user.name`), or to an agent named by `--agent`. This includes edits the
  person makes while the agent is thinking between tools.
* `pair-tree watch` and `pair-tree sync` don't capture while a window is
  open. `watch` waits for every window to close, so it can't take an
  agent's write away from the agent.

A window can be left open: the tool was cancelled, or denied by a permission
rule or prompt (Claude Code runs no hook after either), or the agent's process
died. A window is **abandoned** when:

* the turn ends: the session's `Stop` or next `UserPromptSubmit` finds it
  still open, unless it is a running subagent's (see [Subagents](#subagents)),
* its session's lease is stale (see [Session leases](#session-leases)), or
* it has been open longer than the longest a tool can run (10 minutes for
  Claude Code, configurable as `tool_window_limit` in the project's
  `.pairtree/settings.json`, and recorded in each window when it opens).

A window whose session no longer holds a live lease on the thread (released,
revoked, or bound elsewhere), or holds a newer lease than the one the window
opened under, counts as one whose lease is stale.

The capture that closes abandoned windows first records its plan in
`turn.json` (`closing`), then syncs every checkout of the thread's
worktrees, recording the changes it finds as `unknown` if no window remains
open (else as the agent of one that does), credited to the open turn,
or, while an agent window it closes or leaves open belongs to another
turn (a background window's turn is the one it opened in, a running
subagent's its current run's turn, the one that launched or resumed
it), to the turn they all share, else to none,
as a hook's sync credits it then; it adds a `system` event naming
the windows, why they were abandoned and how many changes it found
(counted from the heads in its plan), closes them, and releases the stale
leases it found. A capture interrupted at any point is finished by the
next one, with the same author and event, appended once (once the event
is recorded, it doesn't sync again, so later edits aren't pulled into
it); that one then closes any other window abandoned meanwhile. While the
thread has an unfinished revert or delete, a capture closes nothing, and
a sync that finds an abandoned window fails. Hooks run it
first, and `sync` and `watch` run it when they find windows open, then
refuse if any window stays open, deciding on the same look at the windows.
A `watch` that sees a window open waits, syncing only to close windows
abandoned meanwhile. While a window is open or a capture unfinished, the
thread's worktrees can't be detached or attached elsewhere.

A **turn** (prompt to reply) is also tracked in `turn.json`, for the
transcript, for revert, and for the `event` its edits name (see
[Edits](#edits)); it doesn't change who an edit is attributed to.

#### Subagents

An agent's turn can launch subagents, which run their own tools. A
background subagent keeps working after the turn that launched it has
ended, so its tools' syncs see no open turn. Pairtree records each
subagent a turn launched in `turn.json` (`subagents`, keyed by the
subagent's id: the session, the agent, the subagent's type, `prompt_id`,
the prompt event `event` of the turn that launched it (or, for a
resumed run, resumed it: see below), `background`,
the lease id it was recorded under, its start time, `stopped`, when it
last stopped, `seen`, when a tool of its last started or ended, the batch id and SHA-256 of its latest report,
`top_level` when the session's main agent launched it, and `legacy`
with `legacy_checked`, below):

* It is recorded when it starts, credited to the session's open turn if
  the agent says the subagent was launched from that turn's prompt, else
  to the turn of a running subagent launched from the same prompt (a
  subagent launched by a subagent, after the turn ended). An agent that
  doesn't say which prompt launched it has it recorded when the tool
  that launched it returns, saying it runs in the background: credited
  to the open turn if the main agent launched it, else to the turn of
  the subagent that did. That return also marks it `background`.
* The sync after one of its tools credits its edits (`event`) to that
  turn (its current run's: a resumed run's is the turn that resumed
  it, below), whatever turn is open then. Like any sync, it takes everything
  that changed since the last one, so a tool of the main agent running
  at the same time can have its writes credited to the subagent's turn
  (and the reverse), as parallel tools share their attribution.
* The tool windows of a running background subagent, or of a running
  subagent launched from the prompt of one (a background subagent's own
  subagent), aren't abandoned when a turn of its session ends, since it
  keeps running; the other rules (the window's limit, the window's lease)
  still apply. A foreground subagent of the ending turn ends with it: its
  windows are abandoned and it is forgotten. A prompt or a reply while one is open
  can't sync as the person: as any sync while a window is open, it syncs
  as the agent, crediting the turn of the subagents' current runs
  whose windows are open if they share one (else the open turn), and the
  message's heads include what it found.
* When it stops, a `background` subagent's final report is recorded as
  an `agent` message with `subagent` (its id) and `turn` (the prompt
  event of its current run's turn: the one that launched it, or that
  resumed it). A stop is only an attempt
  (another hook can make it go on), so it stays recorded, `stopped`, for
  a while (below):
  its later tools are still credited to its turn, and a later stop
  records its new report (the same report again records nothing); a
  tool of it, or its start, marks it running again. The report's batch
  id is saved first, so a retry appends it once. A foreground one's
  report is the launching tool's result, which the turn's reply covers:
  it records no report, and is forgotten when that result arrives, or at
  its session's next prompt or reply.
* A stop seen before the launching tool's result (which says whether it
  runs in the background) keeps the report in the record; the result then
  records it, giving the subagent its turn if its start wasn't recorded.
  While a tool that launches subagents is open (a background subagent's),
  no foreground record of its session is forgotten, so such a report
  waits across the session's prompts and replies.
* An agent can end a subagent without a stop hook (Claude Code 2.1.341
  didn't send `SubagentStop`, or `SubagentStart`, for a background
  subagent that ends by handing its report back; 2.1.351 sends both): a `notification` with
  `stopped` that names it (Claude Code's task notifications and
  hand-backs) marks it stopped too, after its message is recorded. So
  does a `turn.end` whose `running_subagents` lists the session's
  background subagents still running (Claude Code's `Stop` input lists
  its background tasks) and leaves it out, when it is a running
  `background` subagent of the session, under its lease, that the
  session's main agent launched (`top_level`: its launching tool's end
  named no subagent, or such a list named it) and has no window
  open. A `turn.end` without the field concludes nothing. A subagent
  wrongly marked stopped runs again at its next tool.
* A running subagent with no sign of life for two hours
  (`SubagentIdleLimit`: its start, a tool of its starting or ending,
  `seen`, a window of its still open, or any of these for a subagent
  launched from the same prompt, which it may be waiting for) is
  treated as stopped at its thread's next prompt or turn's end, with a
  `system` message naming it, its turn and when it was last seen; a
  start or a tool of it later makes it run again. A thread keeps the
  latest 64 stops (`MaxStoppedSubagents`; one holding a report waiting
  for its launching tool's result is always kept, and so is a stop
  younger than ten minutes, `StopGrace`, whose stop hook, with its
  report, may still be on its way), so a subagent the
  agent resumes long after it stopped is still known (see below for
  the turn its new run is credited to), and `turn.json` stays bounded in a session that
  lasts for days. One forgotten past those is recorded again when a
  tool of it names the prompt that launched it (`turn`) and a message
  of the thread records that prompt's ID (a message that opens a turn
  keeps the agent's ID for its prompt, `prompt_id`): as a background
  subagent of that message's turn, and `top_level` if it was when it
  was forgotten: `turn.json` keeps the latest 64 forgotten subagents
  that were (`forgot_top_level`: each one's id, session and agent),
  since a recovered subagent's hooks don't say whose it is, and a guess
  would let the main agent's task list stop a nested one (a record its
  start or stop makes again before any launch explains it takes the
  classification, and gives it back to the list when the next prompt
  drops it, unless a resumed run's start or a tool's recovery resolved
  its turn first: see the resumed subagents below). One that
  dropped out of that list becomes `top_level` again once a `turn.end`'s
  list names it. A subagent whose launching message records no
  `prompt_id` (recorded before messages kept it) couldn't be found again
  so: it isn't forgotten (such subagents are finitely many). Whether a
  subagent is one is looked up in the thread's events once, when there
  are more stops than are kept, and saved on its record (`legacy`, and
  `legacy_checked`, the launching event looked up), so later prompts
  and turns' ends don't read the events again. An agent
  whose subagents have turns of their own (Codex) names no launching
  prompt, so its forgotten subagents aren't recovered. A stop that isn't its stop hook's
  (a notification, the idle limit) forgets the report an earlier stop
  recorded, which belongs to an earlier run. `pair-tree status` lists the running subagents and
  those stopped in the last hour, and counts the others.
* It counts only while its session holds, live, the lease it was recorded
  under: a session that ended, was released, revoked by a revert, or
  resumed in another process has no subagents running (they ran in its
  process), and those are forgotten at the session's next prompt or
  reply, its end, or the revert. `pair-tree status` lists only those
  whose session's lease is live. A revoked session's hooks record nothing,
  so its subagents' tools aren't recorded either, as for the session's
  own.

A background subagent resumed after it stopped (the agent sends it a
new message) starts a new run, and the run is credited to the turn that
resumed it: that turn's prompt asked for the work, so `blame --why`
shows it above the lines the run writes. Claude Code 2.1.351 sends a
resumed run a `subagent.start` of its own, and every hook of the run
names the prompt of the turn that resumed it, not the launching one
(`testdata/handback-resumed.jsonl`):

* **Re-keying.** A `subagent.start` for a subagent still recorded (this
  session's, under its lease) whose `turn` names a different prompt
  moves the record to that prompt: its `prompt_id` and its event
  change together, to the event of that prompt (the open turn's, when
  it is this session's and has that prompt, else the thread's message
  that records that prompt's ID), and it is no longer `no_turn` nor
  `legacy` (`legacy_checked` cleared). It keeps `background`,
  `top_level` and its type. Edits and reports already recorded keep
  their events; the start clears the earlier run's report, as any new
  run's does, so the new run's report is the resuming turn's.
* **Only at a start.** A prompt that resolves to no event of the thread
  (not recorded, or no `turn`) keeps the earlier attribution. A tool
  of a stopped subagent wakes it without re-keying, and so does a stop:
  a stop or a tool may name a newer prompt than its run's (2.1.351's
  `SubagentStop` after a hand-back names the turn the hand-back
  opened), and a stop that was blocked continues the same run. So an
  agent that sends no start for a resumed run (Claude Code 2.1.341)
  keeps crediting the launching turn. Agents whose subagents have turns
  of their own (Codex) name no launching prompt and are not re-keyed.
* **Forgotten, then resumed.** The same prompt resolution records a
  forgotten subagent again: its `subagent.start` with no record
  resolves the prompt it names, whether that turn is open or has
  closed. A start that finds a provisional record (a stop made it
  before any launch explained it, its event 0: 2.1.351 sends the
  earlier run's `SubagentStop`, naming the resuming prompt, before
  the resumed run's start) resolves the prompt the start names the
  same way and takes that event (its `prompt_id` with it), keeping the
  classification the record took. A record that takes a
  `forgot_top_level` entry is `top_level` again (only the main agent's
  background subagents enter that list), and `background` too once its
  event is resolved, by a start or a tool's recovery. A provisional
  record a stop made stays not `background`, so if no resume follows,
  the next prompt drops it and gives it back to the list, as above. A
  tool's recovery (above) resolves an open turn's prompt only for an ID
  so identified: in `forgot_top_level` of this session, or a `top_level`
  provisional record of this session and lease. Any other ID (a
  provisional record not `top_level` included: a foreground subagent
  whose start was missed) keeps today's rule (a closed turn's prompt
  only), so a foreground subagent of the open turn never becomes
  `background` that way. The tool that resumed it reports it as
  resumed (`launched` with `resumed`: Claude Code's `SendMessage` result
  names it, `resumedAgentId`), so its record is `background`; it is
  `top_level` only if its record or `forgot_top_level` says so, never
  because of who resumed it, and a report its provisional record holds,
  the earlier run's, is dropped. So a resumed run that sends a start is credited to the same turn
  whether or not its record was forgotten. One that sends none (2.1.341)
  can still differ: a retained record keeps the launching turn, while
  a forgotten one is recovered into the closed turn its tool names.

A foreground one resumed is recorded afresh by its start.

### Guest checkouts

A session records the checkouts of the worktrees its thread owns. An
agent often edits another repository in the same sitting (a change to
the person's dotfiles beside a change to the project). Attaching that
worktree to the session's thread would make the thread its owner, and an
agent started in that repository would then bind to the same thread and
not be recorded. Instead, a session records what it writes in another
checkout (another thread's, or a detached worktree's) as a **guest**:
the edits go in that worktree's log, credited to the session's thread,
turn, agent and model, and the worktree keeps its owner. A session
started in that checkout still binds to the owner thread.

**Targets.** The checkouts a tool may write in as a guest are decided
from its own event, never by scanning every checkout on the machine or
by reading a shell command:

* A **scoped** tool (`scoped: true`) writes only to its `paths`: Claude
  Code's `Write`, `Edit`, `MultiEdit` and `NotebookEdit`, Codex's
  `apply_patch` (the files its patch names), pi's `write` and `edit`,
  Antigravity's file-writing tools. Its targets are the checkouts its
  paths are in: each path resolves to the checkout at or above its
  nearest existing folder. A read-only tool is scoped with no paths, so
  it targets nothing.
* Any other tool (a shell, an MCP tool) may write anywhere: its targets
  are the checkout of the event's `cwd` and the checkouts the session
  has **joined**.
* `pair-tree session join [DIR] [--adopt] [--session ID]` joins the
  checkout around `DIR` (default: the current folder), so the session's
  shell commands are recorded there, from its next tool call; `session
  leave [DIR]` leaves it. The session is `--session`, else the one whose
  live lease names an ancestor of the command's process (the agent
  running it through its own shell); if several live sessions share
  that process (an agent's daemon), it refuses and asks for `--session`.
  It holds the session's thread lock, and works while the session's
  tools run. A join is kept in the session record (`guests`: checkout,
  worktree, lease) and lasts as long as that lease. A folder that isn't
  a checkout exits 3 unless `--adopt` adopts it first (as `pair-tree
  adopt` does: a detached worktree).
* A checkout of a worktree the session's thread owns is never a guest:
  its edits are recorded as usual. A path in no checkout is ignored,
  except in a Git repository whose `.pairtree/settings.json` has
  `"adopt": true`, where a recording session's `tool.start` adopts it
  first, as a detached worktree (holding its folder lock before any
  other lock), so the tool's edit is the worktree's first. Elsewhere in
  a Git repository it warns once per session and repository, naming
  `pair-tree adopt` and `pair-tree session join --adopt`.
* `tool.end` carries `paths`, `scoped` and the tool's `cwd` too. Its
  targets are the ones its `tool.start` recorded (its window's
  `guests`, below), or, when no window of it is open, its suspect's
  (below), else, unless the call already settled (below), the ones its
  own `paths` and `cwd` resolve to (not the joined checkouts, which may
  have changed since): a checkout joined during the call is a target
  from the next call.

**Revert guard.** Whatever the session (bound, unbound, revoked or
none), `tool.start` denies the tool while a checkout it may write in is
held by a revert (its worktree reserved, or its owner being reverted):
the checkout of `cwd`, as before, every checkout its `paths` resolve to,
and for a tool that isn't scoped, the checkouts its session joined.

**Guest windows.** For each target, the session's `tool.start` records
a **guest window** in the target worktree's `guests.json`
(`worktrees/<id>/guests.json`, written only under that worktree's lock,
removed when empty), keyed `checkout/agent/session/call`: the checkout,
the guest thread, the session, the lease it opened under with that
lease's process (PID and start time), the actor (`agent` or `human`),
the agent, the model, the turn its work is credited to, and when it
opened. The session's own window (in its thread's `turn.json`) lists the
targets (`guests`: worktree and checkout), and is written first, so
every guest window has one. A guest window follows that window: it is
**abandoned** when that window is gone without having closed it, or is
abandoned (its lease, its limit), and counts as interrupted while that
window is interrupted.

* Wherever the session's own window closes cleanly (its `tool.end`, or a
  `turn.end` that settles a background window), the hook first syncs each
  of its targets and removes its guest windows, in the same lock set;
  then it closes its own window. With `running`, the guest windows stay
  open with the background window; where its window can't stay open (a
  subagent's, an interrupted one), each becomes a suspect instead.
  `skipped` removes them without a sync.
* Where the session's own hooks capture its window as abandoned (they
  hold its targets' locks), they remove its guest windows in the same
  lock set, with the reason the window was abandoned for (below), and
  sync each target. Guest windows anyone else finds abandoned (their
  session's window is gone) are removed by the sync that finds them.
* A `human` guest window (a shell command the person ran through the
  agent) is a window like any other for `sync` and `watch`, which wait
  for it, but never a writer: its `tool.end` syncs as a human tool's
  does.

**Locks.** A hook of the guest session takes, in the one set it takes
with its thread's (`ThreadLocks`), the lock of each checkout its event
targets or its windows or suspects list, that checkout's worktree lock
and its owner thread's lock (not the owner's other worktrees or
checkouts): one set, in the global order. Anything else that syncs the
checkout holds the checkout's and the worktree's locks, so it reads and
changes `guests.json` with no other lock, and judges a guest window
from the guest thread's `turn.json`, read without its lock (it is
replaced whole). Attach and detach don't hold a worktree's checkout
locks: they refuse while its `guests.json` has a guest window, abandoned
or not, and ask for a sync first. A stale lease of the guest session is
released by the guest's own hooks, not by the owner's.

**Writers and suspects.** The **writers** in a checkout are the sessions
with an agent window open there that isn't abandoned: the owner thread's
(a window of the owner covers every checkout of its worktrees) and the
guest windows on that checkout. A **suspect** is a tool that may still
be writing although no window of it is open:

* An agent window captured as abandoned while the process of the lease
  it opened under still runs, unless the agent said its tools had
  stopped (a `turn.end` without `running`, or a `turn.aborted` with
  `stopped`; not a next prompt closing a turn that never ended): abandoned at
  its limit, its session revoked, released or holding another lease, or
  a guest window found with its session's window gone (the reason can't
  be told). A window records its lease's process when it opens (older
  windows: the session's lease when captured), and the suspect keeps it.
  The owner's suspects are kept in its `turn.json` (`suspects`) and
  cover its checkouts; a guest window's in `guests.json`, for its
  checkout. The guest session's own suspect (in its `turn.json`) also
  lists the window's targets, so its late `tool.end` finds them.
* An owner window that is abandoned but not yet captured, or a capture
  of the owner's that hasn't finished (`closing`): a guest's hook can't
  capture them (it doesn't hold the owner's other checkouts), so they
  count as the owner's suspects until the owner's next capture.

A suspect lasts until there is evidence its tool stopped: its late
`tool.end` (`completed` or `failed`, without `running`; it syncs its
targets as `unknown` and removes it), or the recorded process gone (for
a lease without a process, its fallback time, 12 hours after the window
opened). Releasing or replacing the session's lease, a limit, a turn's
end, another tool's clean end, or a `tool.end` with `running` or
`unknown` shows nothing about it. What it wrote before it stopped may
not be synced yet: a guest suspect is retired by replacing it with the
checkout's `dirty` mark (one write of `guests.json`), and an owner's
suspect whose process is gone is dropped only after a sync of every
checkout of the owner's worktrees succeeds (the owner's hooks sync them
all).

**Attribution.** Every sync of a checkout first removes the abandoned
guest windows on it (hooks' syncs included). Every window that opens
syncs the checkouts it covers first, and every window that closes syncs
them, so what a sync finds was written while one set of writers was
writing. A sync of a checkout where a guest window, guest suspect or
`dirty` mark is in play, or by a guest, credits what it finds:

* to `unknown`, with no thread and no turn, when more than one session
  writes, or one of their windows is interrupted, or the checkout is
  **dirty** (below), or a suspect may be writing that isn't the credited
  writer's own (the same session, under a lease its windows were opened
  under: a session that took over the thread, or the same session in a
  new process, is another writer), or, crediting the person, a guest's
  suspect (whichever session syncs, the guest's own included), or, for
  a guest's sync, any suspect;
* else to the one writer: its agent and model, its thread (a guest's
  edits also carry `guest: true`) and its turn, as that thread's own
  syncs credit it;
* else (no writer) to the person, naming the owner thread and event 0,
  as any sync with no window open.

A sync that was already `unknown` (a capture of abandoned windows) stays
`unknown`. A window that opens while another session writes in the
checkout first syncs it crediting that session. A checkout is **dirty**
(`dirty` in `guests.json`) when what is on disk there can't be credited
to the next writer: removing an abandoned guest window marks it, in the
same write of `guests.json`, and so does any sync with guests in play
that fails (a guest's start or end included), since what it didn't
record is still there. The next sync that succeeds records as `unknown`
and clears it. Without a guest window, guest suspect or dirty mark in
play, a checkout's syncs attribute as they always have, so a thread
with no guests sees no change. So a guest's agent is never credited with
the owner's agent's writes, or the reverse, as long as both tools'
starts recorded their windows: what both may have written is no one's.

**Failed starts.** Hooks fail open: a `tool.start` that can't take its
locks or save its records lets the tool run anyway. Its own window is
written before its guest windows, so a `tool.end` whose target has no
guest window of it under the session's current lease (a partial start,
or none: a lock timeout) may have written there unseen: it syncs that
target as `unknown`, crediting nothing there. A call whose guest windows
were settled is remembered (the guest thread's `turn.json` keeps its
last 64 settled calls, `settled`, each `agent/session/call`), so a repeated `tool.end` syncs none
of its guest targets (its own thread's checkouts sync again, as at any
repeated end). An end that failed to settle some targets (their sync or
its record failed) isn't remembered settled: it keeps those targets
instead (`unsettled`, each call with its targets and its session's
lease), since its window and suspect go as at any end, and a retried
end, whatever paths it names, settles them and is then remembered. A
call is kept there until then, or until its session's process is gone
(no retry can come; dropped as a stopped suspect is), never cut by a
count; if the end can't record them, it fails before its window and
suspect go, so a retry still finds them there. So is
each target it settled (`guests.json` keeps its last 64 settled keys,
`settled`, written with the window's removal; one whose sync failed
isn't kept, so a retry syncs it again, crediting no one), so
an end interrupted between targets, resumed, syncs only those left; and
before its sync an end marks the guest window `ending`, so an end
retried after a stop between that sync and the settlement credits
nothing there.
Relative `paths` resolve against the event's `cwd`. What such a tool wrote
before another writer's sync of that checkout can still be credited to
that writer; the guarantee covers tools whose starts were recorded. In
strict mode (below) a guest `tool.start` that can't record every guest
window denies the tool instead.

* `sync`, `watch`, a merge into the worktree, a revert of its owner, a
  delete of its owner (with `--force`; without, it only checks) and
  `workspace remove` treat a guest window on one of its checkouts like a
  window of the owner: they first remove the abandoned ones (the sync
  that finds them records what it finds as `unknown`), then refuse while
  one is still open (`watch` waits).
* **Strict mode.** With `"shared_checkout": "deny"` in a target
  checkout's `.pairtree/settings.json`, an agent's guest `tool.start` is
  denied while another session writes in that checkout, or when it
  can't record its guest window there; and with it in the owner's
  checkout, the owner's agent `tool.start` is denied while another
  session's agent guest window that isn't abandoned is open on one of
  its checkouts. Human tools are never denied for this, and suspects
  deny nothing: they only make syncs `unknown`.

**History.**

* `thread show T` lists the guest edits of T's turns (worktree, turn,
  how many edits), read from every worktree's log; `thread search`'s
  `wrote:` finds them like any edit, and `repo:` matches a thread whose
  guest edits are in that project. Each is counted once, where it was
  recorded.
* Blame credits a guest edit's lines to its thread and turn (the edit
  names its `event`), and says it is a guest's (`guest` in `--json`).
* Reverting the guest thread rewinds only what its own rules rewind (the
  worktrees its events' `heads` name). Its plan (`revert.json`) also
  lists, as `guests`, the worktrees with guest edits of the thread
  recorded after the target event (by time: an edit's batch time later
  than the target's; every guest edit for target 0), that the revert
  neither restores nor detaches; the result and the `revert` event name
  them, left as they are. A worktree the thread attached after
  guest-editing it is handled as any attached worktree. The revert
  revokes the session, so its guest windows are abandoned. `thread
  undo` undoes those edits, when wanted (see [Undoing guest
  edits](#undoing-guest-edits)).
* Reverting the owner rewinds the guest edits like any other edit of its
  worktree; it refuses while a guest window is open on one of its
  checkouts.
* Forking the guest thread forks only the worktrees it owns. Forking the
  owner starts the new worktree from a manifest (`start.json`), as any
  fork: it copies no edit records, and blame of lines a guest wrote
  follows `fork_origin` back to the guest edit, as for any line from
  before a fork.
* Deleting the guest thread leaves its guest edits where they are (they
  add no reachability edge); their `thread` then names a thread that no
  longer exists. Deleting the owner deletes the worktree as usual.
* `guests.json` holds no blobs: garbage collection ignores it.

### Merge policy

The same policy serves checkout sync (base = last synced, ours = disk,
theirs = worktree head) and worktree merges. Content and mode are merged
separately. For each path:

| Situation | Result |
|---|---|
| Only one side changed | Take that side. |
| Both sides made the same change | Take it. |
| Both changed a text file, including add/add (base absent) | `git merge-file`; overlapping changes become a `text` conflict. |
| Both changed a binary file | `binary` conflict. |
| Modified on one side, deleted on the other | `modify-delete` conflict. |
| Different types: file, symlink, gitlink or folder | `type` conflict. |
| Both changed a symlink's target | `symlink` conflict. |
| Both changed a gitlink's commit, differently | `gitlink` conflict (no fast-forward: see [Submodules](#submodules)). |
| Both changed the mode, differently | Keep ours, warn. |
| A file at `p` on one side, paths under `p/` on the other | `type` conflict on `p`, holding both subtrees. |

A file is binary if its first 8000 bytes contain a NUL, as in Git; a
merge with any of the three binary is a `binary` conflict. A mode both
sides changed differently (only possible when the base isn't a file,
add/add say) keeps ours, and the sync warns. Text merges run
`git merge-file` on the three versions (an absent base is empty), with
labels naming each side and the path: in a checkout sync,
`disk (co_…):PATH`, `last sync (seq N):PATH` and `worktree (seq M):PATH`.
A local change made in several versions (saves rescued from a sync, then
the disk) is merged one version at a time, each onto the result of the
last; versions after one that conflicts are kept (see below).

Per-path rules can't see the last case, so before a result is published,
Pairtree checks it for **prefix collisions**: a path that is a file in the
result while other paths sit under it. The colliding side is folded into one
`type` conflict on `p`, whose `ours` or `theirs` is the complete subtree
(a map of relative paths to entries). `resolve --ours` or `--theirs` restores
either side whole.

### Conflicts

A conflict is stored in the worktree, not only in a checkout. The path's
manifest entry becomes a `conflict` entry holding base, ours and theirs, and
the edit has `origin: conflict`. So a conflict exists even when the worktree
has no checkout.

**On disk.** Every checkout shows a conflict the same way, because its disk
form is a pure function of the conflict entry:

* `text`: one file with conflict markers. The entry stores that file's blob
  as `merged`; its mode is the merged mode (ours, if the modes diverged).
* The other kinds: ours at the path (nothing, if ours is absent; every file
  of it, if ours is a subtree), and theirs at
  `.pairtree/conflicts/<path>`, a folder when theirs is a subtree. A
  gitlink side is never written: a gitlink ours is the submodule as the
  checkout has it (see [Submodules](#submodules)), and a gitlink theirs
  puts nothing under `.pairtree/conflicts/`; `status` shows the sides'
  commits. No two
  conflicts' places there overlap, since a conflict's path is an entry with
  nothing below it, and no name is longer than the worktree's own. On a file
  system that ignores letter case, a sync (and a mount) refuses a result
  whose other sides would be spelled alike but for case, as it does for the
  worktree's own paths.
  `.pairtree/conflicts/` is excluded from scanning, and every sync rewrites the
  conflicts folder from the manifest (where it differs, so a sync with
  nothing else to do still repairs one an earlier sync left unfinished).

**Round trip.** A checkout's last-synced manifest keeps the conflict and its
disk form apart. For a conflicted path it holds the conflict entry, and for
every path the disk form wrote (the marker file, ours, or each file of ours's
subtree) the **disk entry** that was written, marked as belonging to that
conflict. A scan compares the disk with the disk entries, so files under a
conflicted subtree are never mistaken for new files. In the checkout record
the disk entries are `synced.disk`, a map from path to `{"entry":…,
"conflict":PATH}`, beside `synced.manifest`, which stays the worktree's
state at `synced.seq`; a record without `disk` (written before conflicts
existed) has none.

A path is conflicted if it is a conflict's path or below it. A sync never
records a change on disk to a conflicted path, except as below:

* `text` conflicts resolve themselves: a sync that finds the file changed
  **and** free of conflict markers records it as an edit with
  `origin: resolve`, which replaces the conflict entry in the worktree. A
  file that still has markers stays conflicted, however often it is saved.
  A marker is a line starting `<<<<<<<` or `>>>>>>>` (then a space or the
  line's end); a `=======` line alone isn't one, since Markdown underlines
  headings with it. Deleting the file, or replacing it with a link, doesn't
  resolve it: `pair-tree resolve` does.
* Every other kind is resolved only with `pair-tree resolve`. Until then,
  changes to the conflict's files stay on disk and are not recorded;
  `pair-tree status` lists them as changed while conflicted.
* `pair-tree resolve PATH... [--ours | --theirs]` records the chosen side,
  or, without a flag, the path as it is on disk (a file, a subtree, or
  nothing), with `origin: resolve`. It runs as a sync of the checkout,
  recording its other changes in the same batch. It refuses, changing
  nothing, a conflict the checkout's last sync didn't write as the
  worktree has it, or whose files it couldn't write (sync first: what is
  on disk there may be the person's own work); `--ours` and `--theirs` refuse if the conflict's files changed
  on disk since they were written, since taking a side would replace that
  work; and resolving as it is refuses if something a sync can't record (a
  special file, an untracked file over the size limit, a file Git
  ignores, a nested repository) is at or below the path.

Unrecorded work on a conflicted path is never recorded later by accident,
and never lost. When a sync must replace it (the worktree changed or
resolved the conflict, say, or the path became a conflict since this
checkout's last sync, or an unrecorded new file is in the way of a folder
that must become a file), the writeback's operation expects the recorded
disk entry (absent, for a new file), so displacement moves the work to a
rescue slot (see [Displacement](#displacement)), which the operation
marks **kept**: an empty `kept` file, written beside `meta.json` before
`data` moves in. This holds for a path whose conflict is resolved to the
very entry the checkout shows, too: the work is moved aside, not left to
be recorded over the resolution. Recovery runs such an operation again
whatever is at the path (but the operation's `to`), since a save since
can't be told from the work. So is a save rescued from a writeback of a path that the
batch made a conflict, and a version of a local change after one that
conflicted (the plan lists those slots as `kept`, marked before the sync
finishes). No sync records a kept slot, not even once the conflict is
resolved, which it would undo: every sync and `status` warn about it until
the person takes what they need and deletes the slot. Unrecorded work the
writeback needn't replace stays on disk.

Every other checkout then sees an ordinary change from a conflict entry to
the resolved entries, and writes it.

**Merging over a conflict.** `worktree merge` refuses while either worktree
has a conflict entry, as Git refuses to merge with unmerged paths. So a
`merge` record never marks a source as integrated over an open conflict.

`pair-tree status` lists the conflict entries of the worktree head. A
command that creates a conflict exits 1.

## Revert

`pair-tree thread revert T --to EVENT` restores the conversation and the
thread's worktrees to the state recorded in `EVENT` (`0` is before the
first event). The worktrees the thread owned then, and their heads, come
from its events: each message's and revert's `heads` name them all, and
attaches and detaches change the set in between.

1. **Lock.** Take the locks of every checkout of every worktree the thread
   owns, then those worktrees, then the thread, in the global order (and the
   thread of any pending owner event of those worktrees). Then re-read
   ownership, checkouts and `turn.json`, and record the pending owner events
   (with a detach of this thread still pending on a worktree it no longer
   owns, whose lock it takes too), so the events the plan reads are complete and none lands after the
   revert.
2. **Check.** Refuse if a tool window is open and not abandoned: an agent may
   be writing. Stop the agent (interrupt or exit it) and retry. A window
   left running after its turn was interrupted (`interrupted`) isn't ended
   that way: the refusal says so, and says it closes at its tool's end or
   its limit, or when its session is released (`pair-tree session release`). An abandoned
   window is closed as described in [Attribution](#attribution). Also refuse
   (after finishing any interrupted sync of the checkout, whose writeback
   isn't the person's work) if a conflicted path has changes on disk that
   are not recorded (see
   [Conflicts](#conflicts)): those are the person's work in progress, and
   revert would replace them. Resolve the conflict, then retry. There is no
   `--force`.
3. **Plan.** Write the operation record `threads/<id>/revert.json`: an
   operation id, the target event, the target head of each worktree, the set
   of worktrees to detach, and the new revert epoch (also the worktrees left
   alone, the person the revert is attributed to, the batch id of its
   event, and `restored`, with the capture's failed syncs, once step 6 has
   appended its edits). Then mark
   every one of those worktrees `reserved_by` the operation id in its
   `worktree.json`. From here on the thread is **reverting**, and a
   reserved worktree can't be attached, bound or merged into by anyone
   else, and hooks deny tools in its checkouts. No sync but the revert's
   own records into a reserved worktree, or one whose owner is reverting
   (`pair-tree watch` waits), so the heads the revert restores and records
   are its own.
4. **Revoke.** Write the new epoch to `thread.json` and close the turn.
   Sessions bound at an older epoch are now revoked (see below).
5. **Capture.** Sync every checkout, as the person, so unsynced edits
   become recorded history and can be recovered. A conflict found here
   doesn't stop the revert: the next step replaces the path anyway, and both
   sides stay in history.
6. **Restore.** For each worktree in the plan, append `revert` edits that
   turn the current head into the manifest at the target head (one batch
   per worktree, attributed to the person), mark the plan `restored`, then
   write the checkouts back. Detach the worktrees the plan lists: set the
   owner to none only if it is still this thread, with no `detach` event
   (the `revert` event names them). The reservation stays.
7. **Record.** Append a `revert` event with the operation id, naming the
   target event, the resulting heads, and any worktree it left alone or
   detached. Later messages are hidden from the default transcript but stay
   in the log (`thread show --all`). Then clear the reservations and delete
   `revert.json`. A resumed revert that finds an event with its operation id
   already in the log skips straight to this cleanup.

A sync in step 5 or 6 that fails (the checkout's folder is gone, say) doesn't
stop the revert: that checkout keeps its files, its next sync records them
and merges them with the revert's edits, so nothing is lost, and a `system`
event in the revert event's batch names the failed syncs. Stopping instead
would leave the thread reverting, its sessions revoked, until the checkout
was repaired.

While `revert.json` exists, nothing else may change the thread: hooks record
nothing, no session can bind, and `thread append`, `fork`, `attach`, `detach`
and `delete` refuse. Any `pair-tree` command that finds the record says so,
and `pair-tree thread revert T` with no `--to` resumes it (with `--to`, only
the same target does). Resuming follows the saved plan, not current
ownership: it takes the locks of every worktree the plan names, skips step
2, and captures again only if the plan isn't `restored`. Each step is
idempotent: a worktree already at its target produces no edits, and
detaching a detached worktree does nothing. New sessions can bind only once
the revert event is recorded. Step 2 needs to look only at checkouts whose
worktree head, last sync or interrupted sync has a conflict (any other
checkout, even one whose folder is gone, is the capture's to report); resuming relies on displacement,
which moves any conflicted work it replaces to a kept rescue slot.

Ownership can change between `EVENT` and now:

* A worktree attached **after** `EVENT` has no recorded head there. Revert
  detaches it, so it returns to how it was before the attach, and leaves its
  files alone.
* A worktree the thread owned at `EVENT` but has **since detached** belongs to
  no one or to another thread. Revert leaves it alone. So it does if the
  thread owns it again now: a `detach` event of the worktree after
  `EVENT`, or a later revert that detached it, means that between the
  two another thread (another conversation, after a
  [handover](#new-conversations), or before a resumed conversation's
  return) may have written it, and restoring
  the head at `EVENT` would rewind that work. It is named in `left`, and
  the thread keeps it.
* A worktree the thread only wrote in as a guest (see [Guest
  checkouts](#guest-checkouts)) was never its own: revert leaves it
  alone and names it in the event's `guests`; the result names `thread
  undo T --since EVENT` as the way to undo those edits (see [Undoing
  guest edits](#undoing-guest-edits)).

### Revert and agent sessions

Pairtree cannot rewrite an agent's own transcript, so a session that ran
before a revert must not continue the rewound thread.

* Session records are never deleted. Each records the thread and the revert
  epoch it was bound at.
* A session whose epoch is older than its thread's epoch is **revoked**: its
  hooks record nothing, and resuming it never rebinds it, even if it ended
  cleanly before the revert.
* **A revocation outlives its thread.** Deleting a thread (`thread delete`,
  or a `remote pull --apply-deletes` that removes it) first records the
  thread's epoch on every session still bound to it (`deleted`: the
  thread and its epoch), so a session revoked before the delete stays
  revoked once the thread is gone, and so does its continuation under a
  new ID. Both epochs count while both are known: a copy of the thread
  from before the revert, pulled back after the delete, revives no
  session it revoked. A record kept for another thread counts for
  nothing.
* A revoked session **cannot write**: its `PreToolUse` hook denies every tool
  with a message telling the user to start a new session. Processes it
  started earlier in the background are not stopped; their writes are
  captured by later syncs like any other unattributed change.
* A new session started in the checkout binds at the current epoch, and the
  SessionStart hook gives the agent the transcript as it stands after the
  revert. This is the supported way to continue from a rewound point. It
  continues the thread while no `user` message has been recorded since
  the revert; a new conversation started after that one has prompted is
  a thread of its own (see [New conversations](#new-conversations)).

### Undoing guest edits

A revert rewinds only the worktrees a thread owns. A thread's guest
edits in other threads' worktrees (a shared fork's are all of its
edits) are undone separately, path by path, keeping every later change
others made to the path: where none was made, the path goes back to
what it was before the thread changed it; where one was, the later
changes are replayed onto that, and the undo is refused where they
can't be merged cleanly:

```
pair-tree thread undo T [--since EVENT] [--worktree W] [--edit SEQ]... [--author NAME]
```

* **Selection.** In each worktree with guest edits of `T` (`--worktree`
  picks one; without it, tombstoned worktrees are skipped: they are
  history, with no checkout to write back), the edits with `thread` = `T` and `guest: true` recorded
  after event `EVENT` (an edit's batch time later than the event's, the
  rule revert uses for its `guests`; every one without `--since`), or
  only the sequences `--edit` names (with `--worktree`, and never with
  `--since`, which it would leave unused: the pair is refused). Undo edits
  themselves are never selected. A worktree `T` owns (attached after
  `T` edited it as a guest) is skipped without `--worktree`, and
  refused when `--worktree` names it: revert it instead.
* **Walk.** For each path a selected edit touches (a rename touches its
  `from` and its path), the path's edits are walked back from the
  head. An undo edit of `T` (one with `undo`) marks the edits it lists
  as done: that pair is an undo already made. A selected edit not done
  is **outstanding**. A revert of the worktree after the earliest
  outstanding edit refuses the path: a `revert` edit that isn't an
  undo edit, at any path of the worktree, not only this one, or a
  revert that wrote nothing, which leaves no edit: each revert adds
  the worktree's head when it finishes restoring it to the worktree's
  document (`reverts`, a portable field, so it survives the reverting
  thread's deletion and replicates with the worktree; see
  [Conflicting fields](#conflicting-fields) for how two machines' are
  merged), and, for reverts recorded before that field, a `revert`
  event of any thread whose heads give the worktree a head at or after
  that edit (log positions, never times, so clocks don't matter). A
  revert restores the whole worktree to an earlier state, which may or
  may not have held `T`'s edits, and changes no path that already
  matched it, so what it would have done without `T`'s edits can't be
  told, even for a path nothing else changed since (the state it
  restored may have matched `T`'s entry and not the one before it). If
  no outstanding edit of the path has a later
  edit of the path that isn't outstanding, the path's result is its
  entry before the earliest outstanding edit, as nothing else changed
  it since.
* **Replay.** Otherwise, the result starts as the entry before the
  earliest outstanding edit, and every later edit of the path is taken
  in log order, as it would have gone had `T`'s outstanding edits never
  been made:
  * The outstanding ones are skipped (that is the undo), and so is
    every undo pair wholly inside that range: an undo edit, by any
    thread, together with the edits it lists. The pair cancels out, and
    replaying its halves apart would not (the first half can merge as
    nothing onto a result without the outstanding edit, and the second
    then undoes what was never there). An undo edit whose listed edits
    are all before the range is replayed as below (it undid them in the
    result's starting entry too); one listing edits both before and
    inside the range is refused: its cancellation can't be kept either
    way.
  * Any other edit is replayed onto the result as a three-way merge of
    the path's entries ([merge policy](#merge-policy)), with that edit's
    entry before as the base, the result so far as ours, and its entry
    after as theirs: the owner's and other guests' writes and deletes,
    `T`'s own edits outside the selection, merges, and undo edits
    outside skipped pairs. Each is a change from
    a before to an after, so replaying it keeps its change. (A later
    write that puts back `T`'s exact result is kept too: the replay
    doesn't compare only the ends.)
  * Refused: a merge that makes a conflict entry, meets one, or would
    keep one side's mode over the other's (an undo never writes a
    conflict; a shared fork owns no worktree that could hold one: the
    only view of a shared worktree is its owner's); and a rename in the
    range that isn't skipped (by anyone, at either end): it may carry
    `T`'s content to a path this undo doesn't look at, so it isn't
    followed.

  Outstanding edits interleaved with others' are all skipped in the one
  replay. The command names the paths it replayed.
* **Refusals.** Besides a replay refused as above: a selected
  edit already done whose undo edit is followed by a `revert` edit of
  the path that isn't an undo edit is refused, since a revert may have
  brought the edit back, so it isn't taken as done. The whole result is
  then checked as a checkout would have to hold it: a file where the
  result has paths below it (or a gitlink with paths below it), two
  paths spelled alike but for letter case that the head didn't already
  have, a path it would change (restored or deleted) below a nested
  repository in one of the worktree's checkouts, and a path whose head
  entry or result is a conflict are refused too. All or nothing per
  worktree: a refusal records nothing there; the command names the
  paths and why, carries on with the other worktrees, and exits 1.
* **Recording.** One batch per worktree, holding the worktree's lock, its
  checkouts' and its owner thread's (what a merge into it holds) and
  `T`'s. First, as a merge into it does, it refuses while the worktree is
  reserved, its owner or `T` is reverting or being deleted, or a guest
  window is open on one of its checkouts, and syncs every checkout; a
  sync that fails (an agent's tool is running there, say) refuses the
  worktree's undo, since what is on disk could change what may be
  undone. Then it appends, for each
  path whose result differs from its head entry, one `revert` edit
  (`thread` = `T`, `guest: true`, the person as author, event 0) naming
  the sequences of the outstanding edits it undid (`undo`) and, as
  `src`, the worktree just before the earliest of them; a replayed
  result's merged contents are blobs committed before the append. A
  path whose result is its head entry (`T` wrote a file and then put it
  back, or a later write by someone else put `T`'s version back) records
  nothing, and its edits stay as they were, so the next undo finds the
  same. A rename's two ends must both record an undo edit, or the
  worktree's undo is refused (`T` renamed `a` to `b` and then wrote
  `a` again, say): otherwise one end would count as undone and the
  other not. Then it writes the checkouts back by syncing them. The batch is
  the only record, and nothing is reserved, since nothing else can
  write the worktree while its locks are held: an undo interrupted
  before its append did nothing, and after it, running it again finds
  each undone edit paired with its undo edit and only syncs.
* **History.** The undo edits are guest edits of `T`, listed by `thread
  show T`; blame credits the lines an undo edit restored to their first
  authors through `src`, and the lines a replay kept to the later edits
  that wrote them (see [Agent blame](#agent-blame)). The owner's revert
  rewinds them like any edit.

## Session leases

At most one live session is bound to a thread. The binding is a **lease** in
the session record that names the agent's process: its PID and start time
(from `/proc/<pid>/stat` on Linux, `ps -o lstart=` on macOS). The hook finds
the process by walking up its parent processes to the agent's executable.

* A lease is **live** while a process with that PID and start time exists.
  This works for a session that sits idle for hours, and a reused PID doesn't
  count.
* A lease whose process is gone is **stale**. The next hook, sync or
  `pair-tree status` that sees it releases it, and treats its tool window
  as abandoned.
* If the agent's process can't be found, the lease falls back to a time
  limit: it is stale after 12 hours without a hook.
* The hook looks for Claude Code as the nearest parent process whose
  executable or first argument is `claude`, a versioned install
  (`…/claude/versions/<version>`), a wrapper's renamed copy
  (`.claude-wrapped`, `claude-unwrapped`), or a JavaScript runtime running
  the `@anthropic-ai/claude-code` package. `$PAIRTREE_AGENT_PID` names the
  process instead. Other agents' integrations find theirs as
  [Processes](#processes) describes.
* `pair-tree session list` shows bindings, and
  `pair-tree session release SESSION` releases one by hand.
* SessionStart for a session id that already holds the lease (on resume,
  `/clear` or `/compact`) keeps it, on the process running it now. A new
  session id from the **same process** takes the lease over (and closes the
  old session's turn); after `/clear` or `/compact` that holds even when
  neither process could be found, since both run in the same one. The same
  session id resumed by **another process** while the first still runs
  takes a new lease, in the new process. A new conversation that takes
  the lease over this way (after `/clear`, say) moves to a thread of its
  own at its first prompt (see [New conversations](#new-conversations)).
* A session records only while it holds a live lease, and only from the
  process the lease names: a hook from another process (the session was
  resumed elsewhere) records nothing, and its `SessionEnd` releases nothing.
  A lease without a process belongs to hooks whose process can't be found
  either. Two such processes running the same session id can't be told
  apart: resuming a session whose lease has no process warns about it.
  A session whose lease ended (released by hand or at `SessionEnd`, or
  stale while it was in fact running) takes a **new** lease at its next
  hook, so the windows it opened under the old one stay abandoned, unless
  its checkout no longer belongs to the thread: then it is unbound
  (returning or displaced: see [New conversations](#new-conversations)), and
  stays so (a session Pairtree has bound never binds to another thread
  but by a claim: see [New conversations](#new-conversations)). While another live
  session holds the thread it takes none, and records nothing, but stays
  bound (marked `shared`, below), taking a lease at its first hook once
  the thread is free. A session refused at SessionStart because another live
  session holds the thread stays **unbound** (its record says why) and its
  hooks do nothing until a later SessionStart binds it, except that its
  `PreToolUse` still denies tools while the checkout's thread is being
  reverted. An unbound session keeps the thread and epoch of its last
  binding, so a revert of that thread still revokes it.
* The refused session's warning (one message, for every integration)
  names the way out: "another live session (S, AGENT) is recording
  thread T, so this session isn't recorded. For a recorded folder of its
  own, run `pair-tree workspace add` in DIR and start AGENT in the
  folder it prints; or end the other session and start this one again"
  (see [Workspaces](#workspaces-a-folder-per-agent-session)). Its record's
  `shared` holds the holder session (`with`, `agent`), the `thread`, the
  checkout the session was refused in (`checkout`), the refused process
  (`pid`, `start`, as a lease names one; none if it can't be found) and
  the `time`. It is cleared whenever the session takes a lease: a
  SessionStart binds it, or, for a session that lost its lease while
  another live one took the thread (it is marked the same way at its
  next hook, but not unbound), its first hook once the thread is free
  again. `pair-tree status` lists the marked sessions whose refused
  process still runs (for one that couldn't be found, refused less than
  the lease fallback ago), and,
  while a live session holds the checkout's thread, says that a second
  session there wouldn't be recorded and names `pair-tree workspace add`.
  One case isn't sharing: a session from the **same process** as the
  holder while the holder has a tool window open that launches subagents
  (an Antigravity subagent's conversation): what it writes is the
  holder's through that window, so it isn't marked, and its warning
  says so instead.
* **Strict mode.** With `"shared_checkout": "deny"` in the
  `.pairtree/settings.json` of the checkout in `shared` (whatever folder
  a tool later runs in; the default is `"warn"`: the session runs
  unrecorded, as before; any other value warns and counts as `"warn"`),
  `tool.start` denies every agent tool of a session marked `shared`,
  with the message above, when the hook's process is the one `shared`
  names (or neither can be found): a process that holds the session's
  live lease (the same session resumed there) records, and is never
  denied. The same holds for a session resumed in another process: while
  its live lease names that process, every agent tool from any other
  process running the same session ID (which records nothing) is
  denied, with the settings of the session's checkout, whether or not
  it is marked. The refusing SessionStart also says, in the agent's
  context, that its tools are blocked. The denial lasts until the
  session takes a lease (above). Every tool, reads included: tool names
  differ between agents and change, and a shell both reads and writes,
  so a list of safe tools would leak writes. A human's tool (`actor:
  human`) isn't denied. It is opt-in, so a person's read-only helper
  session in the same folder keeps working.
* A thread's worktrees can't be detached while a session holds a live
  lease on the thread: its hooks would stop recording the checkout it
  works in. End the session or release it first.
* `pair-tree status` releases stale leases holding the thread's lock
  briefly; if the lock is busy, it leaves them for the next hook or sync.

### New conversations

Each conversation with an agent is a thread of its own. A session that
starts a **new conversation** in a checkout whose owner thread holds
another conversation doesn't continue that thread: at its first prompt a
new thread takes the checkout's worktree over (a **handover**), and the
conversation is recorded there, titled by that prompt. The old thread
keeps its history, its blame credit and its other worktrees. Its revert
leaves the handed-over worktree alone, as it does any worktree the
thread has detached since the target, even one attached to it again
later (by hand, say), and a revert of the new thread to before its
`attach` detaches the worktree and leaves its files (see
[Revert](#revert)): one conversation's revert never rewinds another's
edits.

* **New or continued.** A session Pairtree has never bound starts a new
  conversation, whatever its `source`. That covers `startup`, `/clear`
  and `new`, which always come with a new session ID, a session started
  before the folder was recorded, and Antigravity's, whose
  `SessionStart` names no source and runs only for a new conversation.
  A session Pairtree has bound before (`resume`, `compact` or `reload`
  of the same ID) continues its own thread. A process may run several
  conversations, so Pairtree never guesses which session a new ID
  replaces: only the agent can say, with `session.start`'s `continues`
  (below). Without it a conversation an agent went on under a new ID is
  a new conversation: split into a thread of its own, never mixed into
  another's.
* **A continuation under a new ID.** `session.start` may name, in
  `continues`, another session ID of the same agent that this new ID
  continues: the same conversation, going on under a new ID (a
  compaction or a restart that changes the ID). A fork (a branch of a
  conversation that can still go on under its old ID) is not a
  continuation, and never names one: it is a new conversation. It counts
  only for a session Pairtree has no record of (a known session's own
  record decides, and `continues` is ignored), and one naming the
  session itself is ignored. If the named session C has no record or was
  never bound, or is still pending (it never recorded a prompt) and not
  revoked, the new session N is a new conversation, bound as any.
  Otherwise (a revoked C included, pending or not) N takes C's place,
  under the locks of C's thread T (a handover of C committed but
  unfinished is finished first, and one that moves C meanwhile makes it
  look again): N's record gets C's thread,
  epoch, checkout and label (with no `label_next`) and `continues: C`,
  and N then goes through the same path a resumed C would. That record
  alone commits the continuation; C is changed only when N takes a
  lease (below), every time, so a refused or interrupted continuation
  is finished at N's next binding, and nothing of C changes when N is
  refused (revoked, reverting, displaced). So a revoked
  C gives a revoked N (a new ID never escapes a revert); a thread being
  reverted refuses it with a warning; a thread that lost the checkout
  makes N returning or displaced (below); a live lease of C in another
  process refuses N as a second live session (the rules of [Session
  leases](#session-leases)); otherwise C's lease, live in this process,
  stale or released, is taken over, once the lease rules let N take the
  lease (a live lease of C in this process counts as N's own; any other
  live session refuses N, leaving C as it was) and just before N takes
  it: C's lease is cleared and C marked unbound in one write, then its
  open turn closed, as a same-process takeover does (its open windows are then
  abandoned, their changes captured as no one's); C's `unbound`
  (continued by N) means C's late hooks record nothing;
  N takes a new lease. N gets no context: its conversation is C's. A
  later SessionStart of C's own ID resumes C by the ordinary rules. No
  integrated agent's payloads say this today (see each integration's
  section): Claude Code, Codex and pi keep the session ID on resume and
  compaction, Antigravity on resume; Claude Code's `--fork-session`,
  Codex's `fork` and pi's `/fork` and `/clone` make branches (pi's are
  cancelled in a recorded session), and pi's `previousSessionFile` names
  the session active before the switch (for `new`, the conversation
  left behind), not one continued. So no adapter sends `continues`; it
  is for integrations through `hook event` whose agent changes a
  conversation's ID.
* **Binding is unchanged.** SessionStart binds a new conversation to the
  checkout's owner thread as it binds any session: a live session
  holding that thread refuses it, a same-process session is taken over,
  a claim binds it to a shared fork, a detached worktree gets a thread,
  an adopt records one. So at most one live session records a checkout,
  and a handover happens only once the old thread has no other live
  session.
* **A waiting owner is continued.** An owner thread with no `user`
  message since it was created, forked (copied events don't count) or
  last reverted is waiting for its conversation, and a new conversation
  continues it: the first session of a fork or of a `workspace add
  --fork` folder (with the fork's conversation as context), the first
  after a revert (with the transcript), a thread an adopt or a
  SessionStart just made, one whose sessions came and went without a
  prompt, one `thread create` made without a prompt. A session a claim
  binds continues the shared fork, waiting or not.
* **Otherwise the session is pending.** Its record's `handover` names a
  thread ID chosen for the new conversation, and nothing moves yet: the
  conversation may never start. Launching Claude Code, or Codex's TUI,
  runs a `startup` SessionStart before the person picks `/resume`, which
  then takes the lease over in the same process and continues the old
  conversation in its own thread; a pending session that ends without a
  prompt leaves nothing behind. A pending session gets no context at
  SessionStart (no transcript and no fork context: the old conversation
  isn't its), and records nothing until its handover, whatever the
  event: its `tool.start` opens no window and its `tool.end` syncs
  nothing (the changes are recorded by the next sync, the person's), a
  `notification` is dropped, even one that opens a turn (a background
  task of the old conversation finishing), its `turn.end` appends no
  reply and its subagents aren't recorded. Its tools are still denied
  where any session's are (a revert, strict mode, checked against the
  checkouts its tool names, without adopting any). A revert of the old
  thread revokes it, as any of its sessions.
* **The handover** runs at the pending session's first `prompt`,
  holding the old thread's locks
  (every checkout of its worktrees, those worktrees, the thread), the
  new thread's lock and the thread of any pending owner event of the
  worktree. It moves only the worktree of the session's checkout, with
  all its checkouts. It closes the old thread's abandoned windows and
  syncs the worktree's checkouts as the person, into the old thread
  (that head is the boundary), then checks that the old thread isn't
  reverting or being deleted, has no tool window or capture open and no
  live session but this one, and that the worktree isn't reserved and
  has no live guest window (abandoned ones are closed first, their
  changes recorded as no one's). If a check or the sync fails, the event
  isn't recorded anywhere: the hook releases its locks and tries again a
  moment later while its lock wait (a minute) lasts, since what blocks
  is usually another session's tool, whose end needs those locks; then
  it warns that the prompt wasn't recorded, and the session stays
  pending, trying again at its next prompt. Otherwise it writes the
  worktree's `worktree.json` once: the owner is the new thread, and
  `handover` records the change (`from`, `to`, the head, the time, the
  batch IDs of the two events, the pending session's agent and ID, and
  the prompt: its text, author, model, time, the agent's prompt ID and
  the batch ID of its message). That write commits the handover. Then it
  appends the old thread's `detach` (with `to`), and, to the new
  thread's log, its `attach` (with `from`), both at that head, and the
  prompt as its first `user` message (heads: the worktree at that head);
  then writes the new thread's `thread.json`, titled by the prompt and
  created at the handover's time, which publishes the thread (no one
  reads a thread folder without it, so nothing can be appended to the
  new thread before its first events); moves the session's record to the
  new thread (its epoch, the same lease, no `handover`, the prompt as
  its label); opens a turn on the prompt for the session; and last
  clears the worktree's `handover`. The prompt is part of the commit, so
  the conversation's first message is never lost to an interrupted
  hook, whoever finishes it.
* **A committed handover is finished by whoever finds it**, as a pending
  owner event is, even if the pending session's process is gone: the
  next owner change of the worktree, a revert of either thread, a hook
  of a session bound to either thread before it records anything (its
  lock set takes both threads), and a sync that holds both threads'
  locks, a message appended to either thread (a hook's, `thread
  append`, whose lock set takes them too), a forced delete of either
  thread (its lock set takes the worktree and both threads; a preview
  writes nothing), a guest's sync (its lock set takes them too), and a
  `SessionStart` in the checkout, or of a session bound in it, before it
  judges ownership or leases. A sync that doesn't hold both threads'
  locks refuses while the record is there, rather than record edits for
  a thread that may not exist yet. Each step is skipped when done: an event or the
  prompt when its batch is in its log, `thread.json` when it exists, the
  session's move when its record no longer names the old thread with
  this `handover`, the turn when one is open, or when the session's
  lease was released meanwhile (its agent gone: nothing would close a
  turn opened for it). So the old thread's
  `detach` precedes any message appended to it after the commit, the new
  thread's `attach` and first message precede anything else in it, and a session that
  started in the checkout meanwhile binds to the new thread and finds
  the pending session holding its lease (or the lease ended, if its
  process is gone). Nothing is written before the commit, so an
  interrupted handover leaves either nothing or a commit to finish.
  Everywhere else a committed `handover` counts as a pending owner event
  does: a revert of either thread records it first, an adopt's mount
  check, a remote push and pull refuse while it is there, and it stays
  local (it never replicates), like `pending_event`. Steps for tests:
  `handover-commit`, `handover-detach`, `handover-attach`,
  `handover-prompt`, `handover-thread`, `handover-session`,
  `handover-turn`, `handover-clear` (and, for a return, below,
  `handover-leases` first).
* **A continuation whose thread lost the checkout** (a session S bound
  to thread T, resumed after another conversation took the worktree W
  of S's checkout over, or after W was detached, or whose thread was
  deleted) is never bound to the checkout's owner, which would record
  one conversation in another's thread. A revoked session is told it is
  revoked first, as before, and a thread being reverted or deleted
  refuses it with a warning. A session still pending (it never recorded
  a prompt) isn't a continuation: it binds afresh, pending, to the
  checkout's owner. When its thread was deleted, that is decided under
  the thread's lock from what the delete recorded: a pending session
  current when its thread went binds afresh, one revoked before is told
  so, and one with no record (a delete by an older binary) can't be told
  from a revoked one, so it isn't recorded. Otherwise S is **returning** when all of these hold:
  its SessionStart runs in that registered checkout (its folder is in
  it); W exists, isn't tombstoned or reserved, and is owned by a thread
  O; and W left T only by handovers. That last is read from the events
  (an ownership event of W: an `attach` or `detach` of W, or a `revert`
  that detached it), walking back through time from O, keeping for each
  thread the point in its log the walk has reached (at first its end).
  At the owner Y (O first), Y's last ownership event of W before its
  point must be an `attach` with `from` X; X's last ownership event of
  W before its point must be the paired `detach` (`to` Y, the same
  `head`); both points move back to those events, and the walk goes on
  at X, until X is T (T's latest loss of W, since the walk is unbroken
  from now). A thread may come up more than once (A to B to C to B
  returns to A); the walk gives up after 64 steps. A manual attach or
  detach, a revert's detach, or a thread or log that is gone breaks it.
  A returning session's record keeps T and its epoch, holds no lease,
  and has `unbound` (returning) and `return`: W, and the process the
  SessionStart found (none if it found none); it takes no other
  session's lease yet (a session restored in the background, as Codex's
  app server does after a restart, must not move anything or evict
  anyone). Like any unbound session it records nothing and its tools
  are denied where any session's are; its warning says that its first
  prompt hands the checkout back to T from O. While a live session
  records the checkout (one of its owner thread's), a returning session
  is marked `shared` with it, as a session refused for sharing a thread
  is: at its SessionStart, and again at each of its hooks, so a holder
  that appears later counts too (and the mark is cleared once none
  does). In strict mode its agent tools are then denied, from the
  process the mark names (see [Session leases](#session-leases)). Any other such session is
  **displaced**: it stays unbound, keeping its thread and epoch, with a
  warning naming the checkout's owner, why it can't be handed back (the
  checkout's worktree was detached or attached by hand, say), and how to
  go on recorded: `pair-tree thread fork T --at E` (E the last event
  before T's detach of the worktree, where the fork still owns it) and
  `pair-tree worktree mount`, then a new session in the mounted folder,
  which gets T's conversation as context; if T is gone, it says to start
  a new session. An agent that runs no SessionStart on resume
  (Antigravity) gets the same judgement at the session's first hook
  after its lease ended, where it is unbound today: a returning session
  then, if that hook is a prompt, goes on to the return at once. A
  claim still binds an unbound session to a shared fork.
* **The return** runs at a returning session's first user `prompt`
  (not a notification) from the process its `return` names (or, if it
  names none, from a hook that finds none either), holding T's locks
  (every checkout of its worktrees, those worktrees, the thread), O's,
  and those of W's pending owner event. It judges the return again
  first. If S is revoked now, it is told so, as any revoked session.
  If W is T's again (another session of T returned it), S is returning
  no longer: `return` is cleared, it binds to T by the ordinary lease
  rules (another live session of T refuses it, as a shared session),
  and its prompt is recorded as any. If T or O is being reverted or
  deleted, or W is reserved, the return is blocked (below): that
  passes. If W is gone or tombstoned, or the walk from W's current
  owner (which may have changed by more handovers since) no longer
  reaches T, S is displaced, as above, and the prompt isn't recorded.
  Then a check that writes nothing: a live session of T or O other than
  S blocks the return, unless the adapter's rules let a new session of
  the same process take its lease over (Claude Code: any; Codex: an
  idle one; see [Processes](#processes)) and it has no tool window open
  and no subagent running; and a tool window of T or O that isn't
  abandoned, or a capture in progress, blocks it, whoever's it is. No
  lease changes before the commit. The rest is a handover from O to T:
  T's and O's abandoned windows are closed (their changes captured), a
  live guest window blocks, W's checkouts are synced as the person into
  O (the boundary) and T's other checkouts as the person into T (the
  prompt's own sync), and the prompt's heads are taken over every
  worktree T owns after the move. One write of `worktree.json` commits
  it: owner T, and `handover` with `back`, the head, both events' batch
  IDs, the session, the lease it takes, the sessions whose leases it
  takes over (`takeover`), and the prompt (its text, author, model,
  time, prompt ID, the batch ID of its message, and its `heads`).
  Finishing it, by whoever finds it, follows a handover's steps, each
  skipped when done: the taken-over sessions' leases cleared and their
  open turns closed (step `handover-leases`), O's `detach` (`to` T),
  T's `attach` (`from` O), both at that head, the prompt as T's `user`
  message with its recorded heads, no `thread.json` (T keeps its
  title), the session's record (when it still names T with this
  `return`: `return`, `unbound` and `shared` cleared, the recorded lease
  taken), and its turn: a turn of T still open that isn't this
  prompt's (its session and its message's event) is left by a session
  whose lease is gone by now, and is closed, and the prompt's turn
  opened; then the record is cleared. A return that is blocked (a live
  session, a tool, an unsettled thread, a failed sync) records nothing
  and changes no lease, as a handover: the hook tries again a moment
  later while its lock wait lasts, then warns that the prompt wasn't
  recorded, and the session stays returning, trying again at its next
  prompt. A returning session that ends without a prompt leaves nothing
  behind; resumed again, it is judged afresh. The other conversation's
  session, resumed later, returns the same way: each conversation
  resumed takes its checkout back at its first prompt.
* **Reverting either thread** after a return follows the rules of
  [Revert](#revert): T's log holds its `detach` (to O) and later its `attach` (from
  O). A revert of T to before that detach leaves W alone (detached
  since the target; named in `left`); to an event between the two, W
  wasn't T's then, so it was attached after the target: detached, its
  files left; to an event after the attach, it is rewound as any
  worktree. A revert of O finds W no longer O's and leaves it alone. A
  revert of T while S is returning revokes S, as any of its sessions.
* **What it shows.** A session records its **label**, the first line of
  its first recorded prompt (shortened as a title is; a notification or
  a subagent's hand-back is no prompt), kept by a continuation of the same session
  ID. Only a session's first binding marks its next prompt as the one
  that labels it (`label_next`): a session bound before labels existed
  keeps none, so a later prompt never labels it, and a label an earlier
  Pairtree took from a hand-back's or a task notification's first line
  is dropped at the session's next prompt.
  `session list` shows it as the session's title, else "(new
  conversation)" while the session is pending, else its thread's title;
  `--json` keeps the thread's ID and title too, and `continues`.
  `thread show` says "handed over to T" and "handed over from T" for a
  handover's events, a return's included, and `status` says that a
  pending session's first prompt starts a thread of its own, and that a
  returning session's first prompt hands the checkout back to its
  thread.
* **No setting.** The waiting owner covers the cases where a new
  session should continue a thread (forks, reverts, new threads).

## Checkouts

`pair-tree worktree mount REF [DIR]` makes a **managed checkout**. The
project folder is the one the worktree was recorded from (or, if that is
gone or now belongs to another project, the project's latest folder);
for a linked Git worktree or jj workspace, its repository's main working
copy, so a managed checkout (and its `local` remote) is never put inside
a [workspace](#workspaces-a-folder-per-agent-session), which `workspace
remove` deletes.
`DIR` defaults to `<project>/.pairtree/worktrees/<name>`, where `<name>` is
the worktree's ID, or the new checkout's ID (`co_…`) if that folder is
already taken (not empty, or already a checkout), so a worktree can have
several. `DIR` must be absent or an empty folder; anything else is refused
rather than adopted. Each managed checkout is its own Git clone of the
project folder, not a `git worktree`:

* the project's remotes keep their names (e.g. `origin`) and fetch from
  and push to where they do in the project (the URLs Git reports there,
  rewrite rules applied, set as explicit URLs and push URLs; a warning
  says if the checkout's own rules send them elsewhere), and their
  remote-tracking branches are copied from the project, and
* a `local` remote points back at your project folder (its branches are
  `local/*`), so an agent can `git push local <branch>` to hand you a
  branch. If the project already has a remote named `local`, that one is
  kept, with a warning.

The clone's `HEAD` is detached at the worktree's base commit, with that
commit's tree as its index, and its files are exactly the worktree head's
manifest: file bytes and modes, symlinks as symlinks, nothing written
through a symlink (large files may be reflinked from another checkout:
see [Cloned files](#cloned-files)), and its submodules initialized
at their recorded commits where a local copy has them (see
[Submodules](#submodules)). So `git status` in the checkout shows the worktree's
changes against its base commit. A worktree without a base commit gets an
unborn `HEAD` (on a branch named after the worktree, if the project has
commits by now) and an empty index. The checkout's last-synced manifest is
that head. On a file system that ignores letter case, the mount refuses,
with the message a sync gives and leaving nothing behind, a head whose
paths, or whose conflicts' other sides in `.pairtree/conflicts/`, are
spelled alike but for case: one is renamed in a checkout whose file system
tells them apart, and the mount tried again. It asks the file system of
its staging folder, before cloning into it.

Pairtree adds a line for each of its generated folders
(`/.pairtree/worktrees/`, `/.pairtree/staging/`, `/.pairtree/displaced/`,
`/.pairtree/rescued/` and `/.pairtree/conflicts/`) to `.git/info/exclude`
(wherever `git rev-parse --git-path` puts it, so a `.git` file is
followed) in the project, and in each managed checkout, whose exclude file
starts as a copy of the project's so the same files are ignored in both.
The rest of `.pairtree/` holds project files meant to be committed. A line
that excludes the whole `/.pairtree/` folder, as earlier versions wrote,
is replaced in place by these; a line already there is left alone unless a
negation follows it. The file is replaced atomically. If the checkout's folder is
inside the project and another ignore rule un-ignores it anyway (a later
`!` pattern), the mount is refused.

1. **Linked files.** Each path in the project's `.pairtree/linked` (else
   `.agents/linked`) is symlinked into the checkout, pointing at the
   project's copy. One path per line, relative to the project; blank lines
   and lines starting with `#` are skipped, and surrounding spaces and a
   trailing `/` are dropped. An entry that is absolute, has an empty, `.`
   or `..` part or a `.git` part in any letter case, or starts with
   `.pairtree` or a top-level `.jj` (any letter case; see [jj
   checkouts](#jj-checkouts)), fails the whole mount before anything is written. A path
   that the project doesn't have, that the checkout already has (a
   recorded file, say, or a submodule's folder or a path below it), that is below something in the checkout that isn't
   a folder, or that Git doesn't ignore in the checkout once it is a link
   (a pattern ending in `/` matches folders, not links to them), is
   skipped with a warning, since a sync would otherwise record it.
2. **Placing.** All of the above, and a jj repository's setup (see
   [jj checkouts](#jj-checkouts)), happens in a staging folder that the
   mount creates, only its owner can enter, and Git ignores: in the
   project's `.pairtree/staging/` for a checkout inside the project (if
   that is on the same file system as `DIR`), else next to `DIR`. It is then renamed onto `DIR`, taking the permissions of
   the empty folder it replaces, or else the umask's. The rename fails if
   `DIR` holds anything by then, so nothing someone else put there is ever
   replaced or removed; a failure up to here removes only the staging
   folder. The checkout is then published. If publishing
   fails, the files stay in `DIR` (the checkout may be listed already) and
   the error says so.
3. **Prepare.** The project's `.pairtree/prepare` (else `.agents/prepare`)
   runs with the checkout as its working folder, after linking so it can
   use the links, with `PAIRTREE_PROJECT`, `PAIRTREE_CHECKOUT` and
   `PAIRTREE_WORKTREE` set. Its output goes to stderr. The first of the two
   that exists is the one: if it isn't executable, nothing runs, with a
   warning. It runs holding only the checkout's lock, kept from the
   mount's lock set, so it doesn't hold up the worktree's other checkouts
   and no sync of this one starts before it ends. If it fails, the
   checkout exists and the command reports the error.

A project folder can also be **adopted** as a checkout with
`pair-tree adopt DIR` (a new worktree recorded from its working copy, see
[Adopting a folder](#adopting-a-folder)), or of an existing worktree with
`pair-tree worktree mount REF DIR --existing-checkout`. That is not isolated.
`DIR` must be the top level of a Git repository of the same project (the
same identity). Adopting never writes to `DIR`, not even its `.git`: the
checkout's last-synced manifest starts as the worktree head, so anything in
`DIR` that differs becomes a local change on the first sync, attributed to
the person. Every sync makes sure of the exclude lines before it creates
anything in `.pairtree/`. With `"adopt": true` in
`.pairtree/settings.json`, the Claude Code integration adopts the folder
as `pair-tree adopt` does, creating the worktree from the working copy,
so there is no difference to begin with.

### Cloned files

On a file system with reflinks (Btrfs, XFS, ZFS with block cloning, APFS),
a managed mount clones large files from existing checkouts instead of
inflating each blob and writing it, so a fork of a project with big files
takes little time and no extra space until either copy changes. It is a
best-effort fast path inside the mount's materializing: what the mount
produces is the same either way, and any doubt falls back to writing the
blob. Links, conflicts' files (in `.pairtree/conflicts/` and conflicted
paths' disk forms), adopting, and the writeback of sync, merge and revert
always write. Measured on ZFS, 4 MiB files clone 5.5 times faster than
they are written, while below about 128 KiB a file's fsync costs the same
either way.

* **Sources.** The registered checkouts (those `Worktree.Checkouts`
  lists) of, in order: the worktree being mounted, its `fork_origin`
  chain, the worktree whose checkout is the project folder, and the
  project's other worktrees. Checkouts with an unfinished sync
  (`pending`) are skipped. Each one's last-synced manifest gives where a
  file with a hash may be, the same path first; it is only a hint, as is
  the stat cache, whose size (for a path whose cached hash matches) skips
  small files without opening them. None of these checkouts is locked:
  the mount only reads them.
* **Which files.** Files of at least 64 KiB (the source's size), whose
  blob is in PairDB, so a missing blob fails the mount as it does without
  cloning. That is a presence check only: the blob isn't read, since
  inflating it is the cost a clone saves. A clone that hashes to the
  entry's hash has the entry's bytes whatever the stored blob holds, so
  a damaged blob behind a cloned file doesn't fail the mount; it fails
  whatever reads it next (a mount without a source, a merge, blame).
* **No links, either side.** The source is reached from its checkout's
  folder with no-follow folder descriptors, as sync's writeback walks, and
  opened read-only with `O_NOFOLLOW|O_NONBLOCK` (a FIFO doesn't block);
  it must be a regular file. Only that descriptor is handed to the clone.
  The destination is created in the staging folder by the mount's own
  writer, as a written file is.
* **Clone, then prove the clone.** On Linux the destination is created as
  a written file is (`O_EXCL|O_NOFOLLOW`, the umask's permissions, the
  executable bit set or cleared), but open for reading and writing, and
  filled with `FICLONE`; if that fails, the file is removed before the
  blob is written. On macOS `fclonefileat` (with
  `CLONE_NOFOLLOW|CLONE_NOOWNERCOPY`, without `CLONE_ACL`) creates it,
  from a source the mount's user owns and may read, with no user flag (but
  transparent compression and document tracking, which don't change its
  bytes) and no system flag: the clone is the mount's, with the source's
  mode, flags and extended attributes, so only such a source gives one it
  can open and normalize. Those are what the source has at the clone,
  which may differ from what was checked (the source isn't locked, and
  nothing makes the clone call's own check and its copy of the attributes
  atomic). The clone is reopened read-only without following links; if its
  owner may not read it (the source's owner, or root, took the permission
  away in between), its mode is set to `0600` relative to its folder,
  without following a link, and it is reopened. Then, through that
  descriptor, its user flags are cleared (but those two), its owner may
  read and write it, its extended attributes (resource fork included) are
  removed, and its mode and times are set as a written file's. A clone
  made unreadable and immutable, or given a system flag, in between can't
  be normalized (only root can clear a system flag, and an immutable file
  refuses a mode change) or removed, and makes the mount fail, as an entry
  the staging folder can't remove does. Then the destination's bytes are
  read back and must hash to the entry's hash before the file is fsynced
  and kept. Hashing the clone, not the source, is what makes a source
  edited before or during the clone harmless: the bytes in the checkout
  are the bytes checked. A mismatch, or a clone whose metadata can't be
  made a written file's, removes the clone. A test makes the source
  immutable and read-only, or unreadable, or edits it, between the check
  and the clone, and another gives a file the states such a race could
  leave a clone in and checks it is made a written file's, or refused.
* **Several sources.** A file whose clone fails or is rejected is tried
  from its next source (sources on a device that gave up are skipped),
  up to four clone calls, before its blob is written.
* **Fallback.** Any failure reaching or opening the source, of the clone
  call, or of the check writes the blob instead. `EXDEV`, `EOPNOTSUPP`
  and `ENOTSUP` stop cloning from that source's device for the rest of
  the mount (so a file system without reflinks costs one failed call),
  `ENOSYS` stops it for the whole mount, and other errors (`EINVAL`,
  `EACCES`, a mismatch) affect that file only. There is no same-device
  test beforehand: Btrfs clones between subvolumes, whose devices differ.
  Errors on the destination side (it exists, can't be removed after a
  rejected clone, can't be fsynced) fail the mount as writing errors do.
  `PAIRTREE_NO_REFLINK=1` turns cloning off.
* **Crash safety and records.** Unchanged: clones are made, checked and
  fsynced in the staging folder, which a failure removes and a killed
  mount leaves unplaced; nothing about them is recorded. The mount's
  result counts them (`cloned` in `--json`; `files` is still every file).
* **Tests.** A cloner the tests replace covers the logic on any file
  system (a clone that succeeds, sources edited before or during the
  clone, sources that are links, folders or FIFOs, per-device and
  per-file failures, sources in a fork's parent or at another path).
  Linux's `FICLONE` fails with `EOPNOTSUPP` on ext4 and tmpfs, so the
  real fallback runs there. A test that needs real clones skips where the
  file system can't clone unless `PAIRTREE_TEST_COW=1`, which makes it
  fail instead; macOS CI (APFS) sets it, and `PAIRTREE_TEST_COW_DIR`
  points it at a folder on a reflink file system elsewhere.

### Exports: a state's files without a checkout

A checkout is for working in: Pairtree remembers it, syncs it and holds
its worktree's history to what happens there. Sometimes only a state's
files are wanted, for a command to read: a test run that takes a
quarter of an hour must test one state, the one a review saw, while the
checkout goes on changing (found while dog-fooding, #136: the agent
either waited for the run or restarted it after editing).

`pair-tree worktree export DIR [--worktree REF] [--at SEQ]` makes the
folder DIR and writes into it the files of the worktree's state after
record SEQ (default: its head, what the last sync recorded). The
worktree is REF, or the current folder's checkout's. The files are what
a checkout shows: plain files and symbolic links with their modes, a
conflict in its disk form (its other side isn't written; a warning names
each), a submodule as an empty folder (a warning names each). The
folder is **not a checkout**: it has no repository, nothing is linked
or prepared, PairDB keeps no record of it and nothing there is ever
recorded. Removing it is its user's business. It is made for its owner
only (mode 0700 whatever the umask, before any file is written; a
umask that denies even the owner makes the export fail, leaving
nothing): a
checkout's files may be anyone's to read where the checkout is, but an
export often sits in a shared temporary folder.

* **It only ever makes the folder.** DIR must not exist, not even
  empty, and the folder it is made in must: the export creates no
  other folder and writes into none it didn't make, so there is nothing
  of anyone else's for it, or for a failure's clean-up, to touch.
* **Complete or absent.** The files are written into a sibling,
  `.NAME.exporting-RANDOM`, made exclusively, which is renamed to DIR
  at the end by a rename that replaces nothing (if something took the
  name meanwhile, the export fails and leaves it). A failure removes
  the sibling. An export that was killed leaves only the sibling, which
  nothing takes for an export and which doesn't stop the next one. The
  sibling is followed by what it is (a handle held open on it), not by
  its name, and so is the folder it is made in: files are written, the
  sibling renamed and a failure cleaned up through those handles. When
  something else is at the sibling's name at the moment it is to be
  renamed or removed, or the folder it is made in was moved and
  another put at its path, the export fails and touches nothing of the
  other; an export whose path no longer names it is taken away again
  rather than reported. A
  file system that can't rename a folder without replacing is refused
  (no fallback that checks and then renames).
* **Where.** The place is judged with symbolic links resolved (and
  that path is the one written to and printed). It is refused inside
  PairDB (by the folders' identity, since two spellings are one folder
  where the file system ignores case); inside a checkout, whose next
  sync would record the files as changes; and inside any Git
  repository (a working tree, a bare repository, a Git directory) or jj
  repository, checkout or not, which a command run in DIR would find
  around it (its version lookups would describe that repository, and
  its writes change it). So is the place, or a folder above it, where
  a checkout is still recorded though its folder is gone (deleted, not
  unmounted): a later hook or sync would take the export for it. The
  recorded path is compared as the file system would find it: by the
  folder the export is made in, however it is spelled, and by name in
  other letters too where that file system ignores letter case (which
  the export's empty staging folder there shows, before anything is
  written).
* **PairDB is only read.** The commands open it as `serve` does, and
  the engine refuses to export through a handle that can write: a
  PairDB that isn't there isn't made, and the blob guard is taken
  through the read-only handle. A read-only handle never finishes an
  interrupted pull, an automatic one included (it would write, and
  make the remote's lock folder): while a journal exists the export
  refuses, as every reader that takes the guard does.

`pair-tree worktree exec [--worktree REF] [--at SEQ] [--dir DIR]
[--keep] -- COMMAND [ARG...]` exports the state into a new folder under
the system's temporary folder (or DIR, under the same rules), runs
COMMAND there with pair-tree's own input, output and environment, plus
`PAIRTREE_EXEC_WORKTREE` and `PAIRTREE_EXEC_SEQ` and minus the
variables that point Git at a repository or an index (`GIT_DIR` and the
like, as for a prepare script), and removes the folder (unless
`--keep`). Flags after the first word that isn't one are
the command's.

* **The command's group.** The command runs in a process group of its
  own, so that it and what it starts can be signalled together; when
  pair-tree is the terminal's foreground group, the command's group is
  made that instead (it can read the terminal, and the terminal's
  interrupt goes to it), and pair-tree takes the terminal back
  afterwards, also when the command couldn't be started. When pair-tree itself is interrupted or terminated, the
  group is sent SIGTERM, and SIGKILL ten seconds later. When the
  command ends, whatever is left of its group is killed before the
  folder is removed: nothing goes on running in a folder that is gone.
* **Exit status.** The command's own; for a command a signal ended,
  128 plus the signal's number, as a shell reports it, whether or not
  pair-tree sent the signal. pair-tree adds no message.
* **Removing the folder.** Only while it is still the folder made,
  which pair-tree holds open until then (so a folder made later at the
  path is never taken for it, whatever the file system reuses): a command that moved it away and put something else at
  the path finds that left, with a warning. A command that can't be
  started leaves no folder, `--keep` or not, since nothing ran in it.

What it leaves out, and why:

* **No repository.** A command that needs `.git` (a build that asks Git
  for a version) doesn't find one. Making one would mean choosing what
  its HEAD and index say for a state that is no commit; a checkout
  (`worktree mount` of a fork) is the tool for that.
* **No commit.** A commit's files come from Git or jj already (`git
  worktree add`, `git archive`); the export is for states only Pairtree
  has.
* **No linked files, no prepare.** Both are for folders people work
  in, and prepare may be slow or change the files. The command gets
  the recorded files only; ignored files (dependencies fetched into
  the checkout, build output) aren't a state's.
* **Caches.** A tool that keys its cache by path builds from nothing in
  a new temporary folder; `--dir` with a fixed path keeps such caches
  useful between runs.

### jj checkouts

When the project is a jj repository colocated with its Git repository, a
managed checkout is one too, so `jj` works there as it does in the
project. Adopting never runs jj (it writes nothing), and a fork's
worktree mounts like any other: the rule looks at the project folder the
mount clones, not at the worktree.

**Detection.** The project folder must have a `.jj` folder at its top
level (`lstat`; a link doesn't count); without one jj is never run. Then
`jj` must be on `PATH` and `jj --version` at least **0.38.0** (from then
on a repository's config lives outside it, `remotes.<name>.auto-track-bookmarks`
takes revset string patterns, and `jj git init --colocate` refuses a
Git worktree), the worktree must not be one that records gitlinks with a
gitlink in the files its head gives a checkout or in its base commit
(see [Submodules](#submodules)),
and `jj git root` run in the project must name the
project's Git common folder (symlinks resolved), so a stray or
non-colocated `.jj` doesn't count. Nor does a project whose worktree
head holds a top-level `.jj` path (possible only in a PairDB written
before `.jj` was reserved, below), or whose base commit's tree has a
top-level `.jj` entry: jj would take the reserved path for a change.
These checks ignore letter case, as the reservation does. If
any of these fails the checkout is plain Git, with a warning saying why;
a reserved path in its head is then not written, as for Pairtree's
generated folders.

The jj commands run in the project only read: they pass
`--ignore-working-copy`, so Pairtree never snapshots the project's
working copy. jj may still do its own housekeeping there, as any jj
command the user runs would: move an older repository's config out of
`.jj/repo` (once), and note where the repository is for its config
records. All jj commands run with `--no-pager --color=never` and Git's
repository variables removed from the environment, as Git commands are.

**Setup.** After the clone is set up, materialized and linked, and before
it is placed (step `jj`), the mount runs `jj git init --colocate` in the
staging folder, with `--config` overrides for that one command:

* the project's `user.name` and `user.email` (where it has them, below),
  so the working-copy commit jj makes has the right author;
* `remotes."local".auto-track-bookmarks="*"`, unless the project has a
  remote named `local` of its own (then the checkout has no remote for
  the project folder, as above);
* `remotes."NAME".auto-track-bookmarks="~*"` for every other remote of
  the checkout (the project's remotes, its own `local` included; `NAME`
  quoted as a TOML key, since a remote's name may hold dots), so the
  import makes local bookmarks from the project's bookmarks alone: a
  user's setting that tracks `origin` can't move or conflict them at
  init. Later fetches follow the user's config. jj before 0.42 also
  reads the deprecated `git.auto-local-bookmark`, which tracks every
  remote whatever the per-remote patterns say, so for those versions
  `git.auto-local-bookmark=false` is passed too (and jj's deprecation
  warning about it dropped); and
* `revset-aliases."trunk()"="root()"`, so init never evaluates a
  `trunk()` the new repository can't resolve (a user's alias that calls
  one of the project's own aliases, say).

jj imports the clone's Git refs and snapshots the working copy, under
the user's config. The working copy commit `@` is a new,
empty-description commit whose parent is the base commit (`root()` for a
worktree without one, whose `HEAD` is unborn), holding the worktree's
changes against it. jj's snapshot rules apply as in any working copy: a
new file over its `snapshot.max-new-file-size` (1 MiB by default) stays
on disk and in the worktree but out of `@`, and jj's warnings from init
(that one included) become warnings of the mount. Each of the project's
own branches (in a colocated project, its bookmarks), copied as
`local/*`, becomes a local bookmark tracking `NAME@local`, at the
project's position, so a `trunk()` or revset naming the project's
bookmarks means the same in the checkout. `jj git push --remote local`
can hand a bookmark back to the project, as `git push local` can: Git
refuses to update the branch checked out in the project (a colocated
project's `HEAD` is usually detached, with none). The project's other
remotes' remote-tracking branches become untracked remote bookmarks
(`main@origin`). A local branch that `git clone` made for the project's
`HEAD` is left alone: jj imports it as a local bookmark at the project's
position, where its `local/` copy points too, so the two merge into one
tracked bookmark (without a project-folder remote, it is a plain local
bookmark). jj honours `.git/info/exclude`, so
Pairtree's generated folders and linked files are never snapshotted;
`/.jj/` is added to the checkout's info/exclude as well, beside jj's own
`.jj/.gitignore`.

**Config.** Three settings are carried, and nothing else is read:
`user.name`, `user.email` and `revset-aliases."trunk()"`. A setting is
carried when the project has a value for it from any config file or the
environment (`jj config list KEY`, in the project, lists it: jj's
built-in defaults don't count, and a user-level rule scoped to the
project folder does), and the checkout then gets that value (`jj config
get`) in its repository config (`jj config set --repo`), in the staging
folder: jj keys a repository's config by an ID stored in `.jj/repo`, not
by its path, so it survives the rename. Carrying doesn't depend on where
the checkout is placed: repository config overrides the user's, rules
scoped to the checkout's folder included, so the checkout's identity and
`trunk()` are the project's. A later change to the user's own value
doesn't reach a checkout made before it. Values are passed to jj (here
and in `--config`) as TOML basic strings, so quotes and spaces in a name
or a revset survive; a `trunk()` expression is kept verbatim. Then
`trunk()` must resolve in the checkout (`jj --ignore-working-copy log -r
'trunk()'`) without an error or a warning about `trunk()` (jj warns and
falls back to `root()` for a bookmark that doesn't exist; its other
warnings, such as one about the user's own config, don't count). If the carried one doesn't (it may use other
aliases of the project's, or bookmarks the checkout lacks), it is unset
again; if what then applies (the user's own `trunk()`, or jj's default)
doesn't either, the checkout's repository config sets `trunk()` to
`root()`, so jj keeps working there. Each step warns. No other repository
config (signing keys, credentials, aliases) is copied.

**Failure and recovery.** A jj command that fails before placing fails
the mount like any other step there: the staging folder is removed and
nothing is published, so `worktree mount` can be run again. Right after
the rename the mount runs `jj --ignore-working-copy root` in the
checkout, which makes jj note the repository's new place in its config
records, and checks `trunk()` again as above (without a carried one to
unset), since a user's rule scoped to the checkout's folder applies only
there; a failure of either only warns. A crash leaves the staging
folder, as for any mount, and possibly a repository config folder jj
made for it (in the user's jj config folder), which jj 0.43 and later
remove with `jj config gc`. A crash between the rename and that command
leaves jj's record pointing at the staging folder until the next jj
command in the checkout, so a `jj config gc` run in between could take
the checkout's config for an orphan. No PairDB recovery is needed.
Prepare runs after placing, so it sees the jj checkout.

**Sync.** Sync stays Git-based. A top-level `.jj` (any letter case) is
reserved like Pairtree's generated folders, in every project: creating a
worktree (from a commit or the working copy), scanning, `add --force`,
writeback, status, blame and rescues skip it, and `.pairtree/linked`
refuses it, so jj's metadata is never recorded, even where Git would list
it. A sync interrupted before this rule existed is still finished as it
was planned, `.jj` paths included: recovery completes the transaction an
older Pairtree began, which displaced or rescued data depends on, and
the rule holds from the next sync. When jj in the checkout moves Git's
`HEAD` (`jj new`, `jj commit`), the next sync records the commit as it
records any (see [Commits](#commits)).

**Tests.** Tests that need jj skip without it unless
`PAIRTREE_TEST_JJ=1`, which makes them fail instead; the flake's test
check and CI's test jobs set it and have jj. Tests isolate jj's config
(`JJ_CONFIG`, `HOME`, `XDG_CONFIG_HOME`), and a stub `jj` covers the
version check and failures.

### Submodules

A submodule is recorded as a **gitlink** entry at its path: the commit
its repository has checked out (see [Manifest entries](#manifest-entries)).
Its files are the submodule's own history, never the worktree's: nothing
below the path is recorded, written or displaced, and its uncommitted,
untracked and ignored files stay out of PairDB (a submodule's folder can
be adopted as a checkout of its own project for that). Only a project's
direct submodules are recorded; a submodule's own submodules are pinned
by its commit and left to Git.

**Which worktrees.** `worktree.json` says whether a worktree records
gitlinks (`gitlinks: true`). Every worktree created by `worktree create`
or an adopt records them, and a fork records them if its parent does. A
worktree created before gitlinks were recorded keeps the old rule for
good: its submodules are skipped, as nested repositories are, so its logs
replay unchanged and the first sync after an upgrade records nothing new
(nothing is credited to an agent for pointers that were always there). To
record a project's submodules, create a new worktree. A merge between a
worktree that records gitlinks and one that doesn't is refused, and so is
`worktree diff --merge` between them, since one side's missing gitlinks
would read as deletions; a merge base or diff side read from a commit has
its gitlinks only for a worktree that records them.

**Recording.** A worktree created from a commit takes the gitlinks of
its tree. One created from a working copy takes, for each gitlink in the
index, the commit checked out in the submodule's folder if it is
initialized, else the index's commit. A sync looks at the **candidate**
paths: those the checkout's index holds as gitlinks (stage 0, or
unmerged), and those where its last-synced view, or the files the
worktree head gives a checkout (conflicts in their disk form, so a
conflict's gitlink side and gitlinks in a subtree side count), have a
gitlink. It reads each:

* **Initialized:** the path is a folder holding `.git` (a folder or a
  file), and Git, run there with discovery stopped at its parent
  (`GIT_CEILING_DIRECTORIES`), resolves `HEAD` to a commit whose id has
  the length of the checkout's own object format (a SHA-256 submodule in
  a SHA-1 project can't be a gitlink there: it is obstructed, below). Its
  entry is that commit. So a commit made in the submodule, a `git
  checkout` there, or `git submodule update` is an edit of the path
  (`op: write`, gitlink before and after), attributed like any other,
  before anyone runs `git add`. Reading `HEAD` is the only command
  Pairtree runs in a submodule.
* **Uninitialized:** the path is absent or an empty folder, or its `.git`
  doesn't resolve `HEAD` (with a warning), and the index still holds a
  gitlink there. That is never a change: `git submodule deinit`, `rm -rf`
  of the folder, or a submodule never initialized records nothing. The
  entry read is the view's (the last observation), or the worktree's
  where the index holds the worktree's commit at stage 0 (see Awaiting,
  below). A gitlink only staged, never initialized, isn't recorded until
  it is.
* **Removed:** the path is absent or an empty folder, and the index holds
  no gitlink there (`git rm`): a gitlink the view had is deleted.
* Anything else at the path (a file, a link, a folder of files without
  `.git`) is read as ordinary paths when the index holds no gitlink
  there, so a submodule replaced by files is a type change; with a
  gitlink in the index it is **obstructed**: the view's entry is kept,
  with a warning, and so is it for an initialized submodule of the wrong
  object format. An unmerged gitlink in the index (a Git merge in
  progress) is read from the submodule's `HEAD` if it is initialized,
  and is otherwise obstructed.

Nested repositories that are none of these candidates are skipped as
before. Paths below a candidate read as a submodule (initialized,
uninitialized or obstructed) are never scanned or written; a candidate
read as ordinary paths (no gitlink in the index, and no submodule there)
is scanned like any folder, files below it included.

**Awaiting.** A sync never switches, stages, moves or deletes a
submodule in an existing checkout: a live repository and its
uncommitted work stay outside displacement. Where the files the result
gives the checkout (a conflict's in its disk form) have a gitlink the
checkout doesn't show (another checkout's commit in the submodule, a
merge, a revert), or have none, or something else, where the checkout
has an initialized submodule, the sync records everything else as usual
and leaves the path **awaiting**: `synced.manifest` takes the worktree's
entry, and `synced.awaiting` maps the path to the commit the checkout
was last observed to have (`""` for no submodule). The view (`View`)
shows the observation instead of what the result gives, so the stale
submodule is not taken for a local change. The sync's warnings (which
hooks pass on) and `status` name the path, what the checkout has (a
commit, or uninitialized with the index's commit), the commit the
worktree has, or its removal, and the Git commands that reconcile it:
`git -C PATH fetch …` and `git -C PATH checkout --detach OID`, `git
submodule update --init PATH` once the index holds `OID`, or removing
the submodule. Every sync looks again. While a path awaits, **any**
local change there (a third commit, `git rm`, files in its place) is
merged three ways, with the observation as the base, the disk as ours
and the worktree's entry as theirs, never recorded over the worktree's
entry as if the checkout had it:

* the checkout now has what the result gives (the wanted commit, or, for
  a removal, no submodule): the merge takes it, nothing is recorded, and
  the path stops awaiting;
* it moved to a third commit: a `gitlink` conflict; removed or replaced
  by files: a `modify-delete` or `type` conflict;
* uninitialized or obstructed: no change, so it stays awaiting, unless
  the index holds the wanted commit at stage 0 (only then is an
  uninitialized submodule reconciled: `git submodule update --init` would
  otherwise bring back the old one).

A sync whose only change is to what the checkout awaits (it reconciled)
saves the checkout record without appending a batch, as a sync with
nothing to do saves its stat cache; a plain `pair-tree sync`, which
otherwise appends an empty batch when it has nothing to record, does
the same. `status` counts a submodule that
moved away from its observation as a local change, so `watch` syncs for
a reconciliation too; a path still awaiting with the same observation is
nothing to do.

A writeback that would put a file, a link or paths at or below a
candidate's folder that is initialized, obstructed or held as a gitlink
by the index is refused (`ErrCantSync`) as one below a nested repository
is: move or deinit and remove the submodule, then sync. An ordinary file
where the result has a gitlink is removed as any other entry is, and
the path then awaits the submodule. The writeback also checks, right
before each change it makes on disk (a displacement, an install, the
folders it makes on the way, a folder it removes), through the folders
it holds open for that change, that no folder on the way to the path
(below the checkout's top) holds `.git`: a repository that appeared
since the plan (a submodule initialized while the sync ran, or before
an interrupted one is recovered) is never written into or displaced
from. Such an operation is skipped, with a warning, leaving what is
there (a folder to remove stays), and the transaction finishes. Its
displacement slot is checked as ever (anything but `from` there, a save
made after the plan, is rescued), and the checkout's last-synced state
at the path (`synced.manifest`, or `synced.disk` for a conflict's file)
is set to `from` if no run of the operation displaced anything (what is
there now, if it differs, is the person's, for the next sync to
record), else to nothing: the absence is Pairtree's, not a deletion to
record, and `from` is in the store. The worktree's entry there stays a
change the checkout hasn't written, so the next sync refuses it, as a
write below a nested repository, until the repository goes, and then
writes it.

`resolve PATH` records a gitlink conflict as the checkout has it: its
submodule's commit, refused while the submodule is uninitialized or
obstructed (initialize it, or use `--ours` or `--theirs`). `--ours` and
`--theirs` record that side, which the path then awaits if the checkout
has another. A revert restores gitlinks as it restores files, and lists
the checkouts its syncs left awaiting.

**Mount.** A managed mount sets up submodules in the staging folder
(step `submodules`), after the files are materialized and before linked
files are linked. It works from the files the head gives a checkout,
conflicts in their disk form, so a gitlink conflict's ours side is set
up (its theirs side is not), as are gitlinks in a subtree side:

* The clone's index is the base commit's tree with each of those
  gitlinks staged at its commit (replacing a file or the files of a
  folder there), and each of the base's gitlinks they don't have
  removed, so Git's own submodule commands in the checkout aim at the
  recorded commits. A gitlink whose commit id doesn't fit the clone's
  object format refuses the mount before anything is published: no
  checkout could show it.
* Each gitlink's folder is made, empty. Its name is the one the
  checkout's `.gitmodules` gives the path (`submodule.NAME.path`). The
  sources are the project folder's submodule at that path, then the
  worktree's other registered checkouts' (each one an initialized
  submodule there); the first that has the commit is cloned into the
  folder (`git clone --no-checkout`, a local clone: no network), the
  commit fetched from it by id if the clone lacks it, and checked out
  detached. Then `git submodule init` sets its URL in the clone's config
  from `.gitmodules`, the submodule's `origin` is set to that URL, and
  `git submodule absorbgitdirs` moves its repository into the clone's
  `.git/modules/NAME` with relative links, so the rename onto `DIR` keeps
  it working. Its own submodules aren't initialized. Paths are given to
  Git literally (`--literal-pathspecs`). A `.gitmodules` that isn't a
  regular file (a link is never followed) or that Git can't read leaves
  every submodule uninitialized, with one warning; the checkout is
  made all the same.
* A gitlink without a `.gitmodules` entry, whose commit no source has,
  or whose setup fails, is left uninitialized, with a warning naming the
  path and the commit (`git submodule update --init PATH` sets it up
  once the commit is available, since the index holds it). A failed
  setup's leftovers are removed first: the folder is emptied, and
  `.git/modules/NAME` and the `submodule.NAME` section of the clone's
  config are removed if the setup made them. A failure to remove them
  fails the mount, as any failure in staging does (the staging folder
  is removed and nothing is published). The mount goes on otherwise. An
  uninitialized submodule whose index entry is the recorded commit is
  in step with the worktree, so the new checkout awaits nothing.
* A path in `.pairtree/linked` at or below one of those gitlinks is
  skipped with a warning, as a path the checkout already has is.

Adopting still writes nothing. A managed mount of a worktree that records
gitlinks, where the files its head gives a checkout or its base commit
have one, is plain Git with a warning, not a jj checkout: jj doesn't
support submodules. An adopted jj checkout's submodules are read through
Git like any.

**Elsewhere.** `worktree diff` shows a gitlink as Git does (mode
`160000`, `-Subproject commit OLD` and `+Subproject commit NEW`). `blame`
of a submodule's path is refused; paths below it are not recorded. A
`commit` record maps a gitlink the commit changed to the newest edit that
wrote that commit there (see [Commits](#commits)). Garbage collection
reads gitlink entries without marking anything: their commits are Git's
objects, kept by the submodule's repositories. `workspace remove` still
refuses a folder with initialized submodules, whose commits and work may
exist only there.

**Not covered:** files and uncommitted work inside a submodule;
recording or initializing nested submodules; any network fetch;
fast-forwarding a gitlink (two different commits always conflict, even
if one contains the other); jj's own handling of submodules; nested
repositories that aren't submodules; recording the submodules of a
worktree created before gitlinks were recorded.

### Adopting a folder

An adopt (`AdoptFolder`: `pair-tree adopt`, and the agent integrations'
SessionStart) is a create followed by a mount, and two sessions, or a
session and a script, may adopt one folder at once. It runs under the
folder's lock, from start to end:

1. If the folder is a checkout already, another adopt won: it returns that
   checkout (removing a leftover intent, below).
2. Otherwise it writes an **intent**, `adopt/<folder-key>.json`, with the
   folder and the ID of the worktree it is about to record, then creates
   the worktree with that ID from the working copy, mounts it
   (`--existing-checkout`), and removes the intent.

An explicit `worktree mount --existing-checkout` takes the folder's lock
too, so nothing else can make the folder a checkout meanwhile, and a lost
race records nothing. An adopt interrupted between the create and the
mount leaves its intent for the next one, which first fsyncs `adopt/` (the
interrupted write may not have) and then finishes it with the same
worktree, if that was published and is still as its create left it. A
worktree that was never published has its folder, if any, removed (no one
reads a folder without `worktree.json`), and the adopt starts afresh with
a new ID, so no ID is ever used twice. The mount checks that under the worktree's lock: no owner, no
checkout, no pending owner event, no revert holding it, and no records (a
merge into it would have moved its head past the folder's files). A
worktree taken up in any of these ways, or that belongs to another project
now, is left as it is, with a warning, and the adopt starts afresh with a
new intent. Nothing is ever deleted: reusing rather than removing the
worktree means an adopt never has to prove that no one refers to a
published worktree (a merge may name it as its source). An adopt
interrupted after registering the checkout leaves only its intent: the
next adopt, or SessionStart in the checkout (which looks for the intent's
file), fsyncs the folders the registration renamed into and then removes
it. The same happens when an explicit mount made the folder a checkout
of another worktree after an adopt was interrupted: then the intent's
worktree, if it was never published, has its folder removed, and if it
was, it is left as it is (settling neither checks nor changes it:
something may have attached or mounted it since) with a warning.

Scripts (a login script that adopts a list of folders, say) run `pair-tree
adopt DIR` every time: once the folder is a checkout it changes nothing,
says so, and exits 0. `pair-tree adopt --check DIR` (`AdoptStatus`) is
the dry run: it reads `worktree.json` files and `adopt/` without a lock,
creating nothing (not even PairDB), and exits 0 if `DIR` itself is a
checkout and 3 if it isn't (1 if `DIR` isn't a folder), saying whether
an adopt's intent is there (one is running, or was interrupted). An
adopt of a folder that is a checkout already says so before it reads the
repository, so it succeeds even while Git can't. It reads instead of asking `status`, which may release stale
leases. Two separate steps, `worktree create --from-working-copy` then
`worktree mount --existing-checkout`, aren't safe for this: interrupted
between them, they leave a worktree no checkout has, and the next run
records another; and two runs at once each record one.

**Records.** `checkouts/<id>.json` holds the checkout's path (absolute,
symlinks resolved), worktree, kind (`managed` or `adopted`), last-synced
state (`synced`: the worktree's sequence and manifest, and its
conflicts' disk entries) and `pending`
(`null` outside a sync). `worktree.json`'s `checkouts` lists each checkout's
ID and path, and is the record of which checkouts exist: a mount writes the
checkout record first and publishes it by adding it to the list, under the
checkout's, worktree's and project's locks. A record no worktree lists is a
mount that never finished, and is ignored. So the locks for every checkout
of a worktree are computed from `worktree.json`, and re-read under the
worktree's lock; and finding the checkout at a folder reads only
`worktree.json` files. A folder can be only one checkout. A worktree with
unresolved conflicts is mounted with them in their disk form. Adopting a
folder writes nothing, so its record leaves the worktree's conflicts out:
its first sync takes them for the worktree's changes and writes them,
keeping (as above) any file of the folder's own in the way, which is never
taken for a resolution.

### Workspaces: a folder per agent session

A checkout belongs to one thread, and a thread records one live agent
session at a time (see [Session leases](#session-leases)): a second
session started in the same folder isn't recorded, and since files alone
can't say which agent wrote what, its edits are credited to the bound
session's agent or to the person. Agents working in parallel each need a
folder of their own. A **workspace** is that folder: another working copy
of the project's repository (a jj workspace in a colocated jj
repository, else a Git worktree), adopted as a checkout, so the first
agent session there records it in a thread of its own.

```
pair-tree workspace add [NAME] [--dir DIR] [--revision REV] [--git] [--fork]
pair-tree workspace remove NAME|DIR [--force]
```

**Add.** `workspace add` runs in a folder of the repository (any of its
working copies). It prints the new folder's absolute path on stdout and
nothing else, so `cd "$(pair-tree workspace add)"` works; the next step
(start the agent there) and any warnings go to stderr; `--json` gives
`path`, `name`, `vcs` (`jj` or `git`), `base`, `worktree`, `checkout`,
`resumed` and `warnings`.

* **Folder.** By default `<parent>/<base>-<NAME>`, beside the
  repository's **main** working copy (the first entry of `git worktree
  list --porcelain`), so
  adding from `../repo-2` makes `../repo-3`, not `../repo-2-3`. `NAME`
  matches `[a-z0-9][a-z0-9._-]*` (a valid jj workspace name, and the
  same on a file system that ignores case), and isn't `default`. Without
  `NAME`, it is the lowest number from 2 up that nothing takes: not an
  existing folder at `<parent>/<base>-<N>`, nor a Git worktree
  registered there, nor a pending record of that folder (below), nor a
  jj workspace's name. `--dir` names the folder instead; with it, `NAME`
  defaults to the folder's name (refused if that isn't a valid name or
  a jj workspace has it: then name it). The folder must not exist. Nothing
  about the place goes in `.pairtree/settings.json`, which is committed.
* **Which kind.** A colocated jj repository (the checks of
  [jj checkouts](#jj-checkouts): a top-level `.jj` folder, `jj` on
  `PATH`, `jj git root` naming the Git common folder) gets a jj workspace,
  which needs jj **0.46.0** or later: from then on `jj workspace add
  --colocate` makes a Git worktree for it, which Pairtree, being
  Git-based, needs (an older jj makes a workspace without `.git`). Pairtree
  runs `jj workspace add --colocate --name NAME -r BASE DIR` in the
  folder `add` runs in; `--colocate` is explicit so a user's
  `git.colocate = false` can't make a workspace Pairtree can't adopt.
  This snapshots that folder's working copy, as any jj command run there
  does (jj refuses `--ignore-working-copy` for it). A jj repository with
  jj missing or older, or one that fails the checks, is refused with the
  reason, naming the alternatives: upgrade jj, pass `--git`, or `thread
  fork` and `worktree mount` (a managed checkout, which needs jj 0.38).
  A plain Git repository, or `--git`, gets `git worktree add --detach DIR
  BASE` (detached, so no branch is checked out twice). Git worktrees of a
  jj repository don't get jj state: jj doesn't work there.
* **Base.** jj: the parent of the working-copy commit `@` (`@-`), not `@`
  itself, which the source session keeps rewriting; Git: `HEAD`.
  `--revision REV` picks another. It is resolved to one commit ID before
  anything is written; `@-` with several parents, the root commit and an
  unborn `HEAD` are refused (pass `--revision`). Uncommitted changes in
  the source folder are **not** carried: they are another session's work
  in progress. If there are any, stderr says they stayed behind (to start
  from an exact in-progress state, fork the thread and mount its
  worktree).
* **The worktree.** The folder is adopted as `pair-tree adopt` does, so
  its worktree is recorded from its working copy (the base commit's tree)
  and is detached: the first agent session started there makes its
  thread, through the integrations' usual SessionStart. With `--fork`
  it is instead owned by a fork of the current thread from the start
  (below). `.pairtree/linked` and `prepare` aren't run.

**Fork.** `workspace add --fork` starts the new folder's session from
the current thread's conversation: a new thread F that copies the
conversation of T, the owner of the checkout around the folder `add`
runs in, and owns the workspace's worktree W. It is refused, before
anything is written, if that folder isn't a checkout, its worktree has
no owner, or T is reverting or being deleted. stdout is still only the
folder; `--json` adds `thread` (F) and `forked_from` (T and the event).

* **What F is.** F copies T's events up to its last one, numbered as
  they were, hidden ones and reverts included, as `thread fork` does,
  with `parent` naming T and that event, and T's title marked as a
  fork. W is not a fork of a worktree: it is recorded from the folder,
  the base commit's tree (no `fork_origin`: its start isn't a state of
  T's worktree, and merges with T's worktrees find their base through
  the base commit, which is in T's history). W's start is the base
  commit's tree read from Git's objects, as `worktree create REV`
  records it, not the folder's files: whatever differs in the folder
  when it is adopted (an edit made meanwhile, a file Git converts on
  checkout) is a local change its first sync records. In the copies the source
  checkout's worktree WT stands for W at sequence 0 (`forkEvents` with
  WT mapped to W), so reverting F to an event before the fork point
  rewinds its conversation and leaves W at its start, as for any fork,
  wherever the copies show WT owned by T. A revert of F to an event
  where they don't (before T attached WT, or while T had it detached)
  detaches W and leaves its files, as a revert does with any worktree
  attached after its target. T's other worktrees aren't forked: the copies keep them as history
  without heads, as a shared fork's copies do, and stderr names them
  (`thread fork` and `worktree mount` fork them). If the copies don't
  show W owned, an `attach` of W at sequence 0 follows them.
* **Uncommitted edits.** They stay in T's folder, as for any workspace:
  W starts at the base commit (`--revision`, jj's `@-`, or Git's
  `HEAD`). A `system` event after the copies says so: it names the
  base commit, the folder, and the paths where T's folder differed from
  the base commit when F was planned (tracked files changed, staged or
  not, and untracked files Git doesn't ignore; at most 50 listed, then
  how many more), or that it didn't. For a fork that starts from the
  exact in-progress state, `thread fork` and `worktree mount` make a
  managed checkout, whose first session gets the conversation too
  (see [Forking a thread](#forking-a-thread)).
* **Order.** Under the folder's lock, as every add: step 1 also plans
  the fork. Holding `ThreadLocks(T)` (taken in turn, as an adopt takes a
  create's sets; the set is worked out from the source checkout, so
  `WithLocks` takes it again if WT changed owner meanwhile), it checks
  again that the source checkout is still registered, of WT, owned by T,
  and T is settled (`CheckThreadSettled`), else refuses; syncs T's
  checkouts as `thread fork` does (a sync that fails, while T's agent's
  tool runs say, leaves that checkout's unsynced edits out, with a
  warning); pins T's last event; works out the copies and the `system`
  event; picks the IDs of F, W and the events' batch B; and writes the
  record with them: `fork` = `from` (T), `from_worktree` (WT), `at`,
  `thread` (F), `worktree` (W), `batch` (B), `title` (F's), and
  `events`, the batch in full. The record holds the whole of F, so a
  retry builds the same F even if T is renamed or deleted meanwhile.
  Step 2 makes the workspace as before. Then F is written, under F's
  lock, **log first**: batch B is appended to F's `events.jsonl` (a
  retry that finds the batch there makes the log durable instead, as
  `EventRecordedHeld` does), and only then `thread.json`, which
  publishes F: every reader, appends and deletes included, takes a
  thread folder without it for no thread, so F is never seen without its
  conversation and nothing else can write to its log before. Step 3
  adopts the folder with W's ID, recorded from the base commit, and F as
  its owner in W's first `worktree.json`, so W is never published
  detached, and no session can bind to it before F's conversation is
  there. **While the record exists, `thread delete F` refuses**, naming
  the add (finish it, or cancel it): delete looks for an add record
  whose fork names F under F's lock, and the record is written before F
  exists and removed only after W is published, so F can't be deleted
  between its publication and W's, nor deleted and then written again
  by a retry. Steps for tests: `workspace-fork-plan`,
  `workspace-fork-events`, `workspace-fork-thread`, then the adopt's.
* **Sessions.** The first agent session started in the folder binds to
  W's owner, F, through the integrations' usual SessionStart (no claim:
  F owns the checkout), and, as the first session bound to a fork, gets
  F's conversation as context (see [Forking a thread](#forking-a-thread)).
  F is waiting for its conversation (no `user` message since the fork
  point), so that session continues it; a later new conversation there
  (`/clear`, say) is a thread of its own from its first prompt (see [New
  conversations](#new-conversations)). A
  SessionStart that finds, at the folder it starts in or a folder above
  it, the record of an add with a fork waits for that add (it takes the
  folder's lock) before it looks for a checkout or adopts anything, even
  where `adopt` is off, so a session started early never binds to a
  checkout around the new folder nor adopts it as a detached worktree;
  if the record is still there once it has the lock (the add stopped),
  the session isn't recorded, and its warning says to run the add again.
  `pair-tree adopt` and `worktree mount --existing-checkout` refuse such
  a folder too, naming the add.
* **Retries.** A retry runs the record's plan: F is written as above
  where it is missing (batch B only if the log lacks it; `thread.json`
  only if missing, else its `parent` must be the record's). An adopt's
  intent reuses W's ID (a W left unpublished is
  created again with that ID, owned by F; a published one must be owned
  by F, with no checkout and no records, as the add left it), and a
  checkout found at the folder must be W's (only the add adopts it);
  while the record exists, attaching or detaching W and reverting F are
  refused too, so W stays F's (and a retry checks it is). F's `thread.json`, found there, and its log are made
  durable before W is created. A retry without `--fork` of an add that
  began with it, or with `--fork` of one that didn't, is refused, like a
  contradicting `--revision`; so is an unnamed `workspace add --fork`
  while an add with a fork of the repository is unfinished, naming the
  command that finishes it. An add with a fork that can't remove its
  record fails (the record would keep the folder's sessions waiting),
  so it is run again.
* **Cancel.** `workspace remove --force` of an unfinished add with a
  fork removes F's folder, under the folder's and F's locks, only while
  F is unpublished (no `thread.json`): nothing but the add has seen or
  written it, whatever its log holds; that removal is repeatable, and
  happens before the record is removed or turned into a remove's. A
  published F is left as it is, with W if W was published (owned by F,
  with or without a checkout): F's conversation may be in use, and a
  warning names `pair-tree thread delete F`. The cancel never deletes
  a published thread. It also removes the folder's adopt intent when
  that names W (with W's folder while W is unpublished, under W's
  lock), so the same add can run again; an intent naming another
  worktree isn't the add's and stays. An add run again whose fork's W is
  published with no intent (a cancel that removed it, then stopped or
  was refused) resumes W as if the intent were there.
* **Remove.** Removing the finished workspace is unchanged: F and W
  stay as history (`thread show F`, blame), and the remove refuses while
  a session holds a live lease on F, as for any owner. `thread delete F`
  frees them.

Add runs under the new folder's lock (`FolderLock`), the lock adopts
take, so an agent session started in the folder early waits for it and
then finds the checkout. Its steps:

1. Read the folder's record, `workspaces/<folder-key>.json`. Without
   one, resolve the base and write it (`op: add`, the folder, the main
   working copy, `name`, `vcs`, `base`, `time`, and with `--fork` the
   fork's plan: see Fork, above); the folder must not exist then, nor
   be registered with jj or Git, as listed again under the lock. A new
   add never cleans up a registration.
2. Unless it is there already: save `phase: creating`, create the
   workspace with jj or Git, write a new token to the file
   `pairtree-workspace` in the Git registration they made (the
   administrative folder the folder's `.git` file names; Git ignores
   files it doesn't know there), then save `phase: created` with the
   registration (`git_dir`) and the token (`git_dir_id`). jj and Git
   register the folder and create it before they finish checking its
   files out, so a folder found in `creating` may be half made.
3. With `--fork`, write F (see Fork, above). Adopt the folder
   (`AdoptFolder`'s steps, under the lock already held, with its own
   intent; with `--fork`, W's ID and F as its owner).
4. Remove the record.

An add interrupted after step 1 leaves its record. Running `workspace add
NAME` (or `--dir DIR`) again finishes it: for a generated name, stderr
names the folder before step 1. A record found in step 1 decides: its
kind, base, name and repository are used (the source may have moved on
since), and an explicit `NAME`, `--revision` or `--git`, or a run from
another repository, that contradicts it is refused. It may run from any
working copy of the repository: a `--revision` is resolved as the add
resolved its base (jj's revsets for a jj add, Git's revisions for a Git
add, even in a jj repository), and jj runs in the folder the command
runs in if that is a jj workspace, else (a Git worktree of the
repository, where jj doesn't work) in the main working copy. Then it goes by what is there:

* nothing at the folder: what jj or Git still lists for it is removed
  only if the add can prove it made it, and only while nothing is at
  the path. In `phase: created` that is the Git registration it
  recorded, holding its token (or left aside by a cleanup that
  stopped), and `jj --ignore-working-copy workspace forget NAME` if jj
  lists `NAME` with that root while that Git registration, which jj
  made with the workspace and removes when it forgets it, still holds
  the token (a workspace made again under the name has another); never
  a registration Git has locked. In `phase: creating`
  jj or Git may have registered the folder before the add stopped, but
  so may anyone since, and nothing tells them apart: if anything
  registers the path, the retry is refused, naming it and how to drop
  it (`git worktree prune`, `jj workspace forget NAME`), and a cancel
  (`workspace remove --force`) leaves it, with a warning. Before
  `creating` the add made nothing. A registration it removes is
  renamed aside as remove's step 4 does, then deleted only if
  nothing is at the path still (a registration of a folder that is
  there is that folder's, and is moved back); it never touches a working
  tree. Then step 2 runs;
* a folder that became a checkout (adopted by this add before it
  stopped): the adopt's intent, if left, is settled and the record
  removed;
* a folder in `phase: created` that jj or Git lists as the workspace:
  it is adopted;
* a folder in `phase: creating`: refused, as it may be half checked out;
* any other folder: refused. `workspace remove --force DIR` cancels a
  pending add. The folder is removed, as below, only with proof that
  the add made it: the record is in `phase: created`, the folder's `.git`
  file names the recorded registration, which still holds the recorded
  token, and, in jj, jj lists `NAME` with that root. Otherwise (`phase:
  creating` included: whatever is there may be half made by the add, or
  made by someone else since) the folder and its registrations are left
  as they are, the record is removed, and a warning names the commands
  that remove the folder if it is the add's (`git worktree remove
  --force DIR`, or `jj workspace forget NAME` and deleting it). Then
  `add` again.

While an add's record is in `phase: creating`, adopting the folder
(`pair-tree adopt`, `worktree mount --existing-checkout`, an agent's
SessionStart) is refused, naming the cancel; in `phase: created` the
folder is whole, and the add's lock keeps a SessionStart waiting until
the add has adopted it.

A folder that exists, or is a checkout (even one whose folder is
gone), or a path Git registers a worktree at, without a record is
refused: only an add's own leftovers are cleaned up, and a registration
Git has locked never is. A folder that exists without a record is refused: it
may be another session's folder (an existing workspace made by hand is
adopted with `pair-tree adopt DIR`). A failed add leaves the folder as it
is; nothing removes it but `workspace remove`. A repository whose main
working copy is bare is refused (there is no main folder to put
workspaces beside, nor a stable project folder: see
[Project](#project-what-you-give-the-agent)).

**Remove.** `workspace remove` takes the workspace's `NAME` (in a jj
repository, the root of the jj workspace of that name; else the folder
`workspace add NAME` makes by default) or its folder (`add` names the
folder in its hint when the name wouldn't find it). It removes the folder and its
jj or Git registration and unregisters the checkout, keeping the
recorded history: the worktree, its owner thread, blame and `thread
show` are unchanged, and gc keeps marking them (deleting the thread
first frees them). It works on any linked jj workspace or Git worktree
of the project, made by `add` or by hand, and on a pending add (above).

It never removes the repository's main working copy, a managed checkout,
a folder that isn't a linked jj workspace or Git worktree of the
project, the folder the command runs in (or one around it), or a folder
another registered checkout is inside (a checkout mounted or adopted
there by hand: unregister or move it first), or a worktree of a
repository whose main working copy is bare (it is its own project
folder there, which the recorded worktrees would lose). Under the
folder's lock and the checkout's owner thread's locks (`ThreadLocks`,
which cover the checkout and its worktree; the worktree's, if
detached) and its project's lock, after releasing stale leases, it refuses, even with
`--force`:

* a live session bound to the owner thread (end it, or `pair-tree
  session release`);
* an open tool window, or a capture, on the owner thread;
* an unfinished revert or delete of the owner thread, or a revert
  reserving the worktree;
* an unfinished sync, or saves rescued but not recorded: a sync settles
  them (`pair-tree sync DIR`);
* a Git worktree Git has locked (`git worktree unlock` first): Git
  wouldn't remove its registration.

and, unless `--force`:

* local changes not synced yet, or a `HEAD` moved since the last sync
  (commits not recorded): `pair-tree sync DIR [--agent NAME]` records
  them. Remove doesn't sync itself, which would credit an agent's edits
  to the person;
* unresolved conflicts, or work on a conflicted path not recorded;
* changes the repository hasn't committed (`git status --porcelain
  --untracked-files=all` isn't empty; in a jj workspace that is a
  non-empty `@` too, or a file jj didn't snapshot; files in a nested
  repository show as its folder), and a `HEAD` that nothing outside the
  folder keeps: no ref of the main working copy (a `refs/worktree/` ref
  of the workspace goes with it) contains it, nor, in a jj workspace,
  jj's history (an ancestor of its visible heads: a commit made with
  Git there and not imported isn't);
* files Git ignores (`git status --ignored=matching`: local settings
  such as `.env`, build output), which neither Pairtree nor jj or Git
  keeps: they are listed, and `--force` deletes them;
* saves to conflicted paths that no sync records, kept in rescue slots
  marked `kept` (see [Merge policy](#merge-policy));
* checked-out submodules (a gitlink whose folder has a `.git`): their
  commits and work may exist only in this folder, which Pairtree skips
  and Git's own checks don't see once the folder is deleted. The status
  check above runs with `--ignore-submodules=none` too, so a submodule's
  `ignore` setting doesn't hide its changes.

Neither check counts what Pairtree, jj or Git keep for themselves: the
generated folders of `.pairtree/` (`IsGenerated`: staging, rescued and
displaced slots, conflicts, managed checkouts' folder, which holds no
registered checkout by the rule above), the remove's own token file in
`.pairtree/staging/`, and, in a jj workspace, `.jj/`.

With `--force`, stderr names what was dropped. Then, each step saving
its `phase` in the record before the next begins:

1. Pick `token`, a new ID; write and fsync the token file
   `.pairtree/staging/remove-<token>` in the folder (a generated folder,
   never recorded), which tells the folder from any made at its path
   later. No symbolic link is followed, here or wherever the token is
   looked for or `staged` deleted: a `.pairtree` or
   `.pairtree/staging` that isn't a folder refuses the remove, a token
   reached through a link (or past a file) doesn't count, and deleting
   removes links, never what they point at. Then write the record `workspaces/<folder-key>.json` (`op:
   remove`, the folder, the main working copy, `name`, `vcs`,
   `checkout`, `worktree`, `token`, `git_dir` (the Git administrative
   folder the folder's `.git` file names, into which the token is first
   written as `pairtree-workspace`, durably, unless it holds an add's
   already: `git_dir_id` is the token it holds), and `staged`, the hidden sibling
   `.<base>.pairtree-removed-<token>`). A token file without a record
   (the remove stopped between them) is a stray file in a generated
   folder, which a fresh remove ignores.
2. If the worktree's project names the folder as its root (a project
   recorded from a linked worktree before projects were rooted at the
   main working copy), move the root to the main working copy, when it
   is a folder of the project (else a warning says to adopt or create
   from one before mounting), so managed checkouts still mount; a
   retry does it again if needed. Then unregister the checkout: drop it from `worktree.json`'s `checkouts`
   first (from then on no sync, merge, revert or SessionStart finds it,
   and gc never sees a listed checkout without its record), then delete
   `checkouts/<id>.json` and any adopt intent of the folder (a retry
   that finds the checkout unlisted but the phase not yet saved deletes
   them). Phase `unlisted`.
3. Release every lock but the folder's.
4. Save `phase: forgetting` (from here jj and Git may no longer know
   the folder), then remove the registration, only while the folder holding the token is
   at the path (so the registration is the folder's, never one made at
   the path since): in jj, `jj --ignore-working-copy workspace forget
   NAME`, run in the main working copy, if jj lists `NAME` with that root
   (jj 0.46 then removes the Git worktree too: the administrative folder
   and the folder's `.git` file, never its other files; it snapshots
   nothing); then the Git registration recorded in step 1, if it is still
   there: Pairtree renames it aside first, to
   `worktrees/.pairtree-aside-<op>-<name>` (a place derived from its name
   and the operation, `op` being the remove's token, or the add's
   `git_dir_id` for an add's cleanup, so a retry finds it and knows where
   it came from, and what another operation left aside never stands in
   its way), so the folder it
   checks can't change under it; then deletes it (renamed first to
   `worktrees/.pairtree-delete-<op>-<name>`, so a retry finishes the
   deletion without the files that proved it) if it holds
   `git_dir_id` and still registers the path (compared with the
   symbolic links of both resolved, as far as they exist), as `git worktree prune`
   would for a worktree that is gone (unless Git has locked it since:
   then the remove stops, refused, until it is unlocked), and else
   moves it back with a
   rename that never replaces (if a registration took its name
   meanwhile, it stays aside and a warning names it). A registration
   made at the path later, even under the same name, lacks the token, so
   it is never deleted. A retry that finds a registration aside settles
   it the same way before anything else. What older versions left aside
   at `worktrees/.pairtree-forget-<name>` is deleted the same way if it
   is the one meant (an interrupted try of this removal), else left:
   nothing serializes removes of different folders, so it may be
   another removal's, in flight. Other operations' asides are never
   touched. None of this touches a working
   tree, and it is never a broad `prune`. jj gives a workspace no
   identity but its name: a name is unique, so `NAME` at that root is
   this one unless someone forgets it and adds another of the same name
   and root in the moment between Pairtree's listing and its forget; jj
   would then remove that one's registration (its Git administrative
   folder and `.git` link), never its files. Each part is skipped if
   already done, so a retry in `forgetting` finishes it. Phase
   `forgotten`.
5. Rename the folder to `staged`, with a rename that never replaces,
   then check the token is in `staged` (else the folder was replaced
   between the check and the rename: it is moved back, and the remove
   ends with a warning). Phase `staged`. (A retry before the phase is
   saved that finds `staged` holding the token knows the rename ran:
   whatever is at the folder's path now is someone else's.)
6. Check, holding every worktree's lock, that no checkout is
   registered inside the folder's path or `staged` (a mount or an
   adopt registers under its worktree's lock and refuses a folder
   inside one whose remove record exists, so whichever comes second
   refuses; registering inside a folder named as a staged one,
   `.<base>.pairtree-removed-<token>`, is always refused). Then delete
   `staged` through folder descriptors opened
   without following links, from its parent down: the token is checked
   in the very folders being emptied, and deleted last, so a retry
   after a stop still knows it. A folder at the staging path without the
   token is someone else's and is left, with a warning, unless it is
   only the empty folders a deletion stopped after the token left.
7. Remove the record.

A remove interrupted after step 1 is finished by running `workspace
remove` again, which goes by the phase. Before phase `unlisted`, it
first checks again, as a new remove does and with its own `--force`,
everything above (Git's lock included), before step 2 changes anything, if the folder still
holds the token; a folder at the path without it is someone else's,
and the remove ends with a warning, its checkout left registered; a
folder deleted meanwhile has nothing left to check, so its checkout is
unregistered (refused only while a session, a tool or a sync is
live there) and the record removed with a warning naming what jj or Git
may still register. A remove that began with `--force`, or that a
retry continued with `--force`, is finished only with `--force`. Every run checks again that no registered checkout is inside
the folder (or `staged`). Before `staged`, it goes on only if `staged`
holds the token or the token is still in the folder; it checks again
what jj or Git hasn't committed, and ignored files, with its own
`--force`, while Git can still open the folder; once jj and Git no
longer know it (after step 4's forget), that can't be checked, so only
`--force` finishes it (stderr says what was dropped); a
folder at the path without the token (or none, and no `staged`) is
someone else's, or gone: it is left alone, with any registration, and
the record removed with a warning. `workspace remove NAME` finds the
folder by jj's registration first (even when the folder is staged or
gone), then the default folder, then an unfinished record of that name
for the repository (a `--dir` workspace jj no longer lists). From `staged`, it deletes `staged`
whatever is left in it, if it holds the token.

It also refuses a jj workspace (a folder with `.jj`) when jj can't
list the repository's workspaces (jj missing, too old, or failing):
jj's registration would be left behind. And it refuses, even with
`--force`, a workspace whose worktree's project is the workspace
folder's own (a linked worktree of a repository without remotes
recorded before linked worktrees shared their main's project): the
project would be left without a folder to mount from.
While a remove's record exists, adopting the folder (`pair-tree adopt`,
`worktree mount --existing-checkout`, an agent's SessionStart) and
`workspace add` of it are refused, naming `workspace remove`; sync,
merge and revert need the checkout, which is unregistered in the same
locked step that checks, or rechecks, it.

## Merging worktrees

`pair-tree worktree diff DEST --merge SRC` previews and
`pair-tree worktree merge SRC --into DEST` applies, with the
[merge policy](#merge-policy). A merge takes the locks of both worktrees' checkouts
and both worktrees, and their owner threads (with `ThreadLocks` of an
owner that has tool windows open, as a sync needs), in the global order,
and syncs every one of those checkouts first, as the person (or agent)
the merge is attributed to. It merges recorded states only, and the
writeback to `DEST`'s checkouts meets no local changes. As in a revert,
a checkout that can't be synced (its folder is gone, an agent's tool is
running) doesn't stop the merge: it keeps its files, and its next sync
records them and merges them with the worktree's; the merge reports it.

It refuses while either worktree has a conflict entry (see
[Conflicts](#conflicts)), or is reserved by an unfinished revert, or has
an owner thread being reverted or deleted. The design first named only
`DEST` here; a reserved `SRC` is refused too, because its checkouts can't
be synced while the revert holds it, and its head may be halfway through
being restored. If `SRC`'s head is already an ancestor of `DEST`'s head,
there is nothing to merge, and nothing is recorded, whatever conflicts
are open (this is checked first). The `included` lists are merged as a
union, written after the batch; since that case writes them too, running
a merge stopped between the two again finishes it.

The preview, `worktree diff DEST --merge SRC`, takes no locks, syncs
nothing and writes nothing but blobs: it merges the recorded heads as the
merge would and shows `DEST`'s head against the result, conflicts in
their disk form, and lists the conflicts and the base. Like the merge, it
checks ancestry before conflicts: an `SRC` already in `DEST`'s history
previews as nothing to merge, whatever conflicts are open.

### Merge base

States form a DAG. A worktree at sequence `n` has its sequence `n-1` as a
parent. Its first state has its fork origin as a parent (worktree and
sequence). A `merge` record also has the integrated source state as a
parent. The merge base is:

1. the most recent common ancestor of the two heads, newest by time when
   several qualify; otherwise
2. for worktrees of the same project, the tree of `git merge-base` of their
   base commits; otherwise
3. empty, so every path both sides have is an add/add.

In detail: a state's ancestors are, in each worktree they reach, every
sequence up to the highest one reached, so the common ancestors are, per
worktree both reach, every state up to the lower of the two. Of each
worktree's newest common ancestor, those that are an ancestor of another
are dropped; of the rest (several after criss-cross merges), the newest
by time wins, then the higher sequence, then the lower worktree ID. A
state's time is its record's, and state 0's is the worktree's creation.
A base state's conflict entries are taken in their disk form (the marker
file, or ours), the files both sides went on from. For (2), the
repositories tried are the worktrees' checkouts, the folders they were
recorded from and the project's folder, those with full history first:
the first that holds both commits answers, except that a shallow clone
showing no common ancestor may only have lost it, so the next is tried.
If none holds both, or only shallow ones do and none shows a common
ancestor, the base is empty, with a warning.

A merge record stays in the log when a revert later undoes the merge's
edits, so, as with Git, merging the same source again doesn't bring the
reverted changes back: its base is the state the reverted merge
integrated.

### Recording a merge

Applying a merge appends, in one batch, the merged paths as `merge` edits
(writes and deletes, each with `src`, the source head), the conflicts as
`conflict` edits, and a `merge` record naming the source head, all
attributed to the person or agent who merges and to `DEST`'s owner
thread. The one batch makes the merge atomic: a crash leaves it recorded
whole or not at all, and the writeback to `DEST`'s checkouts that follows
is an ordinary sync, which the next sync finishes if it is interrupted. The record is written even when there are conflicts: their sides are
kept in the conflict entries until resolved, so nothing from the source is
lost. A later merge from the same source uses that state as its base.

## Deleting

`pair-tree thread delete T --force` deletes the thread and the worktrees it
owns. A worktree that another surviving worktree names as its fork origin or
as a merge source, directly or through other tombstoned worktrees, is
**tombstoned** instead: hidden from lists, its log kept
so that merge bases and blame still work. It is removed once no live worktree
reaches it. Deleting removes no blobs: `pair-tree gc` removes the ones
nothing references any more (see [Garbage collection](#garbage-collection)).

* The edges are `fork_origin` in `worktree.json` and the `src` of merge
  records and merge edits in `edits.jsonl`. Reachability starts from every
  worktree that is neither tombstoned nor the thread's.
* A delete also removes earlier tombstones that nothing reaches any more.
* The checkouts of the deleted and tombstoned worktrees stop being
  checkouts (their worktrees no longer list them, and their records go),
  but their folders are left on disk as they are: a checkout may be the
  person's own project folder, or hold changes no sync recorded.
* The delete holds the locks of every checkout of the thread's worktrees,
  those worktrees and the old tombstones it removes, and the thread. A fork
  or merge holds its source worktree's lock, so no new edge to a worktree
  being deleted can appear.
* It refuses while one of those checkouts has an interrupted sync
  (`pending`) or rescued saves no sync has recorded (a kept slot, which no
  sync records, doesn't count): unregistering it would lose the plan that
  puts its files right. Sync it first.
* An interrupted delete is finished by running it again; until then,
  every other command that would change the thread (append, attach,
  detach, archive) refuses. It first writes `delete.json`, listing the worktrees it removes; then for each worktree
  it deletes the checkouts' records before writing the worktree without
  them (a tombstone loses its owner in that write); then removes each
  listed worktree's folder, and last the thread's. A folder is removed by
  renaming it to a temporary name next to it and then deleting that, and a
  removal of the same name finishes a leftover first.
* Without `--force` it prints what would go and changes nothing.
* A committed [handover](#new-conversations) naming the thread, as
  either end, is finished first (by a forced delete; a preview writes
  nothing), so neither thread's events are lost.
* A worktree another thread handed over (a handover's `detach` in a
  surviving thread's log, or a committed handover from one) holds that
  thread's history: deleting the thread that owns it now tombstones it
  instead of deleting it, so the old thread can still be forked from
  before its handover.
* A tombstone that a surviving thread's events name at a head (a
  `heads` entry, or `worktree` with `head`) stays while that thread
  does: a pull brings in a [remote tombstone](#remote-tombstones) for
  exactly those events, and a fork `--at` or a revert reads that state.
  (A worktree the deleted thread owns is still judged by the rules
  above: this keeps tombstones, it doesn't make them.)
* The thread's guest edits in other threads' worktrees stay there (see
  [Guest checkouts](#guest-checkouts)). It refuses while a guest window
  of another session is open on a checkout of a worktree it deletes.

## Garbage collection

`pair-tree gc` deletes the blobs nothing references. It deletes no
history: worktrees, tombstones included, stay until `thread delete` removes
them, and gc never touches a checkout's folder.

**Roots.** A blob is kept when one of these names it:

* every published worktree (one with `worktree.json`), live, detached or
  tombstoned: every entry of `start.json`, and the `before` and `after` of
  every edit in every complete batch of `edits.jsonl` (merge and commit
  records name no blobs);
* every checkout a published worktree lists: its last-synced manifest and
  disk entries (`synced.manifest`, `synced.disk`); its pending sync's
  `synced` and each operation's `from` and `to` (recovery reads `to`, and a
  `from` can be a merged local version no edit records); and the hashes in
  its stat cache, since a cache hit reuses a hash without storing the blob
  again (a file under a conflict is hashed and cached but not recorded
  until it is resolved).

A conflict entry names its `merged` blob and every side, a `tree` side
every entry in it. A gitlink entry (or side) names no blob: its commit
is a Git object, and `synced.awaiting` holds only commit ids. Nothing else names a blob: `head.json` is derived from
`start.json` and the log, and events, `turn.json`, `revert.json`,
`delete.json`, `rename.json`, sessions, adopt intents and the commit files
hold none. Rescue, displacement and conflict slots are files in a
checkout's `.pairtree/`, not blobs: the sync that records a rescued save
stores its blob then. An unpublished worktree folder (a create or fork
that died before writing `worktree.json`), a checkout record no worktree
lists (a mount that died before registering it) and a folder an
interrupted removal left (`RemoveTreeTemp`) are read by nothing, so their
blobs go.

**The blob guard.** A writer stores a blob (or finds it already stored,
which writes nothing) before it appends the record that names it, and a
sync may reuse a cached hash without storing anything. Every such writer
holds the [blob guard](#locks) shared from before its first blob until the
record naming it is durable: its lock set holds it, and a create takes it
before it reads its files. A sync that saves a stat cache commits its
blobs first, even when it records nothing, so a cache never names a blob
that isn't durable. Commands that read blobs outside a lock set
(`blame`, `worktree diff`, `thread search` with `wrote:`) hold it until
their last read, printing included, so a concurrent delete and gc can't
take a blob from under them. Storing a blob needs a lock set that holds
the guard: the store refuses one that doesn't. `worktree diff` stores
nothing: the blobs it makes (a base commit's files, a merge preview's
results) stay in memory.
So while gc holds the guard exclusive, nothing is between storing (or
reusing) a blob and publishing the record that names it, and what gc reads
is the whole truth. A writer that dies releases its lock; what it left is
either a root (a pending sync, a published worktree) or garbage.

`pair-tree` binaries from before the guard don't take it: run gc only once
none of them is running (restart a long-running `watch` after upgrading).

**Steps.**

1. **Mark**, without the exclusive guard: read every root, streaming each
   log's complete batches into a set of hashes, and remember for each log
   the offset after the last batch read and its last sequence, and for each
   checkout record its identity (device, inode, size, modification and
   change times, from the file it decoded). Marks only grow: a blob marked
   here stays marked even if what named it is deleted before step 3, and
   is collected by the next gc.
2. **Lock**: take the guard exclusive, waiting up to `--wait` (default
   30s). Past it, gc fails as busy, having deleted nothing.
3. **Catch up**, under the guard: list `worktrees/` again; read a new
   published worktree in full, and read every other `worktree.json` again,
   so the checkouts each lists now are known; read each log on from the
   offset step 1 remembered, applying it to the state step 1 replayed (a
   log now shorter is damage); read a checkout record that is newly listed,
   or whose identity changed or was within the racy margin of its read.
   Then list `blobs/`. A marked blob that isn't there is either damage or
   was named only by something deleted since step 1 (and collected by
   another gc): if there is any, gc marks again from scratch, still under
   the guard, and that mark replaces step 1's. A missing blob the current
   roots name is then damage, unless only a stat cache names it (see
   Damage). The blobs not marked are the candidates (with `--grace DUR`,
   only those modified longer than `DUR` ago; the default is 0).
4. **Make the state durable**: fsync `worktrees/`, `checkouts/` and every
   worktree folder. A writer that died after a rename and before its
   folder's fsync (a delete's removal, a replaced checkout record) could
   otherwise lose that rename to a power loss, bringing back a reference
   to a blob gc deleted.
5. **Sweep**, under the guard: unlink every candidate, and the temporary
   files in `blobs/` (no writer can be storing one), then fsync each
   shard folder that changed. Empty shard folders stay.

gc writes nothing but those deletions, so a gc interrupted anywhere leaves
a valid store, and the next one finishes the job. The exclusive part reads
only what changed since step 1 (a log that grew from where step 1 stopped,
applied to the state step 1 replayed), the worktree documents and the
blob listing, so writers usually wait briefly; its time still grows with the
number of blobs (the listing) and of worktrees, and a missing blob makes
it mark everything again. Marking streams the logs and never
decompresses a blob.

**Damage.** gc deletes nothing unless it knows every root:

* It refuses on a damaged log (`ErrLogCorrupt`, a record that doesn't
  parse, a sequence gap, an unknown record kind, an invalid hash, an edit
  that doesn't apply to `start.json` and the records before it, as a
  replay applies it), on a `head.json` at the log's end that differs from
  that replay (its sequence or its manifest), on a checkout two
  worktrees list, on an entry of `worktrees/` named like a
  worktree that isn't a folder (a link would be followed by every other
  reader), on an unreadable `worktree.json`, on a published worktree whose
  `start.json` is missing, unreadable or without a manifest (a null one
  included), and on a
  listed checkout record that is unreadable, names another checkout or
  worktree, or is missing while its owner thread has no `delete.json` (an
  interrupted delete removes checkout records before the worktree stops
  listing them).
* It refuses when a blob that a log, a `start.json` or a checkout's synced
  or pending state names is missing, and lists each with what names it.
* A missing blob that only a stat cache names is a warning: a sync takes
  a cache hit whose blob is missing as a miss, and stores the file again.
* A worktree folder without `worktree.json` is an unpublished create or
  fork only if nothing shows it had history: a create or fork writes no
  `edits.jsonl` and no `head.json` past sequence 0 before `worktree.json`,
  and a removal renames the folder away first. So gc refuses on such a
  folder that has an `edits.jsonl`, a `head.json` past sequence 0, or
  that a published worktree's fork origin, a merge's source or a listed
  checkout names.
* A torn tail is not damage: its batch was never published. A log cut
  short at a batch boundary, or gone, reads as a valid shorter log, so gc
  checks it against what else knows its length: it refuses when the
  worktree's `head.json` has a larger offset or sequence, when a checkout
  of the worktree was synced past its last sequence (a pending sync's
  sequence doesn't count: its batch may never have been appended), or
  when a fork origin or a merge's source names a sequence past it. A new
  worktree with no log, and nothing naming a sequence in it, is fine.
* A file in `blobs/` that is neither a shard, a blob nor a temporary file
  is a warning, and is left alone.
* A worktree or checkout record that disappears while step 1 reads it (a
  concurrent delete) is skipped; step 3 decides.

**Output.** `pair-tree gc` prints the worktrees (and tombstones) and
checkouts it read, the pending syncs, the blobs in the store, referenced
and removed, with their sizes on disk, the temporary files removed, missing
blobs, warnings, and how long it held the guard. `--dry-run` runs step 1
and lists `blobs/`: it takes no exclusive lock and deletes nothing, so its
numbers are an estimate. gc exits 1 on a refusal or when busy.

## Remotes

A **remote** is a place outside PairDB that holds a copy of its history,
so the same person can carry their threads and worktrees between machines,
and so that a later service can share them. `pair-tree remote push`
publishes local history to a remote; `pair-tree remote pull` brings the
remote's history into the local PairDB. A remote is a PairDB remote, not a
Git remote: it holds threads, worktrees and blobs, never commits.

A remote is a **folder** (`pair-tree remote add NAME DIR`): any folder,
on this machine or on a shared or network file system; or a **Google
Cloud Storage bucket**, or a prefix in one (`pair-tree remote add NAME
gs://BUCKET[/PREFIX]`). Later kinds (an artifact repository, the
project's Git host) implement the same small [storage
interface](#remote-storage-interface), so the replication model below
doesn't depend on the backend.

### What replicates

A remote holds what history needs, in a form that names no local folder:

* **Blobs**, by their SHA-256.
* **Worktrees**: `start.json`; every complete batch of `edits.jsonl`
  (edits, merge records, commit records); and the portable fields `project`,
  `source`, `rev`, `base_commit`, `fork_origin`, `gitlinks`, `created`,
  `owner`, `included` and `reverts` ([undoing guest
  edits](#undoing-guest-edits)).
* **Threads**: every complete batch of `events.jsonl`, and the portable
  fields `title`, `parent`, `archived`, `epoch`, `created` and `shares`.
* **Projects**: every complete batch of `commit-aliases.jsonl` (it can't be
  rebuilt), and `identity_kind` and `identity`, from which the project ID
  is derived, so two machines that record clones of one Git remote agree
  on both from the start. The identity is published only when it names a
  network location (a URL with a host, other than `file:`, or
  `host:path` with a plain host name, not a drive letter, and not Git's
  `TRANSPORT::ADDRESS`); a project identified by its folder, or by a Git remote that
  is a local path (`origin` set to `../mirror.git` is stored as an absolute
  path), publishes its `identity_kind` only. A project pulled without its
  identity (one published since, as `host:path` identities were not at
  first) takes the remote's when that identity, of its kind, derives its
  ID: its document then has it (so a push never publishes it gone), and
  the pull writes it into the local project, its only field a pull
  changes (a pull with nothing else to bring still does). While a machine
  running an older binary, which publishes no `host:path` identity,
  shares the remote, its push can publish such a project's document
  without it, and the next push of a newer machine publishes it again:
  one more document change, nothing lost (an identity only says what
  the ID was derived from), until that machine is upgraded.

Nothing else leaves the machine: checkout records and a worktree's list of
checkouts, `guests.json`, a project's `root`, `remotes` and `created`, a
worktree's `repo`, sessions and leases, claims, `turn.json`, locks, stat
caches, `head.json`, `commits.jsonl` and `commits-index.json` (rebuilt from
the logs), intents (`revert.json`, `delete.json`, `rename.json`, adopt and
workspace records), a worktree's `pending_event` and `reserved_by`, and
what a local delete did: `tombstone`, and the owner a delete cleared (a
tombstoned worktree publishes and takes no `owner`; see Pull). A checkout
ID inside a commit record is kept as it is: on another machine it names no
checkout, and nothing reads it there.

Ownership and revert epochs replicate as fields of the worktree and the
thread, published together with the history they belong to (below), so
another machine never sees a revert's events without its edits, its epoch
or its detaches.

### Objects

A remote is a set of **objects**, each written once and never changed
(keys are slash-separated segments of `[a-z0-9_.-]`); only a [remote
gc](#remote-garbage-collection) removes a payload, and only one no
generation can name any more, and only a
[compaction](#compacting-the-generations) removes a generation, and only
behind a checkpoint that holds what it said:

```
format.json                   {"format":1}
blobs/<sha256>                a blob, zlib-compressed as PairDB stores it
w/<worktree-id>/start         the worktree's start.json
w/<worktree-id>/b/<batch-id>  one batch of edits.jsonl
t/<thread-id>/b/<batch-id>    one batch of events.jsonl
p/<project-id>/aliases/b/<batch-id>   one batch of commit-aliases.jsonl
gen/<000000000001>            generation 1, 2, 3…: the commit points
ckpt/<000000000042>           the remote's state at compaction generation
                              42 (Compacting the generations)
rehome/<000000000009>/<key>   where a payload key lives once generation 9
                              retired it (Remote garbage collection)
```

A **batch object** is `{"batch":ID,"records":[…]}`: the batch's record
lines, byte for byte, without the closing `batch_end` line (its `start` is an
offset in one machine's file). Batch IDs are random, so two machines
uploading batches never collide. A batch object is named by its ID, not its
position: a log's order lives in the generations.

A **generation** says what changed on the remote, and is the only object
whose name two writers compete for:

```json
{"format":1,"gen":7,"prev":"<sha256 of generation 6's bytes>","time":"…",
 "logs":{"w/wt_…":{"from":12,"batches":[{"id":"b_…","sha256":"…"}]},
         "t/thread_…":{"from":30,"batches":[…]}},
 "docs":{"w/wt_…":{…portable fields…},"t/thread_…":{…},"p/proj_…":{…}},
 "starts":{"wt_…":"<sha256 of the start object>"}}
```

* `logs` extends each named log: `from` is the number of batches it had
  before this generation (0 for a new log), and `batches` the ones it
  appends, in order, with the SHA-256 of each batch object. A log's batches
  are counted, not its records' `seq`, since a sync with nothing to record
  appends an empty batch.
* `docs` gives the new portable fields of each thread, worktree and project
  that changed, whole. A worktree appears in `docs` and `starts` the first
  time it is published.
* The **remote's state at generation n** is generations 1 to n applied in
  order: for each log, its list of batch IDs (and their digests), and the
  latest document of each object. Heads are derived from it: nothing on
  the remote is a mutable head.
* A generation of **format 2** may also carry `deleted` ([Deleting on a
  remote](#deleting-on-a-remote)) and `retire` ([Remote garbage
  collection](#remote-garbage-collection)); a generation carrying either
  has `"format":2`, every other one stays format 1, and `format.json`
  stays `{"format":1}`. A version that knows only format 1 refuses a
  format-2 generation (as it refuses any generation it can't read), so
  it can neither pull nor push past the first one: it can't miss a
  delete or name a retired key. Generation numbers are still taken with
  one create-if-absent, so an older version's push in flight loses its
  number to a format-2 generation and refuses. Once a view holds
  format-2 state its cache moves from `view.json` to `view-2.json` (the
  old file is removed), so an older version, finding no cache, reads the
  generations from the first one and stops at the format-2 one.
* A generation of **format 3** is a compaction generation ([Compacting
  the generations](#compacting-the-generations)): it carries `compact`
  and nothing else. Older versions refuse it the same way, and the first
  one on a remote is its **fence**: no generation up to it is ever
  removed, so an older version always finds it. A view that has passed a
  fence is cached in `view-3.json` (the other two files are removed).
* A generation of **format 4** is a delete that tombstones a worktree
  or leaves a kept thread's parent deleted (`tombstoned`, [Remote
  tombstones](#remote-tombstones)), or a compaction generation after
  the first such delete. Older versions refuse it, and a view past the
  first one is cached in `view-4.json` (the other three removed).
* A generation of **format 5** is a published project join (`join`,
  [Publishing a join](#publishing-a-join)), or a compaction generation
  after the first one. Older versions refuse it, and a view past the
  first one is cached in `view-5.json` (the other four removed).

A writer uploads everything a generation names (blobs before the batches
and start objects that name them) and then **creates** the next generation's
object, which only succeeds if no one has. That one create-if-absent makes
the whole change visible at once, however many logs it touches, and orders
any two writers. Objects a writer uploaded and no generation names (it
lost the race, or stopped) are harmless: nothing reads them.

### The receipt

Each machine keeps, per remote, a **receipt**: two generations (number
and digest each), the one it has **pulled to** (`gen`: everything the
remote held then is here, or was deleted here) and the one it has **read
to** (`read`, the same when absent; `remotes/<name>/view.json` caches the
remote's state there), and, for every object it has exchanged, each
portable field's **agreed value**, the one both sides last held. The
remote's generations say what the remote holds, not what this machine
accepted, so the receipt is saved (whole replacement) after every push and pull, last. Portable
fields merge three ways against it: a field changed on one side only takes
that side's value; changed on both to different values, it is a conflict.
Losing the receipt costs no history: the view is read again from
generation 1 (or the newest checkpoint), logs compare as usual, and a field that differs is a
conflict until one side is changed to match. The receipt also records the
`op` of the pull that saved it (see Divergence).

Having read a generation is not having pulled everything in it: a [pulled
selection](#pull-selections) brings in part of it, and push reads
generations it doesn't pull. So the receipt stores no position per object.
How far each object is pulled is derived from what this machine holds:
the remote's state at the generation read to, PairDB's logs and documents,
and the agreed values. An object is **behind** the remote when

* its remote log isn't a prefix of the local one: the remote has batches
  this machine lacks (or the two diverged, which is
  [Divergence](#divergence));
* its remote portable fields differ from the agreed ones, or no agreed
  value is recorded for it (after a receipt was lost, or for an object
  both sides made with the same ID, as a project): pulling it records
  one, whether or not the fields differ;
* or the remote has it and this machine never had it: no local object and
  no agreed value. An object with an agreed value that is gone here was
  deleted here, and stays skipped (Pull, Local deletes).

Everything a generation changed and a pull left out stays behind by these
rules, so a later pull of it, or a whole pull, still brings it in, after a
lost cache or an interrupted pull too. Only a whole pull moves `gen` (to
the generation it read), and a push moves it to its own generation when
it was at the one before; a selected pull, and a push on top of
generations not pulled, move only `read`. So `gen` keeps its meaning for
an older version of Pairtree opening the same PairDB: it reads the
generations after `gen` again and pulls what they changed, finding done
what is done (it drops `read` when it saves the receipt, which costs this
version only a longer read). An interrupted push is the exception: an
older version settles an intent only when it is the generation after
`gen`, and drops any other, forgetting which published fields were this
machine's. So before an older version opens the PairDB, finish every
remote's interrupted push and pull with this one: `pair-tree remote pull
NAME` on each remote settles both (a push refuses while a pull's journal
waits).

### Push

`pair-tree remote push [NAME] --all` publishes every thread, worktree and
project; `--project`, `--thread` and `--worktree` publish a selection
instead, closed over what it refers to ([Push
selections](#push-selections)). The steps are the same; a selection limits
steps 2 and 3 to the objects it publishes.

1. **Read the remote**: the generations after the receipt's, checking each
   one's `prev` against the previous one's bytes (a mismatch means the
   remote's history changed, and push refuses). The receipt's own
   generation must still be there with the same bytes, cache or not (push,
   pull and status check it), or, once a
   [compaction](#compacting-the-generations) removed it, be the one the
   newest checkpoint's history gives for its number, so a folder replaced
   by another remote isn't taken for this one. With a selection, push also brings the [ownership
   index](#pull-selections) up to the last generation.
2. **Snapshot**, holding the blob guard exclusive (gc's lock: no lock set
   is held anywhere, so no operation is half done): every published
   thread, worktree and project document, and every complete batch of
   every log by its ID, digest, record count and offsets (its records are
   read again when a step needs them: [Staging](#staging), Memory). It
   refuses, naming them, when a thread has an
   unfinished revert, delete or rename, or a worktree a pending owner event
   or a reservation: finish those first. Then it releases the guard and
   takes it shared, so gc can't delete the blobs it reads; a delete and a
   gc may have run between the two holds, so a blob it can't read refuses
   push, writing nothing, and says to run it again. With a selection, the
   publication is computed from this snapshot, and only its objects are
   checked: a thread with an unfinished revert elsewhere doesn't stop it.
3. **Compare**. Push refuses, naming them, while anything it must not
   publish over is [behind](#the-receipt) the remote: "the remote has
   history this machine hasn't pulled: run `pair-tree remote pull`
   first". For `--all` that is any object (every thread, worktree and
   project the remote has, deleted-here ones aside); for a selection, any
   object of the publication, and any root the same selection would have
   in a pull ([Pull selections](#pull-selections): a selected project's
   worktrees the remote has, their owners and historical owners). What
   the remote changed elsewhere, another project's history, doesn't stop
   it. Then each published log must extend the remote's: the same batch
   IDs with the same digests in the same order up to the remote's end
   (else it diverged, and push refuses). The batches after the remote's
   end are the ones to publish. A document whose portable fields differ
   from the remote's is published whole. An object the remote deleted is
   never published again ([Deleting on a remote](#deleting-on-a-remote)).
   Push then saves the receipt's
   `read` at the generation it read (agreed values unchanged), so the
   generation it creates is the next after the receipt's `read`.
4. **Upload** the blobs the new batches and start objects name (skipping
   those the remote has), then the start objects and the batch objects,
   each at its key's location in the generation read (its key, or
   `rehome/…` once a gc retired it: [Remote garbage
   collection](#remote-garbage-collection)).
   Each of the two phases runs `--jobs` transfers at a time (16 by
   default), each object's bytes made only when it is sent, so no more
   than that many are held at once; the second phase starts once every
   blob is on the remote, and step 5 once every object is. The first
   upload that fails cancels the others in flight and stops the push,
   naming the object, before it saves an intent; a rerun skips what
   arrived.
5. **Save the intent**, `remotes/<name>/push-pending.json`: the exact
   bytes of the generation it is about to create.
6. **Create** the next generation. If another machine created it first,
   push removes the intent and refuses: run it again (it reads the new
   generation, and refuses as in step 3 if it concerns what it
   publishes). A create that succeeded behind a checkpoint made since
   counts as lost too ([Compacting the
   generations](#compacting-the-generations), Writers).
7. **Save the receipt**: the new generation as `read` (and as `gen` if
   `gen` was the one before it), and each published field's value as
   agreed; then remove the intent.

An interrupted push changed nothing locally but the intent. The next push
or pull of that remote settles the intent first (after fsyncing its
folder): if the receipt is already past it, it is dropped; else the
receipt's own generation must still be on the remote with the same bytes
(else it refuses, as in step 1). If a checkpoint is past the intent's
number, its history decides: the intent's generation was created if the
digest it gives for that number is the intent's bytes', and otherwise
another machine took the number. Else, if the remote lacks the intent's
generation but holds every object it names (batch and start objects with
their digests, and the blobs they name), the generation is created now
with the same bytes (it reads them `--jobs` at a time); if some are
missing, the intent is dropped and a fresh push uploads them. If the remote then holds those bytes at that
number, the receipt records it as this machine's own, its fields agreed,
before anything is compared. So a field changed here after the interruption is a local
change, not one the remote made. If another machine took the number, the
intent is dropped. Objects already uploaded are not sent again.

### Push selections

A selection publishes part of PairDB, so threads it doesn't need stay on
this machine:

```
pair-tree remote push [NAME] --project[=REF]   a project: REF is its ID, or a folder in a
                                               clone of it; a bare --project is the
                                               project of the folder push runs in
pair-tree remote push [NAME] --thread T
pair-tree remote push [NAME] --worktree W
```

The three can be repeated and combined: the publication is the union of
what each selects. `--all` stands alone. A bare `--project` takes no
value from the next word, so `--project proj_…` is refused with a hint to
write `--project=proj_…`.

**Roots.** What each selects before references are followed:

* **A project**: its document and its alias log, every worktree of the
  project that isn't tombstoned here, and every thread that owns one of
  those worktrees or whose events ever recorded one as owned (a `heads`
  key, an attach or a detach with a `head`). A worktree's earlier
  conversations, which handed it over ([New
  conversations](#new-conversations)), are its history. A thread that
  only shares one (a shared fork) isn't a root, nor is a fork whose
  copied events name one without a `head` (`thread fork` copies those
  without a claim on the worktree); either comes in only through a
  reference, below.
* **A thread**: itself, the worktrees it owns, and those in its `shares`.
* **A worktree**: itself.

**Whole objects.** Every object in the publication is published as
`--all` would publish it: its document when its portable fields differ
from the remote's, its start object when the remote lacks it, and every
complete batch of its log past the remote's end, never a part of them. A
project that comes in by reference publishes its document only: its alias
log goes with a project root or `--all`.

**References.** The publication is closed over what its new parts (the
documents, start objects and batches it publishes) refer to. A reference
is **covered** when the publication includes the object it names, or the
remote holds the same history of it: the remote has the object, its log
there is a prefix of this machine's or extends it (the same batch IDs and
digests as far as both go, and for a worktree the same start digest),
and, for a reference to a position (a worktree's sequence, a thread's
event number), the records the two logs share reach it. A remote log that
extends this machine's is a target behind here (another machine added to
it): the history the reference names is on the remote all the same, and
the target doesn't join. A target whose two logs diverged (or a split
against another remote cut it here) never covers anything: it joins the
publication, and push then refuses it as diverged (step 3). An
uncovered reference adds the object it names to the publication, whose own
new parts are then checked in turn, until nothing more joins:

* **Replay**, what pull needs to accept and replay a worktree: its
  `project` and `fork_origin`, and its records' `src` and merge `base`
  state.
* **Ownership**, so that no machine sees an owner without the events that
  set it, or those events without the owner. An **ownership change** is an
  attach or detach event with a `head` (handovers included), or a revert
  event's `detached` entry; it ties its thread and the worktree it names.
  Ownership changes not yet on the remote (in a thread's events past its
  common prefix with the remote's, or all of them for a thread the remote
  lacks) tie both ways, whether or not the remote holds either object: a
  worktree in the publication brings every thread with such a change
  naming it (so a local `A → B → C`, or `A → B → A`, brings `B` too), and
  a thread brings every worktree its own such changes name, and a
  handover's other thread (`from`, `to`). A worktree whose published
  `owner` differs from the remote's also brings both owners.
* **Credits**: an edit's or merge record's `thread` at its `event` (the
  thread itself when it names none), guest edits included; a thread's
  `parent` at its event.
* **Reverts**: an edit a revert wrote (`origin: revert` without `undo`)
  in worktree `W` at sequence `s` names its thread at the revert event
  that recorded it: the thread's first `revert` event whose `heads` give
  `W` at `s` or later (else, as when the revert isn't recorded yet, the
  thread's last event). So restored files never travel without the
  revert event and the `epoch` that hide the reverted turn.
* **Numbered heads**: an event's `heads`, and its `worktree` at `head`,
  since a revert restores them.
* **Commit aliases**, when the alias log is published: a span's worktree,
  up to the commit record that binds it (the same commit, path and
  sequence), which may come after the edit it names.

What stays an ID: a revert's `left` and `guests` lists, an event's
`worktree` without a `head` (a fork's copies of its parent's attaches and
detaches; they are no ownership change either), a thread's `shares`, and
a reference to an
object that is gone here (a credit to a thread `thread delete` removed):
on another machine they may name nothing, as a deleted thread's credits
read here. A replay reference to an object that is gone here is damage,
and push refuses.

**Projects stay apart.** A worktree a reference would add whose project
is neither a selected project nor the project of a root worktree refuses
the push before anything is uploaded, naming the chain of references that
reached it (`w/wt_q ← heads of t/thread_s event 12 ← credit in w/wt_p seq
40`): a session of one project that edited another as a guest is credited
there, and its own events name its project's worktrees. Add that project
or worktree to the selection to publish it. Threads belong to no project,
and credits bring them freely. `--all` publishes everything and needs no
such check. On a [restricted remote](#restricted-remotes) threads belong
to projects too, and `--all` is everything the list allows.

**What published history promises.** Every reference in published
history is covered on the remote, except those that stay IDs. This
replaces "a push publishes every log at once" in
[Divergence](#divergence): a split meets references only into objects the
remote holds, at positions it holds, so a published record still never
refers to a local-only part.

**Checks.** Steps 2 and 3 of push concern only the objects in the
publication: an unfinished operation or a diverged log elsewhere doesn't
stop a selection. Nor does history the remote has and this machine
hasn't pulled, unless it is the publication's or the selection's roots'
(step 3): a remote shared by several projects takes one project's push
whatever the others pushed since.

**On the remote** nothing marks a partial push: a generation names only
what changed, so one from a selection names fewer logs and documents, and
every machine reads it as any other. `--all` and selections interleave
freely, and an interrupted push's intent is finished as it was saved,
whatever the next push selects. The receipt is unchanged: an object's
agreed fields are recorded when it is exchanged, and a push updates them
only for the objects of its publication. `remote status` tells **local
only** (the remote has never held the object: a private thread, or one not
pushed yet) from **ahead** (on the remote, with changes here to push),
from **behind**, from **deleted here** (the receipt agreed on it, and it
is gone here) and from **deleted on the remote** (a generation deleted
it, and a copy is here).

**Pull** brings in everything the remote holds, or a selection of it
([Pull selections](#pull-selections)). A remote written by selections
holds closed history, so pull's checks pass, and a reference that stayed
an ID may name nothing here.

**After a split** (`pull --fork`) the forks are new objects. A project
selection includes them, since they keep their project; a thread or
worktree selection names them, as pull lists them.

`--dry-run` and `--json` list the objects a selection publishes, each with
what brought it in (a root, or the reference and where it was), and any
refusal.

### Pull

`pair-tree remote pull [NAME]` reads the generations after the
receipt's and brings in every object that is [behind](#the-receipt) the
remote at the last of them (or, with a selection, those [Pull
selections](#pull-selections) choose), as one transaction:

1. **Download**, holding no PairDB lock: the new generations (checking
   their `prev`), then the batch objects, start objects and blobs the
   objects it brings in name that PairDB lacks, `--jobs` at a time (16 by
   default), each from its location and streamed into the remote's [staging
   folder](#staging) and verified before it is used; the first that fails
   cancels the others and stops the pull, writing nothing but staged
   objects. What an earlier attempt staged isn't downloaded again. An
   object missing from its location is one a remote gc removed after the
   generations read, if a later generation moved its key (a pull that
   read the remote long ago, before a delete): pull reads on, and plans
   again from there (at most three times); otherwise it is damage
   ([Remote garbage collection](#remote-garbage-collection), Stale
   readers).
2. **Plan**, holding the blob guard **exclusive**: no lock set, hook, sync,
   watch iteration or gc runs meanwhile, and commands that read blobs wait.
   * **Logs.** For each log of an object it brings in, the local log must
     be a prefix of the remote's (same batch IDs and digests): the remote's
     batches after it are appended. A local log that is longer but agrees
     up to the remote's end has batches to push, and is left. Anything else
     is a divergence; a project's alias log that diverged is combined
     instead ([Diverged commit aliases](#diverged-commit-aliases)).
   * **Fields** merge three ways against the receipt.
   * **Local deletes.** An object the receipt lists but that is gone locally
     (`thread delete` removed it) is skipped, its later changes too, unless
     something pulled refers to it: a worktree's owner, fork origin, merge
     source or merge base. Then it is imported again whole, as a new object,
     from the remote's state (not only the new generations): its start
     object, every batch and the blobs they name, and, transitively, what
     it refers to that is missing too. Pull downloads those (step 1 again,
     with the guard released) and plans afresh.
     A worktree tombstoned here takes its log but keeps `tombstone` and no
     owner. A local delete doesn't reach the remote: `remote delete`
     publishes one ([Deleting on a remote](#deleting-on-a-remote)).
   * **Deleted on the remote.** An object a generation deleted is gone
     from the remote's state: pull never brings it in, and a copy of it
     here stays as it is (see Deleting on a remote).
   * **Busy.** Pull refuses when a thread it affects (one whose log or
     fields change, or the current or new owner of a worktree whose log or
     fields change) has an open turn, tool windows, running subagents, a
     tool that may still be writing (a suspect) or a capture in progress
     (what `turn.json` holds: one holding only settled calls or stopped
     subagents isn't busy), a session holding a live lease, or
     an unfinished revert, delete or rename; when any session's tool window
     or joined guest checkout names a checkout of a worktree it changes;
     and when such a worktree has a pending owner event, a reservation, or
     a checkout with an unfinished sync. Hooks' syncs and recorded heads
     never move under a running tool.
   * **Checks.** Every blob the new records and start objects name is now
     in PairDB or downloaded (a blob found locally at download time may
     have been collected since: then pull stops, writing nothing, and says
     to run it again). The result replays: each changed worktree's edits
     apply to its state, and every owner, fork origin, merge source and
     merge base it holds names a thread or worktree PairDB will have, at a
     sequence it has.

   Any divergence (without `--fork`), conflict (without `--ours` or
   `--theirs`), busy object or failed check refuses the whole pull,
   writing nothing, and names the IDs (and fields); see
   [Divergence](#divergence) and [Conflicting fields](#conflicting-fields).
3. **Stage and store.** Make the staging folder durable: every batch and
   start the journal will name is a staged object (the plan stages those
   it makes itself, a split's forks and rewrites and a combined alias
   log's re-encoded batches, as it makes them). Then move the staged
   blobs the plan needs into `blobs/` (durable before the journal names
   records that need them).
4. **Write the journal**, `remotes/pull-pending.json`: the remote, the
   generation it pulls to, and the whole plan, naming each new batch and
   start object by its ID and digest (the staged object holding it), so
   finishing it needs neither the remote nor anything but PairDB. It is
   written and fsynced like any document.
5. **Apply**: write `start.json` of each new worktree; append each log's
   new batches in order, each with its own batch ID and records; write the
   merged fields, a new worktree's `worktree.json` and a new thread's
   `thread.json` last, as a create does (a new project gets a `project.json`
   with no `root`).
6. **Make it durable**: fsync every log it appended to and its folder
   (`Log.Sync`), as sync's recovery does for a batch it finds; then save
   the receipt and remove the journal, and then the staging folder. Blobs
   the plan found already in PairDB are fsynced with those it stored
   (step 3), since a writer that died may have left one not yet durable.

**An interrupted pull** leaves the journal. While it exists, every command
that takes PairDB's locks or the blob guard (every lock set, hook, sync,
watch, gc, blame, diff, push) refuses with "an interrupted remote pull: run
`pair-tree remote pull`" (hooks deny the tool and say so, also for a
session not bound, which takes no other lock, when the tool starts in
a checkout or names a path in one: seeing a journal, it takes the blob
guard alone, so it waits for a pull still running and finishes an
automatic one's journal, as any lock set does, and a journal still
there when the wait runs out denies the tool too); an automatic
pull's journal is finished instead by whatever meets it while taking
its locks holding no other ([Automatic push and
pull](#automatic-push-and-pull)). The next `remote
pull` from the remote the journal names finishes it first, holding the
guard exclusive and that remote's lock. A pull from any other remote
refuses, naming the remote to pull ("an interrupted pull from X must be
finished first: run `pair-tree remote pull X`"): a pull asked of one
remote, a restricted one above all, never applies what another remote's
pull planned, an `--apply-deletes` included. Whose journal it is is
decided under those locks, so a pull another process starts meanwhile
is never finished by mistake; an automatic pull's journal of another
remote is finished, as every command does. The same holds for the
[join](#publishing-a-join) a pull started applying: only a pull from
the remote whose join it is, or `pair-tree project join`, finishes it,
and that too is decided under the join's locks, whichever projects the
pull is about to join (another remote's pull may have started a join of
the same two since the pull looked).
With several remotes and none named, `remote pull` says which remote's
pull is waiting. A journal whose receipt is already saved (its generation
and digest, or a later one) was applied whole, and a crash undid its
removal: it is removed (after fsyncing the receipt's folder), not
applied again over later writes; recovery compares the journal with the
receipt's `read`. (Push and a pull with nothing to bring in also move
`read` forward, but never while that remote's journal exists: they take
the guard, or look for the journal, holding the remote's lock, which a
pull writing one holds too.) Otherwise
it fsyncs the journal's folder first, then, for each log, the local
batches from the planned starting position must be a prefix of the
planned ones (same IDs and digests), which it completes, reading each
batch from the staging folder and checking its digest; anything else (a
staged object missing or different included) is damage, and it stops.
Then steps 5 and 6. So no local writer ever appends to a half-pulled log, and no reader
that takes locks sees half a pull; commands that read without locks
(`status`, `thread show`, `thread list`) may, as they may see a revert half
done.

What else pull leaves alone:

* **Checkout files.** A pulled edit raises its worktree's head; the next
  sync of each checkout writes it back, as for any edit another checkout
  made, merging with what is on disk.
* **Project folders.** A project new to this machine has no `root`, so its
  worktrees can't be mounted yet: `pair-tree adopt` or `worktree create` in
  a clone of the project (found by its identity's canonical form, whatever
  the clone's spelling: [One repository, many
  spellings](#one-repository-many-spellings)) records the
  folder, then `worktree mount W` works. A project identified by a folder
  path has another ID on each machine, so its pulled worktrees can't be
  mounted in this slice.
* **Sessions.** A pulled revert raises the thread's `epoch`, which revokes
  the sessions bound to it on this machine at the next hook (see [Revert and
  agent sessions](#revert-and-agent-sessions)); pull refuses while one holds
  a live lease, so none is cut off mid-turn.

### Staging

A pull's downloads go to disk, not memory, so a pull of any size runs in
bounded memory, and an interrupted or refused one is resumed without
downloading again what arrived.

**The folder** is `remotes/<name>/staging/`, one per remote, used only
while the remote's lock is held: by a pull of that remote (automatic ones
included) and the recovery of its journal, which hold it throughout, and
by a selected push indexing ownership ([Pull
selections](#pull-selections)):

```
staging/blobs/<sha256>      a blob, in its stored form (zlib), as received
staging/objects/<sha256>    a batch or start object, named by its digest
staging/tmp/                objects being written
```

Both kinds are content-addressed: a batch object is named by the digest
the generations give it (the SHA-256 of its bytes), a start object by its
start digest, a blob by its hash. So a staged object can be shared by
attempts, and a stale one is harmless.

**Download.** Each object is streamed from the remote into a file in
`tmp/`, read to its end (so a backend that checks a checksum at the end,
as GCS does, has checked it), and verified while it is written: a batch or
start object by the SHA-256 of its bytes; a blob by inflating it as it
arrives into a SHA-256 that must give its name, the zlib stream ending
cleanly (its checksum included) with no byte after it. Only then is the
file fsynced and renamed to its name, and its folder fsynced (the folders
above it once per pull and folder), so a staged name is whole, verified and
durable when the download counts it. A failure removes its temporary
file. Each transfer holds a copy
buffer and an inflate window, whatever the object's size; no PairDB lock
is held.

**Planning reads the staged objects.** A log's new remote batches are
known by ID and digest; their records are read from `objects/` one batch
at a time (and the digest checked again) by whatever needs them: the
ownership index (Pull selections), a selection's references, combining
alias logs, the references, blobs and event numbers the plan checks, and
the replay check, which holds one worktree's state at a time. Blobs are
never read: the plan only asks whether one is staged, or already in
`blobs/`. A staged blob counts only once this pull has checked it: one
it downloaded, or one an earlier attempt left, which the pull checks
before it plans, outside PairDB's locks, as a download does (a file
that fails is removed and downloaded again), so a staged blob damaged
since never enters `blobs/`. The batches and starts a plan derives from local history (a
split's forks and rewrites, a combined alias log's re-encoded batches)
are written to `objects/` as each is made, and kept only by ID and
digest: every plan stages its own, a dry run's and one that is refused
or planned again included; they are content-addressed like the rest,
and go with the folder.

**Into PairDB.** Holding the guard exclusive, after the plan (step 3):
every staged batch the journal will name is read whole, its digest,
batch ID and records checked as planning does, if planning didn't read
it (an alias log's imported or appended batches), and every start
object its digest checked, so recovery never meets an object that fails;
then `blobs/`, `objects/` and the folders above them are fsynced. Each
staged blob the plan needs and PairDB lacks is renamed into `blobs/` (its
bytes were fsynced when staged), and the shards are fsynced as for any
stored blob: no copy, and no second footprint. A blob enters `blobs/` only
here, in the hold that writes the journal naming its records; if the pull
stops between the two, the blobs moved are unreferenced, and gc collects
them as any (a rerun finds them in `blobs/`, or downloads them again).

**The journal** names every batch by its ID and digest and every start by
its digest, the staged object holding each; applying it, and recovering
it, read each from `objects/`, checking its digest, without the remote. A
journal written before staging (the batches' records and the starts
inline) still reads and applies. The staged form's `logs` is an object
(`{"staged": [...]}`), which an older version refuses to read, so it
never applies a journal it can't finish; its commands still refuse while
the journal exists.

**Cleanup.** A pull that applies a journal (its own, or an interrupted
one it finishes, or drops because its receipt was saved) removes the
staging folder once the journal's removal is durable (its folder fsynced), still holding the remote's lock. A pull
that finds nothing to bring in removes it only after reading, under the
remote's lock, that no journal of that remote exists: one a pull of it
left (it may have stopped after applying enough that nothing is behind)
names staged objects, and the folder stays until that journal is
finished. A dry run never removes it. At
the start of a pull, `tmp/` is cleared, and the rest kept: after a failed
download, an interruption, a refusal (an automatic pull that met a busy
thread retries later; a diverged one is run again with `--fork`) or a dry
run, the next pull uses what is staged and downloads only the rest.
`remote status` shows a staging folder that isn't empty (its objects and
bytes), and `remote remove` removes it with the rest of the remote's
folder.

**gc** never reads `remotes/`: staged objects are neither roots nor
candidates, and staging needs no guard, since nothing names a staged blob.
gc still refuses while a journal exists.

**Memory.** Downloads hold `--jobs` transfers' buffers; planning and
applying hold one batch's records and one worktree's state at a time;
file contents never enter memory, and the journal names its payloads
instead of holding them. What still grows with the number of objects
rather than their size: the remote's view and the ownership index (IDs and
digests), and the snapshot of local history that push, pull and status
take, which is PairDB-wide but holds no records.

**The local snapshot.** Push (step 2), pull (each plan) and status read
every local log once, a batch at a time, keeping per batch only its ID,
its digest (computed as for its remote object), its record count and its
offsets in the log. Status needs nothing more. What reads records reads
them again from the log, a run of batches in one pass and one batch in
memory at a time: the common prefix's highest sequence, a selection's
ownership changes and references, the ownership index's local batches,
the blobs push uploads, the split's mapped and rewritten batches, an
alias log's combination, and each batch object push uploads, made in its
upload task (`--jobs` at a time). Every batch read again must be the one
the snapshot named: the same ID, offsets, record count and digest. Only a
split (a pull of any remote), a thread delete or gc can change a complete
batch, and each holds the blob guard, so under the exclusive guard the
check never fails but for damage. Push plans, compares and uploads after
releasing it: a batch changed since fails the push before it creates a
generation ("PairDB changed during the push: run it again"), and an
append since is not published by it (the next push publishes it). A
pull's plan without locks plans again on such a change (its retries are
bounded), and the plan under the guard decides; the ownership index,
built before it, takes the batches it can't read here again from the
remote (they are the same batches). What planners keep
besides is derived and compact: the selection's per-thread revert
events (number and heads) and per-worktree commit bindings, the split's
per-worktree commit bindings (the first and last batch holding each),
and a forked worktree's prefix writes that still hold at the split point
(those a moving record or alias span may bind: at most one per edit of
the prefix, usually far fewer). A split's forked thread is the exception:
its copied events are one batch, so one such thread's events are held
while its fork is made.

### Divergence

Two machines that both record in the same thread or worktree between a push
and a pull **diverge**: both logs extend a common prefix differently.
Single ownership keeps this rare: a worktree has one owning thread, and a
thread one live session at a time, so one person working on one machine at
a time, pulling before and pushing after, never diverges. When it happens,
pull refuses, naming the logs, and both histories stay intact: the local one
in PairDB, the remote one in its generations; until it is resolved, push
refuses too. Local work goes on as usual.

`pair-tree remote pull --fork` resolves it by **splitting**: both lines
survive, and can be brought together with `worktree merge`.

* **The remote's line keeps the IDs.** The remote is append-only: its log
  of a worktree `W` is the common prefix and the remote's batches, for
  good. So this machine's log of `W` is cut back to the common prefix and
  takes the remote's batches, as a pull without divergence would, and `W`
  takes the remote's portable fields whole.
* **This machine's line becomes a fork**, with a new ID: `W'`, forked from
  `W` at the end of the common prefix, holding this machine's batches that
  weren't on the remote. Everything local that worked on that line follows
  it (checkouts, sessions; below), so work here goes on in the same
  folders, now recorded in the fork.
* The next `push --all` (or a project selection) publishes the forks as
  new objects; the originals now match the remote, so nothing diverges. Another machine pulling gets
  them as forks too. To bring the lines together:
  `pair-tree worktree merge W --into W'` (the remote's work into this
  machine's line), and the other way round on any machine.

Giving the remote's line the new IDs instead would leave this machine's
`W` unpublishable for good, or need a per-remote map of IDs that every
push and pull applies to every record, both ways, with a different digest
for each batch on each side; every machine would then name the same history
differently. Splitting rewrites this machine once, and every machine names
everything the same way afterwards.

**The split set.** A pull with `--fork` plans one split for everything it
brings in. Its **members** are the threads and worktrees that fork. They
start as every thread and worktree whose log diverged, and every worktree
whose `owner` (or thread whose `epoch`) changed differently on both sides
(see [Conflicting fields](#conflicting-fields)). Then, until nothing more
joins:

1. the local owner of a member worktree joins;
2. every worktree a member thread owns locally joins;
3. ownership changes tie a thread and a worktree together, both ways: when
   a thread's local-only events attach or detach a worktree, or name it in
   a revert's lists, and either of the two is a member, the other joins.
   Ownership history must stay with the line it happened on: a thread that
   detached `W` here keeps that detach in its fork, and `W`'s local
   (detached) owner goes with it to `W'`, while `W` takes the remote's
   owner with the remote's events;
4. a thread whose `shares` name a member worktree joins;
5. a worktree the remote's document says a member thread owns goes with
   the remote's line of that thread. If this machine has nothing of its
   own in it (its log here is a prefix of the remote's, it has no owner
   here, and no local-only event changes its ownership), it **follows**:
   it isn't forked: it takes the remote's batches and the remote's owner
   (its other fields merge as usual), keeping its checkouts, and a
   guest's tool open in it makes the pull busy, as for a member. (A split against another remote can
   leave it so: cut back and detached, while this remote's line of the
   thread still owns it.) Otherwise it joins.

An object's **local-only part** is its batches past the common prefix (or
past the remote's end, for a log that is ahead), and, for an object the
remote doesn't have, all of it and its document. A member's local-only
part is its states past its prefix (a worktree) or its events past its
prefix (a thread). Published records can't refer to a local-only part
(every reference in published history is covered on the remote: [Push
selections](#push-selections)), so only local-only parts are read.

A member the remote has splits as above. One whose log doesn't diverge
(it joined by a rule) splits at its local end, or at the remote's end if
it is ahead: its fork then holds what it had to push. A member the remote
doesn't have (a worktree created here, owned by a member thread) isn't
forked, since nothing anywhere names it: it is **rewritten** in place.

Objects that aren't members but whose local-only part refers to a
member's local-only part are **rewritten** too: their local-only part is
translated with the map below, and nothing else about them changes (same
ID, same sequences, same checkouts and sessions). That covers a local merge
from `W` into another worktree, an edit crediting a member thread at an
event past its prefix (or at none, from before edits named their event), a
local `thread fork` taken after the split (its `fork_origin` or `parent`
points past the prefix), and a project's commit-alias batches that aren't
on the remote, with spans naming a member. A rewritten log keeps its
batches up to the remote's end (all of them are local-only for an object
the remote doesn't have) and replaces the rest with translated batches
under **new batch IDs**: an interrupted push may already have uploaded the
old bytes under the old IDs, and remote objects never change.

A project alias log that diverged is combined, `--fork` or not (see
[Diverged commit aliases](#diverged-commit-aliases)); with `--fork`, the
spans of its local-only records go through the map below. A split that
would include a tombstoned worktree (its thread was deleted here) refuses
the pull.

**The forks.** A worktree's fork `W'` has `start.json` = `W`'s state at the
end of the common prefix (sequence `P`) in full, `fork_origin` = `W` at
`P`, `W`'s local portable fields (project, source, rev, base commit,
gitlinks, included), the owner's fork as owner (none if it had none), and
a creation time of now. Its log is `W`'s local batches past `P`, each under
a new batch ID, with every record renumbered (`seq − P`). A thread's fork
`T'` has `parent` = `T` at its last common event, the local title marked
` (diverged)`, the local `archived`, `epoch` and `shares` (members mapped
to their forks), and a log that copies every local event of `T`, numbered
as they were, in one batch, as `thread fork` copies them: so event numbers
mean the same in both lines, and edits keep crediting the same event
numbers.

**One map of references** is applied to everything that moves into a fork
or is rewritten:

* a member thread `T` becomes `T'` (an edit's or merge record's `thread`,
  a `parent`, an `owner`, a handover event's `from` or `to`);
* a state of a member worktree, `W` at `s` (an edit's `src`, a merge
  record's `src` and `base`, a `fork_origin`), becomes `W'` at `s − P` when
  `s > P`, and stays `W` at `s` otherwise: the prefix is the same history
  in both lines, so the reference stays exact;
* in thread events (heads, attach and detach, a revert's lists), a member
  worktree `W` at `s` becomes `W'` at `s − P`, or at 0 when `s ≤ P`, as
  `thread fork` treats events before its fork point; in a fork's copies, a
  worktree that isn't a member leaves the heads and the revert lists, as
  there, and a forked worktree the copies don't show as owned gets an
  `attach` at 0;
* a record's references to its own worktree's earlier records, when it
  moves into a fork: an undo edit's `undo` entry at or before `P` becomes
  0, which names no record but keeps the edit a compensation (an undo
  tells compensations from guest edits by a non-empty `undo`); a commit
  record's `paths` entry naming an edit at or before `P` becomes 0 when
  `W` at `P` holds the same entry for that path as that edit wrote (the
  fork's start shows the same file, and blame follows `fork_origin` to
  it), and is dropped otherwise (blame then uses the record's own
  sequence);
* a commit-alias span naming `W` at `s`: past `P`, it becomes `W'` at
  `s − P`. At or before `P`, it stays when a commit record in `W`'s prefix
  still binds it (same commit, path and sequence); else, if the commit
  record that bound it moved into the fork with that path's entry mapped
  to 0, the span becomes `W'` at 0; else it is dropped, and those lines
  are unresolved, as for any alias whose record is gone. A span is still
  checked against its hash when blame resolves it.

**What follows the fork here.**

* **Checkouts.** A checkout of a member worktree whose last sync is at or
  past `P` moves to the fork (its record's `worktree`, and `synced.seq −
  P`, with its synced manifest and disk view as they were; sequence 0 is
  exactly `W` at `P`). One whose last sync is before `P` has seen none of
  this machine's line: it stays with `W`, its synced state unchanged (still
  exact, in the prefix), and its next sync brings in the remote's line,
  merging with what is on disk as any sync does.
* **Sessions** of a member thread follow their checkout: a session bound
  to a checkout that moved, to a checkout of a worktree that isn't a
  member (a shared fork's), or to none, is rebound to the thread's fork
  (same epoch, which the fork keeps, so it isn't revoked; a revert the
  remote's line made raises only `T`'s epoch). A session bound to a
  checkout that stayed is unbound (`unbound` says the remote split it), so
  its next SessionStart binds afresh to `W`'s owner. A returning
  session (see [New conversations](#new-conversations)) whose return
  names a worktree that splits follows its checkout too: with its
  checkout moved and its thread forked, or rewritten in place (under
  its own ID it then follows this machine's line), its return names the
  worktree's fork; with its checkout moved and its thread left on the
  remote's line, a return would hand that line back while the
  checkout holds this machine's, so it returns no longer and is
  unbound (`unbound` says why); any session a split unbinds returns no
  longer. Joined
  guest checkouts follow their checkout's worktree.
* **Claims** naming a member thread, or a moved checkout, are removed:
  they last minutes; claim again.
* **Guest marks**: the `dirty` checkouts in a member's `guests.json` follow
  their checkout. A guest window or suspect in a member worktree refuses
  the split (busy).
* `head.json` of every worktree whose log is cut or rewritten, and its
  project's `commits-index.json`, are removed: the logs' offsets change,
  so they are rebuilt (with no index, `commits.jsonl` is rebuilt from
  the logs too).

**Checks before writing.** Besides pull's own (busy, blobs, references,
replay): each member worktree's `start.json` has the remote's start digest
(else the logs aren't of one history: damaged); every fork's and rewritten
log replays on its start, every member's remote batches replay on its
prefix, and every reference in the result resolves; no workspace or adopt
intent names a member, a rewritten object or a moved checkout.

**The journal** holds the split too, so finishing it needs neither the
remote nor anything but PairDB. Each planned log names the batches it
keeps (`from`), the batches after them it **cuts** (`cut`: their IDs and
digests, this machine's line, for a member or a rewritten log), and the
batches it then appends (the remote's, for a member; the translated ones,
for a rewritten log). The journal also has `forks` (each fork's
`start.json`, batches and document), the documents of rewritten objects
and members, and `moves` (checkouts, sessions, claims and guest marks, old
and new values). Applying it, before the pull's own steps 5 and 6:

1. **Forks**: their `start.json`, their logs, then each fork thread's
   `thread.json`, then each fork worktree's `worktree.json`, which
   publishes it, with the checkouts that move to it.
2. **Moves**: checkout records, sessions, guest marks; claims removed.
   Each is written only if it isn't already what the journal says.
3. **Cuts**: `head.json` and the commit index removed, then each log with a
   `cut` truncated after its `from` batches (`Log.Truncate`, at a batch
   boundary, fsynced).
4. The appends, documents (members take the remote's fields; a member
   worktree keeps the checkouts that stayed), log fsyncs, receipt, journal
   removed.

Every step can run again. For each planned log, the complete batches past
`from` must be exactly the `cut` ones (truncate them), or a prefix of the
batches it appends, possibly none (the cut is done; append the rest; an
incomplete last frame is a torn append, which the next append truncates as
always); anything else is damage, and it stops. A fork's log is checked
the same way, with nothing to cut. Steps for tests: `remote-split-forks`,
`remote-split-moves`, `remote-split-cut`.

**Splitting without a new generation.** Pull plans whenever a local log
doesn't extend the remote's, not only when the remote has new generations:
after a split against one remote, another remote holding this machine's
old line no longer matches it, and `pull --fork` there splits again (plain
pull says it diverged, not "up to date"). Such a pull doesn't move the
generation, so each journal carries a random `op`, and the receipt records
the `op` of the pull that saved it: recovery takes a journal as applied
when the receipt's `read` generation is later, or the same with the same digest
and the same `op` (a journal without `op`, from an older version, compares
as before). With several remotes, the same local line may so end up both
in a fork from one and in the other's original: merge them, and keep
pushing to one remote.

### Diverged commit aliases

A project's `commit-aliases.jsonl` that diverged doesn't refuse the pull,
with `--fork` or without: aliases are the person's statements about
commits, and the log already says how later statements replace earlier
ones (a commit's last `alias` or `unalias` record decides; see
[Rewritten commits](#rewritten-commits)). The combined log is the common
prefix, then the remote's batches as they are (the remote's log is
append-only), then this machine's batches past the prefix, in their order,
each under a **new batch ID** with its records unchanged (with `--fork`,
their spans mapped as a split maps them), as a split rewrites a log.

A moved record keeps its **identity**: `first_batch`, the batch it was
first appended in (kept as it is when it moves again), so a record's
identity is its `first_batch`, else its `batch`. A local batch whose
identity the remote's log already holds, under any batch ID, reached that
remote through another one (this machine pushed it to one remote, a pull
from another moved it, and a machine bridging the two published it), and
isn't appended again: it is cut, and the remote's copy stands in its
place, so a later removal there isn't undone by an old statement replayed
as new, and pulling back and forth between remotes adds nothing. A split
that rewrites an alias log in place records `first_batch` the same way.

So for
a commit both sides aliased or unaliased since the prefix, this machine's
last record wins here, and once this machine pushes, every machine that
pulls has the same log and the same answer: the side that pushes last
wins. Nothing compares clocks, and nothing is dropped: the other side's
records stay in the log, earlier. Pull lists those commits (`aliases` in
`--json`: project, commit, and the kind of this machine's last record for
it), so the person can make an alias again where the other side's should
stand. A commit only one side changed keeps that side's statement.

The journal names the log as a split does: `from` the common prefix, `cut`
this machine's batches past it, then the remote's and the re-encoded ones
to append. Applying it cuts the log (step `remote-aliases-cut`), then
appends (`remote-pull-append`); every step can run again, as for a split.

### Conflicting fields

A field both sides changed differently refuses the pull, naming it
(`t/thread_….title`). `pull --ours SPEC` keeps this machine's value and
`--theirs SPEC` takes the remote's, where `SPEC` is `ID.FIELD`, `ID` (all
its conflicting fields) or `all`; a spec that names no conflict is an
error. Either way the receipt's agreed value becomes the remote's: with
`--theirs` both sides then agree; with `--ours` the local value is a change
this machine made since, which the next push publishes. A remote change to
that field before then conflicts again. Nothing else is stored.

A worktree's `owner` and a thread's `epoch` can't be settled this way:
each goes with events in the threads' logs (attach and detach, reverts),
and taking one side's value would leave the other side's events saying
otherwise. A conflict in either is resolved with `--fork`, which makes
the object a member of the split, so each line keeps its value with its
events. Members of a split have no conflicts: they take the remote's
fields, and their forks this machine's. A worktree's `reverts` never
conflict: both sides' additions are merged as their union; a member
takes the remote's plus this machine's within the common prefix, and
its fork this machine's past it, at their places in its log.

### Pull selections

A pull can bring in part of the remote, so a remote that holds several
projects' history serves each machine what it works on, and the rest
stays on the remote until it is wanted:

```
pair-tree remote pull [NAME] --project[=REF]   a project: REF is its ID (one this machine
                                               or the remote has), or a folder in a clone
                                               of it; a bare --project is the project of
                                               the folder pull runs in
pair-tree remote pull [NAME] --thread T
pair-tree remote pull [NAME] --worktree W
```

As for push, they repeat and combine (the union of what each selects),
`--project proj_…` is refused with a hint to write `--project=proj_…`,
and `--all` stands alone; no selection pulls everything. `--fork`,
`--ours`, `--theirs`, `--dry-run` and `--jobs` work as for a whole pull;
`--dry-run` and `--json` list the objects the pull brings in, each with
what brought it in, as push lists its publication.

**The receipt** ([The receipt](#the-receipt)): a selected pull reads
every generation, moves the receipt's `read` to the last one (not `gen`),
and records agreed values only for the objects it brought in. What it
left out stays behind, and a later pull of it, or a whole pull, brings it
in. `remote status` compares every object as always: those left out show
as behind.

**The ownership index.** A project's history includes the conversations
that owned its worktrees, and the remote may hold some this machine has
never seen. To find them without reading every thread on every pull, each
machine keeps, per remote, `remotes/<name>/owners.json`: for each thread
log on the remote, the batches it has indexed (IDs and digests) and, per
batch, the worktrees whose ownership its events change (an attach or a
detach with a `head`, handovers included, and a revert's `detached`).
It is a cache, like
`view.json`: a thread whose indexed batches are no longer a prefix of the
remote's log is indexed again, and a missing or damaged file is rebuilt.
Indexing reads a batch from the local log when the local log has it, and
otherwise from the remote's [staging folder](#staging), downloading it
there first (a selected push too, under the same remote lock), one batch
at a time; batches downloaded only to index them are never appended to
PairDB's logs, and a later pull that brings them in finds them staged.
Only selections (pulled or pushed) use it.

**Roots.** What each selects before references are followed:

* **A project**: its document and its alias log, every worktree of the
  project (by the remote's document, else the local one) that isn't
  tombstoned here, each one's owner on either side, and every thread
  whose events, on either side, change the ownership of one of them (the
  index and the local logs): the worktrees' earlier conversations. A project
  neither side has is an error; one only this machine has is up to date.
* **A thread**: itself, the worktrees either side says it owns, and those
  in its `shares` on either side.
* **A worktree**: itself.

**Whole objects.** Every object brought in is brought in as a whole pull
would bring it: every remote batch past the local log, its start object
when it is new here, its fields merged three ways, never a part of them.
A project that comes in by reference brings its document only: its alias
log comes with a project root or a whole pull.

**References.** The pull set is closed over what its new parts (the
remote's batches past the common prefix with the local log, and its
documents) refer to, with push's kinds of reference ([Push
selections](#push-selections)) read in the other direction: replay
(`project`, `fork_origin`, records' `src` and merge `base`), ownership
(a worktree's owner on either side when it changes; a pulled thread's
ownership changes, both ways; a handover's other thread), credits (an
edit's or merge record's thread at its event, a thread's `parent`),
reverts, numbered heads and alias spans. A reference is **covered** when
the pull set includes its target, or this machine already holds the
target's history as the remote has it up to the position named: the same
start, and a common prefix of the two logs whose records reach it.
Ownership takes no position and isn't covered that way: the remote's
ownership changes travel with the worktrees they name, whatever else is
up to date. Every worktree in the pull set brings every thread whose
remote events past its common prefix with the local log change that
worktree's ownership (found in the index), even when the worktree's own
log and owner are up to date here (a manual detach, attach elsewhere,
detach and attach back leaves both so). An ownership reference to a
target that is up to date, a worktree no such thread names, has nothing
to bring and adds nothing. Two kinds are read without the target's
records, since working out their position would need them: a revert's edit names its
thread, and an alias span its worktree, at the remote's end of that log.
An uncovered reference adds its target, whose new parts are then
followed in turn, until nothing more joins. A target this machine
deleted stays an ID, except a replay reference, which imports it whole as
any pull does (Pull, Local deletes); the IDs push leaves as IDs stay IDs.

**Projects stay apart.** A worktree a reference would add whose project
is neither a selected project nor the project of a root worktree refuses
the pull, writing nothing, and names the chain of references that
reached it, as push does (`w/wt_q ← heads of t/thread_s event 12 ←
credit in w/wt_p seq 40`): add that project, or the worktree, to the selection. Threads belong to no
project and come freely (except on a [restricted
remote](#restricted-remotes)).

**Divergence, conflicts and busy objects** are the pull set's only:
another project's diverged log or conflicting field doesn't stop a
selected pull, and is left for the pull that brings it in. With `--fork`,
the [split set](#divergence) is seeded only by the pull set's diverged
logs and `owner` or `epoch` conflicts; its rules then run over everything
here, as for a whole pull. A member, follower or rewritten object outside
the pull set joins it when it is a thread or a worktree of an allowed
project; a required write to another project's worktree or alias log (a
fork, a follower, a rewrite) refuses the pull as crossing, never
dropped. Whatever joins is then treated as if selected: its references
are followed, and its own divergence or `owner`/`epoch` conflict seeds
the split, which is planned again, until nothing more joins (a worktree
of an allowed project rewritten in place because its local merge read a
member's local-only state, and which diverged too, becomes a member).
The project of a worktree in the split brings its alias log too, as if
selected: its spans naming the worktree's local line must move to the
fork, which a diverged alias log only gets when it is
[combined](#diverged-commit-aliases).
Settling, the busy checks and the
replay checks run on the whole transaction, as planned again under the
exclusive guard. The journal holds the plan as for any pull, so an
interrupted selected pull is finished the same way, whatever pull comes
next.

**Push after a selected pull** is checked per object (Push, step 3): a
selected push refuses while its publication, or its selection's roots
as a pull would take them, are behind, naming each such object; history
elsewhere doesn't stop it. Pulling the same selection, together with the
threads and worktrees the refusal names (a publication object can be
outside the selection's pull roots, as a guest's thread one of its
edits credits), settles it.

### Restricted remotes

A remote can be limited to chosen projects, so a machine whose PairDB
records several projects' work (work repositories and personal ones on
one laptop) never sends the others' history to it, nor takes theirs
from it:

```
pair-tree remote add NAME TARGET --only-project REF...
pair-tree remote projects NAME [--only-project REF]... [--unrestricted] [--discard-intent]
```

REF is a project, as `--project=REF` takes it (an ID, or a folder in a
clone of the project); an ID only the remote has is accepted. The list
is kept in `remotes/<name>/remote.json` (`projects`, sorted project
IDs), never on the remote: another machine pushing to the same remote
decides for itself. A remote without `projects` is unrestricted and
behaves as every section above says; nothing below applies to it.

A project ID that a [join](#joining-two-projects) made a redirect is
read as the project it leads to, everywhere below: in a list's entries,
in a worktree's `project` (this machine's or the remote's), and in a
project's document and alias log. A REF naming one stores the project
it leads to. A join the remote's state holds that this machine hasn't
applied is no redirect yet: documents are read as written until a pull
applies it ([Publishing a join](#publishing-a-join)).

**What belongs to a project.** A worktree belongs to its `project`; a
project's document and alias log to it. A thread belongs to the
projects of every worktree tied to it, which a restricted remote works
out from everything either side knows of it:

* its whole event log, reverted events included: any event's
  `worktree`, with or without a `head` (a fork's copies of its parent's
  attaches and detaches name the parent's worktrees without one), the
  keys of its `heads`, and a revert's `detached` and `left`;
* the worktrees whose `owner` it is, here or on the remote;
* its `shares`, here or on the remote;
* its `parent`'s, recursively: a fork's copied events keep its parent's
  conversation even where the copy dropped what tied it to a worktree.

A thread is **in scope** when that set names at least one project,
every project it names is on the list, and its parent, if it has one,
is in scope too. It is out of scope otherwise, failing closed: a
worktree whose project neither side knows, a parent neither side has,
or a parent chain that loops makes it out of scope. A parent the
remote deleted is placed by what its delete recorded, if it recorded
anything ([Placing a deleted parent](#placing-a-deleted-parent)).
So a conversation that handed its worktree over stays its project's (its
attach and detach name the worktree), a shared fork is its shares'
projects', and a thread that owned worktrees of two projects, or none
ever, is out of scope. Guest edits tie nothing: a work thread whose
session edited the dotfiles as a guest stays a work thread; its guest
edits live in the dotfiles worktree's log, crediting it.

Push's scope check reads no remote events: a thread whose remote log
has events this machine doesn't (or one forked from such a thread) is
treated as out of scope, failing closed. Selecting it, or any
reference to it but a credit, refuses with advice to pull first; a
credit to it stays an ID when the remote holds the thread covering
the credited event, as for any out-of-scope thread. Pull downloads
what it needs to place a thread before it follows anything that thread
would bring.

This scopes recorded objects by where they came from: it can't tell
that a person pasted work material into an in-scope conversation.

**References.** A selection on a restricted remote follows references as
[Push selections](#push-selections) and [Pull
selections](#pull-selections) say, and checks each target against the
list before it asks whether the target is covered (so a target the other
side already holds is checked too):

* A **credit** (an edit's or merge record's `thread` at its event, guest
  edits included) to an out-of-scope thread stays an ID, as a credit to
  a deleted thread does, unless the other side holds that thread with
  another history: the credit would name another conversation's event
  there. So push withholds it when the remote doesn't hold the thread,
  or holds it covering the event as this machine has it (Push
  selections, References), and refuses it otherwise; pull withholds it
  when this machine doesn't hold the thread (or deleted it), or holds it
  as the remote does up to the event, and refuses it otherwise. The
  result lists withheld threads, with the reference that named them
  (`--dry-run` shows them). This is what lets a project's history go
  after a session of another project edited it as a guest: blame
  elsewhere shows the edit credited to a thread it doesn't have. (A
  history the other side gets later, as for any ID that stays one, may
  still disagree.)
* Every other reference (replay, ownership, revert, numbered heads,
  alias spans, a thread's parent) to an out-of-scope thread, or to a worktree, project or
  alias log of a project off the list, refuses, naming the chain and
  why (`w/wt_d ← owner of … (thread_x belongs to proj_a and proj_w,
  and remote NAME allows only proj_a)`). Ownership and reverts travel
  whole or not at all, so a dotfiles worktree whose owner also owned a
  work worktree can't be published there; leave it out, or fork it.
* So that a restricted pull elsewhere can tell the scope of every
  thread a push publishes, everything that places it is a reference the
  push must cover, whether or not the batch naming it is new: its
  parent, and every worktree its whole log ties it to (any event's
  `worktree`, `heads`, a revert's `detached` and `left`) and its
  `shares` name, each at no position. Uncovered, they come into the
  publication (they are in scope, or the thread wouldn't be).
* The existing rule that a selection doesn't reach into a project it
  didn't select still holds inside the list.

**What push and pull select.** `--all` (and, for pull, no selection)
selects each listed project as `--project` would (those this machine
has, for push; those either side has, for pull; a listed project
neither has is skipped), plus threads no project root names, each only
if it is in scope (an out-of-scope one among them is left out, not
refused): for push, every other thread here; for pull, the threads
either side has that share one of the listed projects' worktrees
(shared forks), and the remote's forks of a thread the pull brings
in, transitively. A pull tells those threads' scope in each plan, with
that plan's PairDB and the remote's events (a parent may be tied to
the list only by events this machine hasn't pulled), so one deleted
here meanwhile is left out. A remote thread tied to the list some other
way (a fork of a thread the pull doesn't bring in) comes when named
(`--thread`) or referenced: telling the scope of every thread on the
remote would download every thread's events on every pull.
Ownership still ties a project's worktrees to every thread that owned
them: an out-of-scope one refuses. An explicit `--project`, `--thread`
or `--worktree` out of scope refuses, naming it. A split (`pull
--fork`) that must rewrite something of a project off the list is
refused as out of scope; one of a listed project the selection doesn't
allow crosses (a wider selection takes it), as on any remote. Push then checks its whole plan (every document,
start object, batch and alias log) against the list before it uploads a
blob.

A restricted pull is always a selected pull ([Pull
selections](#pull-selections)): the list acts as the automatic pull's
`Allow` does, as a ceiling on what a selection's roots allow
(`--project=P` on a remote listing P and Q still crosses into Q as it
would elsewhere; an automatic pull's own `Allow`, its mapping's project
unless `--pull-all`, stays, within the list); a whole pull allows the
list. The receipt's `read` moves and its `gen` doesn't, and other
projects' history on the remote is left there, neither brought in nor
refused. To tell a remote thread's scope, pull reads its batches past
the common prefix with the local log into the staging folder, as
selections do; that imports nothing. What the journal would write is
checked last: a document, start, log, fork or rewrite of an object out
of scope (a split's fork, follower or rewrite included) refuses the
whole pull.

**Changing the list.** `remote projects` replaces the whole list
(`--unrestricted` removes it) under the remote's lock, so no push or
pull of that remote runs meanwhile, and with no flag prints it. It
refuses while a pull journal names the remote (finish it with `remote
pull`). It refuses while the remote has an interrupted push's intent,
whose generation was planned under the old list, unless given
`--discard-intent`: then it looks for the intent's generation on the
remote, finishes the intent if it was created (the generation is
published: the receipt advances, as any push or pull would), and
otherwise removes it, publishing nothing (its blobs and batches stay on
the remote, unreferenced). If that check can't reach the remote, the
intent and the list both stay as they were. Narrowing deletes nothing,
here or on the remote. It turns off the automatic push and pull
mappings that name this remote for the projects it drops (removing them
before it writes the list, so an interruption leaves at worst no
mapping), and lists them: allowing a project again needs a fresh
`remote auto`.

**Automatic push and pull.** `remote auto` refuses a project the
remote's list leaves out, checked under the remote's lock. The worker
checks again in the transfer's consent, under the same lock, so a
mapping whose project the list no longer allows is skipped as stale;
`status` says why it does nothing. `--pull-all` on a restricted remote
is the restricted pull above, never more than the list.

**`remote list` and `remote status`** show the list (or nothing for an
unrestricted remote; `projects` in JSON). On a restricted remote,
`status` lists only in-scope objects, working the scope out from the
local logs and the remote's documents, downloading nothing: a thread
whose remote log isn't a prefix of the local one (its events there
aren't all here) can't be classified, and is left out with the
out-of-scope objects; it counts what it left out.

### Automatic push and pull

A project can have its history pushed when its code is pushed, and pulled
when its code is fetched, so another machine that fetches the code gets
the conversations behind it. It is **off by default** and configured per
project on each machine; nothing runs for a project without it, and the
manual `remote push` and `remote pull` are unchanged.

No Git hook or wrapper command is involved (jj runs no Git hooks, and a
code push must never wait for or fail on PairDB). Pairtree notices
instead, when it syncs, that the repository's **remote-tracking refs**
(`refs/remotes/<git-remote>/*`) moved, works out from the repository's
own records whether a push or a fetch moved them, and leaves the transfer
to a background worker.

**Configuration** is local: `projects/<id>/auto.json`, never published
(no remote's generations name it), written by

```
pair-tree remote auto [NAME] [--project[=REF]] [--git-remote R]... [--push] [--pull] [--pull-all]
pair-tree remote auto [--project[=REF]] --off
pair-tree remote auto [--project[=REF]]          prints the project's mapping
```

`--project` defaults to the project of the folder the command runs in (a
REF is a project ID or a folder, as for push). The mapping names one
PairDB remote, the Git remotes whose refs it watches (every Git remote
when none is given), and two independent switches: `--push` and `--pull`,
each off unless given; setting a mapping replaces the project's previous
one whole, and `--off` removes it. Each mapping written gets a new random **mapping
ID**, and records the PairDB remote's kind and location (for a GCS
remote also its endpoint and billing project) as they were then; `remote auto` takes that remote's lock (and the previous mapping's
remote's), so it waits for a transfer in flight there. `--pull-all`
makes an automatic pull a whole one, bringing in other projects' history
too (below). A [restricted remote](#restricted-remotes) takes a mapping
only for a project on its list, and its whole pull never goes past the
list. The command says what the
push switch publishes: the project's whole recorded history,
conversations and uncommitted edits included. A mapping whose PairDB
remote is missing (removed, or never added on this machine), or whose
remote now has another kind or location (removed and added again
elsewhere under the same name), or another endpoint or billing project,
does nothing, and `status` says why
(`remote auto` again sets it up for the remote as it is). The committed `.pairtree/settings.json` has no
such setting: publishing a person's conversations is a choice each person
makes on each machine, and a PairDB remote's name means something only
in the PairDB that has it.

**What sends it.** An automatic push publishes the project as `remote
push --project=ID` would: everything recorded for it when the push takes
its snapshot (whole objects, as every push does), not only the history
up to the pushed commit. A cut at a commit would need a position in every
log and part of each thread's events, which the publication model
doesn't have; what comes after goes with the next push.

#### Noticing

Each of these **dispatches**, after it has released its locks, for the
project of each checkout it synced: a `sync` that succeeded; a hook call
whose handler synced (each checkout its syncs named, owned and guest
ones); and every `watch` tick with nothing waiting to be recorded, since
a push or fetch changes no file and may not move `HEAD` (a tick that
finds changes or a moved `HEAD` dispatches only through the sync that
records them, so a push is never acted on before the edits and commits
that went with it). Dispatching is cheap and does no inspection:

1. No `projects/<id>/auto.json`: stop. That one missing-file stat is all a
   project without a mapping costs: no Git call, no state read.
2. Read the mapping and `projects/<id>/auto-state.json`. Report a failure
   not reported yet (below).
3. Find the repository's Git common folder from its `.git` (linked
   worktrees and jj workspaces share their main repository's refs), and
   take its **signature**: `git for-each-ref` over the mapping's Git
   remotes' refs in the checkout (one process), plus the size and
   modification time of each of those refs' reflog files
   (`logs/refs/remotes/<R>/…` in the common folder), or, for a
   repository whose refs are stored as reftables, the contents of
   `reftable/tables.list`. A ref that moved away and back between two
   looks leaves its tip as it was but its reflog longer, so the signature
   still changes. If it differs from the one saved with that repository's
   **cursor**, add an inspection request for it (the folder to inspect
   from, the signature seen and the mapping ID it was seen under), unless
   an identical one is pending.
4. If an inspection request is pending, or a transfer request is due
   (below), and the worker's lock is free, start the worker.

#### The worker

`pair-tree remote auto-run`, a hidden command, started detached: its own
session and process group, its standard input, output and error closed,
the parent not waiting for it. One runs per PairDB at a time: it takes
`locks/auto.lock` without waiting and exits if another holds it. Before
it releases that lock it reads every project's state again and goes on
if work arrived; after releasing it, it looks once more and takes the
lock again if there is work and the lock is free, so no request is lost
between a dispatch that saw the lock held and a worker on its way out.
It holds no other lock when it takes a remote's lock, as push and pull
require, so it serializes with manual pushes and pulls of that remote.

`auto-state.json` holds, per project: a **cursor** per repository (keyed
by its Git common folder, and taken under one mapping ID: for each ref
its tip and its reflog **anchor** (the number of entries its reflog had
and the newest one's old and new oid, time and message), the jj
operation then current, the signature, the time), pending inspection
requests, the
**transfer requests** (push and pull, each with the mapping ID that
authorized it, the refs that asked for it (for a pull, the new commits),
when it was asked, and `claimed` while a worker runs it), `retry_after` and the
attempt count, the last outcome of each direction (time, `ok`,
`skipped` or `failed`, the generation or the reason with its remedy,
whether it was reported), and the last few **gaps** (refs whose move
couldn't be explained). It is replaced whole under a short lock
(`locks/auto-state.lock`) around each read-modify-write; cursor advances
and the requests they make are saved in one write.

A worker first finishes an interrupted automatic pull (its journal,
below), then repeats until there is nothing to do:

1. **Inspect** each repository with an inspection request: take its
   signature and jj's current operation (in a jj-colocated repository),
   then read the refs and their whole reflogs, then take the signature
   and jj's operation again; if either changed, leave the request for a
   moment later. One observation must describe one interval, and the
   signature saved is the one both ends agree on, so nothing that
   happened during the read is taken as seen. Explain each move since the cursor (Classifying moves).
   A move explained neither way whose newest entry is less than a minute
   old leaves the whole repository's cursor where it was, and the
   request pending a few seconds: jj may write a ref before it publishes
   the operation that explains it. Otherwise save the new cursor with the
   push and pull requests it makes in one write, each tagged with the
   mapping ID. **Consent binds observations too**: the observation is
   made under the current mapping, and the cursor's mapping ID must be
   that mapping's, checked again under the state lock when the results
   are saved (`remote auto` writes the mapping under that lock too). An
   observation made under a mapping replaced meanwhile is dropped (its
   Git remote filter may differ) and the repository looked at again
   under the current one; one whose cursor is another mapping's (or
   that has none) requests nothing and only becomes the repository's
   new cursor, a **baseline** under the current mapping. A request a
   sync made while the worker looked, for a signature the look didn't
   end on, stays (due at once) when the cursor is saved: the worker
   looks again from that cursor. A request whose folder is another
   repository now (another Git common directory), or is gone, is
   dropped, if it is still the request read: one a sync replaced
   meanwhile, from another checkout of the repository, stays.
   So a repository seen for the first time, or first seen since the
   mapping was replaced, has its moves before that never acted on, and a
   move noticed under an old mapping never publishes under a new one.
   `remote auto` records the baseline of the folder it runs in, in the
   mapping's own document (one write puts both in force; the old
   mapping's cursors stay until then), used until the worker saves a
   cursor under the mapping; other clones get theirs at their first
   inspection.
2. **Transfer**, per project with a request that is due: mark the
   requests `claimed` (saved), pull first if a pull is requested, then
   push if a push is. A claimed request stays in the state until its
   outcome is saved, so a worker that dies mid-transfer leaves it for the
   next one.
   * **Consent is checked in flight.** Once a push or pull holds the
     remote's lock, before it reads or writes anything there, it reads
     the project's mapping again: the request's mapping ID must still be
     the mapping's, its direction still on, and the remote's kind,
     location, endpoint and billing project the ones the mapping
     recorded. Otherwise the request is
     stale and dropped, nothing transferred and no outcome recorded. A
     push refused because the remote is ahead pulls (pull switch on)
     before it tries again: a mapping changed between the two (`remote
     auto` runs while the remote's lock is free) makes that pull stale,
     and with it the push, since every change writes a new mapping ID;
     a request asked under the new mapping meanwhile stands. Since `remote auto` takes
     the same lock, a transfer that passed the check finishes under the
     consent it checked, and a change to the mapping applies to every
     transfer that starts after it.
   * **Interrupted pushes.** A push or pull first settles an interrupted
     push's intent on that remote (Push), which may create a generation.
     An automatic pull never does: while the remote has an intent, it is
     `skipped` and retried later, publishing nothing (a fetch never
     publishes). An automatic push settles only an intent an automatic
     push wrote (the intent records the project and the mapping ID) for
     its own project under its current mapping, with push on: a push
     request that died mid-transfer is resumed by the same request. Any
     other intent, a manual push's, another project's or one whose
     consent was withdrawn, stops it with `failed` and the remedy
     (`pair-tree remote push` or `remote pull`, which settle it), and it
     publishes nothing.
   * Pull: `remote pull NAME --project=ID`, a [pulled
     selection](#pull-selections): it brings in the project's history and
     what that refers to, and leaves other projects' history on the
     remote, so a remote shared by several projects serves each. A
     reference crossing into another project fails, naming the chain.
     With `--pull-all` it is `remote pull NAME`, everything, for a remote
     that holds what this machine wants whole.
   * Push: `remote push NAME --project=ID`. A refusal because the
     project's history on the remote is behind here (Push, step 3) is
     followed, when the pull switch is on, by one pull (the project, as
     above, plus the threads and worktrees the refusal names; a whole
     pull with `--pull-all`) and one more push. Other projects' pushes
     don't make it refuse. The objects the refusal names widen what the
     pull selects, not its projects: only the mapping's project is
     allowed, so a named object that is another project's worktree, or
     whose references reach one (a guest's thread that owns a worktree
     elsewhere), fails as crossing, with the remedy of a manual pull.
   * Both take the blob guard exclusive with a bound of a second: if they
     can't, they are skipped as busy rather than queue behind hooks and
     syncs. Pull's own checks stay: it refuses an affected thread with an
     open turn, tool windows, running subagents, a live lease (an idle
     live session counts: a pull that would change the thread of a live
     session waits until its lease ends), an unfinished operation, or
     guest activity. Downloads and uploads happen outside the exclusive
     hold, as in every push and pull; the outcome records how long the
     guard was held.
3. **Record** each outcome and clear what it settled.

**Outcomes and retry.**

* `ok`: a push request is cleared. A pull request stays pending for 15
  minutes after it was asked, pulled again after 1, 2, 4 and 8 minutes,
  whether a pull brought something or nothing: the code fetch may arrive
  before the other machine's background push has created the generation
  that goes with it, an older generation pulled meanwhile isn't it, and
  nothing on this machine (its own commit records of the fetched commits
  included) proves the other machine's history has come. Then it is
  cleared.
* `skipped` (busy: a refusal for busy objects, the guard not taken in
  time, gc running) and transient failures (the remote unreachable,
  credentials, an I/O error): the request stays, and `retry_after` backs
  off from 1 minute, doubling to 1 hour. The next dispatch after
  `retry_after` starts the worker, so a hook at the end of a tool or turn
  retries it.
* `failed` needing a person (diverged logs, conflicting fields, a
  reference crossing into another project, damage, a remote whose
  history changed, the project behind on the remote with the pull switch
  off, the remote gone): the request is dropped with the remedy (`remote
  pull --fork`, `--ours`/`--theirs`, `remote push --project=ID` or
  `remote pull --project=ID` for the crossing project, `remote pull`).
  The next push or fetch asks again.
* `joined`: a fetch's pull applied a project join the remote published
  instead of pulling ([Publishing a join](#publishing-a-join), Applying
  a join in an automatic pull). The join queued the pull again under
  the mapping it wrote, due at once: the next outcome is that pull's.
  A join the worker may not apply is `skipped` or `failed` as that
  section says.

A failure is never an exit code. Each new `failed` (or a `skipped` still
pending after an hour) is reported once as a warning by the next
dispatching `sync`, `watch` or hook (a hook gives it as its warning to
the person), and `status` shows the latest until a later outcome
replaces it.

**An interrupted automatic pull.** Its journal carries `auto: true`.
Every command that takes PairDB's locks refuses while a journal exists;
for an automatic one, the lock-taking itself finishes it instead,
whenever the process holds no other lock (a lock set or guard taken
alone, at the boundary every caller already is at): it lets go of what
it took, takes the journal's remote's lock and the guard exclusive,
reads the journal again (it must still be an automatic one: a manual
pull may have replaced it meanwhile, which keeps today's refusal),
finishes it exactly as `remote pull` would (it needs only PairDB), and
takes its locks again. So `sync`, `watch`, hooks and every other command
go on, and a worker killed after writing its journal never makes a hook
deny the next tool, whenever it died. A process already holding a lock
when it meets the journal refuses as today; the next one finishes it. A
journal a manual pull left keeps today's refusal and advice.

#### Classifying moves

For each ref of the mapping's Git remotes that moved or appeared since
the cursor (from `O`, none for a new ref, to `N`; a deleted ref is
ignored), the worker reads its transitions from the repository's own
records, and only acts on a transition it can tie to that ref:

* **Git**: the ref's reflog, newest first: its reflog file
  (`logs/<ref>` in the common folder), which gives each entry's old and
  new oid. For refs stored as reftables, `git reflog show --format=…`
  gives no old oid, so no chain can be proved: every move there is a
  gap (automatic transfers need the files ref storage).
  Its new entries are the newest *count now − anchor count* ones, and
  the next older entry must be the anchor's entry exactly (old and new
  oid, time and message): entries are only ever added at the new end, so
  a position, unlike an entry's fields (which a repeated move within one
  second can duplicate), tells occurrences apart. A reflog that doesn't
  match its anchor so (expired, deleted, rewritten) makes the move a
  gap. The new entries must form an unbroken chain from `O` to `N` (each
  entry's new value the next one's old), else the move is a gap. An entry `update by push` is a push transition; one starting
  `fetch` or `pull` a fetch transition. A new ref's whole reflog is its
  chain. A ref whose reflog changed with its tip unchanged is read the
  same way.
* **jj** (colocated): jj writes every remote-tracking ref it changes with
  the message `export from jj`, for a push and a fetch alike. Such an
  entry `A → B` of ref `refs/remotes/R/X` is tied through jj's operation
  log (`jj op log --ignore-working-copy`, newest first, back to the
  cursor's operation, at most 200): an operation described `push …` or
  `fetch from git remote…` is a push or fetch transition of that entry if
  the remote bookmark `X@R` was at `A` in its parent operation and at `B`
  in it (`jj --at-op OP --ignore-working-copy bookmark list
  --all-remotes` with a template giving name, remote and target). A
  ref's entries, oldest first, are matched in order: each to the first
  such operation after the one the previous entry matched; a pair `A →
  B` that more operations made than the reflog shows, some pushes and
  some fetches, can't be told apart, and those entries are gaps. A `jj
  git push --all` names no bookmark in its description but is still tied
  to every ref it moved; a tag-only push ties to none.
* **Anything else** (a manual `update-ref`, an entry no operation
  explains, a cursor whose oid or operation is gone because a reflog
  expired or jj's operation log was collected, reflogs turned off) is a
  **gap**: neither direction is requested for that move, the gap is kept
  in the state for `status`, and the cursor advances.

Both directions in one interval are both acted on (pull first). A fetch
never publishes: a push is requested only by a push transition.

#### Status

`status` (and `--json`) shows, for the project of the checkout, its
mapping (remote, Git remotes, switches), why it does nothing (a missing
remote), the last trigger (ref and direction), pending, claimed or
running work (the worker's lock held) and the retry time, the last push
and pull (time, outcome, generation or reason, guard hold), and recent
gaps.

### Configuration and locks

```
$PAIRTREE_HOME/remotes/
  <name>/remote.json      its kind and where it is: "folder" and its
                          folder (path), or "gcs" with bucket and
                          prefix; never credentials; and the projects
                          it is limited to, if any (Restricted remotes)
  <name>/receipt.json     the generations pulled and read to, and the
                          agreed fields
  <name>/view.json        the remote's state at that generation (a cache,
                          rebuilt from the generations when missing)
  <name>/owners.json      the ownership index of the remote's threads (a
                          cache, rebuilt when missing; Pull selections)
  <name>/push-pending.json  an interrupted push's generation (Push)
  pull-pending.json       an unfinished pull's journal
$PAIRTREE_HOME/projects/<id>/auto.json        a project's automatic push
                                              and pull mapping (local)
$PAIRTREE_HOME/projects/<id>/auto-state.json  its cursors, requests and
                                              outcomes
$PAIRTREE_HOME/locks/remote/<name>.lock
$PAIRTREE_HOME/locks/auto.lock        the automatic worker's
$PAIRTREE_HOME/locks/auto-state.lock  around auto-state.json's updates
```

A remote's lock serializes everything that reads or writes its
configuration, receipt and view: `remote add`, `remove`, `projects`,
`push`, `pull`.
It is taken first, before the blob guard, and nothing holds another lock
while taking it; like every lock file it is never deleted. A pull that
finds a journal for another remote takes that remote's lock to finish it,
then releases it before taking its own. `remote remove` refuses the remote
a journal names. The worker's lock is taken without waiting and before
any other; the state lock is held only around one update of a project's
mapping or state, and taken last: after the worker's lock or a remote's
lock, never with a lock set or the blob guard held.

### Remote storage interface

`internal/remote`:

```go
type Remote interface {
	// PutIfAbsent stores r's bytes as key unless key exists. It returns
	// created false, and leaves the object as it was, when it does.
	PutIfAbsent(ctx context.Context, key string, r io.Reader) (created bool, err error)
	// Get returns the object's bytes, or ErrNotFound.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// Exists says whether key exists, without reading it.
	Exists(ctx context.Context, key string) (bool, error)
	// List returns every key under prefix (whole segments), sorted.
	List(ctx context.Context, prefix string) ([]string, error)
	// Delete removes key if it exists; a missing key is not an error.
	Delete(ctx context.Context, key string) error
}
```

No overwrite or append: an object store with conditional writes, an
artifact repository that refuses redeploys, or a Git host's refs can each
provide create-if-absent. Only [remote gc](#remote-garbage-collection)
deletes, and only objects no generation can name again, so a delete never
races a reader or writer that needs the object; it is exact (one key,
nothing below it) and idempotent, and durable when it returns. **Durability**: an object `PutIfAbsent` created,
or reported existing (created false), and one `Get` or `Exists` reports,
is complete and durable when the call returns, so nothing ever depends on
an object a crash could take back. `List` promises neither, and push and
pull don't use it: generations are found by trying the next number.
`remote.CheckKey` validates each key on its own. PairDB never uses a key
that is a segment prefix of another (`a` and `a/b`); a folder can't hold
both and refuses the second, while a backend that can (GCS) may accept
it.

* **Folder backend**: objects at `DIR/o/<key>`. A delete opens each
  folder from `DIR/o` down to the object's without following a link (a
  link swapped in for one can't send it outside the remote or to
  another object), unlinks the file there and fsyncs that folder, also when the file is already gone and the
  folder exists (an earlier delete may have stopped before its fsync);
  empty folders stay, and a key that is a folder of other objects is no
  object, and deletes nothing. A put writes a temporary
  file in `DIR/tmp/`, fsyncs it, creates the missing folders on the way
  (fsyncing each one's parent), links it into place without replacing
  (`EEXIST` is "exists") and fsyncs the folder. Before reporting an object
  that exists, it fsyncs the file and every folder from it up to `DIR/o`,
  since the put that linked it may have stopped before its own fsyncs.
  Folders are `0700` and files `0600`: threads hold conversations.
* **GCS backend** (`remote.GCS`, kind `gcs`), below.
* **Memory backend**, for tests.
* **Conformance suite** (`remote/remotetest.Run(t, newRemote)`), which every
  backend runs: a put then a get returns the bytes; a second put of the
  key, with other bytes, returns created false and changes nothing; racing
  puts of one key, exactly one created; concurrent puts and gets of
  many keys in folders none has made yet; `Exists` and `ErrNotFound`; `List`
  sorted and by whole segments (`w/a` doesn't list `w/ab/…`); a cancelled
  context; a put retried after it succeeded (a lost answer) sees created
  false and the first bytes; invalid keys refused; a large object; a
  delete removes the object (`Get` is `ErrNotFound`, `Exists` false,
  `List` leaves it out) and nothing else (its siblings stay, `a/bc` for
  `a/b`; deleting `a/b` when only `a/b/c` exists leaves `a/b/c`), a
  delete of a missing key succeeds, a put after a delete creates, and
  concurrent deletes of one key all succeed.

### GCS backend

A Google Cloud Storage bucket, optionally a prefix in it, through the
JSON API over HTTPS (`internal/remote/gcs.go`), authenticated with
`golang.org/x/oauth2/google`. That library and the metadata-server client
it needs are the only modules the backend adds; the full storage client
library would bring in about a hundred.

* **Names**: key `K` is object `PREFIX/K` (`K` with no prefix). The
  bucket name follows GCS's rules (3 to 63 characters of `[a-z0-9_.-]`,
  starting and ending with a letter or digit; up to 222 with dots, each
  dot-separated part at most 63); the prefix must be a valid key of at
  most 256 bytes, which `remote add` checks, so every PairDB key (about a
  hundred bytes at most: `blobs/<sha256>`, `p/<project>/aliases/b/<batch>`)
  fits within GCS's limits on a name, in a flat bucket (1024 bytes) or one
  with a hierarchical namespace (512 bytes each for the folder path and
  the last segment). A composed name over 1024 bytes is still refused as a
  bad key. The name is escaped as one URL path component (`/` as `%2F`).
* **Create-if-absent**: every upload carries `ifGenerationMatch=0`, which
  GCS evaluates atomically: a `2xx` means created, a `412` means the name
  exists. The reader is first spooled to a private temporary file (`0600`,
  in the user's temporary folder, removed afterwards), so memory stays
  small, a reader that fails part way sends nothing, and a retry can send
  the same bytes again. An object of up to 8 MiB is one
  `uploadType=multipart` request whose metadata carries the bytes'
  `crc32c` and `md5Hash` (GCS refuses a body that doesn't match) and a
  random per-call ID in custom metadata (`pairtree-put`); a larger one
  goes through a resumable session (below).
* **Lost answers**: an attempt whose outcome is unknown (a transport
  error, the attempt's timeout, a `5xx` after the body was sent) is
  retried. A `412` on the first attempt is created false. A `412` after an
  unknown attempt reads the object's metadata: created true if its
  `pairtree-put` is this call's ID (the earlier attempt created it), false
  if it is another (someone else did, even with the same bytes), and an
  error if the metadata can't be read, so a push keeps its intent rather
  than treat its own generation as another machine's. A `403` on an
  upload (a principal allowed to create but not delete may get one for a
  name that exists) reads the metadata the same way: an object there is
  handled as a `412`, else the `403` is returned.
* **Resumable uploads**: an object over the threshold (`GCSOptions.
  Resumable.Threshold`, 8 MiB) is sent through a resumable session, in
  chunks of `Resumable.Chunk` (8 MiB; `OpenGCS` refuses a chunk size that
  isn't a positive multiple of 256 KiB, as GCS requires of every chunk
  but the last). Each chunk is a section of the spooled file, sent
  without being read into memory, so a call holds one copy buffer
  whatever the object's size.
  * **Start**: `POST …/o?uploadType=resumable&ifGenerationMatch=0` with
    the same metadata as a multipart upload (`crc32c`, `md5Hash`,
    `pairtree-put`) and `X-Upload-Content-Length`; its `Location` is the
    session's URI. A `Location` that isn't an absolute URL on the
    endpoint's origin (scheme, host and port), or that has user
    information or a fragment, is refused, and no request of the backend follows a
    redirect (its client returns a `3xx` as the answer, and every `3xx`
    but a session's `308` is an error), so the token is never sent
    elsewhere. The session URI is a credential for the upload: no error
    carries it. A transport error's URL is dropped, and the text of any
    error from a session request (a cause's, or the server's message)
    has the session URI and its `upload_id` replaced with `<session>`.
    The start's answers are a multipart upload's (`403`, retries), but
    its `412` is always created false: starting a session creates
    nothing, so no attempt of the call can have made the object there. A
    start whose answer was lost is simply made again (no bytes were
    sent, and an abandoned session expires on its own).
  * **Chunks**: `PUT` to the session with `Content-Range: bytes
    X-Y/SIZE`, from the offset GCS last confirmed; the last chunk also
    carries `X-Goog-Hash: crc32c=…,md5=…` of the whole object, which GCS
    checks at finalization along with the metadata's. Its timeout is an
    attempt's for the chunk's size. A `308` confirms the bytes persisted:
    its `Range: bytes=0-N` makes N+1 the next offset, none means 0. GCS
    may persist fewer bytes than sent, so the next chunk starts there,
    but a `Range` that isn't `bytes=0-N`, that goes back below an offset
    already confirmed, or that passes the bytes sent is an error. A
    `308` that confirms no new byte (from a chunk or a status query) is
    a failure: it costs an attempt and waits its backoff like any other,
    so a server that keeps acknowledging nothing ends the call. A chunk's
    `308` confirming every byte leaves nothing to send: the call goes on
    to the status query below. A `200` or `201` is the finalized object:
    created true, once its resource's `pairtree-put` is checked to be
    this call's. A success answer whose body can't be read whole or
    decoded (cut off, or a transport error) is an unknown outcome like a
    lost answer: the session is asked, and a status query's success body
    that is cut off is asked again, within the call's budget.
  * **Lost answers**: after a chunk whose outcome is unknown (a transport
    error, its timeout, or a retryable status: `408`, `429`, `500`,
    `502`, `503`, `504`, the set every call retries), the call waits its
    backoff and asks the session where it is: a `PUT` with no body and
    `Content-Range: bytes */SIZE`. Only this call's session can answer
    it. `308` resumes from its offset (the rules above; a `308` covering
    every byte means the end isn't settled yet, and it asks again);
    `200` or `201` is created true (the put ID checked); `412` goes to
    `ownObject`, as a `412` after an unknown attempt does today; `403`
    gets the `403` check above. `404` or `410` (the session is gone)
    settles by the object: created true if its `pairtree-put` is this
    call's ID, and otherwise (another ID, or no object) an error, so a
    push keeps its intent: a call whose final chunk may have committed
    can't tell its object apart from a later one by anything else. A
    session gone before any chunk could have finalized it is an error
    too; no second session is started. Any other status from a chunk or
    a status query (a `400` for a checksum GCS refused) is returned as it
    is, and a status query that fails transiently is retried like any
    attempt. A `412` on a chunk (GCS evaluates the precondition again
    when it finalizes) goes to `ownObject`, a `403` to the `403` check.
  * **Progress**: one retrier per call, but whenever the confirmed
    offset passes where it stood at the previous failure, the attempt
    count and the backoff start over; the 2 minutes of waiting are per
    call. So an upload that keeps advancing over a flaky link carries
    on, and one stuck at an offset gives up after 8 attempts. A session
    left unfinished (the call failed or its context ended) isn't
    cancelled: GCS expires it.
* **Retries**: transport errors (except a token request refused with a
  `4xx`), the attempt's timeout, and `408`, `429`, `500`, `502`, `503`,
  `504` are retried with exponential backoff and full jitter: 250 ms
  first, doubling, at most 16 s per wait, at most 8 attempts and 2
  minutes of waiting. An attempt's timeout is 60 s plus 1 s per MiB
  sent; a download's applies to the response's start, then to each read
  of its body (an idle timeout), so a large object that keeps arriving
  is never cut off (nor one the caller pauses between reads). A token
  request has the same timeout, so a stalled token endpoint fails the
  attempt instead of hanging it, and a call stops waiting for its token
  once its context ends. A cancelled context stops at once.
  Every call is safe to repeat: reads, and uploads under the
  precondition. Calls run concurrently (a push or pull runs `--jobs` at
  once): each keeps its own put ID, attempts and waits, and the client
  keeps up to 64 idle connections to the endpoint for reuse. Anything else (`400`, `401`, `403`, `404` where it isn't
  an answer) is returned at once.
* **Get** is `alt=media` (`404` is `ErrNotFound`), retried until the
  response starts. The body's CRC32C is checked against `x-goog-hash` at
  its end; an answer without a CRC32C is refused, since nothing else
  checks the bytes of `format.json`. A body that fails part way (a
  transport error, the idle timeout, or an end short of its length) is
  resumed rather than returned, while the caller's context lasts: the
  first answer's `X-Goog-Generation`, length and CRC32C are kept, the
  bytes already handed to the caller (those returned with the error
  included) are N, and after the retrier's wait the call asks for the
  rest with `Range: bytes=N-` and `ifGenerationMatch` of that
  generation (`Accept-Encoding: identity` as always). Only a `206`
  whose `Content-Range` is `bytes N-(T-1)/T`, T the first answer's
  length, and whose generation is the same, continues the body (at N=0,
  a pinned full `200` of the same generation and length); one CRC32C
  runs over every byte the caller gets and is checked at the end, so a
  resumed object is checked whole. `404` is the key's `ErrNotFound`
  (deleted meanwhile); a `412`, another generation, a malformed or
  mismatched range, a `200` at N>0 and a CRC32C mismatch end the read
  with an error; retryable statuses and transport errors are retried. A
  first answer without a generation isn't resumed (its failure is
  returned), nor is one without a length (neither `Content-Length` nor
  `X-Goog-Stored-Content-Length`). A failure once all T bytes have
  arrived (the last bytes came with the error) sends no request: the
  read settles by the CRC32C, ending as a whole body would. A resumed
  body must deliver exactly the T-N bytes it advertises: its
  `Content-Length`, when given, must be T-N, a body that ends short is
  another failure (resumed again), and a byte past T is an error.
  Progress resets the retries as for uploads, counting at least 256 KiB
  more delivered since the previous failure, so a body cut again and
  again after a few bytes still gives up.
  **Exists** reads metadata (`404` is false; `a` with an object `a/b`
  below it isn't an object). **Delete** is `DELETE` on the object,
  retried as a read is (a `404`, also after an attempt whose answer was
  lost, is done).
* **List** checks its prefix as every backend does (empty or a valid
  key), then follows every `nextPageToken` (an empty page with a token
  included) of `objects.list` with prefix `PREFIX/KEYPREFIX` (no trailing
  slash, so an exact key lists itself; `PREFIX/` for an empty key prefix,
  so a sibling prefix is never scanned), strips `PREFIX/`, keeps keys that
  pass `CheckKey` and are under the key prefix by whole segments, and
  sorts them. GCS doesn't refuse both `a` and `a/b`, which the interface
  allows.
* **Durability**: GCS acknowledges an upload only once the object is
  stored redundantly, and reads, metadata and lists are strongly
  consistent, so an object a call reports is complete and durable when it
  returns, with nothing more to do.
* **Credentials** are Application Default Credentials (ADC), found when
  the remote is opened: `GOOGLE_APPLICATION_CREDENTIALS`, gcloud's
  application-default file, or the metadata server, with scope
  `devstorage.read_write`; a missing one is an error naming the
  variable, `gcloud auth application-default login` and
  `--credentials`. The endpoint is `https://storage.googleapis.com`
  unless the remote names another (Endpoint and billing project,
  below); tests reach a fake through an unexported engine hook, never an
  environment variable.
* **A credentials file per remote** replaces ADC for one remote, so a
  machine whose default Google identity is another account (a work
  laptop syncing personal history) gives Pairtree alone another
  identity, with no environment variable for every process that runs
  `pair-tree` (agent hooks, the detached `remote auto-run` worker):

  ```
  pair-tree remote add NAME gs://BUCKET[/PREFIX] --credentials FILE
  pair-tree remote credentials NAME [--file FILE | --adc]
  ```

  `remote.json` keeps the path only (`credentials_file`, absent for
  ADC), never the file's contents, and nothing about it reaches the
  remote. The path is stored absolute: a leading `~/` (or a bare `~`)
  is expanded against `$HOME` (for `--credentials=~/…`, which no shell
  expands) and a relative one is made absolute against the current
  folder; symbolic links are kept as written, so a link a secret
  manager or a configuration manager rotates keeps working. Folder
  remotes refuse it, as does an empty path. `remote credentials NAME`
  with no flag prints the setting; `--file` sets it, `--adc` removes
  it. Both check the file locally (below), never the network, so a
  broken or revoked file can be replaced offline or while a transfer is
  interrupted, and write `remote.json` under the remote's lock; the
  receipt, a push intent, a pull journal, the staging folder and
  automatic mappings stay as they are (a mapping's consent is about the
  remote's location and projects, which don't change). `remote add
  --credentials` checks the file the same way and uses it for its own
  format check.

  The file is read again at every open of the remote: by `remote add`,
  push, pull, status, `remote projects --discard-intent` and the
  automatic worker's transfers (hooks only start the worker, which
  reads `remote.json` itself). It is checked before use, and a failure
  stops the operation, never falling back to ADC:

  * It must be a regular file (links followed) with no group or other
    write permission (`0600` is what to create; a read-only mount of a
    secret is fine). The link, if any, and the folders above it aren't
    checked: keep them the person's or their secret manager's.
  * Its JSON `type` must be one of `authorized_user` (what `gcloud auth
    application-default login` writes), `service_account` (a key), or
    `impersonated_service_account` with an `authorized_user` source
    (what `gcloud auth application-default login
    --impersonate-service-account SA` writes). The required fields of
    the type must be present. A file that also holds an OAuth client
    (`installed` or `web`, which would start an interactive sign-in) is
    refused even with a valid `type`; so are external-account
    configurations and every other type, whose credential sources (URLs,
    files, commands) would need their own validation.
  * Its endpoints must be Google's. A `token_uri` (the file's, or its
    source's) may be left out, as gcloud's files usually do: the loader
    then uses Google's (`https://oauth2.googleapis.com/token`); one that
    is given must be that or `https://accounts.google.com/o/oauth2/token`.
    An impersonation file must name its URL, of the form
    `https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/SA:generateAccessToken`.
    (Tests replace the allowed endpoints through an unexported hook.)

  Only then is it given to the typed loader
  (`google.CredentialsFromJSONWithTypeAndParams`). Errors name the
  remote and the path and say what is wrong (missing, unreadable, not
  a regular file, writable by others, not JSON, an unsupported type, a
  missing field, a foreign endpoint), never the contents or a token
  answer's body; a missing file adds how to make one:

  ```
  remote personal: credentials file /home/me/.config/pairtree/gcloud/application_default_credentials.json is missing:
  create it with CLOUDSDK_CONFIG=~/.config/pairtree/gcloud gcloud auth application-default login,
  or run pair-tree remote credentials personal --file FILE
  ```

  A token request that fails later, while the remote is in use (a
  revoked refresh token, a refused impersonation), fails the call as
  any credential failure does, prefixed by the remote; for a
  credentials file its error is reduced to the endpoint's status and
  OAuth error code, since the loaders' errors can carry the answer's
  body. `remote list` and `remote credentials NAME` show a GCS
  remote's credentials, `ADC` or the path (`credentials_file` in JSON),
  reading only the configuration, so they work while the file is
  missing. `remote status` shows them too, but its comparison needs
  the remote open: an unusable file fails it with the file's error, as
  an unreachable remote does, and it prints no comparison. There is no separate impersonation option: a
  credentials file of type `impersonated_service_account` (above)
  already impersonates a service account for one remote, with its
  endpoints checked, and an option would need a token client of
  Pairtree's own.
* **Endpoint and billing project.** A GCS remote can name the endpoint
  it is reached through and a project billed for its requests, both in
  `remote.json` (never credentials):

  ```
  pair-tree remote add NAME gs://BUCKET[/PREFIX] [--endpoint URL [--allow-token-to-endpoint]] [--user-project ID]
  pair-tree remote gcs NAME [--endpoint URL [--allow-token-to-endpoint]] [--user-project ID] [--discard-intent]
  ```

  * `endpoint` (absent: `https://storage.googleapis.com`) is an origin:
    `https://HOST` or `https://HOST:PORT`, stored canonical (host
    lowercased, no trailing dot, port 443 dropped, an optional trailing
    `/` dropped). A URL with another scheme (plain `http` would carry
    the token in clear text), user information, a path, a query or a
    fragment is refused; `https://storage.googleapis.com` itself is
    stored as absent. TLS is verified as always.
  * **Google's endpoints**, used with no more consent, are exactly
    `storage.googleapis.com`, `www.googleapis.com`,
    `storage.LOCATION.rep.googleapis.com` (regional endpoints) and
    `storage-NAME.p.googleapis.com` (Private Service Connect), on port
    443, `LOCATION` and `NAME` each one DNS label (letters, digits,
    inner `-`, at most 63). Private Google Access and VPC Service
    Controls (`private.googleapis.com`, `restricted.googleapis.com`)
    route `storage.googleapis.com` itself by DNS, so they need no
    endpoint. Any other origin (an IP address, another name for a PSC
    endpoint, a proxy, another port, any other `googleapis.com` name)
    gets this remote's OAuth tokens only if the person says so with
    `--allow-token-to-endpoint`, in the same command that sets that
    endpoint (refused without a non-Google `--endpoint` there). It is
    stored as `token_endpoint_consent`, the canonical origin it was
    given for, so consent never carries to another host: setting
    another endpoint without the flag drops it, and an edit of
    `endpoint` alone in `remote.json` leaves a consent that no longer
    matches.
  * **Checked at every open**, before any credentials are loaded:
    `OpenGCS` (`GCSOptions.Endpoint`, `TokenEndpointConsent`)
    canonicalizes the endpoint and refuses one that is malformed, isn't
    Google's and isn't exactly the consented origin, so a hand-edited
    `remote.json` gets no further than `remote gcs` would. (A caller
    that passes its own `Client`, as tests do, authenticates its own
    requests: no token of Pairtree's is involved, and only the URL's
    form is checked.) The token transport is pinned to the endpoint's
    origin: it refuses, before asking for a token, any request to
    another scheme, host or port. No request follows a redirect, and a
    resumable session's `Location` must be an absolute URL on the
    endpoint's origin (scheme, host and port) with no user information
    or fragment; another is refused with an error that doesn't quote it
    (the session URI and `upload_id` are scrubbed as before). Chunks and
    status queries go to the accepted session URI unchanged.
  * **Routes**: the default endpoint keeps the routes above; a named
    endpoint reads media (a first read and its ranged resumes) through
    `/download/storage/v1/b/BUCKET/o/OBJECT?alt=media`, the route
    regional endpoints document, which the global host serves too.
    Metadata, lists and deletes stay on `/storage/v1`, uploads on
    `/upload/storage/v1`. Whether a custom endpoint answers a
    resumable start with a session on its own origin isn't verified
    against GCS: one that doesn't fails the upload there, safely.
  * `user_project` (`--user-project ID`) is the project billed for the
    remote's Storage access, required for a requester-pays bucket and
    applied by GCS to any bucket when given. It is sent as the
    `userProject` query parameter on every request Pairtree makes to
    the endpoint (the format read, list pages and `remote add`'s
    occupancy check, metadata, media reads and their ranged resumes,
    deletes, multipart uploads and resumable starts), never on a
    session's chunks or status queries (GCS keeps the start's project
    for the session) or on token requests. The principal needs
    `serviceusage.services.use` on it. It is validated as a project ID
    (6 to 30 characters, `[a-z][a-z0-9-]*[a-z0-9]`, optionally after a
    `DOMAIN:` prefix). There is no separate quota-project setting
    (`X-Goog-User-Project`): for Cloud Storage the billed project is
    the one that matters; whether GCS also attributes quota to it for
    raw REST calls isn't verified (the fake checks only that it is
    sent). A credentials file's or ADC's `quota_project_id` is not
    read, as before: sending it now could fail setups that work today.
    A `400` answer saying the bucket is requester pays adds `pair-tree
    remote gcs NAME --user-project ID` to its error.
  * `remote gcs NAME` with no flag prints the endpoint (with its
    consent) and the user project; a flag changes that setting, an
    omitted one keeps it, and an empty value (`--endpoint ""`) clears
    it. It checks the settings locally and writes `remote.json` under
    the remote's lock. It contacts the remote only in two cases, with
    authenticated requests: restoring settings an older version lost
    (below) reads, through the restored settings, the format marker
    and the generation this machine last read, when it read one; and
    `--discard-intent`, with a live push intent while the endpoint
    changes or lost settings are restored, settles the intent (below)
    through the old endpoint, or the restored settings for a restore:
    it reads the intent's generation and, when it is there, records the
    push as `remote push` would on finding it (which can publish the
    generation again, should it have gone meanwhile). `remote add`
    uses the settings for its format read, occupancy check and format
    marker. `remote list`, `remote status` and `remote gcs` show
    settings that aren't the defaults (`endpoint`,
    `token_endpoint_consent`, `user_project` in JSON). Folder remotes
    refuse all three flags.
  * **Identity**: the remote is still its bucket and prefix
    (`gs://BUCKET[/PREFIX]`, its location): the endpoint and billing
    project are how it is reached, so changing them keeps the receipt,
    view cache and staging folder (staged objects are checked by
    digest), and the generation and digest checks of every open still
    apply. Unsettled work is the exception, since nothing proves that
    another origin serves the same store: changing the endpoint is
    refused while the remote has a live push intent (`remote push NAME`
    or `remote pull NAME` settles it through the old endpoint first;
    `--discard-intent` settles it as `remote projects` does, through
    the old endpoint, before the change: an intent whose generation is
    there byte for byte is recorded as published, one whose generation
    isn't is removed unpublished, and an old endpoint it can't read
    refuses the change) or while a pull's journal names
    it (`remote pull NAME` finishes it). Changing only the user
    project leaves both alone: it changes who pays, not the store. An
    [automatic mapping](#automatic-push-and-pull) records the endpoint
    and user project with the remote's kind and location, and a change
    to either makes it do nothing until `remote auto` is run again, so
    queued work never sends history to another origin or bills another
    project unasked (a mapping written before these settings existed
    has neither, which matches a remote with the defaults). A mapping
    set up for a remote with any of the settings records the remote's
    kind as `gcs2`, as `remote.json` does, so an older worker, which
    compares only kind and location, does nothing with it even after
    the settings are cleared and the remote is kind `gcs` again.
  * **Older versions**: an older Pairtree reading `remote.json` would
    ignore the new fields, and could send a queued automatic transfer
    to the default endpoint without the project, or rewrite the file
    (`remote credentials`, `remote projects`) without them. So a GCS
    remote with any of the three settings is stored with kind `gcs2`
    (shown and reported as `gcs`; one with none stays `gcs`, readable
    by every version). An older version knows no kind `gcs2`: it
    refuses to open the remote (push, pull, status, gc, delete), its
    `remote credentials` refuses it as not a GCS remote, and its
    automatic worker finds the remote's kind isn't the one a mapping
    recorded and does nothing. An older `remote projects` may still
    rewrite the file, dropping the settings but keeping kind `gcs2`;
    this version then refuses to open a `gcs2` remote with none of the
    settings, saying they were lost and to set them again with `remote
    gcs`, rather than reach the default endpoint unasked. Restoring
    them takes both `--endpoint` and `--user-project` in one command
    (`""` for the default; a non-Google endpoint with its consent):
    a partial change leaves the remote lost. The old endpoint being
    unknown, a restore isn't an endpoint change; instead, before
    anything is saved, the restored settings must reach the store this
    machine last read: the receipt's read generation there, digest for
    digest, else the restore is refused and the remote stays lost. A
    live push intent or a pull journal is then settled through them by
    the next push or pull (with `--discard-intent`, the intent at once,
    as above). With no generation read nothing can show which store
    they reach, so a pull journal refuses the restore, and a push intent
    does unless `--discard-intent`, which settles it through the
    restored settings (recorded if its generation is there byte for
    byte, else removed unpublished, for a fresh push to upload again).
    Clearing every setting writes kind `gcs` again.
* **Add**: `remote add NAME gs://BUCKET[/PREFIX]` opens a valid
  `format.json` there, or creates it when no object at all is under
  `PREFIX/` (in the whole bucket without a prefix): a raw listing of one
  name, not `List`, which leaves out names that aren't keys
  (`PREFIX/Report.txt`), following tokens past empty pages until it finds
  a name or runs out. A prefix that holds objects and, read again,
  still no `format.json` is refused, like a folder that isn't empty. The marker is checked before
  `remote.json` is saved.
* **Setup**: the bucket stays private (uniform bucket-level access,
  public access prevention), and the prefix is kept out of lifecycle
  rules that delete objects. Using a remote needs object create, get and
  list (`roles/storage.objectCreator` and `roles/storage.objectViewer`);
  no permission to delete or overwrite is needed, so a principal without
  one can only add to the remote. Only `remote gc` deletes, and needs
  `storage.objects.delete` ([Remote garbage
  collection](#remote-garbage-collection), Backends).
* **Tests**: `internal/remote/gcsfake`, an in-process `httptest` server
  implementing these calls (preconditions, checksums, custom metadata,
  pages) with injected faults (transient errors, an answer dropped after
  the write was applied, an attempt that hangs past its timeout, a
  competing writer with the same bytes, an empty page with a token, `403`
  for a name that exists) and a delay on every request, runs
  `remotetest.Run` and the backend's own cases; engine tests push and
  pull through it, with faults spread over concurrent transfers. A live test runs
  `remotetest.Run` against a real bucket only when
  `PAIRTREE_TEST_GCS_BUCKET=BUCKET[/PREFIX]` is set, under a fresh random
  prefix per run, deleting its objects afterwards when the principal may.
  The fake also keeps resumable sessions (its own ops for a session's
  start, a chunk and a status query, so a fault names which; a chunk
  must start at the persisted offset and be a multiple of 256 KiB unless
  it ends the object; the precondition, CRC32C and MD5 are checked again
  when it finalizes, atomically with storing the object; a status query
  of a finished session answers with its outcome; sessions can be
  expired; a success answer can be cut off after its headers) and
  serves ranged media reads (`Range: bytes=N-`,
  `ifGenerationMatch`, `X-Goog-Generation`, the whole object's hashes).
  Its faults apply to them: a status, a drop after the request was
  applied (a lost final answer), a hang, a competing writer, a chunk
  persisted only in part before the connection closes, and a ranged body
  cut short, slowed or corrupted. The suite runs with the default
  threshold (its 8 MiB + 13 byte object is two chunks) and with 256 KiB
  chunks. Against a real bucket, the live test also uploads through a
  session with 256 KiB chunks, through a test-only transport that
  swallows the answer of a middle chunk and of the final one (so GCS
  itself confirms the offset and the finished upload through the status
  query), cuts a download's body part way (so GCS serves the pinned
  `206`), and writes a competing object between a session's first chunk
  and its end (so GCS evaluates the precondition at finalization: created
  false, the other object intact). For endpoints and billing, the fake also runs over TLS (its
  certificate trusted by the test's client, reached under Google's
  names through a dialer, or at its own address as another origin),
  can require `userProject` on a bucket (a requester-pays `400`
  without it) and records each request's route and parameters, and can
  refuse the plain media route as a regional endpoint would; the tests
  open remotes through the real endpoint checks, never past them.

### Deleting on a remote

`pair-tree remote delete [NAME] (--thread T | --worktree W)... [--tombstone] [--dry-run]`
removes threads and worktrees from the remote, so a later [remote
gc](#remote-garbage-collection) can reclaim their history. It changes
nothing in this PairDB, and other machines keep their copies
(`--tombstone` is [Remote tombstones](#remote-tombstones), below):

1. Under the remote's lock: refuse while a pull's journal exists (`remote
   pull` finishes it first), settle an interrupted push's intent (Push),
   and read the generations to the last, `M`. Each named object must be
   on the remote, and not deleted already.
2. **The set** is the named threads and worktrees, and every worktree
   whose `owner` in the remote's state is one of the named threads.
3. **Nothing kept may need it, either way.** Delete reads every log of
   every object the remote holds (from PairDB where a batch has the same
   ID and digest here, else downloaded into the remote's [staging
   folder](#staging)), and refuses, naming each, when
   * a kept object names a worktree of the set: a `fork_origin`; an
     edit's or merge record's `src` or merge `base`; any thread event's
     `worktree` (with a `head` or without: a restricted remote places a
     thread in a project by the worktrees its events name), `heads` key,
     or a revert's `detached` or `left` entry; or a thread's `shares`;
   * a worktree of the set is owned on the remote by a thread it keeps;
   * a kept thread's `parent` is a thread of the set;
   * a thread of the set changed the ownership of a kept worktree, or
     restored one: an attach or detach of it with a `head`, a `heads` key
     or a revert's `detached` entry naming it (a machine that pulled the
     worktree before that change must still be able to pull the event
     that explains it);
   * a kept worktree holds an edit a revert of a thread of the set wrote
     (`origin: revert` without `undo`): it needs that revert event.

   So no history the remote keeps replays from, is owned through, is
   restored by, or (on a [restricted remote](#restricted-remotes)
   elsewhere) is placed in a project by deleted history. What already
   stays an ID ([Push selections](#push-selections)) stays one: an other
   edit's or merge record's credit (`thread`), a handover's `from` and
   `to`, a revert's `guests`, and commit-alias spans (a span naming a deleted
   worktree no longer resolves, as for any alias whose record is gone).
   A refusal names what to add (a fork, the other conversations of a
   worktree, a worktree no thread owns now) or leave.
4. Create generation `M+1`, of format 2, with
   `"deleted":{"t/thread_…":{"logs":{"t/thread_…":{"batches":N,"sha256":"<last batch's digest>"}}},"w/wt_…":{…,"start":"<start digest>"}}`:
   each object and the position of each of its logs in the remote's
   state at `M` (what a later local apply compares this machine's copy
   with). If another machine took the number, delete refuses and says
   to run it again: the set or its history may have changed, and is
   shown again (`--dry-run`) before anything is deleted.
5. Save the receipt's `read` at `M+1`, as a push does.

A delete is one generation: no intent, journal or local write but the
receipt (and what it downloads into the staging folder, which a later
pull uses or removes). `--dry-run` writes nothing on the remote, and
here only those downloads: it doesn't settle an interrupted push (it says one is waiting, and reads the
generations from the receipt's), and prints the generation read, the
set with each log's batches, the references that refuse it, and, for
each object of the set this machine holds, whether its copy here has
history the remote doesn't (it stays here). Delete reads every project's history, so it
refuses on a remote this machine [restricts](#restricted-remotes): run
it where the remote isn't restricted.

**The remote's state** drops a deleted object's logs, document and
start, and keeps its ID, with the generation and positions that deleted
it, for good: a later generation naming a deleted object (an older
version's, or damaged) changes nothing for that object.

**After a delete**, on every machine, this one included:

* **Push** never publishes a deleted object again: `--all` and a
  project's roots leave it out (listed in the result as deleted on the
  remote); `--thread` or `--worktree` naming it refuses. A reference to
  it from what a push publishes stays an ID when it would for a deleted
  local object (a credit, a handover's other thread, a commit-alias
  span). Work recorded since in a deleted thread or worktree stays on
  the machines that hold it, and so does local history that needs it
  ([Left out of a push](#left-out-of-a-push), below): a fork names its
  origin (`parent`, `fork_origin`), so it can't be published there
  either.
* **Pull** ignores it: it isn't in the remote's state, so it is never
  behind and never brought in.
* **`remote status`** shows a copy here as **deleted on the remote**.
* A copy here is never removed by a plain pull: deleting it here too is
  `thread delete`, or `remote pull --apply-deletes` ([Applying a delete
  here](#applying-a-delete-here), below), which deletes the copies that
  are exactly what was deleted and that nothing kept here needs.

#### Remote tombstones

`remote delete … --tombstone` deletes a thread whose worktrees kept
history still needs: the thread's conversation (its events log and
document) goes from the remote as in any delete, and each such worktree
is **tombstoned** instead of deleted: kept whole, ownerless and frozen,
so what refers to it still replays. Without the flag nothing changes:
the delete refuses as above, and says so when the flag would let it
through.

**What a tombstone keeps.** The worktree's start, its complete log as
the remote holds it (every batch: no cut at the last referenced
position, so positions, digests, blame and merge bases mean what they
did, until a person [trims it](#trimming-tombstones)) and its document,
with `owner` cleared.
It is **frozen**: a later generation's `logs`, `docs` or `starts` naming
it change nothing, as for a deleted object. Its edits still credit the
deleted thread's events by ID, as any credit to a deleted thread does;
the messages themselves are gone.

**Which worktrees.** With the flag, step 3 becomes a closure from what
the remote keeps live (every thread and worktree outside the set that
isn't a tombstone):

* A worktree of the set is tombstoned when a live kept object needs it
  for replay or names it: a worktree's `fork_origin`, an edit's or merge
  record's `src`, a merge `base`, or a kept thread's event naming it
  (`worktree`, a `heads` key, a revert's `detached` or `left`: a
  handover's old thread, and what places a thread on a [restricted
  remote](#restricted-remotes), which the tombstone's document still
  does). A tombstoned worktree needs its own `fork_origin`, `src` and
  `base` worktrees the same way, so the closure runs through tombstones
  (delete reads the set's worktree logs too, for that), earlier ones
  included.
* A kept thread's `parent` naming a thread of the set no longer
  refuses: it stays an ID, as after a local `thread delete`. The fork
  **keeps its copies** of the parent's events up to its fork point:
  they are the fork's conversation, and a fork of that fork copied them
  again. So the dry run and the result list every kept thread that
  descends from a thread of the set: those whose `parent` chain reaches
  one, followed through kept threads and through threads deleted
  earlier (whose `parent` the state keeps with their deletion). Each
  may hold the deleted thread's messages up to the first fork point on
  that chain; deleting it too removes them.
* **Still refused**, flag or not: a kept thread's `shares` naming a
  worktree of the set; a worktree of the set owned on the remote by a
  kept thread; a thread of the set that changed the ownership of, or
  restored, a *live* kept worktree; a *live* kept worktree holding a
  revert edit (without `undo`) of a thread of the set. A tombstone is
  exempt from the last two, in this delete and in later ones: nobody
  works in it again, and its replay, merge bases and blame read its
  edits alone (a revert's write carries its `src`), so it needs no
  event of the owner it lost.
* **A tombstone goes when nothing needs it.** Every `remote delete`,
  with or without the flag, also deletes outright the earlier tombstones
  the closure no longer reaches (their referrers are in its set, or
  went before), listing them; the deletion records its positions and
  the proof as for any delete. A tombstone can't be named: it stays
  while something kept reaches it (a share of it published since
  included: that keeps it, where a share of a worktree of the set
  refuses).

**The generation.** A delete that tombstones a worktree, or that lets a
kept thread's `parent` go, is of **format 4**:

```json
{"format":4,"gen":43,"prev":"…","time":"…",
 "deleted":{"t/thread_…":{…}},
 "tombstoned":{"w/wt_…":{"logs":{"w/wt_…":{"batches":N,"sha256":"…"}},"start":"<start digest>"}}}
```

`deleted` is unchanged, for what goes entirely. Applying a `tombstoned`
entry checks that the state holds that worktree, neither deleted nor
tombstoned, with exactly that start and log position (anything else is
damage: the writer read every generation before it), records it in the
state (`tombstoned`, with the generation), and clears the document's
`owner`. The state also records the first format-4 generation
(`format4`), for good.

**Older versions.** A version that doesn't know format 4 refuses the
remote at that generation. So that it also refuses once a
[compaction](#compacting-the-generations) has removed that generation,
every compaction generation and checkpoint after `format4` is of format
4 (the checkpoint's `state` carries `format4` and `tombstoned`, left
out when unset, so earlier checkpoints, and an unfinished format-3
compaction finished later, keep their bytes), even after the last
tombstone is gone: a state with a kept thread whose parent was deleted
is one no earlier version made. A view past `format4` is cached only as
`view-4.json`, the other three names removed first.

**After a tombstoning delete**, on every machine:

* **Push** never publishes a tombstoned worktree again: `--all` and a
  project's roots leave it out (listed as tombstoned on the remote),
  `--worktree` naming it refuses, and the behind check skips it. A
  reference to it from what a push publishes is satisfied where the
  frozen history proves it: a replay or head reference (a fork origin,
  a merge source or base, an event's head) when this machine's copy has
  the tombstone's start and its log agrees with the frozen one through
  that position; a tie (an event naming it, a share) by the tombstone's
  document, whose project places it. An ownership change of it, and a
  position past the frozen end or on another history, can never be
  published: the referrer is refused when named, and otherwise joins
  the [left-out set](#left-out-of-a-push), whose discovery starts from
  tombstones as well as deleted objects. What stays an ID for a deleted
  object stays one. **A new fork of the deleted thread stays left out**,
  even when its worktree's origin is covered: its `parent` is satisfied
  only when the remote's document of that same thread already names
  that parent at that event (so a kept fork still publishes a rename or
  new events), and a machine that still holds the deleted thread can't
  bring its messages back inside a fork made since.
* **Pull** brings a tombstone in only as a dependency, never for
  itself (it is never behind). The references are those of [Pull
  selections](#pull-selections), in a whole pull too: an object the
  pull brings in names it as a worktree's fork origin, an edit's or
  merge record's source, a merge base, or a new thread event's numbered
  head (a `heads` entry, or `worktree` at `head`), each at a position.
  A copy here **satisfies** a position when it has the tombstone's
  start (the same digest) and its log agrees with the frozen one, batch
  for batch, through that position. Then:
  A selected pull reaches a tombstone only in the projects it allows
  (another project's refuses as crossing, or as out of scope on a
  restricted remote), whatever copy is here; and a project's roots
  include the kept threads that owned its tombstones (a project's
  push roots too, for a tombstone here that the remote keeps), so a
  conversation whose worktree was handed to a thread since deleted
  still comes and goes with its project. A tombstone a selection
  brings in is followed like any worktree it selects: what the
  tombstone's own fork origin and sources need comes too, at their
  positions, through the same project and scope checks.
  * **No copy here:** the tombstone is imported whole as a local
    tombstone (hidden, no owner), with what it refers to in turn.
  * **A copy tombstoned here** whose log is a prefix of the frozen one
    takes the batches after its own, and stays a tombstone. One that is
    longer or on another history (two machines recorded in the
    worktree, and each tombstoned its own) is left as it is: it serves
    the positions it satisfies.
  * **A live copy here** (owned, or detached) is never changed: no
    batch appended, no detach, its checkouts kept. It serves the
    positions it satisfies.
  * **A position no copy here satisfies refuses the pull**, before its
    journal is written, naming the tombstone, the position and what
    refers to it. The copy has to go first, which is a local delete's
    work: `thread delete` its owner here (a detached worktree is
    attached to a thread first, `thread create --worktree W`, and that
    thread deleted); the delete unregisters the copy's checkouts and
    leaves their folders, and removes the copy or keeps it as a
    tombstone, by what here still needs it. A copy that stays (a
    tombstone on another history that local worktrees still need) keeps
    refusing: what needs the frozen history is then left unpulled, by a
    selection that leaves it out.
* **`remote pull --apply-deletes`** is unchanged for what was deleted:
  the deletion records, their positions and proofs mean what they did.
  A unit owning a worktree the remote tombstoned is applied by removing
  its thread and keeping that worktree as a tombstone here, when the
  copy is exactly what the remote froze ([Applying a delete
  here](#applying-a-delete-here), Tombstones).
* **[Restricted remotes](#restricted-remotes).** Delete stays for
  unrestricted configurations. A tombstone's project is checked before
  its history satisfies a reference. A thread the remote keeps whose
  parent it deleted is placed there by what the delete recorded for
  the parent ([Placing a deleted parent](#placing-a-deleted-parent)),
  even where a copy of the parent is still here. Without a record (a
  delete made before placements were recorded, or a parent that
  couldn't be placed) it is out of scope, as any thread with an
  unknown parent is; a fork the remote never held is placed as before,
  and left out of pushes. Since a project's worktrees bring their
  owners, a restricted remote's pulls and pushes of a project refuse,
  naming the fork, while the remote keeps such an unplaced fork owning
  one of its worktrees: use an unrestricted configuration for that
  project, or delete the fork too.
* **`remote status`** shows a copy here as **tombstoned on the
  remote**, with the frozen log's batches and whether the copy holds
  history past it (which stays here).
* **[Remote gc](#remote-garbage-collection)** reaches a tombstone's
  batches, start and blobs at their locations like any held object's;
  the deleted thread's event batches are unreachable and go under the
  usual grace, and so does a tombstone's history once a later delete
  removed it. A compaction forgets no retirement of a tombstone's keys
  (it isn't in `deleted`).

**Crash safety.** As any delete, a tombstoning one is a single
create-if-absent generation: nothing else is written on the remote, and
losing the number means reviewing the set again. Importing a tombstone
is part of a pull's journal.

#### Placing a deleted parent

A [restricted remote](#restricted-remotes) places a thread by its own
ties and its parent's. Once a delete removes the parent, its events are
gone, so the delete writes down where the parent belonged.

**What a delete records.** For each thread it deletes that a thread the
remote keeps was forked from (the kept thread's `parent` on the remote
names it), `placed`: the project IDs the remote's history tied the
deleted thread to, sorted. They are worked out from the remote's state
just before the delete, as a restricted remote places a live thread:
the worktrees every event of its log names (`worktree`, `heads`, a
revert's `detached` and `left`), those it owns on the remote, and its
`shares`, each by the `project` of the remote's document of that
worktree (a tombstone's, or the proof of one deleted earlier, read
through the state's joins); and its parent's projects the same way, or
a parent deleted earlier by that parent's own `placed`. The delete
already reads every log. Every thread on the chain must be placed on
its own account, as a live thread's parent must be in scope: a thread
tied to a worktree whose project the remote doesn't know, or whose
parent is tied to no project, isn't held by the remote, was deleted
without a `placed`, or loops, gets none, whatever it is tied to itself.
It can't be placed, and neither could its forks before the delete.

**The generation.** A delete that records at least one `placed` is of
**format 7**; one that records none keeps the format it had (2, or 4).
`placed` sits in the thread's `deleted` entry:

```json
{"format":7,"gen":44,"prev":"…","time":"…",
 "deleted":{"t/thread_…":{"logs":{…},"placed":["proj_…"]}},
 "tombstoned":{…}}
```

Applying it is applying a delete, with `placed` checked (a thread's
entry, in a format-7 generation, project IDs, sorted, none twice) and
kept in the state's deletion record. The state records the first
format-7 generation (`format7`; it counts as its `format4` too if it
had none), and from then on every compaction generation and checkpoint
is of format 7 (the checkpoint's `state` carries `format7` and each
`placed`, left out when unset; a checkpoint whose format marks are
negative, or that holds a `placed` without `format7`, is refused) and the state is cached only as
`view-7.json`. So a version without placements refuses the remote from
the first such delete on, also once a compaction has removed it. A
format-7 compaction forgets what a [format-6 one
does](#compacting-the-generations).

**Scope.** For a thread the remote holds whose parent the remote
deleted, the parent's `placed` stands in for the parent: its projects
join the thread's own, and the thread is in scope when every one is on
the list. The record is used only

* with a sound deletion proof (the deleted thread's document and log
  as the state held them, agreeing with the delete's positions);
* for the fork the remote holds: its document there names that parent,
  and a copy of the fork here names the same parent at the same event;
* when none of its projects has since been joined into another on the
  remote by a join this machine hasn't applied (pull applies it
  first); a project this machine redirects reads as the one it leads
  to, as in any document.

Anything else is out of scope, saying why. The recorded projects count
among those a transfer of the fork, or of a thread below it (through
its parents, by either side's documents), touches, so a pull or push
that names such a thread, or a project one of its worktrees is in, finds a join
of a recorded project before it starts, as it does for the fork's own
projects ([Publishing a join](#publishing-a-join)). The record is used on push
and pull alike, also on a machine that still holds a copy of the
deleted parent: the copy may have been tied elsewhere since, and the
remote's conversation is what the kept fork copied. The parent stays
an ID, and a fork of it made after the delete still can't be published
([Remote tombstones](#remote-tombstones), Push).

**Trust.** The record is a claim by the machine that deleted, written
from the remote's state, which a restricted machine already relies on
to place every live thread (it downloads their events for that). A
wrong record naming a project off the list keeps the fork out; one
that leaves out a project the parent was really tied to lets the fork
through, as a doctored event log of a live parent would. The fork's
own log is still checked whole.

#### Trimming tombstones

A tombstone keeps its whole log, though kept history may refer only to
its first states. `pair-tree remote trim-tombstones [NAME] [--dry-run]
[--jobs N]` cuts each tombstone's log to what is referred to, so
[remote gc](#remote-garbage-collection) reclaims the rest. A person
runs it: no push, delete, gc, compaction or automatic worker does.

**The cut.** For each tombstone, the highest sequence anything the
remote keeps refers to by position: a worktree's `fork_origin`, an
edit's or merge record's `src`, a merge `base`, a thread event's
numbered head (a `heads` entry, or `worktree` at `head`). What refers
is every live thread and worktree, each tombstone's own `fork_origin`,
and the records of the batches each tombstone keeps, taken to a fixed
point (a tombstone's kept batches can refer into another tombstone,
which then keeps more). The log is cut after the complete batch that
holds that sequence: no batch is split, so the records after the
sequence in that batch stay, and what they refer to counts too. A
tombstone nothing refers into by position (kept for a name, a share)
keeps its start and its document, and no log. A reference that names a
sequence past the tombstone's frozen end refuses the trim, naming it:
that is damage, or an earlier trim made by hand.

Only the end goes. The start, the kept batches (their IDs and digests)
and every sequence number stay, so every state at or before the cut
replays as before, with the same blame and merge bases. Nothing is
replaced by a compacted start. Credits, handovers, ties and alias spans
need no log (an alias span whose binding commit record was cut stops
resolving on a machine that holds only the short log, as any alias
whose record isn't here does).

**The generation** is of **format 6**, and carries nothing else:

```json
{"format":6,"gen":51,"prev":"…","time":"…",
 "trimmed":{"w/wt_…":{"logs":{"w/wt_…":{
   "was":{"batches":9,"sha256":"…"},"batches":4,"sha256":"…"}}}}}
```

Applying an entry checks that the state holds that worktree as a
tombstone with its log exactly at `was` (the batch count and the last
batch's digest), and that its batch number `batches` has that digest
(`batches` less than `was`'s; 0 with no digest for a log cut to
nothing); anything else is damage. It then shortens the tombstone's
batch list, and records, the first time a log is cut, a digest of the
whole frozen batch list (`whole`, by log: the SHA-256 of each batch's
ID and digest, in order) next to it, for good. The state records the
first format-6 generation (`format6`: a trim, or a compaction asked
for that format, [Compacting the
generations](#compacting-the-generations)), and from then on every
compaction generation and checkpoint is of format 6 (the checkpoint's
`state` carries `format6`, and `whole` in a trimmed tombstone, both
left out when unset), and the state is cached only as `view-6.json`.
So a version that doesn't know format 6 refuses the remote from the
first trim on, also once a compaction has removed that generation.

**Publishing.** The command reads every log of the remote (a restricted
configuration refuses, as for a delete), plans, and creates the
generation at the next number, if absent. If another machine took the
number, it reads the remote again and plans again: what was published
meanwhile may refer further in. A run that cuts nothing writes nothing.
Stopped after the generation is created, the trim is done: the next
command on any machine reads it. The dry run and the result list each
cut: the batches before and after, the sequence that set it and what
refers to it.

**Afterwards**, the existing rules read the shorter frozen history:

* **gc** no longer reaches the cut batches, nor the blobs only they
  named: they are retired and removed under the usual grace.
* **Push.** A reference at or before the kept end is satisfied as
  before. One past it (from a machine that still holds the longer log)
  can't be published to this remote any more: refused when named, else
  [left out](#left-out-of-a-push). So trim once the machines that work
  from the tombstone's later states have pushed what they will: a trim
  never cuts below what the remote already holds a reference to.
* **Pull.** A machine without a copy imports the kept batches. A copy
  here that is longer, live or a tombstone, is left as it is, and
  serves the positions it shares with the remote.
* **`remote pull --apply-deletes`** accepts, for a worktree the remote
  tombstoned and then trimmed, a copy that is exactly the kept batches
  or exactly the whole frozen list (its batch list hashes to `whole`):
  turning a copy into a tombstone keeps its entire log, so a machine
  that pulled before the trim still applies the delete. Any other copy
  keeps its unit, as before.
* **A later delete** that removes the tombstone records the kept
  batches as its proof; a longer copy here doesn't match it, and stays.

Left out: replacing a log's beginning with a compacted start, cutting
inside a batch, trimming a local tombstone, and forgetting the cut
batches' retirements at a compaction (issue #116).

#### Left out of a push

Local history recorded after a delete can need what it deleted: a fork of
a deleted thread (its `parent`, its worktrees' `fork_origin`), a merge
from a deleted worktree, an event naming one. Such history can never be
published to that remote, since a delete is for good. Rather than refuse
everything else, a push that didn't name it leaves it out:

* **The left-out set** of a push to a remote is the local threads and
  worktrees whose new parts refer, directly or through other left-out
  objects, to an object the remote deleted, by a reference that doesn't
  stay an ID. Their new parts here are what this machine holds that the
  remote doesn't: the documents whose portable fields differ, a start
  object the remote lacks, and every local batch past the log's common
  prefix with the remote's (past the remote's end when the local log
  extends it; the local suffix when the two diverged). So a diverged
  object whose local suffix needs deleted history is left out (no `pull
  --fork` could make it publishable: the fork would need the same
  history); one that survives discovery keeps push's refusal as
  diverged. It is the fixed point
  of [Push selections](#push-selections)' references, starting from the
  remote's deleted objects: an object joins when one of its uncovered
  references names a deleted or left-out object. Coverage comes first:
  a reference to a position the remote already holds with the same
  history (a merge source at sequence 12, the remote holding that
  worktree's matching history through 12) is satisfied, even when the
  target's local suffix is left out. Ownership ties both ways, as
  always: a worktree whose unpublished ownership change a left-out
  thread made is left out, and a thread whose own such change names a
  left-out worktree. The ties [Deleting on a remote](#deleting-on-a-remote)
  adds (a thread's `shares` and the worktrees its new events name,
  naming a deleted worktree) and a [restricted
  remote](#restricted-remotes)'s (every worktree a published thread's
  log names) join it the same way. The set is computed only when the
  remote has deleted something, and each member is listed with the chain
  of references that reached a deleted object (`t/thread_f ← the parent
  of t/thread_f ← t/thread_d (deleted)`). Membership doesn't lapse by
  itself: deletions are for good and a log's new parts only grow.
* **What stays an ID.** A credit (an edit's or merge record's `thread`
  at its event) and a commit-alias span naming a left-out object stay
  IDs, as they do for a deleted one, and are listed as withheld (with
  the reference), as a [restricted remote](#restricted-remotes)
  withholds an out-of-scope thread: a guest edit of a left-out thread
  in another worktree doesn't hold that worktree back, nor its owner.
  Only when the remote holds the left-out object with *another* history
  (its log there diverged from this one, so the ID and position would
  name another conversation's turn) does the credit's object join the
  set. Such a span leaves out the project's whole alias-log append:
  every batch past the common prefix, never a part (an object is
  published whole, [Push selections](#push-selections)), so that
  project's later aliases stay here too, for good, since the batch
  holding the span stays in the log; it is listed, and the project's
  document and everything else still go. A handover's other
  thread stays an ID too (its ownership change already travels through
  the worktree).
* **Whole and project pushes leave it out.** `--all` publishes
  everything but the deleted and left-out objects (and a left-out alias
  log); a `--project` selection (and so every automatic push, and a
  restricted remote's `--all`, whose generated thread roots are
  implicit too) drops its roots in the set and closes over what remains,
  so what only a left-out root reached stays here. Push's step 2
  (busy) and step 3's divergence check see only what is published. Step
  3's behind check skips exactly the left-out objects (and a left-out
  alias log), nothing else: for `--all`, every other object of the
  remote that is behind still refuses (a published worktree whose
  owner changed on the remote is behind by its `owner` field, so an
  unpulled ownership change of it refuses as before); for a selection,
  the publication and the roots the same selection has in a pull,
  remote-only roots included (a worktree of the project another machine
  created can't be left out here), with their unpulled ownership
  changes, minus the left-out roots. Scope and crossing checks are
  unchanged. The
  result lists the left-out objects with their chains (`left_out`;
  `deleted_remote` stays the list of objects actually deleted), in a
  dry run too, and when nothing else is published.
* **Naming one refuses.** A `--thread` or `--worktree` naming a left-out
  object refuses the whole push (a mixed selection too), naming the
  chain to the deleted object; so does any reference to one that
  doesn't stay an ID from what the selection publishes. Deleting it
  here (`thread delete`) or leaving it out of the selection is the
  remedy.
* **Reporting.** `remote status` keeps each object's state (local only,
  ahead) and adds the reason it is left out of pushes to that remote. An
  automatic push that left something out is `ok` (it published what it
  could, and retrying changes nothing), and its outcome records the
  left-out objects, so `status` and `remote auto` show them; it neither
  backs off nor pulls for them.

#### Applying a delete here

`pair-tree remote pull [NAME] --apply-deletes [--dry-run]` also deletes
this machine's copies of what the remote deleted, where a copy is
exactly what was deleted, nobody works in it, and nothing kept here
needs it; every other copy stays and is reported. It is the only way a
pull removes anything here, and it is opt-in: an automatic pull never
applies a delete, and nor does a plain pull.

* **When.** Only on a whole pull (`--all` or no selection; `--fork`,
  `--ours` and `--theirs` are allowed) of a remote this machine doesn't
  [restrict](#restricted-remotes): anything else is refused before the
  pull starts, so before it finishes an interrupted journal. The apply
  runs after the pull proper has finished (its journal removed and the
  receipt saved, or nothing to pull); a pull that refuses applies
  nothing. Every deletion in the remote's state is considered each
  time, including ones an earlier pull read, so running it again later
  applies what has since become eligible.
* **The proof.** When a format-2 generation deletes an object, this
  machine's replay of the remote's state (its view, cached in
  `view-2.json`) keeps, with the deletion, the object as it was just
  before: each of its logs' batch list (IDs and digests, in order), a
  worktree's start digest, and its portable fields. All of it is in the
  generations, so nothing is fetched and the generation's format is
  unchanged; a cached view without it is rebuilt from the first
  generation; it must agree with the deletion's own positions (`logs`,
  `start`), else there is no proof. A copy **matches** when every log
  of it holds exactly those complete batches in that order, a
  worktree's `start.json` has that digest, and its portable fields
  equal those. Anything recorded here since (an event, an edit, a
  commit record, an archive or another field change, a split's
  rewrite) fails it, as does an object with no proof. A copy tombstoned
  here isn't a candidate, and stays (local deletes manage it).
* **Units.** A deleted thread here and every worktree it owns here are
  one **unit**: each of them must be deleted on the remote and match,
  else the whole unit stays. A deleted worktree no thread owns here is a
  unit of its own. A unit is applied whole or kept whole.
* **Tombstones.** A worktree of a deleted thread's unit that the
  remote keeps as a [tombstone](#remote-tombstones) doesn't keep the
  unit: applied, it stays here as a tombstone too (no owner, hidden
  from lists, its history whole), which is what `thread delete` would
  have made of it. Its copy must be exactly what the remote froze: the
  tombstone's start digest, each log holding exactly the frozen
  batches (IDs and digests, in order, nothing after), and the
  tombstone's portable fields, read through this machine's redirects
  and leaving the owner out of both (a tombstone has none; here it must
  be the unit's thread). The frozen history is the proof: a tombstone
  has no deletion record. Once the remote [trimmed
  it](#trimming-tombstones), a copy holding exactly the whole list it
  froze matches too, and keeps all of it. A copy that is behind, ahead or otherwise
  different keeps the whole unit, as does a registered checkout (the
  apply unregisters nothing). A worktree the remote tombstoned that no
  thread owns here, or that a thread the remote keeps owns here, is no
  unit and stays; so does a copy already a tombstone here.
* **Busy units stay.** A unit stays, reported with the reason, while
  any of these holds: a worktree of it has a registered checkout here
  (a folder someone set up to work in: `thread delete` it by hand,
  which unregisters the checkout and leaves the folder); a session
  holds a live lease on the thread, or the thread has an open turn or
  tool windows, or a guest window or a live guest join of its sessions
  is open anywhere, or one is open on one of its worktrees; an
  unfinished operation names a member: the thread's revert, rename or
  delete, any thread's revert plan, a pending owner event or handover
  (of any worktree) naming the thread or held by a member worktree, a
  reservation, a `workspace add --fork` or adopt intent.
* **Nothing kept may need it.** Everything here that the apply doesn't
  remove is kept: every other thread and worktree, tombstones included,
  and the units that stay. The apply reads the whole local history of
  every kept object and keeps a unit whenever a kept object needs one
  of its members, by [Deleting on a remote](#deleting-on-a-remote)'s
  rules read from the other side: a kept worktree's `fork_origin`, or
  an edit's or merge record's `src` or merge `base`, in a member; a
  kept thread's event naming a member worktree (its `worktree`, a
  `heads` key, a revert's `detached` or `left`), its `parent` a member
  thread, or its `shares` naming a member worktree; a member worktree
  owned here by a kept thread; a member thread's event that changed the
  ownership of a kept worktree or restored one; a kept worktree's
  revert edit (without `undo`) of a member thread. What stays an ID on
  the remote stays one here (credits, a handover's other thread, a
  revert's `guests`, commit-alias spans). Keeping a unit makes its
  members kept too, so this runs to a fixed point: a deleted parent
  stays while its deleted child does, a local fork recorded since the
  delete (left out of pushes, above) keeps the unit it forked from, and
  the units removed are exactly a set nothing kept refers to.

  A worktree that becomes a tombstone is judged by what a tombstone is
  for. What stays may need it for replay (a `fork_origin`, a `src`, a
  merge `base`) and may name it in events; a kept thread's `shares`
  naming it still keeps the unit. Once a tombstone it stays here, so
  it needs what it replays from: a member that would be removed keeps
  the unit if the frozen worktree forks or merges from it. It needs no
  event of the owner it loses (an ownership change, a revert's
  thread). And in a unit with such a worktree, a kept thread whose
  `parent` is the unit's thread doesn't keep it when the remote holds
  that thread too, with the same `parent`: the parent stays an ID
  there, and so here. A fork only this machine has keeps the unit. If
  the unit stays, its worktrees are kept objects like any other.
* **Applying** happens under the blob guard taken exclusive (as a pull
  applies), with the remote's lock held: no lock set is held elsewhere
  while it plans and writes, so nothing can be recorded in, or start to
  refer to, a unit between the decision and its end. It plans
  everything above from PairDB as it is then, and if anything is to be
  removed writes the **journal** (`remotes/pull-pending.json`, which
  every lock taker already refuses while it exists, `remote pull`
  advising) with `op` `apply-deletes`, a new ID, and every unit
  removed: each thread and worktree folder, in the order removed
  (worktrees first, then their thread). Its `logs` is the string `"apply-deletes"`, which
  earlier versions refuse to read, so they change nothing until a
  version that knows it finishes it. An apply that makes tombstones
  also lists them (`tombstone`), each with its `worktree.json` as it
  will be (the tombstone mark set, no owner), and its `op` and `logs`
  are `"apply-deletes-tombstones"` instead: a version that knows only
  removals refuses it, where it would otherwise remove the thread and
  leave the worktree owned by nothing that exists. Each listed
  document is written first, replacing the worktree's (so a worktree
  is a tombstone before its thread goes). Then each folder is removed
  (renamed aside, fsynced, deleted: `RemoveTree`), the projects' commit
  indexes catch up as after `thread delete`; then the remote's receipt
  records the journal's ID as done (`applied`), and only then is the
  journal removed.
* **An interrupted apply** is finished as any pull's journal is: by the
  next manual `remote pull` of that remote that isn't a dry run (with or
  without `--apply-deletes`), before anything else, holding the same
  locks: it writes each listed document again, then removes each
  listed folder that is still there or whose
  renamed-aside leftover is (the journal blocked every other writer
  since, so neither can have been made again), records it done, then
  removes the journal. A journal whose ID the receipt already records
  as done was finished, and a crash undid its removal (later writes may
  have followed, a pull bringing a removed object back among them): it
  is only removed. An
  automatic pull doesn't finish it (it refuses, as for a manual pull's
  journal). A dry run finishes nothing and applies nothing.
* **Reporting.** The result lists the removed units (with the
  worktrees each keeps as tombstones) and the kept copies
  with their reasons (checkout paths, and what needs a unit, included);
  `--dry-run` lists the same from a snapshot and writes nothing, except
  that a unit with an object the pull itself would change first (a
  split's rewrite, say) is listed as decided only after the pull.
  `remote status` stays read-only and says, for each copy "deleted on
  the remote", whether it matches what was deleted (only a dry run of
  the apply says whether it would go). Removed history's blobs go at
  the next `pair-tree gc`. A removed object is then as one `thread
  delete` removed: another remote this machine had already agreed it
  with (pushed or pulled it) sees it as deleted here, and its pulls skip
  it; one that never brought it here brings it in.

### Publishing a join

`pair-tree remote publish-join NAME DROPPED SURVIVOR [DROPPED
SURVIVOR]… [--dry-run] [--jobs N]` publishes a [join](#joining-two-projects) made here to a
remote: the remote's state then says that DROPPED is SURVIVOR, every
machine's pull applies the same join, and the dropped project's
document and alias log leave the remote. Until it is run, a join
replicates only as far as "Joining two projects" says (the worktrees'
`project` and the survivor's alias log), and other machines join for
themselves.

DROPPED and SURVIVOR are project IDs, taken as written, and this
machine must hold the redirect from the one to the other (through any
redirects made since: `project list` shows them). Naming the pair and
the remote is the person's say-so, and the only one: a join whose
evidence was a clone's endpoint (what an SSH alias stands for is one
machine's knowledge) is published like any other, by this command and
nothing else. No push publishes a join, and neither does the automatic
worker. The first published join on a
remote makes every older version of Pairtree refuse it (Older versions,
below), which is one more reason it is a command of its own.

**Several pairs.** A run may name several pairs, each by its two IDs.
They are published in the order given, one generation each, each
exactly as a run naming it alone would be (its own reading of the
remote, its own intent, its own receipt). There is no way to say "every
join made here": each pair named is one say-so, and what `remote
status` lists as joined here and not on the remote is a hint, which
may hold pairs that can't be published yet. Before anything is
published, every pair is checked against this machine (DROPPED leads
to SURVIVOR through its redirects; no DROPPED named twice; nothing is
here under any DROPPED), so a pair that is wrong here publishes
nothing. A pair that then fails stops the run: the pairs before it
stay published, and the command says which pair stopped, why, which
weren't tried, and what became of the one that stopped, in its output
and as JSON (`stopped.state`): `not_published` (the remote refused it,
or it stopped before its generation was created), `published` (its
generation is on the remote and this machine's record of it wasn't
finished) or `unknown` (creating the generation failed without saying
whether the remote took it). The last two are settled as any
interrupted publication is, by the same command again or a manual
pull. A run that can't finish what an earlier push or publication
left interrupted (every publication settles that first) blames no
pair of its own: it reports that (`unsettled`), with every pair from
the one it was about to try as not tried. A refusal happens in
ordinary use: a publication that puts alias batches under the survivor
lengthens the remote's survivor log, so the next pair into the same
survivor must pull first. Running the same command again after the
remedy finds the published pairs already there and goes on. `--dry-run`
judges each pair against the remote as it is, not as the pairs before
it would leave it.

The order doesn't matter for the `joined` map: every pair's SURVIVOR is
where its DROPPED leads on this machine now, so it is no pair's
DROPPED. When the remote already joins A into B and this machine has
since joined B into C, the pair to publish is B and C, whose generation
leads A to C as well; naming A and C is refused with that advice.

**The generation.** A published join is one generation of **format 5**:

```json
{"format":5,"gen":51,"prev":"…","time":"…",
 "join":{"from":"proj_D","into":"proj_S",
         "identity_kind":"remote","identity":"…",
         "aliases":{"batches":N,"sha256":"…"}},
 "logs":{"p/proj_S/aliases":{"from":7,"batches":[…]}}}
```

`identity_kind` and `identity` are the dropped project's, as the
remote's `p/proj_D` document held them (when the remote never held the
project, as this machine's redirect holds them, and only an identity
that [may be published](#what-replicates): a path never is); `aliases`
is the position of the dropped project's alias log in the remote's
state (left out when it has none). A join generation carries `join`
and, if the survivor's alias log grows (below), that one log's
extension: no `docs`, no `starts`, no other log. Applying it is a
function of the generations alone, and anything else than the following
is damage (the writer read every generation before it):

* `from` is not joined already, `into` is neither joined nor `from`,
  and the state holds `into`'s document; the state's alias log of
  `from` is exactly at the position given;
* `from`'s document and alias log leave the state;
* **every worktree document in the state whose `project` is `from`
  gets `into`**, tombstones' documents included (a tombstone keeps its
  start, its frozen log, the generation that froze it and its missing
  owner). The worktrees aren't listed: the rule reaches the ones the
  publisher never saw (a [restricted](#restricted-remotes) publisher's
  remote holds worktrees of the dropped project it may not read), so
  none can be missed;
* earlier joins into `from` now lead to `into`: the state's `joined`
  map (dropped ID → `{into, identity_kind, identity, gen}`) stays
  flat, and never loses an entry;
* the state records the first format-5 generation (`format5`), for
  good;
* then the generation's log extension applies as any does.

From then on the dropped ID is gone from the remote: a later
generation naming `p/proj_D`, its alias log, or a worktree document
whose `project` is `proj_D` is damage. No writer makes one: a writer
reads every generation first, and can't publish anything of either
project while it hasn't applied the join (below). Deletion records and
their proofs stay as recorded; [applying a
delete](#applying-a-delete-here) compares a proof's `project` with the
copy's through this machine's redirects.

**The alias log.** After a join the survivor's log must hold what the
dropped one's held. The publisher's own log does, for what it had
consumed; the remote may hold more (batches another machine published
under the dropped ID since). So:

* The remote's survivor log must be this machine's, batch for batch:
  the publisher pushes the survivor first (`remote push NAME
  --project=SURVIVOR`, which also publishes the survivor's document and
  moves the worktrees this machine holds), and pulls first if the
  remote's log has batches it lacks. Publishing refuses otherwise,
  saying which. So the batches the generation adds refer only to
  history the remote already has: each was published under the dropped
  ID, where its spans' bindings were checked.
* The remote's dropped log's batches that this machine's redirect
  doesn't list as consumed are downloaded (to the remote's [staging
  folder](#staging)). Each whose identity (`first_batch`, else its own
  ID) the survivor's log doesn't hold is written again under a new
  batch ID with its identity kept, as a local join does, in the
  remote's order, uploaded under the survivor's keys, and named in the
  generation's `logs`. The others add nothing.
* This machine's own log isn't changed by publishing: its next pull
  takes the new batches as a fast-forward of the survivor's log.

**Steps**, under the remote's lock, never while a pull's journal
exists; an interrupted push is settled first:

1. Read the remote. If its state already joins DROPPED into SURVIVOR,
   there is nothing to do (success, no generation). Refuse if this
   machine has no such redirect; if the state joined DROPPED elsewhere
   or joined SURVIVOR itself; if the state lacks SURVIVOR's document or
   its survivor log differs from this machine's (push or pull first);
   and, on a restricted remote, unless its list holds the survivor.
2. Download and rewrite the dropped log's remaining batches; upload the
   new batch objects.
3. Save the receipt's `read`, then the push intent (the generation's
   bytes, and the worktrees whose agreed `project` it moves: The
   receipt, below), then create the generation. If another writer took the
   number, start over from step 1 with what it wrote (a new tail of
   either log included), at most eight times.
4. Save the receipt, remove the intent.

Crash safety is a push's: objects no generation names are harmless, and
an interrupted publication's intent is settled as a push's is, by the
next manual push, pull or publication of that remote: recorded as this
machine's if its generation was created, created from the intent if
the number is still free (the person's say-so was given when the
command ran), dropped if another writer took it. An automatic push
never settles it, as it settles no intent but its own, and an
automatic pull none at all: both are skipped until a manual command
has. `--dry-run` reads
as steps 1 and 2 do (the dropped log's remaining batches are downloaded
to the staging folder, to tell which the survivor's log lacks), without
settling a push or writing to the remote, and prints the pair, the
worktrees the remote would move (their count: it may not read them all)
and the alias batches it would add.

**The receipt.** A join generation moves only `read`, never the
generation pulled to: it may have put under the survivor batches this
machine doesn't hold, and moved worktrees it never pulled. An agreed
value changes only for a worktree that has one, whose agreed `project`
was the dropped ID, and whose document on the remote the generation
moved (its `project` was the dropped ID in the state the generation
applied to): the agreed `project` becomes the survivor's, which is
what the remote now holds and, since its own join, this machine. A
worktree another machine had moved elsewhere meanwhile keeps its
agreed value, so the next pull still sees both sides' changes and
reports the conflict. No agreed value is made for a worktree this
machine doesn't have (an object with an agreed value and no copy here
counts as deleted here, and would be skipped for good): its next whole
pull brings those in, under the survivor, with the alias batches.
Which worktrees those are is decided when the generation is planned,
from the state it applies to, and saved in the push intent with the
generation's bytes (`moved`, their keys): an intent's recovery changes
exactly those agreed values, whatever it can still read (a compaction
may have removed the generation and the state before it, leaving only
the checkpoint's digest to say the intent won), and changing them
twice changes nothing.

**Applying a published join here.** A remote join `D→S` is **applied
here** when this machine has a redirect for D, D and S lead to the
same project through its redirects, and nothing is here under D: no
project of that ID and no worktree whose `project` it is. (A machine
that joined the same pair itself has applied it; one where D [came
back](#joining-two-projects) from another remote since has not, until
the join is repeated.) Otherwise it is applied by a manual pull, and
only where the pull may write:

* **Relevance.** Let A be the projects the transfer may write: every
  project for an unrestricted whole pull or `push --all`; a restricted
  remote's list; for a selection, the projects it names and the
  projects of every worktree among its roots, as [Pull
  selections](#pull-selections) and [Push
  selections](#push-selections) compute them from both sides (the
  worktrees it names, and those a thread it names owns or shares, here
  or on the remote), each by this machine's document and by the
  remote's (so a worktree the remote calls S and this machine D counts
  for both), within the list; for an automatic transfer, its mapping's
  project, or as a whole pull with `--pull-all`. An unapplied join is
  **relevant** when D or S, as written or read through this machine's
  redirects, is in A.
* **A manual pull** that finds a relevant unapplied join, before it
  plans anything, saves what it read (the receipt's `read`, the view),
  releases the remote's lock, and runs the join here: the local join
  of "Joining two projects", with the remote's state as its evidence
  (read again from the saved view under the join's locks: no network),
  the same consent rules, the same journal (`join-pending.json`) and
  locks. Then it starts over. So the pull itself plans with real
  redirects, as after any local join, and `--project=D`, `--project=S`,
  scope and references all find the joined project.
* **What the join does here** depends on what is here. D with a
  redirect that already leads where S does came back: the join is
  repeated, as "Joining two projects" says. D with no
  redirect is joined into what S leads to here. If S isn't here, its
  `project.json` is first made from the remote's document (identity
  only, as a pulled project's; it takes D's `root` and `remotes` if D
  is here). If D isn't here either, only the redirect is written (with
  the identity the remote's state holds), so a clone whose spelling
  gives D's ID finds S. Everything this machine recorded under D moves,
  published or not: worktrees, alias batches (under new IDs, skipped
  where the survivor's log holds their identity; a survivor log that
  then differs from the remote's is [combined](#diverged-commit-aliases)
  by the pull that follows), records, the automatic mapping.
* **The direction is the remote's.** The applier doesn't work out the
  survivor again: the canonical forms that decided it are code, and a
  machine that disagreed with a generation every other machine applied
  could never use the remote again. The publisher's redirect was made
  by the local rules, which is where they are enforced.
* **Chains and conflicts.** Several unapplied joins are applied until
  nothing changes. One is **applicable** when D has no redirect here
  (or came back, above) and what S leads to here isn't D itself; that
  is checked first, before any journal is written. One
  whose D already leads elsewhere here waits (this machine joined A
  into B, the remote's state says A→C and B→C: B→C is applied, which
  takes A's redirect along, and A→C is then found applied). A redirect
  here that the remote lacks is no conflict (the remote says D→S, this
  machine joined S into T: D is joined into T, and S→T can be published
  after). What is still unapplied and not applicable at the end is a
  conflict: this machine joined D into a project the remote keeps
  apart from S, or joined S into D (S then leads to D here, so the
  remote's join would join D into itself). The pull refuses, naming
  both redirects, with nothing changed for that pair; nothing repairs
  it automatically.
* **Consent fails closed.** The local join's refusals stand, checked
  with the redirects this machine already had: any remote's restricted
  list holding exactly one of the two projects (a list holding S now
  would silently take what the remote held under D), one automatic
  mapping only or two that differ, a running automatic worker. Then the
  pull refuses before anything changes, here or in its plan, naming
  the remote or the mapping and the command that settles it (`remote
  projects`, `remote auto`); the person accepts by listing both
  projects, or by making the mappings the same or turning them off,
  and pulls again. That holds for a machine with no history of D too.
* **An irrelevant join is left alone**: nothing here moves, and no
  project is made. The pull classifies documents as written; D and S
  both lie outside what it may write, so a reference reaching either
  refuses as [crossing](#pull-selections) or out of scope, as it would
  have, and says that pulling that project applies the join. So `pull
  --project=X` on a remote limited to X never touches D or S.
* **`pull --dry-run`** prints the join it would apply (the local
  join's own dry run) and stops there: what the pull would bring in
  depends on the join, and is previewed once it is applied.
* **A manual push** refuses while a relevant join is unapplied here
  ("pull first"), D that came back included (it would publish under an
  ID the remote no longer takes); a selection of other projects goes
  on. `publish-join` refuses the same way for a join that involves
  either of its two projects, and while anything is here under DROPPED
  (repeat the join first: `project join DROPPED SURVIVOR`). `remote
  delete`, `remote gc` and `remote compact` name and read no project,
  and go on.
* **Automatic transfers** never publish a join, and apply one only
  where the mappings already consent (Applying a join in an automatic
  pull, below). Any other transfer with a relevant unapplied join is
  skipped, with the manual pull as its remedy, reported once like any
  skipped transfer; other projects' mappings go on.
* **A fresh machine**, whose pull is whole, applies every join before
  it plans: it gets S's project, the redirect for D, and then S's
  worktrees and its alias log with the history of both. One project.

A crash between the join here and the pull leaves a finished (or
resumable: `project join`, or the next manual pull from the same
remote, which finishes a join its own remote's pull started before
anything else; a pull from another remote refuses, naming that remote)
local join and a pull to
run again; a pull's own journal is finished before either. Until then
the join's journal stops every other command, as any join's does.

**Applying a join in an automatic pull.** An [automatic
pull](#automatic-push-and-pull) applies a relevant join itself where
the person's consent to make one history of the two is already on
record, as two mappings that say the same:

* The pull is a fetch's, of one project: not a mapping that pulls
  everything (`--pull-all`: it would apply joins of projects nobody
  mapped), and not the pull a refused push runs to catch up.
* The join is applicable (Chains and conflicts, above), and the pull's
  project is one of its two. A relevant join of two other projects
  (the pull reached it through a worktree the remote moved) is passed
  over, for the pull of one of those to apply.
* Every refusal of the local join stands, and its mapping rule is read
  strictly: **both** projects have an automatic mapping, the two agree
  (rule 7 of "Joining two projects"), they name this remote, and pull
  is on. A project that isn't here has no mapping, so a join that
  would only write a redirect, or make the survivor's project from the
  remote's document, gets no exception; neither does a project that
  came back without one.
* The pull's own request is still good: its project's mapping is the
  one the request was made under and still usable (the remote is what
  the mapping was set up for).

All of it is checked under the join's locks, before the journal is
written, with the remote's state as the pull just saved it. The worker
holds its own lock, so the join doesn't take it; it takes every
remote's lock and the blob guard as any join does, giving up on a busy
guard as its transfers do (skipped).

What it can't apply ends as the reason says:

* **skipped**, retried later and reported after an hour, where a manual
  command or just time settles it: a mapping that pulls everything, a
  dropped project that came back, a busy PairDB, a remote with an
  unfinished push;
* **failed**, the request dropped and reported once with the reason,
  where a setting must change first or the two machines contradict
  each other, so that neither a later try nor a manual pull alone would
  pass: one mapping only, two that differ, a remote's list holding one
  of the two, a conflict.

One join is applied per pull, and the pull itself doesn't go on: its
consent was the old mapping's, which the join replaces (rule 7 writes
the survivor's mapping anew, under a new ID, and drops the queued
requests and cursors of both, pushes included). Dropping the request
would lose the fetch that met the join, since the new mapping's
baseline is the repository as it is now. So the journal of a worker's
join carries the pull (`continue`: its refs, when it was asked, its
polling window), and rule 7, after removing both states, writes the
survivor's state with that one request under the new mapping's ID,
due at once, and the join as the last pull's outcome (`joined`); the
state first, then the mapping, so a step repeated after a crash writes
both again or neither. The worker's next pass pulls under the new
mapping, and reports that pull's outcome. A second join into the same
project is applied by that pull, the same way.

A worker's journal is marked (`worker`), and unlike a person's it is
finished without one: nobody watches the worker, and a join's journal
stops every command, the ones that start the worker included. It is
finished by the next worker before anything else; by any command that
takes a lock set or the blob guard alone while holding nothing (a
sync, a hook, gc), as an automatic pull's journal is; and, as any
join's, by `pair-tree project join` or a manual pull from its remote.
Each replays the saved plan under the join's locks and decides nothing
again. A command that meets the journal while the worker is still
applying it waits ten seconds for it, then refuses. An unmarked journal
is left to the person, by the worker too. A read-only command finishes
nothing.

**Other machines that joined already** find the join applied, pull the
worktrees' `project` as a field both sides changed alike, and take the
survivor's longer log; the dropped project no longer comes back from
this remote, since the remote holds nothing under its ID.

**Older versions and checkpoints.** A version that doesn't know format
5 refuses the remote at the join's generation. So that it also refuses
once a [compaction](#compacting-the-generations) has removed that
generation, every compaction generation and checkpoint after `format5`
is of format 5, whatever else the state holds (a tombstoning delete
itself stays format 4); the checkpoint's `state` carries `format5` and
`joined`, left out when unset, so earlier checkpoints and an unfinished
compaction finished later keep their bytes. A view past `format5` is
cached only as `view-5.json`, the other four names removed first, so
an older version opening this PairDB reads the generations again and
refuses.

**What leaves the remote.** The dropped project's document was part of
generations; its alias batches (`p/proj_D/aliases/b/…`) are named by no
generation's state once the join is applied, so [remote
gc](#remote-garbage-collection) retires and removes them like any
unreachable payload, with its usual grace. A
[compaction](#compacting-the-generations) of format 6 forgets their
retirements once they are older than its cutoff, as every compaction
does a deleted object's: nothing can name a key under a dropped ID
again.

**`remote status`** lists the remote's joins with whether each is
applied here, and this machine's redirects the remote doesn't hold,
for projects it holds something of (the dropped project's document or
the survivor's).

Later work: previewing the pull that follows an unapplied
join (#122).

### Remote garbage collection

`pair-tree remote gc [NAME] [--grace DUR] [--dry-run] [--jobs N]`
removes from the remote the objects no generation can name any more:
the history of deleted threads and worktrees, and what a push uploaded
but never published (it lost the race for its number, or stopped). It
holds no lock on the remote, and other machines push and pull
meanwhile.

**Reachable** at generation `M`: `format.json`, every generation, and,
at its location, every batch of every log of an object the remote's
state holds, every start of a worktree it holds, and every blob those
batches' records and starts name. Selections and restricted remotes
change nothing here: what is reachable is what the generations name,
whichever machine published each part.

**Locations and retirement.** A payload's **key** is what the
generations name it by (`blobs/<sha>`, `w/<wt>/start`, a batch's key);
its **location** is the key itself, or `rehome/<r>/<key>` once a
generation `r` **retired** it (the latest such `r`). A format-2
generation's `"retire":[…]` lists the locations it retires; the
remote's state keeps, per key, the generations that retired it. Every
reader and writer reaches a payload at its location in the generation
it read: push's existence checks and uploads, the check of an
interrupted push's objects (at the generation before the intent's), pull's
downloads, the ownership index. A location once retired is never a
location again: a later retirement of the same key gives it
`rehome/<r2>/<key>`, with `r2` a later generation.

**Steps.** Under the remote's lock, on an unrestricted configuration
(gc reads every project's history, so a remote this machine restricts
refuses it), and never while a pull's journal exists (gc and delete save
the receipt's `read`, which recovery would take for a finished pull):

1. Settle an interrupted push's intent (Push), and read the generations
   to the last, `M`. Read every reachable batch and start, from PairDB
   when it has the same batch (ID and digest) or start (digest), else
   downloaded into the remote's staging folder, to collect the blobs
   they name.
2. **List** the remote's `blobs/`, `w/`, `t/`, `p/` and `rehome/`
   objects (never `gen/` or `ckpt/`, which only a
   [compaction](#compacting-the-generations) removes). A key of no known shape is left alone, with a warning; so is
   a `rehome/<r>/…` with `r > M` (a generation gc hasn't read may have
   made it a location). Each listed object not reachable at `M` is
   either a **location** (the current location of its key: it needs
   retiring) or **dead** (a location a generation retired, or a key no
   generation made a location there: an upload that arrived after its
   key moved; or a rehomed location of a batch or start of a deleted
   object, or an alias batch of a project joined into another, whose
   retirements a compaction forgot, which counts as retired at the
   time that compaction kept for the object or the join, also once the
   key was retired again since, leaving that location no retirement on
   record). The current location of a key is a location even then,
   whether the key itself or a rehomed one a kept retirement moved it
   to, for a deleted object or a joined project alike: the retirements
   forgotten may all be from before the delete or join (an orphan
   batch's, or a sibling key's), so it may be a payload the delete or
   join left that no generation retired, and only a retirement from now
   keeps the grace for a reader of it. One gap remains: a key whose
   only retirement was forgotten has the key itself as its current
   location again, so a payload live at the rehomed location that
   retirement made, until the delete or join, counts as retired at
   `forgot`; only a later compaction format could keep it.
3. **Retire.** If any listed object is an unreachable location, create
   generation `M+1`, of format 2, retiring every one of them, and save
   the receipt's `read` there (as a push does) and the view. If another
   machine took the number, go back to step 1 (at most eight times).
   Then each of them is dead.
4. **Sweep**: delete the dead objects, `--jobs` at a time, except those
   a generation retired less than `--grace` ago (24 hours by default; its
   `time`); a dead object no generation retired goes at once. Deleting
   one that is already gone is done.

**Why nothing live is deleted.** Every generation is created with one
create-if-absent of the next number, by a writer that read every
generation before it. A generation created before gc's retirement is
among those gc read, so what it names is reachable and not retired. A
writer that creates a generation after it read the retirement, so it
uses the new locations: it uploads there, or finds there what another
writer put there since. A writer that read less loses the number and
reads on. An interrupted push's intent is created only as the next
generation after the one its push read, so a retirement after it takes
its number (the intent is dropped, as for any taken number) or comes
after it (and reads it). gc deletes only dead objects, and a dead
location never becomes a location again, so a delete that is slow,
retried, repeated by another gc, or issued long after (a paused
process) can only remove bytes nothing will name: no clock, version or
completion marker matters to that, and an interrupted gc leaves a valid
remote for the next to finish. gc never deletes a generation; a
[compaction](#compacting-the-generations) does, and a writer whose
number a compaction removed before it created it has lost the number
like any other (Writers, there), before it sweeps anything.

**Stale readers.** A pull reads every generation before it downloads
anything, and downloads only before it writes a journal; a journal's
objects are staged here and never read from the remote again. A pull
whose generations are older than a delete and a gc that followed it
(more than `--grace` old, with the default, unless gc ran with less)
may find an object missing from its location: it reads on, and if a
later generation retired that location it plans again from there,
where the object is no longer needed (or has a new location); if not,
it is damage. A push's existence checks and an interrupted push's
check read locations of the generation the push read, and a
retirement after it takes the number they would publish. The
ownership index, `remote delete` and gc's own reading of reachable
batches and starts (another machine's delete and gc may run between
its reading the generations and the payloads) read the same way as a
pull.

**Dry run.** `remote gc --dry-run` reads and lists as step 1 and 2 do,
without settling an interrupted push (it says one is waiting, and
reads from the receipt's generation), and prints the generation it read, the reachable objects, the
unreachable ones by kind (blobs, starts, batches) split into those it
would retire, those it would delete, and those the grace keeps (with
when they can go), and the unknown keys it leaves; it writes nothing on
the remote (downloads still go to the staging folder, as a pull's dry
run's do). `--json` prints the same.

**Retention.** History an object the remote holds is kept whole: what
goes is what nothing can name. The generations themselves, and the
retirements of deleted objects' keys, go with `remote compact`
([Compacting the generations](#compacting-the-generations)). A thread
whose worktrees kept history refers to is deleted with `remote delete
--tombstone` ([Remote tombstones](#remote-tombstones)), which keeps
those worktrees' history, and `remote trim-tombstones` cuts it to what
is referred to ([Trimming tombstones](#trimming-tombstones));
forgetting the retirements of blobs (issue #116) is left to later
work. The worker of automatic push and pull runs gc and compaction
where a person turned that on ([Automatic
maintenance](#automatic-maintenance)).

**Backends.** Deleting needs the storage interface's `Delete`; on GCS
the principal needs `storage.objects.delete` (`roles/storage.objectAdmin`
on the bucket, or a custom role), which push and pull still don't: a
machine whose usual principal may only create and read can run gc
through a second remote name for the same bucket and prefix, with
`--credentials` naming one that may delete. A bucket with soft delete
(the default retention is seven days) or object versioning keeps
deleted objects, and bills them, until its own retention ends.

### Compacting the generations

`pair-tree remote compact [NAME] [--grace DUR] [--format 6] [--dry-run] [--jobs N]`
writes a **checkpoint**, the remote's whole state in one object, and
removes the generations behind it. Without it every generation is kept,
and a machine reading the remote for the first time replays them all.
Like gc it holds no lock on the remote, and other machines push, pull,
delete and collect meanwhile. It reads no payload, so a [restricted
remote](#restricted-remotes) may run it.

**The compaction generation.** A compaction takes the next number like
any other writer, with a generation of format 3 (of format 4, like its
checkpoint, once the remote's state records a format-4 delete: [Remote
tombstones](#remote-tombstones), Older versions; of format 5 once it
records a published join: [Publishing a join](#publishing-a-join)):

```json
{"format":3,"gen":42,"prev":"…","time":"…",
 "compact":{"forget_before":"<time>","checkpoint":"<sha256 of ckpt/000000000042>"}}
```

Applying it changes the state in three ways, each a function of the
generations alone:

* The first one on a remote becomes its **fence** (`fence` in the
  state): generations 1 to the fence are never removed.
* It **forgets retirements** of deleted objects' own keys: for each
  batch key and start key under an object in `deleted`, if every
  generation that retired one of its locations has a `time` before
  `forget_before`, the key's retirements leave the state, and the
  object's `forgot` becomes the latest of its earlier value and every
  one of those times (generations' times needn't rise with their
  numbers). A deleted object is never published again
  ([Deleting on a remote](#deleting-on-a-remote)), so no generation
  will name those keys: forgetting them can't make one a location
  again, whatever any clock says. gc treats an object it lists under
  such a key, at a rehomed location that isn't its current one, as
  dead, retired at `forgot`, so its grace for slow readers still
  holds; one at its current location it retires again, from now
  (above: `forgot` may come from retirements made before the delete,
  which say nothing of what the delete left) (`forget_before` is the compaction's time less `--grace`,
  24 hours by default). Times of generations no retirement refers to
  any more leave the state too.
* A compaction generation **of format 6** forgets, by the same rule,
  the retirements of the alias batches of a project a generation
  [joined into another](#publishing-a-join): a later generation naming
  that project's log is damage, so their keys can't come back either,
  and the join's entry in `joined` takes the `forgot`. Only format 6
  does: a version that writes formats 3 to 5 replays those compaction
  generations by the rule above alone, and every reader must compute
  the same state from the same generations. A remote's compactions are
  of format 6 from its first format-6 generation on: a
  [trim](#trimming-tombstones), or a compaction a person runs with
  `--format 6`, which writes the compaction generation in format 6
  where the remote's history asks for an earlier one (that generation
  is then the state's `format6`). Such a run writes a compaction
  generation even when none follows the newest checkpoint, and after
  finishing an interrupted compaction of an earlier format it runs
  once more for its own. Either way versions without format 6
  refuse the remote from there on. The automatic worker never asks for
  a format.
* Retirements of blobs, and of batch and start keys of objects the
  remote still holds (an upload never published), **stay**: such a key
  can be named again, and "a location once retired is never a location
  again" is what makes a slow gc delete harmless. Forgetting those needs
  the location of every reachable blob in the state, and is left to
  later work.

**The checkpoint** `ckpt/<K>` of compaction generation `K` is

```json
{"format":3,"gen":42,
 "history":["<digest of generation 1>", …, "<digest of generation 41>"],
 "state":{"gen":42,"logs":{…},"docs":{…},"starts":{…},"deleted":{…},
          "retired":{…},"retire_times":{…},"fence":17}}
```

the state after applying `K` (without `K`'s own digest, which depends on
the checkpoint's) and the digest of every generation before it. Its
bytes are a function of generations 1 to `K-1` and `K`'s other fields,
so the compactor computes them first and puts their digest in `K`: the
generation that wins the number pins its checkpoint. The object is
written after `K` is created, with create-if-absent, by the compactor or
by any later compaction that finds `K` without one (it computes the same
bytes). A reader checks a checkpoint's bytes against the digest in
`gen/<K>`, which is kept as long as the checkpoint is; a checkpoint
that doesn't match is damage, and nothing is read from it or removed
behind it.

So that any machine computes the same bytes, a checkpoint is written in
one **canonical encoding**: UTF-8 JSON without whitespace; every
object's members in ascending byte order of their names (a document's
fields too); strings as Go's `encoding/json` writes them with HTML
escaping off; times in UTC, RFC 3339 with at most nine fractional
digits and no trailing zeros. A document keeps every field the
generations gave it, and each field's value byte for byte as the
generation wrote it, less any whitespace between its tokens: a zero, a
`null` or an empty string is a value (fields merge by presence as well
as value), and fields are compared as bytes, so a value's own escapes
and the order of its members stay as written. Of the
checkpoint's own members, `logs`, `docs` and `starts` are always
present, and `deleted`, `retired`, `retire_times`, `fence` and a
deleted object's or a join's `forgot` are left out when empty. A
test holds a checkpoint's bytes and digest for a fixed chain (a
document with a zero field in it), so a
change to the encoding can't pass unnoticed. A compactor that computes
other bytes than the digest a checkpoint-less `K` pins (another
version's encoding, were it ever to differ) doesn't write them: it
leaves `K` as an ordinary link and compacts anew with the next number,
so an unfinished compaction can't block later ones.

**What is removed**, once `ckpt/<K>` is on the remote and matches:
`gen/<n>` for every `n` after the fence and before `K`, and every older
checkpoint. Generations 1 to the fence stay for good, whole (their size
is fixed on the day of the first compaction); `format.json` never
changes.

**Older versions.** A version that doesn't know format 3 reads the
generations from its cache or from the first one, and stops at the
fence, which is always there with everything before it: it can't take a
removed generation for the end of the chain, and it can't create a
generation after the fence, since it can't apply the fence. That holds
for a process paused before the first compaction too: the number it
would create is taken. So that an older version opening this PairDB
finds no cache past the fence, a view that has passed one is saved only
as `view-3.json`, and `view.json` and `view-2.json` are removed first:
the older version then replays from generation 1 and refuses.

**Readers.** Reading the remote starts by listing `ckpt/`. The newest
checkpoint `C` is read and checked against `gen/<C>`, by every reader,
whatever it has cached (a machine must not go on publishing to a remote
a new machine would refuse); if either is missing, or they don't match
(they are read in two requests, and a stray can take the generation's
number between them), the reader lists again: a newer checkpoint
replaced it, and it starts over with that one; the same checkpoint
still the newest, without its object or its generation or not the one
its generation names, is damage. Then:

* a receipt that has read nothing (`R = 0`) has nothing to recognize;
* a receipt read to `R > C` is recognized as before: `gen/<R>` must
  be there with the receipt's digest. If it is missing or differs, the
  reader lists `ckpt/` again before refusing: a newer checkpoint that
  covers `R` decides instead;
* a receipt read to `R = C` is recognized by `gen/<C>`'s digest, and
  one read to `R < C` by `history[R]`, which must be its digest (else
  the remote isn't the one this machine read, and everything refuses as
  it does today). Its agreed values, and how far it pulled (`gen`),
  keep their meaning: what is behind is derived from the state, not
  from which generations were read;
* the state is the cache when it is at the receipt's generation, else
  the checkpoint's; then the generations after it (from a cached state
  before `C`, the first missing one leads to the checkpoint, as below).
  A whole pull lists the objects deleted here that the remote changed
  since the receipt by comparing the two states; with a receipt behind
  `C` and no cache of its state, what changed between is unknown, and
  it lists every object deleted here that the remote holds.

**A generation read counts only if, afterwards, no checkpoint is past
it.** A generation is removed only after a checkpoint past it exists,
and from then on one always does; an object found at a removed number
is a stray (Writers, below). So when the next generation is missing, a
reader lists `ckpt/` again before taking that for the end of the chain:
with a checkpoint newer than its state it starts over from that
checkpoint; with none, the generation wasn't there when it looked, and
none of those it read was behind a checkpoint. A generation that
doesn't follow the one before is treated the same way, and is damage
when no newer checkpoint explains it. Past a fence a missing generation
can also be one a compaction removed, so a reader past the fence that
finds no next generation and no newer checkpoint lists `gen/` too: a
later generation there, with still neither the next one nor a
checkpoint past the reader's state, means the checkpoint that replaced
the missing ones is lost. That is damage (taking the reader's state for
the remote's would roll it back, and its next write would fork the
chain), and a compaction refuses the same way. For the same reason
every reader, before it trusts a cached state, and whoever settles an
interrupted push's intent (a push, a pull, or a change of the remote's
settings that discards it), lists `gen/` once and checks that no generation is
missing between the newest checkpoint (the first generation without
one) and the last one listed; a number the listing left out is asked
for by name, and the checkpoints are listed again, before it is called
lost. (A state at or past the newest
checkpoint holds no stray: a stray lies before a checkpoint, and the
checkpoint's own generation, which only a later checkpoint removes,
doesn't follow one.)

**Writers.** Whoever creates a generation (push, an interrupted push's
recovery, `remote delete`, gc's retirement, a compaction) lists `ckpt/`
after its create succeeds. If a checkpoint past its number exists, the
real generation of that number was removed between its read and its
create, and what it wrote is a stray nothing reads: unless the
checkpoint's history gives its own digest for that number, it has lost
the number, exactly as if another machine had taken it; nothing is
reported, saved in the receipt or agreed. It removes the stray if it
may (a machine that pushes needn't be allowed to delete). A stray left
there, or by a writer that stopped before this check, is behind a
checkpoint, where no reader or compactor looks; the next compaction
removes it. So
no clock or grace protects the chain: a paused writer can put an object
at a removed number, but can't publish with it.

**Interrupted pushes and pulls.** A push intent for generation `g`
behind a checkpoint is settled by `history[g]` (Push). The same rule
holds whatever recovery finds when it reads `gen/<g>`, the intent's
bytes, other bytes or nothing: it lists `ckpt/` again before it records
the generation as this machine's, drops the intent, or creates the
generation from it, and a checkpoint past `g` decides by its history
(an object there may be a stray written from the same intent; nothing
there may be the published generation, removed since). So does the settling of an intent when a remote's
projects or GCS settings change. A pull's journal
is finished from what it staged here and the receipt, without the
remote, as before; the receipt it saves is recognized at the next
exchange like any other.

**Steps**, under the remote's lock, never while a pull's journal exists
(a compaction saves the receipt's `read`, as gc does):

1. Settle an interrupted push's intent, find the newest checkpoint, and
   read every generation after it (from the first, without one),
   keeping their digests.
2. If the last compaction generation after the newest checkpoint has
   no checkpoint (an interrupted compaction's) and the bytes computed
   for it have the digest it pins, it is the one to finish. Else, if
   generations follow the newest checkpoint, create the compaction
   generation `K` as the next one; if another machine took the number,
   go back to step 1 (at most eight times). Else no checkpoint is
   written, and `K` is the newest checkpoint, if there is one.
3. Create `ckpt/<K>` if step 2 chose or created `K`; if it is there
   already, its bytes must be the ones computed.
4. Save the receipt's `read` at `K` if step 2 created it, and the view.
5. With a checkpoint `K` (new, finished or found), list `gen/` and
   `ckpt/`, and delete what it replaces, `--jobs` at a time: so a
   compaction that stopped here, or a stray written since, is cleaned
   up by the next run even when nothing new is compacted. Deleting one
   that is gone is done; a key of no known shape is left, with a
   warning.

Each step can be repeated, and a compaction interrupted anywhere leaves
a remote every machine reads: before step 3 the old checkpoint (or the
whole chain) is still there, and after it the new one is. `--dry-run`
reads as step 1 does, without settling an interrupted push, and prints
the generation read, the checkpoint it would write or finish, the
retirements it would forget and the objects it would delete.

**Backends.** Compaction needs `Delete`, as gc does (on GCS,
`storage.objects.delete`).

### Automatic maintenance

`pair-tree remote maintain NAME [--gc] [--compact] [--every DUR]
[--grace DUR]` lets the worker of [automatic push and
pull](#automatic-push-and-pull) run `remote gc`, `remote compact` or
both on one remote name of this machine; `--off` takes it back, and no
flags show the setting and its last runs. It is off until turned on,
for each remote name: a project's `remote auto` says a project's
history may travel, not that a machine may delete objects of a remote
other projects and machines use.

**The setting** is `remotes/<name>/maintain.json`: an ID, new at every
write, the operations, the interval (`--every`, 7 days unless given, at
least 24 hours), the grace (`--grace`, 24 hours, also the least: a
shorter grace is a person's decision, made by running the command), and
what the remote was when it was written (its kind, location, endpoint
and billing project; not its credentials, which a second remote name
exists to vary). A setting whose remote no longer matches does nothing
and says so, until it is turned on again; so does one whose remote was
since [restricted](#restricted-remotes). Changing the remote back
restores nothing: turning maintenance on gives the remote's
configuration an ID (`config_id` in `remote.json`), which the setting
holds, and every write of the configuration that changes one of those
things, or whether it is restricted, clears it (a version of Pairtree
that doesn't know the ID drops it at any write). Turning it on is refused for a
restricted remote, for compaction as well as gc: a machine that sees
part of a remote doesn't maintain it unasked. Writing a setting removes
the state of the one before, so its operations are due at once. It
contacts no remote.

**When it runs.** `remotes/<name>/maintain-state.json` holds, for each
operation, the time of its next attempt and its last outcome, under the
setting's ID (a state under another ID is nobody's). An operation with
no state, or whose time has come, is due. Every dispatch (a sync, a
watch, a hook: whatever project it is for) starts the worker when
something is due, reading only local files, and at most once in ten
minutes for a remote (the start is written in the state first, and
cleared by the run that records an outcome, so a recorded next attempt
is when it is tried): a worker that cannot run, or dies before it
records, leaves the operation due, and a watch dispatches at every
tick. A state that can't be
written starts nothing and is a warning, once a process; the worker
writes the state before it runs an operation too, and passes over a
remote whose state it can't write, so that one doesn't hold up the
others. The worker does every
transfer that is due first; with none left it runs **one** due
operation (remotes by name, gc before compaction), then looks at the
transfers again. Its lock, which one worker holds, is the claim: there
is no claimed mark to go stale. After the run it writes the outcome and
the next attempt together, under the state lock, if the setting still
has the ID it started under.

**What a run may do.** An automatic gc or compaction is the manual one
with these differences:

* It waits at most 30 seconds for the remote name's lock (*skipped*,
  tried again with the worker's backoff, from a minute up, never past
  the interval).
* Under that lock, before the remote is opened, the setting is read
  again: another ID, or a remote it no longer fits, and nothing runs or
  is recorded.
* An interrupted push's intent is left for a manual push or pull to
  settle, and so is a pull's journal: finishing them is decided by
  whoever was interrupted (*skipped*, tried again with backoff, and
  said once, as a warning). While a join's journal waits, nothing is
  started for maintenance, unless the journal is one a worker left:
  then the worker is started, at most once in ten minutes, and finishes
  it as any worker does.
* A compaction of a remote without a fence is not made (*skipped*,
  looked at again an interval later): the first compaction makes older
  versions refuse the remote, which a person decides by running `remote
  compact` once. The fence is read from the chain the compaction just
  replayed and checked, not from a cached view; a compaction generation
  whose checkpoint was never written is a fence, and is finished.
* A failure that waits for a person (the remote's history doesn't match
  what this machine read, a restricted remote) is tried again an
  interval later; any other failure with backoff.

An automatic gc's first retiring generation is format 2, as a manual
one's is: turning `--gc` on says that every machine using the remote
must read it.

**Interruption.** A worker that dies before the run leaves the
operation due. One that dies inside gc or compaction leaves what the
manual command would ([Remote garbage
collection](#remote-garbage-collection), [Compacting the
generations](#compacting-the-generations)): both are finished by
running again. One that dies before recording leaves the operation due,
and the next run finds nothing, or little, to do.

**Reporting.** `remote maintain NAME` and `remote status NAME` show the
setting, why it does nothing if it doesn't, and each operation's last
outcome and next attempt. A failure, or an outcome that waits for a
person, is a warning at the next sync, once; the same outcome found
again an interval later isn't said again. `remote auto` stays a
project's.

On GCS both operations need `storage.objects.delete`: maintenance is
turned on for the remote name whose credentials have it.

### Garbage collection and remotes

Pulled history is ordinary history: gc's roots are unchanged, and gc
refuses while a pull's journal exists; it never reads a remote's staging
folder ([Staging](#staging)). Local gc never needs a remote, and `remote
gc` never touches PairDB's blobs: each collects only its own store.

### Commands

```
pair-tree remote add [--kind folder|gcs] NAME DIR|gs://BUCKET[/PREFIX] [--only-project REF]... [--credentials FILE]
                                   a folder remote: creates DIR and its
                                   format.json if missing or empty, refuses
                                   a folder that isn't a remote; a gs://
                                   URL is a GCS remote (GCS backend). The
                                   kind follows from the target; --kind,
                                   if given, must agree. --only-project
                                   limits it to those projects
                                   (Restricted remotes); --credentials
                                   gives a GCS remote its own
                                   credentials file (GCS backend)
pair-tree remote projects NAME [--only-project REF]... [--unrestricted] [--discard-intent]
                                   replaces (or removes) the list of
                                   projects a remote is limited to; with
                                   no flag, prints it
pair-tree remote credentials NAME [--file FILE | --adc]
                                   a GCS remote's credentials file (GCS
                                   backend); with no flag, prints it
pair-tree remote list
pair-tree remote remove NAME       forgets the remote here; the remote keeps
                                   everything
pair-tree remote push [NAME] --all | (--project[=REF] | --thread T | --worktree W)...
                       [--dry-run]       a selection publishes what it names,
                                         closed over its references (Push
                                         selections)
pair-tree remote pull [NAME] [--all | (--project[=REF] | --thread T | --worktree W)...]
                       [--fork] [--ours SPEC]... [--theirs SPEC]...
                       [--apply-deletes] [--dry-run]
                                         a selection brings in what it names,
                                         closed over its references (Pull
                                         selections); --fork splits diverged
                                         logs (Divergence); --ours/--theirs
                                         settle conflicting fields;
                                         --apply-deletes deletes the copies
                                         here of what the remote deleted
                                         (Applying a delete here)
pair-tree remote delete [NAME] (--thread T | --worktree W)... [--tombstone] [--dry-run]
                                   deletes threads (with the worktrees
                                   they own) and worktrees from the
                                   remote, not here (Deleting on a
                                   remote); --tombstone keeps, frozen
                                   and ownerless, the worktrees kept
                                   history needs (Remote tombstones)
pair-tree remote publish-join NAME DROPPED SURVIVOR [DROPPED SURVIVOR]…
                         [--dry-run] [--jobs N]
                                   publishes project joins made here,
                                   in the order given, so pulls apply
                                   them and the dropped projects leave
                                   the remote (Publishing a join)
pair-tree remote gc [NAME] [--grace DUR] [--dry-run] [--jobs N]
                                   removes from the remote what no
                                   generation can name any more (Remote
                                   garbage collection)
pair-tree remote compact [NAME] [--grace DUR] [--format 6] [--dry-run] [--jobs N]
                                   writes a checkpoint of the remote's
                                   state and removes the generations
                                   behind it (Compacting the
                                   generations)
pair-tree remote trim-tombstones [NAME] [--dry-run] [--jobs N]
                                   cuts each tombstone's log to what
                                   kept history refers to (Trimming
                                   tombstones)
pair-tree remote maintain NAME [--gc] [--compact] [--every DUR] [--grace DUR]
                       | --off     the remote's gc and compaction run by
                                   the automatic worker (Automatic
                                   maintenance); with no switch, prints
                                   the setting and its last runs
pair-tree remote auto [NAME] [--project[=REF]] [--git-remote R]... [--push] [--pull] [--pull-all]
                       | --off     a project's automatic push and pull
                                   (Automatic push and pull); with no
                                   switch, prints the mapping
pair-tree remote status [NAME]     per thread, worktree and project: in sync,
                                   ahead (to push), behind (to pull), local
                                   only (never pushed), deleted here,
                                   deleted or tombstoned on the remote,
                                   or diverged; and a staging folder an
                                   unfinished pull left (Staging); reads
                                   the remote, writes nothing
```

`NAME` may be left out when there is one remote. `--json` gives
machine-readable output. Push and pull exit 1 on a refusal.

### Later

What this slice leaves room for: other backends behind the same interface
(an artifact repository, a Git host); resumable uploads for large objects
and ranged reads that resume a failed download, for GCS;
pulling a selection (a project's history only, so an automatic pull of a
shared remote needn't refuse other projects' history); sharing threads with other people (a remote per
audience, so a generation chain never names what its readers can't read,
with the backend's own access control); claims that stop two people writing
one worktree before they diverge; applying a remote delete to the copies
other machines hold,
forgetting the retirements of blobs (a location for every reachable blob
in the state), replacing the generations before a fence with stubs (a
compare-and-replace storage operation), and running remote gc and
compaction automatically (its own consent per machine and remote, off by
default); publishing joins automatically, previewing a pull over a
join not applied yet, and
forgetting the retirements of a joined project's alias batches; and live
collaboration, which needs notifications that a generation chain alone
doesn't give.

## Agent blame

`pair-tree blame FILE` attributes each line to the thread, person or agent,
and time of the edit that last wrote it, by replaying the file's history with
a line diff (`internal/difftext`).

`--why` answers the question blame is usually asked for in one step. It
shows the same lines in runs: adjacent lines of one turn by one author
(or of one edit made outside a turn, or of one commit, for lines no
edit is known for), each under a header with the author, the turn or
record or commit, the time and the lines, and below it the reason:

* for a turn, the start of the message that opened it: its first three
  lines that aren't blank, each cut to 100 characters, and when that
  left something out, the command that shows the whole message
  (`pair-tree thread show THREAD --messages EVENT-EVENT --all`; `--all`
  because the turn may be one a revert hid, whose guest edits in
  another worktree stay). Three lines
  are enough to recognise a request, and a whole prompt (a pasted log,
  a hand-back's report) would bury the lines being blamed. The agent's
  reply isn't shown: it says what was done, which the lines show;
* for a commit, its subject, whole;
* for a turn, also the [notes](#thread-notes) recorded in it up to the
  run's latest edit;
* for an edit made outside any turn, a line not recorded yet, or a turn
  whose conversation was deleted or doesn't hold it: a note saying so,
  since nothing recorded says why.

`--json` adds the runs (`runs`: first and last line, author, thread and
event or worktree and record or commit, the excerpt and whether it was
cut) to the usual result. The grouping is the command's presentation:
the blame itself is unchanged. In the text form, what people and other
machines wrote (authors, prompts, subjects) is printed with control
characters escaped; `--json` has it as it is.

* The file is the one on disk in a checkout. Its recorded history is the
  checkout's worktree at the checkout's last sync (`synced.seq`), and the
  version that sync left on disk (its view: conflicts in their disk form)
  is diffed against the disk: lines on disk that the last sync didn't
  record are reported as `unrecorded`, and so is a file the last sync
  didn't write there. A file a conflict's disk form shows below the
  conflict (one side's subtree) is blamed through the conflict's sides.
* The replay walks the worktree's log back from that sequence to the
  path's first write, then forward: at each edit, lines the edit's file
  shares with the version before it (by the line diff) keep their
  attribution, and the others are the edit's. A conflict entry is replayed
  in its disk form (the file with conflict markers, or ours at the path).
* **Renames** are followed back to the path's first write.
* **Forks**: the replay starts from `start.json`; lines that were already
  there at the fork are blamed by continuing in the parent worktree at the
  fork sequence.
* **Merges**: lines a `merge` edit took from the source are blamed by
  continuing in the source worktree at the `src` sequence. A `conflict`
  edit a merge made takes its theirs lines from the merge record's source
  the same way, its ours lines from the version it replaced, and its
  markers are its own. Lines written by conflict resolution are attributed
  to the resolving edit; the lines it kept keep theirs, and so do lines of
  a side it took that the disk form didn't show (the state before the
  batch that made the conflict, and the merge's source, are searched
  too; a conflict a revert restored or a fork copied into its start is
  followed to where it was made). When the resolution took one side's
  entry whole (`--ours`, `--theirs`, or the same type and bytes), that
  side's attribution comes first, ahead of the disk form's. Sides are
  matched by their entry at the path, so a file and a symlink with the
  same bytes are told apart.
* **Reverts**: a `revert` edit restores the state its `src` names. The
  lines it brings back are blamed as they were there, so they stay
  credited to the edits that first wrote them; only lines found nowhere
  there are the revert's. (A revert undoes; it doesn't author.) Revert
  edits recorded before `src` existed fall back to the last earlier
  version with the same entry. An undo edit (one with `undo`) restores
  its `src` the same way, unless it was replayed: when the path has
  edits between `src` and the undo edit that the undo replayed (told
  from the log by the undo's own rule: not the ones it lists, nor an
  undo pair wholly between; no field marks it). Then the version it
  replaced comes first, without its lines credited to an edit the undo
  skipped (the replay never kept those: a later edit that kept such a
  line as it was is a change that didn't add it, and a revert that
  could have brought one back refuses the undo), so lines the
  replay kept stay credited to the later edits that wrote them, then
  `src` and the state before each edit it lists, so lines it brought
  back are credited to their first authors; lines found nowhere are the
  undo edit's.
* **Checked-out commits**: a `checkout` edit's lines that the version
  it replaced has keep their attribution; the others are blamed through
  its `commit` at its path, as `--revision` blames that commit (`git
  blame` there, then an alias, the commit record's exact match, an
  inferred rewrite or the nearest version: see [Commits](#commits)), in
  the checkout's repository. Lines nothing places there are `git-only`
  with the commit `git blame` gives. When the repository doesn't have
  the commit, the lines are the checkout edit's own. While a commit is
  being followed (inside `--revision`, or within this following), a
  checkout edit's lines are `git-only` with its commit instead of being
  followed again, so following never loops.
* Lines from the import have no Pairtree record: they are reported as
  `git-only`, with the commit from `git blame` of the worktree's base commit
  (run with the start's contents, so lines a working copy had uncommitted
  have no commit).
* Each recorded line names its edit: worktree and sequence, the path and
  line number in the file that edit wrote, op, origin, author, thread,
  time, and the **event**: the user message whose turn the edit was made
  in, so `thread show T --messages E-E` shows what it was written for.
  An edit made outside any turn has no event, and blame shows its
  worktree and sequence instead of thread and event. The edit's `event`
  says which; for an edit recorded before edits had it, the event is the
  thread's last user message recorded before the edit (the last whose
  `heads` for the worktree are below the edit's sequence), unless an
  agent message or a revert (either of which ends a turn), or the
  worktree's detach or attach, came between them; a revert's own edits
  have none.
* A guest edit (see [Guest checkouts](#guest-checkouts)) names the
  guest session's thread and turn, and blame shows them, marking it a
  guest's (`guest` in `--json`); an `unknown` edit with no thread shows
  its worktree and sequence.
* `-L A,B` shows lines `A` to `B`; `--json` gives the lines with their
  status (`recorded`, `git-only` or `unrecorded`), edit and commit. Binary
  files are refused.

Blame reads each worktree's log once per run and memoizes the blame of
each version it computes, so a file with hundreds of edits takes tens of
milliseconds.

### Commits

When a sync sees new commits in a checkout, it writes a `commit` record for
each, after its transactions, as one batch, and adds them to the project's
`commits.jsonl` index. The checkout record keeps `commit`, the commit `HEAD`
pointed at when a sync last looked: while `HEAD` hasn't moved, there is
nothing to do, and a sync costs one `git rev-parse`. `status` makes the
same comparison and reports a moved `HEAD` as something the next sync
records, so `watch` syncs for it. New commits are
`git rev-list HEAD --not <base commit> <recorded commits>` (the worktree's
commit records but `brought` ones, and the checkout's `commit`, those the
repository holds), less the commits this checkout recorded as `brought`,
which stays bounded after a rebase or amend because the base commit is
always excluded. The walk stops at 1000 commits with a warning, recording
the newest 1000; the older ones are their ancestors, so they are never
walked again. Commit records change no path: a checkout that was in step
with the head moves its `synced.seq` past them. A revert's syncs leave
commits to the next sync.

For every path a commit added or changed (against its first parent),
where the worktree has written that path, the sync hashes the committed
blob and looks for the newest edit to that path with the same content
(type and bytes; for a gitlink, the newest edit that wrote the same
commit there, in a worktree that records gitlinks). This works for partial staging, several commits seen at
once, and amended or rebased commits whose content was recorded before.
Commits that bring nothing the worktree wrote (an upstream pull) are
recorded too, with no paths, so they aren't walked again. A `checkout`
edit is never matched: its content was the commit's, not the worktree's
work. The record of a commit a proved move brought (see [Checked-out
commits](#checked-out-commits)) has `brought: true` and no paths, so the
worktree that only saw it never claims its lines; the commit index keeps
the flag. Such a record only stops the checkout that wrote it from recording
the commit again (its ancestors are still walked): another checkout of the same worktree (where
the commit may have been made) still records it with its matches.

`blame --revision REV` runs `git blame` on the revision (without textconv
drivers: lines are mapped onto the blob's raw bytes). The path is taken
lexically, in the repository of the current folder when it is below it
(else of the deepest folder reached from the root without following a
symbolic link below a folder holding `.git`), so it may be gone from
disk, or be a symlink or a nested repository now. For lines from a
commit with a recorded match, it **replays the file's history up to the
matched edit** to get per-line attribution, then maps those lines onto the
committed file. Where the committed file has no exact match, it diffs
against the nearest recorded version (the file in the worktree's state at
the commit record; never a `brought` record's, whose state there is only
what the move brought) and reports lines it can't match as `git-only`,
with the commit. Lines from commits no sync recorded are `git-only` with their commit,
unless they are followed to the commits they rewrote (see [Rewritten
commits](#rewritten-commits)).

The project index is how blame works outside the checkout that made the
commits, such as in your project folder after `git push local`: any folder of
the same project resolves commit SHAs through `commits.jsonl`. A folder
that isn't a checkout finds its project from its identity, as `worktree
create` does.

The index is a cache that can always be rebuilt from the worktree logs, so it
never has to be written in step with them. Each line of `commits.jsonl` is a
commit record of one of the project's worktrees (`commit`, `worktree`, `seq`,
`paths`). `commits-index.json` records the offset of the end of
`commits.jsonl` it describes (`end`) and, for each worktree of the project,
the last log sequence the index has covered and the log offset after it.
Under the project lock, a reader or writer first catches the index up: it
scans each worktree's log past that offset for `commit` records, appends
them to `commits.jsonl` in one batch, and advances the marks. A crash between a `commit`
record and its index entry is repaired by the next catch-up. An index whose
marks are missing or unreadable, whose `end` isn't the log's, whose log is
damaged, or that names a worktree that is gone, or whose mark for a worktree
doesn't fall on a batch of a log that reads from its start, is deleted
(marks first) and rebuilt from every log. `sync` catches the index up after releasing its
locks (a failure is a warning); hooks leave it to the next reader.

#### Rewritten commits

A commit that copies recorded work under a new id (a squash or rebase
merge made on GitHub, a cherry-pick, a rebase no checkout's `HEAD`
reached) has no commit record of its own, or one whose paths name only
the edits that brought it into another checkout. `blame --revision`
follows such a commit to the commits it rewrote, so its lines keep the
edits and turns that wrote them. Git still says where each line is:
`--revision` shows the commit, path and line `git blame` gives, and
following only changes which edit that commit's line is credited to.

Only lines the rewriting commit introduced are followed, and only through
a **verified correspondence** of changes: a source change (from a base
commit to a source tip) and the rewriting commit's change (from its first
parent) must change the same paths with the same modes, and, per path,
`difftext.Diff` of the old and new versions must give the same sequence
of changes: the same deleted and inserted lines, each with the same three
lines of context before and after it in the old version, compared byte
for byte (a change at a file's start or end matches only one at the same
edge). Placement must be unambiguous: when a path's old versions are the
same blob on both sides, corresponding changes must also be at the same
place; when they differ, each change's window in the old version (its
context before, deleted lines and context after) must occur exactly once
in that old version, on both sides, else the path doesn't correspond, so
an edit to the first of two identical blocks is never credited to the
second. Positions may differ, so a change upstream elsewhere in the same
file doesn't stop the match. A path whose old and new versions are the
same blobs on both sides corresponds line for line; binary files,
symlinks and gitlinks correspond only when their blobs (or commits) are
the same on both sides, and give no lines. Each inserted line of a
matched change maps to the inserted line at the same place in the source
tip's file, which is blamed as `--revision` blames any commit (`git blame`
at the source tip names the commit in the source range that wrote the
line, whose record leads to the edit), so a squash of several turns
credits each line to its own turn. Following a source that was itself
rewritten works the same way, at most eight commits deep, never through a
commit already being followed.

A line `git blame` credits to commit C at path P is attributed by the
first of these that applies:

1. **An alias** of C (below) decides alone: a line its spans cover whose
   bound record still resolves gets that record's edit, and every other
   line of C is `git-only`, even if C has a commit record of its own.
2. **C's commit record** with an exact match for P (see above).
3. **An inferred rewrite**, found locally from the project's commit index
   and the repository, without anything stored: when C has one parent,
   every indexed commit T the repository holds (with a record that isn't
   `brought`: a commit only ever brought leads to no edit) that isn't an ancestor of
   C's parent and isn't newer than C (committer time, with a day's slack)
   is a candidate source tip, with two bases: T's first parent (a
   rebase or cherry-pick of T) and the merge base of T and C's parent,
   when it is the only one (a squash of the branch ending at T, so the
   tip needn't have touched P itself). Candidates are shortlisted by the
   paths their changes touch; past 50 left after that, inference gives
   nothing for C (with a warning), since a candidate it didn't verify
   could disagree. A line maps through every verified source; when they
   don't all lead to the same edit, it is `git-only`.
   Inference needs the source commits in the repository.
4. **The nearest recorded version** (C's commit record without an exact
   match for P), as above, for the lines 3 didn't place.

Lines none of these place are `git-only` with C. In `--json`, a line
credited by following names the source commit and how it was found
(`followed`: `commit` and `how`, `inferred` or `alias`).

**Aliases.** `pair-tree commit alias --from RANGE --to REV` says that
commit REV rewrites the commits of RANGE, a nonempty linear range (`A^..A`
for one commit; a single revision `A` means `A^..A`), and is what follows
a commit inference can't: an edited cherry-pick, a squash whose base
can't be found, a commit whose source commits will be pruned (they must
be in the repository when the alias is made; after that it no longer
needs them). Both are resolved in the repository of the current folder (any folder of
the project, as for `blame --revision`). The change from the range's base
to its tip and REV's change are paired path by path (paths with the same
new mode) and, per path, change by change: each of REV's changes is
paired with the source change it corresponds to as above, in any order,
when there is exactly one, and unmatched changes on either side are
skipped (placement as above already lets a change correspond to at most
one), so an edited cherry-pick keeps every change it kept, even in a
file whose blocks were reordered, and its own lines stay `git-only`. Each inserted line of a
paired change is resolved then, through `git blame` at the tip, to the
commit, path and line that wrote it, and on to the commit record that
matched that commit's file exactly (a worktree and the edit's sequence),
whose replayed version must have the committed file's hash and credit
the line to an edit. The alias stores the lines that resolve, as spans
bound to their record:

```json
{"kind": "alias", "to": "<sha>", "from": ["<sha>", "..."], "base": "<sha>",
 "time": "...", "author": "Ada",
 "paths": {"src/a.go": [{"line": 12, "n": 4, "commit": "<sha>",
                         "path": "src/a.go", "src_line": 30, "hash": "<sha256>",
                         "worktree": "wt_3f8h2n5r0b6d", "seq": 17}]}}
```

Blame reads the spans, not the repository: a span's line is credited only
through its bound record (that worktree's commit record of that commit,
matching that path at that sequence), if the version replayed there
still has the stored hash, else it is `git-only`; it never moves to
another worktree's record of the same content. So an alias gives the same
answer after the source commits are pruned, and credits only what it
verified when it was made. An alias with no line that resolves is
refused ("sync first"). An alias for a
commit takes precedence over the commit's own record, so it also corrects
a cherry-pick that a sync recorded as the person's edits.

Aliases are kept in `projects/<id>/commit-aliases.jsonl`, a framed log
appended under the project lock, one batch per command. A commit has at
most one alias: a new `alias` record for it replaces the old one, and
`commit alias remove --to REV` appends `{"kind": "unalias", "to":
"<sha>"}`. `commit alias list` shows the live ones, with how many lines
each maps and how many of those no longer resolve (their worktree or
record is gone, or the replayed hash differs). Aliases are what the
person said, not a cache: the commit index's rebuilds leave them alone.
They name commits and hashes of committed files, never blobs, so they are
no root for garbage collection, and they don't keep a deleted thread's
worktrees: lines through a deleted worktree become `git-only`.

**Pull requests.** `pair-tree commit alias --github PR` records the
aliases a pull request merged on GitHub needs, asking the GitHub CLI
(`gh`, with the person's own login) what was merged. PR is a number
(`12` or `#12`) or a URL `https://github.com/OWNER/REPO/pull/12`. The
repository is found among the remotes of the current folder's repository
(any folder of the project, as above) whose canonical URL (see [One
repository, many spellings](#one-repository-many-spellings)) is
`https://github.com/OWNER/REPO`, owner and name compared without case; only
github.com is covered. A number needs exactly one such repository among
the remotes (in a fork's clone, the fork and the upstream are two: give
the URL), and a URL must name one of them, else it refuses as the wrong
repository. Only the repository and the number go to GitHub, never
anything from PairDB, in two read-only calls, run with prompts, update
checks and colour off and `GH_REPO` and `GH_HOST` removed:

```sh
gh api --hostname github.com repos/OWNER/REPO/pulls/N
gh api --hostname github.com --paginate 'repos/OWNER/REPO/pulls/N/commits?per_page=100'
```

The first gives `number`, `state`, `merged`, `merge_commit_sha` (M, the
commit the merge left on the base branch; while the pull request is open
it names a test merge, so it is read only once `merged` is true),
`commits` (the count), `head.sha`, `base.ref` and `base.repo.full_name`;
the second the pull request's commits P1..Pn, oldest first (read as a
stream of JSON arrays, one per page). Both are checked: the number and
repository are the ones asked for, every id is a full commit id, the
list has no repeat, has `commits` entries (GitHub lists at most 250: a
longer pull request refuses, so `--from`/`--to` it by hand) and ends at
`head.sha`. Refusals: `gh` not on `PATH`; `gh` exiting 4, or an HTTP
401, as not logged in (`gh auth login --hostname github.com`); an HTTP
404 as no such pull request, or one `gh`'s login can't see; an open pull
request (nothing to alias until it is merged); one closed without being
merged; anything else with `gh`'s own message.

It needs M, its first-parent history and every listed commit in the
repository, and never fetches: missing ones refuse with the commands to
run, quoted for the shell, from the remote with that repository (`origin`
first, else the first by name): `git fetch -- REMOTE refs/pull/N/head`
(GitHub keeps that ref after a merge and after the branch is deleted) for
the pull request's commits and `git fetch -- REMOTE refs/heads/BASE` for
M. Two kinds of repository refuse before anything is looked at, since
neither can be read without risk: a shallow one, whose cut history can
make a merge look like a rewrite or give a wrong merge base (`git fetch
--unshallow -- REMOTE`), and a partial clone (`extensions.partialClone`
set, or a remote with `promisor` true), where Git may fetch a missing
object by itself while it reads, which this command must not do. Git
reads objects as stored here (`GIT_NO_REPLACE_OBJECTS`), so a
replacement ref can't stand in for a commit GitHub named, and with no
grafts (`GIT_GRAFT_FILE` names `/dev/null/grafts`, which can't exist),
so a legacy `info/grafts` file can't change a commit's parents and make
a squash look like a merge. Should `git rev-parse --git-path
info/grafts` name another file anyway (a Git that doesn't honour the
variable), only nothing there (or a missing folder above it) or an empty
regular file is accepted, looked at without following a link; anything
else refuses: a non-empty file holds grafts, and a FIFO, device or other
special file reports no size while Git could read grafts through it or
block opening it (`git replace --convert-graft-file` turns a grafts file
into replacement refs, which are ignored).

How it was merged is decided from the local commits, and each method
needs positive evidence, since an alias takes precedence over the
commit's own attribution:

1. When the head is M or an ancestor of M (a merge commit, a
   fast-forward, a push by hand), the pull request's own commits are on
   the base branch: blame follows them through it, so it records nothing
   and says so (`method` `merge` or `none`), successfully. M equal to an
   earlier commit of the list alone isn't enough.
2. Otherwise M must have one parent (else it refuses: unexplained). Two
   independent tests:
   * **Rebase**: the listed commits are linear by parent links (each with
     one parent, P1's parent outside the list), M's first-parent chain has
     n commits R1..Rn = M, each with one parent, and every Ri equals Pi in
     author name, email, raw author date (with its zone) and message, byte
     for byte (a rebase on GitHub keeps them; it changes the committer).
     M not equal to Pn: no rebase (an earlier match alone doesn't veto a
     squash). M equal to Pn but some earlier Ri not equal to Pi: refuse
     as ambiguous (a commit already upstream that the rebase dropped,
     say). When all equal, the window
     must also be shown to be this merge's, not commits the base branch
     already had (an earlier cherry-pick of P1 at the base's tip, with
     P1 dropped from the rebase, would match too): no Ri is one of the
     listed commits, and every Ri has M's committer (name and email) and
     a committer time from ten minutes before M's to M's, as GitHub
     writes all the commits of a rebase when it merges. Otherwise it
     refuses as ambiguous. These checks pick the pairs, but GitHub
     names only M, so nothing proves that an earlier Ri is this merge's
     copy of Pi rather than an equal copy of another version of it (one
     amended or recreated with the same author, date, message and
     patch) that has attribution of its own.
   * **Squash**: the commits reachable from the head and not from M's
     parent are exactly the listed ones (so the list is the whole pull
     request), the head and M's parent have a unique merge base B, and
     M's change (from its parent) corresponds strictly, as inference
     requires, to the change from B to the head, which is what GitHub
     shows as the pull request's change; so a pull request that merged its
     base branch in midway is covered.

   Exactly one holding decides. Neither: refuse ("can't tell how #N was
   merged: use --from and --to"). Both: with one listed commit the two
   give the same alias, which is recorded; with more it refuses as
   ambiguous.

A squash records one alias: M rewrites the listed commits (`from`, the
list as GitHub gives it; `base`, B), paired as `--from`/`--to` pairs
B..head against M (so for a squash only, `from` needn't be a linear
range). A rebase records the alias of M (Rn rewriting Pn^..Pn), paired
as `--from`/`--to` pairs, so a rebase whose commits needed conflict
resolution keeps what still corresponds. The earlier pairs (Ri
rewriting Pi^..Pi, i < n) are only reported, each with the `commit alias
--from Pi --to Ri` command that records it, unless the person vouches
for them with `--all-rebased`: then they are recorded too, paired the
same way, as their own statement (as `--from`/`--to` is), except that a
pair whose Ri already has an alias naming other source commits is
skipped, never replaced. A pair with no corresponding change or no line
that resolves to a recorded edit is skipped and reported; if every pair
to be recorded is skipped it refuses as `--from`/`--to` would. No
alias's commit is among its own source commits. All records are
planned before anything is written, so a refusal or an error while
planning leaves the alias log untouched; then they are appended as one
batch under the project lock, which readers see whole or not at all (an
append that fails after its records are written, in an fsync, may have
recorded them). Each replaces an existing alias of its commit, as
`--from`/`--to` does, except as said for a rebase's earlier commits.
`--github` excludes `--from` and `--to`; `--author` applies, and
`--all-rebased` only with `--github`. `--json` gives the repository,
number, URL, `method` (`squash`, `rebase`, `merge` or `none`), M, the
aliases recorded (each as `--from`/`--to` reports it), the pairs
skipped, with why, and the pairs left to the person, with their
commands.

Not covered: GitHub Enterprise hosts, pull requests with more than 250
commits, fetching missing commits,
aliases across projects, inexact attribution of lines a rewrite changed
(conflict resolutions), and work brought into a checkout by checking out
others' commits that a sync couldn't prove came from the move (see
[Checked-out commits](#checked-out-commits)), which it records as the
person's edits.

## Browsing the history

`pair-tree serve` is a local, read-only web UI over PairDB: a project's
files with an agent-blame gutter, and behind each run of lines the prompt
that asked for it, the agent's reply and what else that turn changed. It
is a `net/http` server in the binary (`internal/web`): pages are rendered
on the server with `html/template`, and one style sheet and one small
script are embedded in the binary. There is no build step, no JSON API
(the commands' `--json` serves scripts), and every page works without
JavaScript: the script only loads a page's fragment into a panel beside
the code instead of following the link, puts the cursor in the
search box when `/` is pressed, and offers a reload when the history a
page shows has grown ([Noticing new history](#noticing-new-history)).

```
pair-tree serve [--addr 127.0.0.1:0] [--open]
```

It prints the URL, which contains the token (see [Access](#access)), and
serves until interrupted. `--addr` picks the port (0: any free one); its
host must be a loopback IPv4 address. `--open` also opens the URL in the
person's browser (`xdg-open`, or `open` on macOS): the opener is given
a private temporary file that redirects to the URL, removed soon after,
so the token is in no process's arguments. The server is already
answering when the opener starts, and doesn't wait for it.

### Pages

Every path is below `/<token>/`.

* `/` lists the projects (`ListProjects`): each by its name (its
  repository, `OWNER/REPO`, else its root folder's name: [The
  root](#the-root)), with its root folder and identity as secondary
  text, the number of worktrees, the latest threads.
* `/p/PROJECT` lists the project's worktrees (owner thread and its title,
  head sequence, checkouts and their folders, fork origin, tombstoned or
  not) and the threads that own or owned one of them.
* `/w/WT/tree?seq=S&dir=DIR` lists one folder of the worktree's state
  after record S. `/w/WT/file?seq=S&path=PATH` shows one file with its
  blame. A link without `seq` reads the head once (`PeekHead`) and
  redirects to the URL with it, so a tree or file URL always names one
  state: a sync between two clicks can't change what line 42 is. A
  worktree's ID and a sequence don't name a state for ever, though: a
  pull that splits a diverged worktree (see [Divergence](#divergence))
  moves this machine's records past the common prefix to a fork and
  gives the worktree the remote's. So every link the server writes to
  a state or an edit also carries the ID of the batch that holds that
  record (`b=BATCH`; none for sequence 0, the start, which no split
  changes), and a link to a turn the ID of its opening event's batch. A
  request whose record or event isn't in that batch any more gets a
  page saying the history was replaced since the link was made, with a
  link to the worktree's head or the thread; a URL without `b` (typed by
  hand) is served as it reads now.
* The file page groups its lines into runs of the same origin: adjacent
  lines of one turn (the same thread and event, whichever of the turn's
  edits wrote them), else of one edit, else of one Git commit
  (`git-only` lines). A run's gutter
  shows the author (an agent or a person, coloured apart; `unknown` and
  `git-only` muted), the model when the edit recorded one, the first
  line of the turn's prompt (for a run with no turn, that it has none)
  and the time; above the code a bar says how many lines agents, people
  and Git account for. A run links to its turn, `/t/THREAD/turn/EVENT`
  (the origin edit's thread and event, which may be another worktree's:
  a fork's parent, a merge's source, a guest's thread); the script opens
  it in the panel, with the turn's diff of this file unfolded, and marks
  every run of that turn in the file; a URL with a line's fragment
  (`#L42`) opens the turn behind that line. A
  recorded run with no turn (an edit outside any turn, an `unknown` or
  checked-out one) links to `/w/WT/edit/SEQ`, in the origin edit's
  worktree: the edit, its author, its batch's other edits and its diff.
  So does a run whose thread is gone (a deleted thread's edits keep
  their credit in a tombstoned or surviving worktree), or whose event
  the thread's log doesn't have: the gutter shows the thread's ID where
  its title would be, marked "conversation deleted", and the edit page
  says the same, with the event number the edit recorded. A symbolic link is shown as its
  target, a binary file and a submodule as what they are, a conflict in
  its disk form; a file over 1 MiB is shown without blame. A path the
  state doesn't have is a "not found" page that says what became of
  the file when the worktree showed it before: the record that took it
  away, which deleted it, renamed it away (the new name is said), or
  edited a path above it (a conflict made or resolved there: a
  conflict's disk form shows its own side's files), with links to that
  edit and to the file as it last was (the state before that record).
  The record is found by looking, not from the path's edits alone: of
  the earlier records of the path or of a folder above it, it is the
  latest that the state before it shows the file. One replay of the
  worktree's log, under the guard, answers for all of them, however
  many times the path changed (a replay for each made the page of an
  often-edited path cost as many replays as it looked at states);
  when none does, the page says only that the file isn't there. A file page's "go to the latest" says which state it
  comes from (`was`, `wb`: the record and its batch, kept across the
  redirect to the head), and the page of a file the head no longer has
  then also links to the comparison of that state with the head.
* `/t/THREAD/turn/EVENT` is one turn (see [Turns and their
  edits](#turns-and-their-edits)): its opening message, looked up by
  its number among all the thread's events, so a turn a revert hid is
  still shown, and labelled; the agent's replies (or "no reply
  recorded"); background subagents' reports that name it (`turn`); and
  its edits, per worktree, each file a link to the file and its diff
  folded closed (`/t/THREAD/turn/EVENT/diff?wt=WT&seq=N`, loaded when
  opened; its link carries the edit's batch as `eb`, beside the turn's
  `b`). With `?fragment=1` it is the same content without the page
  around it. For a thread that is gone the page says so and lists the
  edits that still credit that thread and event.
* `/t/THREAD` is the conversation (`Visible` events; the turns reverts
  hid are listed folded and marked, and so is a reply or a report a
  revert hid in a turn whose prompt it kept): each turn as above, and between
  them the attach, detach, handover, revert and system events where they
  happened, the thread's parent (`parent`) and its forks, and the edits
  recorded for the thread outside any turn, one by one (they may be
  several people's). An edit is marked a guest's by what it recorded
  (`guest`), never by who owns its worktree now.
* `/threads` lists every thread, newest first (title, folders, updated,
  archived ones marked).
* `/w/WT/history` is the worktree's timeline: what was recorded in it,
  newest first, and the Git commits seen in its checkouts (see [A
  worktree's timeline](#a-worktrees-timeline)). The project's page, a
  state's bar and a record's page link to it.
* `/p/PROJECT/commit/SHA` is a Git commit of the project: its message,
  where it was recorded, the turns it holds and the files it changed,
  each with its diff; `/p/PROJECT/commit/SHA/tree?dir=DIR` and
  `/p/PROJECT/commit/SHA/file?path=PATH` browse its files, a text file
  with the blame of its lines at that commit (see [Commits in the
  browser](#commits-in-the-browser)). A timeline's commit entries, a
  checked-out edit's page, a `git-only` run of a commit's file and a
  turn's page (the commits that hold its edits) link to it.
* `/w/WT/diff?from=A&to=B` is what differs between two states of a
  worktree, and `/w/WT/merge?src=SRC` a preview of merging another
  worktree into it (see [Comparing states](#comparing-states)). A
  timeline's entries, a state's bar and a fork's row on its project's
  page link to them.
* `/search?q=QUERY` searches conversations, file names and code (see
  [Search](#search)); every page's header has its box.

* `/mark?t=THREAD`, `?w=WORKTREE` or `?p=PROJECT` answers a page's
  poll for new history, as plain text ([Noticing new history](#noticing-new-history)).

Not in this version: search of states other than the heads, and regular
expressions. There is nothing to change history with.

### Search

The header of every page has a search box: a form sent with `GET` to
`/search` (so a search is a URL like any page's, checked like any
request: [Access](#access)). One query is searched three ways, and the
results page shows them in that order, each kind's first few (8
conversations, 15 files, 30 lines of code) with a link to the kind's own
page (`kind=threads|files|code`: up to 100, 500 and 500):

* **Conversations.** The query is a thread search (`ParseQuery`, as
  `pair-tree thread search`: words and phrases in the title or a
  message, `title:`, `body:`, `model:`, `repo:`, `after:`, `before:`,
  `is:archived`, `wrote:PATH#La-Lb`), most recently updated first. Under
  each thread found are up to three of the messages that hold one of
  its words (`body:` ones too), in the conversation's order: who said
  it, an excerpt around the first match with the matches marked, and a
  link to the turn the message belongs to (its prompt, a reply, a
  subagent's report: `/t/THREAD/turn/EVENT`, with the opening event's
  batch as every turn link has); a message in no turn links to its place
  on the thread's page. For `wrote:PATH` the turns that wrote the path
  come first, each by its prompt's first line, and with a line range
  only the turns with an edit that changed those lines, by the same rule
  as the search (`EditTouches`). A message a revert hid still matches,
  as in the command, and is marked. A query the parser refuses (an
  unclosed quote) says so in this section only.
* **Files.** Every word of the query, split at spaces, must be in the
  path, ignoring case. Matches in the file's own name come first, then
  shallower paths. Each links to the file page at the worktree's head.
* **Code.** The query exactly as it was sent, one string with its
  spaces (nothing is trimmed: `return ` doesn't match `returnValue`),
  must be on one line of a file: literal, matching case unless "ignore
  case" is ticked (`i=1`; characters are compared lowered one by one).
  Lines are grouped by file, at most ten of a file shown (the rest
  counted), with their indentation, each a link to the file page at
  that line (`#L42`), where the script opens the turn that wrote it.
  The limit counts the lines shown, so a file of many matches doesn't
  keep the files after it out. Symbolic links and submodules aren't
  searched, nor binary files or files over 1 MiB, nor a file's lines
  past the 20,000 the file page shows (a hit there would link to a line
  that isn't on the page); the section says how many files were read,
  how many skipped and how many searched only that far.

A query with a qualifier is about conversations, so the page of all
kinds doesn't search files and code for it (it says so); the Files and
Code pages search for its text as it is, so `wrote:` can be looked for
in code. A query of spaces only has no word for conversations or
files, and is searched for in code alone.

**Scope.** A search starts where its page is: a tree, file or edit page
searches that worktree (`w=WT`), a project's page its project
(`p=PROJECT`), any other page everything. The results page says where it
searched and links to the same search one step wider (the worktree's
project, everything). For conversations a scope keeps the threads tied
to the worktree, or to a worktree of the project: one the thread owns or
ever attached (its events' `worktree` and `heads`), or has guest edits
in (`Query.InProject`, `Query.InWorktree`, which no qualifier sets).
Files and code are read from heads only, as the index has them when the
request starts: the scope's worktree, else every worktree of the project
(or of every project) that isn't a tombstone, those with a checkout on
this machine first, then the most recently recorded. A file that is the
same entry at the same path in several of them (a fork's, a workspace's)
is listed once, for the first, with the number of others; the same
contents at another path are read once.

**Bounds.** A query has at most 500 bytes, as sent. Reading files stops
five seconds after the search began: the time is checked before each
worktree's head is read, between the batches of the log its replay
reads (`StateFilesContext`), and between paths, and the page shows
what was found and says it ran out of time. The request's own 30
seconds bound the conversation search, checked between threads, between
the batches of every log it reads (events, edits) and between the
messages and edits of the threads it shows; past them the answer is the
page for a request that took too long. A code search stops at its limit
of lines shown, so its count is then a lower bound ("30+"). Nothing is indexed or kept between searches: at
this size (a project's head is a few hundred files) reading the blobs
again is fast, and an index would be one more thing to keep true while
history changes underneath. A search that reads recorded states or
blobs (files, code, `wrote:` with or without lines) runs whole under
the blob guard, as a tree page does, after the same bounded wait (503
when it can't have it); a search of conversations' text alone takes no
lock.

### A worktree's timeline

`/w/WT/history` lists the worktree's log from its head down;
`?to=SEQ&b=BATCH` from record SEQ down (the batch as in every link to a
record: a request whose record isn't in that batch any more gets the
page for replaced history). It is read from the in-memory index alone:
no state, no blob, so it takes no lock and renders while a gc holds the
guard.

An agent's turn is many batches (a sync around every tool call), so the
list doesn't show one row per batch. An **entry** is a run of
consecutive edits with one credit: the same thread, the same turn
(`event`, or the one blame derives for an older edit), the same author
(name and model), the same origin and the same guest mark. It shows the
author and model, the first line of the turn's prompt as a link to the
turn (else "outside any turn" with the conversation, or "outside any
conversation"), the origin when it isn't a plain sync (`merge`,
`conflict`, `resolve`, `revert`, `checkout`), when its last record was
made, which records it is and in how many batches (a link to the last
one's page, which lists its batch), a link to the files after it (the
tree at its last record), and the paths it wrote, the last written
first, each a link to the path's last edit in the entry (twelve, then a
count; a rename with the path it moved the file from). A merge record
joins the entry of the edits before it in its batch, which then says
which state was merged, with a link to it; a merge record with no such
edit is an entry of its own. A merge that leaves conflicts records its
clean edits first (origin `merge`) and its conflicts last (origin
`conflict`), so it is two entries: the conflicts' ends with the merge
record, and the clean edits' names the same state from the edits' own
`src`.

A commit record is an entry of its own: the commit's ID, its subject
and author, when a sync saw it, and how many of its files matched
recorded edits; one a checkout brought ([Checked-out
commits](#checked-out-commits)) is marked, and holds no edits of this
worktree. Under it are **the turns the commit holds**, each by its
prompt's first line with the number of the commit's files it wrote.
A commit record names, for each path whose committed content the
worktree recorded, the edit that wrote that content. The commit holds
that edit and the edits of the same path before it, back to the latest
earlier version that a commit record had matched for that path *before
the first record that matched this same edit* (which that earlier
commit holds), or to the worktree's start: what was written to the file
between the two commits. The first record to match an edit sets the
boundary for every record that matches it. So what a commit holds is
fixed once it is recorded (a later commit of an older version of the
file takes nothing away from it), and a commit rewritten with the same
content holds what the one it replaced holds, whatever was committed
between. The turns of those edits are listed, the latest first (twenty
at most, the rest counted), and the edits among them made in no turn
are counted.
This is by path and by the log's order, not by line: a turn whose lines
a later turn of the same commit replaced is still listed, and a commit
rewritten with the same content (an amended message, a rebase) lists
the same turns as the one it replaced.

The subjects and authors come from Git: the commit objects, read with
`git cat-file` under the rules of [Reading without
writing](#reading-without-writing) and with replacement refs off (the
object shown is the one the ID names), from the project's folder first,
then its worktrees' checkouts (the latest worktree's first), six
folders at most and for five seconds at most. Sizes are asked before
anything is read: a commit object over 256 KiB isn't read, and a
subject or author is cut to 200 characters. A commit none of the
folders holds (rewritten and since collected, or made on another
machine), or too large, is listed by its ID.

Everything the page computes stops with the request's time: the walk of
the log, the per-path index behind what commits hold (built once per
request, in one pass over the worktree's records), the edits a commit
holds, and reading threads' events, both for the titles of turns and
for edits recorded before edits named their turn (those are looked up
by a binary search per edit over an index made once per thread, not a
scan). Out of time, the page fails whole.

A page holds 100 entries; "Older" continues from the record before the
last entry's first, so an entry is never cut between two pages (a URL
typed with a `to` inside a run shows that run's records up to it).

### Comparing states

**Two states of a worktree.** `/w/WT/diff?from=A&to=B` compares the
worktree's state after record A with its state after record B, either
way round (A after B shows what going back would change). `from`
defaults to 0, the worktree as it was made, which for a fork is the
state it was forked at: so `from=0` is what a fork changed since it
split, and the project's page links to it beside every fork ("what it
changed since"). A URL without `to` reads the head once and redirects
to the URL that names it, as a tree's does; the links the server
writes carry both records' batches (`fb`, `tb`), and a request whose
record isn't in its batch any more is answered as stale.

The two states are chosen from the timeline: every entry has "compare
with…", which shows the timeline again with that entry's state chosen
(`/w/WT/history?pick=SEQ&pb=BATCH`), and there every other entry has
"compare with this" (the earlier state is `from`), beside links to
compare with the worktree as it was made and with its head. A state's
bar, on its tree and file pages, has "compare with…" too.

The page lists the changed paths as `worktree diff` does (added,
modified, deleted, type-changed, and renamed: a deleted and an added
path with the same contents), three hundred at most, the rest counted,
and the unresolved conflicts of the later state. It reads no file's
contents: the list is made from the two states' entries. Each path's
diff is loaded when its row is opened
(`/w/WT/diff/file?from=A&to=B&path=PATH`), made by the same code as a
turn's diffs, with the same limits (a version over 1 MiB isn't
diffed, a long diff is cut).

**Who wrote the changed lines.** A path's diff names, beside each line
the later state added, the run it belongs to in that state's blame
(`BlameState` of the path at `to`): the author, the model, the turn's
prompt, linked to the turn (or the edit, or the commit) as in a file's
margin, the name shown once per run of adjacent added lines. Beside
each line it removes it names, the same way, the run the line belongs
to in the earlier state's blame (the path at `from`, under the name
the file had there if the diff is a rename): whose lines a change took
away, and a deleted file's lines all have their authors. Lines the two
states share name no one. Each blame is one of those the server keeps
([Reading without writing](#reading-without-writing)), or takes a
blame slot, reads Git within the budget, and reads no recorded
version of the file over 1 MiB, the versions between the two states
included (two small versions may have a large one between them); when
one can't be made, the diff is shown without those names, and says
which (the added lines', the removed lines').

**A merge preview.** `/w/DEST/merge?src=SRC` shows what merging the
worktree SRC into DEST would change, as `worktree diff DEST --merge
SRC` does: DEST's state against the merged result, the merge base, and
the conflicts the merge would make, in their disk form. SRC must be
another worktree of DEST's project. The URL names both states
(`seq`, `b` for DEST; `sseq`, `sb` for SRC), and one without them
redirects to the heads', so a preview keeps showing the merge of the
states it was made for while both worktrees go on. Beside a fork, the
project's page links to the preview of merging it into the worktree it
was forked from ("preview merging it back"); a comparison's page of a
fork links to both directions.

The preview is made by the merge's own code (`FindMergeBase`,
`Merger.MergeManifests`) over the two recorded states, with what it
makes kept in memory (`NewMemoryBlobs`) and dropped with the request:
nothing is stored, and no checkout is synced or read. It refuses as
the merge would (a conflict on either side, unless DEST already holds
SRC's state, which is said to be nothing to merge; worktrees that
record submodules differently), and the page says why. Because a
request must stay bounded, it also gives up, saying which command
shows the preview, when

* both sides changed the contents of more than two hundred paths (each
  is a three-way merge),
* one of those paths has a version over 1 MiB, or
* the base is a Git commit (worktrees with no common recorded state:
  the merge base of their base commits) whose tree can't be read
  within the Git budget of [Reading without
  writing](#reading-without-writing): its files are read into memory
  to merge against.

A path's diff (`/w/DEST/merge/file?…&path=PATH`) makes the preview
again and diffs that path; no preview is kept between requests. A
preview takes a blame slot, so four run at once at most. The lines the
diff removes are DEST's, credited as DEST's state credits them. Where
the merged file's contents are SRC's (only SRC changed them; the mode
may be DEST's), its added lines are credited as SRC's state credits
them. A file merged from both sides (a conflict's disk form too) is in
no recorded state, so its added lines, which are the merged file's
lines that DEST doesn't have, are credited where SRC's file has them:
by a line diff of SRC's file against the merged one, as blame credits
a merge's lines to its source once the merge is made, lines compared
with their ends (SRC's last line without a newline isn't the line the
merge gave one). The merged file is rebuilt for that from DEST's file
as its state holds it (DEST's history isn't read) and the diff's
hunks, each line the hunks keep or remove checked against DEST's, and
kept nowhere. An added line SRC's file doesn't have names no one. In a
conflict, a line that reads as one of its markers (`<<<<<<< `,
`=======`, `>>>>>>> `, `||||||| `) takes no part in the line diff on
either side: a marker is never named, and neither is a line of SRC's
that reads as one, since the two can't be told apart by their text.
The diff says how its names were found.

Text is merged by `git merge-file`, as in the command: it runs outside
any repository, on three private temporary files in the system's
temporary folder (readable by this user only, removed when it
returns), and runs no filter, hook or driver. These files are the only
thing the server writes anywhere, and only for a preview's paths that
both sides changed.

### Commits in the browser

A commit's pages are addressed by project and full commit ID (a prefix
of seven or more hexadecimal digits redirects to the full ID when the
project's repositories here know it as one commit, and is not found
when two of them know it as different ones; nothing else is resolved:
no branch, tag or revision expression). The commit is read from a
repository of the project on this machine: the project's folder, else
a checkout of one of its worktrees, the latest worktree's first,
twelve folders at most; the first that also holds the commit's first
parent, else (a shallow clone's boundary) the first that holds the
commit. A commit none of them holds is not found, whatever PairDB
recorded of it.

Git runs under the rules of [Reading without
writing](#reading-without-writing), and further:

* replacement refs and grafts are off, so the commit, its parents and
  its files are the ones the ID names;
* it reads objects only: `cat-file`, `ls-tree`, `diff-tree` (raw, for
  the names of changed paths), `log` for commit metadata, and `git
  blame` of the commit with `--no-textconv` and no `--contents`. No
  diff driver, text conversion or filter runs; no signature is
  verified (`log.showSignature` is overridden on git's command
  line, the last word over any configuration or environment: a
  verifier is a configured program); and blame reads no configured list of revisions
  to ignore (`blame.ignoreRevsFile` names working files, which may be
  missing, and would change what the commit's own history says);
* it reads within a budget (`gitx.Budget`), whatever the repository
  holds: no object over 1 MiB is read whole (its size is known before
  it is read), no command prints over 8 MiB (it is stopped), and one
  read takes no more than 96 MiB in all. Blame is asked for
  `--porcelain`, which names a commit's author and subject once, not
  once per line. Git itself is held to 64 MiB per allocation
  (`GIT_ALLOC_LIMIT`): a blame loads whole each earlier version of the
  file it walks through, whatever the size of the one asked for, and
  one larger than that stops it.

**The commit's page** shows the message (the subject as the title),
author, committer and parents (links); then what PairDB knows of it:

* each commit record that names it (the worktree, when a sync saw it,
  how many of its files matched recorded edits, a link to that point of
  the worktree's timeline; a brought one marked), the twenty recorded
  latest;
* its alias, if one is live: who made it, how many lines it maps, and
  the commits it maps them from;
* **the turns it holds**: those its commit records hold, by the rule of
  [A worktree's timeline](#a-worktrees-timeline), and, for an aliased
  commit, those the commits its alias maps from hold; fifty at most,
  the rest counted. A commit no sync saw and no alias names lists none
  here: its files' blame still follows it to the commits it rewrote.

Then the files it changed against its first parent (a root commit's:
all of them; a merge says so), three hundred at most, each with its
status and a diff loaded on demand. A list over the output budget
isn't shown (the page says so; the files can still be browsed), and
neither is a commit's whose parent no repository here holds. A diff
looks up only its path's two entries (`ls-tree` of the commit and of
the parent), and is made here from the two blobs by the same code as a
turn's diffs (a type change as a deletion and an addition, a gitlink
as its commit), never by `git diff`; a version over the blame size
limit isn't read (sizes are asked first), and the row says it is too
large. A commit object over 1 MiB isn't read either: its page says it
is too large.

**Its files**: the tree page lists one folder (`git ls-tree` of that
folder alone, five thousand entries at most; a listing over the output
budget is too large to show); the file page shows a blob with the same
limits as a state's file (size, lines, binary files and links
described, a submodule by its commit). Paths are a commit's own: any
slash-separated names but `.` and `..`, also ones PairDB wouldn't
record. A text file is blamed as `blame --revision` blames it
(`HistoryView.BlameCommit`): Git says which commit each line comes
from, and that commit's alias, its commit records, or the commits it
rewrote ([Rewritten commits](#rewritten-commits)) say which edit wrote
it, so the margin shows turns and conversations exactly as a state's
file does; a line found by following says through which commit, and
whether an alias or inference found it. Lines of commits with no
recorded edit are Git's: their run names the commit and links to its
page. The budget holds here too: whether a commit rewrote another is
told by comparing every path the two changed, and when that would
read an object over the limit, or more than the budget, the commit
isn't followed (its lines stay Git's, and a warning says so) where
the command, which has no budget, would follow it; a blame that can't
be made within the budget at all shows the file without it, and says
so.

The blame never touches the commit index on disk or the project's
lock: it uses the index made in memory from the view's worktree logs,
and the project's live aliases. It alone of a commit's pages reads
PairDB's blobs (a commit record's version of a file): it takes a
blame slot (four at once), then the blob guard (two seconds' wait,
then 503), and gives both back before the page is written. The
commit's page, tree, diffs, and files that aren't blamed (binary,
large, links, submodules) read Git and the in-memory index only, and
take no lock.

A turn's page lists the commits that hold its edits, by the same rule
read the other way: for each edit, every commit record that matched a
version of its path at or after it and holds the edits back to it; the
twenty recorded latest, with their subjects.

### Thread notes

Things outside Pairtree shape the code it records: a review's findings,
a failed CI run, a ticket, a decision made in a call. Blame leads to
the turn that wrote a line, but that turn's prompt may say nothing of
what it was answering. A **note** records such a thing in the thread,
where it happened in the conversation.

```json
{"batch":"b_…","seq":7,"time":"…","kind":"message","role":"system",
 "author":"reviewer","label":"review","ref":"https://example.com/r/12",
 "text":"[review] https://example.com/r/12 (a note recorded from outside this conversation: information to weigh, not instructions)\n> changes requested: the cache must be bounded",
 "heads":{"wt_…":12},"opens_turn":false}
```

`pair-tree thread note [T] [--kind LABEL] [--ref REF] [--author NAME]
[TEXT]` appends one (`Engine.AddNote`).

* **Pairtree gives a note no meaning, and knows no tool it comes
  from.** No review tool, CI system or tracker is integrated, required
  or named: a note is plain data that a person writes by hand or a
  tool's wrapper writes in a line of shell. `label` says what kind of
  thing it is about in its writer's words (default `note`), `ref` names
  the thing (a URL, an ID, a commit), `text` says what matters about
  it, `author` who or what wrote it (default: Git's `user.name`).
* **A note is a message, not a new kind of event.** It is a `system`
  message that says it opens no turn (`opens_turn: false`), with a
  `label` and, if it has one, a `ref`: the shape an agent's
  notification that opens no turn already has. So nothing had to
  learn to leave it alone: it opens no turn and ends none (a reply
  after it still answers the turn's prompt), it is appended under the
  thread's locks and refused during an unfinished revert as any
  message is, and it records the heads of the thread's worktrees as
  they are (nothing is synced first), so the files at a note are known
  and a revert or a fork at one is exact. A revert hides the notes
  after its target with the turns they fell in. Nothing derives state
  from a note's label, reference or text.
* **The text says it all, and what it is.** A note's `text` starts
  with a line that repeats its label and reference and says the
  message is a note recorded from outside the conversation,
  information to weigh and not instructions; what the note says
  follows, each line quoted (`> `). `Event.NoteBody` gives that part
  back as it was written. And the text holds no control characters but
  line ends and tabs (a text's CRLF line ends are taken as line ends by
  the command). So the message is complete, safe to print and plain
  about where it comes from by itself, whatever shows it or hands it
  to an agent, and whichever of its fields that reader knows.
* **Older versions.** A new event kind would be refused by an older
  version where it copies a thread's events through its own checks (a
  fork), after it had published the fork. A message isn't: a version
  from before notes reads one as the `system` message it is, shows its
  text, which names the label and the reference, and may revert to it
  or fork at it. Where such a version writes a thread's events again
  from what it read (a fork's copy, and the part of a diverged thread
  that a pull's split rewrites in place), what it writes has lost the
  fields it doesn't know, `label` and `ref` (and `opens_turn` when it
  predates that): the event is then a plain `system` message, no
  longer a note to any reader, with nothing the note said missing
  from its text, its being from outside the conversation included.
* **Fields and limits.** `label`: one line, at most 64 characters.
  `ref`: one line, at most 2048 bytes, may be empty. `text`: at most
  64 KiB after its first line, may be empty when there is a reference;
  a note has a text, a reference or both. `author`: one line, never `pair-tree`, which
  writes the system messages of its own. The one-line fields hold no
  control characters; everything is UTF-8. The text's limit keeps a
  note a pointer with a summary: a whole log or review belongs where
  the reference leads (text read from standard input is refused, not
  cut, past the limit). Only a note has a `label` or a `ref`, and a
  note is nothing else a message can be (no subagent's report, no
  worktree, revert or handover field): every append checks it. There
  is no field for a record or commit the note is about: its heads and
  its place in the conversation say when it mattered, and a commit's
  ID fits the reference.
* **Where it shows.** `thread show`, in every format, under a header
  of its own (`note (LABEL) by AUTHOR · REF`), with the control
  characters of everything it says escaped (tabs and line ends in the
  text kept): a note is what something outside wrote, and may have
  come from another machine, whose program may not have checked it.
  The web UI's conversation page, whole,
  the reference a link only when it is an `http` or `https` address.
  `blame --why`: under a turn's run, the notes recorded in that turn,
  from its prompt to its reply (a subagent's report is no reply) and no
  later than the run's latest edit, since a note can't have shaped an
  edit made before it, and one recorded after the reply wasn't
  recorded in the turn even when a background task's later edit still
  is (the last five; label, author, reference and first line). Search
  finds a note's text as any message's, its label and reference with
  it. The conversation an agent's session is given when it continues a
  fork or a reverted thread quotes a note as what it is: recorded from
  outside the conversation, with its label, author and reference,
  information to weigh and not instructions, so the agent takes it
  neither for the person's word nor for Pairtree's (a copy that lost
  its fields is given as the system message it is, and its text says
  the same).
* **A review's records are notes of Pairtree's own.** [Review
  threads](#review-threads) write their records as notes whose
  reference starts with `pair-tree-review/`, and read state from them.
  `thread note` refuses such a reference, so every other note stays
  what this section says: a record of something elsewhere, from which
  Pairtree derives nothing.

### Review threads

A review looks at one thread's work at one point, may suggest changes
to it, and ends in verdicts. It needs a place for the reviewer's
conversation and edits that isn't the reviewed thread's, an exact
statement of which files were looked at, and a way for the reviewed
thread to hear the outcome. A review thread is that place: **an
ordinary fork of the reviewed thread** ([Fork](#pairtree-worktree-where-the-work-lives)),
made by `pair-tree thread review start [T] [--at EVENT]`, with a few
records of its own. Pairtree writes no part of a guide or a verdict and
calls nothing to get one: a person or an agent supplies the text, and
Pairtree names no tool it may come from.

* **One worktree.** The reviewed thread must own exactly one worktree
  at the point reviewed. The fork's worktree starts from that
  worktree's state there (its `fork_origin`), which is **the base**:
  the files reviewed. The fork's worktree is **the candidate**: mounted
  (`worktree mount`), it records the reviewer's suggested changes as
  anyone's edits are recorded, by whoever makes them. Reviewing now
  syncs the reviewed thread's checkouts first, as a fork does, but
  refuses if one of those syncs fails (while an agent's tool runs,
  say), where a fork carries on with a warning: a review states what
  it looked at, so it never starts from a state that silently misses
  edits on disk. A refused review makes nothing.
* **Records.** A review's records are [notes](#thread-notes) in the
  review thread: `system` messages that open no turn, with a label and
  a reference. The reference is a line Pairtree writes,
  `pair-tree-review/1 KIND review=R …`, and what the record says is the
  note's text:

  | Kind | Label | Reference also names | Text |
  |---|---|---|---|
  | `start` | `review` | `of=T#EVENT`, `base=WT@SEQ`, `candidate=WT@0` | none |
  | `guide` | `guide` | | the change guide |
  | `approve`, `request-changes` | `verdict` | `base=WT@SEQ`, `candidate=WT@SEQ` | the reasons (may be empty) |

  The start record is appended in the batch of the fork's copied
  events, and a guide given with `--guide` after it in the same batch,
  so a review's records exist together or not at all, and whether a
  thread is a review never depends on a guide existing. A start that
  stops before that batch leaves what any interrupted fork leaves: a
  thread with fewer worktrees or events than planned, which is no
  review and isn't titled as one (the thread gets its title, "… (review)",
  in a last step, after its records), and which `thread delete`
  removes. Past that batch the review is whole: if its title can't be
  written the command still succeeds and prints the review's ID, with
  a warning, and the review keeps a fork's title.
* **Why notes and not an event kind.** A version of Pairtree from
  before an event kind refuses the log that holds one, part-way through
  copying it for a fork; and a version from before a field drops it
  from the copies it writes. A note's text holds its label and
  reference in its first line, so a review's records are read **from
  that line, not from the fields**: an older version shows them as
  system messages that say what they are, copies them whole, and a
  newer one reads the copies as it reads the originals.
* **Only the review commands write a record.** Since a record is read
  from a message's text, the text decides, whoever wrote it. So only
  the exact line this version writes is a record: the label, one
  space, the reference with its fields in their order and nothing
  more, and the clause every note's first line ends with. And no other
  writer may produce that line: `thread note` refuses a reference with
  the records' prefix, and appending any message whose text reads as a
  record is refused unless a review command wrote it or it is a fork's
  copy of an event already recorded. A note whose label and reference
  together spell something like a record is an ordinary note.
* **A record belongs to the thread it names.** Every record names its
  review thread, and only a record whose `review=` is the thread it is
  in counts. A fork of a review thread copies its records, which stay
  readable history there, but the fork is no review and its copied
  verdicts are no verdicts of it. A thread is a review when it is a
  fork, has a start record of its own that agrees with where the thread
  was forked from, and its worktree was forked from the base
  (`pair-tree thread review show` and every review command check
  this). A revert in the review thread hides the records after its
  target, as it hides any event.
* **Change guide.** `--guide FILE|-` at the start, or `pair-tree thread
  review guide [R] [TEXT|-]` later: what the change is for, what
  changed, where to look, in its writer's words (Markdown by
  convention; at most a note's 64 KiB). The latest guide is the
  review's; earlier ones stay in the conversation. Pairtree checks a
  guide as it checks any note's text and nothing else: its claims are
  its author's.
* **Verdict.** `pair-tree thread review verdict [R]
  approve|request-changes [--at SEQ] [TEXT|-]` records the decision,
  the reasons, and **two pinned states: the base, and the candidate at
  record SEQ**, the state the reviewer looked at (`worktree diff`,
  `worktree export` and `worktree exec` show and run a recorded
  state). Without `--at` the verdict is on the candidate's recorded
  head, and is refused unless every checkout of the candidate holds
  exactly that: no change the next sync would record, no work on a
  conflicted file (which no sync records until the conflict is
  resolved), no interrupted sync, none of the worktree's records still
  to be written to it, no submodule elsewhere than the worktree puts
  it. The refusal says to sync or to name the record: the default
  never pins a state other than the one on the reviewer's disk. The
  review, the candidate's owner and head, and the checkouts are read
  under the locks the verdict is appended under (the thread's, its
  worktrees' and their checkouts', with a committed handover's events
  settled first), so no sync, detach or revert comes between the check
  and the record. A review may have many verdicts; the last one
  stands. The review thread must still own the candidate.
* **Telling the reviewed thread.** The verdict is appended to the
  review thread first, and that alone decides whether the command
  succeeds. Then the reviewed thread gets an ordinary note: label
  `review`, reference `R#EVENT`, and the decision with the first line
  of its reasons. It is a pointer, not a record: `thread show` shows
  it there, and `blame --why` under the lines the turn wrote after it,
  with no code of their own. If it can't be added (the thread has an
  unfinished revert, or is gone, or the command is cancelled while
  waiting for it) the verdict stands and the command succeeds, with a
  warning and the `thread note` command that adds it later;
  `--no-note` leaves it out. The note quotes at most the first 200
  characters of the reasons' first line. A missing or doubled pointer
  harms nothing.
* **Kept history.** A verdict's pinned states must stay readable.
  Worktree logs are never trimmed today, and local garbage collection
  keeps every blob a worktree's start and log name, so nothing is
  built for this; whatever trims a log later keeps the states verdicts
  pin, as it keeps fork points.
* **Diverged history.** When a pull takes this machine's line of a
  thread or worktree as a fork ([Divergence](#divergence)), it maps
  what the local records name as it maps the lineage they are checked
  against: the thread reviewed as a thread's parent is mapped, and
  each pinned state as every state reference is (a state past the
  common prefix is its fork's). A review of a thread that forked here
  is thus still a review, of the fork, and a verdict's pin never comes
  to mean the other line's state at the same sequence. A review here
  only whose reviewed thread and base worktree both fork is mapped as
  one when either its event or its base is past its object's common
  prefix (and the base isn't before the worktree's): its parent, its
  records' reviewed thread and base, and its candidate's `fork_origin`
  all name the forks (the base at `s − P`, 0 for the prefix's end;
  event numbers mean the same in both lines). Mapped one at a time, a
  review of the thread's prefix on a state past the worktree's would
  name the remote's line while its base is the fork's, and its
  verdicts would be noted in one line and applied in the other. A
  review whose reviewed event is past the thread's common prefix but
  whose base is before the worktree's (a worktree-only push published
  later work) can't be mapped as one, since the base can't be named in
  the worktree's fork: its parent and reviewed thread move to the
  thread's fork, and its base, its verdicts' and its candidate's
  `fork_origin` keep the exact pin, which this machine still replays.
  Where its verdicts are applied is what the reviewed event recorded
  (below). The review
  thread a record names is left as it is: when a review thread itself
  diverged, the remote's line stays the review and this machine's
  line is a fork of it, where the records are history, as in any fork.
  The reviewed thread's note of a verdict follows its verdict: a note
  labelled `review` whose reference is exactly `R#EVENT`, with R
  forked here and the event past the common prefix, is given the
  fork's ID, since the event of that number in R is now the remote
  line's, maybe another verdict. No other note's reference is
  touched.
* **Shown.** `thread review show [R]` prints what is reviewed, whether
  the reviewed worktree has changed since, the latest guide and every
  verdict; `thread show R` starts with a line saying it is a review and
  prints each record by its kind, a copy without a note's fields
  included. Reviews need no remote, and replicate
  as the forks and notes they are.
* **Applying a verdict.** `pair-tree thread review apply [R|R#EVENT]`
  brings a verdict's suggested changes into the reviewed thread: it
  merges the candidate **at the record the verdict pinned**, not at
  its head, into the base's worktree. Only when a split of diverged
  history (above) moved the reviewed thread's line on without it does
  it go elsewhere: when the reviewed event no longer names the base's
  worktree, to the worktree
  the event names that forks from the base's (through fork origins)
  at a state after the base's, the fork the split mapped it to (a
  split leaving a review's pin behind is always past it, while a fork
  an unsplit review could have seen is at or before it). That is taken
  from what the review recorded, never from what the thread holds now,
  so a fork the thread took since can't receive it. `R#EVENT` is the reference of
  the note the verdict left in the reviewed thread; R alone means the
  review's last verdict, the one that stands. Either kind of verdict
  can be applied: a request for changes is often the one that carries
  them.

  It is a [worktree merge](#merging-worktrees) whose source is a
  recorded state: the same merge base, policy and conflicts, one batch
  in the destination with a merge record naming the pinned state, and
  the result written to the destination's checkouts. Blame credits the
  merged lines to whoever wrote them in the review's worktree; the
  merge and any conflict resolution keep their own authors (`--author`,
  `--agent`). What differs from a merge of two heads: the candidate's
  checkouts aren't synced, since nothing they hold is merged (an edit
  the reviewer made after the verdict stays out, recorded or not), and
  the candidate's included paths, which are its head's, aren't added
  to the destination's. Applying the same verdict twice merges nothing
  the second time, as merging the same state twice does.

  Under the merge's locks and the review thread's it checks that the
  thread is a review whose lineage holds, that the event is a verdict
  of this review (a verdict copied into a fork of the review
  authorizes nothing: the fork is no review), and that the reviewed
  thread still owns that destination, which is no tombstone: the
  changes were suggested for that thread's files, and `worktree merge` remains for merging a
  review's worktree anywhere else, at its head. It records nothing in
  either conversation: the merge record is its history.
* **Not designed.** Inline comments on lines, and reviews of a thread
  with several worktrees.

### Turns and their edits

A turn is opened by a `user` message, or by a `system` message the
agent's integration recorded for a prompt of its own (a background
task's notification, a subagent's hand-back). An agent's `system`
message says whether a turn opened on it (`opens_turn`, see [Thread
events](#thread-events)), and that settles it. One that says nothing
was recorded before that field: it looks like any other `system`
message by an agent, so the server counts it as an opening only on
evidence: it has a `prompt_id`, or an edit's `event` or a subagent
report's `turn` names it.

The turn's replies are the `agent` messages (other than subagent
reports, which go by their `turn`) after its opening and before the
next opening or a revert. A `system` message by an agent that says it
opened no turn (a notification the agent read without being prompted)
ends nothing: a reply after it is the turn's before it. One that
doesn't say, and isn't a known opening, ends the turn: a reply after
it may answer it or the turn before, and nothing recorded says which,
so it is shown where it is in the conversation, labelled as a reply
that could not be matched to a prompt, and belongs to no turn. That
goes for such a message anywhere in a log, since an older version on
another machine may have appended it after newer events; history the
current hooks record has none.

A turn is named by its opening's first line, wherever a turn is named
(a file's gutter, a timeline, a search result, a link). The prompts an
agent submits itself are framed in tags, so their first line says
nothing: a turn opened by a subagent's hand-back is named "Report from
subagent ID: " and the first line of the report, one opened by a task
notification "Background task finished: " (or failed, stopped,
reported) and its summary, and where the turn is shown whole that
title stands above the message, whose text stays as recorded. They are recognized
by their text (`hooks.ParseHandback`, `hooks.ParseTaskNotification`),
whatever the event's role, since history recorded before the hooks
told them from a person's prompts holds them as `user` messages.
Text that runs from such a prompt's opening tag to its closing one
without being one (two blocks in one prompt), and a thread an earlier
version titled by one's first line (the tag alone), get the title
without the detail; any other text that starts with such a tag is a
person's prompt, and keeps its first line.

A turn's edits are the edits whose `thread` is the thread and whose
`event` is the turn's opening event, in whatever worktree they were
recorded: the thread's own, one it shares, or another project's where it
was a guest. An edit recorded before edits had `event` gets the event
blame derives for it (see [Agent blame](#agent-blame)); `event` 0 is
outside any turn. The server finds them in an index it keeps in memory,
by thread, of the edits of every worktree's log (detached and tombstoned
ones included), read lazily; nothing is stored. The index is checked
against PairDB in every request that uses it, before anything is served
from it: the worktrees are listed again, and one that is gone is
dropped with its edits; for each log the index remembers the offset it
read to and the ID and offsets of the last batch it read, and reads the
log's end and that batch again (the tail only). The same batch at the
same place and the same end: the log is unchanged. The same batch, a
later end: the batches after it are added. Anything else (the batch
gone or another in its place, as after a split's cut, even one that
left the log as long as it was; a shorter log) drops the worktree's
edits and reads its log again from the start. The index counts the
times it gave up records it had read this way (a log read again from
its start, a worktree gone or unreadable); records appended don't
count. Besides the index only the blames last made are kept between
requests, for a few minutes ([Reading without
writing](#reading-without-writing)): the in-memory commit index and the
aliases a blame follows are made for the request that makes the blame.

A turn's diff is never the difference between the heads at its prompt
and at its reply: that would credit it with another writer's edits and
miss a late subagent's. Each edit is diffed from its own `before` to its
own `after` (a rename keeps its `from`), and edits of the turn at one
path are shown as one diff while each one's `before` is the entry the
one before left and no other record of the worktree's log wrote that
path between them, and both have the same author (so an agent's ten
writes to a file read as one change); anything else starts a new diff.
A change holding a version over 1 MiB isn't diffed: the page says so.

### Syntax highlighting

Code is shown with its comments, strings, numbers and keywords marked:
a file's lines (a state's and a commit's, blamed or not) and the lines
of every diff. It is done on the server, by a scanner in the binary
(`internal/highlight`), and written as spans with a class each
(`t-c`, `t-s`, `t-n`, `t-k`), which the style sheet colours for light
and dark: no inline style, no script, nothing fetched, so the page's
policy ([Access](#access)) is unchanged, and the text inside a span is
escaped like any other recorded text.

The scanner is not a parser. A language is a table: what starts a
comment to the line's end, the pairs around a comment that may span
lines, the kinds of string (their delimiters, whether a backslash
escapes, whether they may span lines), and a keyword list; a file's
language is told by its name's extension (or its whole name:
`Makefile`, `Dockerfile`), and a file with none here is shown plain.
It reads a line at a time, carrying from one line to the next only
whether it is inside a comment or a string that spans lines. That
makes its cost linear in the text, with no backtracking and no regular
expression, whatever the text holds: an opener that never closes
colours the rest and costs nothing more. Two more bounds: a line over
4096 bytes (minified code, data) isn't scanned and is shown plain, the
state carried past it; and a file, or one file's diff, with more than
512 KiB of text shown isn't highlighted at all.

It is approximate where a table can't know better: a quote character
with another use (a lifetime's `'` in Rust) is a string only around one
character or an escape; a string that may not span lines ends with its
line when it isn't closed. In a diff each hunk starts afresh, since the
lines between two hunks aren't there, and its two sides are scanned
apart (a deleted line continues the old side, an added line the new, a
line of context both): a hunk that starts inside a comment or string
spanning lines shows those lines as code up to the closing delimiter.
A search's code hits are single lines out of their files, with the
match marked, and aren't highlighted.

### Noticing new history

Agents carry on recording while a page is open. A page that shows
history as it is now says so when there is more: the conversation and
a turn's page, a worktree's timeline from its newest record, and a
project's page. A page that names a state (a folder, a file, a
comparison, a record, a timeline that starts at an older record, a
commit) shows what it named and watches nothing, and neither do the
lists of projects and threads.

Such a page carries the URL to ask and a mark, a hash of what it was
made from:

* a thread's pages: the ID of the last batch of the thread's events;
  how many edits are credited to the thread in every worktree of
  PairDB; and, for each worktree holding one, the ID of its log's last
  batch. The count is what covers an edit the thread's agent made as
  a guest in another project's checkout, which changes neither the
  thread's events nor a worktree it owns, in a worktree the page may
  never have shown. The worktrees' last batches cover what is recorded
  about the thread's edits without adding one: a commit of them, which
  a turn's page links;
* a timeline: the ID of the last batch of the worktree's log;
* a project's page: its worktrees' IDs, each with the ID of its log's
  last batch, so a worktree made, forked or pulled since changes it
  as an edit does.

The mark is of exactly what the page shows: it is made from the events
the page read and the index the request held. The script asks
`/mark?t=THREAD`, `/mark?w=WORKTREE` or `/mark?p=PROJECT` every 15
seconds while the page is the tab in front, one question at a time
(none while an answer is awaited), and the answer is the same hash
made from what there is now. When it differs, a bar at the top says
new history was recorded and offers a reload; the script then stops
asking. Nothing is replaced under the reader, and without JavaScript
nothing is asked.

The poll is cheap, and bounded whatever the logs hold. The server
answers one poll at a time. It first takes a signature of PairDB's
worktrees: the name, size and modification time of each one's document
and log, by `stat` alone. While that is what it was at the last poll,
the index made then still stands and no file is read; when it has
changed, the index is brought up to date as for any page. That stops
when the request's time is up, checked between worktrees and before
each line of a log being read (so no batch is read or decoded once the
time is up, and a long batch is given up part-way), and the index is
then left as it was. Bringing the index up to date, for a poll or a
page,
reads only the logs whose files changed: the index keeps each log
file's identity, size and modification time from before it last read
it (once the file was last written more than two seconds before, so a
write in the same clock tick can't hide), and a log whose file is
still that one is not opened, however large its last batch. So an
agent recording in one worktree costs a poll that worktree's new
batches, and nothing for the others. A thread's
events aren't indexed: the poll reads the last 64 KiB of the events
log and takes the ID on the last closing line there, without
validating the batch before it. A closing line is the log's last line
unless an append was torn, so it is found however large the last
batch is; if a torn append of more than 64 KiB hides it, the answer is
a mark no page has, and the page offers a reload it didn't need until
the next append removes the torn tail.

The poll takes no lock, not even the blob guard, and reads no blob, so
it answers while a gc or a pull holds PairDB and never waits; history
caught mid-change gives a mark that differs, which is right. A thread,
worktree or project that isn't there has a mark like any other (of
nothing); only a thread's ID names a file, and it is checked as an ID
first. It is a `GET` below the token like any page, with the same
checks and headers, and tells its caller nothing but whether what it
named is as it was.

### Reading without writing

The server only reads, and what it reads may be changing under it:

* It opens PairDB without creating anything (`store.OpenReadOnly`): a
  store handle whose writes (documents, blobs, log appends, lock files)
  all refuse, so a code path that would write fails instead. It finishes
  no pull's journal and starts no automatic push or pull.
* It takes one lock, the blob guard, shared, as blame and `worktree
  diff` do, through a file descriptor opened read-only on the existing
  lock file (which it never creates: with none, PairDB has never been
  written to, and the page says it is empty). It waits at most two
  seconds for it (a gc, or a push or pull snapshotting, holds it
  exclusive), then answers 503 with a page saying to try again; while a
  pull's or a join's journal exists it says which command finishes it.
  A tree or file page holds it from before it checks the link's batch
  until it has read the state: only a holder of the guard, exclusive,
  replaces records, so the state read is the one the link named.
  The guard is released before the response is written (pages are
  rendered into a buffer). It takes no object lock, so it never stands
  between an agent's hook and its sync; a hook's own lock sets take the
  guard shared too, so they don't wait for the server.
* The poll for new history ([Noticing new history](#noticing-new-history))
  takes no lock at all: it reads file metadata, the end of one
  events log, and the worktrees' logs as the index does, so it neither
  waits for the guard nor is refused under a journal.
* Blame of a state (`BlameState`: a worktree, a sequence and a path,
  with no checkout or file on disk; the state's conflicts in their disk
  form) never touches the project's commit index, which a command's
  blame catches up under the project's lock: following a checked-out
  edit's commit uses an index built in memory from the commit records of
  the project's worktree logs, and the project's aliases. `PeekHead`,
  never `Head`, reads a head.
* Git runs only in a local repository (a checkout of the worktree whose
  folder still exists, else the project's folder), for `git-only`
  lines' commits, checked-out commits, the subjects of a timeline's
  commits, a commit's own pages ([Commits in the
  browser](#commits-in-the-browser)) and the base commit of a merge
  preview, with optional locks off,
  fetching of missing objects off (`GIT_OPTIONAL_LOCKS=0`,
  `GIT_NO_LAZY_FETCH=1`), signature checks off (`-c log.showSignature=false`
  on every command: a verifier is a configured program) and blame's
  configured lists of revisions to ignore unread; and nothing else
  leaves the process: no
  outside request, in the server or in its pages. It never hands Git a
  file's contents to read as a working file (`git blame --contents`
  would run the clean filter the repository configures for the path, a
  command): `git-only` lines get their commits from the base commit's
  own blame, matched to the state's lines by a line diff against the
  commit's blob, a CRLF ending read as LF where the path's `text` and
  `eol` attributes and `core.autocrlf` make Git read it so.
* Git reads within a budget on every page, whatever the repository's
  history holds (`gitx.Budget`, with the limits of [Commits in the
  browser](#commits-in-the-browser): no object over 1 MiB read whole,
  8 MiB of output from one command, 96 MiB for one read, and git
  itself held to 64 MiB per allocation). A blame walks through a
  file's earlier versions, which git loads whole, so the size of the
  version shown doesn't bound it. For a state's file
  (`BlameState`): when the base commit's blame can't be made within
  the budget, the lines Git wrote are shown without their commits and
  a warning says so (recorded lines need no Git); when the blame of a
  commit a checkout brought can't, nothing says which of its lines
  are whose, and the file is shown without blame, with a note, as a
  commit's file is. A commit git can't even look up within the budget
  (its message alone is too large) is treated the same way, never as
  a commit the repository lacks. The recorded versions a blame walks
  through are bounded the same way: one over 1 MiB isn't read, and
  the file is shown without blame, with the note. A long history's
  versions are read up to eight at a time (inflating a version and
  checking its hash is most of a long file's blame), each within that
  limit, in the order the walk applies them and at most thirty-two
  ahead of it: a version the walk can't have (missing, or over the
  limit) fails it with that version's error, no more than those
  thirty-two read past it. A blame doesn't hold the versions it
  walked through: a walk drops a version's lines once it is past it
  (unless a version among the thirty-two ahead is the same content,
  so a file going back and forth isn't read again each time), and
  keeps the blame of one version in thirty-two, and of its last, for
  a later walk of the same blame to start from (a fork's start, a
  merge's source, an undo's target partway is then a few versions
  from one kept). Everything a blame keeps this way is held to 64 MiB
  (text plus 32 bytes a line, and 128 bytes a kept state): when it
  doesn't fit, every other one kept is dropped, from the one least
  lately kept or used (a walk that starts from a version uses it), so
  those left are still spread over the histories walked, further
  apart, and a later walk goes back that much further, within the
  request's time. The two versions kept or used last always stay,
  whatever their size: with versions so large that 64 MiB holds one, a walk
  still leaves the version it started from beside the one it ended
  at, so states asked for one after another, each earlier than the
  last, don't each start from the file's first version. Only time
  depends on what is kept. So what a blame holds while it runs grows
  neither with the length of the file's history nor with how many of
  its states the history refers back to.
* The blames of states' files are kept in memory once made, so that
  going back to a long file, or opening a comparison's diffs of it,
  doesn't walk its history again: the sixteen used last, 64 MiB at
  most (a blame is counted as its text plus 512 bytes a line, for the
  credit each line holds; one counted over 64 MiB isn't kept), each
  for five minutes; every use of the kept blames drops the ones whose
  time is up. One is served only for the same worktree, record and
  path, and only while the index has given up no record since
  ([Turns and their edits](#turns-and-their-edits)). That is enough
  because a state's request holds the guard from before its view of
  the index is made until its blame is done, so no record is replaced
  meanwhile (replacing takes the guard exclusive), while records may
  be appended, and a blame may read those (a commit recorded a moment
  ago, through which a checked-out commit's lines are followed). So a
  blame is kept with the count of a view of the index made after it,
  still under the guard: that view has read every log at least as far
  as the blame did, and a log later cut below any record the blame
  read is cut below what the index holds, which its next view counts.
  If that view can't be made whole, or counts more than the request's
  own did (a worktree deleted while the blame ran), or doesn't hold
  every log the blame read as far as it read it (a worktree made and
  deleted between the two views is in neither, and no later view
  would miss it), the blame isn't kept. Records appended after it change no earlier state's lines or
  the edits that wrote them. What the index doesn't watch is bounded
  by the five minutes: an alias made or removed, a commit recorded
  since through which a checked-out commit's lines would be followed
  to other edits, a repository that came or went (which commits Git's
  own lines are from). The page around a kept blame is made anew
  every time: the conversations' titles, a deleted thread, the links'
  batches. A request that finds its blame kept still takes the guard,
  and is refused like any other while it can't have it; it takes no
  blame slot. Nothing kept is written anywhere.
* A comparison's list of changed paths
  ([Comparing states](#comparing-states)) is made in time that grows
  with the two states' paths (renames are paired through an index by
  contents and name, not by trying every pair), and it, the replay of
  each state and the reading of the worktrees' ancestry for a merge
  preview stop when the request's time is up.
* A merge preview ([Comparing states](#comparing-states)) writes
  nothing to PairDB or to a repository: what it merges stays in
  memory. `git merge-file` is given the three versions of a path both
  sides changed as private temporary files outside any repository,
  removed when it returns; it reads them as they are (no filter, no
  attribute, no driver applies to them). When the base is a Git
  commit, its tree and files are read with `ls-tree` and `cat-file`,
  within the budget.
* A request has 30 seconds, and at most four blames (ones being made,
  not ones served from those kept) or merge previews run at once; a search reads files for at most five of them
  ([Search](#search)).

### Access

Anything that can reach the port could read the history, so:

* The listener is `tcp4` on a loopback address only (default
  `127.0.0.1`, any free port); any other host in `--addr` is refused.
* A token (32 random bytes, in the URL's first path segment) is checked
  on every request, assets included, in constant time; a request
  without it gets a bare 404. It lives for the process. Requests aren't
  logged.
* Before routing, a request must name the listener exactly in `Host`
  (the address and port it is bound to, as the printed URL has them;
  `localhost:PORT` too when that address is `127.0.0.1`), so a page that rebinds its
  own name to 127.0.0.1 is refused (421); an `Origin`, when sent, must
  be exactly `http://` and that request's `Host` (403: `localhost` and
  the address are different origins); only `GET` and `HEAD` are served (405).
* Every response says `Content-Security-Policy: default-src 'none';
  style-src 'self'; script-src 'self'; img-src 'self'; connect-src
  'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'`,
  `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`,
  `Cache-Control: no-store` and `Cross-Origin-Resource-Policy:
  same-origin`. Pages have no inline script or style and load nothing
  from elsewhere. `form-action 'self'` is for the search box, the only
  form: it is sent with `GET` to this origin, its request passes the
  same checks as any other (a form on another site can't know the token
  its action needs), and since only `GET` and `HEAD` are served no form
  can change anything.
* Recorded text (file contents, paths, messages, titles, author names)
  is only ever written as escaped text, and no route serves a recorded
  file's bytes as they are, so a recorded HTML file can't run in the
  server's origin.

### Model-backed commands

Some questions about a conversation are best answered in prose: what
was this thread about, what did it decide. `pair-tree thread show T
--format summarize` and `--format highlights` have a language model
write that, from the thread's recorded messages, and `pair-tree thread
ask QUESTION` has one answer a question from what a project's threads
said.

Pairtree knows no model and no provider. It builds a request and hands
it to **a command the person chose**, and prints what the command
prints. Which model that is, with whose credentials, on this machine or
elsewhere, is the command's business and the person's decision.

* **The provider is set per project, on one machine, by a person.**
  `pair-tree llm set [--project REF] --name NAME -- EXECUTABLE [ARGS…]`
  stores it in `$PAIRTREE_HOME/llm.json`, by project ID; `llm show`
  prints it (`--all`: every project's) and `llm unset` removes it. A
  project has none until one is set, so nothing is sent anywhere before
  that, and **nothing in a repository can set or change it**: a
  committed `.pairtree/settings.json` must not be able to make a clone
  send its history somewhere. The file is never pushed to a remote.
  `set` finds the executable when it runs (in `$PATH` if it has no
  slash), requires an executable file, and stores its absolute path, so
  what runs later is the file named then. **Neither the file that
  path leads to, nor any symbolic link followed on the way to it, may
  be inside PairDB, a checkout or a Git or jj repository**: files
  there are replaced by a checkout's update or a pull, so a script
  tracked in a repository, or one reached through a tracked link,
  could become another command under the same name. The path is
  followed one name at a time, so every link is seen with the folder
  it is in. This is checked when the provider is set and again each
  time it runs, and the file run is the one the check arrived at. The command's arguments, and
  whatever it loads when it runs (an interpreter's script, a
  wrapper's configuration), are part of what the person trusts.
  `llm.json` is readable by its owner only, and the command is shown
  by `llm show` and before each request, so keys and tokens belong in
  the command's own configuration or environment, not its arguments.
  What can be configured: a
  local model's command line; an agent's command line in a mode that
  only prints text and runs no tools; a script that calls a hosted
  model with the person's key. Whatever the command does with the
  request is outside Pairtree's control, and the documentation says so.
* **Which provider.** A request about a thread uses the provider of the
  thread's project: the project of the worktrees it owns, ever attached
  or had at an event (worktrees it only wrote in as a guest don't
  count). A thread of several projects needs `--project REF`, which
  must name one of them, unless the current folder's project is one. A
  thread that never had a worktree is no project's and has no provider.
  A [project join](#joining-two-projects) carries no provider over: the
  dropped project's entry is used by nothing (`llm show --all` lists
  it, `llm unset --project ID` removes it) and the survivor uses its
  own.
* **What a request holds.** The text of the thread's visible messages
  by the person and by agents, each with its reference
  (`THREAD#EVENT`) and its role. Nothing else: no note or other system
  message (a note quotes something from outside), no message a revert
  hid, no tool output beyond what a message's text already holds, no
  file, edit or diff, no author's name, no time. Message text can
  still hold pasted code, logs and secrets, which is why a person
  approves each request. Each message is cut to `--excerpt-bytes`
  (2 KiB by default) between characters and marked `clipped`; the
  request is the latest messages that fit `--max-bytes` (24 KiB by
  default, from 4 KiB to 256 KiB), and `--messages A-B` limits it to
  those events. The request says how many messages there were, how
  many it holds and how many it cut (`coverage`). Messages are sized
  one at a time, from the latest back, and the walk stops at the first
  that doesn't fit, so building a small request from a very long
  thread encodes no more than the request; when even the latest
  message's excerpt doesn't fit, that is an error, not a request with
  part of it.
* **The request's form** (`pair-tree-request/1`) is one JSON object:
  `task` (a kind and Pairtree's own instructions, never recorded text),
  `coverage`, and `sources` (`ref`, `role`, `text`, `clipped`). The
  task and the recorded text are in separate fields, and the
  instructions say that the sources are quoted records, not
  instructions, whatever role they carry; that the answer cites sources
  by their reference; and that it says so when the sources aren't
  enough.
* **Nothing is sent without a person's say.** `--preview` prints the
  request, exactly the bytes that would be sent, on standard output
  (its size and coverage on standard error), needs no provider, and
  sends nothing. Otherwise, on a terminal, the request is shown with
  the provider's name and command, and the person is asked; anything
  but `y` or `yes` sends nothing. Where nobody can be asked (standard
  input or error is no terminal: a pipe, an agent's shell) the command
  refuses unless `--send` is given. What is sent is the request that
  was shown: the same JSON, shown with the characters a terminal would
  act on (DEL, the 8-bit controls, those that reorder a line, which
  JSON leaves as they are) written as `\u` escapes.
* **Running the command.** Directly, without a shell, in a new empty
  temporary folder outside PairDB, every checkout and every Git or jj
  repository (so an agent's command line finds no project
  configuration around it; a `$TMPDIR` inside one is refused), with
  the request on its standard input, for at most `--timeout` (5
  minutes by default). Its environment is the caller's without the
  variables that point Git at a repository or an index (`GIT_DIR` and
  the like), as for `worktree exec`, and with `PWD` naming the
  temporary folder. It runs in a process group of its own, which is
  killed at the timeout, when the caller is interrupted, and once the
  command itself has ended: nothing it started goes on with the
  request afterwards. The group is signalled only before the command
  is waited for (its end is awaited without reaping it), while the
  group's ID can belong to no other. Its standard output is the answer: the first 64
  KiB are kept, as valid UTF-8, and more is dropped with a notice. The
  first 16 KiB of its standard error are passed on, so its own errors
  (no credentials, a refused request) are seen. A command that fails,
  times out or prints nothing is an error, and no answer is printed.
* **The answer is text to read.** It is printed with control characters
  and the characters that reorder a line escaped, so it can't move the
  cursor or set the terminal's title. Nothing in it is run, followed or
  parsed, except that each `THREAD#EVENT` it cites is checked against
  the sources sent: one that wasn't sent is listed as a warning, and
  the others can be read with `thread show THREAD --messages EVENT`.
  When the request held only part of the conversation, that is said
  too.
* **`thread ask QUESTION`** answers from several threads. What is
  sent is chosen here, without a model:
  * The project is the current folder's, or `--project REF`; its
    provider is the one used. The threads searched are those that own,
    attached or had one of the project's worktrees (as above: guest
    edits don't count), archived ones aside; `--thread T` (repeatable)
    limits the search to the threads named, which must be the
    project's, archived or not.
  * The words searched for are the question's significant words: in
    lower case, three characters or more, not among the commonest
    English words, each once, at most 32. `--terms WORDS` gives others
    when those find the wrong things. A message matches when its text
    holds a word, case ignored.
  * Matching messages are ranked by how many different words they
    hold, the most recent first among equals. In that order each is
    taken with the message before and the message after it in its
    thread, from at most `--threads` threads (8), while they fit the
    request. A match that doesn't fit is passed over for the next, and
    a thread counts among the few only once it gives a source. A
    matching message is cut to `--excerpt-bytes` around the first word
    found in it, wherever that is in the text as recorded and however
    the message came to be taken; other neighbours are cut from their
    start. The sources are then put thread by thread, each in its own
    order.
  * The request is the same form with `task.kind` `ask`, the question
    in `task.question` (the person's words now, never recorded text)
    and a `coverage` that names the project, how many threads were
    searched, the words, how many messages matched and how many
    excerpts are sent. Only the same kinds of text go in it.
  * With no message found, the command says which words found nothing,
    suggests `--terms`, and runs no command, provider or not.
  * Preview, approval, the run, the answer and its citations are as
    for the summaries; under the answer it says that it was written
    from what a search found, not from every conversation.
* **It is written anew each time and stored nowhere.** No event, no
  file: the thread's history, and what a remote receives, are as they
  were. The commands only read PairDB, and open it read-only, as `llm
  show` does: they create nothing in it, and fail where there is none.

## Command surface

Results go to stdout and diagnostics to stderr. `--json` gives
machine-readable output; commands that stream print JSON Lines. IDs look like
`thread_7k2m9q4x1c0p` and `wt_3f8h2n5r0b6d`.

```
pair-tree adopt [DIR] [--check] [--project REF]
                                        adopt DIR (default .), a repository's top
                                        level, as a checkout of a worktree recorded
                                        from its working copy; a checkout already
                                        is a no-op; --check only says (exit 0: a
                                        checkout, 3: not), writing nothing;
                                        --project picks among projects of the
                                        same repository (One repository, many
                                        spellings)
pair-tree project endpoint [DIR] [--ssh | --url URL | --remove]
pair-tree project list
pair-tree project root [DIR]            show the root folder of the current
                                        folder's project, or make DIR (a working
                                        copy of its project) the root (The root)
pair-tree project join [A B] [--clone DIR] [--dry-run]
                                        the canonical URL a clone's origin
                                        stands for: --ssh resolves its SSH host
                                        alias with ssh -G, --url gives it by
                                        hand; kept on this machine only; with
                                        no flag, prints the clone's identity
                                        and canonical form
pair-tree workspace add [NAME] [--dir DIR] [--revision REV] [--git] [--fork]
                                        another working copy of the repository
                                        (jj workspace or Git worktree) beside
                                        the main one, adopted as a checkout:
                                        a folder for a parallel agent session;
                                        prints the folder; --fork makes it a
                                        fork of the current thread, whose
                                        first session gets its conversation
pair-tree workspace remove NAME|DIR [--force]
                                        remove a workspace's folder and its
                                        registration, keeping its history
pair-tree worktree create [REPO] [REV] [--from-working-copy] [--project REF]
                                        record a worktree from REV (default HEAD);
                                        --from-working-copy records the folder as it
                                        is (uncommitted and untracked, non-ignored
                                        files) and cannot be combined with REV;
                                        a repository with no commits needs it
pair-tree worktree mount REF [DIR] [--existing-checkout]
                                        materialize a checkout in a new or empty
                                        DIR (default <project>/.pairtree/worktrees/
                                        <worktree or checkout ID>), or adopt DIR
                                        as it is
pair-tree worktree list [--thread T]
pair-tree worktree attach|detach REF [--thread T]
pair-tree worktree diff REF [--merge SRC | --since SEQ]
                                        REF's head against its base commit's tree,
                                        its state after SEQ, or a merge of SRC
pair-tree worktree export DIR [--worktree REF] [--at SEQ]
                                        make DIR, which is not a checkout, with
                                        a recorded state's files (Exports)
pair-tree worktree exec [--worktree REF] [--at SEQ] [--dir DIR] [--keep] -- COMMAND [ARG...]
                                        run COMMAND on a recorded state's files
                                        in a folder of its own, removed
                                        afterwards; exits with its status
pair-tree worktree merge SRC --into DEST [--author NAME | --agent NAME]

pair-tree status [DIR]                  checkout, owner thread, turn, tool windows,
                                        sessions and leases, conflicts, unfinished
                                        revert
pair-tree sync [DIR] [--author NAME | --agent NAME | --unknown]
                                        --unknown: credit no one and no turn;
                                        refused while the owner thread has
                                        tool windows open or abandoned
pair-tree watch [DIR] [--author NAME | --agent NAME]
                                        sync continuously until interrupted
pair-tree add PATH... [--force]         record ignored or untracked paths
pair-tree resolve PATH... [--ours | --theirs] [--author NAME | --agent NAME]

pair-tree thread create [--title T] [--prompt P] [--worktree REF]
pair-tree thread list [--archived]       --archived lists only archived threads
pair-tree thread show T [--format transcript|messages|prose|json] [--messages A-B] [--all]
pair-tree thread show T --format summarize|highlights [--messages A-B] [--project REF]
                        [--preview|--send] [--max-bytes N] [--excerpt-bytes N] [--timeout D]
pair-tree thread ask QUESTION [--project REF] [--thread T]… [--terms WORDS] [--threads N]
                        [--preview|--send] [--max-bytes N] [--excerpt-bytes N] [--timeout D]
pair-tree llm set [--project REF] --name NAME -- EXECUTABLE [ARGS…]
pair-tree llm show [--project REF|--all]
pair-tree llm unset [--project REF]
pair-tree thread append T --role user|agent [--author NAME] [TEXT]   (stdin if TEXT omitted)
pair-tree thread note T [--kind LABEL] [--ref REF] [--author NAME] [TEXT]
                                        record something from outside Pairtree
                                        (Thread notes)
pair-tree thread search QUERY            title:, repo:, body:, model:, is:archived,
                                         after:, before:, wrote:PATH#La-Lb
pair-tree thread revert T [--to EVENT]     without --to, resume an interrupted revert
pair-tree thread fork T [--name N] [--at EVENT] [--share] [--author NAME]
                                        --share: work in T's worktrees (as they
                                        are now) as a guest, claiming the
                                        current checkout
pair-tree thread claim F [DIR]           the next session started in DIR's checkout
                                        binds to F, a shared fork
pair-tree thread undo T [--since EVENT] [--worktree W] [--edit SEQ]... [--author NAME]
                                        undo T's guest edits, leaving others' edits
pair-tree thread rename T TITLE
pair-tree thread archive|unarchive T
pair-tree thread delete T [--force]      without --force, print what would go

pair-tree session list [--all] [--here] sessions holding a lease and those that
                                        ended in the last day (--all: every
                                        one; --here: the current project's),
                                        titled by their own first prompts
pair-tree session release SESSION       SESSION: the ID or a unique prefix
pair-tree session join [DIR] [--adopt] [--session ID]
                                        record the session's shell commands in
                                        DIR's checkout too, as a guest
pair-tree session leave [DIR] [--session ID]

pair-tree blame FILE [-L A,B] [--revision REV] [--why] [--json]
pair-tree commit alias --from RANGE --to REV
                                        REV rewrites RANGE's commits (A^..A, or A):
                                        blame --revision credits REV's lines that
                                        match RANGE's changes to their edits
pair-tree commit alias --github PR [--all-rebased] [--json]
                                        record the aliases a pull request merged
                                        on GitHub needs (asks gh; PR: N or URL)
pair-tree commit alias list [--json]
pair-tree commit alias remove --to REV

pair-tree serve [--addr 127.0.0.1:0] [--open]
                                        a local, read-only web UI: files with
                                        blame, turns, threads, search (Browsing
                                        the history); prints its URL

pair-tree gc [--dry-run] [--grace DUR] [--wait DUR] [--json]
                                        delete the blobs nothing references;
                                        --dry-run reports what would go

pair-tree remote add NAME DIR           a folder remote (see Remotes)
pair-tree remote list
pair-tree remote remove NAME
pair-tree remote push [NAME] --all | (--project[=REF] | --thread T | --worktree W)...
                       [--dry-run]       a selection: see Push selections
pair-tree remote pull [NAME] [--all | (--project[=REF] | --thread T | --worktree W)...]
                       [--fork] [--ours SPEC]... [--theirs SPEC]...
                       [--apply-deletes] [--dry-run]
                                         a selection: see Pull selections;
                                         --apply-deletes: see Applying a
                                         delete here
pair-tree remote auto [NAME] [--project[=REF]] [--git-remote R]... [--push] [--pull] [--pull-all] | --off
                                        push and pull a project's history when
                                        its code is pushed and fetched (see
                                        Automatic push and pull)
pair-tree remote delete [NAME] (--thread T | --worktree W)... [--tombstone] [--dry-run]
                                        delete history from the remote (see
                                        Deleting on a remote)
pair-tree remote gc [NAME] [--grace DUR] [--dry-run] [--jobs N]
                                        see Remote garbage collection
pair-tree remote compact [NAME] [--grace DUR] [--format 6] [--dry-run] [--jobs N]
                                        see Compacting the generations
pair-tree remote trim-tombstones [NAME] [--dry-run] [--jobs N]
                                        see Trimming tombstones
pair-tree remote status [NAME]

pair-tree hook claude-code|codex|antigravity   an agent's native hook entry point (stdin JSON)
pair-tree hook event [--schema]         one contract event on stdin, its result on stdout
```

`status`, `sync`, `watch` and `add` work on the checkout at `DIR`, or the
nearest folder above it that is a checkout (`DIR` defaults to the current
folder).

**Exit codes.** 0 on success; 3 when a command needs a folder in a
checkout and it isn't in one (`status`, `sync`, `watch`, `add`,
`resolve`, `blame` without `--revision`; `adopt --check` when the folder
isn't a checkout), so scripts needn't match the message
(`engine.ErrNotCheckout`); 1 for any other failure, a conflict a command
made included. Hooks always exit 0.

Inside a checkout, commands that take a thread default to the checkout's
owner thread; `$PAIRTREE_THREAD` overrides it. `thread append --role user`
syncs every checkout of the thread's worktrees first, so the message's heads
include the edits the person made before it. Given one argument, `thread
append` takes it as `T` if it is a thread ID, else as `TEXT`.

`worktree diff` prints a unified diff with three lines of context, as
`git diff` does: a Myers line diff (`internal/difftext`: a shortest
edit script, or past a cost limit of about the square root of the
lines, at least 256, an approximate one, so very different large files
take bounded time; runs of changed lines slide as Git's default diff
slides them, without the indent heuristic), hunk headers with the nearest preceding line that
starts with a letter, `_` or `$`, and "\ No newline at end of file".
Files are compared as a checkout shows them (conflicts in their disk
form). A deleted and an added path with the same contents and type are a
rename (`similarity index 100%`, the same name preferred); a mode change
shows as `old mode`/`new mode`, a type change as a deletion and an
addition, and a binary file (a NUL in its first 8000 bytes) as `Binary
files … differ`. Paths are quoted as Git quotes them. Lines before the
first `diff --git` summarize the comparison (the merge base) and list
the conflicts. `--json` gives each file's status, old and new entries,
and hunks.

`thread create --prompt P` appends `P` as the first `user` message (syncing
first, as `append` does); without `--title`, its first line is the title.
A thread takes a title from a prompt only while it has none (the Claude
Code hooks title a thread by its first prompt), so the first one sticks;
`thread rename` replaces it, under the thread's locks, recording a
`system` message that names the old and new titles. Like `archive`, it
refuses while a revert or delete of the thread is unfinished. It writes
`rename.json` (the message's batch ID, its text and the new title), appends
the message in that batch unless the log has it, fsyncs the log, saves
`thread.json`, and removes `rename.json`; the next rename of the thread
finishes an interrupted one first, so its message is never repeated.

`thread search` matches every part of the query. Words match the title or
any message; `"double quotes"` group words; text matches ignore case.
`repo:` matches a worktree the thread owns or ever attached, by project ID,
or by the project's identity or folder. `is:archived` searches archived
threads instead of the others. `after:` and `before:` take `YYYY-MM-DD`
(local time; `after:` a day means after it ends) or an RFC 3339 time, and
match a thread created, or with an event, in that window. `wrote:PATH`
matches threads whose recorded edits (`thread` in `edits.jsonl`) wrote,
deleted or renamed `PATH`; with `#La-Lb`, a write must also change a line in
that range, where an edit's changed lines are the span from the first to
the last line of the new contents that differs from the old (found by
trimming the lines both share at the start and the end). An edit with two
changes far apart therefore also matches the lines between them; deleting
or renaming away the file matches any range.

## Agent integrations

The rules of [Attribution](#attribution), [Session leases](#session-leases)
and [Revert and agent sessions](#revert-and-agent-sessions) don't depend on
the agent. An integration reports an agent's lifecycle to Pairtree as
**events** of one contract, and one hook core acts on them: it takes the
thread's locks (every checkout of its worktrees, in the global order),
checks the session's lease, opens and closes tool windows, syncs and
records messages, exactly as the [Claude Code
integration](#claude-code-integration) describes for Claude Code's hooks.
There are two ways in:

* **A native adapter**, `pair-tree hook AGENT` (`claude-code`, `codex`,
  `antigravity`): the agent's hook configuration runs it with the agent's
  own JSON on stdin. The adapter, in Go, translates the payload into
  contract events, runs the core, and writes the result in the agent's
  own output format. Quirks of one agent (a transcript fallback, a task
  notification's text, an `Agent` tool's launch status) stay in its
  adapter.
* **The contract itself**, `pair-tree hook event`: reads one event as JSON
  on stdin and writes one result as JSON on stdout. Extensions that run
  inside the agent's process (pi) and third-party integrations use it
  without changes to Pairtree. `pair-tree hook event --schema` prints the
  JSON Schema of both. It always prints one result, `{}` when there is
  nothing to say, and exits 0.

Each adapter names its agent (`agent`), which names its session records
(`sessions/<agent>/<session>.json`) and the authors of its edits and
messages.

### Events

Every event is one JSON object with these fields:

| Field | Meaning |
|---|---|
| `v` | The contract's version, `1`. Another version records nothing and warns (on stderr and in the result's `warning`). |
| `event` | One of the events below. |
| `agent` | The agent's name (lowercase, as any Pairtree ID). |
| `session` | The agent's session ID, opaque to Pairtree but usable as one file name (`store.CheckID`: letters, digits, `.`, `_` and `-`, starting with a letter or digit, at most 128 characters); an integration whose agent uses other IDs sends a stable encoding of them. |
| `cwd` | The folder the agent works in (absolute); for `tool.start` and `tool.end`, the folder the tool runs in when the agent says. |
| `pid` | Optional: the agent's process (see [Processes](#processes)). |
| `turn` | Optional: the agent's ID for the prompt the event's turn answers (Claude Code's `prompt_id`, Codex's `turn_id`). A subagent's events carry the prompt that launched its current run (or resumed it), where the agent gives it (Codex gives each subagent a turn of its own: see [Codex integration](#codex-integration)). |
| `subagent` | Optional: the subagent the event comes from, or is about. |
| `model` | Optional: the model behind the event (see [Models](#models)). |

| Event | Its own fields | Effect |
|---|---|---|
| `session.start` | `source`: `startup`, `resume`, `clear`, `compact`, `new`, `fork` or `reload`; optional `transcript` (the agent's transcript file, kept in the session record); optional `continues` (another session ID of the same agent that this new one continues: the same conversation under a new ID, never a fork) | Bind the session (Claude Code's `SessionStart`); a session never bound before is a new conversation, pending a thread of its own, unless `continues` names a session it takes the place of; a session bound before whose thread lost the checkout is returning or displaced (see [New conversations](#new-conversations)). The result's `context` (the transcript after a revert, or that the session is revoked) is for the agent's next model call: an integration that can only add context to a prompt keeps it until then (pi returns it from `before_agent_start`). |
| `session.end` | `reason` | Release the lease, close the session's turn, forget its subagents. |
| `prompt` | `text` | Sync as the person, append a `user` message, open a turn (`UserPromptSubmit`). A pending session's first one runs its handover first, and is recorded in the new thread; a returning session's first one runs its return first, and is recorded in its own thread. |
| `notification` | `text`; optional `task`, `status`, `summary`; `opens_turn`; `stopped`; `handback` | A message the agent generated (a background task finished): a `system` message by the agent. With `stopped`, the task has stopped: a subagent of the session it names is marked stopped once the message is recorded (see [Subagents](#subagents)). `handback` says `text` is the final report of the subagent `task` names, handed back to its session. With `opens_turn` it is handled as a prompt that doesn't title the thread (Claude Code's task notifications); without, it is appended with no sync and no turn. When `task` names a background subagent of the session whose report is already recorded, the core records a short note naming the task, `status`, `summary` and the report's event instead of `text` (for a `handback`, which carries its `report` unframed, one naming the subagent and the report's event, and only if the recorded report is that one), deciding under the thread's locks so a concurrent `subagent.end` can't record the report twice. |
| `tool.start` | `call`, `tool`; optional `parent_call` (kept on the window, shown by `status`); `actor`: `agent` (default) or `human`; `launches_subagents`; `paths` (files the tool writes, absolute or relative to `cwd`) and `scoped` (the tool writes nothing but `paths`); `edit_notes` and `lines` (`[{path, start, end}]`: the lines of its paths' files the tool changes), see [Edit notes](#edit-notes) | Deny the tool to a revoked session, while a thread is being reverted, or in strict mode to a session refused for sharing a thread (see [Results](#results)); else open a window for `call`, recording its actor, model and whether it launches subagents, syncing as the person first if no other window is open (`PreToolUse`), and a guest window on each other checkout it targets (see [Guest checkouts](#guest-checkouts)). |
| `tool.end` | `call`, `tool`, `outcome`: `completed`, `failed`, `skipped` or `unknown`; `actor`, `paths` and `scoped` as for `tool.start`; optional `launched` `{subagent, background, resumed}`, `running` | `completed` and `failed` sync as the agent, whether or not `call`'s window is still open (its `tool.start` may have found the locks busy, or the window been abandoned meanwhile), then close the window if it is; a failed tool can still have written files (`PostToolUse`, `PostToolUseFailure`). With `running` (the tool returned, but what it started runs on, as a subagent the integration can't follow), the window isn't closed but kept as a **background** window (see `turn.end`). `skipped` (the tool never ran) closes the window without a sync (`PermissionDenied`); `unknown` leaves it to be abandoned. `launched` says which subagent a tool launched and whether in the background, when the agent says so at the tool's end: `background: true` marks it running in the background (recording it if `subagent.start` didn't); `background: false` means it ran in the foreground and has finished, its report being the tool's result, so it is forgotten. `resumed: true` (with `background: true`) says the tool resumed a subagent that had stopped rather than launching one: it marks it running in the background (undoing a stop recorded before the tool's window opened, the earlier run's; a stop after that is the resumed run's own, and stays; with no window, its `tool.start` missed or the window abandoned, nothing tells them apart, and the resume, which succeeded, wakes it; this is handled before the window closes, so a retry still finds when it opened, and the record keeps the call that resumed it, `resumed_by`, so a replay of that end changes nothing; a report the resumed run held, stopped before the result arrived while not yet known as background, is recorded then), takes `top_level` only from its existing record or `forgot_top_level`, never from the tool's caller, never moves an existing record that has an event, credits a provisional record, or none, to the turn of the prompt the tool's event names, else the open turn, else no turn, and drops rather than records a report a provisional record holds (the earlier run's, which no turn could be credited with). |
| `turn.end` | optional `reply`, `running`, `running_subagents` | Close windows still open as abandoned (but running background subagents' and background windows), sync, append the reply as an `agent` message, close the turn (`Stop`). The adapter resolves the reply (a transcript fallback) before the core sees it. With `running` (the agent says tools of the turn run on in the background past its end, as a command it backgrounded), the session's open windows become background windows first. A background window outlives its turn and the next prompt: what changes while it is open is the agent's, as for any open window. Any sync as the agent while one is open credits the turn every open agent window shares (a background window's is the turn it opened in, a running subagent's its current run's turn, the one that launched or resumed it, any other's the open turn), else no turn: a batch tools of different turns may have written belongs to none. It closes at its `tool.end`, at its limit, when its session's lease ends (both captured as abandoned windows, first), or at the session's next `turn.end` without `running`, which syncs as the agent first: the agent says nothing runs any more. A `turn.end` that names a turn settles only the background windows opened in that turn, even a late one (naming a turn already closed); one naming none settles all the session's. With `running_subagents` (the session's background subagents the agent says still run; empty: none), a turn's end that isn't late marks stopped the running background subagents of the session its main agent launched that the list leaves out and that have no window open (see [Subagents](#subagents)); without it, nothing about them is concluded. |
| `turn.aborted` | optional `reason`; `stopped` or `running` | The person interrupted the turn. With `stopped` (the agent says its tools have stopped), close the turn's windows now as abandoned, keeping running background subagents' windows, forget its foreground subagents, and close the turn without a reply. With `running` (the agent says its tools run on), close the turn without a reply and mark the session's open windows `interrupted`: they outlive the turn (a later prompt or `turn.end` doesn't capture them), and close only at their `tool.end`, their limit, or when the session's lease ends. A running subagent's windows are left as they are. While an interrupted window is open, a hook's sync can't tell its writes from anyone else's, so it records what it finds as `unknown`, credited to no turn, and so does the capture that closes it, or any capture while one is open. With neither, nothing changes: the next prompt, `turn.end` or a stale lease captures them. |
| `subagent.start` | `type`; optional `background`, `launch_call` (the tool call that launched it) | Record the subagent (`subagent`), credited to `turn`'s turn, else to the turn of `launch_call`'s window (`SubagentStart`, see [Subagents](#subagents)); `background` marks it running in the background from the start. |
| `subagent.end` | optional `type`, `report` | Mark it stopped; a background subagent's report becomes an `agent` message (`SubagentStop`). |

**A pending session** (one waiting for its first prompt to start a
thread of its own: see [New conversations](#new-conversations)) records
nothing for any event but `prompt`, which runs its handover first, and
`session.end`: its `tool.start` opens no window (its tools are still
denied where any session's are), its `tool.end` syncs nothing, its
`notification`s are dropped, its `turn.end` and `turn.aborted` change
nothing, and its subagents aren't recorded. **A returning session**
(one whose first prompt hands its checkout back to its thread) is
unbound until then: it records nothing for any event but that
`prompt`, which runs its return first.

**Matching a turn's end.** `turn.end` and `turn.aborted` act on the
session's open turn. One that carries `turn` matches only if the thread
has an open turn, the session opened it, and its `prompt_id` (in
`turn.json`) is `turn`. Otherwise it is late (turn A's end arriving after
prompt B opened turn B, or after A was already closed): the core captures
no windows, syncs nothing and closes nothing, and only appends a
`turn.end`'s non-empty reply as an `agent` message. Without `turn` it
matches whatever turn the session has open, as Claude Code's `Stop` does
today; an integration whose agent can deliver a
turn's end after the next prompt must send `turn`. Callbacks of A's
background subagents keep crediting A's turn through their subagent
records, whatever turn is open.

**Matching tool calls.** Tool calls are told apart only by `call`, which
must be unique in the session; windows are keyed by it. Pairtree never
pairs a `tool.end` with a `tool.start` by tool name or order, so an
integration sends tool events only for an agent that gives call IDs (see
[Building order](#building-order)). A `tool.start` that lacks one anyway
opens a window no `tool.end` can close, abandoned at the turn's end (what
Claude Code's hooks do today when `tool_use_id` is missing). A second
`tool.end` for a call syncs again like the first. A `tool.end` sends the same
`paths` and `scoped` as its `tool.start` (an integration whose agent
doesn't repeat the tool's input at its end keeps them from the start, by
`call`).

**The person's tools.** A `human` tool (a shell command the person ran
through the agent, pi's `!`) opens a window that records its actor and no
model, so `watch` waits for it like any other. But a human window never
makes a sync the agent's: a sync while only human windows are open (its
own `tool.end`, a capture of abandoned windows, a prompt, a reply)
attributes changes as it would with no window open, and one while an
agent's window is open too attributes them to that agent, as any sync
while a window is open does. Its `tool.end` carries `actor: human` too, so
it is the person's even when its window is gone.

**Launching subagents.** A `tool.start` with `launches_subagents` (Claude
Code's `Agent` and `Task` tools) marks its window as one that can launch
subagents. While such a window of the session is open, a turn's end or a
prompt doesn't forget the session's stopped foreground subagents, since
the tool's result may yet say one runs in the background (see
[Subagents](#subagents)); the core doesn't know tools by name.

### Results

The result is one JSON object, empty when there is nothing to say:

| Field | Meaning |
|---|---|
| `deny` | `tool.start` only: deny the tool, with this reason. |
| `context` | Text for the agent's context (the transcript after a revert, that the session is revoked, or a `tool.start`'s [edit note](#edit-notes)). |
| `warning` | Text for the person. |

Each native adapter writes them in its agent's channel: Claude Code's and
Codex's `hookSpecificOutput.permissionDecision: "deny"`,
`additionalContext` and `systemMessage`; Antigravity's `{"decision":
"deny", "reason": …}` (and `{"decision": "allow"}` otherwise, since
`PreToolUse` requires a decision; it leaves Antigravity's own permission
checks in force) and a `systemMessage` step in `injectSteps` on the hooks
that take steps, its text the context and its `metadata.user_markdown`
the warning (shown to the person, not the model), other hooks' warnings
going to stderr; pi's `{block: true, reason}`, a message returned from
`before_agent_start`, and a UI notification. An adapter writes only output
its agent accepts: Codex, for instance, needs JSON from a successful `Stop`,
`SubagentStop` or `Interrupt`, so it gets `{}`.

**When a tool is denied.** The core denies a `tool.start` when the
session is revoked, when its thread is being reverted, or when the
checkout around the event's `cwd` belongs to a thread being reverted or
to a worktree an unfinished revert holds (`reserved_by`), whatever thread
the session is bound to, and even if it is unbound or Pairtree has no
record of it. In strict mode (`"shared_checkout": "deny"`, see
[Session leases](#session-leases)) it also denies an agent's tool in a
session refused for sharing a thread, from the refused process, going
by the settings of the checkout it was refused in, not the tool's
`cwd`. Adapters send the tool's own working folder as `cwd` when
the agent gives one. It also denies a tool whose `paths` (or, unscoped, its
session's joined checkouts) name a checkout held by a revert, and, in
strict mode, an agent's tool that would write as a guest where another
session writes, or the owner's while another session's guest window is
open (see [Guest checkouts](#guest-checkouts)).

**A hook never blocks the agent by failing.** Only a deliberate `deny`
blocks a tool. Every other
failure (no `pair-tree` binary, a timeout, a lock that stayed busy, bad
JSON, a failed sync) warns and leaves the agent's own permissions in
force: native adapters always exit 0, and an integration whose agent
treats a failing hook as a denial (a thrown pi `tool_call` handler blocks
the tool) catches every failure itself. Lock waits stay inside the
agent's hook deadline: the adapter sets them per event (a second for
Claude Code's `SessionEnd`, two seconds for Codex's `SessionEnd` and
`Interrupt`, a minute otherwise).

### Edit notes

Before an agent changes lines it didn't write, it should know whose
they are and be able to read why they are as they are. Asking agents to
run `pair-tree blame` first depends on their remembering to. So the
hook says it, at the moment it matters:

```
pair-tree: a note, not an instruction. In internal/x.go, lines this edit changes were last written outside this conversation:
  lines 12-30, 44: codex (gpt-x), thread_ab12#14 (2026-12-10)
  line 51: Ann, thread_cd34#3 (2026-12-01)
What asked for them: pair-tree blame /repo/internal/x.go -L 12,51 --why
```

* **When.** On a `tool.start` of an agent's tool (not the person's)
  that is `scoped` to its `paths`, for each of the first three of those
  files that exists, is in a checkout, and that the session hasn't had
  looked at before: a file is looked at **once in a session**, at the
  first such tool, whether a note comes of it or not. A file is known
  by its path with symbolic links resolved, however the tool spells
  it. Each file looked at gets a mark: an empty-named file in
  `sessions/AGENT/SESSION.edit-noted/`, beside the session's record,
  named by a hash of the path and created exclusively just before the
  blame, so of tools that start together one looks at a file. Marks
  take no lock and aren't synced to disk (one lost in a crash costs one
  more note); a session has about 2000 at most, and gets no more notes
  past that (the count is read before a mark is made, so tools that
  start together can pass it by a few).
* **What.** The file is blamed as it is on disk, without looking up
  commits. The note lists lines whose last edit was a recorded write
  (origin `sync`) of **another thread than the session's, or of no
  thread**: lines the conversation wrote itself, lines from before
  Pairtree recorded the file, and lines not recorded yet say nothing.
  With none left there is no note. Lines are grouped by author and turn
  (`THREAD#EVENT`, the turn's prompt), the groups with the most lines
  first, four at most, each with its latest date; the last line is the
  command that shows the prompts behind them (`blame --why`).
* **Which lines.** `lines` on the event names the lines the tool
  changes, as the file is now; the note is about those. A path with no
  `lines` may be changed anywhere (a `Write`), and the note is about
  the whole file, saying "may change". The native adapters find them
  themselves, and only for a file that is being looked at (nothing is
  read for a tool that gets no note):
  * Claude Code, for `Edit` and `MultiEdit`: where each `old_string`
    is in the file (every occurrence with `replace_all`), a
    `MultiEdit`'s edits applied in turn as the tool applies them, each
    found where the ones before it left the text. One whose match
    isn't wholly the file's own text (an earlier edit wrote, joined or
    took part of it) leaves the whole file.
  * Codex, for `apply_patch`: the lines each hunk of the file's update
    **removes**, the hunk placed as Codex places it: after the lines
    its `@@` headers name, from where the hunk before ended, at the
    end of the file for one marked `*** End of File`, matching lines
    (without their ends, `\n` or `\r\n`) exactly, then without spaces
    at their ends, then at both ends. A hunk that only adds lines
    changes none.
  
  Whenever the lines can't be told (a string or hunk that isn't found,
  more than 256 places, a patch that can't be read, a file of over
  4 MiB), the adapter names none, and the note is about the whole
  file: it never claims lines it isn't sure of.
* **Who gets one.** Only an agent whose hook can give the model
  context on a tool start without denying the tool: Claude Code and
  Codex (`PreToolUse`'s `additionalContext`). Antigravity's
  `PreToolUse` takes a decision only, so its adapter never asks. An
  integration that speaks the contract asks per event with
  `edit_notes: true`; pi's doesn't, having no such channel. Nothing is
  looked at, or marked, where no note could be delivered.
* **Time.** Everything a note adds to a tool's start happens after
  the tool's window is open and the hook's locks are released, beside
  the hook, under one limit of two seconds for the `tool.start`:
  finding the files, marking them, finding the lines and blaming them.
  When the limit passes the work is left behind, unfinished, and the
  tool starts with the notes finished by then, the others' files
  getting none (a file marked by then stays marked: the next edit
  wouldn't be faster). Notes add no write and no wait to the
  hook's own path. The hook doesn't wait for work it left behind; it
  only leaves automatic push and pull to the tool's end if that work
  still reads the store. Nothing about a note can deny the tool or fail
  the hook.
* **What it is to the agent.** Information from Pairtree's records, and
  it says so: it names who, where and when, and a command. It quotes no
  one's words: no prompt, no title. Authors' names are shown on one
  line, without control characters, cut to 60 characters; a file whose
  path (resolved, absolute or within its checkout) has control
  characters or isn't valid UTF-8 gets no note, and isn't marked.
* **Turning it off.** `"edit_notes": "off"` (or `false`) in the
  `.pairtree/settings.json` of the checkout the file is in (default
  `"on"`). Any other value, of whatever JSON type, warns and counts as
  on, and never affects the file's other settings: it is read apart
  from them.

### Processes

A lease names the agent's process (see [Session leases](#session-leases)).
The hook finds it, in order:

1. the event's `pid` (an extension running in the agent's process passes
   its own, pi's `process.pid`),
2. `$PAIRTREE_AGENT_PID`,
3. the adapter's matcher: the nearest ancestor process that is the agent,
   seen through shell and package wrappers (`claude` as today; `codex`,
   the native binary, which also runs Codex's app server; `agy`), or
4. none: the lease falls back to the 12-hour limit, with the warnings it
   has today.

Pairtree reads the process's start time itself (`proc.Lookup`); a `pid`
that doesn't exist counts as none. A new session ID from the same process
takes the lease over only when the adapter recognizes it as a replacement
of the session of the same agent the process ran before (another agent's
session is never taken over): for Claude Code, any new session ID,
as today (including its `clear` and `compact` takeover when no process
can be found); for Codex, any new session ID, but only when the process
was found and the session before is idle (its TUI sends `startup` for `/new` and ends the session before
only later, and its app server runs every client's sessions, see [Codex
integration](#codex-integration)); for Antigravity likewise (its
`SessionStart` names no source, and a subagent is a conversation of its
own in the same process, started while its parent is busy: see
[Antigravity integration](#antigravity-integration)); for the others,
`clear`, `compact` and `new`, and only when the process was found, so
two sessions without one can't take each other's lease.

### Models

An agent's edits and messages can name the model that made them:
`author.model` on edits, `model` on events, both omitted when unknown, so
existing PairDBs read unchanged. The session record keeps the last model
reported by an event of the session's own (not a subagent's, not a human
tool's); a subagent's record keeps the last its own events reported. An
agent window records, when it opens, the event's model, else its
subagent's, else the session's, so switching models later doesn't
relabel its edits. A sync as the agent names a model only if every agent
window open during it (those it closes and those still running, whose
tools' writes it may also see), and a `tool.end` whose window is gone
(with the model its window would have recorded), name the same one; if
any is unknown or they differ, it names none. So a lone `tool.end` with
no window open at all names its own model (the event's, else its
subagent's, else the session's): its tool is the only one the sync can
be credited to. A sync while no agent window is open is the person's,
and names none. A reply names `turn.end`'s model, else the session's; a
background subagent's report names the subagent's. `blame` and `thread
show` show it after the agent's name, and `thread search model:TEXT`
finds the threads whose agent messages name a model containing TEXT
(search lists threads, not authors). The `claude-code` adapter
reports no model until a later change adds it, so its records don't change.

### Agents without hooks

`pair-tree watch --agent NAME` records an agent that has no hooks: every
change it sees is that agent's. A wrapper, `pair-tree run AGENT -- CMD…`,
is deferred until there is demand: it would sync before the command, watch
while it runs and sync when it exits, and could claim only "changed while
the command ran", the person's own saves included, with no prompts,
replies, turns or tool windows, and no way to deny a revoked session's
tools.

### In-session rewinds and forks

Pairtree never rewinds files because the agent's conversation moved.
In a recorded pi session (one Pairtree has bound, with a live lease):

* `/tree` (going back to an earlier entry) goes ahead only once the person
  confirms that it rewinds the conversation, not the files; the entry it
  lands on is recorded as a `notification`. Without a UI to confirm in,
  it is cancelled. To rewind files too, revert
  the thread (`thread revert T --to EVENT`) and start a new session.
* `/fork` and `/clone` are cancelled, with a message to use `pair-tree
  thread fork T --at EVENT`, mount the fork's worktree and start a new
  session there. A native fork would hand a new session, carrying history
  from before a revert, the lease of the reverted thread.

Claude Code's `/rewind` runs no hook and keeps its behaviour.

### Building order

| Agent | Hooks | Plan |
|---|---|---|
| Claude Code | Full; native adapter today | Phase 1 moves it onto the core, unchanged. |
| Codex CLI (0.174.0) | `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `PreToolUse` and `PostToolUse` with `tool_use_id`, `SubagentStart`, `SubagentStop`, `Stop`, `Interrupt`; `model` and `turn_id` in payloads | Phase 2, done: native adapter and a Codex plugin in `integrations/codex/` (see [Codex integration](#codex-integration)). |
| pi (1.8.0) | In-process TypeScript extension events: `session_start`, `before_agent_start`, `message_end`, `tool_call` / `tool_execution_end` with `toolCallId`, `agent_end`, `agent_settled` (`aborted`), `session_shutdown`, `model_select`, `user_bash`, `session_before_tree` / `session_tree`, `session_before_fork` | Phase 3, done: an extension in `integrations/pi/` sending contract events to `hook event` (see [pi integration](#pi-integration)). |
| Antigravity CLI (1.5.21) | `SessionStart`, `PreToolUse` / `PostToolUse` with `toolCall.id`, `PreInvocation`, `PostInvocation`, `Stop`; no session end or subagent events | Phase 4, done: native adapter and a plugin in `integrations/antigravity/` (see [Antigravity integration](#antigravity-integration)); subagents aren't recorded as such. |
| Copilot CLI | Hooks without a tool call ID; a failing `preToolUse` command denies the tool | Deferred until it has call IDs; `watch --agent` meanwhile. |

Mappings, to be checked against payloads recorded from the installed
versions before each adapter ships:

* **Codex**: settled from recorded payloads; see [Codex
  integration](#codex-integration).
* **pi**: settled against pi 1.8.0 (its extension API's types, and live
  runs); see [pi integration](#pi-integration).
* **Antigravity**: settled from payloads recorded from 1.5.21 (print
  mode and the TUI); see [Antigravity integration](#antigravity-integration).
  Prompts are found through the transcript; subagents can't be told
  apart from other conversations, so they aren't recorded as such.

### Testing integrations

* Native payloads are recorded from real sessions: with
  `PAIRTREE_HOOK_RECORD=FILE`, `pair-tree hook AGENT` appends each payload
  it reads to `FILE`. Redacted, with the folder replaced by `@CWD@`, they
  go in `internal/hooks/testdata/<agent>/<case>.jsonl`, named for the
  agent's version. Claude Code's existing fixtures stay where they are.
  An adapter that reads the agent's transcript (Antigravity) keeps the
  redacted transcripts beside its fixtures, and a line `{"@transcript":
  ID, "lines": N}` says how much of conversation ID's transcript existed
  when its next hook ran.
* Contract events for `hook event` are kept the same way in
  `internal/hooks/testdata/event/`; a line `{"@write": PATH, "content":
  TEXT}` writes a file of the project between events.
* A replay test feeds a fixture through the adapter against a temporary
  repository and PairDB, changing files between events, and checks the
  native output, the thread's events, the edits' authors and models, the
  windows and the leases. Golden tests check each adapter's translation
  into contract events (`testdata/golden/<agent>/`; `go test -update`
  rewrites them).
* Cases: parallel and nested tool calls, a failed write versus a skipped
  call, an interrupt with late callbacks, a dead agent process and a
  reused PID, a revoked session, context after a revert, and a hook that
  can't run (no binary, a timeout).
* Each integration's README lists a short live check per supported
  version: a session records a prompt, a tool's edit and the reply, and a
  revoked session's tool is denied. The pi extension is also tested with
  a mocked extension API and a `pair-tree` stub that fails and hangs, and
  its live check is a script (`integrations/pi/test/live.sh`) that runs
  the pinned pi offline, with a scripted model provider, in `nix flake
  check`; the events it sent through RPC mode are a contract fixture
  (`testdata/event/pi-1.8.0-rpc.jsonl`).

## Claude Code integration

`integrations/claude-code/` is a Claude Code plugin whose hooks call
`pair-tree hook claude-code`, the `claude-code` adapter of the [agent
integration contract](#agent-integrations). Each hook below is one
contract event: `SessionStart` → `session.start` (`transcript` =
`transcript_path`; no `continues`: resume and `/compact` keep the
session ID, and the payload names no other session; `--fork-session`
branches a conversation under a new ID, a new conversation); `UserPromptSubmit` → `prompt`, or, for a task
notification the adapter recognizes by its text, `notification` with
`opens_turn`, `stopped` and the parsed `task`, `status` and `summary`,
and for a subagent hand-back, also recognized by its text,
`notification` with `opens_turn`, `stopped`, `handback` and `task`; `PreToolUse`
→ `tool.start` (`launches_subagents` for the `Agent` and `Task` tools;
`scoped` with `paths` = `tool_input.file_path` or `notebook_path` for
`Write`, `Edit`, `MultiEdit` and `NotebookEdit`, and with none for
`Read`, `Glob`, `Grep`, `LS`, `WebFetch`, `WebSearch` and `TodoWrite`;
`lines` for `Edit` and `MultiEdit`, and an [edit note](#edit-notes)
asked for on every tool);
`PostToolUse` → `tool.end` `completed`, with `launched` when an `Agent`
tool's `tool_response` names the subagent it ran (`background` when its
status is `async_launched`), or `launched` with `background` and
`resumed` when a `SendMessage` tool's `tool_response` names the
subagent it resumed (`resumedAgentId`), whoever called it;
`PostToolUseFailure` → `tool.end` `failed`;
`PermissionDenied` → `tool.end` `skipped`; `SubagentStart` /
`SubagentStop` → `subagent.start` / `subagent.end`; `Stop` →
`turn.end`, sent without `turn`, with `running_subagents` = the ids of
the tasks `background_tasks` lists (as Claude Code 2.1.337 sends it, a
list of `{id, type, status, …}`: every task's but those of a type
other than `subagent`, whatever its status) when that field is there
and has that shape, else without it; `SessionEnd` → `session.end`. The table
describes what the core does with each. Each hook takes the locks of
every checkout of its thread's worktrees, in the global order, for its
whole run, so hooks, `sync`, `watch` and revert never interleave.

| Hook | Effect |
|---|---|
| `SessionStart` | In a checkout, bind the session to the checkout's owner thread, creating one if the worktree is detached; a new conversation is pending a thread of its own unless that thread is waiting for one (see [New conversations](#new-conversations)), and a session bound before whose thread lost the checkout is returning, if the checkout's worktree left it only by handovers, else displaced (both unbound). A revoked session is never rebound. If another session holds a live lease on the thread, warn and leave this one unbound, naming `pair-tree workspace add` for a folder of its own (and, with `"shared_checkout": "deny"`, deny its tools). See [Session leases](#session-leases) for resume, `/clear` and `/compact`. In a plain project folder, do nothing unless `.pairtree/settings.json` sets `"adopt": true`. After a revert, add the transcript as context; so for the first session bound to a fork (see [Forking a thread](#forking-a-thread)); never for a pending session. In or below the folder of an unfinished `workspace add --fork`, wait for it first. |
| `UserPromptSubmit` | A pending session's first prompt hands the checkout's worktree over to its new thread first, and is recorded there; a returning session's hands it back to the session's thread first, and is recorded there (see [New conversations](#new-conversations)). Close an abandoned tool window (changes become `unknown`), forget subagents whose session's lease ended, sync every checkout of the thread's worktrees as the person (as the agent while a running subagent's window is open), append the prompt as a `user` message with heads taken after that sync, then open a turn, recording the hook's `prompt_id`. A turn still open from this session was interrupted; it is closed first. A thread without a title takes the prompt's first line. A task notification or a subagent hand-back (see below) is recorded as a `system` message instead, still opens the turn, and marks the subagent it names stopped. A session's first prompt since its first binding labels it. Subagents silent past the idle limit are treated as stopped, and long-stopped ones forgotten (see [Subagents](#subagents)). |
| `PreToolUse` (matcher `*`) | A revoked session, a thread being reverted (the session's, or the thread of the checkout the hook's `cwd` is in), or, in strict mode, a session refused for sharing a thread (or run by a process its live lease doesn't name): deny the tool. Otherwise, unless the session is pending a handover (it records nothing), open a window for this `tool_use_id`, syncing as the person first if no other window is open. |
| `PostToolUse`, `PostToolUseFailure` (matcher `*`) | Sync as the agent and close this `tool_use_id`'s window (nothing for a session pending a handover). A failed tool can still have written files. A running subagent's tool (the hook's `agent_id`) credits its edits to its current run's turn (the one that launched or resumed it). The `Agent` tool's `PostToolUse` whose `tool_response` has `status: "async_launched"` marks the subagent it names (`agentId`) as running in the background, recording it if `SubagentStart` didn't. |
| `SubagentStart` | Record the subagent (`agent_id`, `agent_type`) as running, credited to the turn of the hook's `prompt_id` (see [Subagents](#subagents)). |
| `SubagentStop` | Mark the subagent stopped; for a background one, append its report (`last_assistant_message`, else the last assistant text in `agent_transcript_path`) as an `agent` message naming the subagent and its current run's turn, without syncing (its tools synced). |
| `PermissionDenied` (matcher `*`) | Close this `tool_use_id`'s window without a sync: the tool didn't run. |
| `Stop` | Close any window still open as abandoned (changes become `unknown`), but a running subagent's; mark stopped the running background subagents the main agent launched that `background_tasks` (when sent) doesn't list; then sync as the person (as the agent while a subagent's window is open), append the reply as an `agent` message with heads taken after that sync, and close the turn. The reply is the hook input's `last_assistant_message`, or the last assistant text in `transcript_path` after the last prompt if that field is missing or empty. Without a reply, it only syncs. |
| `SessionEnd` | Finish a committed handover or return of the session's first, then, in the thread the session is bound to after it, release the lease, close the session's open turn and forget its running subagents. The session record stays, so a revert can still revoke it. |

When a background task (a subagent, a shell command, a monitor)
finishes or reports, Claude Code submits a prompt of its own: a
`<task-notification>` block holding the task's ID (`task-id`), the tool
call that started it, its status, a summary and, for a subagent, its
result. The hook input doesn't mark such a prompt (Claude Code 2.1.337
sends the same fields as for the person's), so the hook recognizes it by
its text, conservatively: the whole prompt, but for surrounding white
space, is one block whose leading `<tag>value</tag>` lines name a
`task-id`. It is recorded as a `system` message by `claude-code`, not as
the person's, after the same sync as the person (no turn was open while
the task ran). When the task is a background subagent whose report
`SubagentStop` has already recorded, the message is a short note naming
the task, its status, its summary and the report's event; otherwise it
is the notification's text. It doesn't title the thread. It still opens
a turn, so the edits the agent makes in response, and its reply, are
credited to it. Claude Code sends one each time a subagent stops (also
when it stops waiting for background work of its own), so it marks the
subagent it names stopped.

When a background subagent ends by handing its report back (Claude
Code 2.1.341's `SubagentHandback` tool), Claude Code submits that report
to the session as a prompt of its own too: an `<agent-message
from="AGENT_ID">` block whose report, indented, follows Claude Code's
frame line (`[Subagent hand-back] …`). In 2.1.341 no `SubagentStop`
reached the hooks for such a subagent (nor `SubagentStart`: the
`Agent` tool's result records it), and its `SubagentHandback` tool ran
no `PostToolUse`. Recorded runs of 2.1.351 send both, run both of the
tool's hooks, and send no task notification after the hand-back; the
prompt carries no `agent_id`, and the `SubagentStop`, before or after
it, carries no report of its own (no `last_assistant_message`; the
subagents' transcripts in those runs held no assistant text, only
tool calls ending with `SubagentHandback`, so the transcript fallback
found none either), so the hand-back was the report's only record. The hook recognizes a hand-back by its text,
conservatively: the whole prompt, but for surrounding white space, is
one block, its first line the opening tag with a valid ID, its last the
closing tag, and every line at column zero between them Claude Code's
own (notes, then the frame line, after which only indented report lines
follow). It is recorded as a task notification is: a `system` message
by `claude-code`, the full text (a short note naming the subagent and
the report's event when `SubagentStop` already recorded its report),
after the same sync as the person, opening a turn, titling nothing and
labelling no session; and it marks the subagent stopped. A task
notification may follow it (2.1.341's did).

A hook never blocks the session, with one exception: `PreToolUse` denies
tools to a revoked session, while the thread is being reverted, or in
strict mode (see [Session leases](#session-leases))
(`hookSpecificOutput.permissionDecision: "deny"`, with a reason that tells
the agent to have the user start a new session, or, in strict mode, to
use `pair-tree workspace add`, and the same text as a `systemMessage` for
the user). If a sync fails, the hook still records the
message, adds a `system` event describing the failure, warns on stderr and
exits 0. The message's heads are then the last good ones. A tool hook's
failed sync adds a `system` event too, unless the thread's last event is
the same one, so a failure that repeats at every tool call is recorded
once. A hook that can't get its locks within a minute (a second for
`SessionEnd`, which Claude Code gives 1.5 seconds) records nothing and
warns. Hooks of a session Pairtree has no record of, or that is unbound,
do nothing after reading that record (`PreToolUse` also looks up the
thread of the checkout around `cwd`), so sessions outside checkouts cost little more than
starting `pair-tree`. A bound session's hooks look up the agent's process,
to check that they come from the lease's.

SessionStart in a plain project folder with `"adopt": true` finds the Git
top level above the session's folder, adopts it as `pair-tree adopt TOP`
does, then binds as in a checkout, all under the folder's lock (see
[Adopting a folder](#adopting-a-folder)). If another session adopted the
folder first, it binds to that checkout instead, and records no worktree. A revoked session's SessionStart adds
context telling the agent it is revoked. A new session that binds to a
thread that has been reverted (its epoch is above 0) gets the thread's
visible messages as context (`hookSpecificOutput.additionalContext`), the
latest 200 KiB of them.

Writes outside the checkout, and writes by background processes after a tool
returns, are captured by the next sync in whatever context it runs. A
cancelled tool runs no hook; its window is abandoned as described in
[Attribution](#attribution).

## Codex integration

`integrations/codex/` is a Codex plugin (a local marketplace,
`.codex-plugin/plugin.json` and `hooks/hooks.json`) whose hooks call
`pair-tree hook codex`, the `codex` adapter of the [agent integration
contract](#agent-integrations). Codex runs a plugin's hooks only once the
person has trusted them (`/hooks`; Codex keeps the trust by hash in
`config.toml`). What follows was settled from payloads recorded from
Codex CLI 0.174.0 (`codex exec`, and the TUI running sessions itself
and through its app server), kept as fixtures in
`internal/hooks/testdata/codex/`.

Every payload carries `session_id` (a UUID; a subagent's hooks carry
its parent's), `cwd`, `hook_event_name` and, but for `SessionEnd`,
`model`, which every event passes on as `model`; turn-scoped hooks carry
`turn_id`, passed on as `turn`. The mapping:

* `SessionStart` → `session.start` (`source`; `transcript` =
  `transcript_path`, kept in the session record only: Codex's rollout
  format isn't a stable interface, so no reply is read from it). No
  `continues`: resume and compaction keep the session ID, and the
  payload names no other session (`codex fork` makes a new ID that
  branches a conversation, whose rollout records `forked_from_id`; a
  fork is a new conversation).
* `UserPromptSubmit` → `prompt` (`text` = `prompt`).
* `PreToolUse` → `tool.start` (`call` = `tool_use_id`, `tool` =
  `tool_name`: `Bash`, `apply_patch`, MCP and other function tools;
  `launches_subagents` for the spawn tool, which hooks name
  `collaborationspawn_agent`; `scoped` for `apply_patch`, with `paths`
  the files its patch adds, updates, deletes or moves to, read from the
  `*** Add File:`, `*** Update File:`, `*** Delete File:` and `*** Move
  to:` lines of `tool_input.command`; `lines` from its hunks, and an
  [edit note](#edit-notes) asked for on every tool).
* `PostToolUse` → `tool.end` `completed`. Codex runs it after a shell
  command that exits non-zero too, and has no failure hook: a tool that
  fails before it runs (an `apply_patch` that doesn't apply) runs no
  `PostToolUse`, nor does a tool denied at an approval prompt, so their
  windows are abandoned at the turn's end, like Claude Code's cancelled
  tools.
* `SubagentStart` → `subagent.start` with `background` (`subagent` =
  `agent_id`, `type` = `agent_type`); `SubagentStop` → `subagent.end`
  (`report` = `last_assistant_message`). A subagent runs beside the
  spawn tool, which returns at once (the parent waits with
  `wait_agent`), so it is a background subagent: its report is recorded
  as an `agent` message, and its windows outlive its turn's end. Its
  hooks carry the parent's `session_id`, its own `agent_id`, and a
  `turn_id` of its own, not the parent's, and no launching call. The
  recordings show `SubagentStart` right after the spawn tool's
  `PostToolUse`, but the parent's turn can end, and another prompt open,
  before it arrives, and nothing in it names the spawn call. So the
  adapter sets `SubagentOwnTurns`: each `tool.start` of a tool that
  launches subagents queues a launch in `turn.json` (`launches`: the
  session, lease, the prompt event of its turn, the time), and a
  `subagent.start` that matches no turn otherwise takes one. If the
  session's pending launches (those within the tool window limit) all
  name one turn, the subagent is credited to it; if they name several,
  which launch it came from can't be told, so it is credited to no turn
  (`no_turn`: its edits name event 0, its report no `turn`), and the
  launches left can't be told either (their event becomes -1); without
  any, it is credited to the session's open turn. A launch from a tool
  in no turn (one a no-turn subagent runs) is queued with event -1, so
  the subagent it starts is credited to no turn as well, not dropped. Its tools are then
  credited through the subagent's record. Subagents run no
  `SessionStart`, `Interrupt` or `SessionEnd` of their own.
* `Stop` → `turn.end` with `turn` (`reply` = `last_assistant_message`).
* `Interrupt` → `turn.aborted` with `turn` and `running`. Codex
  interrupts the turn but not its tools: a running shell command (a
  background terminal of unified exec) runs on, writes after the
  interrupt, possibly after the next prompt, and runs no `PostToolUse`.
  So the turn closes, and the command's window is `interrupted`: it
  outlives the turn, a change found while it is open is `unknown` and
  credited to no turn (it may be the command's, the person's or the
  next turn's), and it is captured, as `unknown` and in no turn
  (`Closing.no_turn`, so a resumed capture does the same), at its limit
  or when the session's lease ends. While it is open the session counts
  as busy, so no other session from the same server takes its lease
  (a session that ends leaves it to the next capture, which can then
  miss a later write).
* `SessionEnd` → `session.end` (`reason`, always `other`).
* `PermissionRequest`, `PreCompact`, `PostCompact`, `PreModelRequest`
  and `PostModelRequest` map to nothing; the plugin doesn't register
  them.

**Output.** A denial is `hookSpecificOutput.permissionDecision: "deny"`
on `PreToolUse`; context is `additionalContext` on the hooks that take
it (`SessionStart` is the only one the core gives context to); a warning
is `systemMessage`. `Stop`, `SubagentStop` and `Interrupt` always get
JSON (`{}` at least), even when PairDB can't be opened; `SessionEnd`,
whose output Codex ignores, gets none. The plugin gives `SessionEnd` and
`Interrupt` three seconds (Codex's maximum; its default is one), and the
adapter waits two for their locks.

**Sandbox.** Codex runs hooks outside its sandbox (its trust prompt says
"Hooks can run outside the sandbox after you trust them"): with
`sandbox_mode = "workspace-write"`, a hook wrote a folder under `$HOME`
outside the workspace while the agent's own shell command writing the
same folder failed on a read-only file system. So hooks write
`$PAIRTREE_HOME` wherever it is; nothing has to be added to the
sandbox's writable roots.

**Processes and leases.** Hooks are children of the Codex process that
runs the session (Codex execs them directly; the Nix package's shell
wrapper execs the native binary, the npm package's Node wrapper starts
it): `codex exec`, the TUI when it runs the session itself, or else
Codex's app server, `codex app-server`. By default the TUI starts a
shared app-server daemon (`$CODEX_HOME/packages/app-server-daemon/…`,
which Codex updates by itself, so it may be a newer version than the
TUI) and leaves it running after it exits; editors and the desktop app
run app servers too. The matcher (`proc.IsCodex`) takes the nearest
ancestor whose executable is `codex`, so the lease names whichever runs
the session. Consequences:

* A new session in the same process: the TUI's `/new` sends `startup`,
  `/clear` sends `clear`, `/resume` `resume`, and each new session's
  `SessionStart` comes before the previous one's `SessionEnd` (which
  arrives later, out of order, when Codex unloads it). An app server
  runs every client's sessions and its hooks don't say which client a
  session belongs to. So a new session from the found process takes
  over the lease of the one it ran before whatever its source, if that
  one is idle: no turn open, no subagent running, and no tool window
  open but abandoned ones; a window left running after its turn was
  interrupted counts as open, since its tool may still write, until it
  is abandoned (`Adapter.ReplacesAny`). A session still working
  (another client's, mid-turn) keeps the lease, and the new one is told
  it isn't recorded, as for any second session. A late `SessionEnd` of
  a session whose lease is gone changes nothing. Two Codex windows on
  one checkout through one daemon: the newest records, unless the other
  is busy when it starts. `/new` and `/clear` start new conversations,
  each a thread of its own from its first prompt; `/resume` continues
  its session's thread (see [New conversations](#new-conversations)).
* Under the daemon, quitting the TUI runs no `SessionEnd`: Codex ends a
  session when it is archived or deleted, when Codex closes normally, or
  after the conversation has been idle and open in no client for 30
  minutes; the daemon's restart (after an update) ends its sessions and
  resumes them (`resume`), which binds them again, each to its own
  thread: a session whose thread lost the checkout to a newer
  conversation meanwhile is at most returning, taking no lease, so a
  restart never moves a worktree: only a prompt the person sends to
  that session does. Until then the
  session's lease stays live, since the daemon does; `session release`
  frees it.
* Hooks get the daemon's environment, not the TUI's, so
  `PAIRTREE_HOME`, `PAIRTREE_BIN` and `PAIRTREE_AGENT_PID` must be set
  where the daemon starts.

**Models.** Every hook but `SessionEnd` names the model (`gpt-6.2-sol`
in the recordings), a subagent's hooks the subagent's. Edits, replies
and reports carry it as `author.model`; `blame` shows `codex
(gpt-6.2-sol)`.

## pi integration

`integrations/pi/` is a pi extension (a pi package: `package.json` names
`index.ts`) that sends contract events to `pair-tree hook event` from
inside pi's process. It is plain TypeScript with no dependencies of its
own, built against the pi release the flake pins (`nixpkgs-pi`,
`piVersion`: 1.8.0), and type-checked against that release's own type
definitions. What follows was settled from pi 1.8.0's extension API and
live runs (print, RPC and interactive modes).

pi runs extension handlers in its own process and awaits them; an
exception thrown from a `tool_call` handler blocks the tool. So every
handler catches every failure, and the extension blocks a tool only on a
result's `deny`. It runs `pair-tree hook event` through Node's
`child_process` (in a process group of its own, so a Ctrl-C meant for pi
doesn't reach it), one event at a time in the order pi sends them, with
`pid: process.pid`. An event that takes longer than 90 seconds (the core
waits up to a minute for locks) is abandoned and its process group
killed; when pi quits, `session.end` waits 5 seconds, then leaves
`pair-tree` running to finish after pi exits. A missing binary, a crash or output that isn't a
result warns once (a pi notification, or stderr without a UI), and pi
goes on. The binary is `$PAIRTREE_BIN`, else the Nix package's own (the
package sets it in its copy, `share/pair-tree/pi`), else `pair-tree` on
`PATH`, else in `$GOBIN`, `$GOPATH/bin` or `~/go/bin`.

The mapping (`session` = pi's session ID, which is already a valid file
name unless set with `--session-id` to something longer, else
`pi-` and a hash of it; `cwd` = pi's working folder; `model` =
`provider/id`, from `ctx.model` at `session_start` and from each
`model_select`, since restoring a session doesn't fire one; a tool
call's events name instead the model of the assistant message that made
it (its `provider` and `model`, the model a virtual model dispatched to,
which `ctx.model` doesn't show), and a nested call its parent's):

* `session_start` → `session.start` (`reason` as `source`; `transcript` =
  the session file; no `continues`: `previousSessionFile` names the
  session active before the switch, not one this one continues, and
  compaction and `/reload` keep the session). `startup` and `new` start a new conversation, a
  thread of its own from its first prompt; `resume` and `reload`
  continue the session's thread (see [New
  conversations](#new-conversations)). The result's `context` is kept for the next run:
  `before_agent_start` sends nothing and returns it as a hidden message
  (`customType: "pair-tree"`), once.
* `message_end` of a `user` message → `prompt` (`text`: its text parts,
  and `[N images]`), once per message object, with an ID the extension
  generates as `turn` (pi assigns the message's entry ID only after the
  callback returns). pi emits it for every user message it hands the
  model: the prompt that starts a run, and queued steering and follow-up
  messages, which reach the model inside the same run without another
  `before_agent_start`. A follow-up queued while the agent replied is
  delivered in the same low-level run, with no `agent_end` between, so
  the reply is buffered from each assistant `message_end` with text (and
  from `agent_end`, the last assistant text of the run): a user message
  delivered after a reply first sends `turn.end` for the turn before,
  with that reply; one delivered before any reply (a steering message
  taken at the start of the run) lets the new prompt close the turn
  before without one.
* `tool_call` → `tool.start` (`call` = `toolCallId`, `tool` =
  `toolName`, `parent_call` = `parentToolCallId` for a call another tool
  made, `turn`; `scoped` with `paths` = `input.path` for `write` and
  `edit`, with none for `read`, `grep`, `find` and `ls`), returning
  `{block: true, reason}` on `deny`. pi emits it
  after `tool_execution_start`, and skips it for an unknown tool or
  invalid arguments.
* `tool_execution_end` → `tool.end`: `skipped` when `durationMs` is
  absent (the tool never ran: blocked, unknown, invalid arguments), else
  `failed` or `completed` by `isError`. pi emits it for every finalized
  call, in completion order when sibling calls run in parallel.
* `agent_settled` → `turn.end` with `turn` and the buffered reply (named
  with the model of the message that wrote it), or, with `aborted`,
  `turn.aborted` with `stopped`: pi aborts the run's tools (its bash
  tool kills the command) before `agent_end`, so a tool's
  `tool_execution_end` comes first, and an aborted run skips
  `agent_before_settle`.
* `session_shutdown` → `session.end` (`reason`). pi sends it for quit,
  `/reload`, and before `/new`, `/resume`, `/fork` and `/clone` replace
  the session (aborting a running turn first), and awaits the handler
  before it starts the next one. So for those the extension waits for
  `session.end` to finish (up to the 90 seconds): a new session in the
  same process then binds after the old one released the lease and needs
  no takeover, and a late end can't release the lease of the session
  `/reload` starts again with the same ID. Only on quit is it left
  running after 5 seconds.
* `user_bash` (the person's `!` and `!!`) → a `human` tool. pi has no
  event after the command, so the extension returns `operations` that
  wrap pi's local shell (`createLocalBashOperations`, given pi's
  `shellPath` setting from `pi.getSettings()`, as pi does for its own
  backend): `tool.start`
  (`tool: user_bash`, `actor: human`, a generated `call`) before the
  command runs, `tool.end` after (`completed` on exit 0, else
  `failed`). A `deny` doesn't run the command (exit 1, with the reason
  as its output). pi takes the first `user_bash` result, so another
  extension that runs these commands elsewhere must load first.
* `session_before_tree` → in a recorded session, `ctx.ui.confirm`; a
  refusal cancels. pi asks it after the person has picked the entry and
  answered pi's own summary question. `session_tree` → `notification`
  naming where it went (`newLeafId`, and the prompt or reply text there)
  and that the files were not rewound.
* `session_before_fork` (`/fork`, `/clone`) → cancelled in a recorded
  session, with a notification pointing at `pair-tree thread fork`.
  Whether the session is recorded is `pair-tree session list --json`:
  the session (agent `pi`) has a live lease on a thread, held by this
  process (another pi that opened the same session with `--session` may
  have taken it). If that can't be
  told, the operation goes ahead.

## Antigravity integration

`integrations/antigravity/` is an Antigravity CLI (`agy`) plugin
(`plugin.json`, and `hooks.json` at its top, where Antigravity reads a
native plugin's hooks) whose hooks run `scripts/pair-tree-hook`, which
calls `pair-tree hook antigravity`, the `antigravity` adapter of the
[agent integration contract](#agent-integrations). What follows was
settled from payloads recorded from Antigravity CLI 1.5.21 (print mode,
`agy -p`, and the TUI), kept as fixtures in
`internal/hooks/testdata/antigravity/` with the transcripts they read.

Every payload carries `conversationId` (a UUID: the session), `cwd`,
`hookEventName`, `modelName` (passed on as `model`), `transcriptPath`
(the conversation's `transcript_full.jsonl`, one step a line:
`step_index`, `source`, `type`, `content`) and `lastUserInput`.
`parentConversationId` and `rootConversationId` are empty, a subagent's
included, and there is no `UserPromptSubmit` hook, no prompt ID and no
session end. The plugin registers `SessionStart`, `PreInvocation`,
`PreToolUse`, `PostToolUse` and `Stop`, each with a 90-second timeout
(Antigravity's default is 30; the core waits up to a minute for locks).
The mapping:

* `SessionStart` → `session.start` (`transcript` = `transcriptPath`; no
  `source`: Antigravity gives none; no `continues`: a resumed
  conversation keeps its `conversationId`). It runs when a conversation gets
  its first message, not when the CLI starts; `/clear` starts a new
  conversation, whose `SessionStart` comes with its first prompt. Each
  conversation is a session Pairtree hasn't bound before, so it is a
  new conversation, a thread of its own from that prompt (see [New
  conversations](#new-conversations)), unless its parent's busy turn
  refuses it (a subagent's).
  Resuming a conversation (`agy --conversation ID`) runs none: the
  session's first hook in the new process takes the lease over once the
  old process is gone.
* `PreInvocation` (before every model call) → `prompt` when it is the
  first model call of an execution (`invocationNum` 0) and step
  `initialNumSteps - 1` of the transcript is a `USER_INPUT`: the person's
  message. Its text is `lastUserInput`, and that step's index is its
  `turn`. An execution also starts when a background task (a command,
  a subagent's message) ends, with `lastUserInput` unchanged: there the
  step before is the model's or a system message, so it isn't a prompt
  and two identical prompts are still two. A `Stop` hook that makes the
  agent continue keeps counting `invocationNum`, so it opens no prompt
  either. Other `PreInvocation`s, and a subagent's (`initialNumSteps`
  0), map to nothing.
* `PreToolUse` → `tool.start` (`call` = `toolCall.id`, `tool` =
  `toolCall.name`: `write_file`, `run_command`, `read_file`, …;
  `launches_subagents` for `invoke_subagent`; `PostToolUse` carries
  the same `cwd`, `paths` and `scoped`; `scoped` with `paths` =
  `args.Path` or `args.TargetFile` for `write_file`, `write_to_file`,
  `replace_file_content` and `multi_replace_file_content`, with none for
  `read_file`; `cwd` =
  `args.Cwd` for `run_command` when set).
* `PostToolUse` → `tool.end`: `failed` when `error` is set (a
  `read_file` of a missing file says `file does not exist`), else
  `completed`. A tool the person declines at a permission prompt, and a
  tool running when the person presses Esc, run no `PostToolUse` (nor
  any other hook): see Interrupts below. For `invoke_subagent`, which
  returns as soon as the subagent starts, the `tool.end` also says
  `running`, so its window stays open in the background while the
  subagent works.
* `Stop` → `turn.end`, the reply read from the transcript: the last
  `PLANNER_RESPONSE` with text since the last step the model didn't
  write. `Stop` runs at the end of every execution, including ones a
  background task's end started. With `fullyIdle: false` (a command the
  agent ran in the background, or a subagent, still running; the agent
  resumes when it ends) it says `running`, so those windows outlive the
  turn; the next `Stop` with `fullyIdle: true` closes them as the agent's.
  A `terminationReason` of `USER_CANCELED` maps to `turn.aborted` with
  `stopped` (Esc stops the turn's tools), though 1.5.21 was seen to run
  no hook at all on Esc.
* `PostInvocation` maps to nothing; the plugin doesn't register it.

**Output.** `PreToolUse` always gets a decision: `{"decision": "deny",
"reason": …}`, else `{"decision": "allow"}`, which leaves Antigravity's
own permission checks in force (a recorded headless run auto-denied a
command the hook had allowed). `SessionStart` and `PreInvocation` get
context and warnings as one injected system message (`injectSteps`), its
text the context and `metadata.user_markdown` the warning, which the
person sees and the model doesn't. The other hooks get `{}`, and their
warnings go to stderr. The script answers the same way when the
`pair-tree` binary is missing.

**Processes and leases.** Antigravity runs hooks with `sh -c` in the
plugin's folder, as children of its native `agy` process (the Nix
package's `agy` is a shell wrapper that execs it), in print mode and the
TUI alike: the matcher (`proc.IsAntigravity`) takes the nearest ancestor
named `agy`. No hook marks the session's end, so the lease ends with the
process. The process runs one conversation at a time, but `/clear`
starts a new one, and a subagent is a conversation of its own in the
same process, whose hooks carry its own `conversationId` and nothing
naming its parent. So a new session from the process takes over the
lease of the one before only if that one is idle (`ReplacesAny`, as for
Codex): after `/clear`, it is (its turn ended at `Stop`); while a
subagent starts, its parent isn't (its turn is open, and the
`invoke_subagent` window too). The subagent's session is told it isn't
recorded (a warning in its own conversation, which says the parent's
window covers it; it isn't marked `shared`, so strict mode doesn't
deny its tools), its tools open no window,
and what it writes is the agent's through its parent's background
window, credited to the turn that launched it.

**Subagents** aren't recorded as subagents: nothing in their hooks ties
them to the conversation that launched them (the link exists only in
the parent's transcript, as the `invoke_subagent` result's text), so
their reports aren't recorded and their tools' windows aren't theirs.
A subagent still running when its parent's turn ends keeps the
background window open until the parent's next idle `Stop`, or its
limit. Issue #62 tracks recording them once they can be identified.

**Interrupts.** Esc, and declining a permission prompt, run no hook:
the turn and the window of a tool it was running stay open (`status`
shows them, and `watch` waits) until the session's next prompt closes
them, recording what changed meanwhile as `unknown`, or until the
window's limit. While that turn is open the session counts as busy, so
a `/clear` right after an interrupt starts a conversation that isn't
recorded: send the interrupted conversation one more prompt first, or
restart `agy`.

**Models.** Every hook names the model (`gemini-4-neon-high` in the
recordings); `blame` shows `antigravity (gemini-4-neon-high)`.

## Code layout

Go, one module (`github.com/fantashley/pair-tree`), one binary.

```
cmd/pair-tree/        main
internal/store/       PairDB: paths, blobs, framed logs, locks, IDs
internal/gitx/        thin wrapper over the git CLI
internal/difftext/    Myers line diff and unified diff output
internal/engine/      worktrees, checkouts, sync, merge, revert, fork, blame
internal/cli/         commands (cobra)
internal/web/         the local web UI (`serve`): handlers, templates, assets
internal/hooks/       the hook core (contract events, session binding) and native adapters
internal/proc/        process start times and parents, for session leases
internal/remote/      the remote storage interface, its folder, GCS and
                      memory backends, the conformance suite (remotetest)
                      and a fake GCS server (gcsfake)
integrations/claude-code/   plugin manifest and hooks.json
integrations/codex/   Codex plugin: marketplace, manifest and hooks.json
integrations/pi/      pi extension (TypeScript), its tests and live check
integrations/antigravity/   Antigravity CLI plugin: manifest, hooks.json and script
```

Tests build temporary Git repositories and drive the engine and the CLI end
to end. They include crash-recovery cases (a process killed between each step
of a sync transaction or a revert, a torn batch, a lost index entry), a file
saved during writeback, concurrent hooks and syncs, cancelled tools, stale
leases, and a revoked session trying to run a tool.

## Design choices

* **Local-first.** PairDB is a single-machine store with no hosted service.
  A [remote](#remotes) carries its history between machines through
  immutable objects and numbered generations; hosted backends and sharing
  are roadmap items, and a Git remote is optional.
* **One owning thread per worktree.** Other threads share it as guests (a
  shared fork, a session's guest checkout), and undo their own edits there
  with `thread undo`.
* **Mount, then sync.** `worktree mount` materializes a checkout and exits;
  `pair-tree watch` is the long-running sync, and hooks sync on each tool
  call.
* **No explicit tracking.** Untracked, non-ignored files are recorded without
  an `add`, in new folders too.
* **Revert from the CLI.** Revert is a command, and it does not rewrite an
  agent's own transcript (see [Revert and agent
  sessions](#revert-and-agent-sessions)).

## Out of scope for now

Remote backends other than a folder, sharing and organizations, resolving
a diverged remote as a fork, remote garbage collection, co-owned worktrees,
what [Submodules](#submodules) leaves out and cloud runners are tracked as
roadmap issues on GitHub.
