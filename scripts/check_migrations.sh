#!/usr/bin/env bash
# Applied migrations are history: on a pull request, existing files under backend/migrations may only be ADDED.
# Editing, renaming or deleting one changes what production already ran. (Risky statements inside NEW files are
# caught by the Go test TestEveryShippedMigrationIsSafeOrReviewed.)
#   check_migrations.sh <base>
set -euo pipefail
base=${1:-}
[ -n "$base" ] && git cat-file -e "$base^{commit}" 2>/dev/null || { echo "check_migrations: no base to compare (not a pull request): skipped"; exit 0; }
changed=$(git diff --name-status "$base...HEAD" -- backend/migrations | grep -E '^[MDR]' | grep -E '\.sql' || true)
if [ -n "$changed" ]; then
  echo "An applied migration was modified, renamed or deleted:" >&2
  echo "$changed" >&2
  echo "Fix: restore the file and put the change in a NEW migration (expand, then contract in a later release)." >&2
  exit 1
fi
echo "check_migrations: only additions"
