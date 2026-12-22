#!/usr/bin/env bash
# Print the license texts a binary of omp-lite must be distributed with.
#
#   ./scripts/third-party-notices.sh > THIRD_PARTY_NOTICES.txt
#
# Covers every module the binary links, the Go runtime and oh-my-pi. Fails when
# a linked module has no license file.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
source scripts/build-flags.sh

section() { printf '\n== %s ==\n' "$1"; shift; for f in "$@"; do printf '\n--- %s ---\n' "${f##*/}"; cat "$f"; done; }

echo "Third-party notices for the omp-lite binary"
section "oh-my-pi, https://github.com/can1357/oh-my-pi" third_party/omp-rpc/LICENSE
section "Go runtime and standard library, $(go env GOVERSION)" "$(go env GOROOT)/LICENSE"
modules="$(go list -deps -tags "$tags" -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}' ./cmd/omp-lite | sort -u)"
while IFS='|' read -r name dir; do
  files=("$dir"/LICENSE* "$dir"/NOTICE* "$dir"/AUTHORS*)
  found=()
  for f in "${files[@]}"; do [[ -f "$f" ]] && found+=("$f"); done
  ((${#found[@]})) || { echo "no license file: $name" >&2; exit 1; }
  section "$name" "${found[@]}"
done <<<"$modules"
