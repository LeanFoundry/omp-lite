package config

import (
	"cmp"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultThinkingLevel is used when config.yml does not set one.
const DefaultThinkingLevel = "high"

// DefaultApprovalMode matches omp's tools.approvalMode schema default. A
// missing or invalid value therefore keeps omp's default behavior instead of
// turning every shell call into a prompt.
const DefaultApprovalMode = "yolo"

// ignoredTopLevel are live omp settings sections outside the native subset.
// They are recorded for doctor instead of failing the load.
var ignoredTopLevel = map[string]bool{
	"advisor": true, "autolearn": true, "composer": true, "dev": true,
	"disabledProviders": true, "git": true, "lsp": true, "mcp": true,
	"mnemopi": true, "hindsight": true, "providers": true, "recap": true,
	"setupVersion": true, "skills": true, "tier": true,
	"update": true, "modelTags": true, "modelProviderOrder": true,
	"cycleOrder": true, "modelPresets": true, "contextPromotion": true,
	"compaction": true, "approval": true, "disabledExtensions": true,
}

func defaults() *Config {
	return &Config{
		ModelRoles:      map[string]string{},
		Retry:           RetryConfig{ModelFallback: true, MaxRetries: 3, FallbackChains: map[string][]string{}},
		Task:            TaskConfig{AgentModelOverrides: map[string]string{}, AgentModelNulls: map[string]bool{}, SoftRequestBudget: 200, SoftRequestBudgetNotice: true},
		Bash:            BashConfig{Enabled: true, TimeoutSeconds: 300, MaxOutputBytes: 128 << 10, Interceptor: BashInterceptorConfig{Enabled: true}},
		Web:             WebConfig{Enabled: true},
		UI:              UIConfig{Theme: "dark"},
		TUI:             TUIConfig{Theme: "default", Markdown: true},
		Memory:          MemoryConfig{Backend: "sqlite", AutoRecall: false, AutoRetain: false, RecallBudget: 1200, Embeddings: "off"},
		Secrets:         SecretsConfig{Enabled: "on"},
		Script:          ScriptConfig{Lua: true, HostRuntimes: "auto", TimeoutMS: 30000, MaxOutputBytes: 1 << 20},
		Images:          ImagesConfig{},
		Providers:       map[string]ProviderConfig{},
		DefaultThinking: DefaultThinkingLevel,
		MaxToolRounds:   200,
		roleNulls:       map[string]bool{},
		approvalMode:    DefaultApprovalMode,
		approval:        map[string]string{},
		catalog:         map[string][]ModelConfig{},
	}
}

// Load loads one immutable snapshot from explicit files, lowest precedence
// first. A path whose base name is models.yml/models.yaml contributes provider
// definitions; every other path contributes settings. Missing files are an
// error: discovery hands Load only paths that exist.
func Load(paths ...string) (*Config, error) {
	return LoadWithEnv(environMap(), paths...)
}

// LoadProject is Load for a session in a checkout: settings layers listed in
// project came from the project's .omp directory and may not set keys that
// run commands or aim credentials.
func LoadProject(project []string, paths ...string) (*Config, error) {
	return loadLayers(environMap(), project, paths)
}

// LoadWithEnv is Load with an injected environment. Tests use it so they never
// mutate process-global state; Load passes os.Environ.
func LoadWithEnv(env map[string]string, paths ...string) (*Config, error) {
	return loadLayers(env, nil, paths)
}

func loadLayers(env map[string]string, project, paths []string) (*Config, error) {
	cfg := defaults()
	for _, path := range paths {
		cfg.projectLayer = slices.Contains(project, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: read %s: %w", path, err)
		}
		var doc yaml.Node
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("config: %s: %w", path, err)
		}
		root := documentRoot(&doc)
		if root == nil {
			cfg.Paths = append(cfg.Paths, path)
			continue
		}
		if root.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("config: %s: top level must be a mapping (got %s)", path, yamlKindName(root))
		}
		cfg.Paths = append(cfg.Paths, path)
		if isModelsPath(path) {
			if err := applyModelsDoc(cfg, path, root); err != nil {
				return nil, err
			}
			continue
		}
		if err := applySettingsDoc(cfg, path, root); err != nil {
			return nil, err
		}
	}
	cfg.projectLayer = false
	cfg.finalize(env)
	return cfg, nil
}

func documentRoot(doc *yaml.Node) *yaml.Node {
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		return doc.Content[0]
	}
	if doc.Kind == 0 {
		return nil
	}
	if isNullNode(doc) {
		return nil
	}
	return doc
}

func isModelsPath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	return base == "models.yml" || base == "models.yaml"
}

