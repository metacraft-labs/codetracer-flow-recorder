#!/usr/bin/env bash
# Verify that the Repro test edges key every runtime fixture file, so that
# `repro test` re-runs the tests a changed fixture affects, as `just test`
# does (Repo-Requirements §2.8.1: the two surfaces run the same tests).
#
# The tests read `tests/` and `test-programs/` at run time, so Cargo's
# depfile does not name those files. An `extraInputs` entry that is a
# directory is keyed by its identity as a directory, not by the bytes of the
# files beneath it, so declaring only the two roots lets a warm cache report
# a changed fixture's test as up to date. Every regular file under the roots
# must therefore be a declared input of each edge that runs or builds the
# tests, and the declared set must follow the directory membership.
#
# The script asks the engine for each edge's planned inputs
# (`repro graph --view=inputs`) and compares them with an independent
# filesystem census of the roots:
#
#   1. every regular file under `tests/` and `test-programs/` is an input of
#      cargo-test-build, cargo-test-run and verify-cli-convention;
#   2. a file added under `test-programs/cadence/` becomes an input of all
#      three on the next plan, with nothing cleared or forced;
#   3. once removed, it is no longer an input.
#
# The added file is removed on exit, whatever the outcome.
#
# Usage: bash tests/verify-repro-fixture-inputs.sh
#   REPRO        the repro CLI (default: `repro` on PATH)
#   REPRO_ARGS   extra arguments for `repro graph`
#                (default: --tool-provisioning=path)
#
# Exit codes: 0 all assertions held; 1 an assertion failed; 2 setup failed.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd -P)"
cd "${REPO_ROOT}"

REPRO="${REPRO:-repro}"
read -r -a REPRO_ARGS <<<"${REPRO_ARGS:---tool-provisioning=path}"

ROOTS=(tests test-programs)
# verify-cli-convention runs only where the recipe declares it (not Windows).
ACTIONS=(
  codetracer-flow-recorder.cargo-test-build
  codetracer-flow-recorder.cargo-test-run
  codetracer-flow-recorder.verify-cli-convention
)
ADDED="test-programs/cadence/zz_repro_membership_probe.cdc"

for tool in "${REPRO}" jq find sort comm; do
  if ! command -v "${tool}" >/dev/null 2>&1; then
    echo "SETUP: ${tool} not found on PATH" >&2
    exit 2
  fi
done
if [[ -e "${ADDED}" ]]; then
  echo "SETUP: ${ADDED} already exists; remove it first" >&2
  exit 2
fi

WORK="$(mktemp -d)"
cleanup() {
  rm -f "${REPO_ROOT}/${ADDED}"
  rm -rf "${WORK}"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# census <out>: every regular file under the roots, as sorted absolute paths.
census() {
  local root
  for root in "${ROOTS[@]}"; do
    find "${REPO_ROOT}/${root}" -type f -print
  done | LC_ALL=C sort -u >"$1"
}

# planned_inputs <step> <action>: the action's planned inputs, sorted.
planned_inputs() {
  local step="$1" action="$2" out="${WORK}/$1.$2"
  if ! "${REPRO}" graph --view=inputs --json "${REPRO_ARGS[@]}" '.#test' "${action}" \
      >"${out}.json" 2>"${out}.err"; then
    tail -n 20 "${out}.err" >&2
    echo "SETUP: ${step}: repro graph failed for ${action}" >&2
    exit 2
  fi
  jq -r '.inputs[]' "${out}.json" | LC_ALL=C sort -u >"${out}.inputs"
  echo "${out}.inputs"
}

# check_step <step>: every file of the census is an input of every action,
# and no input under the roots names a file the census does not have.
check_step() {
  local step="$1" action inputs missing stale
  census "${WORK}/${step}.census"
  for action in "${ACTIONS[@]}"; do
    inputs="$(planned_inputs "${step}" "${action}")"
    missing="$(LC_ALL=C comm -23 "${WORK}/${step}.census" "${inputs}")"
    if [[ -n "${missing}" ]]; then
      echo "${missing}" | head -n 10 >&2
      fail "${step}: ${action} does not declare $(echo "${missing}" | wc -l) fixture file(s) above"
    fi
    stale="$(while read -r path; do
      case "${path}" in
        "${REPO_ROOT}/tests"/* | "${REPO_ROOT}/test-programs"/*)
          [[ -f "${path}" ]] || echo "${path}" ;;
      esac
    done <"${inputs}")"
    if [[ -n "${stale}" ]]; then
      echo "${stale}" | head -n 10 >&2
      fail "${step}: ${action} declares fixture path(s) that no longer exist"
    fi
    echo "${step}: ${action}: $(wc -l <"${WORK}/${step}.census") fixture file(s) declared" >&2
  done
}

# 1. The current tree.
check_step baseline

# 2. Add a fixture file; the next plan must declare it.
printf '// Added by tests/verify-repro-fixture-inputs.sh; removed when it exits.\naccess(all) fun main(): Int {\n    return 0\n}\n' \
  >"${REPO_ROOT}/${ADDED}"
check_step added
for action in "${ACTIONS[@]}"; do
  grep -qxF "${REPO_ROOT}/${ADDED}" "${WORK}/added.${action}.inputs" ||
    fail "added: ${action} does not declare ${ADDED}"
done

# 3. Remove it; the next plan must drop it.
rm -f "${REPO_ROOT}/${ADDED}"
check_step removed
for action in "${ACTIONS[@]}"; do
  if grep -qxF "${REPO_ROOT}/${ADDED}" "${WORK}/removed.${action}.inputs"; then
    fail "removed: ${action} still declares ${ADDED}"
  fi
done

echo "OK: the Repro test edges declare every fixture file and follow fixture membership"
