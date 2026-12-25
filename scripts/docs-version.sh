#!/usr/bin/env bash
# Point the GitHub Action examples in the docs and the README at a release.
#
#   docs-version.sh VERSION [FILE...]
set -euo pipefail

version=${1:?usage: docs-version.sh VERSION [FILE...]}
shift
if [ $# -eq 0 ]; then
  root=$(dirname "$0")/..
  set -- "$root/docs/cli.html" "$root/README.md"
fi

if ! [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "docs-version.sh: the version must look like v1.2.3, not $version" >&2
  exit 1
fi
# If an example moves or changes, fail, rather than leave an old version behind.
for file; do
  if ! grep -qE 'uses: bkaznowski/epochd@v[0-9]+\.[0-9]+\.[0-9]+' "$file"; then
    echo "docs-version.sh: no 'uses: bkaznowski/epochd@vX.Y.Z' in $file" >&2
    exit 1
  fi
done
for file; do
  sed -i -E "s#(uses: bkaznowski/epochd@)v[0-9]+\.[0-9]+\.[0-9]+#\1${version}#" "$file"
done
