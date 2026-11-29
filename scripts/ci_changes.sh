#!/usr/bin/env bash
# Decide which areas a change touches, from plain `git diff`: no third-party action.
#   ci_changes.sh <event> <base> <head>
# Writes backend / mobile / modelrunner (true|false) to $GITHUB_OUTPUT, or to stdout when it is unset.
# main, tags, nightly and manual runs force everything on: a skip is only ever justified by a pull request's diff.
# Any change to the pipeline itself (.github, scripts, Makefile) turns everything on too.
set -euo pipefail
event=${1:?event} base=${2:-} head=${3:-HEAD}
out=${GITHUB_OUTPUT:-/dev/stdout}

emit() { printf 'backend=%s\nmobile=%s\nmodelrunner=%s\nreason=%s\n' "$1" "$2" "$3" "$4" >>"$out"; }

if [ "$event" != "pull_request" ]; then
  emit true true true "$event runs everything"; exit 0
fi
if [ -z "$base" ] || ! git cat-file -e "$base^{commit}" 2>/dev/null; then
  emit true true true "base commit unavailable: running everything rather than guessing"; exit 0
fi

files=$(git diff --name-only "$base...$head")   # three dots: changes on this branch since it left base
[ -n "$files" ] || { emit false false false "empty diff"; exit 0; }

has() { printf '%s\n' "$files" | grep -Eq "$1"; }
b=false m=false r=false why=""
if has '^(\.github/|scripts/|Makefile$)'; then b=true m=true r=true why="pipeline or scripts changed"; fi
if has '^(backend/|infra/|docker-compose\.yml$|models/)'; then b=true; why="${why:+$why; }backend or infrastructure changed"; fi
if has '^mobile/'; then m=true; why="${why:+$why; }mobile changed"; fi
if has '^(tools/modelrunner/|models/|backend/)'; then r=true; why="${why:+$why; }model runner inputs changed"; fi
emit "$b" "$m" "$r" "${why:-docs or other files only}"