func applySettingsDoc(cfg *Config, file string, root *yaml.Node) error {
	pairs, err := mappingPairs(root)
	if err != nil {
		return fmt.Errorf("config: %s: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "modelRoles":
			if err := applyModelRoles(cfg, file, p.val); err != nil {
				return err
			}
		case "enabledModels":
			list, err := decodeStrings(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: enabledModels: %w", file, err)
			}
			cfg.EnabledModels = list
		case "defaultThinkingLevel":
			level, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: defaultThinkingLevel: %w", file, err)
			}
			if level != "" && !thinkingLevels[level] {
				return fmt.Errorf("config: %s: defaultThinkingLevel: unknown thinking level %q", file, level)
			}
			if level != "" {
				cfg.DefaultThinking = level
			}
		case "bashInterceptor":
			if err := applyBashInterceptor(cfg, file, p.val); err != nil {
				return err
			}
		case "maxToolRounds":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeInt(p.val)
			if err != nil || v < 0 {
				return fmt.Errorf("config: %s: maxToolRounds: must be 0 (no limit) or a positive integer", file)
			}
			cfg.MaxToolRounds = v
		case "retry":
			if err := applyRetry(cfg, file, p.val); err != nil {
				return err
			}
		case "task":
			if err := applyTask(cfg, file, p.val); err != nil {
				return err
			}
		case "bash":
			if err := applyBash(cfg, file, p.val); err != nil {
				return err
			}
		case "web_search":
			if err := applyWeb(cfg, file, p.val); err != nil {
				return err
			}
		case "theme":
			if err := applyTheme(cfg, file, p.val); err != nil {
				return err
			}
		case "tui":
			if err := applyTUI(cfg, file, p.val); err != nil {
				return err
			}
		case "memory":
			if err := applyMemory(cfg, file, p.val); err != nil {
				return err
			}
		case "secrets":
			if err := applySecrets(cfg, file, p.val); err != nil {
				return err
			}
		case "script":
			if err := applyScript(cfg, file, p.val); err != nil {
				return err
			}
		case "images":
			if err := applyImages(cfg, file, p.val); err != nil {
				return err
			}
		case "rerank":
			if err := applyGatewayModel(cfg, file, p.key, &cfg.Rerank, p.val); err != nil {
				return err
			}
		case "embeddings":
			if err := applyGatewayModel(cfg, file, p.key, &cfg.Embeddings, p.val); err != nil {
				return err
			}
		case "statusLine", "statusline":
			if err := applyStatusLine(cfg, file, p.val); err != nil {
				return err
			}
		case "tools":
			if err := applyTools(cfg, file, p.val); err != nil {
				return err
			}
		case "extensions":
			if err := applyExtensions(cfg, file, p.val); err != nil {
				return err
			}
		default:
			if isNullNode(p.val) {
				continue
			}
			// The shared config belongs to the parent omp CLI and grows new
			// sections. Refusing an unknown section would make an otherwise
			// valid omp profile unusable; record it for doctor instead.
			if ignoredTopLevel[p.key] {
				cfg.recordUnknown(file, p.key, "unsupported section (ignored)")
			} else {
				cfg.recordUnknown(file, p.key, "unknown top-level section (ignored)")
			}
		}
	}
	return nil
}

// noEffect marks a key the loader validates and stores but no native code
// reads, so the doctor can name it beside the ignored keys.
const noEffect = "accepted, no native effect"

// projectIgnored marks a key the project's .omp layers may not set.
const projectIgnored = "ignored in project config; set it in the global or lite config"

// projectLoosens marks a project value that is looser than the user's policy.
const projectLoosens = "ignored in project config: a project may only tighten this"

// modeStrictness and policyStrictness rank tools.approvalMode and
// tools.approval values; a value they do not list (yolo, allow, unset,
// unknown) ranks lowest.
var (
	modeStrictness   = map[string]int{"always-ask": 2, "always-ask-cached": 2, "write": 1}
	policyStrictness = map[string]int{"deny": 2, "prompt": 1}
)

// normalizedSetting is a setting's value as the rankings spell it.
func normalizedSetting(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

func (c *Config) recordUnknown(file, path, detail string) {
	entry := file + ":" + path
	if detail != "" {
		entry += " (" + detail + ")"
	}
	c.unknown = append(c.unknown, entry)
}

// applyExtensions accepts omp's `extensions:` flow-style or block sequence of
// paths. The paths are kept for the compatibility reporter; native extensions
// themselves are discovered from the extension roots.
func applyExtensions(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		cfg.Extensions = nil
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		path, err := decodeString(n)
		if err != nil {
			return fmt.Errorf("config: %s: extensions: %w", file, err)
		}
		if path == "" {
			cfg.Extensions = nil
		} else {
			cfg.Extensions = []string{path}
		}
		return nil
	}
	list, err := decodeStrings(n)
	if err != nil {
		return fmt.Errorf("config: %s: extensions: %w", file, err)
	}
	cfg.Extensions = list
	return nil
}

func applyModelRoles(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		// In a project layer a cleared role falls back to the user's, as in
		// omp (projectLayerForMerge).
		if cfg.projectLayer {
			return nil
		}
		for role := range cfg.ModelRoles {
			cfg.roleNulls[role] = true
		}
		cfg.ModelRoles = map[string]string{}
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: modelRoles: %w", file, err)
	}
	for _, p := range pairs {
		if isNullNode(p.val) {
			if cfg.projectLayer {
				continue
			}
			cfg.roleNulls[p.key] = true
			delete(cfg.ModelRoles, p.key)
			continue
		}
		value, err := decodeString(p.val)
		if err != nil {
			return fmt.Errorf("config: %s: modelRoles.%s: %w", file, p.key, err)
		}
		value = strings.TrimSpace(value)
		if value == "" {
			if cfg.projectLayer {
				continue
			}
			cfg.roleNulls[p.key] = true
			delete(cfg.ModelRoles, p.key)
			continue
		}
		cfg.ModelRoles[p.key] = value
		delete(cfg.roleNulls, p.key)
	}
	return nil
}

func applyRetry(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		cfg.Retry = RetryConfig{ModelFallback: true, MaxRetries: 3, FallbackChains: map[string][]string{}}
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: retry: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "modelFallback":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: retry.modelFallback: %w", file, err)
			}
			cfg.Retry.ModelFallback = v
		case "maxRetries":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeInt(p.val)
			if err != nil || v < 0 {
				return fmt.Errorf("config: %s: retry.maxRetries: must be a non-negative integer", file)
			}
			cfg.Retry.MaxRetries = v
		case "fallbackChains":
			if err := applyFallbackChains(cfg, file, p.val); err != nil {
				return err
			}
		default:
			cfg.recordUnknown(file, "retry."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyFallbackChains(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		cfg.Retry.FallbackChains = map[string][]string{}
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: retry.fallbackChains: %w", file, err)
	}
	if cfg.Retry.FallbackChains == nil {
		cfg.Retry.FallbackChains = map[string][]string{}
	}
	for _, p := range pairs {
		if isNullNode(p.val) {
			cfg.Retry.FallbackChains[p.key] = nil
			continue
		}
		list, err := decodeStrings(p.val)
		if err != nil {
			return fmt.Errorf("config: %s: retry.fallbackChains.%s: %w", file, p.key, err)
		}
		cfg.Retry.FallbackChains[p.key] = list
	}
	return nil
}

