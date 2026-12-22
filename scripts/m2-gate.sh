#!/usr/bin/env bash
# M2 gate: primary artifact size, runtime strings, and the TUI/browser
# package suites. Writes local/m2/primary-size.json and core-tests.log.
#
#   ./scripts/m2-gate.sh
#
# Fails on a size or runtime regression. Bounded to one 9-minute test run.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="$here/local/m2"
mkdir -p "$out"
cd "$here"

./scripts/build-native.sh --out bin >/dev/null
./scripts/size-report.sh --bin bin/omp-lite --kind primary \
  --symbols-bin bin/omp-lite.symbols --name omp-lite \
  | tee "$out/primary-size.json" >/dev/null
./scripts/size-report.sh --bin bin/omp-lite --kind primary --gates \
  --symbols-bin bin/omp-lite.symbols --name omp-lite >/dev/null
python3 - "$out/primary-size.json" <<'PY'
import json, sys
report = json.load(open(sys.argv[1]))
if not report["gate"]["pass"]:
    raise SystemExit(f"primary size gate failed: {report.get('bytes')} B")
print(f"primary {report.get('bytes')} B sha256 {report.get('sha256', '')[:16]}")
PY
./scripts/check-runtime.sh --bin bin/omp-lite --out "$out/runtime-check.json" >/dev/null
./scripts/check-clean-host.sh --bin bin/omp-lite --out "$out/clean-host.json" >/dev/null
CGO_ENABLED=0 go test -count=1 -timeout 9m -short \
  ./internal/tui ./internal/browser ./internal/tools ./internal/memory ./internal/script ./internal/subagent 2>&1 \
  | tee "$out/core-tests.log"
echo "M2 gate evidence written to $out"
