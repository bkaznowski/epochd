#!/usr/bin/env bash
# Builds the /coverage/ part of the public site: a report for each module, the badge and an
# index. It needs the source the profiles were made from.
#
#   scripts/coverage-pages.sh <dir written by coverage.sh> <out-dir>
set -euo pipefail

[ $# -eq 2 ] || { echo "usage: coverage-pages.sh COVERAGE_DIR OUT_DIR" >&2; exit 2; }
mkdir -p "$2"
out=$(realpath "$1")
site=$(realpath "$2")
cd "$(dirname "$0")/.."

# Per-module HTML coverage reports (both modules' tests counted, excluded files left out).
go tool cover -html="$out/coverage-root.out" -o "$site/root.html"
# pkg/faketime is a separate module; go tool cover must run inside it.
(cd pkg/faketime && go tool cover -html="$out/coverage-faketime.out" -o "$site/faketime.html")

# Total for the badge: both modules combined, excluded files left out.
pct=$(cat "$out/coverage-total.txt")
pct_int="${pct%.*}"
if [ "${pct_int}" -ge 80 ]; then color="#44cc11"
elif [ "${pct_int}" -ge 60 ]; then color="#dfb317"
else color="#e05d44"
fi

# Write SVG badge (flat style, no external font service needed).
cat > "$site/badge.svg" << SVGEOF
<svg xmlns="http://www.w3.org/2000/svg" width="128" height="20" role="img" aria-label="coverage: ${pct}%">
  <title>coverage: ${pct}%</title>
  <linearGradient id="s" x2="0" y2="100%">
    <stop offset="0" stop-color="#bbb" stop-opacity=".1"/>
    <stop offset="1" stop-opacity=".1"/>
  </linearGradient>
  <clipPath id="r">
    <rect width="128" height="20" rx="3" fill="#fff"/>
  </clipPath>
  <g clip-path="url(#r)">
    <rect width="68" height="20" fill="#555"/>
    <rect x="68" width="60" height="20" fill="${color}"/>
    <rect width="128" height="20" fill="url(#s)"/>
  </g>
  <g fill="#fff" text-anchor="middle" font-family="DejaVu Sans,Verdana,Geneva,sans-serif" font-size="11">
    <text x="34" y="15" fill="#010101" fill-opacity=".3">coverage</text>
    <text x="34" y="14">coverage</text>
    <text x="98" y="15" fill="#010101" fill-opacity=".3">${pct}%</text>
    <text x="98" y="14">${pct}%</text>
  </g>
</svg>
SVGEOF

# Index page for the /coverage/ sub-path.
cat > "$site/index.html" << 'HTMLEOF'
<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width,initial-scale=1">
  <title>epochd — test coverage</title>
  <style>
    body { font-family: sans-serif; max-width: 600px; margin: 40px auto; padding: 0 16px; }
    a { color: #0366d6; }
  </style>
</head>
<body>
  <h1>Test coverage</h1>
  <ul>
    <li><a href="root.html">Root module (github.com/bkaznowski/epochd), including the packages pkg/faketime's tests exercise</a></li>
    <li><a href="faketime.html">pkg/faketime (github.com/bkaznowski/epochd/pkg/faketime)</a></li>
  </ul>
  <p><a href="../">← Back to docs</a></p>
</body>
</html>
HTMLEOF
