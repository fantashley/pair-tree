{
  description = "Pairtree: record every edit to a Git project with the conversation that caused it";

  inputs = {
    # A stable channel: its Go must satisfy go.mod (checked below).
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.11";
    # Nixpkgs 26.11 dropped x86_64-darwin; 26.05 keeps it (with security
    # fixes until the end of 2026), so that system builds from it.
    nixpkgs-x86_64-darwin.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";
  };

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-x86_64-darwin,
    }:
    let
      inherit (nixpkgs) lib;
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      pkgsFor =
        system:
        (if system == "x86_64-darwin" then nixpkgs-x86_64-darwin else nixpkgs).legacyPackages.${system};
      # f pkgs s, where s is perSystem pkgs.
      forAllSystems =
        f:
        lib.genAttrs systems (
          system:
          let
            pkgs = pkgsFor system;
          in
          f pkgs (perSystem pkgs)
        );

      # go.mod's `go` line, and its `toolchain` line if it has one: the
      # Go below must be at least both (GOTOOLCHAIN=local in Nix builds,
      # so it can't download a newer one).
      goMod = builtins.readFile ./go.mod;
      goModLine =
        name:
        let
          m = builtins.match "(.*\n)?${name} (go)?([0-9][^[:space:]]*)\n.*" goMod;
        in
        if m == null then null else builtins.elemAt m 2;
      goWants = lib.filter (v: v != null) [
        (goModLine "go")
        (goModLine "toolchain")
      ];

      rev = self.shortRev or self.dirtyShortRev or "unknown";
      date = self.lastModifiedDate or "19700101000000";
      version = "0-unstable-${builtins.substring 0 4 date}-${builtins.substring 4 2 date}-${builtins.substring 6 2 date}-${rev}";

      perSystem =
        pkgs:
        let
          # A flake that makes this one follow its own nixpkgs may have
          # no go_1_27: its default Go then, which checkGo checks.
          go = pkgs.go_1_27 or pkgs.go;
          buildGoModule = pkgs.buildGoModule.override { inherit go; };
          goOK = lib.all (lib.versionAtLeast go.version) goWants;
          checkGo = lib.assertMsg goOK "pair-tree: go.mod needs Go ${lib.concatStringsSep " / " goWants}, but the flake's nixpkgs has ${go.version}: update the nixpkgs input or pick a newer go_1_xx in flake.nix";

          # What pair-tree runs: proc looks processes up with ps on macOS
          # (/proc on Linux).
          runtimeTools = [ pkgs.git ] ++ lib.optional pkgs.stdenv.hostPlatform.isDarwin pkgs.ps;

          pair-tree = buildGoModule {
            pname = "pair-tree";
            inherit version;
            src = lib.fileset.toSource {
              root = ./.;
              fileset = lib.fileset.unions [
                ./go.mod
                ./go.sum
                ./cmd
                ./internal
                ./integrations
              ];
            };
            # Update whenever go.mod or go.sum change: set it to
            # lib.fakeHash, run `nix build`, and copy the hash it reports.
            vendorHash = "sha256-GegMQ6/F8W4Rkpamv7xjJ8LnZPrltnMmoDZXfJq0sYw=";
            subPackages = [ "cmd/pair-tree" ];
            ldflags = [
              "-s"
              "-w"
              "-X github.com/fantashley/pair-tree/internal/cli.version=${version}"
            ];
            nativeBuildInputs = [ pkgs.makeWrapper ];
            # The tests run in checks.tests: they take minutes.
            doCheck = false;
            postInstall = ''
              # pair-tree runs git (and ps on macOS): find the user's
              # first, else these.
              wrapProgram $out/bin/pair-tree --suffix PATH : ${lib.makeBinPath runtimeTools}

              # The Claude Code plugin, as a directory marketplace whose
              # hook runs this package's binary.
              mkdir -p $out/share/pair-tree
              cp -r integrations/claude-code $out/share/pair-tree/claude-code
              substituteInPlace $out/share/pair-tree/claude-code/scripts/pair-tree-hook \
                --replace-fail "packaged='''" "packaged='$out/bin/pair-tree'"

              # The Codex plugin, likewise: a local marketplace whose hook
              # runs this package's binary.
              cp -r integrations/codex $out/share/pair-tree/codex
              substituteInPlace $out/share/pair-tree/codex/scripts/pair-tree-hook \
                --replace-fail "packaged='''" "packaged='$out/bin/pair-tree'"
            '';
            meta = {
              description = "Record every edit to a Git project with the conversation that caused it";
              homepage = "https://github.com/fantashley/pair-tree";
              license = lib.licenses.mit;
              mainProgram = "pair-tree";
              platforms = systems;
            };
          };
        in
        assert checkGo;
        {
          inherit go pair-tree;

          # go vet, gofmt and the tests, with git, ps on macOS (and jj, for the tests
          # that use it), and HOME and PAIRTREE_HOME in the build folder.
          tests = pair-tree.overrideAttrs (old: {
            pname = "pair-tree-tests";
            doCheck = true;
            nativeCheckInputs = (old.nativeCheckInputs or [ ]) ++ runtimeTools ++ [ pkgs.jujutsu ];
            checkPhase = ''
              runHook preCheck
              export HOME=$TMPDIR/home
              export PAIRTREE_HOME=$TMPDIR/pairtree-home
              export XDG_CONFIG_HOME=$HOME/.config XDG_DATA_HOME=$HOME/.local/share
              mkdir -p $HOME
              unformatted=$(gofmt -l cmd internal)
              if [ -n "$unformatted" ]; then
                echo "gofmt: these files need formatting:" >&2
                echo "$unformatted" >&2
                exit 1
              fi
              go vet ./...
              go test -timeout 20m ./...
              runHook postCheck
            '';
            # Nothing to install: the check is the build.
            installPhase = "touch $out";
            postInstall = "";
            doInstallCheck = false;
          });
        };
    in
    {
      packages = forAllSystems (
        pkgs: s: {
          default = s.pair-tree;
          pair-tree = s.pair-tree;
        }
      );

      checks = forAllSystems (
        pkgs: s: {
          package = s.pair-tree;
          inherit (s) tests;
        }
      );

      devShells = forAllSystems (
        pkgs: s: {
          default = pkgs.mkShell {
            packages = [
              s.go
              pkgs.git
              pkgs.gopls
              pkgs.jujutsu
            ];
          };
        }
      );

      formatter = forAllSystems (pkgs: s: pkgs.nixfmt);
    };
}
