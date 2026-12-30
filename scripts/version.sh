#!/bin/bash
# The version of the checked-out commit: scripts/version.sh
# It starts at the VERSION file and goes up with every commit since that file last changed, by the commit's type:
#   feat                               0.2.3 -> 0.3.0
#   a "!" or a BREAKING CHANGE footer  0.2.3 -> 0.3.0, or 1.2.3 -> 2.0.0 from 1.0.0 on
#   docs, test, ci, style, chore       no change, because nothing that we ship is different (chore(deps) does count)
#   anything else (fix, perf ...)      0.2.3 -> 0.2.4
# Only the history decides, so a commit has one version wherever and whenever this runs. To choose a version yourself, such as
# 1.0.0, write it to VERSION. Needs the full history (fetch-depth: 0).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
[ "$(git rev-parse --is-shallow-repository)" = false ] || { echo "version.sh needs the full git history" >&2; exit 1; }
base=$(git log -1 --first-parent --format=%H -- VERSION)
[ -n "$base" ] || { echo "VERSION was never committed" >&2; exit 1; }
start=$(git show "$base:VERSION")
[[ "$start" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)$ ]] || { echo "VERSION must look like 1.2.3, not $start" >&2; exit 1; }
major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]} patch=${BASH_REMATCH[3]}
header='^([a-z]+)(\([^)]*\))?(!?): '
while read -r commit; do
  subject=$(git show -s --format=%s "$commit")
  type=other scope='' breaking=''
  if [[ "$subject" =~ $header ]]; then type=${BASH_REMATCH[1]} scope=${BASH_REMATCH[2]} breaking=${BASH_REMATCH[3]}; fi
  if git show -s --format=%b "$commit" | grep -Eq '^BREAKING[ -]CHANGE: '; then breaking='!'; fi
  if [ -n "$breaking" ] && [ "$major" -gt 0 ]; then major=$((major + 1)) minor=0 patch=0
  elif [ -n "$breaking" ] || [ "$type" = feat ]; then minor=$((minor + 1)) patch=0
  else
    case "$type$scope" in
      'chore(deps)') patch=$((patch + 1)) ;;
      docs* | test* | ci* | style* | chore*) ;;
      *) patch=$((patch + 1)) ;;
    esac
  fi
done < <(git rev-list --first-parent --reverse "$base..HEAD")
echo "$major.$minor.$patch"
