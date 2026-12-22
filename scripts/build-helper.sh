#!/usr/bin/env bash
# Build the optional tool helper from the sibling oh-my-pi checkout's Rust sources.
# The helper is a separate process; the Go primary binary never links it.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
root="$(cd "$here/../oh-my-pi" && pwd)"
cd "$root"
cargo build --release -p omp-shell --bin obash
mkdir -p "$here/bin"
cp "$root/target/release/obash" "$here/bin/obash"
chmod 0755 "$here/bin/obash"
printf 'helper: %s (%s bytes)\n' "$here/bin/obash" "$(stat -c %s "$here/bin/obash")"
