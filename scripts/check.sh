#!/usr/bin/env bash
# Runs the checks to pass before pushing: lint, vet for the other platforms, and the
# tests of every module. `make check` runs it.
#
# It takes a minute or two, by running what does not depend on each other at the same
# time. CI also runs the tests with the race detector, on arm64, on Alpine and Debian,
# with the oldest supported Go, and on a Kubernetes cluster.
#
# The tests need Linux on amd64 or arm64, and ptrace. See CONTRIBUTING.md.
set -euo pipefail
cd "$(dirname "$0")/.."

if [ "$(go env GOOS)" != linux ]; then
  echo "make check needs Linux: see CONTRIBUTING.md for how to run the tests in Docker" >&2
  exit 1
fi
if ! command -v golangci-lint >/dev/null; then
  echo "golangci-lint is not installed: https://golangci-lint.run/docs/welcome/install/" >&2
  exit 1
fi

# A test that finds ptrace is not permitted fails, instead of being skipped.
export EPOCHD_REQUIRE_PTRACE=1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0
names=()
pids=()

# start NAME COMMAND...: run it in the background, with its output in a file.
start() {
  local name=$1
  shift
  (
    SECONDS=0
    status=0
    "$@" >"$tmp/$name.log" 2>&1 || status=$?
    echo "$SECONDS" >"$tmp/$name.time"
    exit "$status"
  ) &
  names+=("$name")
  pids+=("$!")
}

# finish: wait for everything started, and show the output of what failed.
finish() {
  local i name
  for i in "${!pids[@]}"; do
    name=${names[$i]}
    if wait "${pids[$i]}"; then
      echo "ok    $name ($(cat "$tmp/$name.time")s)"
    else
      failed=1
      echo "FAIL  $name"
      sed 's/^/      | /' "$tmp/$name.log"
    fi
  done
  names=()
  pids=()
}

# These fail if the machine is busy, so they run last and alone.
timed=$(sh scripts/timed-tests.sh pattern)

lint() {
  for module in . pkg/faketime pkg/faketime/examples/postgres; do
    (cd "$module" && golangci-lint run ./...) || return 1
  done
}
vet_faketime() { (cd pkg/faketime && GOOS=${1%/*} GOARCH=${1#*/} go vet ./...); }
root_arm64() { GOARCH=arm64 go vet ./...; }
root_tests() { go test ./... -count=1 -timeout=10m; }
# Every package of the module but the root one, which is run in parts.
faketime_rest() { (cd pkg/faketime && go list ./... | grep -v 'pkg/faketime$' | xargs go test -count=1); }
postgres_example() { (cd pkg/faketime/examples/postgres && go test ./... -count=1); }
faketime() { (cd pkg/faketime && "$tmp/faketime.test" -test.timeout=10m "$@"); }

# Compile first, so that everything after it only has to run.
(cd pkg/faketime && go test -c -o "$tmp/faketime.test" .)

start lint lint
for target in darwin/arm64 windows/amd64 linux/arm64 linux/riscv64; do
  start "vet-faketime-${target/\//-}" vet_faketime "$target"
done
start vet-arm64 root_arm64
finish

# Every test of the package is in exactly one of the parts.
(cd pkg/faketime && "$tmp/faketime.test" -test.list '.*') | grep -E '^(Test|Example|Fuzz)' | grep -vE "$timed" >"$tmp/tests"
start tests-root root_tests
start tests-faketime-rest faketime_rest
if command -v postgres >/dev/null || compgen -G '/usr/lib/postgresql/*/bin/postgres' >/dev/null; then
  start tests-postgres-example postgres_example
else
  echo "note  PostgreSQL is not installed, so its example is left to CI"
fi
for part in 0 1 2; do
  pattern=$(awk -v part="$part" 'NR % 3 == part' "$tmp/tests" | paste -sd'|' -)
  start "tests-faketime-$((part + 1))" faketime -test.run "^($pattern)\$"
done
finish

start tests-faketime-timed faketime -test.run "$timed"
finish

if [ "$failed" = 0 ]; then echo "All checks passed."; else echo "Some checks failed."; fi
exit "$failed"
