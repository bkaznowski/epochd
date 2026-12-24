#!/usr/bin/env bash
# Point the GitHub Action example in the docs at a release.
#
#   docs-version.sh VERSION [FILE]
set -euo pipefail

version=${1:?usage: docs-version.sh VERSION [FILE]}
file=${2:-$(dirname "$0")/../docs/cli.html}

if ! [[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "docs-version.sh: the version must look like v1.2.3, not $version" >&2
  exit 1
fi
# If the example moves or changes, fail, rather than leave an old version behind.
if ! grep -qE 'uses: bkaznowski/epochd@v[0-9]+\.[0-9]+\.[0-9]+' "$file"; then
  echo "docs-version.sh: no 'uses: bkaznowski/epochd@vX.Y.Z' in $file" >&2
  exit 1
fi
sed -i -E "s#(uses: bkaznowski/epochd@)v[0-9]+\.[0-9]+\.[0-9]+#\1${version}#" "$file"
