package mgnano

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// Config is the whole configuration; a config file has the same keys.
type Config struct {
	// Listen is the address mg-nano serves on: host:port or unix:/path.
	// The library ignores it.
	Listen string `yaml:"listen"`
	Auth   Auth   `yaml:"auth"`
	Log    Log    `yaml:"log"`
	// Models are the deployments; a name that repeats is one model group
	// with several deployments.
	Models []Model `yaml:"models"`
	// Env holds SERVING_* tuning variables; the process environment's are
	// not read.
	Env map[string]string `yaml:"env"`
	// Router is serving's "router" settings section, e.g. retries or
	// disable_cooldowns.
	Router map[string]any `yaml:"router"`
}

// Auth lists the keys clients may use. Without keys every caller is
// accepted.
type Auth struct {
	Keys []string `yaml:"keys"`
}

// Log chooses where the process log and the call log go.
type Log struct {
	// Output is stderr (default), stdout or file.
	Output string `yaml:"output"`
	// File is the log file when Output is file; appended, mode 0600.
	File string `yaml:"file"`
	// Format is json (default) or text for the process log.
	Format string `yaml:"format"`
	// Level is debug, info (default), warn or error.
	Level string `yaml:"level"`
	// Calls writes one call-log line per request; nil means true.
	Calls *bool `yaml:"calls"`
}

// Model is one deployment.
type Model struct {
	// Name is the model clients request.
	Name string `yaml:"name"`
	// Provider is a serving provider: anthropic, openai, custom_openai,
	// azure, azure_ai, deepseek, hosted_vllm or openrouter.
	Provider string `yaml:"provider"`
	// Model is the upstream model id.
	Model   string `yaml:"model"`
	BaseURL string `yaml:"base_url"`
	APIKey  string `yaml:"api_key"`
	// Mode is the serving info mode: chat (default) or responses.
	Mode string `yaml:"mode"`
	// Params are serving deployment params (extra_headers, max_tokens, ...).
	Params map[string]any `yaml:"params"`
	// Info is serving's capability object; Mode overrides its mode.
	Info map[string]any `yaml:"info"`
	// Price is a serving price document; nil means cost 0.
	Price map[string]any `yaml:"price"`
}

var varPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Load reads a .yaml, .yml or .json config file. ${VAR} in a string value
// expands from the process environment; an unset variable or an unknown key
// is an error.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	// The first decode only rejects unknown keys; the variables expand on the
	// node tree, so a value can never add YAML structure.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := expand(&root); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	cfg = Config{}
	if err := root.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func expand(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var missing string
		n.Value = varPattern.ReplaceAllStringFunc(n.Value, func(m string) string {
			name := varPattern.FindStringSubmatch(m)[1]
			v, ok := os.LookupEnv(name)
			if !ok && missing == "" {
				missing = name
			}
			return v
		})
		if missing != "" {
			return fmt.Errorf("line %d: environment variable %s is not set", n.Line, missing)
		}
	}
	for _, c := range n.Content {
		if err := expand(c); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) validate() error {
	switch c.Log.Output {
	case "", "stderr", "stdout":
	case "file":
		if c.Log.File == "" {
			return errors.New("log.file is required when log.output is file")
		}
	default:
		return fmt.Errorf("log.output %q is not stderr, stdout or file", c.Log.Output)
	}
	if !slices.Contains([]string{"", "json", "text"}, c.Log.Format) {
		return fmt.Errorf("log.format %q is not json or text", c.Log.Format)
	}
	if !slices.Contains([]string{"", "debug", "info", "warn", "error"}, c.Log.Level) {
		return fmt.Errorf("log.level %q is not debug, info, warn or error", c.Log.Level)
	}
	return validateModels(c.Models)
}

func validateModels(models []Model) error {
	for i, m := range models {
		switch {
		case m.Name == "":
			return fmt.Errorf("models[%d]: name is required", i)
		case m.Provider == "":
			return fmt.Errorf("model %s: provider is required", m.Name)
		case m.Model == "":
			return fmt.Errorf("model %s: model is required", m.Name)
		case !slices.Contains(settings.Providers, m.Provider):
			return fmt.Errorf("model %s: provider %q is not one of %v", m.Name, m.Provider, settings.Providers)
		}
	}
	return nil
}
