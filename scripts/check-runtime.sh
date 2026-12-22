#!/usr/bin/env bash
# Reject Bun, Node, a JavaScript engine, N-API, embedded JS payloads, and
# non-system shared libraries in a native artifact.
#
#   ./scripts/check-runtime.sh --bin PATH [--out FILE]
#
# Every strings match is recorded as the whole token around the pattern. A match
# passes only when scripts/runtime-whitelist.txt names that token and a justification; that
# file is the false-positive review of record. Exit 1 on any unlisted match or
# a non-system shared library.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
bin=""; out=""
usage() { sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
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
[[ -f "$bin" ]] || { echo "missing binary: $bin" >&2; exit 2; }

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
file_out=$(file -b "$bin")
ldd_out=$(ldd "$bin" 2>&1 || true)

patterns='JavaScriptCore|JavaScriptCore\.framework|libnode\.so|libnode\.dylib|node\.dll|napi_|N-API|node_modules/|Bun\.version|bun:jsc|BUN_BE_BUN|JSC::'
# Match the whole token around a pattern, so the whitelist names `napi_foo`,
# not the bare `napi_` that would also hide a real N-API binding.
token='[[:alnum:]_./-]*'
grep -aEo "$token($patterns)$token" "$bin" 2>/dev/null | sort -u >"$tmp/matches.txt" || true
if [[ -f "$here/scripts/runtime-whitelist.txt" ]]; then
  while IFS='|' read -r needle reason; do
    [[ -z "${needle// /}" || "$needle" == \#* ]] && continue
    grep -avxF "$needle" "$tmp/matches.txt" >"$tmp/matches.next" || true
    mv "$tmp/matches.next" "$tmp/matches.txt"
  done <"$here/scripts/runtime-whitelist.txt"
fi
unlisted=$(paste -sd, "$tmp/matches.txt" | sed 's/"/\\"/g')

bad_libs=""
if [[ "$ldd_out" != *"not a dynamic executable"* && "$ldd_out" != *"statically linked"* ]]; then
  bad_libs=$(printf '%s\n' "$ldd_out" | grep -vE '^\s*(linux-vdso|libc\.so|libm\.so|libpthread\.so|libdl\.so|librt\.so|libgcc_s\.so|ld-linux)' | grep '=>' | sed 's/^.*=> //' | paste -sd, - || true)
fi

go_modules=""
if command -v go >/dev/null && [[ "$file_out" == *ELF* ]]; then
  go_modules=$(go version -m "$bin" 2>/dev/null | awk '$1=="dep"{print $2"@"$3}' | paste -sd, - || true)
fi

ok=true
[[ -z "$unlisted" && -z "$bad_libs" ]] || ok=false
cat <<EOF
{
  "bin": "$bin",
  "file": "$(printf '%s' "$file_out" | sed 's/"/\\"/g')",
  "ldd": "$(printf '%s' "$ldd_out" | sed 's/"/\\"/g' | paste -sd'|' - | cut -c1-2000)",
  "unlistedRuntimePatterns": "$unlisted",
  "nonSystemSharedLibraries": "$bad_libs",
  "goModules": "$(printf '%s' "$go_modules" | cut -c1-4000)",
  "pass": $ok,
  "checkedAt": "$(date -u +%FT%TZ)"
}
EOF
[[ -n "$out" ]] && cat >"$out" <<EOF
{
  "bin": "$bin",
  "file": "$(printf '%s' "$file_out" | sed 's/"/\\"/g')",
  "unlistedRuntimePatterns": "$unlisted",
  "nonSystemSharedLibraries": "$bad_libs",
  "pass": $ok
}
EOF
if [[ "$ok" != true ]]; then
  echo "RUNTIME CHECK FAILED: unlisted=$unlisted libs=$bad_libs" >&2
  exit 1
fi
