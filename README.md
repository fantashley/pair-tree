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
`share/pair-tree/claude-code`, whose hooks run the packaged binary: see
[integrations/claude-code](integrations/claude-code/README.md).

`nix develop` gives a shell with Go, `git`, `gopls` and `jj`, and
`nix flake check` runs `go vet` and the tests.
