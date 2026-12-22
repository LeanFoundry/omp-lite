// Package main: host hooks the interactive front ends call. The single primary
// binary carries both front ends; -line ignores the TUI-only hooks.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/login"
	"omp-lite/internal/store"
	"omp-lite/internal/tui"
	"omp-lite/internal/usage"
)

// loopStoreWait bounds a store call the Bubble Tea update loop waits on, so a
// locked database cannot freeze the interface for long.
const loopStoreWait = 300 * time.Millisecond

// historySearch queries the shared prompt store for the TUI history overlay.
// An empty query returns recent prompts; both paths return at most 100 rows
// and never fail the UI.
func (a *app) historySearch(query string) ([]string, error) {
	if a.store == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if strings.TrimSpace(query) == "" {
		return a.store.RecentHistory(ctx, 100)
	}
	return a.store.SearchHistory(ctx, query, 100)
}

// appendPromptHistory records one submitted prompt in the shared store.
func (a *app) appendPromptHistory(prompt string) {
	if a.store == nil || a.sess == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), loopStoreWait)
	defer cancel()
	if err := a.store.AppendHistory(ctx, prompt, a.cwd, a.sess.Header().ID); err != nil {
		a.historyWarn.Do(func() { slog.Warn("prompt history is not recorded", "error", err) })
	}
}

// pickerModels lists the models the Alt+P picker offers, each with the speed
// omp and omp-lite recorded for it in agent.db: the models.yml providers, plus
// the catalog-only providers that have a credential (the rule `omp-lite
// models` uses, which never runs a !command). A missing store only blanks the
// speed columns and hides providers whose only credential is a stored row.
func (a *app) pickerModels() []tui.ModelOption {
	if a.cfg == nil {
		return nil
	}
	var perf map[string]store.ModelPerf
	var stored map[string]bool
	if a.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), loopStoreWait)
		defer cancel()
		perf, _ = a.store.ModelPerf(ctx)
		stored, _ = a.store.AvailableProviders(ctx)
	}
	env := envMap()
	var out []tui.ModelOption
	for _, m := range a.cfg.PickerModels(func(provider string) bool { return a.cfg.KeyAvailable(provider, env, stored) }) {
		selector := m.Provider + "/" + m.Model
		speed := perf[selector]
		out = append(out, tui.ModelOption{
			Selector:      selector,
			Name:          m.Name,
			ContextWindow: m.ContextWindow,
			CostIn:        m.Cost.Input,
			CostOut:       m.Cost.Output,
			Efforts:       m.Efforts,
			Thinking:      m.Thinking,
			TTFT:          time.Duration(speed.TTFTMs * float64(time.Millisecond)),
			TPS:           speed.TPS,

			RequiresEffort: m.RequiresEffort,
		})
	}
	return out
}

// loginOptions lists the providers /login offers from the model catalog.
// Hidden and not-yet-listed providers stay reachable by id.
func (a *app) loginOptions() []tui.LoginOption {
	if a.cfg == nil {
		return nil
	}
	now := time.Now()
	var out []tui.LoginOption
	for _, p := range a.cfg.LoginProviders() {
		disabled := ""
		if p.DisabledAt(now) {
			disabled = p.DisabledReason
		}
		out = append(out, tui.LoginOption{
			ID:           p.ID,
			Name:         p.Name,
			AuthURL:      p.AuthURL,
			Instructions: p.Instructions,
			Prompt:       p.Prompt,
			Placeholder:  p.Placeholder,
			Optional:     p.Validate != nil && p.Validate.Optional,
			Hidden:       p.Hidden || !p.Listed(now) || disabled != "",
			Disabled:     disabled,
		})
	}
	return out
}

