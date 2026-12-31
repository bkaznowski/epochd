#!/usr/bin/env bash
# What the GitHub Action in action.yml runs: download epochd, run its scan, and put
# the report in the job's summary. The SCAN_ variables are the action's inputs.
#
# SCAN_EPOCHD names an epochd to use instead of downloading one. CI sets it, to
# test the action with the code of a pull request.
set -euo pipefail

error() {
  echo "::error::$*"
  exit 1
}

[ "$(uname -s)" = Linux ] || error "epochd scan needs a Linux runner, such as ubuntu-latest"
[ -n "${SCAN_COMMAND// /}" ] || error "the command input is empty"

tmp=$(mktemp -d "${RUNNER_TEMP:-/tmp}/epochd-XXXXXX")
trap 'rm -rf "$tmp"' EXIT

bin=${SCAN_EPOCHD:-}
if [ -z "$bin" ]; then
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64) arch=arm64 ;;
    *) error "there is no epochd for $(uname -m)" ;;
  esac
  version=${SCAN_VERSION:-}
  if [ -z "$version" ] && [[ "${SCAN_REF:-}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    version=$SCAN_REF
  fi
  releases=https://github.com/bkaznowski/epochd/releases
  case "$version" in
    "" | latest)
      # Look up which release is the latest once, and download both files from that one.
      # Asked again for the second file, the answer changes if a release comes out just then.
      from=$(curl -fsS --retry 3 -o /dev/null -w '%{redirect_url}' "$releases/latest/download/SHA256SUMS") || from=
      from=${from%/SHA256SUMS}
      [[ "$from" == "$releases"/download/v* ]] || error "cannot find the latest release at $releases"
      ;;
    *) from=$releases/download/$version ;;
  esac
  curl -fsSL --retry 3 -o "$tmp/SHA256SUMS" "$from/SHA256SUMS" || error "cannot download $from/SHA256SUMS"
  file=epochd_linux_$arch.tar.gz
  curl -fsSL --retry 3 -o "$tmp/$file" "$from/$file" || error "cannot download $from/$file"
  (cd "$tmp" && grep " $file\$" SHA256SUMS | sha256sum --check --quiet) || error "the checksum of $file is wrong"
  tar -xzf "$tmp/$file" -C "$tmp" epochd
  bin=$tmp/epochd
fi
"$bin" version

flags=()
for date in ${SCAN_AT:-}; do flags+=("--at=$date"); done
[ -z "${SCAN_ONLY:-}" ] || flags+=("--only=$SCAN_ONLY")
[ -z "${SCAN_WITHIN:-}" ] || flags+=("--within=$SCAN_WITHIN")
[ "${SCAN_QUICK:-false}" != true ] || flags+=(--quick)
[ -z "${SCAN_TIMEZONE:-}" ] || export TZ=$SCAN_TIMEZONE

# A YAML block ends with a newline. More lines than one would be ignored, so refuse them.
command=${SCAN_COMMAND%"${SCAN_COMMAND##*[![:space:]]}"}
[[ "$command" != *$'\n'* ]] || error "the command input must be one line. To run several commands, use a script"
# So would be what comes after the first of several commands on one line. Look for that
# outside of quotes and $(...), and not at the & of a redirection such as 2>&1.
code=$(sed -E "s/\\\\.|'[^']*'|\"([^\"\\\\]|\\\\.)*\"/_/g; s/\\$\([^()]*\)|\`[^\`]*\`//g; s/(^|[[:space:]])#.*//; s/[<>]&|&>//g; s/[;[:space:]]+\$//" <<<"$command")
[[ "$code" != *[\&\;]* && "$code" != *"||"* ]] ||
  error "the command input must be one command, as only the first would be scanned. To run several, use a script, or sh -c '...'"
fail=${SCAN_FAIL:-true}
unset "${!SCAN_@}" # the command does not need them
mkdir "$tmp/github"
export EPOCHD_SCAN_GITHUB=$tmp/github # see scanresult.go; older versions ignore it

# The shell splits the command into words, so quotes in it work. With pipefail, a pipe after
# the command does not hide that the scan failed.
status=0
bash -o pipefail -c 'bin=$1; shift; exec "$bin" scan "$@" -- '"$command" scan "$bin" "${flags[@]}" 2>&1 | tee "$tmp/report" || status=$?

if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  {
    if [ -s "$tmp/github/summary.md" ]; then
      cat "$tmp/github/summary.md"
    else
      echo "### Time bomb scan"
    fi
    echo "<details$([ -s "$tmp/github/summary.md" ] || echo " open")><summary>Full report</summary>"
    echo "<pre>"
    head -c 500000 "$tmp/report" | sed 's/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'
    echo "</pre>"
    echo "</details>"
    echo ""
  } >>"$GITHUB_STEP_SUMMARY"
fi

# scan exits with 1 both for a time bomb and if it could not do its work.
# With --within, it exits with 0 if all it found is far away.
found=false
if grep -qE '^Failed at [0-9]+ of [0-9]+ dates' "$tmp/report"; then
  found=true
elif [ "$status" != 0 ]; then
  error "the scan did not finish; see its output above"
fi
[ -z "${GITHUB_OUTPUT:-}" ] || echo "found=$found" >>"$GITHUB_OUTPUT"

if [ "$found" = true ]; then
  level=error
  [ "$fail" != false ] && [ "$status" != 0 ] || level=warning
  if [ -s "$tmp/github/annotations" ]; then
    while IFS=$'\t' read -r when message; do
      [ "$when" = near ] && kind=$level || kind=warning
      echo "::$kind title=Time bomb::$message"
    done <"$tmp/github/annotations"
    [ "$fail" = false ] || exit "$status"
    exit 0
  fi
  # From here on, for a version without those files.
  starts=$(sed -nE 's/^  \S+ +(works at .*, fails at .*)$/\1/p' "$tmp/report")
  if [ -n "$starts" ]; then
    while read -r line; do
      case "$line" in
        *"(later than --within)") echo "::warning title=Time bomb::$line" ;;
        *) echo "::$level title=Time bomb::$line" ;;
      esac
    done <<<"$starts"
  else
    echo "::$level title=Time bomb::$(grep -E '^Failed at' "$tmp/report")"
  fi
  [ "$fail" = false ] || exit "$status"
fi
