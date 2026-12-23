#!/usr/bin/env bash
# Build the faketimectl downloads for Linux from the source tree in SRC:
#
#   DIST/faketimectl_linux_ARCH.tar.gz   what people download
#   DIST/SHA256SUMS
#   DIST/image/ARCH/faketimectl          the same binaries, for Dockerfile.faketimectl
#
# The names carry no version, so that releases/latest/download/NAME always works.
#
#   build-faketimectl.sh DIST [SRC]
set -euo pipefail

usage="usage: build-faketimectl.sh DIST [SRC]"
mkdir -p "${1:?$usage}"
dist=$(cd "$1" && pwd)
src=$(cd "${2:-$(dirname "$0")/..}" && pwd)

for arch in amd64 arm64; do
  out="$dist/image/$arch"
  mkdir -p "$out"
  (cd "$src" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOWORK=off \
    go build -trimpath -ldflags="-s -w" -o "$out/faketimectl" ./cmd/faketimectl)
  tar -czf "$dist/faketimectl_linux_$arch.tar.gz" --owner=0 --group=0 \
    -C "$out" faketimectl -C "$src" LICENSE
done
(cd "$dist" && sha256sum faketimectl_linux_*.tar.gz > SHA256SUMS)
