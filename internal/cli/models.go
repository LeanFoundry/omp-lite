package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"omp-lite/internal/config"
	"omp-lite/internal/modeldiscovery"
	"omp-lite/internal/store"
)

// RunModels is `omp-lite models`: a port of omp's `omp models` (ls, find,
// refresh) over the models omp-lite can run, from models.yml, the model catalog
// and live discovery, for the providers that have a credential. Discovery
// covers the providers of internal/modeldiscovery: ls and find fetch a
// provider's models when its cache (omp's models.db, read-only, or omp-lite's
// lite/models-cache.db) has none fresh, and refresh always fetches. Only
// refresh runs an apiKey !command; a listing uses a provider with such a key
// from the cache alone. A failed fetch is reported on stderr and does not
// change the exit status. It never prints a secret. It returns 0, 2 for a bad
// flag or too many arguments, or 1 for any other bad request or an unreadable
// configuration. args are everything after "models"; flags may stand anywhere.
func RunModels(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("omp-lite models", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var paths pathList
	var preset string
	var asJSON bool
	fs.Var(&paths, "config", "config file; repeatable")
	fs.StringVar(&preset, "preset", "", "preset name or file")
	fs.BoolVar(&asJSON, "json", false, "print JSON")
	var positional []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(positional) > 2 {
		fmt.Fprintln(stderr, "models: usage: omp-lite models [ls|find|refresh|<provider>] [pattern] [--json]")
		return 2
	}

	action, pattern := "ls", ""
	if len(positional) > 0 {
		switch positional[0] {
		case "ls", "list":
			if len(positional) > 1 {
				pattern = positional[1]
			}
		case "find", "refresh":
			action = positional[0]
			if len(positional) > 1 {
				pattern = positional[1]
			}
		default:
			pattern = positional[0]
		}
	}
	if action == "find" && strings.TrimSpace(pattern) == "" {
		fmt.Fprintln(stderr, "`omp-lite models find` requires a search substring, e.g. `omp-lite models find minimax`")
		return 1
	}

	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(stderr, "models: %v\n", err)
		return 1
	}
	cwd, _ := os.Getwd()
	cfg, err := config.LoadProfile(home, cwd, preset, paths)
	if err != nil {
		fmt.Fprintf(stderr, "models: config: %v\n", err)
		return 1
	}
	catalog, err := config.LoadModelCatalog(config.ModelCatalogPath(home))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "models: model catalog unavailable (%v); resolving from models.yml only\n", err)
	}
	cfg.SetCatalog(catalog)
	var stored map[string]bool
	st, openErr := store.Open(store.Paths{})
	if openErr != nil {
		fmt.Fprintf(stderr, "models: stored credentials: %v\n", openErr)
	} else {
		defer st.Close()
		for _, schema := range st.Schemas() {
			if schema.DB == "agent" && schema.Failed {
				fmt.Fprintf(stderr, "models: stored credentials: %s\n", schema.Note)
			}
		}
		var storedErr error
		if stored, storedErr = st.AvailableProviders(context.Background()); storedErr != nil {
			fmt.Fprintf(stderr, "models: stored credentials: %v\n", storedErr)
		}
	}
	SetKeyAvailable(cfg, st)
	env := envMap()
	if action == "refresh" && !asJSON && isTerminal(stderr) {
		fmt.Fprintln(stderr, "Refreshing models from all providers…")
	}
	discoverModels(context.Background(), cfg, st, action, pattern, env, stored, config.AgentDir(home), stderr)

	available := cfg.ListedModels(func(provider string) bool { return cfg.KeyAvailable(provider, env, stored) })
	filtered := filterModels(available, action, pattern)
	sort.SliceStable(filtered, func(i, j int) bool { return modelLess(filtered[i], filtered[j]) })

	if asJSON {
		return writeModelsJSON(stdout, stderr, filtered)
	}
	if len(available) == 0 {
		fmt.Fprintln(stdout, "No models available. Set API keys in environment variables.")
		return 0
	}
	if len(filtered) == 0 {
		fmt.Fprintf(stdout, "No models matching \"%s\"\n", pattern)
		return 0
	}
	style := stdoutStyled(stdout)
	for i := 0; i < len(filtered); {
		j := i
		for j < len(filtered) && filtered[j].Provider == filtered[i].Provider {
			j++
		}
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "%s %s\n", style.boldCyan(filtered[i].Provider), style.dim(fmt.Sprintf("(%d)", j-i)))
		for _, line := range modelTable(filtered[i:j], style) {
			fmt.Fprintln(stdout, line)
		}
		i = j
	}
	return 0
}

