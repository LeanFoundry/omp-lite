package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LoadProfile loads one session snapshot: models.yml first (providers and
// model metadata), then the discovered settings layers or the explicit paths,
// then the named or explicit preset. Lowest precedence first.
func LoadProfile(home, cwd, preset string, explicit []string) (*Config, error) {
	dir := AgentDir(home)
	liteDir := LiteDir(home)
	var paths, project []string
	for _, name := range []string{"models.yml", "models.yaml"} {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			paths = append(paths, candidate)
			break
		}
	}
	// Lite provider definitions sit beside the shared models.yml and load
	// before the settings layers. omp ignores the lite directory entirely.
	paths = append(paths, existingFile(liteDir, "models.yml", "models.yaml")...)
	if len(explicit) > 0 {
		for _, path := range explicit {
			paths = append(paths, expand(path, home))
		}
	} else {
		paths = append(paths, Discover(home, cwd)...)
		project = projectPaths(cwd)
	}
	if preset != "" {
		candidate := expand(preset, home)
		if !strings.ContainsAny(preset, `/\`) {
			candidate = PresetPath(home, preset)
		}
		info, err := os.Stat(candidate)
		if err != nil {
			return nil, fmt.Errorf("preset %q: %w", preset, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("preset %q: not a file", preset)
		}
		paths = append(paths, candidate)
	}
	// The lite config is the highest-precedence layer. It exists for native
	// overrides (for example memory.backend: sqlite) that must not be written
	// into the shared omp config.
	paths = append(paths, existingFile(liteDir, "config.yml", "config.yaml")...)
	return LoadProject(project, paths...)
}

// EnvMap returns the process environment as a map for credential lookups.
func EnvMap() map[string]string { return environMap() }

func expand(path, home string) string {
	switch {
	case path == "~":
		return home
	case strings.HasPrefix(path, "~/"):
		return filepath.Join(home, path[2:])
	default:
		return path
	}
}
