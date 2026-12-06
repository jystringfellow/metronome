#!/bin/sh
set -eu

[ "$#" -ge 1 ] && [ "$#" -le 2 ] || exit 2
case $1 in linux/amd64|linux/arm64) ;; *) exit 2 ;; esac
arch=${1#linux/}
shift
jq -ers --arg arch "$arch" '
    def descriptor:
        type == "object" and
        (.digest | type == "string" and test("\\Asha256:[0-9a-f]{64}\\z")) and
        (.platform | type == "object" and (.os | type == "string") and (.architecture | type == "string")) and
        (if has("annotations") then (.annotations | type == "object" and all(.[]; type == "string")) else true end);
    if length == 1 and (.[0] | type == "object" and (.manifests | type == "array" and all(.[]; descriptor))) then
        [.[0].manifests[] | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest" and .platform.os == "linux" and .platform.architecture == $arch)] |
        if length == 1 then .[0].digest else error("expected one platform digest") end
    else error("invalid image index") end
' "$@"