// discoverModels applies live model discovery to cfg for the discovery
// providers that have a credential. Failures go to stderr; the listing carries
// on without them.
func discoverModels(ctx context.Context, cfg *config.Config, st *store.Store, action, pattern string, env map[string]string, stored map[string]bool, agentDir string, stderr io.Writer) {
	// An ls pattern that names a provider is filterModels' exact provider match.
	var only string
	if p, ok := modeldiscovery.Lookup(strings.ToLower(pattern)); ok && action == "ls" {
		only = p.ID
	}
	var providers []string
	for _, p := range modeldiscovery.Providers {
		if cfg.KeyAvailable(p.ID, env, stored) && (only == "" || only == p.ID) {
			providers = append(providers, p.ID)
		}
	}
	if len(providers) == 0 {
		return
	}
	strategy := modeldiscovery.OnlineIfUncached
	if action == "refresh" {
		strategy = modeldiscovery.Online
	}
	results := modeldiscovery.Refresh(ctx, cfg, modeldiscovery.Options{
		Strategy:  strategy,
		Providers: providers,
		AgentDir:  agentDir,
		Key: func(ctx context.Context, provider string) (string, bool) {
			// A listing never runs a key command, as omp's; only refresh does.
			if action != "refresh" && cfg.CredentialAvailability(provider, env).Source == "command" {
				return "", false
			}
			var resolve config.CredentialResolver
			if st != nil {
				resolve = func(ctx context.Context, provider string) (string, bool, error) {
					return storedAPIKey(ctx, cfg, st, provider)
				}
			}
			key, status, err := cfg.APIKeyFor(ctx, provider, env, resolve)
			return key, err == nil && status.Available && key != ""
		},
	})
	for _, r := range results {
		if r.Err != nil && (!r.Skipped || action == "refresh") {
			fmt.Fprintf(stderr, "omp-lite: %s: model discovery failed: %v\n", r.Provider, r.Err)
		}
	}
}

// storedAPIKey picks a provider's stored credential as a session does.
func storedAPIKey(ctx context.Context, cfg *config.Config, st *store.Store, provider string) (string, bool, error) {
	rows, err := st.CredentialRows(ctx, provider)
	if err != nil {
		return "", false, err
	}
	key, ok := store.PickCredential(rows, func(key string) bool {
		for _, p := range cfg.LoginProviders() {
			if p.ID == provider {
				return p.EmptyFallback != nil && *p.EmptyFallback != "" && *p.EmptyFallback == key
			}
		}
		return false
	}, nil)
	return key, ok, nil
}

