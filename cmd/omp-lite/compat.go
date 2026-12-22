package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"omp-lite/internal/config"
	"omp-lite/internal/extension"
)

// mergeExtensionLoaders appends the lite root to the shared extension root.
// omp keeps its Node extension packages in the shared config; omp-lite scans
// its own overlay for native executables without touching those packages.
func mergeExtensionLoaders(dst, src *extension.Loader) {
	if dst == nil || src == nil {
		return
	}
	seen := make(map[string]string, len(dst.Instances))
	for _, inst := range dst.Instances {
		seen[inst.Manifest.Name] = inst.Path
	}
	for _, inst := range src.Instances {
		if previous, ok := seen[inst.Manifest.Name]; ok {
			dst.Errors = append(dst.Errors, extension.LoadError{
				Path:    inst.Path,
				Message: fmt.Sprintf("extension name %q is already declared by %s", inst.Manifest.Name, previous),
			})
			continue
		}
		seen[inst.Manifest.Name] = inst.Path
		dst.Instances = append(dst.Instances, inst)
	}
	dst.Errors = append(dst.Errors, src.Errors...)
}

// reportConfiguredExtensions explains every shared `extensions:` entry that
// cannot run here. A Node/TypeScript package is refused; when a same-named
// native package exists under the lite root, the loader has already added it
// and this message names it.
func (a *app) reportConfiguredExtensions(liteDir string) {
	seen := map[string]bool{}
	report := func(display, path string) {
		if path == "" || seen[path] || !isNodeExtension(path) {
			return
		}
		seen[path] = true
		name := extensionStem(path)
		equivalent := nativeEquivalent(liteDir, name)
		if equivalent != "" {
			fmt.Fprintf(a.err, "omp-lite: extension %s: Node/JavaScript extensions are unsupported; skipped; native equivalent found at %s\n", display, equivalent)
			return
		}
		fmt.Fprintf(a.err, "omp-lite: extension %s: Node/JavaScript extensions are unsupported; skipped; no native equivalent under %s\n", display, liteDir)
	}

	// The shared extensions directory is where omp installs its own packages.
	// Native manifests are loaded normally; Node/TS entries are refused here so
	// the user sees why they did not appear in the tool list.
	roots := []string{filepath.Join(agentDir(a.home), "extensions"), liteDir}
	for _, root := range roots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			path := filepath.Join(root, entry.Name())
			if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
				if _, err := os.Stat(filepath.Join(path, "extension.json")); err == nil {
					continue
				}
			}
			report(path, path)
		}
	}

	if a.cfg == nil {
		return
	}
	for _, raw := range a.cfg.Extensions {
		report(raw, a.resolveConfigPath(raw))
	}
}

func (a *app) resolveConfigPath(raw string) string {
	path := strings.TrimSpace(raw)
	if path == "" {
		return ""
	}
	switch {
	case path == "~":
		path = a.home
	case strings.HasPrefix(path, "~/"):
		path = filepath.Join(a.home, path[2:])
	case !filepath.IsAbs(path) && a.cwd != "":
		path = filepath.Join(a.cwd, path)
	}
	return path
}

func isNodeExtension(path string) bool {
	if path == "" {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return true
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	for _, marker := range []string{"package.json", "extension.ts", "extension.js", "index.ts", "index.js"} {
		if _, err := os.Stat(filepath.Join(path, marker)); err == nil {
			return true
		}
	}
	return false
}

func extensionStem(path string) string {
	base := filepath.Base(path)
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

// nativeEquivalent reports the manifest path for the lite extension matching
// an omp package name. The loader accepts both <name>/extension.json and
// <name>.json.
func nativeEquivalent(liteDir, name string) string {
	if name == "" {
		return ""
	}
	for _, candidate := range []string{
		filepath.Join(liteDir, name, "extension.json"),
		filepath.Join(liteDir, name+".json"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// liteExtensionRoot is the omp-lite-only extension directory. It is kept out
// of the shared config and out of OMP_AGENT_DIR so a parent omp process never
// reads native manifests it cannot execute.
func liteExtensionRoot(home string) string {
	return filepath.Join(config.LiteDir(home), "extensions")
}
