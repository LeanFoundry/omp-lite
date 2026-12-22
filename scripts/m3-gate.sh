#!/usr/bin/env bash
# M3 gate: script/exec/CDP package tests plus the primary artifact's size and
# runtime scan. Writes local/m3/*.json and local/m3/tests.log.
#
#   ./scripts/m3-gate.sh
#
# Linux only. Host Bun/Node tests skip when the runtime is absent; the gate
# never installs one. Bounded to one 9-minute test run.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="$here/local/m3"
mkdir -p "$out"
cd "$here"

./scripts/build-native.sh --out bin >/dev/null
./scripts/size-report.sh --bin bin/omp-lite --kind primary \
  --symbols-bin bin/omp-lite.symbols --name omp-lite \
  | tee "$out/primary-size.json" >/dev/null
./scripts/size-report.sh --bin bin/omp-lite --kind primary --gates \
  --symbols-bin bin/omp-lite.symbols --name omp-lite >/dev/null
./scripts/check-runtime.sh --bin bin/omp-lite --out "$out/runtime-check.json" >/dev/null
./scripts/check-clean-host.sh --bin bin/omp-lite --out "$out/clean-host.json" >/dev/null
CGO_ENABLED=0 go test -count=1 -timeout 9m -short ./internal/script ./internal/tools 2>&1 \
  | tee "$out/tests.log"
echo "M3 gate evidence written to $out"
