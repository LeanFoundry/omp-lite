// Package cli holds standalone commands that run without starting the agent:
// the configuration doctor and its report.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"omp-lite/internal/browser"
	"omp-lite/internal/config"
	"omp-lite/internal/mcp"
	"omp-lite/internal/secrets"
	"omp-lite/internal/store"
	"omp-lite/internal/tools"
	"omp-lite/internal/websearch"
)

type pathList []string

func (p *pathList) String() string { return strings.Join(*p, ",") }
func (p *pathList) Set(value string) error {
	*p = append(*p, value)
	return nil
}

// RunDoctor prints the resolved configuration, unsupported entries, credential
// availability (never values), catalog age and SQLite schema versions. It
// returns 0 when the default role resolves, 1 otherwise.
func RunDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("omp-lite doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var paths pathList
	var preset string
	fs.Var(&paths, "config", "config file; repeatable")
	fs.StringVar(&preset, "preset", "", "preset name or file")
	fs.Bool("check", true, "report configuration checks only (the default; accepted and ignored)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "doctor: %v\n", err)
		return 1
	}
	cwd, _ := os.Getwd()
	cfg, err := config.LoadProfile(home, cwd, preset, paths)
	if err != nil {
		fmt.Fprintf(stderr, "doctor: config: %v\n", err)
		return 1
	}

	st, openErr := store.OpenReadOnly(store.Paths{})
	if openErr == nil {
		defer st.Close()
	}
	catalog, catalogErr := config.LoadModelCatalog(config.ModelCatalogPath(home))
	cfg.SetCatalog(catalog)
	SetKeyAvailable(cfg, st)

	printReport(stdout, cfg, st, home, catalogErr, openErr)

	if _, err := cfg.ResolveRole("default"); err != nil {
		fmt.Fprintf(stdout, "\nresult: unusable (%v)\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "\nresult: usable")
	return 0
}

func printReport(out io.Writer, cfg *config.Config, st *store.Store, home string, catalogErr, storeErr error) {
	fmt.Fprintln(out, "omp-lite doctor")
	fmt.Fprintf(out, "home: %s\n", home)
	fmt.Fprintf(out, "config files: %s\n", strings.Join(cfg.Paths, ", "))

	model, err := cfg.ResolveRole("default")
	if err != nil {
		fmt.Fprintf(out, "default model: ERROR %v\n", err)
	} else {
		fmt.Fprintf(out, "default model: %s (api %s)\n", model.Key, model.API)
	}

	fmt.Fprintln(out, "model roles:")
	roles := cfg.ModelRoleNames()
	sort.Strings(roles)
	for _, role := range roles {
		key, err := cfg.ResolveRole(role)
		if err != nil {
			fmt.Fprintf(out, "  %s: ERROR %v\n", role, err)
			continue
		}
		fmt.Fprintf(out, "  %s: %s\n", role, key.Key)
	}

	if unknown := cfg.UnknownKeys(); len(unknown) > 0 {
		fmt.Fprintln(out, "ignored or unsupported keys:")
		for _, key := range unknown {
			fmt.Fprintf(out, "  %s\n", key)
		}
	}

	if unsupported := cfg.UnsupportedModels(); len(unsupported) > 0 {
		fmt.Fprintln(out, "models without a native transport:")
		for _, model := range unsupported {
			fmt.Fprintf(out, "  %s/%s api=%s (%s)\n", model.Provider, model.Model, model.API, model.Reason)
		}
	}

	fmt.Fprintln(out, "fallback entries skipped:")
	env := envMap()
	skipped := 0
	for _, role := range roles {
		for _, entry := range skippedChain(cfg, role) {
			fmt.Fprintf(out, "  %s: %s (%s)\n", role, entry.Key, entry.Reason)
			skipped++
		}
	}
	if skipped == 0 {
		fmt.Fprintln(out, "  none")
	}

	fmt.Fprintln(out, "credentials:")
	providers := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		providers = append(providers, name)
	}
	sort.Strings(providers)
	agentReadOnly := false
	if st != nil {
		for _, schema := range st.Schemas() {
			agentReadOnly = agentReadOnly || (schema.DB == "agent" && !schema.OK && !schema.Missing && !schema.Failed)
		}
	}
	for _, name := range providers {
		status := cfg.CredentialAvailability(name, env)
		detail := status.Detail
		if !status.Available && agentReadOnly {
			detail = strings.TrimPrefix(detail+"; agent.db is open read-only, so a row stored by a newer omp may not be readable", "; ")
		}
		fmt.Fprintf(out, "  %s: %s available=%v (%s)\n", name, status.Source, status.Available, detail)
	}
	if st != nil {
		reportSealed(out, st)
	}

	printImageBackends(out, cfg)
	printGatewayModels(out, cfg)
	printStatusLine(out, cfg)
	printV3Settings(out, cfg, home)

	fmt.Fprintf(out, "search routes: %s\n", searchRouteSummary(cfg, inventoryAgentDir(home)))
	fmt.Fprintf(out, "native gateway: %s\n", orNotSet(cfg.NativeGateway()))
	if chrome, err := browser.Load(browser.LoadOptions{Home: home}); err != nil {
		fmt.Fprintf(out, "CDP endpoint: ERROR %v\n", err)
	} else {
		fmt.Fprintf(out, "CDP endpoint: %s\n", chrome.Endpoint)
	}

	fmt.Fprintln(out, "mcp servers:")
	servers, notes, mcpErr := mcp.Load(mcp.ConfigPath(inventoryAgentDir(home)))
	if mcpErr != nil {
		fmt.Fprintf(out, "  error: %v\n", mcpErr)
	}
	for _, server := range servers {
		target := mcp.DisplayURL(server.URL)
		if server.Type == "stdio" {
			target = server.Command
		}
		fmt.Fprintf(out, "  %s: ok (%s %s)\n", server.Name, server.Type, target)
	}
	for _, note := range notes {
		fmt.Fprintf(out, "  %s: %s (%s)\n", note.Server, note.State, note.Message)
	}
	if len(servers) == 0 && len(notes) == 0 && mcpErr == nil {
		fmt.Fprintln(out, "  none")
	}

	fmt.Fprintln(out, "model catalog:")
	if cat := cfg.ModelCatalog(); cat != nil {
		models := 0
		for _, list := range cat.Providers {
			models += len(list)
		}
		fmt.Fprintf(out, "  %s: %s, generated %s, %d providers, %d models\n", config.ModelCatalogPath(home), cat.Source, cat.GeneratedAt, len(cat.Providers), models)
	} else {
		fmt.Fprintf(out, "  none (%v); models.yml only, unpriced models cost $0\n", catalogErr)
	}

	fmt.Fprintln(out, "SQLite schema versions:")
	if st == nil {
		fmt.Fprintf(out, "  unavailable (%v)\n", storeErr)
		return
	}
	for _, schema := range st.Schemas() {
		state := "ok"
		switch {
		case schema.Missing:
			state = "missing"
		case schema.Failed:
			state = "unavailable"
		case !schema.OK:
			state = "read-only"
		}
		fmt.Fprintf(out, "  %s: v%d %s (%s)\n", schema.DB, schema.Version, state, schema.Note)
	}
}

func printV3Settings(out io.Writer, cfg *config.Config, home string) {
	memoryPath := cfg.Memory.DBPath
	fallback := false
	switch cfg.Memory.Backend {
	case "mnemopi", "hindsight":
		fallback = true
	}
	if memoryPath == "" || fallback {
		memoryPath = filepath.Join(config.LiteDir(home), "memory.db")
	}
	fmt.Fprintln(out, "memory:")
	fmt.Fprintf(out, "  backend: %s\n", cfg.Memory.Backend)
	fmt.Fprintf(out, "  path: %s\n", memoryPath)
	fmt.Fprintf(out, "  autoRecall=%v autoRetain=%v budget=%d embeddings=%s\n",
		cfg.Memory.AutoRecall, cfg.Memory.AutoRetain, cfg.Memory.RecallBudget, cfg.Memory.Embeddings)
	if fallback {
		fmt.Fprintf(out, "  host-only backend %q; startup reports the refusal and continues with SQLite at %s\n", cfg.Memory.Backend, memoryPath)
	}
	fmt.Fprintln(out, "scripting:")
	fmt.Fprintf(out, "  lua=%v hostRuntimes=%s timeoutMs=%d maxOutputBytes=%d\n",
		cfg.Script.Lua, cfg.Script.HostRuntimes, cfg.Script.TimeoutMS, cfg.Script.MaxOutputBytes)
	fmt.Fprintln(out, "tui:")
	fmt.Fprintf(out, "  theme=%s markdown=%v plain=%v\n", cfg.TUI.Theme, cfg.TUI.Markdown, cfg.TUI.Plain)
	printSecrets(out, cfg, home)
	fmt.Fprintln(out, "helper utilities:")
	if dir := tools.HelperDir(); dir != "" {
		fmt.Fprintf(out, "  %s\n", dir)
	} else {
		fmt.Fprintln(out, "  none (host tools only)")
	}
}

// printSecrets reports what the obfuscator scans. It counts patterns, names
// and files only, never a value, and does not create the placeholder key.
func printSecrets(out io.Writer, cfg *config.Config, home string) {
	fmt.Fprintln(out, "secrets:")
	cwd, _ := os.Getwd()
	report, warnings := secrets.Inspect(secrets.Options{
		Mode:     cfg.Secrets.Enabled,
		Env:      os.Environ(),
		AgentDir: inventoryAgentDir(home),
		LiteDir:  config.LiteDir(home),
		Cwd:      cwd,
	})
	switch report.Mode {
	case secrets.ModeOff:
		fmt.Fprintln(out, "  mode: off")
		return
	case secrets.ModeAuto:
		fmt.Fprintln(out, "  mode: auto (prompts only)")
		return
	}
	fmt.Fprintln(out, "  mode: on")
	fmt.Fprintf(out, "  patterns: %d built-in, %d omp-lite\n", report.Builtin, report.Lite)
	fmt.Fprintf(out, "  environment secrets: %d\n", report.Env)
	for _, file := range report.Files {
		if !file.Exists {
			fmt.Fprintf(out, "  %s: not found\n", file.Path)
			continue
		}
		fmt.Fprintf(out, "  %s: %d loaded, %d skipped\n", file.Path, file.Loaded, file.Skipped)
	}
	for _, warning := range warnings {
		fmt.Fprintf(out, "  warning: %s\n", warning)
	}
}

// searchRouteSummary reports the effective route order and endpoints. The
// config.yml web_search.models win, then OMP_SEARCH_ROUTES/web-search.json, then the
// built-in order.
func searchRouteSummary(cfg *config.Config, agentDir string) string {
	if cfg.Web.Provider == "" {
		return "not set up (web_search.provider is not set)"
	}
	base := cfg.NativeGateway()
	models := cfg.SearchRoutes()
	if cfg.Web.Configured {
		if len(cfg.Web.Models) > 0 {
			models = cfg.Web.Models
		}
		if cfg.Web.BaseURL != "" {
			base = cfg.Web.BaseURL
		} else if p, ok := cfg.Providers[cfg.Web.Provider]; ok {
			base = p.BaseURL
		}
	}
	var routes []websearch.Route
	var err error
	if len(models) > 0 {
		routes, err = websearch.BuildRoutes(models, base)
	} else {
		routes, err = websearch.LoadRoutesFromDir(agentDir, base)
	}
	if err != nil {
		return "ERROR " + err.Error()
	}
	parts := make([]string, 0, len(routes))
	for _, route := range routes {
		parts = append(parts, route.Model+" ("+websearch.Endpoint(route)+")")
	}
	return strings.Join(parts, " -> ")
}

// printImageBackends reports the effective model, endpoint and credential
// provider per image gateway without printing the credential itself.
func printImageBackends(out io.Writer, cfg *config.Config) {
	if len(cfg.Images.Backends) == 0 {
		fmt.Fprintln(out, "images: not set up (no images.<name> section)")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Images.Backends)) {
		backend := cfg.ImageBackend(name)
		status := cfg.CredentialAvailability(backend.CredentialProvider, envMap())
		fmt.Fprintf(out, "images.%s: model=%s endpoint=%s credential=%s available=%v\n",
			name, orNotSet(backend.Model), orNotSet(backend.BaseURL), backend.CredentialProvider, status.Available)
	}
}

