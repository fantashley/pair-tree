<p align="center">
  <img src="docs/assets/logo.jpg" alt="Pairtree logo: a pear tree whose branches are a commit graph" width="240">
</p>

# Pairtree

Pairtree records every edit an agent or a person makes to a Git project,
together with the conversation that caused it. You can run agents in parallel
on isolated copies of a project, rewind a thread to any earlier point, fork
and merge threads, and see which agent wrote each line.

The CLI is `pair-tree`. It is local-first: all state lives in plain files on
your machine.

> Status: early development. See [docs/DESIGN.md](docs/DESIGN.md) for the
> model and the [issues](https://github.com/fantashley/pair-tree/issues) for
> the roadmap.
