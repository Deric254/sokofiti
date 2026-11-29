#!/usr/bin/env bash
# The ONE required status check. Reads the results of every job and fails on:
#   - any failure or cancellation
#   - any skip that the change flags / event do not justify (a job that was supposed to run but did not)
# The release job is NOT checked here: it runs only after this gate, on a version tag.
# Inputs (environment): NEEDS (toJSON(needs)), EVENT, F_BACKEND, F_MOBILE, F_MODELRUNNER.
set -uo pipefail
needs=${NEEDS:?NEEDS json}; event=${EVENT:-}
res() { jq -r --arg j "$1" '.[$j].result // "missing"' <<<"$needs"; }
bad=0
check() { # job expected(true|false) why
  local r; r=$(res "$1")
  case "$r" in
    failure|cancelled) echo "FAIL  $1: $r"; bad=1 ;;
    missing)           echo "FAIL  $1: not part of the pipeline's needs"; bad=1 ;;
    skipped)           if [ "$2" = true ]; then echo "FAIL  $1: skipped, but $3"; bad=1; else echo "ok    $1: skipped ($3)"; fi ;;
    success)           echo "ok    $1" ;;
    *)                 echo "FAIL  $1: unknown result '$r'"; bad=1 ;;
  esac
}
nightly=false; { [ "$event" = schedule ] || [ "$event" = workflow_dispatch ]; } && nightly=true

check changes    true  "change detection must always run"
check guard      true  "the guard must always run"
check backend    "${F_BACKEND:-false}"     "backend changed or this event runs everything"
check mobile     "${F_MOBILE:-false}"      "mobile changed or this event runs everything"
check modelrunner "${F_MODELRUNNER:-false}" "the model runner's inputs changed or this event runs everything"
check smoke      "${F_BACKEND:-false}"     "backend changed or this event runs everything"
check restore    "$nightly"                "nightly and manual runs must run the backup/restore test"
exit $bad