// printGatewayModels reports the rerank and embeddings sections.
func printGatewayModels(out io.Writer, cfg *config.Config) {
	for _, section := range []struct {
		name    string
		gateway config.GatewayModel
	}{{"rerank", cfg.Rerank}, {"embeddings", cfg.Embeddings}} {
		if !section.gateway.Ready() {
			fmt.Fprintf(out, "%s: not set up (%s.provider and %s.model are needed)\n", section.name, section.name, section.name)
			continue
		}
		status := cfg.CredentialAvailability(section.gateway.Provider, envMap())
		fmt.Fprintf(out, "%s: model=%s endpoint=%s credential=%s available=%v\n", section.name, section.gateway.Model,
			orNotSet(cfg.GatewayAddress(section.gateway)), section.gateway.Provider, status.Available)
	}
}

func orNotSet(value string) string {
	if value == "" {
		return "(not set)"
	}
	return value
}

// printStatusLine reports the configured preset and hooks without echoing the
// command text, which may embed secrets.
func printStatusLine(out io.Writer, cfg *config.Config) {
	line := cfg.StatusLine
	if !line.Configured {
		fmt.Fprintln(out, "status line: built-in (statusLine not configured)")
		return
	}
	preset := line.Preset
	if preset == "" {
		preset = "default"
	}
	command := "none"
	if line.Command != "" {
		command = "configured"
	}
	fmt.Fprintf(out, "status line: preset=%s left=%d right=%d command=%s refresh=2s\n",
		preset, len(line.LeftSegments), len(line.RightSegments), command)
}

