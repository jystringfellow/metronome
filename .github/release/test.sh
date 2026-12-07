#!/bin/sh
set -eu

scripts=$(CDPATH='' cd -- "$(dirname "$0")" && pwd)
command -v jq >/dev/null
tmp=$(mktemp -d "${TMPDIR:-/tmp}/metronome-release.XXXXXX")
trap 'rm -rf "$tmp"' 0
trap 'exit 1' INT TERM
check() {
    expected=$1
    shift
    actual=0
    "$@" > "$tmp/out" 2> "$tmp/err" || actual=$?
    if [ "$actual" != "$expected" ]; then
        printf 'expected exit %s, got %s: %s\n' "$expected" "$actual" "$*" >&2
        cat "$tmp/out" "$tmp/err" >&2
        exit 1
    fi
}
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR
unset GITHUB_REF_TYPE GITHUB_REF_NAME GITHUB_REF
unset FAIL_RAW FAIL_PULL FAIL_INSPECT FAIL_RUN FAIL_PORT FAIL_CURL PLATFORM RUNNING HTTP_STATUS EMPTY_RETRY
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=example GIT_COMMITTER_NAME=example
export GIT_AUTHOR_EMAIL=agent@example.com GIT_COMMITTER_EMAIL=agent@example.com
mkdir "$tmp/repo" "$tmp/bin"
(
    cd "$tmp/repo"
    git init -q
    echo example > tracked
    git add tracked
    git -c commit.gpgsign=false commit -qm fixture
    head=$(git rev-parse HEAD)
    for tag in v1.4.2 v1.5.0-rc.1 v1.2.3+build; do
        check 0 env GITHUB_REF_TYPE=tag GITHUB_REF_NAME="$tag" "$scripts/stamps.sh"
        [ "$(cat "$tmp/out")" = "$(printf 'version=%s\ncommit=%s\nmodified=false' "$tag" "$head")" ]
    done
    check 0 env GITHUB_REF_TYPE=tag GITHUB_REF_NAME= GITHUB_REF=refs/tags/v1 "$scripts/stamps.sh"
    grep -qx 'version=v1' "$tmp/out"
    check 1 env GITHUB_REF_TYPE=tag GITHUB_REF_NAME= GITHUB_REF= "$scripts/stamps.sh"
    check 1 env GITHUB_REF_TYPE=tag GITHUB_REF_NAME='v1
v2' "$scripts/stamps.sh"
    check 1 env GITHUB_REF_TYPE=tag GITHUB_REF_NAME='v1 v2' "$scripts/stamps.sh"
    check 0 env GITHUB_REF_TYPE=branch GITHUB_REF_NAME=v1 "$scripts/stamps.sh"
    grep -qx 'version=devel' "$tmp/out"
    echo changed > tracked
    check 0 "$scripts/stamps.sh"
    grep -qx 'modified=true' "$tmp/out"
    git checkout -- tracked
    touch untracked
    check 0 "$scripts/stamps.sh"
    grep -qx 'modified=true' "$tmp/out"
)

export AMD=sha256:$(printf '%064d' 1) ARM=sha256:$(printf '%064d' 2)
export DIGEST=sha256:$(printf '%064d' 3) IMAGE=ghcr.io/acme/example VERSION=v1.4.2 COMMIT=$(printf '%040d' 1)
export INDEX="$tmp/index" LOG="$tmp/log" BODY="$tmp/body"
jq -n --arg amd "$AMD" --arg arm "$ARM" --arg digest "$DIGEST" '{manifests:[{digest:$amd,platform:{os:"linux",architecture:"amd64"}},{digest:$arm,platform:{os:"linux",architecture:"arm64"}},{digest:$digest,platform:{os:"linux",architecture:"amd64"},annotations:{"vnd.docker.reference.type":"attestation-manifest"}}]}' > "$INDEX"
cp "$INDEX" "$tmp/good-index"
for arch in amd64 arm64; do
    check 0 "$scripts/platform-digest.sh" "linux/$arch" "$INDEX"
    case $arch in amd64) [ "$(cat "$tmp/out")" = "$AMD" ] ;; arm64) [ "$(cat "$tmp/out")" = "$ARM" ] ;; esac
