#!/usr/bin/env bash
# Repeats the tests that depend on timing, several copies at once and with the race
# detector, to find failures that a single run rarely shows.
#
#   scripts/stress.sh [seconds]     how long to repeat them for; 60 if not given
#
# A failure is a bug to find, not noise. The output of each failed run is kept in
# stress-failures/. It needs what the tests need: Linux on amd64 or arm64, and ptrace.
set -euo pipefail
cd "$(dirname "$0")/.."

# Some tests end programs by signals that dump core, such as that of Ctrl-\. Where a program
# like Ubuntu's apport collects the dumps, repeating them starts so many of it that the
# machine runs out of memory. A limit of 0 does not keep the kernel from starting it, 1 does.
prlimit --pid $$ --core=1:1

seconds=${1:-60}
failures=$PWD/stress-failures
mkdir -p "$failures"
# A test that finds ptrace is not permitted fails, instead of being skipped.
export EPOCHD_REQUIRE_PTRACE=1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# These measure speed, which means nothing on a machine this busy.
skip=$(sh scripts/timed-tests.sh pattern)

# Package directories, once for each copy to run.
packages=(pkg/faketime pkg/faketime pkg/faketime/experimental/sharedclock
  internal/inject internal/procmem internal/preload cmd/agent cmd/controller cmd/epochd)

# The tests to run of the packages where not all are about timing. epochd run follows
# processes with code of its own; the tests of epochd scan are slow, and do not.
declare -A only=([cmd/epochd]='^TestRun[A-Z]')

for dir in $(printf '%s\n' "${packages[@]}" | sort -u); do
  (cd "$dir" && go test -race -c -o "$tmp/${dir//\//-}.test" .)
done

# repeat DIR COPY: run the tests of DIR until the time is up, at least once.
repeat() {
  local dir=$1 name=${1//\//-} runs=0 failed=0
  local log=$tmp/$name.$2.log
  cd "$dir"
  while [ "$runs" = 0 ] || [ "$SECONDS" -lt "$end" ]; do
    runs=$((runs + 1))
    if ! "$tmp/$name.test" -test.run "${only[$dir]:-.}" -test.skip "$skip" -test.timeout 10m >"$log" 2>&1; then
      failed=$((failed + 1))
      cp "$log" "$failures/$name.$2.$runs.log"
    fi
  done
  echo "$dir, copy $2: $runs runs, $failed failed"
  [ "$failed" = 0 ]
}

# If memory runs out, the machine can be gone before anything is reported. So say what uses
# it while there is some left.
watch_memory() {
  local total available
  while sleep 2; do
    total=$(awk '/^MemTotal/ {print $2}' /proc/meminfo)
    available=$(awk '/^MemAvailable/ {print $2}' /proc/meminfo)
    if [ $((available * 4)) -lt "$total" ]; then
      echo "Low on memory: $((available / 1024)) of $((total / 1024)) MB left. The largest processes:"
      ps -eo rss,pid,ppid,etimes,args --sort=-rss | cut -c1-200 | head -12
      tail -qn 2 "$tmp"/*.log | cut -c1-200
    fi
  done
}
watch_memory &
watcher=$!
trap 'kill "$watcher" 2>/dev/null; rm -rf "$tmp"' EXIT

end=$((SECONDS + seconds))
pids=()
for i in "${!packages[@]}"; do
  repeat "${packages[$i]}" "$i" &
  pids+=("$!")
done
status=0
for pid in "${pids[@]}"; do
  wait "$pid" || status=1
done

if [ "$status" != 0 ]; then
  echo
  echo "What failed (the whole output is in stress-failures/):"
  grep -hE -- '--- FAIL|_test\.go:[0-9]+:|DATA RACE|^panic:' "$failures"/*.log | sort | uniq -c | sort -rn | head -40 || true
fi
exit "$status"
