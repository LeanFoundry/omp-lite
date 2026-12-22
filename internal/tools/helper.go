package tools

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// helperEnv names an explicit helper executable. The helper is optional and
// language-neutral: it is executed as a process, never linked into omp-lite.
// When it is absent, the shell tool keeps using the host bash.
const helperEnv = "OMP_HELPER"

// helperDirEnv names a directory of utility executables appended to the
// shell's PATH. It is separate from helperEnv: BusyBox is a utility bundle,
// not a shell, and must never be passed as OMP_HELPER.
const helperDirEnv = "OMP_HELPER_DIR"

// resolveHelper returns a working helper path or "". Resolution is:
// OMP_HELPER, then obash beside the running binary, then bin/obash below the
// binary for installed layouts. A candidate must be a regular executable and
// pass a cached trivial invocation, so a dynamic-loader or missing-symbol
// failure falls back to the host shell instead of returning 127.
func resolveHelper() string {
	if path := os.Getenv(helperEnv); path != "" {
		if !isBusyBox(path) && isExecutableFile(path) && helperReady(path) {
			return path
		}
	}
	// Automatic discovery of an obash sibling is a Windows-port feature.
	// Linux and macOS use the host bash plus the optional BusyBox/rg bundle;
	// they must not silently pick up a large shell helper left beside the
	// primary binary. OMP_HELPER remains an explicit escape hatch.
	if runtime.GOOS != "windows" {
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return helperBeside(exe)
}

// isBusyBox rejects the common mistake of assigning the utility bundle to
// OMP_HELPER. BusyBox can execute -c commands, but it is not the host shell.
func isBusyBox(path string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe")
	return name == "busybox"
}

// resolveHelperDir returns the Linux utility bundle directory, if one is
// present. The directory is appended to PATH by the caller, so a host tool
// always wins over a BusyBox applet. Explicit OMP_HELPER_DIR is tried first.
// HelperDir is the resolved utility bundle directory (BusyBox applets and rg),
// or "" when no bundle is present. The shell appends it to PATH.
func HelperDir() string { return resolveHelperDir() }

func resolveHelperDir() string {
	if dir := os.Getenv(helperDirEnv); dir != "" && helperDirReady(dir) {
		return dir
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return findHelperDir(filepath.Dir(exe))
}

func findHelperDir(base string) string {
	for _, dir := range []string{
		filepath.Join(base, "helpers", runtime.GOOS),
		filepath.Join(base, "helpers"),
		filepath.Join(base, "bin", "helpers", runtime.GOOS),
		filepath.Join(base, "bin", "helpers"),
	} {
		if helperDirReady(dir) {
			return dir
		}
	}
	return ""
}

func helperDirReady(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			if isExecutableFile(filepath.Join(dir, entry.Name())) {
				return true
			}
			continue
		}
		if entry.IsDir() {
			continue
		}
		if isExecutableFile(filepath.Join(dir, entry.Name())) {
			return true
		}
	}
	return false
}

// withHelperDir appends the utility directory to PATH. Appending preserves
// host-first behavior: BusyBox and rg fill gaps instead of shadowing GNU
// tools the host already provides.
func withHelperDir(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	found := false
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		if strings.EqualFold(key, "PATH") {
			if value == "" {
				out = append(out, key+"="+dir)
			} else {
				out = append(out, key+"="+value+string(os.PathListSeparator)+dir)
			}
			found = true
			continue
		}
		out = append(out, entry)
	}
	if !found {
		out = append(out, "PATH="+dir)
	}
	return out
}

// helperBeside finds an executable helper next to exe. build-native.sh writes
// both binaries into bin/, so the sibling probe comes first; the nested probe
// keeps an installed layout with the primary at the root and the helper in
// bin/ working.
func helperBeside(exe string) string {
	name := "obash"
	if filepath.Ext(exe) == ".exe" {
		name += ".exe"
	}
	dir := filepath.Dir(exe)
	for _, path := range []string{
		filepath.Join(dir, name),
		filepath.Join(dir, "bin", name),
	} {
		if isExecutableFile(path) && helperReady(path) {
			return path
		}
	}
	return ""
}

// helperProbeTimeout bounds the trivial helper check. A helper that hangs is
// treated exactly like one that cannot load.
const helperProbeTimeout = 2 * time.Second

// helperProbeCache remembers results per path, modification time and size, so
// a helper replaced in place is probed again. The helper is optional; a
// negative result must not turn every shell call into another probe.
var helperProbeCache sync.Map // helperProbeKey -> bool

type helperProbeKey struct {
	path    string
	modTime time.Time
	size    int64
}

func probeKeyFor(path string) helperProbeKey {
	key := helperProbeKey{path: path}
	if info, err := os.Stat(path); err == nil {
		key.modTime, key.size = info.ModTime(), info.Size()
	}
	return key
}

// helperReady runs the helper with a trivial command. `execve` can succeed and
// a loader can then fail before the helper's own code runs, so an executable
// bit is not enough: the probe observes the exit status as well.
func helperReady(path string) bool {
	key := probeKeyFor(path)
	if cached, ok := helperProbeCache.Load(key); ok {
		return cached.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), helperProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-c", "exit 0")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	ready := cmd.Run() == nil
	helperProbeCache.Store(key, ready)
	return ready
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return executableFor(runtime.GOOS, info.Mode(), path)
}

// executableFor reports whether a file may be run. Go derives no exec bits for
// Windows files, so there the extension decides.
func executableFor(goos string, mode os.FileMode, path string) bool {
	if goos == "windows" {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".exe", ".com", ".bat", ".cmd":
			return true
		}
		return false
	}
	return mode&0o111 != 0
}