done
check 0 "$scripts/platform-digest.sh" linux/amd64 < "$INDEX"
for filter in '.manifests |= .[1:]' '.manifests += [.manifests[0]]' 'del(.manifests[0].digest)' '.manifests[0].platform.os=1' '.manifests[0].digest="bad"' '.manifests[0].annotations=null' '.manifests=null' '[]'; do
    jq "$filter" "$tmp/good-index" > "$INDEX"
    if "$scripts/platform-digest.sh" linux/amd64 "$INDEX" > "$tmp/out" 2> "$tmp/err"; then echo "accepted invalid index: $filter" >&2; exit 1; fi
done
for body in '' '{' '{} {}'; do
    printf '%s' "$body" > "$INDEX"
    if "$scripts/platform-digest.sh" linux/amd64 "$INDEX" > "$tmp/out" 2> "$tmp/err"; then exit 1; fi
done
cp "$tmp/good-index" "$INDEX"

cat > "$tmp/bin/docker" <<'EOF'
#!/bin/sh
set -eu
echo "$*" >> "$LOG"
case $1 in
    buildx) [ "${FAIL_RAW:-0}" = 0 ] || exit 1; cat "$INDEX" ;;
    pull) case ${FAIL_PULL:-} in "$3") exit 1 ;; esac ;;
    image) case $4 in '{{.Os}}/{{.Architecture}}') ;; *) exit 1 ;; esac
        [ "${FAIL_INSPECT:-0}" = 0 ] || exit 1
        case $5 in *"$ARM") echo "${PLATFORM:-linux/arm64}" ;; *) echo "${PLATFORM:-linux/amd64}" ;; esac ;;
    run) [ "${FAIL_RUN:-0}" = 0 ] || exit 1; echo fixture-container ;;
    port) [ "${FAIL_PORT:-0}" = 0 ] || exit 1; echo 127.0.0.1:12345 ;;
    inspect) echo "${RUNNING:-true}" ;;
    logs|rm) : ;;
    *) exit 1 ;;
esac
EOF
cat > "$tmp/bin/curl" <<'EOF'
#!/bin/sh
set -eu
echo "curl $*" >> "$LOG"
[ "$1" = -q ]
[ "${FAIL_CURL:-0}" = 0 ] || exit 28
status=${HTTP_STATUS:-200}
if [ "${EMPTY_RETRY:-0}" = 1 ]; then
    if [ "$(grep -c '^curl ' "$LOG")" -gt 1 ]; then
        printf '200'
        exit 0
    fi
    status=503
fi
while [ "$#" -gt 0 ]; do
    if [ "$1" = -o ]; then cp "$BODY" "$2"; shift; fi
    shift
done
printf '%s' "$status"
EOF
chmod 755 "$tmp/bin/docker" "$tmp/bin/curl"
export PATH="$tmp/bin:$PATH" PROBE_DEADLINE=30
jq -n --arg version "$VERSION" --arg commit "$COMMIT" '{status:"ok",version:$version,commit:$commit,modified:false}' > "$tmp/good-body"
cp "$tmp/good-body" "$BODY"
probe() { "$scripts/probe-healthz.sh" --pull --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$AMD"; }
cleaned() { [ "$(grep -c '^rm -f fixture-container$' "$LOG")" = 1 ]; }
: > "$LOG"
check 0 probe
cleaned
[ "$(head -n 1 "$LOG")" = "pull --platform linux/amd64 $IMAGE@$AMD" ]
grep -q 'run -d --platform linux/amd64 -p 127.0.0.1::7340' "$LOG"
grep -q 'curl -q --noproxy \* --max-redirs 0 --max-time' "$LOG"
: > "$LOG"
check 1 env EMPTY_RETRY=1 "$scripts/probe-healthz.sh" --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$AMD"
[ "$(grep -c '^curl ' "$LOG")" = 2 ]
grep -q 'invalid health body' "$tmp/err"
cleaned
for field in version commit modified; do
    case $field in version) filter='.version="other"' ;; commit) filter='.commit="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"' ;; modified) filter='.modified=true' ;; esac
    jq "$filter" "$tmp/good-body" > "$BODY"
    : > "$LOG"
    start=$(date +%s)
    check 3 probe
    [ "$(($(date +%s) - start))" -lt 15 ]
    grep -q "build mismatch: $field" "$tmp/err"
    grep -qx 'logs fixture-container' "$LOG"
    cleaned
