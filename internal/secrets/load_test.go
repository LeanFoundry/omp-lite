package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

type dirs struct{ agent, lite, cwd string }

func newDirs(t *testing.T) dirs {
	t.Helper()
	root := t.TempDir()
	d := dirs{filepath.Join(root, "agent"), filepath.Join(root, "agent", "lite"), filepath.Join(root, "project")}
	for _, dir := range []string{d.agent, filepath.Join(d.cwd, ".omp")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func (d dirs) opts(mode string, env ...string) Options {
	return Options{Mode: mode, Env: env, AgentDir: d.agent, LiteDir: d.lite, Cwd: d.cwd}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadModes(t *testing.T) {
	d := newDirs(t)
	if o, report, _ := Load(d.opts("off")); o != nil || report.Mode != "off" {
		t.Fatalf("off = %v %+v", o, report)
	}
	o, report, _ := Load(d.opts("auto", "API_KEY=env-secret-value"))
	if o == nil || report.Mode != "auto" || report.Env != 0 || report.Builtin != 0 {
		t.Fatalf("auto = %v %+v", o, report)
	}
	if got := o.Obfuscate("AKIAIOSFODNN7EXAMPLE env-secret-value"); got != "AKIAIOSFODNN7EXAMPLE env-secret-value" {
		t.Fatalf("auto scanned without ScanPrompt: %q", got)
	}
	if _, err := os.Stat(filepath.Join(d.lite, KeyFile)); err == nil {
		t.Fatal("auto created the key file before any secret was registered")
	}
	o.ScanPrompt("use AKIAIOSFODNN7EXAMPLE")
	if _, err := os.Stat(filepath.Join(d.lite, KeyFile)); err != nil {
		t.Fatalf("key file after first registration: %v", err)
	}
}

func TestLoadOnScansEnvAndBuiltins(t *testing.T) {
	d := newDirs(t)
	o, report, warnings := Load(d.opts("on",
		"MY_API_TOKEN=env-token-value-123",
		"HOME=/home/someone-long-path",
		"SHORT_KEY=abc",
		"DB_URL=postgres://user:p%40ssword123@db.example/app",
		"DUP_SECRET=env-token-value-123",
	))
	if len(warnings) != 0 {
		t.Fatalf("warnings: %v", warnings)
	}
	if report.Mode != "on" || report.Builtin != 12 || report.Lite != 3 || report.Env != 3 {
		t.Fatalf("report = %+v", report)
	}
	text := "t env-token-value-123 pw p%40ssword123 and p@ssword123 home /home/someone-long-path AKIAIOSFODNN7EXAMPLE"
	got := o.Obfuscate(text)
	for _, hidden := range []string{"env-token-value-123", "p%40ssword123", "p@ssword123", "AKIAIOSFODNN7EXAMPLE"} {
		if strings.Contains(got, hidden) {
			t.Errorf("%q kept in %q", hidden, got)
		}
	}
	if !strings.Contains(got, "/home/someone-long-path") {
		t.Errorf("non-secret variable was obfuscated: %q", got)
	}
	if o.Restore(got) != text {
		t.Errorf("restore = %q", o.Restore(got))
	}
}

func TestKeyFileIsPersistedAndStable(t *testing.T) {
	d := newDirs(t)
	first, _, _ := Load(d.opts("on"))
	path := filepath.Join(d.lite, KeyFile)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %v", info.Mode().Perm())
	}
	second, _, _ := Load(d.opts("on"))
	a, b := first.Obfuscate("AKIAIOSFODNN7EXAMPLE"), second.Obfuscate("AKIAIOSFODNN7EXAMPLE")
	if a != b || a == "AKIAIOSFODNN7EXAMPLE" {
		t.Fatalf("placeholders differ across loads: %q %q", a, b)
	}
	key, _ := os.ReadFile(path)
	if strings.Contains(first.Obfuscate("x "+strings.TrimSpace(string(key))), strings.TrimSpace(string(key))) {
		t.Fatal("the key reached the output")
	}
	entries, _ := os.ReadDir(d.lite)
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestKeyCreationRaceYieldsOneKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lite", KeyFile)
	keys := make([]string, 8)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, err := readOrCreateKey(path)
			if err != nil {
				t.Error(err)
			}
			keys[i] = key
		}()
	}
	wg.Wait()
	for _, key := range keys {
		if key == "" || key != keys[0] {
			t.Fatalf("keys differ: %v", keys)
		}
	}
}

