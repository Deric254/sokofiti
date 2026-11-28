#!/usr/bin/env bash
# Starts real model runners with synthetic ONNX models and runs the Go<->ONNX live tests against them.
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
work="$(mktemp -d)"
pids=()
cleanup() {
  for p in "${pids[@]:-}"; do kill "$p" 2>/dev/null || true; done
  rm -rf "$work"
}
trap cleanup EXIT

python3 "$root/tools/modelrunner/make_test_models.py" "$work/full"
python3 "$root/tools/modelrunner/make_test_models.py" "$work/no-yolo" moire

start() { # <models dir> <port>
  MODELS_DIR="$1" PORT="$2" python3 "$root/tools/modelrunner/server.py" >"$work/runner-$2.log" 2>&1 &
  pids+=("$!")
}
ready() { # <port>
  for _ in $(seq 60); do
    curl -fs "http://127.0.0.1:$1/healthz" >/dev/null && return 0
    sleep 0.25
  done
  echo "model runner on port $1 never became ready:" >&2
  cat "$work/runner-$1.log" >&2
  return 1
}

start "$work/full" 18090
start "$work/no-yolo" 18091
ready 18090
ready 18091

cd "$root/backend"
TEST_RUNNER_URL=http://127.0.0.1:18090 TEST_RUNNER_URL_NO_YOLO=http://127.0.0.1:18091 \
  go test -count=1 -run Live -v ./internal/vision