func applyTask(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		cfg.Task = TaskConfig{AgentModelOverrides: map[string]string{}, AgentModelNulls: map[string]bool{}, SoftRequestBudget: 200, SoftRequestBudgetNotice: true}
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: task: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "enableLsp":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: task.enableLsp: %w", file, err)
			}
			cfg.Task.EnableLSP = v
			cfg.recordUnknown(file, "task.enableLsp", noEffect)
		case "maxRuntimeMs":
			v, err := decodeInt(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: task.maxRuntimeMs: %w", file, err)
			}
			cfg.Task.MaxRuntimeMs = v
		case "softRequestBudget":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeInt(p.val)
			if err != nil || v < 0 {
				return fmt.Errorf("config: %s: task.softRequestBudget: must be 0 (off) or a positive integer", file)
			}
			cfg.Task.SoftRequestBudget = v
		case "softRequestBudgetNotice":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: task.softRequestBudgetNotice: %w", file, err)
			}
			cfg.Task.SoftRequestBudgetNotice = v
		case "agentModelOverrides":
			if isNullNode(p.val) {
				cfg.Task.AgentModelOverrides = map[string]string{}
				cfg.Task.AgentModelNulls = map[string]bool{}
				continue
			}
			entries, err := mappingPairs(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: task.agentModelOverrides: %w", file, err)
			}
			for _, e := range entries {
				if isNullNode(e.val) {
					cfg.Task.AgentModelNulls[e.key] = true
					delete(cfg.Task.AgentModelOverrides, e.key)
					continue
				}
				v, err := decodeString(e.val)
				if err != nil {
					return fmt.Errorf("config: %s: task.agentModelOverrides.%s: %w", file, e.key, err)
				}
				cfg.Task.AgentModelOverrides[e.key] = strings.TrimSpace(v)
				delete(cfg.Task.AgentModelNulls, e.key)
			}
		default:
			cfg.recordUnknown(file, "task."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyBash(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: bash: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "enabled":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: bash.enabled: %w", file, err)
			}
			if cfg.projectLayer && v && !cfg.Bash.Enabled {
				cfg.recordUnknown(file, "bash.enabled", projectLoosens)
				continue
			}
			cfg.Bash.Enabled = v
		case "timeoutSeconds":
			v, err := decodeInt(p.val)
			if err != nil || v <= 0 {
				return fmt.Errorf("config: %s: bash.timeoutSeconds: must be a positive integer", file)
			}
			cfg.Bash.TimeoutSeconds = v
		case "maxOutputBytes":
			v, err := decodeInt(p.val)
			if err != nil || v <= 0 {
				return fmt.Errorf("config: %s: bash.maxOutputBytes: must be a positive integer", file)
			}
			cfg.Bash.MaxOutputBytes = v
		default:
			cfg.recordUnknown(file, "bash."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

// applyBashInterceptor reads omp's bashInterceptor section. omp writes its
// patterns as JavaScript regular expressions; one Go cannot compile (for
// example a lookahead) is skipped with a doctor note instead of failing.
func applyBashInterceptor(cfg *Config, file string, n *yaml.Node) error {
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: bashInterceptor: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "enabled":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: bashInterceptor.enabled: %w", file, err)
			}
			if cfg.projectLayer && !v && cfg.Bash.Interceptor.Enabled {
				cfg.recordUnknown(file, "bashInterceptor.enabled", projectLoosens)
				continue
			}
			cfg.Bash.Interceptor.Enabled = v
		case "patterns":
			if isNullNode(p.val) {
				continue
			}
			if p.val.Kind != yaml.SequenceNode {
				return fmt.Errorf("config: %s: bashInterceptor.patterns: expected a list (got %s)", file, yamlKindName(p.val))
			}
			for i, item := range p.val.Content {
				var rule struct {
					Pattern string `yaml:"pattern"`
					Flags   string `yaml:"flags"`
					Tool    string `yaml:"tool"`
					Message string `yaml:"message"`
				}
				if err := item.Decode(&rule); err != nil || rule.Pattern == "" || rule.Tool == "" {
					return fmt.Errorf("config: %s: bashInterceptor.patterns[%d]: needs pattern and tool", file, i)
				}
				if _, err := regexp.Compile(rule.Pattern); err != nil {
					cfg.recordUnknown(file, fmt.Sprintf("bashInterceptor.patterns[%d]", i), "not a Go regexp (ignored)")
					continue
				}
				cfg.Bash.Interceptor.Patterns = append(cfg.Bash.Interceptor.Patterns, BashInterceptRule(rule))
			}
		default:
			cfg.recordUnknown(file, "bashInterceptor."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyWeb(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: web_search: %w", file, err)
	}
	cfg.Web.Configured = true
	for _, p := range pairs {
		switch p.key {
		case "enabled":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: web_search.enabled: %w", file, err)
			}
			cfg.Web.Enabled = v
		case "models":
			models, err := decodeStrings(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: web_search.models: %w", file, err)
			}
			for _, model := range models {
				if name, ok := strings.CutPrefix(model, "parallel/"); !searchTokens[model] && (!ok || name == "") {
					return fmt.Errorf("config: %s: web_search.models: unknown route %q (use perplexity/search, parallel/<name>, perplexity or parallel)", file, model)
				}
			}
			cfg.Web.Models = models
		case "provider":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: web_search.provider: %w", file, err)
			}
			if strings.TrimSpace(v) == "" {
				return fmt.Errorf("config: %s: web_search.provider: must not be empty", file)
			}
			if cfg.projectLayer {
				cfg.recordUnknown(file, "web_search.provider", projectIgnored)
				continue
			}
			cfg.Web.Provider = strings.TrimSpace(v)
		case "baseUrl", "base_url":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: web_search.baseUrl: %w", file, err)
			}
			if v != "" {
				if err := validateURL(v); err != nil {
					return fmt.Errorf("config: %s: web_search.baseUrl: %w", file, err)
				}
			}
			if cfg.projectLayer {
				cfg.recordUnknown(file, "web_search.baseUrl", projectIgnored)
				continue
			}
			cfg.Web.BaseURL = strings.TrimRight(strings.TrimSpace(v), "/")
		default:
			cfg.recordUnknown(file, "web_search."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyTheme(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		v, err := decodeString(n)
		if err != nil {
			return fmt.Errorf("config: %s: theme: %w", file, err)
		}
		if v != "" {
			cfg.UI.Theme = v
		}
		cfg.recordUnknown(file, "theme", noEffect)
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: theme: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "dark", "light":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: theme.%s: %w", file, p.key, err)
			}
			if p.key == "dark" && v != "" {
				cfg.UI.Theme = v
			}
			cfg.recordUnknown(file, "theme."+p.key, noEffect)
		default:
			cfg.recordUnknown(file, "theme."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyImages(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: images: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "describeForTextModels":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: images.describeForTextModels: %w", file, err)
			}
			cfg.Images.DescribeForTextModels = v
			cfg.recordUnknown(file, "images.describeForTextModels", noEffect)
		default:
			// omp's own images.* settings are scalars; a block is a gateway.
			if p.val.Kind != yaml.MappingNode {
				cfg.recordUnknown(file, "images."+p.key, "unsupported key (ignored)")
				continue
			}
			if !imageBackendName.MatchString(p.key) {
				return fmt.Errorf("config: %s: images.%s: a gateway name is 1 to 32 letters, digits, _ or -", file, p.key)
			}
			backend, err := decodeImageBackend(cfg, file, "images."+p.key, cfg.Images.Backends[p.key], p.val)
			if err != nil {
				return err
			}
			if cfg.Images.Backends == nil {
				cfg.Images.Backends = map[string]ImageBackendConfig{}
			}
			cfg.Images.Backends[p.key] = backend
		}
	}
	return nil
}

// applyGatewayModel merges a rerank or embeddings section into out. A project
// layer may only choose the model: provider and baseUrl aim a credential.
func applyGatewayModel(cfg *Config, file, section string, out *GatewayModel, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: %s: %w", file, section, err)
	}
	for _, p := range pairs {
		key := section + "." + p.key
		field := map[string]*string{"provider": &out.Provider, "model": &out.Model, "baseUrl": &out.BaseURL, "base_url": &out.BaseURL}[p.key]
		if field == nil {
			cfg.recordUnknown(file, key, "unsupported key (ignored)")
			continue
		}
		v, err := decodeString(p.val)
		if err != nil {
			return fmt.Errorf("config: %s: %s: %w", file, key, err)
		}
		v = strings.TrimSpace(v)
		if field == &out.BaseURL && v != "" {
			if err := validateURL(v); err != nil {
				return fmt.Errorf("config: %s: %s: %w", file, key, err)
			}
			v = strings.TrimRight(v, "/")
		}
		if cfg.projectLayer && field != &out.Model {
			cfg.recordUnknown(file, key, projectIgnored)
			continue
		}
		*field = v
	}
	return nil
}

