#!/usr/bin/env bash
# Integration suite: real child processes, copied SQLite stores, and mock HTTP
# servers; no live provider, no Chrome, no full serial suite.
#
#   ./scripts/test-integration.sh [--pkg PATTERN]
#
# Verifies shell process groups and cancellation, the SQLite stores on copies
# of agent.db and history.db, and provider streams delivered by an httptest
# server. Uses an isolated HOME per test. Bounded to 9 minutes.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
pkg="./internal/..."
usage() { sed -n '2,9p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
while (($#)); do
  case "$1" in
    --pkg) pkg="${2:?}"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done
cd "$here"
CGO_ENABLED=0 go test -count=1 -timeout 9m -tags integration "$pkg"
