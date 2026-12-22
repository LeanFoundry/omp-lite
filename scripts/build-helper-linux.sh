#!/usr/bin/env bash
# Build the Linux utility helper bundle: BusyBox applets plus the pinned
# upstream ripgrep musl binary. The bundle is a child-process artifact; it is
# never linked into omp-lite and is not charged to the primary size gate.
#
# Output defaults to <repo>/bin/helpers/linux, which is
# gitignored. Network access is build-time only; omp-lite never downloads a
# helper at runtime.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
manifest="$here/helpers/linux/manifest.json"
out="${1:-$here/bin/helpers/linux}"
cache="$here/bin/helpers/.cache"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

rg_version="16.0.0"
rg_archive="ripgrep-$rg_version-x86_64-unknown-linux-musl.tar.gz"
rg_url="https://github.com/BurntSushi/ripgrep/releases/download/$rg_version/$rg_archive"
rg_archive_sha="54268ab4643c00a290a29b0086066d64b3f56236dd805ec64629a86f9bd29fd0"
rg_bin_sha="a60f4ad2206cb0234c077d9789231fd8a0f9895ff2e2dbbb3d2c944dc14b2613"
rg_bytes=5220648
busybox_url="https://busybox.net/downloads/binaries/1.35.0-x86_64-linux-musl/busybox"
busybox_sha="6e123e7f3202a8c1e9b1f94d8941580a25135382b99e8d3e34fb858bba311348"
busybox_bytes=1131168
max_bundle_bytes=$((8 * 1024 * 1024))

mkdir -p "$cache" "$out"

fetch() {
	local url="$1" path="$2" sha="$3"
	if [[ -f "$path" ]] && [[ "$(sha256sum "$path" | awk '{print $1}')" == "$sha" ]]; then
		return
	fi
	rm -f "$path"
	curl -fsSL --retry 2 --connect-timeout 15 -o "$path" "$url"
	actual="$(sha256sum "$path" | awk '{print $1}')"
	if [[ "$actual" != "$sha" ]]; then
		printf 'checksum mismatch for %s: got %s want %s\n' "$url" "$actual" "$sha" >&2
		exit 1
	fi
}

fetch "$busybox_url" "$cache/busybox" "$busybox_sha"
fetch "$rg_url" "$cache/$rg_archive" "$rg_archive_sha"

# Extract upstream rg; keep only its binary.
tar -xzf "$cache/$rg_archive" -C "$tmp"
rg_src="$tmp/ripgrep-$rg_version-x86_64-unknown-linux-musl/rg"
actual="$(sha256sum "$rg_src" | awk '{print $1}')"
if [[ "$actual" != "$rg_bin_sha" ]]; then
	printf 'checksum mismatch for rg binary: got %s want %s\n' "$actual" "$rg_bin_sha" >&2
	exit 1
fi
cp "$cache/busybox" "$out/busybox"
cp "$rg_src" "$out/rg"
cp "$manifest" "$out/manifest.json"
chmod 0755 "$out/busybox" "$out/rg"

# Redistribution notices. ripgrep ships MIT/Unlicense and its dependency
# COPYING file; BusyBox is GPLv2 and its corresponding source is the upstream
# release named in manifest.json, not a runtime dependency.
licenses="$out/licenses"
mkdir -p "$licenses"
cp "$tmp/ripgrep-$rg_version-x86_64-unknown-linux-musl/LICENSE-MIT" "$licenses/ripgrep-LICENSE-MIT"
cp "$tmp/ripgrep-$rg_version-x86_64-unknown-linux-musl/UNLICENSE" "$licenses/ripgrep-UNLICENSE"
cp "$tmp/ripgrep-$rg_version-x86_64-unknown-linux-musl/COPYING" "$licenses/ripgrep-COPYING"
cat >"$licenses/README.md" <<'LICENSES'
# Linux helper bundle licenses

- `busybox` 1.35.0, musl static build: GPLv2. Upstream source:
  <https://busybox.net/downloads/busybox-1.35.0.tar.bz2>. This bundle is a
  separate executable; omp-lite does not link it.
- `rg` 16.0.0, musl static build: MIT or Unlicense (see
  `ripgrep-LICENSE-MIT`, `ripgrep-UNLICENSE`) plus dependency notices in
  `ripgrep-COPYING`. Upstream source:
  <https://github.com/BurntSushi/ripgrep/releases/tag/16.0.0>.
LICENSES

# Expose only the allowlisted BusyBox applets. grep/sed/awk are intentionally
# absent: host GNU tools win, and BusyBox grep is not GNU-compatible.
while IFS= read -r applet; do
	[[ -z "$applet" ]] && continue
	if ! "$out/busybox" --list | grep -qx "$applet"; then
		printf 'BusyBox applet missing: %s\n' "$applet" >&2
		exit 1
	fi
	ln -sf busybox "$out/$applet"
done < <(python3 -c 'import json,sys; print("\n".join(json.load(open(sys.argv[1]))["applets"]))' "$manifest")

# Drop a stale applet from a previous bundle if the allowlist changed.
while IFS= read -r applet; do
	[[ -z "$applet" ]] && continue
	if ! python3 -c 'import json,sys; sys.exit(0 if sys.argv[2] in json.load(open(sys.argv[1]))["applets"] else 1)' "$manifest" "$applet"; then
		rm -f "$out/$applet"
	fi
done < <(find "$out" -maxdepth 1 -type l -printf '%f\n')

"$out/rg" --version >/dev/null
"$out/rg" --pcre2-version >/dev/null
"$out/busybox" --list >/dev/null

rg_actual="$(stat -c %s "$out/rg")"
busybox_actual="$(stat -c %s "$out/busybox")"
if [[ "$rg_actual" != "$rg_bytes" || "$busybox_actual" != "$busybox_bytes" ]]; then
	printf 'unexpected artifact size: rg=%s busybox=%s\n' "$rg_actual" "$busybox_actual" >&2
	exit 1
fi
total=$((rg_actual + busybox_actual))
if (( total > max_bundle_bytes )); then
	printf 'bundle exceeds 8 MiB: %s bytes\n' "$total" >&2
	exit 1
fi

printf 'helper: %s\n' "$out"
printf 'busybox: %s bytes sha256=%s\n' "$busybox_actual" "$(sha256sum "$out/busybox" | awk '{print $1}')"
printf 'rg:      %s bytes sha256=%s (%s)\n' "$rg_actual" "$(sha256sum "$out/rg" | awk '{print $1}')" "$("$out/rg" --version | head -1)"
printf 'total:   %s bytes (gate %s)\n' "$total" "$max_bundle_bytes"
