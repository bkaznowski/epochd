#!/usr/bin/env bash
# Merges and filters the Go coverage profiles of the repository's two modules.
#
#   scripts/coverage.sh <root-profile> <faketime-profile> <out-dir>
#
# The root module and pkg/faketime are separate modules, and each one's tests
# exercise the other's code: the faketime tests drive internal/inject, internal/procmem and
# internal/preload far harder than their own tests do. Run the faketime tests with
#
#   go test ./... -coverprofile=... -coverpkg=<the packages listed in FAKETIME_COVERPKG>
#
# and the root module's with ROOT_COVERPKG, so that code tested only from another package
# counts too. This script sums the counts of identical
# blocks from both profiles, drops the files listed in EXCLUDE below, and writes to
# <out-dir>:
#
#   coverage-merged.out      everything, for the totals
#   coverage-root.out        the part of it that belongs to the root module
#   coverage-faketime.out    the part that belongs to pkg/faketime
#   coverage-summary.md      per-package and least-covered-file tables
#   coverage-total.txt       the total percentage (one number), for the badge
#
# The profiles must be in -covermode=atomic or count.
set -euo pipefail

root_profile=${1:?root profile}
faketime_profile=${2:?pkg/faketime profile}
out=${3:?output directory}

# Packages (import paths) the pkg/faketime tests should measure, besides pkg/faketime
# itself. CI passes this list to -coverpkg.
FAKETIME_COVERPKG="github.com/bkaznowski/epochd/pkg/faketime,github.com/bkaznowski/epochd/internal/inject,github.com/bkaznowski/epochd/internal/procmem,github.com/bkaznowski/epochd/internal/preload,github.com/bkaznowski/epochd/internal/trampoline,github.com/bkaznowski/epochd/internal/vdso"
# The same for the root module's tests.
ROOT_COVERPKG="./cmd/...,./internal/...,./pkg/..."
case ${PRINT_COVERPKG:-} in
  root) echo "$ROOT_COVERPKG"; exit 0 ;;
  faketime) echo "$FAKETIME_COVERPKG"; exit 0 ;;
esac

for profile in "$root_profile" "$faketime_profile"; do
  if [ ! -s "$profile" ]; then
    echo "coverage.sh: no coverage profile in $profile" >&2
    exit 1
  fi
done

# Files that are not worth measuring. Each entry is a path substring matched against
# the file name in the profile; say why next to it.
EXCLUDE=(
  '/internal/agentpb/'              # protoc-generated gRPC stubs
  '/internal/trampoline/internal/'  # assembler used only to build the trampoline blob
  '/internal/elftest/'              # builds ELF files for other packages' tests; test support, not product
  '/internal/ptracetest/'           # decides whether a test is skipped; test support, not product
  '/test/targets/'                  # helper binaries the integration tests run
  '/test/ptrace-probe/'             # standalone diagnostic program for bug reports
  '/cmd/agent/main.go'              # flag parsing, signal handling and server wiring; run by the e2e job
  '/cmd/controller/main.go'         # same, for the controller
  '_generated.go'                   # generated tables
)

mkdir -p "$out"
pattern=$(printf '%s\n' "${EXCLUDE[@]}" | sed 's/[][\.*^$/]/\\&/g' | paste -sd'|' -)

merged="$out/coverage-merged.out"
{
  mode=$(head -n1 "$root_profile")
  echo "$mode"
  cat <(tail -n +2 "$root_profile") <(tail -n +2 "$faketime_profile") |
    grep -Ev -- "$pattern" |
    awk '{ k = $1 " " $2; if (!(k in c)) order[++n] = k; c[k] += $3 }
         END { for (i = 1; i <= n; i++) print order[i], c[order[i]] }'
} >"$merged"

# Split by module so `go tool cover -html` can run inside each.
{ head -n1 "$merged"; tail -n +2 "$merged" | grep -v '/pkg/faketime/' || true; } >"$out/coverage-root.out"
{ head -n1 "$merged"; tail -n +2 "$merged" | grep '/pkg/faketime/' || true; } >"$out/coverage-faketime.out"

prefix="github.com/bkaznowski/epochd/"
# One line per package ("P"), file ("F") and the total ("T"): kind, name, statements, covered.
stats=$(tail -n +2 "$merged" | awk -v prefix="$prefix" '
  {
    f = $1; sub(/:[0-9.,]+$/, "", f)
    sub("^" prefix, "", f)
    p = f; sub(/\/[^\/]*$/, "", p)
    n = $2; cov = ($3 > 0) ? n : 0
    ft[f] += n; fc[f] += cov
    pt[p] += n; pc[p] += cov
    tt += n; tc += cov
  }
  END {
    for (p in pt) print "P", p, pt[p], pc[p]
    for (f in ft) print "F", f, ft[f], fc[f]
    print "T", "total", tt, tc
  }')

echo "$stats" | awk '$1 == "T" { printf "%.1f\n", ($3 ? 100 * $4 / $3 : 0) }' >"$out/coverage-total.txt"
{
  echo "| Package | Statements | Covered |"
  echo "|---|---:|---:|"
  echo "$stats" | awk '$1 == "P"' | sort -k2,2 | awk '{ printf "| %s | %d | %.1f%% |\n", $2, $3, 100 * $4 / $3 }'
  echo "$stats" | awk '$1 == "T" { printf "| **total** | **%d** | **%.1f%%** |\n", $3, ($3 ? 100 * $4 / $3 : 0) }'
  echo ""
  echo "Least covered files (20 statements or more):"
  echo ""
  echo "| File | Statements | Covered |"
  echo "|---|---:|---:|"
  echo "$stats" | awk '$1 == "F" && $3 >= 20 { printf "%09.4f %s %d\n", 100 * $4 / $3, $2, $3 }' | sort -n | head -12 |
    awk '{ printf "| %s | %d | %.1f%% |\n", $2, $3, $1 + 0 }'
} >"$out/coverage-summary.md"
cat "$out/coverage-total.txt"
