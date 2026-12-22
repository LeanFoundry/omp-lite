package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Mode values of secrets.enabled.
const (
	ModeOn   = "on"
	ModeAuto = "auto"
	ModeOff  = "off"
)

// Options select what Load scans. Env is a KEY=VALUE list.
type Options struct {
	Mode     string
	Env      []string
	AgentDir string // secrets.yml and omp's agent directory
	LiteDir  string // holds secret-placeholder.key
	Cwd      string // project secrets.yml at <Cwd>/.omp/secrets.yml
	// Warn, if set, receives the placeholder-key warning in auto mode, where
	// the key loads on first use, after Load has already returned.
	Warn func(string)
}

// FileReport is one secrets.yml the loader looked at.
type FileReport struct {
	Path    string
	Exists  bool
	Loaded  int
	Skipped int
}

// Report counts what a mode scans, for doctor. It never holds a value.
type Report struct {
	Mode    string
	Builtin int // omp's built-in patterns
	Lite    int // omp-lite's extra patterns
	Env     int // environment secrets
	Files   []FileReport
}

// KeyFile is the placeholder key's file name inside LiteDir.
const KeyFile = "secret-placeholder.key"

// Load builds the obfuscator for a mode. off returns nil. auto returns an
// obfuscator with no scanner entries: only values registered by ScanPrompt are
// replaced. on adds environment secrets, secrets.yml and the built-in patterns,
// and loads the placeholder key before returning.
func Load(opts Options) (*Obfuscator, Report, []string) {
	switch opts.Mode {
	case ModeOff:
		return nil, Report{Mode: ModeOff}, nil
	case ModeAuto:
		return newObfuscator(nil, keyLoader(opts.LiteDir, opts.Warn)), Report{Mode: ModeAuto}, nil
	}
	entries, report, warnings := build(opts)
	o := newObfuscator(entries, keyLoader(opts.LiteDir, func(w string) { warnings = append(warnings, w) }))
	o.ensureKey()
	return o, report, warnings
}

// Inspect reports what Load would scan without creating the key file.
func Inspect(opts Options) (Report, []string) {
	switch opts.Mode {
	case ModeOff, ModeAuto:
		return Report{Mode: opts.Mode}, nil
	}
	_, report, warnings := build(opts)
	return report, warnings
}

// build collects the scanner entries in omp's order: environment secrets,
// secrets.yml, the built-in patterns, then omp-lite's extras.
func build(opts Options) ([]entry, Report, []string) {
	report := Report{Mode: ModeOn, Builtin: len(builtinPatterns), Lite: len(litePatterns)}
	var warnings []string
	entries := envEntries(opts.Env)
	report.Env = len(entries)
	files, fileReports, warns := loadSecretsFiles(opts)
	entries = append(entries, files...)
	report.Files = fileReports
	warnings = append(warnings, warns...)
	for _, m := range builtinPatterns {
		entries = append(entries, entry{rx: m, friendly: m.name})
	}
	for _, m := range litePatterns {
		entries = append(entries, entry{rx: m, friendly: m.name})
	}
	return entries, report, warnings
}

// envEntries returns the values of secret-named variables, then the passwords
// of connection URLs found in any value, raw and percent-decoded.
func envEntries(env []string) []entry {
	var entries []entry
	seen := map[string]bool{}
	add := func(value string) {
		if utf8.RuneCountInString(value) < minSecretLen || seen[value] {
			return
		}
		seen[value] = true
		entries = append(entries, entry{literal: value})
	}
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if ok && secretEnvName.MatchString(name) {
			add(value)
		}
	}
	for _, kv := range env {
		_, value, _ := strings.Cut(kv, "=")
		m := connectionURLPassword.FindStringSubmatch(value)
		if m == nil {
			continue
		}
		add(m[1])
		if decoded, err := url.PathUnescape(m[1]); err == nil && decoded != m[1] {
			add(decoded)
		}
	}
	return entries
}

// rawEntry is one secrets.yml item as written.
type rawEntry struct {
	Type         any `yaml:"type"`
	Content      any `yaml:"content"`
	Mode         any `yaml:"mode"`
	Replacement  any `yaml:"replacement"`
	Flags        any `yaml:"flags"`
	FriendlyName any `yaml:"friendlyName"`
}

// loadSecretsFiles reads the global and project secrets.yml. A repository ships
// the project's, so its entries only add: none replaces a global entry, and its
// replace rules run after every other rule.
func loadSecretsFiles(opts Options) ([]entry, []FileReport, []string) {
	var warnings []string
	var global, project []entry
	var reports []FileReport
	if opts.AgentDir != "" {
		entries, report := loadSecretsFile(filepath.Join(opts.AgentDir, "secrets.yml"), &warnings)
		global, reports = entries, append(reports, report)
	}
	if opts.Cwd != "" {
		entries, report := loadSecretsFile(filepath.Join(opts.Cwd, ".omp", "secrets.yml"), &warnings)
		project, reports = entries, append(reports, report)
	}
	for i := range project {
		project[i].late = project[i].replace
	}
	return append(global, project...), reports, warnings
}

