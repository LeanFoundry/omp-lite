#!/usr/bin/env bash
# Live-gate tests: real gateway, real Chrome endpoint. Opt-in.
#
#   OMP_LIVE=1 ./scripts/test-live.sh [--pkg PATTERN]
#
# Verifies one real web-search call, one real CDP attach to the configured
# Chrome endpoint, and one billed image generation when the caller also sets
# OMP_LIVE_BILLING=1. Skipped (exit 0) when OMP_LIVE is unset, so unit and
# integration runs never reach the network. Bounded to 9 minutes.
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
if [[ "${OMP_LIVE:-}" != 1 ]]; then
  echo "skipped: set OMP_LIVE=1 to run live gateway and Chrome checks"
  exit 0
fi
cd "$here"
CGO_ENABLED=0 go test -count=1 -timeout 9m -tags "integration live" "$pkg"