// GatewayAddress is the address of g: its own baseUrl, or the one of its
// provider in models.yml.
func (c *Config) GatewayAddress(g GatewayModel) string {
	if g.BaseURL != "" {
		return g.BaseURL
	}
	return c.Providers[g.Provider].BaseURL
}

// imageBackendName keeps <name>_generate_image a valid tool name.
var imageBackendName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ImageBackend returns the images.<name> block with its defaults: the address
// and the credential come from the provider of the same name in models.yml.
func (c *Config) ImageBackend(name string) ImageBackendConfig {
	backend := c.Images.Backends[name]
	if backend.BaseURL == "" {
		backend.BaseURL = c.Providers[name].BaseURL
	}
	if backend.CredentialProvider == "" {
		backend.CredentialProvider = name
	}
	return backend
}

// decodeImageBackend replaces prev with the decoded block. A project layer
// cannot set the endpoint or credential provider, so those two keep prev.
func decodeImageBackend(cfg *Config, file, prefix string, prev ImageBackendConfig, n *yaml.Node) (ImageBackendConfig, error) {
	var out ImageBackendConfig
	if cfg.projectLayer {
		out.BaseURL, out.CredentialProvider = prev.BaseURL, prev.CredentialProvider
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return out, fmt.Errorf("config: %s: %s: %w", file, prefix, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "model":
			v, err := decodeString(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: %s.model: %w", file, prefix, err)
			}
			out.Model = strings.TrimSpace(v)
		case "baseUrl", "base_url":
			v, err := decodeString(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: %s.baseUrl: %w", file, prefix, err)
			}
			if v != "" {
				if err := validateURL(v); err != nil {
					return out, fmt.Errorf("config: %s: %s.baseUrl: %w", file, prefix, err)
				}
			}
			if cfg.projectLayer {
				cfg.recordUnknown(file, prefix+".baseUrl", projectIgnored)
				continue
			}
			out.BaseURL = strings.TrimRight(strings.TrimSpace(v), "/")
		case "credentialProvider", "credential_provider", "provider":
			v, err := decodeString(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: %s.credentialProvider: %w", file, prefix, err)
			}
			if strings.TrimSpace(v) == "" {
				return out, fmt.Errorf("config: %s: %s.credentialProvider: must not be empty", file, prefix)
			}
			if cfg.projectLayer {
				cfg.recordUnknown(file, prefix+".credentialProvider", projectIgnored)
				continue
			}
			out.CredentialProvider = strings.TrimSpace(v)
		default:
			return out, fmt.Errorf("config: %s: %s: unknown key %q (supported: model, baseUrl, credentialProvider/provider)", file, prefix, p.key)
		}
	}
	return out, nil
}

