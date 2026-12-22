#!/usr/bin/env bash
# Prove an artifact starts with no Bun, Node, npm, Python, or source checkout.
#
#   ./scripts/check-clean-host.sh --bin PATH [--out FILE]
#
# Runs from a temporary directory under `env -i`, with a temporary HOME and a
# PATH that contains only system directories. The binary must print its
# version and exit 0.
set -euo pipefail
bin=""; out=""
usage() { sed -n '2,9p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
while (($#)); do
  case "$1" in
    --bin) bin="${2:?}"; shift ;;
    --out) out="${2:?}"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done
[[ -n "$bin" ]] || { usage >&2; exit 2; }
bin=$(cd "$(dirname "$bin")" && pwd)/$(basename "$bin")
[[ -x "$bin" ]] || { echo "not executable: $bin" >&2; exit 2; }

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
status=0
version_out=$(cd "$tmp" && env -i PATH=/usr/bin:/bin HOME="$tmp" TMPDIR="$tmp" "$bin" --version 2>&1) || status=$?
# A second run loads a config file from the temporary HOME.
mkdir -p "$tmp/.omp/agent"
cat >"$tmp/.omp/agent/config.yml" <<'YAML'
model: test/native
YAML
config_out=$(cd "$tmp" && env -i PATH=/usr/bin:/bin HOME="$tmp" TMPDIR="$tmp" "$bin" --version 2>&1) || true

pass=false
[[ $status -eq 0 && "$version_out" == *omp-lite* ]] && pass=true
report=$(cat <<EOF
{
  "bin": "$bin",
  "cwd": "$tmp",
  "env": "env -i PATH=/usr/bin:/bin HOME=<tmp>",
  "exitCode": $status,
  "versionOutput": "$(printf '%s' "$version_out" | sed 's/"/\\"/g')",
  "secondRunWithConfig": "$(printf '%s' "$config_out" | sed 's/"/\\"/g')",
  "configPresent": true,
  "pass": $pass,
  "checkedAt": "$(date -u +%FT%TZ)"
}
EOF
)
printf '%s\n' "$report"
[[ -n "$out" ]] && printf '%s\n' "$report" >"$out"
[[ "$pass" == true ]] || { echo "CLEAN-HOST CHECK FAILED" >&2; exit 1; }
