#!/usr/bin/env bash
# M1 core gate: one headless artifact, its size and runtime scan, and the
# core package tests. Writes the evidence files the tracker names.
#
#   ./scripts/m1-gate.sh
#
# Builds into bin/, records local/m1/headless-size.json, local/m1/core-tests.log,
# local/m1/runtime-check.json and local/m1/clean-host.json. Fails on a size,
# runtime, or test regression. Bounded to one 9-minute test run.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="$here/local/m1"
mkdir -p "$out"
cd "$here"

./scripts/build-native.sh --out bin >/dev/null
./scripts/size-report.sh --bin bin/omp-lite --kind headless --symbols-bin bin/omp-lite.symbols --name omp-lite \
  | tee "$out/headless-size.json" >/dev/null
python3 - "$out/headless-size.json" <<'PY'
import json, sys
report = json.load(open(sys.argv[1]))
if not report["gate"]["pass"]:
    raise SystemExit(f"headless size gate failed: {report.get('bytes')} B")
print(f"headless {report.get('bytes')} B sha256 {report.get('sha256', '')[:16]}")
PY
./scripts/check-runtime.sh --bin bin/omp-lite --out "$out/runtime-check.json" >/dev/null
./scripts/check-clean-host.sh --bin bin/omp-lite --out "$out/clean-host.json" >/dev/null
CGO_ENABLED=0 go test -count=1 -timeout 9m \
  ./internal/agent ./internal/config ./internal/provider ./internal/session \
  ./internal/store ./internal/tools ./internal/line ./internal/tui 2>&1 | tee "$out/core-tests.log"
echo "M1 gate evidence written to $out"
