set shell := ["bash", "-euo", "pipefail", "-c"]

# Default recipe — list available recipes.
default:
  @just --list

build:
  cargo build --locked

# Fail unless the committed Cargo.lock is the lock cargo resolves for this
# tree, without changing it. `codetracer_trace_types`, `_trace_writer_nim` and
# `codetracer_ctfs` are path dependencies on ../codetracer-trace-format, so
# their own dependencies are written into OUR Cargo.lock: a trace-format commit
# that adds one (codetracer_ctfs gaining `getrandom`) makes every `--locked`
# build here fail until this lock is refreshed, and codetracer's
# `scripts/build-siblings.sh` builds this recorder with `just build-release`.
# Move the trace-format pin in repro.lock and refresh this lock in the same
# commit (`cargo metadata --format-version 1 >/dev/null`, then commit both).
# CI runs this against the pinned trace-format before anything else builds.
check-cargo-lock:
  cargo metadata --locked --format-version 1 >/dev/null

build-release:
  cargo build --release --locked

# Build the ct-print decoder in the sibling codetracer-trace-format-nim checkout,
# with the tools this environment already provides (no direnv, which nothing
# provisions on Windows).
build-decoder:
  cd ../codetracer-trace-format-nim && nimble buildCtPrint

# The ct-print-backed tests skip, and a skipped test passes, when ct-print is
# missing. `test` builds it first and forbids the skip (tests/common/mod.rs), so
# a ct-print build that fails cannot leave a green run that asserted nothing.
# The test output is summarised as a `TEST-COUNTS:` line, which CI logs carry.
# The CLI check runs on the binary `build` and `cargo test` produced; see the
# script's header for why it must not rebuild it here.
test: build-decoder build
  CODETRACER_FLOW_RECORDER_REQUIRE_CT_PRINT=1 bash .github/scripts/test-counts.sh run -- cargo test --locked
  bash tests/verify-cli-convention-no-silent-skip.sh target/debug/codetracer-flow-recorder

t: test

test-rust:
  cargo test --locked

verify-cli-convention: build
  bash tests/verify-cli-convention-no-silent-skip.sh target/debug/codetracer-flow-recorder

lint: build
  cargo fmt --check
  cargo clippy --locked --all-targets -- -D warnings
  bash tests/verify-cli-convention-no-silent-skip.sh target/debug/codetracer-flow-recorder

format:
  cargo fmt

# Build `cadence-replay-helper`, the FVM-backed helper `replay` drives, into
# target/replay-helper/bin. It is a flake package because it needs Go 1.26
# (see flake.nix).
build-replay-helper:
  nix build .#cadence-replay-helper -o target/replay-helper

# Replay a Flow mainnet transaction end to end against the public access node
# and fail unless the replay reproduced the chain's result. Needs network: CI
# runs it on a schedule (.github/workflows/replay-smoke.yml), not per change.
replay-smoke tx="c8f9190752baabcbe010c201d4b34bcda9c3de91b53a6fe6accf8d95442e0611": build build-replay-helper
  rm -rf target/replay-smoke
  CADENCE_REPLAY_HELPER_BIN=target/replay-helper/bin/cadence-replay-helper \
    target/debug/codetracer-flow-recorder replay --tx-hash {{tx}} -o target/replay-smoke
  jq -e '.reproduced and (.observationPerturbed | not)' target/replay-smoke/replay-verdict.json

fmt: format
# --- M13: Packaging UX Standardization ---
# These recipes implement Repo-Requirements.md §2.5. The OS-packaged
# recorders share a uniform packaging surface: `bump-version` rewrites
# Cargo.toml + packaging/recorder-metadata.yml; `build-package` shells
# out to packaging/build-all.sh with the requested channel selector;
# `verify-package` introspects the produced artifact.
#
# The shebang recipes below let Just hand the recipe body to the
# interpreter verbatim — Just's `{{...}}` interpolation still runs
# (so the `component` / `channel` arguments are substituted) but no
# other token in the body is parsed by Just.

# Bump the version in Cargo.toml + packaging/recorder-metadata.yml.
# Argument: major | minor | patch | MAJOR.MINOR.PATCH
bump-version component:
    #!/usr/bin/env python3
    import re, pathlib
    component = "{{component}}"
    root = pathlib.Path(".").resolve()
    cargo = root / "Cargo.toml"
    metadata = root / "packaging" / "recorder-metadata.yml"

    def current():
        if cargo.exists():
            m = re.search(r'^version\s*=\s*"(\d+\.\d+\.\d+)"', cargo.read_text(), re.MULTILINE)
            if m:
                return m.group(1)
        if metadata.exists():
            m = re.search(r'^\s*version:\s*(\d+\.\d+\.\d+)', metadata.read_text(), re.MULTILINE)
            if m:
                return m.group(1)
        return "0.1.0"

    def bump(c, v):
        if re.match(r'^\d+\.\d+\.\d+$', c):
            return c
        a, b, p = map(int, v.split("."))
        if c == "major":
            return f"{a+1}.0.0"
        if c == "minor":
            return f"{a}.{b+1}.0"
        if c == "patch":
            return f"{a}.{b}.{p+1}"
        raise SystemExit(f"unknown component {c!r}")

    cur = current()
    new = bump(component, cur)
    print(f"[bump-version] {cur} -> {new}")
    if cargo.exists():
        text = cargo.read_text()
        text = re.sub(r'(^version\s*=\s*")\d+\.\d+\.\d+(")', rf'\g<1>{new}\g<2>', text, count=1, flags=re.MULTILINE)
        cargo.write_text(text)
    if metadata.exists():
        text = metadata.read_text()
        text = re.sub(r'(^\s*version:\s*)\d+\.\d+\.\d+', rf'\g<1>{new}', text, count=1, flags=re.MULTILINE)
        metadata.write_text(text)

