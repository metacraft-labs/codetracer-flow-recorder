#!/usr/bin/env bash
# Summarise a test run as one line a reader (or a log search) can find:
#
#   TEST-COUNTS: executed=N passed=N failed=N skipped=N
#
# It recognises two summary formats:
#
#   * cargo's libtest summary, once per test binary:
#       test result: ok. 33 passed; 0 failed; 2 ignored; 0 measured; ...
#     (https://doc.rust-lang.org/cargo/commands/cargo-test.html). `ignored`
#     tests are counted as skipped.
#   * Mocha's summary, which the WebdriverIO spec reporter prints per spec
#     file, optionally behind a `[browser ...]` prefix:
#       7 passing (19s) / 1 failing / 2 pending / 2 skipped
#     (https://mochajs.org/#reporters, https://webdriver.io/docs/spec-reporter).
#
# `executed` is passed + failed. A test that skips itself at run time and then
# returns passes, so it is counted as passed; the tests in this repository turn
# such a skip into a failure in CI instead (see tests/common/mod.rs).
#
# Usage:
#   test-counts.sh run [--log FILE] -- COMMAND [ARGS...]
#       Runs COMMAND with stderr merged into stdout, streams its output
#       unchanged, and exits with COMMAND's exit status. Without --log it then
#       prints the TEST-COUNTS line for that output. With --log it appends the
#       output to FILE instead, for a later `count` over several runs.
#   test-counts.sh count FILE...
#       Prints one TEST-COUNTS line summed over the FILEs. A missing FILE
#       (its test step never ran) contributes nothing.
#
# The counter never decides a run's outcome: `run` returns the command's own
# status whatever the counting does, and `count` exits 0 unless misused. It
# uses only bash builtins, because some CI step shells have no coreutils on
# PATH.

set -uo pipefail

passed=0
failed=0
skipped=0
summaries=0

cargo_re='test result: [A-Za-z]+\. ([0-9]+) passed; ([0-9]+) failed; ([0-9]+) ignored'
mocha_re='(^|[] ])([0-9]+) (passing|failing|pending|skipped)( \([^)]*\))?[[:space:]]*$'
# Colour escape sequences, which reporters emit even into a pipe when forced.
ansi_re=$'\e\\[[0-9;]*m'

# Fold one line of test output into the running totals.
count_line() {
  local line=${1%$'\r'}
  while [[ $line =~ $ansi_re ]]; do
    line=${line/"${BASH_REMATCH[0]}"/}
  done
  if [[ $line =~ $cargo_re ]]; then
    passed=$((passed + BASH_REMATCH[1]))
    failed=$((failed + BASH_REMATCH[2]))
    skipped=$((skipped + BASH_REMATCH[3]))
    summaries=$((summaries + 1))
  elif [[ $line =~ $mocha_re ]]; then
    case ${BASH_REMATCH[3]} in
      passing) passed=$((passed + BASH_REMATCH[2])) ;;
      failing) failed=$((failed + BASH_REMATCH[2])) ;;
      *) skipped=$((skipped + BASH_REMATCH[2])) ;;
    esac
    summaries=$((summaries + 1))
  fi
}

print_counts() {
  echo "TEST-COUNTS: executed=$((passed + failed)) passed=${passed} failed=${failed} skipped=${skipped}"
  if [[ $summaries -eq 0 ]]; then
    echo "test-counts: no test summary line found in the output" >&2
  fi
}

usage() {
  echo "usage: $0 run [--log FILE] -- COMMAND [ARGS...] | $0 count FILE..." >&2
  exit 2
}

[[ $# -ge 1 ]] || usage
mode=$1
shift

case $mode in
  run)
    log=""
    if [[ ${1:-} == --log ]]; then
      [[ $# -ge 2 ]] || usage
      log=$2
      shift 2
    fi
    [[ ${1:-} == -- ]] || usage
    shift
    [[ $# -ge 1 ]] || usage
    # The counting side of the pipe runs in a subshell, so it prints its own
    # line when the command's output ends. PIPESTATUS[0] is the command's
    # status regardless of what the reader did.
    "$@" 2>&1 | {
      if [[ -n $log ]]; then
        while IFS= read -r line || [[ -n $line ]]; do
          printf '%s\n' "$line"
          printf '%s\n' "$line" >>"$log"
        done
      else
        while IFS= read -r line || [[ -n $line ]]; do
          printf '%s\n' "$line"
          count_line "$line"
        done
        print_counts
      fi
    }
    exit "${PIPESTATUS[0]}"
    ;;
  count)
    [[ $# -ge 1 ]] || usage
    for file in "$@"; do
      if [[ ! -r $file ]]; then
        echo "test-counts: $file does not exist; its test step did not run" >&2
        continue
      fi
      while IFS= read -r line || [[ -n $line ]]; do
        count_line "$line"
      done <"$file"
    done
    print_counts
    ;;
  *)
    usage
    ;;
esac
