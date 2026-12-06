#!/bin/sh
# Release notes from the commit subjects since the previous release: new
# features, fixes and speedups, as Markdown. The release workflow runs it.
#   sh scripts/release-notes.sh v0.2.0 [commit]
# Subjects look like "✨ feat(ui): open the console from the browser".
set -eu
[ $# -ge 1 ] || { echo "usage: sh scripts/release-notes.sh <version> [commit]" >&2; exit 2; }
name=$1 to=${2:-HEAD}
prev=$(git tag --list 'v*' --merged "$to" --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | grep -vxF "$name" | head -n 1 || true)
range=$to
[ -z "$prev" ] || range="$prev..$to"

section() { # heading, commit types
  lines=$(git log --no-merges --format=%s "$range" | awk -v types="$2" '{
    s = $0
    sub(/^[^a-z]*/, "", s) # the gitmoji
    if (!match(s, /^[a-z]+(\([^)]*\))?!?: /)) next
    type = substr(s, 1, RLENGTH); sub(/[(!:].*/, "", type)
    msg = substr(s, RLENGTH + 1)
    if (type ~ ("^(" types ")$")) print "- " toupper(substr(msg, 1, 1)) substr(msg, 2)
  }')
  [ -z "$lines" ] || printf '## %s\n\n%s\n\n' "$1" "$lines"
}

if [ -z "$prev" ]; then
  printf 'The first numbered release of OpenRDS. From now on, installs follow releases unless they choose every change on main.\n\n'
fi
section "New" feat
section "Fixes" fix
section "Faster" perf
printf 'To update, open **Settings → Updates** in the console, or run the install command on the server again.'
if [ -n "$prev" ] && [ -n "${GITHUB_REPOSITORY:-}" ]; then
  printf '\n\nEvery change: %s/%s/compare/%s...%s' "${GITHUB_SERVER_URL:-https://github.com}" "$GITHUB_REPOSITORY" "$prev" "$name"
fi
printf '\n'
