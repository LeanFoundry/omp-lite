// `extensions`: the native-extension inventory without starting the agent.
//
// Lists every manifest under the shared extension root and the omp-lite
// overlay (valid or not), refused Node/TypeScript entries, and every MCP
// server from <agent dir>/mcp.json, so a refused, OAuth-skipped or disabled
// entry is visible in one place. With -probe each runnable
// extension is started once, handshaken, and shut down; a failed handshake is
// reported and makes the command exit 1.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"omp-lite/internal/config"
	"omp-lite/internal/extension"
	"omp-lite/internal/mcp"
)

// RunExtensions prints the inventory and returns 0, or 1 when any manifest is
// invalid. Nothing is spawned unless `probe` is set.
func RunExtensions(home string, probe bool, stdout, stderr io.Writer) int {
	shared := filepath.Join(inventoryAgentDir(home), "extensions")
	lite := filepath.Join(config.LiteDir(home), "extensions")
	host := &extension.Host{}
	loader := &extension.Loader{Dir: shared}
	invalid := false
	printed := false
	refused := false
	seen := map[string]string{}
	for _, dir := range []string{shared, lite} {
		fmt.Fprintf(stdout, "extension dir: %s\n", dir)
		part := extension.Load(dir, host, extension.DefaultStartupTimeout)
		// Same rule as the session (mergeExtensionLoaders): the first root wins
		// and a later instance with the same name is refused, not listed or probed.
		var kept []*extension.Instance
		for _, inst := range part.Instances {
			if previous, ok := seen[inst.Manifest.Name]; ok {
				part.Errors = append(part.Errors, extension.LoadError{
					Path:    inst.Path,
					Message: fmt.Sprintf("extension name %q is already declared by %s", inst.Manifest.Name, previous),
				})
				continue
			}
			seen[inst.Manifest.Name] = inst.Dir
			kept = append(kept, inst)
		}
		part.Instances = kept
		loader.Instances = append(loader.Instances, part.Instances...)
		for _, loadErr := range part.Errors {
			fmt.Fprintf(stdout, "invalid manifest: %s: %s\n", loadErr.Path, loadErr.Message)
			loader.Errors = append(loader.Errors, loadErr)
			invalid = true
		}
		for _, inst := range part.Instances {
			printExtension(stdout, inst)
			printed = true
		}
		if !printNodeRefusals(dir, lite, stdout) {
			continue
		}
		refused = true
	}
	if !printed && len(loader.Errors) == 0 && !refused {
		fmt.Fprintln(stdout, "no extensions")
	}
	if printMCPInventory(filepath.Join(inventoryAgentDir(home), "mcp.json"), stdout) {
		invalid = true
	}
	if probe {
		if probeExtensions(stdout, stderr, loader, host) {
			invalid = true
		}
	}
	if invalid {
		return 1
	}
	return 0
}

// printNodeRefusals lists Node/TypeScript entries that the native loader
// skipped. A same-named native package under the lite root is named so the
// user can see the replacement path.
func printNodeRefusals(dir, liteDir string, stdout io.Writer) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	found := false
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !nodeExtensionPath(path) {
			continue
		}
		found = true
		name := entry.Name()
		if ext := filepath.Ext(name); ext != "" {
			name = strings.TrimSuffix(name, ext)
		}
		equivalent := ""
		for _, candidate := range []string{filepath.Join(liteDir, name, "extension.json"), filepath.Join(liteDir, name+".json")} {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				equivalent = candidate
				break
			}
		}
		if equivalent != "" {
			fmt.Fprintf(stdout, "unsupported node extension: %s [native equivalent: %s]\n", entry.Name(), equivalent)
		} else {
			fmt.Fprintf(stdout, "unsupported node extension: %s [no native equivalent]\n", entry.Name())
		}
	}
	return found
}

func nodeExtensionPath(path string) bool {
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

func printExtension(stdout io.Writer, inst *extension.Instance) {
	m := inst.Manifest
	fmt.Fprintf(stdout, "%s %s (protocol %d) [ok]\n", m.Name, m.Version, m.ProtocolVersion)
	fmt.Fprintf(stdout, "  command: %s\n", filepath.Join(inst.Dir, m.Command))
	if len(m.Events) > 0 {
		fmt.Fprintf(stdout, "  events: %s\n", strings.Join(m.Events, ", "))
	}
	if len(m.HostServices) > 0 {
		fmt.Fprintf(stdout, "  services: %s\n", strings.Join(m.HostServices, ", "))
	}
	for _, tool := range m.Tools {
		fmt.Fprintf(stdout, "  tool %s (%s)\n", tool.Name, tool.Approval)
	}
}

// probeExtensions starts each loaded manifest, proves the handshake, and then
// shuts every child down. A manifest that cannot start is a probe failure.
func probeExtensions(stdout, stderr io.Writer, loader *extension.Loader, host *extension.Host) (failed bool) {
	defer loader.Close()
	for _, inst := range loader.Instances {
		if err := inst.Ensure(context.Background()); err != nil {
			fmt.Fprintf(stdout, "probe %s: failed: %v\n", inst.Name(), err)
			failed = true
			continue
		}
		names := make([]string, 0, len(inst.Manifest.Tools))
		for _, tool := range inst.Manifest.Tools {
			names = append(names, tool.Name)
		}
		fmt.Fprintf(stdout, "probe %s: running (tools: %s)\n", inst.Name(), strings.Join(names, ", "))
	}
	for _, loadErr := range loader.Errors {
		fmt.Fprintf(stderr, "probe %s: not runnable\n", filepath.Base(loadErr.Path))
	}
	denials := host.Denials()
	for _, denial := range denials {
		fmt.Fprintf(stdout, "probe host call denied: %s\n", denial)
	}
	return failed
}

// printMCPInventory prints one line per server and one per refused entry.
func printMCPInventory(path string, stdout io.Writer) (invalid bool) {
	servers, notes, err := mcp.Load(path)
	if err != nil {
		fmt.Fprintf(stdout, "mcp note: %s: %v\n", path, err)
		return true
	}
	if len(servers) == 0 && len(notes) == 0 {
		return false
	}
	for _, server := range servers {
		target := mcp.DisplayURL(server.URL)
		if server.Type == "stdio" {
			target = server.Command
		}
		fmt.Fprintf(stdout, "mcp %s [ok] %s %s\n", server.Name, server.Type, target)
	}
	sorted := append([]mcp.Note(nil), notes...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Server < sorted[j].Server })
	for _, note := range sorted {
		if note.Server == "" {
			fmt.Fprintf(stdout, "mcp note: %s\n", note.Message)
			continue
		}
		fmt.Fprintf(stdout, "mcp %s [%s] %s\n", note.Server, note.State, note.Message)
		if note.State == "warn" {
			invalid = true
		}
	}
	return invalid
}

// inventoryAgentDir keeps `OMP_AGENT_DIR` first so an isolated agent
// directory lists its own extensions.
func inventoryAgentDir(home string) string {
	if dir := os.Getenv("OMP_AGENT_DIR"); dir != "" {
		return dir
	}
	return config.AgentDir(home)
}