func skippedChain(cfg *config.Config, role string) []config.SkippedModel {
	_, skipped, err := cfg.ResolveRoleChain(role)
	if err != nil {
		return nil
	}
	return skipped
}

func reportSealed(out io.Writer, st *store.Store) {
	rows, err := st.CredentialRows(context.Background(), "")
	if err != nil {
		fmt.Fprintf(out, "  stored: ERROR %v\n", err)
		return
	}
	sealed := 0
	for _, row := range rows {
		if row.Available {
			continue
		}
		if strings.Contains(strings.ToLower(row.UnavailableReason), "seal") ||
			strings.Contains(strings.ToLower(row.UnavailableReason), "salt") {
			fmt.Fprintf(out, "  stored %s/%s: sealed (%s)\n", row.Provider, row.Type, row.UnavailableReason)
			sealed++
		}
	}
	if sealed == 0 {
		fmt.Fprintln(out, "  sealed: none")
	}
}

func envMap() map[string]string { return config.EnvMap() }

// SetKeyAvailable makes an unset role skip providers without a credential, as
// the running agent does. st may be nil.
func SetKeyAvailable(cfg *config.Config, st *store.Store) {
	cfg.SetKeyAvailable(func() func(string) bool {
		var stored map[string]bool
		if st != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			stored, _ = st.AvailableProviders(ctx)
		}
		env := envMap()
		return func(provider string) bool { return cfg.KeyAvailable(provider, env, stored) }
	})
}
