#!/usr/bin/env bash
# Verify that the codetracer-flow-recorder CLI complies with
# `Recorder-CLI-Conventions.md` (no silent skip — every assertion
# either passes or fails loudly):
#
#   * `--format` is absent from `--help` (CTFS-only — convention §4)
#   * `CODETRACER_FORMAT` is absent from `--help` (convention §5)
#   * `--out-dir` and `--version` are present in `--help` (§3)
#   * `--help` mentions `ct print` (the canonical conversion tool, §4)
#   * `CODETRACER_FLOW_RECORDER_OUT_DIR` /
#     `CODETRACER_FLOW_RECORDER_DISABLED` are referenced in source so
#     the env-var fallback (§5) cannot regress silently.
#
# Wire-up: see `Justfile` (`just lint` and `just test` both run this
# script).
#
# Usage: verify-cli-convention-no-silent-skip.sh [RECORDER-BINARY]
#
# Exit codes:
#   0  all assertions held
#   1  at least one assertion failed (the failing line is printed to
#      stderr and the script exits at the first failure for clarity)
#   2  more than one argument was given

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

# The binary to verify. A caller that has already built the recorder passes
# it as the first argument, and the script then runs no cargo command. The
# Justfile's recipes do this: a cargo build that refreshes
# target/debug/codetracer-flow-recorder deletes the old file first, and on
# Windows deleting an executable that the test suite ran seconds earlier can
# fail with "Access is denied" (os error 5), failing a run whose tests passed.
# Without an
# argument the script builds the debug binary itself (cargo build is a no-op
# when nothing has changed); --quiet keeps the output on the verification.
if [[ $# -gt 1 ]]; then
  echo "usage: $0 [RECORDER-BINARY]" >&2
  exit 2
fi
if [[ $# -eq 1 ]]; then
  BIN="$1"
else
  ( cd "${REPO_ROOT}" && cargo build --locked --quiet )
  BIN="${REPO_ROOT}/target/debug/codetracer-flow-recorder"
fi
if [[ ! -x "${BIN}" && -x "${BIN}.exe" ]]; then
  BIN="${BIN}.exe"
fi
if [[ ! -x "${BIN}" ]]; then
  echo "ERROR: recorder binary not found at ${BIN}" >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

assert_absent() {
  # assert_absent <needle> <haystack-description> <haystack>
  local needle="$1"
  local desc="$2"
  local haystack="$3"
  if grep -qF -- "${needle}" <<< "${haystack}"; then
    echo "FAIL: ${desc} must NOT contain '${needle}'" >&2
    echo "----- ${desc} -----" >&2
    echo "${haystack}" >&2
    echo "-------------------" >&2
    exit 1
  fi
  echo "ok: '${needle}' absent from ${desc}"
}

assert_present() {
  # assert_present <needle> <haystack-description> <haystack>
  local needle="$1"
  local desc="$2"
  local haystack="$3"
  if ! grep -qF -- "${needle}" <<< "${haystack}"; then
    echo "FAIL: ${desc} must contain '${needle}'" >&2
    echo "----- ${desc} -----" >&2
    echo "${haystack}" >&2
    echo "-------------------" >&2
    exit 1
  fi
  echo "ok: '${needle}' present in ${desc}"
}

# ---------------------------------------------------------------------------
# Top-level --help
# ---------------------------------------------------------------------------

TOP_HELP="$("${BIN}" --help)"

assert_absent "--format" "top-level --help" "${TOP_HELP}"
assert_absent "CODETRACER_FORMAT" "top-level --help" "${TOP_HELP}"
assert_present "--help" "top-level --help" "${TOP_HELP}"
assert_present "--version" "top-level --help" "${TOP_HELP}"
assert_present "ct print" "top-level --help" "${TOP_HELP}"

# ---------------------------------------------------------------------------
# `record` subcommand --help
# ---------------------------------------------------------------------------

RECORD_HELP="$("${BIN}" record --help)"

assert_absent "--format" "record --help" "${RECORD_HELP}"
assert_absent "CODETRACER_FORMAT" "record --help" "${RECORD_HELP}"
assert_present "--out-dir" "record --help" "${RECORD_HELP}"

# ---------------------------------------------------------------------------
# `replay` subcommand --help
# ---------------------------------------------------------------------------

REPLAY_HELP="$("${BIN}" replay --help)"

assert_absent "--format" "replay --help" "${REPLAY_HELP}"
assert_absent "CODETRACER_FORMAT" "replay --help" "${REPLAY_HELP}"
assert_present "--out-dir" "replay --help" "${REPLAY_HELP}"

# ---------------------------------------------------------------------------
# --version output
# ---------------------------------------------------------------------------

VERSION_OUT="$("${BIN}" --version)"
assert_present "codetracer-flow-recorder" "--version output" "${VERSION_OUT}"

# ---------------------------------------------------------------------------
# Source-level reference for the env-var fallback
# ---------------------------------------------------------------------------

# The recorder must reference CODETRACER_FLOW_RECORDER_OUT_DIR in
# source (otherwise the env-var fallback either doesn't exist or has
# been silently removed).  We grep recursively under src/.
if ! grep -rqF "CODETRACER_FLOW_RECORDER_OUT_DIR" "${REPO_ROOT}/src"; then
  echo "FAIL: CODETRACER_FLOW_RECORDER_OUT_DIR must be referenced in src/" >&2
  exit 1
fi
echo "ok: CODETRACER_FLOW_RECORDER_OUT_DIR referenced in src/"

if ! grep -rqF "CODETRACER_FLOW_RECORDER_DISABLED" "${REPO_ROOT}/src"; then
  echo "FAIL: CODETRACER_FLOW_RECORDER_DISABLED must be referenced in src/" >&2
  exit 1
fi
echo "ok: CODETRACER_FLOW_RECORDER_DISABLED referenced in src/"

echo "verify-cli-convention-no-silent-skip: all checks passed"
