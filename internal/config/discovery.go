package config

import (
	"os"
	"path/filepath"
	"strings"
)

// AgentDir is the default profile's agent directory. It deliberately ignores
// process-global env so tests can pass an isolated HOME and get a pure answer.
func AgentDir(home string) string {
	return filepath.Join(home, ".omp", "agent")
}

// LiteDir is the omp-lite overlay directory. omp never reads it, so native-only
// settings and extensions can live beside a shared omp profile without changing
// the parent CLI's configuration schema.
func LiteDir(home string) string {
	return filepath.Join(AgentDir(home), "lite")
}

// Discover returns the settings layers for a session in documented order:
// global, project legacy settings.json, project config.yml, then explicit
// PI_CONFIG_FILES overlays. Only existing files are returned. Project discovery
// reads <cwd>/.omp only and never walks ancestor directories; no .env file is
// auto-loaded, so keys outside the working directory cannot leak in.
func Discover(home, cwd string) []string {
	return DiscoverWithEnv(home, cwd, environMap())
}

// DiscoverWithEnv is Discover with an injected environment.
func DiscoverWithEnv(home, cwd string, env map[string]string) []string {
	var paths []string
	globalDir := AgentDir(home)
	paths = append(paths, existingFile(globalDir, "config.yml", "config.yaml")...)
	paths = append(paths, projectPaths(cwd)...)
	if raw := env["PI_CONFIG_FILES"]; raw != "" {
		for _, path := range filepath.SplitList(raw) {
			if path = expand(strings.TrimSpace(path), home); path != "" && fileExists(path) {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

// projectPaths returns the settings files Discover takes from <cwd>/.omp.
func projectPaths(cwd string) []string {
	projectDir := filepath.Join(cwd, ".omp")
	return append(existingFile(projectDir, "settings.json"), existingFile(projectDir, "config.yml", "config.yaml")...)
}

func existingFile(dir string, names ...string) []string {
	for _, name := range names {
		path := filepath.Join(dir, name)
		if fileExists(path) {
			return []string{path}
		}
	}
	return nil
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
