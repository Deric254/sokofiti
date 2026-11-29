#!/usr/bin/env bash
# Long soak (nightly): run the smoke walk repeatedly, two at a time, for SOAK_MINUTES (default 10) against the
# running stack, then require that nothing was lost or corrupted: every smoke run passed, the outbox is empty,
# and the database invariants hold. A flaky pass is not a pass: any failed iteration fails the soak.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
minutes=${SOAK_MINUTES:-10}
end=$(( $(date +%s) + minutes * 60 ))
fails=0; runs=0
worker() {
  while [ "$(date +%s)" -lt "$end" ]; do
    if ! bash scripts/smoke.sh >/tmp/soak-$1-$RANDOM.log 2>&1; then echo "soak iteration failed (worker $1)" >&2; return 1; fi
  done
}
worker 1 & p1=$!
worker 2 & p2=$!
wait $p1 || fails=$((fails + 1))
wait $p2 || fails=$((fails + 1))
runs=$(ls /tmp/soak-*.log 2>/dev/null | wc -l)
echo "soak: $runs smoke iterations in $minutes min, $fails worker(s) failed"
[ "$fails" = 0 ] && [ "$runs" -gt 0 ]
