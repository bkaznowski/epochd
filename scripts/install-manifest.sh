#!/usr/bin/env bash
# Print the install manifest for a release: the manifests in one file, in the
# order they must be applied, with the images pinned to that version.
#
#   install-manifest.sh VERSION [DEPLOY_DIR]
set -euo pipefail

version=${1:?usage: install-manifest.sh VERSION [DEPLOY_DIR]}
dir=${2:-$(dirname "$0")/../deploy}

out=$(
  for f in rbac.yaml daemonset.yaml controller-deployment.yaml; do
    echo "---"
    # set -e does not reach inside $(...), so a missing file has to be noticed here.
    sed -E "s#(image: ghcr\.io/bkaznowski/epochd-(agent|controller)):latest\$#\1:${version}#" "$dir/$f" || exit 1
  done
)

# A manifest that changed how it names its image must not ship unpinned.
pinned=$(grep -cE "image: ghcr\.io/bkaznowski/epochd-(agent|controller):${version//./\\.}\$" <<<"$out" || true)
if [ "$pinned" != 2 ] || grep -qE 'image:.*:latest' <<<"$out"; then
  echo "install-manifest.sh: expected the agent and controller images pinned to $version" >&2
  exit 1
fi

printf '# epochd %s. Before the pods can start, create the epochd-auth Secret:\n' "$version"
printf '# https://bkaznowski.github.io/epochd/epochd.html#install\n%s\n' "$out"
