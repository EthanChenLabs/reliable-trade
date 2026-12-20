#!/usr/bin/env bash
# Print true when the supplied Git diff only changes known Markdown paths.
# Check whitespace and conflict markers in a docs-only diff.
set -euo pipefail

base=${1:?base revision required}
head=${2:-HEAD}
paths=$(mktemp)
trap 'rm -f "$paths"' EXIT

# Count both sides of a rename so moving code into docs still runs full CI.
git diff --no-renames --name-only -z "$base" "$head" -- > "$paths"
if [[ ! -s "$paths" ]]; then
  echo false
  exit 0
fi

while IFS= read -r -d '' path; do
  case "$path" in
    README.md|README.en.md|CHANGELOG.md|CONTRIBUTING.md|SECURITY.md|docs/*.md|deploy/k8s/README.md|tests/load/README.md|tests/load/drill-results.md) ;;
    *) echo false; exit 0 ;;
  esac
done < "$paths"

git diff --check "$base" "$head" -- >&2
echo true
