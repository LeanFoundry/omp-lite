#!/usr/bin/env bash
# Record one native artifact's size, hash, dependency metadata, and symbol
# sizes; fail when a size gate is exceeded.
#
#   ./scripts/size-report.sh --bin PATH --kind primary \
#       [--name NAME] [--out FILE] [--gates] [--lang go|rust] \
#       [--symbols-bin UNSTRIPPED]
#
# Gate: one primary binary at 35 MiB (36700160 bytes), stripped on Linux
# x64. `headless` and `interactive` are accepted as historical aliases for the
# same budget. Without --gates the report is written but the exit status stays
# 0.
set -euo pipefail

bin=""; kind=""; name=""; out=""; gates=0; lang="go"; symbols_bin=""
usage() { sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
while (($#)); do
  case "$1" in
    --bin) bin="${2:?}"; shift ;;
    --kind) kind="${2:?}"; shift ;;
    --name) name="${2:?}"; shift ;;
    --out) out="${2:?}"; shift ;;
    --lang) lang="${2:?}"; shift ;;
    --symbols-bin) symbols_bin="${2:?}"; shift ;;
    --gates) gates=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done
[[ -n "$bin" && -n "$kind" ]] || { usage >&2; exit 2; }
[[ -f "$bin" ]] || { echo "missing binary: $bin" >&2; exit 2; }
[[ "$kind" == primary || "$kind" == headless || "$kind" == interactive ]] || { echo "--kind must be primary (headless/interactive are aliases)" >&2; exit 2; }

bytes=$(wc -c <"$bin")
sha=$(sha256sum "$bin" | cut -d' ' -f1)
primary_gate=36700160
gate=$primary_gate; gate_name="primary 35 MiB"
[[ -n "$name" ]] || name="$(basename "$bin")"

tmpdir=$(mktemp -d); trap 'rm -rf "$tmpdir"' EXIT
if [[ "$lang" == go ]]; then
  go version -m "$bin" >"$tmpdir/deps.txt" 2>/dev/null || true
  src="${symbols_bin:-$bin}"
  go tool nm -sort size -size "$src" >"$tmpdir/symbols.txt" 2>/dev/null || true
  if [[ ! -s "$tmpdir/symbols.txt" ]]; then
    if [[ -n "$symbols_bin" ]]; then
      echo "symbol extraction failed: $symbols_bin has no symbol table" >&2
      exit 1
    fi
    echo "no symbol table (stripped); pass --symbols-bin with an unstripped build" >"$tmpdir/symbols.txt"
  fi
else
  if ( cd "$(dirname "$bin")" && cargo metadata --format-version 1 --no-deps >"$tmpdir/cargo.json" 2>/dev/null ); then
    python3 - "$tmpdir/cargo.json" >"$tmpdir/deps.txt" <<'PY'
import json,sys
d=json.load(open(sys.argv[1]))
for p in d.get("packages",[]):
    print(p["name"], p["version"], "|", " ".join(dep["name"] for dep in p.get("dependencies",[])))
PY
  else
    ( cd "$(dirname "$bin")" && ls -l ) > "$tmpdir/deps.txt" 2>/dev/null || true
  fi
  readelf -sW "$bin" 2>/dev/null | awk '$3=="FUNC" && $8!="" {print $3, $8}' | sort -k1,1n >"$tmpdir/symbols.txt" || true
fi

gate_ok=true
if ((bytes > gate)); then gate_ok=false; fi
if [[ "$lang" == go ]]; then
  symbols_top=$(head -n 20 "$tmpdir/symbols.txt" 2>/dev/null | sed 's/"/\\"/g' | paste -sd';' - | cut -c1-400)
else
  symbols_top=$(tail -n 20 "$tmpdir/symbols.txt" 2>/dev/null | sed 's/"/\\"/g' | paste -sd';' - | cut -c1-400)
fi
deps=$(sed 's/\\/\\\\/g; s/"/\\"/g; s/\t/ /g' "$tmpdir/deps.txt" | paste -sd'|' - | cut -c1-4000)

json=$(cat <<EOF
{
  "name": "$name",
  "kind": "$kind",
  "language": "$lang",
  "path": "$bin",
  "bytes": $bytes,
  "mib": $(awk -v b="$bytes" 'BEGIN{printf "%.3f", b/1048576}'),
  "sha256": "$sha",
  "gate": { "name": "$gate_name", "bytes": $gate, "pass": $gate_ok },
  "dependencies": "$deps",
  "topSymbols": "$symbols_top",
  "measuredAt": "$(date -u +%FT%TZ)"
}
EOF
)

if [[ -n "$out" ]]; then mkdir -p "$(dirname "$out")"; printf '%s\n' "$json" >"$out"; fi
printf '%s\n' "$json"
if ((gates)) && [[ "$gate_ok" != true ]]; then
  echo "SIZE GATE FAILED: $name is $bytes bytes, limit $gate ($gate_name)" >&2
  exit 1
fi
