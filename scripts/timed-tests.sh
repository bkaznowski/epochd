#!/bin/sh
# Runs the tests of pkg/faketime that measure speed. They fail if the machine is busy, or
# if the race detector or coverage slows them down, so they have to run by themselves, in
# a plain build.
#
#   scripts/timed-tests.sh           run them
#   scripts/timed-tests.sh pattern   print the pattern that matches them, for -skip
#
# Plain sh, as Alpine has no bash.
set -eu
tests="TestReliabilityTrackedForkExecIsFast TestReliabilityIdleTrackedProcessesCostLittle"
pattern="^($(echo "$tests" | tr ' ' '|'))\$"
if [ "${1:-}" = pattern ]; then
  echo "$pattern"
  exit
fi

cd "$(dirname "$0")/../pkg/faketime"
status=0
out=$(go test . -count=1 -timeout=5m -v -run "$pattern" 2>&1) || status=$?
echo "$out"
[ "$status" = 0 ] || exit "$status"
# go test also succeeds if a test was skipped, or has another name now.
for name in $tests; do
  echo "$out" | grep -q -- "^--- PASS: $name " || { echo "$name did not run" >&2; exit 1; }
done
