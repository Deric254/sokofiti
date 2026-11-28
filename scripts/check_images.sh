#!/usr/bin/env bash
# Guards against the failure that broke CI when MinIO withdrew its images: an image that is floating
# (":latest" or no tag) or that no longer exists in its registry.
#
#   scripts/check_images.sh --static   no network: every image in docker-compose.yml and every Dockerfile
#                                      FROM line must carry a version tag or digest, and never "latest"
#   scripts/check_images.sh            static checks, then prove each image resolves in its registry
#                                      (needs docker; run by the `guard` workflow on every PR and nightly)
set -uo pipefail
cd "$(dirname "$0")/.."

mode=${1:-full}
case "$mode" in full|--static) ;; *) echo "usage: $0 [--static]" >&2; exit 2 ;; esac

images=$(
  { grep -hoE '(^|[[:space:]{,])image:[[:space:]]*["'"'"']?[^[:space:],}"'"'"']+' docker-compose.yml | sed -E 's/^[[:space:]{,]*image:[[:space:]]*//; s/["'"'"']//g'
    find . -name 'Dockerfile*' -not -path './node_modules/*' -print0 | xargs -0 grep -hiE '^FROM[[:space:]]' | sed -E 's/^[Ff][Rr][Oo][Mm][[:space:]]+(--platform=[^[:space:]]+[[:space:]]+)?//; s/[[:space:]]+[Aa][Ss][[:space:]].*$//; s/[[:space:]].*$//'
  } | grep -v '^scratch$' | sort -u
)
[ -n "$images" ] || { echo "check_images: found no images; the script is out of date with the repo layout" >&2; exit 1; }

bad=0
for img in $images; do
  case "$img" in
    *'$'*) continue ;;                                   # build-arg or variable: cannot be judged statically
    *@sha256:*) ;;                                       # pinned by digest
    *:latest) echo "FLOATING   $img  (pin a version; a floating tag changes or disappears without a commit)"; bad=1 ;;
    *) # a tag is a ':' after the last '/', otherwise there is no tag at all
       last=${img##*/}
       case "$last" in *:*) ;; *) echo "UNTAGGED   $img  (no version tag means :latest)"; bad=1 ;; esac ;;
  esac
done

if [ "$mode" = "full" ] && [ "$bad" = 0 ]; then
  command -v docker >/dev/null || { echo "check_images: docker not found (use --static to skip the registry check)" >&2; exit 2; }
  for img in $images; do
    case "$img" in *'$'*) continue ;; esac
    ok=0
    for attempt in 1 2 3; do                              # a registry blip must not fail a PR; a deleted image fails all three
      if docker buildx imagetools inspect "$img" >/dev/null 2>&1; then ok=1; break; fi
      sleep $((attempt * 3))
    done
    if [ "$ok" = 1 ]; then echo "ok         $img"; else echo "MISSING    $img  (does not resolve in its registry)"; bad=1; fi
  done
fi

[ "$bad" = 0 ] && echo "check_images: all $(echo "$images" | wc -l | tr -d ' ') images are pinned" || { echo "check_images: FAILED" >&2; exit 1; }
