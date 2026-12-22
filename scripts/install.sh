#!/usr/bin/env bash
# Install the built omp-lite artifact and its optional helper bundle.
#
#   scripts/install.sh [--prefix DIR] [--source DIR] [--no-helpers]
#                      [--helpers DIR] [--dry-run] [--force]
#
# This copies files only. Under ~/.omp it writes only the model catalog,
# ~/.omp/agent/lite/models.json, when the source holds one. It never edits
# omp's config, never changes PATH, and never requires root. The parent omp
# binary is left untouched; installing omp-lite does not replace it.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
prefix="${PREFIX:-$HOME/.local/bin}"
source_dir="$here/bin"
install_helpers=auto
helpers_dir=""
dry_run=0
force=0

usage() {
  sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
  cat <<'EOF'

Layout installed under --prefix:
  omp-lite[.exe]              primary binary
  helpers/<goos>/...          optional BusyBox/ripgrep bundle
  obash.exe                   Windows shell helper, when present

Model catalog, when <source>/models.json exists (generate it with
scripts/gen-models-catalog.ts; replace it any time without reinstalling):
  ~/.omp/agent/lite/models.json

The lite config overlay is never created or edited. Use
<agent-dir>/lite/config.yml separately when native-only overrides are needed.
EOF
}

expand_home() {
  case "$1" in
    "~") printf '%s\n' "$HOME" ;;
    "~/"*) printf '%s/%s\n' "$HOME" "${1:2}" ;;
    *) printf '%s\n' "$1" ;;
  esac
}

while (($#)); do
  case "$1" in
    --prefix) prefix="${2:?--prefix needs a directory}"; shift ;;
    --source) source_dir="${2:?--source needs a directory}"; shift ;;
    --helpers) helpers_dir="${2:?--helpers needs a directory}"; install_helpers=yes; shift ;;
    --no-helpers) install_helpers=no ;;
    --dry-run) dry_run=1 ;;
    --force) force=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done

prefix="$(expand_home "$prefix")"
source_dir="$(expand_home "$source_dir")"
[[ -n "$prefix" ]] || { echo "install.sh: empty --prefix" >&2; exit 2; }
[[ -d "$source_dir" ]] || { echo "install.sh: source directory not found: $source_dir" >&2; exit 2; }

case "$(uname -s)" in
  Linux) goos=linux; exe="" ;;
  Darwin) goos=darwin; exe="" ;;
  MINGW*|MSYS*|CYGWIN*) goos=windows; exe=".exe" ;;
  *) echo "install.sh: unsupported host: $(uname -s)" >&2; exit 2 ;;
esac

binary="$source_dir/omp-lite$exe"
[[ -f "$binary" ]] || {
  echo "install.sh: missing $binary" >&2
  echo "build it first: scripts/build-native.sh" >&2
  exit 2
}

dest_bin="$prefix/omp-lite$exe"
helpers_dir="${helpers_dir:-}"
dest_helpers=""
dest_obash=""
dest_catalog=""
if [[ -f "$source_dir/models.json" ]]; then
  dest_catalog="$HOME/.omp/agent/lite/models.json"
fi

if [[ "$install_helpers" == "auto" ]]; then
  candidate="$source_dir/helpers/$goos"
  if [[ -d "$candidate" ]]; then
    helpers_dir="$candidate"
  fi
elif [[ "$install_helpers" == "yes" ]]; then
  helpers_dir="$(expand_home "$helpers_dir")"
  [[ -d "$helpers_dir" ]] || { echo "install.sh: helper bundle not found: $helpers_dir" >&2; exit 2; }
fi
if [[ -n "$helpers_dir" && "$install_helpers" != "no" ]]; then
  dest_helpers="$prefix/helpers/$goos"
fi
if [[ "$goos" == "windows" && -f "$source_dir/obash$exe" ]]; then
  dest_obash="$prefix/obash$exe"
fi

# Preflight every destination before the first write. A no-force run must not
# replace the binary and helpers and then discover a conflict later.
for path in "$dest_bin" "$dest_helpers" "$dest_obash" "$dest_catalog"; do
  if [[ -e "$path" && $force -eq 0 ]]; then
    echo "install.sh: $path already exists; pass --force to replace it" >&2
    exit 2
  fi
done

say() { printf '+ %s\n' "$*"; }
run() {
  say "$*"
  if [[ $dry_run -eq 0 ]]; then
    "$@"
  fi
}

tmp_bin="$prefix/.omp-lite.$$.tmp"
tmp_helpers=""
tmp_obash=""
tmp_catalog=""
cleanup() {
  [[ $dry_run -eq 1 ]] && return 0
  rm -f "$tmp_bin" "$tmp_obash" "$tmp_catalog"
  if [[ -n "$tmp_helpers" ]]; then
    rm -rf "$tmp_helpers"
  fi
}
trap cleanup EXIT

run mkdir -p "$prefix"

# Stage every artifact before replacing any destination.
run cp "$binary" "$tmp_bin"
run chmod 0755 "$tmp_bin"
if [[ -n "$dest_helpers" ]]; then
  tmp_helpers="$prefix/helpers/.${goos}.$$.tmp"
  run rm -rf "$tmp_helpers"
  run mkdir -p "$tmp_helpers"
  run cp -R "$helpers_dir/." "$tmp_helpers/"
fi
if [[ -n "$dest_obash" ]]; then
  tmp_obash="$prefix/.obash.$$.tmp"
  run cp "$source_dir/obash$exe" "$tmp_obash"
  run chmod 0755 "$tmp_obash"
fi
if [[ -n "$dest_catalog" ]]; then
  run mkdir -p "$(dirname "$dest_catalog")"
  tmp_catalog="$dest_catalog.$$.tmp"
  run cp "$source_dir/models.json" "$tmp_catalog"
fi

# Commit helpers and the Windows shell helper first; the primary binary is the
# last replacement, so a failed helper swap leaves the old primary in place.
if [[ -n "$dest_helpers" ]]; then
  run rm -rf "$dest_helpers"
  run mv "$tmp_helpers" "$dest_helpers"
  echo "helpers: $dest_helpers"
elif [[ "$install_helpers" == "auto" ]]; then
  echo "helpers: not found under $source_dir/helpers/$goos (primary still works; host tools are used)"
fi
if [[ -n "$dest_obash" ]]; then
  run mv -f "$tmp_obash" "$dest_obash"
  echo "shell helper: $dest_obash"
fi
if [[ -n "$dest_catalog" ]]; then
  run mv -f "$tmp_catalog" "$dest_catalog"
  echo "model catalog: $dest_catalog"
else
  echo "model catalog: $source_dir/models.json not found (models.yml only; unpriced models cost \$0)"
fi
run mv -f "$tmp_bin" "$dest_bin"

cat <<EOF

installed omp-lite: $dest_bin
omp config was not modified. omp and omp-lite can run side by side; use
  omp-lite            # TUI
  omp-lite --line     # line interface
  omp-lite -doctor
EOF

if [[ "$prefix" != "$(dirname "$(command -v omp-lite 2>/dev/null || printf '%s' "$dest_bin")")" ]] || ! command -v omp-lite >/dev/null 2>&1; then
  printf '\nAdd it to PATH when needed:\n  export PATH="%s:$PATH"\n' "$prefix"
fi
