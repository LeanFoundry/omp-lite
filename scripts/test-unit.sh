#!/usr/bin/env bash
# Fast unit suite: pure functions, parsers, and mock-transport tests.
#
#   ./scripts/test-unit.sh [--pkg PATTERN]
#
# Verifies provider SSE state machines, hashline parsing/apply, SQLite query
# shapes, and config resolution against fixtures. Excludes integration-tagged
# tests, live endpoints, and any compose or end-to-end run. Each package run is
# bounded to 9 minutes.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
pkg="./internal/..."
usage() { sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
while (($#)); do
  case "$1" in
    --pkg) pkg="${2:?}"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done
cd "$here"
CGO_ENABLED=0 go test -count=1 -timeout 9m -short "$pkg"
