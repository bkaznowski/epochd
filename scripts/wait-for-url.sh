#!/usr/bin/env bash
# Waits until URL answers, for a server that has just been started in the background.
#
#   scripts/wait-for-url.sh URL PID [seconds]     30 seconds if not given
#
# It fails if that takes longer, or as soon as the process PID, which serves URL, has ended.
set -euo pipefail

url=$1 pid=$2 seconds=${3:-30}
end=$((SECONDS + seconds))
until curl -fsS --noproxy '*' --max-time 2 -o /dev/null "$url" 2>/dev/null; do
  if ! kill -0 "$pid" 2>/dev/null; then
    echo "the process that should serve $url has ended" >&2
    exit 1
  fi
  if [ "$SECONDS" -ge "$end" ]; then
    echo "$url did not answer within $seconds seconds" >&2
    exit 1
  fi
  sleep 0.2
done
