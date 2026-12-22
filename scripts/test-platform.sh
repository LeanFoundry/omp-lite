#!/usr/bin/env bash
# Platform suite: cross-build every release target and run the Linux process
# tests.
#
#   ./scripts/test-platform.sh [--out DIR]
#
# Verifies CGO_ENABLED=0 cross-builds of the release configuration for
# linux/amd64, darwin/arm64, and windows/amd64, then runs the process-group and
# SQLite-locking tests native to this host. Does not run on a container or
# compose stack. Each test run is bounded to 9 minutes.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out=""
source "$here/scripts/build-flags.sh"
usage() { sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
while (($#)); do
  case "$1" in
    --out) out="${2:?}"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done
if [[ -z "$out" ]]; then
  out="$(mktemp -d)"
  trap 'rm -rf "$out"' EXIT
fi
cd "$here"
for target in linux/amd64 darwin/arm64 windows/amd64; do
  GOOS=${target%/*} GOARCH=${target#*/} CGO_ENABLED=0 \
    go build -tags "$tags" -gcflags="$gcflags" -trimpath -ldflags="$ldflags" -o "$out/omp-lite-${target%/*}-${target#*/}" ./cmd/omp-lite
  echo "built $target: $(wc -c <"$out/omp-lite-${target%/*}-${target#*/}") bytes"
done
go test -count=1 -timeout 9m ./internal/testutil/... ./internal/store/...
go test -count=1 -timeout 9m -tags integration -run 'ProcessGroup|RunShellScenarios' ./internal/tools
