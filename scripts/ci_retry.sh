#!/usr/bin/env bash
# Run a NETWORK command up to 3 times with a short backoff. Only for image pulls, module downloads and package
# installs. Never wrap a test in this: a flaky test is a bug to fix, not to retry until green.
set -uo pipefail
for attempt in 1 2 3; do
  "$@" && exit 0
  [ "$attempt" = 3 ] && break
  echo "ci_retry: attempt $attempt failed: $*; retrying" >&2
  sleep $((attempt * 5))
done
echo "ci_retry: gave up after 3 attempts: $*" >&2
exit 1
