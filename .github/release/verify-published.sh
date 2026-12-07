#!/bin/sh
set -eu

case ${IMAGE:-} in ''|-*|*[[:space:]@]*) exit 2 ;; esac
case ${VERSION:-} in ''|*[[:space:]]*) exit 2 ;; esac
case ${COMMIT:-} in ''|*[!0-9a-fA-F]*) exit 2 ;; esac
[ "${#COMMIT}" -eq 40 ] || exit 2
case ${DIGEST:-} in sha256:*) hash=${DIGEST#sha256:} ;; *) exit 2 ;; esac
case $hash in *[!0-9a-f]*) exit 2 ;; esac
[ "${#hash}" -eq 64 ] || exit 2
scripts=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/metronome-release.XXXXXX")
trap 'rm -rf "$tmp"' 0
trap 'exit 1' INT TERM
docker buildx imagetools inspect --raw "$IMAGE@$DIGEST" > "$tmp/index" || exit 1
amd64=$("$scripts/platform-digest.sh" linux/amd64 "$tmp/index") || exit 1
arm64=$("$scripts/platform-digest.sh" linux/arm64 "$tmp/index") || exit 1
result=0
"$scripts/probe-healthz.sh" --pull --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$amd64" || result=1
"$scripts/probe-healthz.sh" --pull --platform linux/arm64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$arm64" || result=1
exit "$result"
