#!/usr/bin/env bash
# Rebuilds internal/preload/libepochd_preload_{amd64,arm64}.so, the libraries embedded by
# internal/preload, and libepochd_preload.sha256, by which a test tells that they are current.
# Run after editing epochd_preload.c or the Dockerfile and commit the results, the same way
# internal/trampoline/trampoline_*.bin are committed, so `go build` needs no C toolchain.
#
# Before exporting it, the finished library is loaded into a real glibc system and
# a real musl (Alpine) system; the build fails if either does not see it work.
set -euo pipefail
cd "$(dirname "$0")"
docker build --target verify-glibc --progress=plain .
docker build --target verify-musl --progress=plain .
docker build --target artifact --output type=local,dest=.. .
echo "wrote $(cd .. && pwd)/libepochd_preload_{amd64,arm64}.so"
