## Reprobuild dev env + build recipe for codetracer-flow-recorder.
##
## Mirrors the dev shell declared in ``flake.nix`` (Linux/macOS) and
## the Windows DIY env declared in ``env.ps1``. ``repro build`` /
## ``repro test`` reproduce the same artefacts and the same test set
## that ``just build`` / ``just test`` produce today.
##
## Per ``codetracer-specs/Repo-Requirements.md`` §2.8 the recipe
## expresses build and test execution NATIVELY through typed-tool
## edges (`cargo.build`, `cargo.test`). It does NOT delegate to
## `shell(command = "bash scripts/...")` wrappers — delegation
## defeats the engine's incremental-build, action-cache, per-test
## invalidation, and the CI sharding the engine grows into per
## ``reprobuild-specs/CI-Sharding.md``.
##
## On Windows the recipe drives real reprobuild tool provisioning via
## the tarball entries the ``uses:`` packages declare (cargo, rustc,
## rustfmt, nim, nimble, capnp). On Linux/macOS the Nix flake
## continues to supply the same toolchain. Either path produces
## byte-equivalent build outputs and the same test pass/fail set —
## CI cross-checks this through the side-by-side `ci.yml` (nix) +
## `ci-reprobuild.yml` (reprobuild) flow per Repo-Requirements §2.9.
##
## Flow/Cadence: test corpus is pre-compiled Cadence artefacts.

import std/os
import repro_project_dsl
import repro_dsl_stdlib/foreign_env
import tools/source_inputs
import "../codetracer-trace-format-nim/build_writer_artifacts"

