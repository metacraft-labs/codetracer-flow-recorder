#!/usr/bin/env bash
# `tests/verify-cli-convention-no-silent-skip.sh` must verify the recorder
# that Cargo actually built, wherever Cargo's target directory is, and must
# still fail when there is no recorder to run.
#
# The verifier used to build the recorder and then run it from a hard-coded
# `target/debug/` path. With `CARGO_TARGET_DIR` pointing outside the
# checkout (as on some CI runners) the build landed elsewhere, so the
# verifier stopped with "recorder binary not found", or, when an earlier
# local build had left a binary in `target/debug/`, verified that stale
# binary instead. This script pins both sides:
#
#   1. With an empty scratch `CARGO_TARGET_DIR`, the verifier exits 0, the
#      recorder is built into the scratch directory, and nothing is built
#      into the checkout's own `target/debug/`.
#   2. When cargo fails (a stand-in `cargo` first on PATH), the verifier
#      exits non-zero and prints no "all checks passed" line, whether the
#      build itself fails or only running the built recorder does.
#
# Case 1 builds the recorder from scratch, so it takes as long as a clean
# debug build. Wire-up: `just verify-cli-convention-target-dir`.
#
# Exit codes: 0 every assertion held; 1 an assertion failed (printed first).

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
VERIFIER="${SCRIPT_DIR}/verify-cli-convention-no-silent-skip.sh"
BIN_NAME="codetracer-flow-recorder"
PASS_LINE="verify-cli-convention-no-silent-skip: all checks passed"

SCRATCH="$(mktemp -d)"
trap 'rm -rf "${SCRATCH}"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# A fingerprint of the checkout's own debug binary: absent, or its mtime and
# size. The verifier must leave it exactly as it was.
checkout_bin_state() {
  local bin="${REPO_ROOT}/target/debug/${BIN_NAME}"
  if [[ -e "${bin}" ]]; then
    stat -c '%Y %s' "${bin}"
  else
    echo absent
  fi
}

# ---------------------------------------------------------------------------
# 1. A scratch CARGO_TARGET_DIR: the verifier runs what Cargo built there.
# ---------------------------------------------------------------------------

TARGET_DIR="${SCRATCH}/target"
mkdir -p "${TARGET_DIR}"
had_checkout_target=0
[[ -e "${REPO_ROOT}/target" ]] && had_checkout_target=1
before="$(checkout_bin_state)"

status=0
out="$(cd "${SCRATCH}" && CARGO_TARGET_DIR="${TARGET_DIR}" bash "${VERIFIER}" 2>&1)" || status=$?
if [[ "${status}" -ne 0 ]]; then
  echo "${out}" >&2
  fail "the verifier exited ${status} with CARGO_TARGET_DIR=${TARGET_DIR}; expected 0"
fi
grep -qxF -- "${PASS_LINE}" <<< "${out}" ||
  { echo "${out}" >&2; fail "the verifier exited 0 without '${PASS_LINE}'"; }
echo "ok: the verifier passes with an empty scratch CARGO_TARGET_DIR"

[[ -x "${TARGET_DIR}/debug/${BIN_NAME}" ]] ||
  fail "no recorder was built into CARGO_TARGET_DIR (${TARGET_DIR}/debug/${BIN_NAME})"
echo "ok: the recorder was built into CARGO_TARGET_DIR"

if [[ "${had_checkout_target}" -eq 0 && -e "${REPO_ROOT}/target" ]]; then
  fail "the verifier created ${REPO_ROOT}/target although CARGO_TARGET_DIR points elsewhere"
fi
after="$(checkout_bin_state)"
[[ "${before}" == "${after}" ]] ||
  fail "the verifier changed ${REPO_ROOT}/target/debug/${BIN_NAME} (${before} -> ${after})"
echo "ok: the checkout's own target/debug was left alone"

# ---------------------------------------------------------------------------
# 2. No recorder to run: the verifier fails loudly.
# ---------------------------------------------------------------------------

STUB_DIR="${SCRATCH}/stub-bin"
mkdir -p "${STUB_DIR}"

expect_failure() {
  # expect_failure <description> <stand-in cargo body>
  local desc="$1"
  printf '#!/usr/bin/env bash\n%s\n' "$2" > "${STUB_DIR}/cargo"
  chmod +x "${STUB_DIR}/cargo"
  local status=0 out
  out="$(cd "${SCRATCH}" && PATH="${STUB_DIR}:${PATH}" \
    CARGO_TARGET_DIR="${SCRATCH}/empty-target" bash "${VERIFIER}" 2>&1)" || status=$?
  if [[ "${status}" -eq 0 ]]; then
    echo "${out}" >&2
    fail "the verifier exited 0 when ${desc}"
  fi
  if grep -qF -- "${PASS_LINE}" <<< "${out}"; then
    echo "${out}" >&2
    fail "the verifier printed '${PASS_LINE}' when ${desc}"
  fi
  echo "ok: the verifier fails (exit ${status}) when ${desc}"
}

# The stand-in bodies are literal script text, expanded when the stand-in runs.
# shellcheck disable=SC2016
expect_failure "the build fails" \
  'echo "stand-in cargo: failing $1" >&2; exit 101'
# shellcheck disable=SC2016
expect_failure "the build succeeds but the recorder cannot be run" \
  'if [[ "$1" == build ]]; then exit 0; fi; echo "stand-in cargo: failing $1" >&2; exit 101'

echo "verify-cli-convention-target-dir: all checks passed"