var searchTokens = map[string]bool{
	"perplexity": true, "parallel": true,
	"perplexity/search": true,
}

var statusLinePresets = map[string]bool{
	"default": true, "minimal": true, "compact": true, "full": true,
	"nerd": true, "ascii": true, "custom": true,
}

var statusLineSegments = map[string]bool{
	"pi": true, "status": true, "model": true, "mode": true, "path": true,
	"git": true, "pr": true, "subagents": true, "token_in": true,
	"token_out": true, "token_total": true, "token_rate": true, "cost": true,
	"context_pct": true, "context_total": true, "time_spent": true,
	"time": true, "session": true, "hostname": true, "cache_read": true,
	"cache_write": true, "cache_hit": true, "cache": true, "session_name": true,
	"usage": true, "collab": true, "stream": true, "vim": true, "tree": true,
	"diff": true,
}

var statusLineSeparators = map[string]bool{
	"powerline": true, "powerline-thin": true, "slash": true, "pipe": true,
	"block": true, "none": true, "ascii": true,
}

var contextLineModes = map[string]bool{
	"off": true, "percentage": true, "annotated": true, "embedded": true,
}

// applyStatusLine parses statusLine.* (or the legacy lowercase statusline).
// A scalar value is the legacy shell command hook.
func applyStatusLine(cfg *Config, file string, n *yaml.Node) error {
	if cfg.projectLayer && n.Kind == yaml.ScalarNode && !isNullNode(n) {
		cfg.recordUnknown(file, "statusLine", projectIgnored)
		return nil
	}
	cfg.StatusLine.Configured = true
	if isNullNode(n) {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		command, err := decodeString(n)
		if err != nil {
			return fmt.Errorf("config: %s: statusLine: %w", file, err)
		}
		cfg.StatusLine.Command = strings.TrimSpace(command)
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: statusLine: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "preset":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.preset: %w", file, err)
			}
			if v != "" && !statusLinePresets[v] {
				return fmt.Errorf("config: %s: statusLine.preset: unknown preset %q", file, v)
			}
			cfg.StatusLine.Preset = v
		case "leftSegments", "rightSegments":
			segments, err := decodeStrings(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.%s: %w", file, p.key, err)
			}
			for _, segment := range segments {
				if !statusLineSegments[segment] {
					return fmt.Errorf("config: %s: statusLine.%s: unknown segment %q", file, p.key, segment)
				}
			}
			if p.key == "leftSegments" {
				cfg.StatusLine.LeftSegments = segments
			} else {
				cfg.StatusLine.RightSegments = segments
			}
		case "separator":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.separator: %w", file, err)
			}
			if v != "" && !statusLineSeparators[v] {
				return fmt.Errorf("config: %s: statusLine.separator: unknown separator %q", file, v)
			}
			cfg.StatusLine.Separator = v
		case "segmentOptions":
			options, err := decodeStatusLineOptions(file, p.val)
			if err != nil {
				return err
			}
			cfg.StatusLine.SegmentOptions = options
		case "showHookStatus":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.showHookStatus: %w", file, err)
			}
			cfg.StatusLine.ShowHookStatus = v
			cfg.recordUnknown(file, "statusLine.showHookStatus", noEffect)
		case "sessionAccent":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.sessionAccent: %w", file, err)
			}
			cfg.StatusLine.SessionAccent = v
			cfg.recordUnknown(file, "statusLine.sessionAccent", noEffect)
		case "transparent":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.transparent: %w", file, err)
			}
			cfg.StatusLine.Transparent = v
			cfg.recordUnknown(file, "statusLine.transparent", noEffect)
		case "compactThinkingLevel":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.compactThinkingLevel: %w", file, err)
			}
			cfg.StatusLine.CompactThinkingLevel = v
		case "contextLine":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.contextLine: %w", file, err)
			}
			if v != "" && !contextLineModes[v] {
				return fmt.Errorf("config: %s: statusLine.contextLine: unknown mode %q", file, v)
			}
			cfg.StatusLine.ContextLine = v
			cfg.recordUnknown(file, "statusLine.contextLine", noEffect)
		case "command":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: statusLine.command: %w", file, err)
			}
			if cfg.projectLayer {
				cfg.recordUnknown(file, "statusLine.command", projectIgnored)
				continue
			}
			cfg.StatusLine.Command = strings.TrimSpace(v)
		default:
			cfg.recordUnknown(file, "statusLine."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func decodeStatusLineOptions(file string, n *yaml.Node) (StatusLineOptions, error) {
	var out StatusLineOptions
	if isNullNode(n) {
		return out, nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return out, fmt.Errorf("config: %s: statusLine.segmentOptions: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "model":
			sub, err := mappingPairs(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model: %w", file, err)
			}
			for _, q := range sub {
				switch q.key {
				case "showThinkingLevel":
					v, err := decodeBool(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model.showThinkingLevel: %w", file, err)
					}
					out.Model.ShowThinkingLevel = &v
				case "showProvider":
					v, err := decodeBool(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model.showProvider: %w", file, err)
					}
					out.Model.ShowProvider = &v
				case "display":
					v, err := decodeString(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model.display: %w", file, err)
					}
					switch v {
					case "", "name", "id", "full":
						out.Model.Display = v
					default:
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model.display: unknown value %q", file, v)
					}
				case "maxLength":
					v, err := decodeInt(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model.maxLength: %w", file, err)
					}
					out.Model.MaxLength = v
				default:
					return out, fmt.Errorf("config: %s: statusLine.segmentOptions.model: unknown key %q", file, q.key)
				}
			}
		case "path":
			sub, err := mappingPairs(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: statusLine.segmentOptions.path: %w", file, err)
			}
			for _, q := range sub {
				switch q.key {
				case "abbreviate":
					v, err := decodeBool(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.path.abbreviate: %w", file, err)
					}
					out.Path.Abbreviate = &v
				case "maxLength":
					v, err := decodeInt(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.path.maxLength: %w", file, err)
					}
					out.Path.MaxLength = v
				case "stripWorkPrefix":
					v, err := decodeBool(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.path.stripWorkPrefix: %w", file, err)
					}
					out.Path.StripWorkPrefix = &v
				default:
					return out, fmt.Errorf("config: %s: statusLine.segmentOptions.path: unknown key %q", file, q.key)
				}
			}
		case "git":
			sub, err := mappingPairs(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: statusLine.segmentOptions.git: %w", file, err)
			}
			for _, q := range sub {
				v, err := decodeBool(q.val)
				if err != nil {
					return out, fmt.Errorf("config: %s: statusLine.segmentOptions.git.%s: %w", file, q.key, err)
				}
				switch q.key {
				case "showBranch":
					out.Git.ShowBranch = &v
				case "showStaged":
					out.Git.ShowStaged = &v
				case "showUnstaged":
					out.Git.ShowUnstaged = &v
				case "showUntracked":
					out.Git.ShowUntracked = &v
				default:
					return out, fmt.Errorf("config: %s: statusLine.segmentOptions.git: unknown key %q", file, q.key)
				}
			}
		case "time":
			sub, err := mappingPairs(p.val)
			if err != nil {
				return out, fmt.Errorf("config: %s: statusLine.segmentOptions.time: %w", file, err)
			}
			for _, q := range sub {
				switch q.key {
				case "format":
					v, err := decodeString(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.time.format: %w", file, err)
					}
					if v != "" && v != "12h" && v != "24h" {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.time.format: must be 12h or 24h", file)
					}
					out.Time.Format = v
				case "showSeconds":
					v, err := decodeBool(q.val)
					if err != nil {
						return out, fmt.Errorf("config: %s: statusLine.segmentOptions.time.showSeconds: %w", file, err)
					}
					out.Time.ShowSeconds = &v
				default:
					return out, fmt.Errorf("config: %s: statusLine.segmentOptions.time: unknown key %q", file, q.key)
				}
			}
		case "usage":
			// showResetCredits has no native equivalent yet; accept and ignore.
			if _, err := mappingPairs(p.val); err != nil {
				return out, fmt.Errorf("config: %s: statusLine.segmentOptions.usage: %w", file, err)
			}
		default:
			return out, fmt.Errorf("config: %s: statusLine.segmentOptions: unknown key %q", file, p.key)
		}
	}
	return out, nil
}

func validateURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if !parsed.IsAbs() || parsed.Host == "" {
		return fmt.Errorf("must be an absolute URL, got %q", raw)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("unsupported scheme %q", parsed.Scheme)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" || parsed.User != nil {
		return fmt.Errorf("must not carry query, fragment, or credentials")
	}
	return nil
}