package codetracer_flow_recorder:
  defaultToolProvisioning (when defined(windows): tarball else: path)

  # CI clones these siblings beside the checkout (.github/sibling-repos and
  # the `siblings:` list in cross-repo-tests.yml), and the clone actions
  # resolve each one from the committed lock, so the lock must pin them.
  # No build edge declares them with `uses:`: they are pinned, not used.
  # nim-stew and nim-results are the trace-format Nim package's nimble
  # `requires`; the ct-print edge below compiles from these checkouts.
  pinned:
    "codetracer"
    "codetracer-trace-format"
    "codetracer-trace-format-nim"
    "codetracer-vscode-extension"
    "nix-blockchain-development"
    "nim-stew"
    "nim-results"

  uses:
    # Rust toolchain — declared by version so the tarball-direct
    # provisioning entries in repro_dsl_stdlib/packages/cargo.nim /
    # rustc.nim / rustfmt.nim resolve on Windows. On Linux/macOS the
    # nix flake supplies the same versions.
    "rustc >=1.88"
    "cargo >=1.88"
    # C compiler driver — rustc links through `cc`, and build scripts
    # (cc-rs, the Nim FFI) compile C. Declaring it puts its directory on
    # every cargo edge's PATH. Windows links with MSVC instead, but the
    # Justfile's `build-decoder` (`nimble buildCtPrint`) compiles ct-print
    # with MinGW gcc there.
    when defined(macosx):
      "clang"
    elif defined(windows):
      # A range, so that path mode refuses an old gcc found first on PATH
      # (a Windows runner lists Free Pascal's gcc 2.95 ahead of a usable one,
      # which fails every C compile with "<header>: Invalid argument") and
      # falls through to the declared archive (WinLibs).
      "gcc >=12"
    else:
      "gcc"

    # Nim toolchain — codetracer_trace_writer_nim's build.rs compiles
    # a static library at cargo build time.
    "nim >=2.2 <3.0"
    "nimble"
    "git"
    # build.rs compiles the genuine Cadence helper from go-helper/go.mod.
    "go >=1.23"

    # Cap'n Proto schema compiler used by the recorder's build.rs.
    "capnp"

    # libzstd headers + library, needed when linking the Nim FFI
    # static library into the cargo build.
    "zstd"
    # zstd.h + libzstd for the sibling ct-print edge
    # (``build_writer_artifacts.buildCtPrint`` compiles and links against
    # them; ``zstd`` is the CLI only). The constructor cannot provision a
    # tool from inside ``build:`` and refuses a recipe that omits it. On
    # Windows it is the MinGW libzstd the Justfile's ct-print build links.
    "zstd-dev"

    # pkg-config + OpenSSL — openssl-sys consults pkg-config to find
    # OpenSSL on Linux/macOS. The Windows build uses the rustls-tls
    # feature instead so neither is on the windows toolchain floor.
    when not defined(windows):
      "pkg-config"
      "openssl"
    # `choco pack` / `choco push` in .github/workflows/publish-chocolatey.yml.
    # Windows-guarded because Chocolatey is a Windows package manager with no
    # POSIX build, so an unguarded entry would fail to resolve on Linux/macOS.
    when defined(windows):
      "chocolatey"

    # The unchanged CLI verification invokes Bash/dirname/grep and Cargo.
    # Every platform: reprobuild (v0.2.23+) provisions these on Windows from
    # Git for Windows when the runner's PATH lacks them.
    "sh"
    "bash"
    "dirname"
    "grep"
    # ``tests/verify-cli-convention-target-dir.sh`` (the verifier's
    # target-directory regression test) builds scratch stub checkouts,
    # marks a planted stale binary executable and finds the stub's build
    # by name.
    "mktemp"
    "mkdir"
    "cp"
    "chmod"
    "find"
    "rm"
    # just runs the Justfile recipes, which CI's cross-check steps call
    # through `dev-exec` (`repro exec`), so it must be declared here.
    "just"

  executable codetracerFlowRecorder:
    name: "codetracer-flow-recorder"

  devEnv:
    when not defined(windows):
      useFlakeDevShell()
    activity "default"

  build:
    # ---- Primary build edge (the `default` collection) ----------------
    #
    # Native cargo build for the recorder binary. Enrolled into the
    # conventional ``default`` collection per
    # reprobuild-specs/Build-Graph-Collections.md §"`default`"; this
    # makes ``repro build`` (no positional target) materialise this
    # edge's closure.
    const binarySuffix = (when defined(windows): ".exe" else: "")
    const recorderBinary =
      "target/release/codetracer-flow-recorder" & binarySuffix

    let recorderBuild = cargo.build(
      locked = true,
      release = true,
      actionId = "codetracer-flow-recorder.cargo-build",
      extraInputs = @[
        "Cargo.toml", "Cargo.lock",
        "src", "build.rs", "go-helper"
      ],
      extraOutputs = @[recorderBinary])
    discard collect("default", @[recorderBuild])

    # ---- Test-binary build + run edges (the `test` collection) -------
    #
    # Two-stage shape per Repo-Requirements.md §2.8: `cargo.test(noRun =
    # true)` builds every cargo test binary into
    # `target/debug/deps/<crate>-<hash>` (the engine tracks the deps
    # directory as the build edge's effect set because the hashed
    # filename floats with input content); `cargo.test(noRun = false)`
    # then runs the binaries in one cargo invocation. The execute edge
    # depends on the build edge so the engine only re-runs tests when
    # an input changed since the last successful execution.
    #
    # Per-test execute edges fall out automatically once the
    # ct-test-runner cargo adapter lands per
    # reprobuild-specs/Test-Edges-And-Parallel-Runner.milestones.org
    # §M4 — the whole-binary edge becomes a fan-out point without
    # changing this recipe.

    # Reprobuild runs every `build:` body once more while the provider
    # starts, with no request and so no project root
    # (`activeProviderProjectRoot()` is empty). Only a real invocation
    # registers this package's graph: the startup pass's registrations are
    # reset before it. The decoder's dependency directories are absolute paths
    # under the project root, and `buildCtPrint` refuses any other, so in the
    # startup pass the decoder and the test edges are not constructed.
    # `providerStartupBodyActive()` says which pass this is.
    if not providerStartupBodyActive():
      # The tests read the fixtures under `tests/` and `test-programs/` at
      # run time, so Cargo's depfile does not name them, and a declared
      # directory is keyed by its identity, not by the files beneath it.
      # Bind every regular file under those roots (keyed by content) and
      # register each directory's membership with the provider, so a changed,
      # added or removed fixture re-runs the test edges as `just test` does.
      let fixtureInputs = completeRegularSourceInputs(
        activeProviderProjectRoot(), ["tests", "test-programs"])

      let testsBuild = cargo.test(
        locked = true,
        noRun = true,
        actionId = "codetracer-flow-recorder.cargo-test-build",
        extraInputs = @[
          "Cargo.toml", "Cargo.lock",
          "src", "build.rs", "go-helper", "tests", "test-programs",
          "../codetracer-trace-format/codetracer_ctfs"
        ] & fixtureInputs,
        extraOutputs = @["target/debug/deps"])

      # The decoder (ctPrint) and the bash CLI-convention verification are
      # POSIX-only per the `uses:` guard above — Windows's path-mode tool
      # provisioning has no coreutils/bash on PATH to resolve them with.
      #
      # ct-print imports the trace-format Nim package's nimble `requires`
      # (`stew`, `results`). They are compiled from the pinned sibling
      # checkouts named here and from nowhere else: `buildCtPrint` passes
      # `--noNimblePath` with these directories, and Reprobuild compiles Nim on
      # a scratch HOME, so the user's `~/.nimble` (which the cargo build's
      # `build.rs` populates) is never visible to this edge.
      when not defined(windows):
        const nimRoot = "../codetracer-trace-format-nim"
        const nimDependencyRoots = ["../nim-stew", "../nim-results"]
        var nimDependencyDirs: seq[string] = @[]
        for dependencyRoot in nimDependencyRoots:
          nimDependencyDirs.add(normalizedPath(activeProviderProjectRoot() / dependencyRoot))
        let decoderBuild = buildCtPrint(nimRoot, nimDependencyDirs = nimDependencyDirs)
        let decoderBinary = ctPrintPath(nimRoot)

      let testsRun = cargo.test(
        locked = true,
        actionId = "codetracer-flow-recorder.cargo-test-run",
        after = (when not defined(windows): @[testsBuild.action, decoderBuild]
                 else: @[testsBuild.action]),
        extraInputs = (when not defined(windows):
          @["Cargo.toml", "Cargo.lock",
            "src", "tests", "test-programs", "go-helper", "build.rs",
            "target/debug/deps", decoderBinary,
            "../codetracer-trace-format/codetracer_ctfs"] & fixtureInputs
          else:
          @["Cargo.toml", "Cargo.lock",
            "src", "tests", "test-programs", "go-helper", "build.rs",
            "target/debug/deps",
            "../codetracer-trace-format/codetracer_ctfs"] & fixtureInputs))

      var testActions = @[recorderBuild, testsBuild.action, testsRun.action]

      when not defined(windows):
        # A real full verification interpreter boundary, never an opaque builder.
        let cliVerify = shell(
          command = "bash tests/verify-cli-convention-no-silent-skip.sh",
          actionId = "codetracer-flow-recorder.verify-cli-convention",
          after = @[testsRun.action],
          extraInputs = @["tests/verify-cli-convention-no-silent-skip.sh",
                          "Cargo.toml", "Cargo.lock", "src", "build.rs", "go-helper"] &
                        fixtureInputs,
          cacheable = false)
        testActions.add(cliVerify)
        appendRegisteredActionToolIdentityRefs(cliVerify.id, ["sh", "bash", "dirname", "grep"])

        # ``just test`` runs the verifier's target-directory regression
        # test right after it. It copies the verifier, unchanged, into
        # scratch checkouts of a stub crate (no ``target/`` by
        # construction) and builds only that stub, never the recorder,
        # so it has no ``after``. Non-cacheable, like the verifier.
        let cliTargetDirVerify = shell(
          command = "bash tests/verify-cli-convention-target-dir.sh",
          actionId = "codetracer-flow-recorder.verify-cli-convention-target-dir",
          extraInputs = @["tests/verify-cli-convention-target-dir.sh",
                          "tests/verify-cli-convention-no-silent-skip.sh"],
          cacheable = false)
        testActions.add(cliTargetDirVerify)
        appendRegisteredActionToolIdentityRefs(cliTargetDirVerify.id,
          ["sh", "bash", "dirname", "grep", "mktemp", "mkdir", "cp", "chmod",
            "find", "rm"])

      for action in testActions:
        appendRegisteredActionToolIdentityRefs(action.id,
          ["cargo", "rustc", "nim", "nimble", "git", "go", "capnp", "zstd"])
        when defined(linux):
          appendRegisteredActionToolIdentityRefs(action.id, ["gcc", "pkg-config", "openssl"])
        elif defined(macosx):
          appendRegisteredActionToolIdentityRefs(action.id, ["clang", "pkg-config", "openssl"])
      discard collect("test", testActions)