done
for filter in 'del(.version)' '.modified=null' '.modified="false"' '.commit=1' '.version=1' '.status="starting"' '{status:"ok"}' '.version="other" | del(.modified)'; do
    jq "$filter" "$tmp/good-body" > "$BODY"
    check 1 probe
done
jq '.commit="bad"' "$tmp/good-body" > "$BODY"
check 2 probe
for body in '{' '{} {}' ''; do printf '%s' "$body" > "$BODY"; check 1 probe; done
cp "$tmp/good-body" "$BODY"
check 1 env PROBE_DEADLINE=2 HTTP_STATUS=302 "$scripts/probe-healthz.sh" --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$AMD"
for setting in FAIL_PULL=linux/amd64 FAIL_INSPECT=1 FAIL_RUN=1 PLATFORM=linux/arm64 PLATFORM=windows/amd64; do
    : > "$LOG"
    check 1 env "$setting" "$scripts/probe-healthz.sh" --pull --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$AMD"
    if grep -q '^rm ' "$LOG"; then echo 'unexpected cleanup' >&2; exit 1; fi
done
for setting in FAIL_PORT=1 RUNNING=false FAIL_CURL=1 HTTP_STATUS=503; do
    : > "$LOG"
    check 1 env PROBE_DEADLINE=2 "$setting" "$scripts/probe-healthz.sh" --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE@$AMD"
    cleaned
done
: > "$LOG"
check 2 "$scripts/probe-healthz.sh" --platform linux/amd64 --version "$VERSION" --commit bad "$IMAGE"
check 2 "$scripts/probe-healthz.sh" --platform linux/amd64 --platform linux/arm64 --version "$VERSION" --commit "$COMMIT" "$IMAGE"
check 2 env PROBE_DEADLINE=0 "$scripts/probe-healthz.sh" --platform linux/amd64 --version "$VERSION" --commit "$COMMIT" "$IMAGE"
[ ! -s "$LOG" ]
jq '.slack_asks=true' "$tmp/good-body" > "$BODY"
: > "$LOG"
check 0 "$scripts/verify-published.sh"
grep -Fx "buildx imagetools inspect --raw $IMAGE@$DIGEST" "$LOG"
grep -Fx "pull --platform linux/amd64 $IMAGE@$AMD" "$LOG"
grep -Fx "pull --platform linux/arm64 $IMAGE@$ARM" "$LOG"
for arch in amd64 arm64; do
    : > "$LOG"
    check 1 env FAIL_PULL="linux/$arch" "$scripts/verify-published.sh"
    grep -Fx "pull --platform linux/amd64 $IMAGE@$AMD" "$LOG"
    grep -Fx "pull --platform linux/arm64 $IMAGE@$ARM" "$LOG"
done
check 1 env FAIL_RAW=1 "$scripts/verify-published.sh"
for filter in 'del(.manifests[0])' 'del(.manifests[1])' '.manifests += [.manifests[1]]'; do
    jq "$filter" "$tmp/good-index" > "$INDEX"
    check 1 "$scripts/verify-published.sh"
done
echo 'release scripts passed'