// loginBlocked is what /login answers instead of asking for a key when there
// is no agent.db to store it in: only omp creates that database.
func (a *app) loginBlocked() string {
	if a.store != nil {
		missing := false
		for _, schema := range a.store.Schemas() {
			missing = missing || schema.DB == "agent" && schema.Missing
		}
		if !missing {
			return ""
		}
	}
	return "/login needs the agent.db that omp creates, and there is none here.\n" +
		"Create ~/.omp/agent/models.yml with your provider and its key instead:\n" +
		config.GuideURL + "#own-provider"
}

// login normalizes and validates a key typed into /login, stores it in
// agent.db and returns the lines the TUI prints. The key is never part of an
// error or a returned line.
func (a *app) login(ctx context.Context, id, key string) ([]string, error) {
	var p *config.LoginProvider
	if a.cfg != nil {
		for _, candidate := range a.cfg.LoginProviders() {
			if candidate.ID == id {
				p = &candidate
				break
			}
		}
	}
	if p == nil {
		return nil, errors.New("unknown login provider")
	}
	if p.DisabledAt(time.Now()) {
		return nil, fmt.Errorf("%s is turned off: %s", p.ID, p.DisabledReason)
	}
	key, fallback, err := login.Normalize(*p, key)
	if err != nil {
		return nil, err
	}
	var lines []string
	if !fallback {
		if lines, err = login.Validate(ctx, *p, key, login.Options{}); err != nil {
			return nil, err
		}
	}
	if key == "" {
		return append(lines, p.Name+" needs no API key; nothing was stored"), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.New("Login cancelled")
	}
	if a.store == nil {
		return nil, errors.New("agent.db is not available")
	}
	provider := p.StoreAs
	if provider == "" {
		provider = p.ID
	}
	if err := a.store.SaveLoginAPIKey(ctx, provider, key); err != nil {
		return nil, err
	}
	name := p.Name
	if p.ConnectedName != "" {
		name = p.ConnectedName
	}
	lines = append(lines, "Successfully logged in to "+name,
		"Credentials saved to "+filepath.Join(a.home, ".omp", "agent", "agent.db"))
	if status := a.cfg.CredentialAvailability(provider, envMap()); status.Available && !status.YieldsToStored {
		if status.Source == "none" {
			lines = append(lines, "Note: models.yml sets auth: none for "+provider+", so the stored key is not used")
		} else if status.Source == "command" {
			lines = append(lines, "Note: the models.yml apiKey !command takes precedence over the stored key only while its command succeeds")
		} else {
			lines = append(lines, "Note: "+status.Detail+" takes precedence over the stored key")
		}
	}
	if len(a.cfg.CatalogModelIDs(provider)) == 0 && len(a.cfg.Providers[provider].Models) == 0 {
		lines = append(lines, "Note: omp-lite has no models for "+provider+"; the key is stored for omp")
	}
	return lines, nil
}

// usageCost prices one provider usage record with the resolved model's
// per-million-token rates. Unknown models report zero so the status line keeps
// rendering without a price.
func (a *app) usageCost(modelKey string, usage agent.Usage) float64 {
	if a.cfg == nil || modelKey == "" {
		return 0
	}
	model, err := a.cfg.Resolve(modelKey)
	if err != nil {
		return 0
	}
	cost := model.Cost
	total := float64(usage.InputTokens)*cost.Input +
		float64(usage.OutputTokens)*cost.Output +
		float64(usage.CacheReadTokens)*cost.CacheRead +
		float64(usage.CacheWriteTokens)*cost.CacheWrite
	return total / 1_000_000
}

// roleName is the active model role label for the status line.
func (a *app) roleName() string {
	if a.override != "" {
		return "override"
	}
	return "default"
}

// contextWindow is the active model's context window for statusLine
// context_pct/context_total segments.
func (a *app) contextWindow() int {
	if a.cfg == nil {
		return 0
	}
	model, err := a.cfg.Resolve(a.modelName())
	if err != nil {
		return 0
	}
	return model.ContextWindow
}

