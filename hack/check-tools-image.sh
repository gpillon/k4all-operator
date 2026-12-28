#!/usr/bin/env bash
# Checks that the image of the operator's helper pods is there for every
# platform that k4all has nodes of (k4all-operator#208).
# Usage: check-tools-image.sh [image]; left out: the one of the manager's
# Deployment.
set -euo pipefail

manifest="$(dirname "$0")/../config/manager/manager.yaml"
image="${1:-$(sed -n 's/^ *- --tools-image=//p' "$manifest")}"
[ -n "$image" ] || { echo "no --tools-image in $manifest" >&2; exit 1; }

# The registry can fail for a moment.
for try in 1 2 3 4 5; do
  if platforms=$(docker buildx imagetools inspect "$image" --format '{{json .Manifest}}' |
      jq -r '[.manifests[]?.platform | select(.os != "unknown") | "\(.os)/\(.architecture)"] | join(" ")'); then
    break
  fi
  [ "$try" -lt 5 ] || { echo "cannot read $image" >&2; exit 1; }
  sleep $((try * 5))
done
[ -n "$platforms" ] || { echo "$image is for one platform only" >&2; exit 1; }
for want in linux/amd64 linux/arm64; do
  case " $platforms " in
    *" $want "*) ;;
    *) echo "$image is not for $want; it is for: $platforms" >&2; exit 1 ;;
  esac
done
echo "$image: $platforms"