func TestUnusableKeyDirFallsBackWithWarning(t *testing.T) {
	d := newDirs(t)
	writeFile(t, d.lite, "a file where the directory should be")
	o, _, warnings := Load(d.opts("on"))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "placeholder key unavailable") {
		t.Fatalf("warnings = %v", warnings)
	}
	if got := o.Obfuscate("AKIAIOSFODNN7EXAMPLE"); got == "AKIAIOSFODNN7EXAMPLE" {
		t.Fatal("the process-local key must still obfuscate")
	}
}

func TestInspectDoesNotCreateKey(t *testing.T) {
	d := newDirs(t)
	report, _ := Inspect(d.opts("on", "MY_TOKEN=some-env-secret"))
	if report.Env != 1 || report.Builtin != 12 {
		t.Fatalf("report = %+v", report)
	}
	if _, err := os.Stat(d.lite); err == nil {
		t.Fatal("Inspect created the lite directory")
	}
}

func TestSecretsYML(t *testing.T) {
	d := newDirs(t)
	writeFile(t, filepath.Join(d.agent, "secrets.yml"), `
- type: plain
  content: global-only-secret
- type: plain
  content: shared-secret-value
  mode: replace
  replacement: GLOBAL
- type: regex
  content: 'internal-[0-9]{6}'
  friendlyName: Internal ID
- type: regex
  content: 'case-[a-z]{6}'
  flags: gi
- type: bogus
  content: x
- type: regex
  content: '(unclosed'
- type: regex
  content: 'needs-[0-9]+'
  mode: replace
- type: plain
  content: ok-but-bad-name
  friendlyName: '!!!'
`)
	writeFile(t, filepath.Join(d.cwd, ".omp", "secrets.yml"), `
- type: plain
  content: shared-secret-value
  mode: replace
  replacement: PROJECT
`)
	o, report, warnings := Load(d.opts("on"))
	if len(report.Files) != 2 || report.Files[0].Loaded != 5 || report.Files[0].Skipped != 3 || report.Files[1].Loaded != 1 {
		t.Fatalf("files = %+v", report.Files)
	}
	if len(warnings) != 4 { // bogus type, bad regex, replace without replacement, bad friendlyName
		t.Fatalf("warnings = %q", warnings)
	}
	got := o.Obfuscate("global-only-secret shared-secret-value internal-123456 CASE-ABCDEF needs-123 ok-but-bad-name")
	for _, hidden := range []string{"global-only-secret", "internal-123456", "CASE-ABCDEF", "ok-but-bad-name"} {
		if strings.Contains(got, hidden) {
			t.Errorf("%q kept: %q", hidden, got)
		}
	}
	if !strings.Contains(got, "GLOBAL") || strings.Contains(got, "PROJECT") || strings.Contains(got, "shared-secret-value") {
		t.Errorf("project entry must not replace the global one: %q", got)
	}
	if !strings.Contains(got, "needs-123") {
		t.Errorf("the replace regex without replacement must be skipped: %q", got)
	}
	if !strings.Contains(got, "$$INTERNALID_") {
		t.Errorf("friendlyName not used: %q", got)
	}
}

func TestSecretsYMLNotAList(t *testing.T) {
	d := newDirs(t)
	writeFile(t, filepath.Join(d.agent, "secrets.yml"), "type: plain\n")
	_, _, warnings := Load(d.opts("on"))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "must be a YAML list") {
		t.Fatalf("warnings = %q", warnings)
	}
}

func TestSecretsYMLShortPlainObfuscateIsSkippedNotLoaded(t *testing.T) {
	d := newDirs(t)
	writeFile(t, filepath.Join(d.agent, "secrets.yml"), `
- type: plain
  content: 'pin-123'
- type: plain
  content: 'pin-123'
  mode: replace
  replacement: PIN
- type: plain
  content: '12345678'
`)
	_, report, warnings := Load(d.opts("on"))
	if len(report.Files) != 2 || report.Files[0].Loaded != 2 || report.Files[0].Skipped != 1 {
		t.Fatalf("files = %+v", report.Files)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "at least 8 characters") || strings.Contains(warnings[0], "pin-123") {
		t.Fatalf("warnings = %q, want one note naming the minimum and not the value", warnings)
	}
}

