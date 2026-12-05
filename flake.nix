{
  description = "CodeTracer Cadence/Flow Recorder";

  inputs = {
    mcl-blockchain.url = "github:metacraft-labs/nix-blockchain-development";
    nixpkgs.follows = "mcl-blockchain/nixpkgs";
    flake-utils.follows = "mcl-blockchain/flake-utils";
  };

  outputs =
    {
      self,
      nixpkgs,
      flake-utils,
      mcl-blockchain,
      ...
    }:
    flake-utils.lib.eachDefaultSystem (
      system:
      let
        pkgs = import nixpkgs { inherit system; };
      in
      {
        devShells.default = pkgs.mkShell {
          inputsFrom = [ mcl-blockchain.devShells.${system}.cadence ];
          packages = [
            pkgs.zstd # required by libcodetracer_trace_writer (Nim FFI)

            # Nim toolchain for codetracer_trace_writer_nim's build.rs
            # cargo build script, which shells out to ``nimble`` (Nim's
            # package manager that ships alongside ``nim``) to compile
            # the trace writer's Nim sources into a static lib the
            # recorder's Cargo.toml links against.  Without these the
            # build aborts at ``failed to run `nimble` -- it ships with
            # the Nim toolchain and must be on PATH alongside `nim``
            # because the cadence dev shell doesn't pull in nim itself.
            pkgs.nim
            pkgs.nimble
            # `git` from nixpkgs, ahead of the host's. On macOS the host's
            # `/usr/bin/git` is an xcode-select trampoline that runs
            # `$DEVELOPER_DIR/usr/bin/xcrun`; in this shell DEVELOPER_DIR is the
            # nixpkgs apple-sdk, whose xcrun (xcbuild) prints "warning: unhandled
            # Platform key FamilyDisplayName" on every call. nimble reads git's
            # stderr together with its stdout, so with that git `nimble install` would
            # reject `git rev-parse HEAD` as "not a valid sha1 hash value".
            pkgs.git

            # `cargo fmt` and `cargo clippy` for the CI lint steps. The
            # inherited cadence shell supplies `rustc` and `cargo` but neither
            # of these. They come from the same nixpkgs set as that `rustc` —
            # `nixpkgs` follows `mcl-blockchain/nixpkgs` above — so they are
            # built against the compiler that builds the crate. An independently
            # pinned rustfmt can format differently from the one a developer
            # runs, and a mismatched clippy can refuse to load at all.
            pkgs.rustfmt
            pkgs.clippy

            # The Justfile's own runtime, so CI calls recipes by name
            # (`dev-exec just lint`, `dev-exec just check-cargo-lock`,
            # `dev-exec just replay-smoke`) instead of spelling their commands
            # out, and so the shell does not depend on the host providing them:
            # `just` runs the recipes; python3 runs `verify-package` and
            # `bump-version`; ruby syntax-checks the Homebrew formula in
            # `verify-packaging-sources`, which fails rather than skips without
            # it; jq reads the verdict in `replay-smoke`.
            pkgs.just
            pkgs.python3
            pkgs.ruby
            pkgs.jq
          ];

          # A prefix holding both zstd.h and libzstd, for reprobuild's path
          # mode. That mode resolves programs from PATH, and a library has
          # no program there, so reprobuild reads the prefix of the C
          # library `zstd-dev` (declared in repro.nim) from this variable and
          # checks include/zstd.h and lib/libzstd* under it. nixpkgs splits
          # zstd into a `dev` output (the header) and an `out` output (the
          # library), so the prefix joins the two. It is the same nixpkgs
          # zstd as the one above, so the header matches the library this
          # shell's compiler links.
          ZSTD_DEV_PREFIX = pkgs.symlinkJoin {
            name = "zstd-dev-prefix";
            paths = [
              pkgs.zstd.dev
              pkgs.zstd.out
            ];
          };

          # `cargo <subcommand>` looks for `cargo-<subcommand>` in
          # `$CARGO_HOME/bin` BEFORE it searches PATH. On any machine with
          # rustup — including the self-hosted macOS runner — that directory
          # holds rustup's proxies, so `cargo fmt` and `cargo clippy` run
          # rustup's `cargo-fmt` / `cargo-clippy` instead of the ones above,
          # and fail with "'cargo-fmt' is not installed for the toolchain".
          #
          # The shell therefore gets its own CARGO_HOME with an empty `bin/`,
          # so subcommand lookup falls through to PATH. `registry/` and `git/`
          # are symlinks to the real CARGO_HOME, and so are its config and
          # credentials when present: the download cache is shared, and only
          # the proxy directory is left behind.
          shellHook = ''
            _flow_real_cargo_home="''${CARGO_HOME:-$HOME/.cargo}"
            _flow_cargo_home="''${XDG_CACHE_HOME:-$HOME/.cache}/codetracer-flow-recorder/cargo-home"
            if [ "$_flow_real_cargo_home" != "$_flow_cargo_home" ]; then
              mkdir -p "$_flow_cargo_home" \
                "$_flow_real_cargo_home/registry" "$_flow_real_cargo_home/git"
              # Re-pointed on every entry, so a changed CARGO_HOME is followed
              # rather than left sharing the previous one's cache. Only a link
              # is ever replaced; a real file placed here is left alone.
              for _flow_entry in registry git config.toml credentials.toml; do
                if [ -e "$_flow_real_cargo_home/$_flow_entry" ] &&
                  { [ -L "$_flow_cargo_home/$_flow_entry" ] ||
                    [ ! -e "$_flow_cargo_home/$_flow_entry" ]; }; then
                  ln -sfn "$_flow_real_cargo_home/$_flow_entry" "$_flow_cargo_home/$_flow_entry"
                fi
              done
              export CARGO_HOME="$_flow_cargo_home"
            fi
            unset _flow_real_cargo_home _flow_cargo_home _flow_entry
          '';
        };

        # `replay`'s helper: the network's FVM, pinned to the flow-go release
        # the network runs (see go-replay-helper/main.go), which needs Go
        # 1.26. The dev shell's Go is the cadence shell's 1.25, and building
        # there would make `GOTOOLCHAIN=auto` fetch a toolchain behind Nix's
        # back, so the helper is a package of its own.
        packages.cadence-replay-helper = (pkgs.buildGoModule.override { go = pkgs.go_1_26; }) {
          pname = "cadence-replay-helper";
          version = "0.1.0";
          src = ./go-replay-helper;
          # onflow/crypto compiles blst from C sources that `go mod vendor`
          # does not copy (`consts.h: No such file or directory`), so the
          # module cache is used whole instead of a vendor directory.
          proxyVendor = true;
          vendorHash = "sha256-GRCucoCX20ujvkfXrCUvTrZcaoaB+R5tUhQ0BzUyqbY=";
          env.GOTOOLCHAIN = "local";
          postInstall = ''
            mv $out/bin/go-replay-helper $out/bin/cadence-replay-helper
          '';
          meta.mainProgram = "cadence-replay-helper";
        };
      }
    );
}
