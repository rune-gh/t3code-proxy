#!/bin/sh
# Run one CI shard of the Go tests.
#
# Usage: scripts/test-shard.sh <shard> [go test flags...]
#   shards: auth, executor, api, rest
#
# The named shards hold the packages that take longest to compile and test. "rest" is every
# package the others do not list, so a new package is always tested without editing this file.
set -eu

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

auth="./sdk/cliproxy/..."
executor="./internal/runtime/... ./internal/pluginhost/..."
api="./internal/api/... ./sdk/api/... ./cmd/..."

[ $# -ge 1 ] || { echo "usage: scripts/test-shard.sh auth|executor|api|rest [go test flags...]" >&2; exit 2; }
shard="$1"
shift

# shellcheck disable=SC2086 # the shard variables are lists of package patterns.
case "$shard" in
  auth) packages="$(go list $auth)" ;;
  executor) packages="$(go list $executor)" ;;
  api) packages="$(go list $api)" ;;
  rest)
    named="$(go list $auth $executor $api)"
    all="$(go list ./...)"
    packages="$(printf '%s\n' "$all" | grep -vxF "$named")"
    ;;
  *) echo "unknown shard: $shard" >&2; exit 2 ;;
esac

# shellcheck disable=SC2086 # packages is a list of import paths.
exec go test "$@" $packages