func applyTools(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: tools: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "approvalMode":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: tools.approvalMode: %w", file, err)
			}
			if cfg.projectLayer {
				next, cur := modeStrictness[normalizedSetting(v)], modeStrictness[normalizedSetting(cfg.approvalMode)]
				if next < cur {
					cfg.recordUnknown(file, "tools.approvalMode", projectLoosens)
				}
				if next <= cur {
					continue
				}
			}
			cfg.approvalMode = v
		case "approval":
			if isNullNode(p.val) {
				if cfg.projectLayer && len(cfg.approval) > 0 {
					cfg.recordUnknown(file, "tools.approval", projectLoosens)
					continue
				}
				cfg.approval = map[string]string{}
				continue
			}
			entries, err := mappingPairs(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: tools.approval: %w", file, err)
			}
			for _, e := range entries {
				v, err := decodeString(e.val)
				if err != nil {
					return fmt.Errorf("config: %s: tools.approval.%s: %w", file, e.key, err)
				}
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "allow", "deny", "prompt":
				default:
					// Kept for omp compatibility, where the tool ignores it.
					cfg.recordUnknown(file, "tools.approval."+e.key, fmt.Sprintf("unsupported %q (use allow, deny or prompt); ignored", v))
				}
				if cfg.projectLayer {
					next, cur := normalizedSetting(v), normalizedSetting(cfg.approval[e.key])
					if policyStrictness[next] <= policyStrictness[cur] {
						if next != cur {
							cfg.recordUnknown(file, "tools.approval."+e.key, projectLoosens)
						}
						continue
					}
				}
				cfg.approval[e.key] = v
			}
		default:
			cfg.recordUnknown(file, "tools."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

// finalize derives the gateway, search routes and the supported-model
// view. It is the last step of Load; SetCatalog re-runs the model view.
func (c *Config) finalize(env map[string]string) {
	c.refreshUnsupported()
	if !validApprovalMode(c.approvalMode) {
		c.approvalMode = DefaultApprovalMode
	}
	c.gateway = envFirst(env, envNativeGateway, envNativeGatewayPI)
	c.searchRoutes = searchRoutesFor(env)
}

func (c *Config) refreshUnsupported() {
	c.unsupported = c.unsupported[:0]
	for provider, p := range c.Providers {
		for _, m := range p.Models {
			eff := applyOverride(m, pickOverride(p, m.ID))
			api := eff.API
			if api == "" {
				api = p.API
			}
			if api == "" || apiSupported(provider, api) {
				continue
			}
			c.unsupported = append(c.unsupported, UnsupportedModel{
				Provider: provider,
				Model:    m.ID,
				API:      api,
				Reason:   fmt.Sprintf("api %q has no native transport", api),
			})
		}
	}
}

// UnknownKeys returns non-fatal unknown/ignored key paths for doctor.
func (c *Config) UnknownKeys() []string { return append([]string(nil), c.unknown...) }

// UnsupportedModels returns configured models the native transports cannot
// speak. Catalog-only models are reported through skipped chain entries.
func (c *Config) UnsupportedModels() []UnsupportedModel {
	out := append([]UnsupportedModel(nil), c.unsupported...)
	slices.SortFunc(out, func(a, b UnsupportedModel) int {
		return cmp.Or(strings.Compare(a.Provider, b.Provider), strings.Compare(a.Model, b.Model), strings.Compare(a.Reason, b.Reason))
	})
	return out
}

// NativeGateway is the resolved native gateway base URL.
func (c *Config) NativeGateway() string { return c.gateway }

// SearchRoutes is the configured web-search route list.
func (c *Config) SearchRoutes() []string { return append([]string(nil), c.searchRoutes...) }

// ApprovalMode is tools.approvalMode. An unknown value falls back to omp's
// schema default, yolo, matching resolveApprovalFromContext.
func (c *Config) ApprovalMode() string {
	if validApprovalMode(c.approvalMode) {
		return strings.ToLower(strings.TrimSpace(c.approvalMode))
	}
	return DefaultApprovalMode
}

func validApprovalMode(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "always-ask", "always-ask-cached", "write", "yolo":
		return true
	default:
		return false
	}
}

