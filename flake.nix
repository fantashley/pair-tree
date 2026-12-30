{
  description = "Pairtree: record every edit to a Git project with the conversation that caused it";

  inputs = {
    # Its Go must satisfy go.mod (checked below). Unstable, not a release:
    # the weekly refresh of flake.lock keeps it current, and Renovate can't
    # move it from one release to the next.
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    # Nixpkgs 26.11 dropped x86_64-darwin; 26.05 keeps it (with security
    # fixes until the end of 2026), so that system builds from it.
    nixpkgs-x86_64-darwin.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";
    # pi, which the pi extension (integrations/pi) is built and checked
    # against: a commit of nixpkgs-unstable, named here so that a refresh
    # of flake.lock (Renovate's weekly one) leaves it alone. piVersion
    # below says which pi it has. Only pi is taken from it.
    nixpkgs-pi.url = "github:NixOS/nixpkgs/81aaf405385a4a2b475fa9983647adf5e057f87b";
  };

  outputs =
    {
      self,
      nixpkgs,
      nixpkgs-x86_64-darwin,
      nixpkgs-pi,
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
      # f pkgs s, where s is perSystem pkgs pi.
      forAllSystems =
        f:
        lib.genAttrs systems (
          system:
          let
            pkgs = pkgsFor system;
          in
          f pkgs (perSystem pkgs (piFor system))
        );

      # The pi release integrations/pi is built against. When a new
      # commit in nixpkgs-pi's url brings another, checks.pi fails
      # until this says it: check the extension against it (checks.pi
      # runs its tests and live check), then change this and
      # integrations/pi/README.md.
      piVersion = "1.8.0";
      # pi, where nixpkgs-pi has it (not on x86_64-darwin, which
      # nixpkgs-unstable dropped), else null.
      piFor =
        system:
        let
          p = nixpkgs-pi.legacyPackages.${system};
        in
        if system != "x86_64-darwin" && lib.meta.availableOn p.stdenv.hostPlatform p.pi-coding-agent then
          p.pi-coding-agent
        else
          null;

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
        pkgs: pi:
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
            # Renovate's own updates do it themselves (renovate.json5).
            # Keep this the file's only `vendorHash = "…";` line: that is
            # how they find it.
            vendorHash = "sha256-sJPAiP/15BiEkCgOLVTmODi0TQxvLJr2ZcrdH9pMu4w=";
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

              # The Antigravity CLI plugin, likewise: its hook runs this
              # package's binary.
              cp -r integrations/antigravity $out/share/pair-tree/antigravity
              substituteInPlace $out/share/pair-tree/antigravity/scripts/pair-tree-hook \
                --replace-fail "packaged='''" "packaged='$out/bin/pair-tree'"

              # The pi extension (a pi package folder), whose hooks run
              # this package's binary too.
              cp -r integrations/pi $out/share/pair-tree/pi
              substituteInPlace $out/share/pair-tree/pi/hook.ts \
                --replace-fail 'const packaged = "";' "const packaged = \"$out/bin/pair-tree\";"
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
          inherit go pair-tree pi;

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
              # jj is here: tests that need it fail rather than skip.
              export PAIRTREE_TEST_JJ=1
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
        }
        // lib.optionalAttrs (pi != null) {
          # The pi extension's checks: its types against pi's (tsc), its
          # tests against a mocked pi and stub binaries, and the live
          # check: a real pi, offline, with a scripted model, against this
          # package's pair-tree. Nothing is downloaded: pi's own packages
          # give the types.
          pi-tests =
            assert lib.assertMsg (pi.version == piVersion)
              "pair-tree: nixpkgs-pi has pi ${pi.version}, but integrations/pi is built against ${piVersion}: check the extension against it, then update piVersion in flake.nix and integrations/pi/README.md";
            pkgs.stdenvNoCC.mkDerivation {
              name = "pair-tree-pi-tests";
              src = lib.fileset.toSource {
                root = ./integrations/pi;
                fileset = ./integrations/pi;
              };
              nativeBuildInputs = [
                pkgs.nodejs
                pkgs.typescript
                pkgs.git
              ]
              ++ lib.optional pkgs.stdenv.hostPlatform.isDarwin pkgs.ps;
              dontConfigure = true;
              buildPhase = ''
                runHook preBuild
                export HOME=$TMPDIR/home
                mkdir -p $HOME
                patchShebangs scripts test
                scripts/link-pi ${pi}/lib/node_modules/pi-monorepo
                tsc -p .
                node --test test/*.test.ts
                PAIRTREE_BIN=${pair-tree}/bin/pair-tree test/live.sh ${pi}/bin/pi
                runHook postBuild
              '';
              installPhase = "touch $out";
            };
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
        pkgs: s:
        {
          package = s.pair-tree;
          inherit (s) tests;
        }
        // lib.optionalAttrs (s ? pi-tests) { pi = s.pi-tests; }
      );

      devShells = forAllSystems (
        pkgs: s: {
          default = pkgs.mkShell {
            packages = [
              s.go
              pkgs.git
              pkgs.gopls
              pkgs.jujutsu
              # For integrations/pi: its tests, tsc, and the pinned pi.
              pkgs.nodejs
              pkgs.typescript
            ]
            ++ lib.optional (s.pi != null) s.pi;
          };
        }
      );

      formatter = forAllSystems (pkgs: s: pkgs.nixfmt);
    };
}
