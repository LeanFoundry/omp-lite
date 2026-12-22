package config

import "path/filepath"

// PresetPath returns the preset file for a name under the agent directory.
func PresetPath(home, name string) string {
	return filepath.Join(AgentDir(home), "presets", name+".yml")
}
