#!/bin/sh
set -eu

version=devel
if [ "${GITHUB_REF_TYPE:-}" = tag ]; then
    version=${GITHUB_REF_NAME:-}
    if [ -z "$version" ]; then
        case ${GITHUB_REF:-} in refs/tags/*) version=${GITHUB_REF#refs/tags/} ;; esac
    fi
    case $version in ''|*[[:space:]]*) echo 'invalid tag' >&2; exit 1 ;; esac
fi
commit=$(git rev-parse HEAD)
case $commit in *[!0-9a-f]*) exit 1 ;; esac
[ "${#commit}" -eq 40 ]
changes=$(git status --porcelain --untracked-files=all)
modified=false
[ -z "$changes" ] || modified=true
printf 'version=%s\ncommit=%s\nmodified=%s\n' "$version" "$commit" "$modified"
