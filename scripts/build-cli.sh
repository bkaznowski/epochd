#!/usr/bin/env bash
# Build the epochd downloads for Linux from the source tree in SRC:
#
#   DIST/epochd_linux_ARCH.tar.gz   what people download
#   DIST/SHA256SUMS
#   DIST/image/ARCH/epochd          the same binaries, for Dockerfile.cli
#
# The names carry no version, so that releases/latest/download/NAME always works.
#
#   build-cli.sh DIST [SRC]
set -euo pipefail

usage="usage: build-cli.sh DIST [SRC]"
mkdir -p "${1:?$usage}"
dist=$(cd "$1" && pwd)
src=$(cd "${2:-$(dirname "$0")/..}" && pwd)

for arch in amd64 arm64; do
  out="$dist/image/$arch"
  mkdir -p "$out"
  (cd "$src" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOWORK=off \
    go build -trimpath -ldflags="-s -w" -o "$out/epochd" ./cmd/epochd)
  tar -czf "$dist/epochd_linux_$arch.tar.gz" --owner=0 --group=0 \
    -C "$out" epochd -C "$src" LICENSE
done
(cd "$dist" && sha256sum epochd_linux_*.tar.gz > SHA256SUMS)
