# Third-party code

Release archives carry the full license texts in `THIRD_PARTY_NOTICES.txt`,
written by `scripts/third-party-notices.sh`.

## oh-my-pi

- omp-lite is a Go port of `github.com/can1357/oh-my-pi`, MIT. The license text
  is `third_party/omp-rpc/LICENSE`, and `NOTICE` names the copyright holders.
- `scripts/gen-models-catalog.ts` generates `models.json` from its bundled model
  catalog.

## third_party/liustack-sqlite

- Upstream: `github.com/liustack/sqlite`, a cgo-free SQLite engine (the
  public-domain SQLite amalgamation translated to Go), MIT for the Go code.
- Vendored with local changes: schema transactions whose updates or deletes can
  run a nondeterministic default are refused.
- `go.mod` replaces `github.com/liustack/sqlite` with this
  directory, so the build needs no module download for the engine itself.
- `LICENSE`, `NOTICE.md`, and `AUTHORS` are kept unchanged. `NOTICE.md` lists
  the per-path origins: SQLite amalgamation (public domain), musl libc
  portions (MIT), AWS SigV4 test data (Apache-2.0), and Contributor Covenant
  (CC BY 4.0).
- The replica dependencies (`github.com/superfly/ltx`,
  `github.com/pierrec/lz4/v4`) are declared by the module but only imported by
  its replication packages, which `omp-lite` does not import. The size report
  verifies they are absent from the linked binary's build info.
- Platform support is the module's own build constraint: Linux and macOS on
  amd64/arm64, and Windows on amd64/arm64.

## third_party/mg-nano

- Upstream: `github.com/LeanFoundry/mg-nano`, the in-process model gateway,
  Apache-2.0.
- `LICENSE` and `NOTICE` are kept unchanged.
- `go.mod` replaces the module with this directory. A `nogateway` build does
  not link it.

## third_party/omp-rpc

- Upstream: `sdk/go/omp-rpc` of oh-my-pi (module
  `github.com/can1357/oh-my-pi/sdk/go/omp-rpc`, standard library only), MIT.
  Copied from oh-my-pi commit `8fa6a50` without its `_test.go` files.
- `LICENSE` is oh-my-pi's root license, kept unchanged.
- `go.mod` replaces the module with this directory. Only `_test.go` files of
  `cmd/omp-lite` import it, to decode omp-lite's wire output with omp's own
  generated types, so the linked binary does not contain it. The size report's
  build info and symbol list show no `omprpc` entries.

## TUI, HTML and WebSocket dependencies

- `github.com/charmbracelet/bubbletea` v1.3.11 and
  `github.com/charmbracelet/lipgloss` v1.1.1 (MIT) are linked in the default
  build: `internal/tui` and `internal/cli` import them.
- `golang.org/x/net` v0.60.0 (BSD-3-Clause) is linked in the default build:
  `internal/tools` imports its `html` package. Its `websocket` package is used
  only by the `wsxnet` comparison build of `internal/browser`; the default
  `!wsxnet` build uses the in-tree RFC 6455 client.
- The SQLite engine can be removed entirely with the `nosqlite` build tag; the
  `go-headless-nosqlite` size entry records the resulting closure.

## Linux helper bundle

- `busybox` 1.35.0 is downloaded as an upstream musl-static binary (SHA-256 in
  `helpers/linux/manifest.json`) and exposed only through the allowlisted applet
  links. BusyBox is GPLv2; corresponding source is the upstream
  `busybox-1.35.0.tar.bz2` release. The bundle is a child-process artifact and
  is never linked into `omp-lite`.
- `rg` 16.0.0 is downloaded as the upstream musl-static `rg` binary (SHA-256 in
  the manifest). It is MIT/Unlicense with dependency notices; `COPYING`,
  `LICENSE-MIT`, and `UNLICENSE` are copied into the bundle by
  `scripts/build-helper-linux.sh`.
- Both artifacts are verified before extraction or installation. The helper
  directory also carries `manifest.json` and `licenses/`.

## Optional `obash` tool helper

- `bin/obash` is built by `scripts/build-helper.sh` from the Rust `crates/shell`
  package (`omp-shell`, binary target `obash`) of the sibling `oh-my-pi`
  checkout, not from a downloaded tool. It carries omp's builtins, vcs, vfs and
  JavaScript-free shell engine, so the helper's license is oh-my-pi's workspace
  license (MIT) plus the licenses of its Rust dependencies.
- The helper is a separate child process. The Go core never links it; when it
  is absent or not executable, shell tools use the host `bash`.
- Its measured size and SHA-256 are kept in `local/m4/helper-size.json`; it is
  not charged to the primary binary's 35 MiB gate.
