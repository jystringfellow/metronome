#!/bin/sh
set -eu
cd "$(dirname "$0")"

check_bundle() {
  status=$(git status --porcelain --untracked-files=all -- ../internal/api/board)
  if [ -n "$status" ]; then
    printf '%s\n' 'The embedded UI bundle differs from HEAD:' "$status" >&2
    exit 1
  fi
}

check_bundle
npm ci && npm run build
check_bundle