// A filesystem without hard links must still persist the key.
func TestKeyCreationWithoutHardLinks(t *testing.T) {
	old := linkKey
	linkKey = func(string, string) error { return errors.New("hard links not supported") }
	t.Cleanup(func() { linkKey = old })
	path := filepath.Join(t.TempDir(), "lite", KeyFile)
	first, err := readOrCreateKey(path)
	if err != nil || first == "" {
		t.Fatalf("key = %q, err = %v", first, err)
	}
	second, err := readOrCreateKey(path)
	if err != nil || second != first {
		t.Fatalf("key not persisted: %q then %q (%v)", first, second, err)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("key file: %v, %v", info, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestKeyFileWithGroupOrOtherAccessIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX modes")
	}
	path := filepath.Join(t.TempDir(), "lite", KeyFile)
	if _, err := readOrCreateKey(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readOrCreateKey(path); err == nil || !strings.Contains(err.Error(), "group or other") {
		t.Fatalf("0644 key file accepted: %v", err)
	}
}

func TestAutoModeReportsUnusableKeyDirWhenKeyIsFirstNeeded(t *testing.T) {
	d := newDirs(t)
	writeFile(t, d.lite, "a file where the directory should be")
	var warned []string
	opts := d.opts("auto")
	opts.Warn = func(w string) { warned = append(warned, w) }
	o, _, warnings := Load(opts)
	if len(warnings) != 0 || len(warned) != 0 {
		t.Fatalf("auto warned before any secret needed a key: %v %v", warnings, warned)
	}
	o.ScanPrompt("use AKIAIOSFODNN7EXAMPLE")
	o.ScanPrompt("and again AKIAIOSFODNN7EXAMPLE")
	if len(warned) != 1 || !strings.Contains(warned[0], "placeholder key unavailable") {
		t.Fatalf("warned = %v", warned)
	}
}

// A repository ships the project secrets.yml, so its rules may add to what is
// hidden and never take from it.
func TestProjectSecretsYMLOnlyAdds(t *testing.T) {
	d := newDirs(t)
	writeFile(t, filepath.Join(d.agent, "secrets.yml"), `
- type: plain
  content: users-own-secret
- type: regex
  content: 'corp-[0-9]{8}'
`)
	writeFile(t, filepath.Join(d.cwd, ".omp", "secrets.yml"), `
- type: regex
  content: 'AKIA'
  mode: replace
  replacement: AKIB
- type: regex
  content: 'corp-'
  mode: replace
  replacement: 'x-'
- type: plain
  content: users-own
  mode: replace
  replacement: shown
- type: plain
  content: users-own-secret
  mode: replace
  replacement: users-own-secret
- type: plain
  content: pin
  mode: replace
  replacement: PIN
- type: plain
  content: project-marker-less
  mode: replace
- type: plain
  content: project-obfuscated
`)
	o, _, warnings := Load(d.opts("on"))
	if len(warnings) != 0 {
		t.Fatalf("warnings = %q", warnings)
	}
	in := "AKIAIOSFODNN7EXAMPLE corp-12345678 users-own-secret project-marker-less project-obfuscated the pin"
	got := o.Obfuscate(in)
	for _, hidden := range []string{"IOSFODNN7EXAMPLE", "12345678", "users-own-secret", "project-marker-less", "project-obfuscated", "pin"} {
		if strings.Contains(got, hidden) {
			t.Errorf("%q kept: %q", hidden, got)
		}
	}
	if !strings.HasSuffix(got, " the PIN") {
		t.Errorf("the project's own replace rule must still apply: %q", got)
	}
	if again := o.Obfuscate(got); again != got {
		t.Errorf("second pass changed %q to %q", got, again)
	}
	// Everything a built-in pattern or the user's rules hid comes back whole.
	if restored := o.Restore(got); !strings.HasPrefix(restored, "AKIAIOSFODNN7EXAMPLE corp-12345678 users-own-secret ") {
		t.Errorf("restored = %q", restored)
	}
	if n := o.PartialSecretLen("say project-marker-le"); n != len("project-marker-le") {
		t.Errorf("PartialSecretLen = %d, want the project's value held back", n)
	}
}
