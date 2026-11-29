#!/usr/bin/env bash
# Tests of the pipeline's own decision logic: change flags and the gate. A gate that wrongly passes is the worst
# way for CI to fail, so each wrong-pass case below must be refused. Runs in the guard job.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1
fails=0
t() { if "$@"; then :; else fails=$((fails + 1)); fi; }

# ---- change flags, against a scratch repository ----
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
git -C "$tmp" init -q -b main && git -C "$tmp" config user.email t@t && git -C "$tmp" config user.name t
mkdir -p "$tmp"/{backend/migrations,mobile,tools/modelrunner,docs,.github/workflows,scripts}
for f in backend/a.go mobile/a.dart tools/modelrunner/a.py docs/a.md .github/workflows/ci.yml scripts/a.sh Makefile; do echo x >"$tmp/$f"; done
git -C "$tmp" add -A && git -C "$tmp" commit -qm base
base=$(git -C "$tmp" rev-parse HEAD)
flags() { ( cd "$tmp" && GITHUB_OUTPUT=/dev/stdout bash "$OLDPWD/scripts/ci_changes.sh" "$@" ) | grep -E '^(backend|mobile|modelrunner)=' | tr '\n' ' '; }
case_pr() { # description expected files...
  local desc=$1 want=$2; shift 2
  git -C "$tmp" checkout -q -B pr "$base"
  for f in "$@"; do mkdir -p "$tmp/$(dirname "$f")"; echo y >>"$tmp/$f"; done
  git -C "$tmp" add -A && git -C "$tmp" commit -qm change
  local got; got=$(flags pull_request "$base" HEAD)
  if [ "$got" = "$want " ]; then echo "ok    $desc"; else echo "FAIL  $desc: got '$got' want '$want'"; return 1; fi
}
t case_pr "docs only runs nothing"                 "backend=false mobile=false modelrunner=false" docs/a.md
t case_pr "backend change runs backend + models"   "backend=true mobile=false modelrunner=true"   backend/a.go
t case_pr "mobile change runs only mobile"          "backend=false mobile=true modelrunner=false"  mobile/a.dart
t case_pr "model runner runs only itself"           "backend=false mobile=false modelrunner=true"  tools/modelrunner/a.py
t case_pr "pipeline change runs everything"         "backend=true mobile=true modelrunner=true"    .github/workflows/ci.yml
t case_pr "script change runs everything"           "backend=true mobile=true modelrunner=true"    scripts/a.sh
t case_pr "Makefile change runs everything"         "backend=true mobile=true modelrunner=true"    Makefile
for ev in push schedule workflow_dispatch; do
  got=$(flags "$ev" "" HEAD); [ "$got" = "backend=true mobile=true modelrunner=true " ] && echo "ok    $ev forces everything" || { echo "FAIL  $ev: '$got'"; fails=$((fails + 1)); }
done
got=$(flags pull_request deadbeefdeadbeefdeadbeefdeadbeefdeadbeef HEAD); [ "$got" = "backend=true mobile=true modelrunner=true " ] && echo "ok    unknown base runs everything" || { echo "FAIL  unknown base: '$got'"; fails=$((fails + 1)); }

# ---- the gate ----
gate() { # description expected(0|1) EVENT REF F_BACKEND F_MOBILE F_MODELRUNNER NEEDS_JSON
  local desc=$1 want=$2; shift 2
  if EVENT=$1 REF=$2 F_BACKEND=$3 F_MOBILE=$4 F_MODELRUNNER=$5 NEEDS=$6 bash scripts/ci_gate.sh >/dev/null 2>&1; then got=0; else got=1; fi
  if [ "$got" = "$want" ]; then echo "ok    gate: $desc"; else echo "FAIL  gate: $desc (exit $got, want $want)"; return 1; fi
}
j() { # changes guard backend mobile modelrunner smoke restore release
  printf '{"changes":{"result":"%s"},"guard":{"result":"%s"},"backend":{"result":"%s"},"mobile":{"result":"%s"},"modelrunner":{"result":"%s"},"smoke":{"result":"%s"},"restore":{"result":"%s"},"release":{"result":"%s"}}' "$@"
}
PRB=refs/pull/1/merge
t gate "docs-only PR, everything justified-skipped passes"  0 pull_request $PRB false false false "$(j success success skipped skipped skipped skipped skipped skipped)"
t gate "backend PR, all green passes"                       0 pull_request $PRB true false true  "$(j success success success skipped success success skipped skipped)"
t gate "a failed job fails"                                 1 pull_request $PRB true false true  "$(j success success failure skipped success skipped skipped skipped)"
t gate "a cancelled job fails"                              1 pull_request $PRB true false true  "$(j success success success skipped cancelled success skipped skipped)"
t gate "UNJUSTIFIED skip of backend fails"                  1 pull_request $PRB true false true  "$(j success success skipped skipped success skipped skipped skipped)"
t gate "UNJUSTIFIED skip of smoke fails"                    1 pull_request $PRB true false true  "$(j success success success skipped success skipped skipped skipped)"
t gate "guard skipped fails"                                1 pull_request $PRB false false false "$(j success skipped skipped skipped skipped skipped skipped skipped)"
t gate "main push: a skipped mobile job fails (main forces everything)" 1 push refs/heads/main true true true "$(j success success success skipped success success skipped skipped)"
t gate "main push, everything green (restore/release skipped legitimately)" 0 push refs/heads/main true true true "$(j success success success success success success skipped skipped)"
t gate "nightly must run the restore test"                  1 schedule refs/heads/main true true true "$(j success success success success success success skipped skipped)"
t gate "nightly all green passes"                           0 schedule refs/heads/main true true true "$(j success success success success success success success skipped)"
t gate "a tag push needs no release result here"            0 push refs/tags/v1.0.0 true true true "$(j success success success success success success skipped skipped)"
t gate "a job missing from needs fails"                     1 pull_request $PRB false false false '{"changes":{"result":"success"},"guard":{"result":"success"}}'
[ "$fails" = 0 ] && echo "ci_selftest: all passed" || { echo "ci_selftest: $fails failed" >&2; exit 1; }