// statusCommand runs the legacy statusline.command hook with a scrubbed
// environment. It returns at most one line; failures render as empty.
func (a *app) statusCommand() string {
	if a.cfg == nil || strings.TrimSpace(a.cfg.StatusLine.Command) == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	shell := statusShell(runtime.GOOS, os.Getenv("COMSPEC"), a.cfg.StatusLine.Command)
	cmd := exec.CommandContext(ctx, shell[0], shell[1:]...)
	cmd.Dir = a.cwd
	if dir, _ := a.statusDir.Load().(string); dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = scrubbedStatusEnv()
	// A background child that keeps stdout open must not hold Wait past the timeout.
	cmd.WaitDelay = 100 * time.Millisecond
	var captured headBuffer
	cmd.Stdout = &captured
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return ""
	}
	output := captured.buf
	if len(output) > 4096 {
		end := 4096
		for end > 0 && !utf8.RuneStart(output[end]) {
			end--
		}
		output = output[:end]
	}
	line := strings.TrimSpace(string(output))
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	return line
}

// headBuffer keeps the first statusHeadBytes bytes written to it and discards
// the rest, so a chatty statusline command cannot grow memory.
type headBuffer struct{ buf []byte }

// statusHeadBytes is one byte over the 4096 the status line keeps, so the
// truncation below still sees that the output was cut.
const statusHeadBytes = 4097

func (h *headBuffer) Write(p []byte) (int, error) {
	if room := statusHeadBytes - len(h.buf); room > 0 {
		h.buf = append(h.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// statusShell is the argv that runs command through the platform shell: COMSPEC
// (or cmd.exe) with /C on Windows, as the bash tool does, else sh -c.
func statusShell(goos, comspec, command string) []string {
	if goos != "windows" {
		return []string{"sh", "-c", command}
	}
	if comspec == "" {
		comspec = "cmd.exe"
	}
	return []string{comspec, "/C", command}
}

// scrubbedStatusEnv drops credential-shaped variables before running a user
// command, so a statusline script cannot read provider keys by accident.
func scrubbedStatusEnv() []string {
	env := os.Environ()
	out := env[:0]
	for _, entry := range env {
		key := entry
		if idx := strings.IndexByte(key, '='); idx >= 0 {
			key = key[:idx]
		}
		upper := strings.ToUpper(key)
		secret := strings.Contains(upper, "KEY") || strings.Contains(upper, "TOKEN") ||
			strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") ||
			strings.Contains(upper, "CREDENTIAL")
		if !secret {
			out = append(out, entry)
		}
	}
	return out
}

// maxUsageKeys bounds how many keys usageReport tries before it hides the quota.
const maxUsageKeys = 3

// usageReport reads the quota of the model's provider for the status line.
// A key the provider rejects is recorded as refused and the next key is tried,
// each once, as a chat request does. It returns (nil, nil) when the provider
// has no usage source, the key is missing, or every key is rejected, which
// hides the quota; any other failure is returned so the status line keeps the
// last values.
func (a *app) usageReport(ctx context.Context, modelKey string) (*usage.Report, error) {
	if a.cfg == nil {
		return nil, nil
	}
	model, err := a.cfg.Resolve(modelKey)
	if err != nil || !usage.Supports(model.Provider) {
		return nil, nil
	}
	tried := map[string]bool{}
	// A key command that mints a new key per call never runs out of untried keys.
	for attempt := 0; attempt < maxUsageKeys; attempt++ {
		key, err := a.keyFor(ctx, model.Provider)
		if err != nil || key == "" || tried[key] {
			return nil, nil
		}
		tried[key] = true
		fetchCtx, cancel := context.WithTimeout(ctx, usage.RequestTimeout)
		report, err := usage.Fetch(fetchCtx, http.DefaultClient, model.Provider, model.BaseURL, key)
		cancel()
		if !errors.Is(err, usage.ErrUnauthorized) {
			return report, err
		}
		a.keyRejected(model.Provider, key)
	}
	return nil, nil
}
