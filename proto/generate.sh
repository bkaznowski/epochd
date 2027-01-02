#!/usr/bin/env bash
# Regenerates internal/agentpb from proto/agent/v1/agent.proto, and agent.sha256 there, by
# which a test tells that it is current. Needs only Docker and network access to fetch the
# pinned generator plugins. Commit the result.
set -euo pipefail
cd "$(dirname "$0")"
docker build --target artifact --output type=local,dest=.. .
echo "regenerated $(cd .. && pwd)/internal/agentpb"
