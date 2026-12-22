#!/usr/bin/env bash
# M4 gate: extension host + MCP client conformance, process hygiene,
# credential-leak check, and the primary size gate.
#
#   ./scripts/m4-gate.sh
#
# Outputs: local/m4/gate.json, local/m4/size.json,
#          local/m4/extension-conformance-go-reference.json,
#          local/m4/extension-conformance-go-host.json,
#          local/m4/mcp-tests.log, local/m4/m4-go-tests.log
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
root="$here"
out="$root/local/m4"
mkdir -p "$out"
cd "$here"

echo "==> build native artifacts"
./scripts/build-native.sh >/dev/null

echo "==> unit tests: extension, mcp, cli"
CGO_ENABLED=0 go test -count=1 -timeout 9m ./internal/extension ./internal/mcp ./internal/cli | tee "$out/mcp-tests.log"
CGO_ENABLED=0 go test -count=1 -timeout 9m ./internal/extension ./internal/mcp ./internal/cli ./internal/loop ./internal/tools >"$out/m4-go-tests.log" 2>&1

echo "==> build Go reference extension"
(
  cd "$root/extensions/go"
  CGO_ENABLED=0 go build -trimpath -o ../fixtures/go/go-reference .
)
"$root/extensions/fixtures/go/go-reference" describe >"$root/extensions/fixtures/go/extension.json"

echo "==> extension protocol conformance (Go reference)"
rm -rf "$out/.ts-go"
python3 "$root/extensions/conformance/conformance.py" \
  --extension "$root/extensions/fixtures/go/go-reference" \
  --manifest "$root/extensions/fixtures/go/extension.json" \
  --name go-reference \
  --runtime "$(go version | awk '{print $3}')" \
  --ts-runner "$here/bin/omp-lite -extensions" \
  --agent-dir-probe "$out/.ts-go" \
  --json "$out/extension-conformance-go-reference.json"

echo "==> extension host inventory conformance"
agent="$out/.agent-go"
rm -rf "$agent"
mkdir -p "$agent/extensions/ref"
cp "$root/extensions/fixtures/go/go-reference" "$agent/extensions/ref/"
cp "$root/extensions/fixtures/go/extension.json" "$agent/extensions/ref/"
wrapper="$out/.inventory"
printf '#!/bin/sh\nexec "%s" -extensions\n' "$here/bin/omp-lite" >"$wrapper"
chmod +x "$wrapper"
python3 "$root/extensions/conformance/conformance.py" \
  --client "$wrapper" --agent-dir "$agent" \
  --expect-name go-reference --expect-tool echo --expect-tool host_info \
  --json "$out/extension-conformance-go-host.json"
rm -rf "$agent" "$wrapper" "$out/.ts-go"

echo "==> process hygiene and credential-leak checks"
orphans=$(pgrep -fa 'omp-ext-fixture-|omp-mcp-fixture-|extensions/fixtures/go/go-reference' || true)
if [[ -n "$orphans" ]]; then
  echo "orphaned extension/MCP children:" >&2
  echo "$orphans" >&2
  exit 1
fi
leaks=$(grep -F 'SUPER-SECRET-CREDENTIAL' "$out"/*.log "$out"/*.json 2>/dev/null || true)
if [[ -n "$leaks" ]]; then
  echo "credential leaked into gate evidence:" >&2
  echo "$leaks" >&2
  exit 1
fi

echo "==> size gate"
./scripts/size-report.sh --bin bin/omp-lite --kind primary --name omp-lite \
  --symbols-bin bin/omp-lite.symbols --out "$out/size-primary.json" --gates >/dev/null

python3 - "$out" "$(go version | awk '{print $3}')" <<'PY'
import json, sys
out = sys.argv[1]
go_version = sys.argv[2]
primary = json.load(open(out + "/size-primary.json"))
ref = json.load(open(out + "/extension-conformance-go-reference.json"))
host = json.load(open(out + "/extension-conformance-go-host.json"))

size = {
    "phase": "m4",
    "subject": "go",
    "primary_bytes": primary["bytes"],
    "limit": primary["gate"]["bytes"],
    "passed": primary["gate"]["pass"],
    "sha256": primary["sha256"],
    "source": "scripts/m4-gate.sh",
    "toolchain": go_version,
}
json.dump(size, open(out + "/size.json", "w"), indent=2)

gate = {
    "subject": "go",
    "checked": "scripts/m4-gate.sh",
    "extension": {
        "go_reference": {"record": out + "/extension-conformance-go-reference.json",
                         "passed": ref["passed"], "failed": ref["failed"],
                         "typescript_refusal": ref.get("typescript_refusal", "")},
        "go_host": {"record": out + "/extension-conformance-go-host.json",
                    "passed": host["passed"], "failed": host["failed"]},
    },
    "mcp": {"log": out + "/mcp-tests.log", "tests_log": out + "/m4-go-tests.log"},
    "orphans": [],
    "credential_leaks": [],
    "size_passed": size["passed"],
    "size_bytes": {"primary": primary["bytes"]},
    "accept": {
        "reference_suite_identical": ref["failed"] == 0 and host["failed"] == 0,
        "typescript_refused": ref.get("typescript_refusal", "").startswith("refused"),
        "no_orphans_or_credentials": True,
        "size_gates_pass": size["passed"],
    },
}
json.dump(gate, open(out + "/gate.json", "w"), indent=2)
print("wrote", out + "/gate.json", "and", out + "/size.json")
PY

echo "M4 Go gate PASS"