// isTerminal reports whether w is a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// filterModels applies omp's pattern rule: ls prefers an exact provider match;
// otherwise (and always for find) a case-insensitive substring of
// "provider/id" or of the name.
func filterModels(models []config.ListedModel, action, pattern string) []config.ListedModel {
	needle := strings.ToLower(pattern)
	if needle == "" {
		return append([]config.ListedModel(nil), models...)
	}
	var out []config.ListedModel
	if action != "find" {
		for _, m := range models {
			if strings.ToLower(m.Provider) == needle {
				out = append(out, m)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	for _, m := range models {
		if strings.Contains(strings.ToLower(m.Provider+"/"+m.ID), needle) || strings.Contains(strings.ToLower(m.Name), needle) {
			out = append(out, m)
		}
	}
	return out
}

// modelLess orders by provider, then id, ignoring case first as omp's
// localeCompare does.
func modelLess(a, b config.ListedModel) bool {
	if c := compareFold(a.Provider, b.Provider); c != 0 {
		return c < 0
	}
	return compareFold(a.ID, b.ID) < 0
}

func compareFold(a, b string) int {
	if c := strings.Compare(strings.ToLower(a), strings.ToLower(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// jsonModel is one --json row, in omp's toModelJson field order.
type jsonModel struct {
	Provider      string      `json:"provider"`
	Kind          string      `json:"kind"`
	ID            string      `json:"id"`
	Selector      string      `json:"selector"`
	Name          string      `json:"name"`
	ContextWindow *int        `json:"contextWindow"`
	MaxTokens     *int        `json:"maxTokens"`
	Reasoning     bool        `json:"reasoning"`
	Thinking      []string    `json:"thinking"`
	Input         []string    `json:"input"`
	Cost          jsonCost    `json:"cost"`
	PricingStatus string      `json:"pricingStatus"`
	Compat        interface{} `json:"compat"`
}

type jsonCost struct {
	Input       float64         `json:"input"`
	Output      float64         `json:"output"`
	CacheRead   float64         `json:"cacheRead"`
	CacheWrite  float64         `json:"cacheWrite"`
	LongContext json.RawMessage `json:"longContext,omitempty"`
	TimeBased   json.RawMessage `json:"timeBased,omitempty"`
}

func writeModelsJSON(stdout, stderr io.Writer, models []config.ListedModel) int {
	rows := make([]jsonModel, 0, len(models))
	for _, m := range models {
		status := "unknown"
		if m.Cost != (config.CostConfig{}) {
			status = "fixed"
		} else if m.Pricing.Status != "" {
			status = m.Pricing.Status
		}
		rows = append(rows, jsonModel{
			Provider:      m.Provider,
			Kind:          "chat",
			ID:            m.ID,
			Selector:      m.Provider + "/" + m.ID,
			Name:          m.Name,
			ContextWindow: limit(m.ContextWindow),
			MaxTokens:     limit(m.MaxTokens),
			Reasoning:     m.Reasoning,
			Thinking:      m.Efforts,
			Input:         m.Input,
			Cost:          jsonCost{m.Cost.Input, m.Cost.Output, m.Cost.CacheRead, m.Cost.CacheWrite, m.Pricing.LongContext, m.Pricing.TimeBased},
			PricingStatus: status,
		})
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string][]jsonModel{"models": rows}); err != nil {
		fmt.Fprintf(stderr, "models: %v\n", err)
		return 1
	}
	return 0
}

// limit is a token limit as JSON: null when unknown.
func limit(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

func formatLimit(n int) string {
	if n <= 0 {
		return "-"
	}
	return formatNumber(n)
}

// formatNumber is omp's compact K/M/B count (packages/utils/src/format.ts).
func formatNumber(n int) string {
	// FormatFloat rounds an exact tie (f*4 odd: 1.25, 2.25) to even, JS toFixed up.
	trim1 := func(f float64) string {
		if q := f * 4; q == math.Trunc(q) && math.Mod(q, 2) != 0 {
			f = math.Nextafter(f, math.Inf(1))
		}
		return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0")
	}
	f := float64(n)
	switch {
	case n < 1_000:
		return strconv.Itoa(n)
	case n < 10_000:
		return trim1(f/1e3) + "K"
	case n < 1_000_000:
		return strconv.FormatFloat(math.Round(f/1e3), 'f', 0, 64) + "K"
	case n < 10_000_000:
		return trim1(f/1e6) + "M"
	case n < 1_000_000_000:
		return strconv.FormatFloat(math.Round(f/1e6), 'f', 0, 64) + "M"
	case n < 10_000_000_000:
		return trim1(f/1e9) + "B"
	}
	return strconv.FormatFloat(math.Round(f/1e9), 'f', 0, 64) + "B"
}

var modelColumns = []struct {
	header string
	right  bool
}{{"model", false}, {"context", true}, {"max-out", true}, {"thinking", false}, {"images", false}}

// modelTable renders one provider's models as omp's box table.
func modelTable(models []config.ListedModel, style styler) []string {
	rows := make([][]string, 0, len(models))
	for _, m := range models {
		thinking := "-"
		if len(m.Efforts) > 0 {
			thinking = strings.Join(m.Efforts, ",")
		} else if m.Reasoning {
			thinking = "yes"
		}
		images := "no"
		for _, in := range m.Input {
			if in == "image" {
				images = "yes"
			}
		}
		rows = append(rows, []string{m.ID, formatLimit(m.ContextWindow), formatLimit(m.MaxTokens), thinking, images})
	}
	widths := make([]int, len(modelColumns))
	for i, column := range modelColumns {
		widths[i] = lipgloss.Width(column.header)
		for _, row := range rows {
			widths[i] = max(widths[i], lipgloss.Width(row[i]))
		}
	}
	bar := style.dim("│")
	rule := func(left, middle, right string) string {
		parts := make([]string, len(widths))
		for i, w := range widths {
			parts[i] = strings.Repeat("─", w+2)
		}
		return style.dim(left + strings.Join(parts, middle) + right)
	}
	render := func(cells []string, bold bool) string {
		parts := make([]string, len(cells))
		for i, cell := range cells {
			fill := strings.Repeat(" ", max(0, widths[i]-lipgloss.Width(cell)))
			if modelColumns[i].right {
				cell = fill + cell
			} else {
				cell += fill
			}
			if bold {
				cell = style.bold(cell)
			}
			parts[i] = cell
		}
		return bar + " " + strings.Join(parts, " "+bar+" ") + " " + bar
	}
	headers := make([]string, len(modelColumns))
	for i, column := range modelColumns {
		headers[i] = column.header
	}
	lines := []string{rule("┌", "┬", "┐"), render(headers, true), rule("├", "┼", "┤")}
	for _, row := range rows {
		lines = append(lines, render(row, false))
	}
	return append(lines, rule("└", "┴", "┘"))
}

// styler wraps text in ANSI styles; the zero value styles nothing.
type styler struct{ on bool }

func (s styler) wrap(open, close, text string) string {
	if !s.on {
		return text
	}
	return "\x1b[" + open + "m" + text + "\x1b[" + close + "m"
}
func (s styler) bold(t string) string     { return s.wrap("1", "22", t) }
func (s styler) dim(t string) string      { return s.wrap("2", "22", t) }
func (s styler) boldCyan(t string) string { return s.wrap("1;36", "22;39", t) }

// stdoutStyled styles only when out is a terminal and NO_COLOR is unset.
func stdoutStyled(out io.Writer) styler {
	f, ok := out.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return styler{}
	}
	info, err := f.Stat()
	return styler{on: err == nil && info.Mode()&os.ModeCharDevice != 0}
}
