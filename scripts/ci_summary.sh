#!/usr/bin/env bash
# Write a step summary that names each failing step and the exact fix. Called from a final `if: failure()` step.
#   STEPS=<toJSON(steps)> ci_summary.sh <job title>
set -uo pipefail
out=${GITHUB_STEP_SUMMARY:-/dev/stdout}
steps=${STEPS:-{\}}
declare -A fix=(
  [gofmt]='Run `cd backend && gofmt -w .` and commit.'
  [vet]='Run `cd backend && go vet ./...` and fix what it reports.'
  [build]='Run `cd backend && go build ./...`: a command no longer compiles.'
  [unit]='Run `make test` with TEST_DATABASE_URL and TEST_REDIS_URL set. The failing test is named in the `backend-logs` artifact. A flaky test is a bug: fix it, never re-run until green.'
  [acid]='Run `make acid`. A failure here means an ACID guarantee broke (docs/ACID.md lists which test proves which one). Do not retry: find what changed in transactions, constraints or reducers.'
  [scale]='Run `cd backend && go test -run "DeckAtScale|SearchAtScale" ./internal/api` (no -race) and read the timing that failed.'
  [selftest]='Run `bash scripts/ci_selftest.sh`: the pipeline decision logic (change flags or gate) was edited wrongly.'
  [migrations]='An applied migration was edited. Restore it and put the change in a NEW migration file.'
  [workflows]='.github/workflows must contain only ci.yml. Fold any new workflow into ci.yml as a job.'
  [images]='Run `bash scripts/check_images.sh`. It names the image that is floating or no longer exists: pin a real version or replace it.'
  [compose]='Run `docker compose --profile analytics --profile models --profile later config -q` and fix the YAML or variable it names.'
  [actionlint]='Run actionlint 1.7.7 on .github/workflows/ci.yml and fix what it reports.'
  [mobile]='Run the failing step in mobile/packages/sokofiti_capture (analyze, test or the no-gallery check).'
  [models]='Run `make test-models` locally (see tools/modelrunner).'
  [stack]='The stack did not start. Open the `smoke-logs` artifact: compose-ps.txt shows which container stopped and its exit code; the container logs show why.'
  [smoke]='Run `make up && bash scripts/smoke.sh`. The failing step is printed in the log; the `smoke-logs` artifact has every container log.'
  [soak]='A smoke iteration failed under repetition: this is a real intermittent bug (concurrency or startup order), not a flaky runner. Read the failing iteration log.'
  [registry]='A registry no longer serves an image the stack pulls. Pin another version or replace the image.'
  [restore]='The backup/restore test failed: WAL archiving or recovery is broken. Run it locally with ACID_PG_BIN set and read the postgres log in its output.'
  [release]='The release build failed. Build the failing service image locally with `docker build --build-arg SERVICE=<name> backend`.'
)
failed=$(jq -r 'to_entries[] | select(.value.outcome == "failure") | .key' <<<"$steps" 2>/dev/null)
{
  echo "### ${1:-CI job} failed"
  if [ -z "$failed" ]; then echo "No step is marked failed (the job was cancelled or timed out)."; exit 0; fi
  for id in $failed; do echo "- **\`$id\`**: ${fix[$id]:-See the step log above.}"; done
} >>"$out"
