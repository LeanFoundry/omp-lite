#!/usr/bin/env bash
# Build omp-lite without Bun, Node, or cgo.
#
#   ./scripts/build-native.sh [--out DIR] [--nogateway]
#
# Builds the single primary binary (TUI plus -line) and its unstripped symbol
# source, used only by size-report.sh. Go builds use CGO_ENABLED=0, -trimpath,
# and a stripped linker. The script never downloads anything and never
# overwrites the Bun omp binary. --nogateway leaves out the embedded model
# gateway (about 1.1 MB): only openai-completions models load, sent straight
# to the provider.
#
# HTTP/2 is left out (0.4 MB; the gateway uses HTTP/1.1 only) and omp-lite's own
# packages are built without inlining (0.4 MB, no measured slowdown).
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="$here/bin"
source "$here/scripts/build-flags.sh"

usage() { sed -n '2,14p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

while (($#)); do
  case "$1" in
    --out) out="${2:?--out needs a directory}"; shift ;;
    --nogateway) tags+=",nogateway" ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done

mkdir -p "$out"
out="$(cd "$out" && pwd)" # a relative --out is the caller's
cd "$here"

echo "==> omp-lite (primary: TUI by default, -line for the line interface)"
CGO_ENABLED=0 go build -tags "$tags" -gcflags="$gcflags" -trimpath -ldflags="$ldflags" -o "$out/omp-lite" ./cmd/omp-lite
echo "==> unstripped symbol source (not a release artifact)"
CGO_ENABLED=0 go build -tags "$tags" -gcflags="$gcflags" -trimpath -ldflags="-w -buildid=" -o "$out/omp-lite.symbols" ./cmd/omp-lite
echo "artifacts:"
( cd "$out" && ls -l omp-lite )
