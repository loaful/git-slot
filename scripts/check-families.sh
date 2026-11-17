#!/usr/bin/env bash
# check-families.sh: the contract's test families each name real tests, and
# every one of those tests runs and passes.
#
# A family is a token of the goal contract's test regex
# `Test.*(Plain|Submodule|...)`. `go test -run` with a regex that matches no
# test exits 0, so a renamed or deleted family would pass the contract
# silently. This script fails when a token matches no test in
# `go test -list`, and when any listed test of a family has no
# `--- PASS` line in the verbose run (failed, skipped, or never ran).
#
# Usage: scripts/check-families.sh   (from anywhere; ~2 min, it runs -race)
set -uo pipefail

FAMILIES=(Plain Submodule Anchor Rollback Park Squash Discard Lock Detached Hook Stdout ForbiddenArgv)

cd "$(dirname "$0")/.." || exit 2
regex="Test.*($(IFS='|'; echo "${FAMILIES[*]}"))"

if ! listed="$(go test -list '^Test' ./... 2>&1)"; then
  echo "$listed" >&2
  echo "check-families: go test -list failed" >&2
  exit 1
fi
verbose="$(go test -race -count=1 -v -run "$regex" ./... 2>&1)"
status=$?

fails=0
for f in "${FAMILIES[@]}"; do
  tests="$(grep -E "^Test[A-Za-z0-9_]*$f" <<<"$listed" | sort -u)"
  if [[ -z "$tests" ]]; then
    echo "FAIL [$f] no test name matches Test.*$f" >&2
    fails=$((fails + 1))
    continue
  fi
  n=0 missed=0
  while read -r t; do
    n=$((n + 1))
    if ! grep -qE -- "^--- PASS: $t \(" <<<"$verbose"; then
      echo "FAIL [$f] $t has no PASS line (failed, skipped, or did not run)" >&2
      missed=$((missed + 1))
    fi
  done <<<"$tests"
  fails=$((fails + missed))
  [[ $missed -eq 0 ]] && echo "ok   [$f] $n test(s) passed"
done

if [[ $status -ne 0 && $fails -eq 0 ]]; then
  grep -E -- "^(--- FAIL|FAIL|panic)" <<<"$verbose" >&2
  echo "check-families: the family run failed outside the listed tests" >&2
  exit 1
fi
if [[ $fails -gt 0 ]]; then
  echo "check-families: $fails failure(s)" >&2
  exit 1
fi
echo "check-families: PASS (${#FAMILIES[@]} families)"