# Build a release artifact for the given channel.
# Channels: homebrew nix aur deb rpm scoop chocolatey
build-package channel:
    CT_PACKAGING_CHANNELS={{channel}} bash packaging/build-all.sh

# Verify the artifact produced by `build-package <channel>`.
# Set CT_VERIFY_STRICT=1 to fail when a verification tool is missing
# (default: SKIP with a warning so laptop runs don't break).
verify-package channel:
    #!/usr/bin/env python3
    import json, os, re, shutil, subprocess, sys
    from pathlib import Path
    ch = "{{channel}}"
    root = Path(".").resolve()
    pkg = root / "packaging"
    strict = os.environ.get("CT_VERIFY_STRICT") == "1"

    def skip(tool):
        if shutil.which(tool):
            return False
        if strict:
            print(f"::error::tool {tool} required in strict mode")
            sys.exit(1)
        print(f"[verify] SKIP: {tool} not on PATH")
        return True

    if ch == "homebrew":
        formula = next(pkg.glob("homebrew/*.rb"), None)
        if formula is None:
            print("::error::no homebrew formula"); sys.exit(1)
        if not skip("ruby"):
            subprocess.run(["ruby", "-c", str(formula)], check=True, capture_output=True)
        print(f"[verify] homebrew {formula.name} OK")
    elif ch == "nix":
        drv = pkg / "nix" / "default.nix"
        if not drv.exists():
            print("::error::no nix derivation"); sys.exit(1)
        if not skip("nix-instantiate"):
            subprocess.run(["nix-instantiate", "--eval", "-E", f"builtins.pathExists {drv}"], check=True, capture_output=True)
        print(f"[verify] nix {drv.name} OK")
    elif ch == "aur":
        pkgbuild = pkg / "aur" / "PKGBUILD"
        if not pkgbuild.exists():
            print("::error::no PKGBUILD"); sys.exit(1)
        subprocess.run(["bash", "-n", str(pkgbuild)], check=True)
        print(f"[verify] aur {pkgbuild.name} OK")
    elif ch == "deb":
        deb_dir = pkg / "dist" / "deb"
        debs = list(deb_dir.glob("*.deb")) if deb_dir.exists() else []
        if not debs:
            print("[verify] no deb yet — run `just build-package deb` first")
            sys.exit(1 if strict else 0)
        if not skip("dpkg-deb"):
            for d in debs:
                subprocess.run(["dpkg-deb", "-I", str(d)], check=True, capture_output=True)
                print(f"[verify] deb {d.name} OK")
    elif ch == "rpm":
        rpm_dir = pkg / "dist" / "rpm"
        rpms = list(rpm_dir.glob("*.rpm")) if rpm_dir.exists() else []
        if not rpms:
            print("[verify] no rpm yet — run `just build-package rpm` first")
            sys.exit(1 if strict else 0)
        if not skip("rpm"):
            for r in rpms:
                subprocess.run(["rpm", "-qpi", str(r)], check=True, capture_output=True)
                print(f"[verify] rpm {r.name} OK")
    elif ch == "scoop":
        sf = next(pkg.glob("scoop/*.json"), None)
        if sf is None:
            print("::error::no scoop manifest"); sys.exit(1)
        data = json.loads(sf.read_text())
        for k in ("version", "bin"):
            if k not in data:
                print(f"::error::scoop manifest missing {k}"); sys.exit(1)
        print(f"[verify] scoop {sf.name} OK")
    elif ch == "chocolatey":
        import xml.etree.ElementTree as ET
        nuspec = next(pkg.glob("chocolatey/*.nuspec"), None)
        if nuspec is None:
            print("::error::no nuspec"); sys.exit(1)
        tree = ET.parse(nuspec)
        root_el = tree.getroot()
        ns_m = re.match(r"\{.*\}", root_el.tag)
        ns = ns_m.group(0) if ns_m else ""
        meta = root_el.find(f"{ns}metadata")
        for field in ("id", "version", "authors", "description"):
            if meta is None or meta.find(f"{ns}{field}") is None:
                print(f"::error::nuspec missing {field}"); sys.exit(1)
        print(f"[verify] chocolatey {nuspec.name} OK")
    else:
        print(f"::error::unknown channel {ch!r}"); sys.exit(1)

# Per-channel build shortcuts.
build-homebrew:
    just build-package homebrew

build-nix:
    just build-package nix

build-aur:
    just build-package aur

build-deb:
    just build-package deb

build-rpm:
    just build-package rpm

build-scoop:
    just build-package scoop

build-chocolatey:
    just build-package chocolatey

# Per-channel verify shortcuts.
verify-homebrew:
    just verify-package homebrew

verify-nix:
    just verify-package nix

verify-aur:
    just verify-package aur

verify-deb:
    just verify-package deb

verify-rpm:
    just verify-package rpm

verify-scoop:
    just verify-package scoop

verify-chocolatey:
    just verify-package chocolatey