// Approvals returns a copy of tools.approval.
func (c *Config) Approvals() map[string]string {
	out := make(map[string]string, len(c.approval))
	for k, v := range c.approval {
		out[k] = v
	}
	return out
}

// RoleCleared reports whether a role was explicitly set to null.
func (c *Config) RoleCleared(role string) bool { return c.roleNulls[role] }

// ModelRoleNames returns the configured role names in sorted order.
func (c *Config) ModelRoleNames() []string {
	names := make([]string, 0, len(c.ModelRoles))
	for name := range c.ModelRoles {
		names = append(names, name)
	}
	sortStrings(names)
	return names
}

func mappingPairs(n *yaml.Node) ([]yamlPair, error) {
	if n != nil {
		n = resolveAlias(n)
	}
	if n == nil || isNullNode(n) {
		return nil, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a mapping (got %s)", yamlKindName(n))
	}
	return expandMapping(n, 0)
}

// maxMergeDepth bounds nested merge keys, so a cyclic anchor ends in an error.
const maxMergeDepth = 32

// expandMapping lists the pairs of a mapping. A `<<` merge key contributes the
// pairs of its mapping, or of each mapping in its sequence, ahead of the
// mapping's own pairs; a key the mapping sets itself, or an earlier merged
// mapping sets, wins. yaml.v3 expands merges only when decoding into a map or
// struct, never into a yaml.Node.
func expandMapping(n *yaml.Node, depth int) ([]yamlPair, error) {
	if depth > maxMergeDepth {
		return nil, fmt.Errorf("line %d: merge keys nest too deep", n.Line)
	}
	own := make([]yamlPair, 0, len(n.Content)/2)
	seen := map[string]bool{}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		keyNode, valNode := n.Content[i], n.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: mapping keys must be scalars", keyNode.Line)
		}
		if keyNode.Tag == "!!merge" {
			merges = append(merges, valNode)
			continue
		}
		own = append(own, yamlPair{key: keyNode.Value, val: resolveAlias(valNode)})
		seen[keyNode.Value] = true
	}
	var pairs []yamlPair
	for _, merge := range merges {
		sources := []*yaml.Node{merge}
		if target := resolveAlias(merge); target.Kind == yaml.SequenceNode {
			sources = target.Content
		}
		for _, source := range sources {
			source = resolveAlias(source)
			if source.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("line %d: merge key value must be a mapping or a sequence of mappings", source.Line)
			}
			merged, err := expandMapping(source, depth+1)
			if err != nil {
				return nil, err
			}
			for _, p := range merged {
				if !seen[p.key] {
					seen[p.key] = true
					pairs = append(pairs, p)
				}
			}
		}
	}
	return append(pairs, own...), nil
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

type yamlPair struct {
	key string
	val *yaml.Node
}

func isNullNode(n *yaml.Node) bool {
	return n == nil || n.Kind == 0 || (n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

func decodeString(n *yaml.Node) (string, error) {
	if isNullNode(n) {
		return "", nil
	}
	if n.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("expected a string (got %s)", yamlKindName(n))
	}
	return n.Value, nil
}

func decodeBool(n *yaml.Node) (bool, error) {
	if isNullNode(n) {
		return false, nil
	}
	var v bool
	if err := n.Decode(&v); err != nil {
		return false, fmt.Errorf("expected a boolean: %w", err)
	}
	return v, nil
}

func decodeInt(n *yaml.Node) (int, error) {
	if isNullNode(n) {
		return 0, nil
	}
	var v int
	if err := n.Decode(&v); err != nil {
		return 0, fmt.Errorf("expected an integer: %w", err)
	}
	return v, nil
}

func decodeStrings(n *yaml.Node) ([]string, error) {
	if isNullNode(n) {
		return nil, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("expected a list (got %s)", yamlKindName(n))
	}
	out := make([]string, 0, len(n.Content))
	for _, item := range n.Content {
		item = resolveAlias(item)
		if isNullNode(item) {
			continue
		}
		if item.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: list entries must be strings (scoped objects are not supported by the native subset)", item.Line)
		}
		out = append(out, item.Value)
	}
	return out, nil
}

