#!/bin/sh
set -eu

invalid() { echo 'invalid probe arguments or commit' >&2; exit 2; }
fail() { echo "probe failed: $*" >&2; exit 1; }
pull=false
platform= version= commit= image=
while [ "$#" -gt 0 ]; do
    case $1 in
        --pull) [ "$pull" = false ] || invalid; pull=true; shift ;;
        --platform|--version|--commit)
            [ "$#" -ge 2 ] || invalid
            case $2 in ''|-*) invalid ;; esac
            case $1 in
                --platform) [ -z "$platform" ] || invalid; platform=$2 ;;
                --version) [ -z "$version" ] || invalid; version=$2 ;;
                --commit) [ -z "$commit" ] || invalid; commit=$2 ;;
            esac
            shift 2 ;;
        -*) invalid ;;
        *) [ "$#" -eq 1 ] || invalid; image=$1; shift ;;
    esac
done
case $platform in linux/amd64|linux/arm64) ;; *) invalid ;; esac
case $version in ''|*[[:space:]]*) invalid ;; esac
case $image in ''|*[[:space:]]*) invalid ;; esac
case $commit in *[!0-9a-fA-F]*) invalid ;; esac
[ "${#commit}" -eq 40 ] || invalid
deadline=${PROBE_DEADLINE-60}
case $deadline in ''|*[!0-9]*|0*) invalid ;; esac
[ "$deadline" -gt 0 ] 2>/dev/null || invalid

if $pull; then docker pull --platform "$platform" "$image" || fail pull; fi
actual=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image") || fail inspect
[ "$actual" = "$platform" ] || fail "platform $actual, expected $platform"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/metronome-release.XXXXXX") || fail mktemp
container=
cleanup() {
    result=$?
    trap - 0
    if [ -n "$container" ]; then
        [ "$result" -eq 0 ] || docker logs "$container" >&2 || :
        docker rm -f "$container" >/dev/null || :
    fi
    rm -rf "$tmp" || :
    exit "$result"
}
trap cleanup 0
trap 'exit 1' INT TERM
started=$(docker run -d --platform "$platform" -p 127.0.0.1::7340 "$image") || fail run
[ -n "$started" ] || fail 'missing container ID'
container=$started
mapping=$(docker port "$container" 7340/tcp) || fail port
case $mapping in 127.0.0.1:*) port=${mapping#127.0.0.1:} ;; *) fail mapping ;; esac
case $port in ''|*[!0-9]*) fail port ;; esac
[ "$port" -gt 0 ] && [ "$port" -le 65535 ] || fail port
end=$(($(date +%s) + deadline))
while :; do
    running=$(docker inspect --format '{{.State.Running}}' "$container") || fail inspect
    [ "$running" = true ] || fail 'container exited'
    remaining=$((end - $(date +%s)))
    [ "$remaining" -gt 0 ] || fail deadline
    : > "$tmp/body"
    if status=$(curl -q --noproxy '*' --max-redirs 0 --max-time "$remaining" -sS -o "$tmp/body" -w '%{http_code}' "http://127.0.0.1:$port/healthz") && [ "$status" = 200 ]; then
        verdict=$(jq -ers --arg version "$version" --arg commit "$commit" '
            if length != 1 or (.[0] | type != "object") then error("invalid body") else .[0] end |
            if .status != "ok" or (.version | type != "string") or (.commit | type != "string") or (.modified | type != "boolean") then error("invalid health fields")
            elif (.commit | test("\\A[0-9a-fA-F]{40}\\z") | not) then "invalid commit"
            elif .version != $version then "version"
            elif .commit != $commit then "commit"
            elif .modified then "modified"
            else "ok" end
        ' "$tmp/body") || fail 'invalid health body'
        case $verdict in
            ok) exit 0 ;;
            'invalid commit') invalid ;;
            *) echo "build mismatch: $verdict differs from expected stamp" >&2; exit 3 ;;
        esac
    fi
    sleep 1
done