func loadSecretsFile(path string, warnings *[]string) ([]entry, FileReport) {
	report := FileReport{Path: path}
	warn := func(format string, args ...any) {
		*warnings = append(*warnings, fmt.Sprintf(format, args...))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			warn("%s: %v", path, err)
		}
		return nil, report
	}
	report.Exists = true
	var raw []rawEntry
	if err := yaml.Unmarshal(data, &raw); err != nil {
		warn("%s: must be a YAML list of entries (%v)", path, err)
		return nil, report
	}
	var out []entry
	for i, item := range raw {
		e, problem := parseEntry(item, func(note string) { warn("%s[%d]: %s", path, i, note) })
		if problem != "" {
			warn("%s[%d]: %s", path, i, problem)
			report.Skipped++
			continue
		}
		out = append(out, e)
		report.Loaded++
	}
	return out, report
}

// parseEntry validates one secrets.yml item. A problem string means skip it;
// note reports a field that was ignored while the entry stays.
func parseEntry(raw rawEntry, note func(string)) (entry, string) {
	kind, _ := raw.Type.(string)
	if kind != "plain" && kind != "regex" {
		return entry{}, `type must be "plain" or "regex"`
	}
	content, _ := raw.Content.(string)
	if content == "" {
		return entry{}, "content must be a non-empty string"
	}
	e := entry{literal: content}
	switch mode, _ := raw.Mode.(string); {
	case raw.Mode == nil || mode == "obfuscate":
	case mode == "replace":
		e.replace = true
	default:
		return entry{}, `mode must be "obfuscate" or "replace"`
	}
	if raw.Replacement != nil {
		replacement, ok := raw.Replacement.(string)
		if !ok {
			return entry{}, "replacement must be a string"
		}
		e.replacement, e.hasReplacement = replacement, true
	}
	if raw.Flags != nil {
		if _, ok := raw.Flags.(string); !ok {
			return entry{}, "flags must be a string"
		}
	}
	if raw.FriendlyName != nil {
		name, ok := raw.FriendlyName.(string)
		if !ok {
			return entry{}, "friendlyName must be a string"
		}
		if sanitizeFriendly(name) == "" {
			note("friendlyName must contain at least one letter or digit (ignored)")
		} else {
			e.friendly = name
		}
	}
	if kind == "plain" && !e.replace && utf8.RuneCountInString(content) < minSecretLen {
		return entry{}, fmt.Sprintf("plain content in obfuscate mode must be at least %d characters; shorter values are never redacted", minSecretLen)
	}
	if kind == "regex" {
		if e.replace && !e.hasReplacement {
			return entry{}, "a regex in replace mode needs a replacement"
		}
		flags, _ := raw.Flags.(string)
		re, err := regexp.Compile(inlineFlags(flags) + content)
		if err != nil {
			return entry{}, fmt.Sprintf("invalid regex (Go syntax): %v", err)
		}
		e.literal = ""
		e.rx = &matcher{re: re}
	}
	return e, ""
}

// inlineFlags maps JavaScript regex flags to Go inline flags; g and u have no
// Go counterpart and are ignored.
func inlineFlags(flags string) string {
	var out string
	for _, f := range "ims" {
		if strings.ContainsRune(flags, f) {
			out += string(f)
		}
	}
	if out == "" {
		return ""
	}
	return "(?" + out + ")"
}

// keyLoader returns the placeholder key source: the key file, created on first
// use, or a process-local random key when the file cannot be used. A failure
// is passed to warn when the caller wants it.
func keyLoader(liteDir string, warn func(string)) func() string {
	return func() string {
		var err error
		if liteDir == "" {
			err = errors.New("no omp-lite directory")
		} else {
			var key string
			if key, err = readOrCreateKey(filepath.Join(liteDir, KeyFile)); err == nil {
				return key
			}
		}
		if warn != nil {
			warn(fmt.Sprintf("placeholder key unavailable (%v); placeholders last for this process only", err))
		}
		return randomKey()
	}
}

func randomKey() string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// readOrCreateKey reads the key file, or creates it atomically: the key is
// written to a private temp file and hard-linked into place, so a concurrent
// process either sees the whole key or loses the link race and reads the winner.
// Where hard links are unsupported it falls back to an exclusive create.
func readOrCreateKey(path string) (string, error) {
	read := func() (string, error) {
		info, err := os.Stat(path)
		if err != nil {
			return "", err
		}
		// Windows reports 0666 for every file, so the check is for POSIX modes.
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			return "", fmt.Errorf("key file mode %04o allows group or other access", info.Mode().Perm())
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if key := strings.TrimSpace(string(data)); key != "" {
			return key, nil
		}
		return "", errors.New("key file is empty")
	}
	if key, err := read(); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".secret-placeholder-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	key := randomKey()
	_, werr := tmp.WriteString(key + "\n")
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return "", werr
	}
	if err := linkKey(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return read()
		}
		return createKeyExclusive(path, key, read)
	}
	return key, nil
}

// linkKey is os.Link; tests replace it to simulate a filesystem without hard links.
var linkKey = os.Link

// createKeyExclusive publishes the key on a filesystem that cannot hard-link:
// O_EXCL still gives one winner, and a loser reads the winner's key.
func createKeyExclusive(path, key string, read func() (string, error)) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return read()
		}
		return "", err
	}
	_, werr := f.WriteString(key + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(path)
		return "", werr
	}
	return key, nil
}