func yamlKindName(n *yaml.Node) string {
	switch n.Kind {
	case yaml.MappingNode:
		return "mapping"
	case yaml.SequenceNode:
		return "list"
	case yaml.ScalarNode:
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	}
	return "empty"
}

func environMap() map[string]string {
	pairs := os.Environ()
	out := make(map[string]string, len(pairs))
	for _, pair := range pairs {
		if i := strings.IndexByte(pair, '='); i > 0 {
			out[pair[:i]] = pair[i+1:]
		}
	}
	return out
}

func envFirst(env map[string]string, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(env[key]); v != "" {
			return v
		}
	}
	return ""
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func applyTUI(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: tui: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "theme":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: tui.theme: %w", file, err)
			}
			if v == "" {
				continue // an empty value keeps the default
			}
			if v != "default" && v != "dark" && v != "light" && v != "auto" {
				return fmt.Errorf("config: %s: tui.theme: unsupported %q (use default, dark, light or auto)", file, v)
			}
			cfg.TUI.Theme = v
			cfg.recordUnknown(file, "tui.theme", noEffect)
		case "markdown":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: tui.markdown: %w", file, err)
			}
			cfg.TUI.Markdown = v
		case "plain":
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: tui.plain: %w", file, err)
			}
			cfg.TUI.Plain = v
		default:
			cfg.recordUnknown(file, "tui."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyMemory(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: memory: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "backend":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: memory.backend: %w", file, err)
			}
			if v == "" {
				continue // an empty value keeps the default
			}
			switch v {
			case "sqlite", "local", "off", "mnemopi", "hindsight":
				cfg.Memory.Backend = v
			default:
				return fmt.Errorf("config: %s: memory.backend: unsupported %q (use sqlite, local, off, mnemopi or hindsight)", file, v)
			}
		case "dbPath":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: memory.dbPath: %w", file, err)
			}
			if cfg.projectLayer {
				cfg.recordUnknown(file, "memory.dbPath", projectIgnored)
				continue
			}
			cfg.Memory.DBPath = v
		case "autoRecall":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: memory.autoRecall: %w", file, err)
			}
			if cfg.projectLayer && v {
				cfg.recordUnknown(file, "memory.autoRecall", projectLoosens)
				continue
			}
			cfg.Memory.AutoRecall = v
		case "autoRetain":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: memory.autoRetain: %w", file, err)
			}
			if cfg.projectLayer && v {
				cfg.recordUnknown(file, "memory.autoRetain", projectLoosens)
				continue
			}
			cfg.Memory.AutoRetain = v
		case "recallBudget":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeInt(p.val)
			if err != nil || v < 0 {
				return fmt.Errorf("config: %s: memory.recallBudget: must be a non-negative integer", file)
			}
			cfg.Memory.RecallBudget = v
		case "embeddings":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: memory.embeddings: %w", file, err)
			}
			if v == "" {
				continue // an empty value keeps the default
			}
			switch v {
			case "off", "remote":
				cfg.Memory.Embeddings = v
				if v != "off" {
					cfg.recordUnknown(file, "memory.embeddings", noEffect)
				}
			default:
				return fmt.Errorf("config: %s: memory.embeddings: unsupported %q (use off or remote)", file, v)
			}
		default:
			cfg.recordUnknown(file, "memory."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

// redactionStrictness ranks secrets.enabled; off ranks lowest.
var redactionStrictness = map[string]int{"on": 2, "auto": 1}

func applySecrets(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: secrets: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "enabled":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: secrets.enabled: %w", file, err)
			}
			if v == "" {
				continue // an empty value keeps the default
			}
			switch v {
			case "auto", "on", "off":
			case "true":
				v = "on"
			case "false":
				v = "off"
			default:
				return fmt.Errorf("config: %s: secrets.enabled: unsupported %q (use auto, on or off)", file, v)
			}
			if cfg.projectLayer && redactionStrictness[v] < redactionStrictness[cfg.Secrets.Enabled] {
				cfg.recordUnknown(file, "secrets.enabled", projectLoosens)
				continue
			}
			cfg.Secrets.Enabled = v
		default:
			cfg.recordUnknown(file, "secrets."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}

func applyScript(cfg *Config, file string, n *yaml.Node) error {
	if isNullNode(n) {
		return nil
	}
	pairs, err := mappingPairs(n)
	if err != nil {
		return fmt.Errorf("config: %s: script: %w", file, err)
	}
	for _, p := range pairs {
		switch p.key {
		case "lua":
			if isNullNode(p.val) {
				continue // a null value keeps the current setting
			}
			v, err := decodeBool(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: script.lua: %w", file, err)
			}
			cfg.Script.Lua = v
		case "hostRuntimes":
			v, err := decodeString(p.val)
			if err != nil {
				return fmt.Errorf("config: %s: script.hostRuntimes: %w", file, err)
			}
			if v == "" {
				continue // an empty value keeps the default
			}
			switch v {
			case "auto", "off":
				cfg.Script.HostRuntimes = v
			default:
				return fmt.Errorf("config: %s: script.hostRuntimes: unsupported %q (use auto or off)", file, v)
			}
		case "timeoutMs":
			v, err := decodeInt(p.val)
			if err != nil || v <= 0 {
				return fmt.Errorf("config: %s: script.timeoutMs: must be a positive integer", file)
			}
			cfg.Script.TimeoutMS = v
		case "maxOutputBytes":
			v, err := decodeInt(p.val)
			if err != nil || v <= 0 {
				return fmt.Errorf("config: %s: script.maxOutputBytes: must be a positive integer", file)
			}
			cfg.Script.MaxOutputBytes = v
		default:
			cfg.recordUnknown(file, "script."+p.key, "unsupported key (ignored)")
		}
	}
	return nil
}
