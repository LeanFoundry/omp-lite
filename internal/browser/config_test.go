package browser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAgentConfigAndSession(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, ".omp", "agent", "lite", "chrome-config.json")
	sessionPath := filepath.Join(home, ".omp", "agent", "lite", "chrome-session.json")
	writeTestFile(t, configPath, `{"chromeExe":"C:\\Chrome\\chrome.exe","cdpPort":9333,"profile":"D:\\profile"}`)
	writeTestFile(t, sessionPath, `{
		"endpoint":"http://127.0.0.1:9333/",
		"browserWebSocketUrl":"ws://127.0.0.1:9333/devtools/browser/abc",
		"targetId":"TARGET-1",
		"tabName":"my-tab",
		"profile":"D:\\profile",
		"url":"file:///tmp/page.html"
	}`)

	settings, err := Load(LoadOptions{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if !settings.ConfigLoaded || !settings.SessionLoaded {
		t.Fatalf("expected both files loaded: %+v", settings)
	}
	if settings.ConfigPath != configPath || settings.SessionPath != sessionPath {
		t.Fatalf("paths = %q %q", settings.ConfigPath, settings.SessionPath)
	}
	if settings.ChromeExe != `C:\Chrome\chrome.exe` || settings.Profile != `D:\profile` {
		t.Fatalf("config fields = %+v", settings)
	}
	if settings.CDPPort != 9333 {
		t.Fatalf("cdpPort = %d", settings.CDPPort)
	}
	if settings.Endpoint != "http://127.0.0.1:9333" {
		t.Fatalf("endpoint = %q", settings.Endpoint)
	}
	if settings.BrowserWebSocketURL != "ws://127.0.0.1:9333/devtools/browser/abc" {
		t.Fatalf("browser ws = %q", settings.BrowserWebSocketURL)
	}
	if settings.TargetID != "TARGET-1" || settings.TabName != "my-tab" || settings.URL != "file:///tmp/page.html" {
		t.Fatalf("session fields = %+v", settings)
	}
}

func TestLoadDefaultsWhenAbsent(t *testing.T) {
	home := t.TempDir()
	settings, err := Load(LoadOptions{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if settings.ConfigLoaded || settings.SessionLoaded {
		t.Fatalf("nothing should load: %+v", settings)
	}
	if settings.Endpoint != DefaultCDPEndpoint {
		t.Fatalf("endpoint = %q", settings.Endpoint)
	}
	if settings.CDPPort != 9222 {
		t.Fatalf("port = %d", settings.CDPPort)
	}
}

func TestLoadOverridesBeatSession(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".omp", "agent", "lite", "chrome-session.json"), `{
		"endpoint":"http://127.0.0.1:9222",
		"browserWebSocketUrl":"ws://old",
		"targetId":"old",
		"tabName":"old",
		"url":"https://old.example/"
	}`)
	settings, err := Load(LoadOptions{
		Home:                home,
		Endpoint:            "http://127.0.0.1:9555",
		BrowserWebSocketURL: "ws://new",
		TargetID:            "new",
		TabName:             "new-tab",
		URL:                 "https://new.example/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if settings.Endpoint != "http://127.0.0.1:9555" {
		t.Fatalf("endpoint = %q", settings.Endpoint)
	}
	if settings.BrowserWebSocketURL != "ws://new" || settings.TargetID != "new" ||
		settings.TabName != "new-tab" || settings.URL != "https://new.example/" {
		t.Fatalf("overrides not applied: %+v", settings)
	}
}

func TestLoadDropsRecordedWebSocketForOtherEndpoint(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".omp", "agent", "lite", "chrome-session.json"), `{
		"endpoint":"http://127.0.0.1:9222",
		"browserWebSocketUrl":"ws://127.0.0.1:9222/devtools/browser/abc"
	}`)
	t.Setenv("OMP_CDP_ENDPOINT", "http://127.0.0.1:9555")
	settings, err := Load(LoadOptions{Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if settings.Endpoint != "http://127.0.0.1:9555" || settings.BrowserWebSocketURL != "" {
		t.Fatalf("endpoint = %q, browser ws = %q", settings.Endpoint, settings.BrowserWebSocketURL)
	}
}

func TestLoadDoesNotWriteFiles(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, ".omp", "agent", "lite", "chrome-config.json")
	sessionPath := filepath.Join(home, ".omp", "agent", "lite", "chrome-session.json")
	configData := `{"cdpPort":9222,"profile":"D:\\keep-me"}`
	sessionData := `{"targetId":"keep","tabName":"keep"}`
	writeTestFile(t, configPath, configData)
	writeTestFile(t, sessionPath, sessionData)
	beforeConfig, _ := os.Stat(configPath)
	beforeSession, _ := os.Stat(sessionPath)

	if _, err := Load(LoadOptions{Home: home}); err != nil {
		t.Fatal(err)
	}
	gotConfig, _ := os.ReadFile(configPath)
	gotSession, _ := os.ReadFile(sessionPath)
	if string(gotConfig) != configData || string(gotSession) != sessionData {
		t.Fatalf("Load rewrote configuration files")
	}
	afterConfig, _ := os.Stat(configPath)
	afterSession, _ := os.Stat(sessionPath)
	if beforeConfig.ModTime() != afterConfig.ModTime() || beforeSession.ModTime() != afterSession.ModTime() {
		t.Fatalf("Load touched configuration files")
	}
}

func TestLoadMalformedConfig(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".omp", "agent", "lite", "chrome-config.json"), `{"cdpPort": "secret-value"}`)
	_, err := Load(LoadOptions{Home: home})
	if err == nil {
		t.Fatal("expected malformed config error")
	}
	if !strings.Contains(err.Error(), "chrome-config.json") {
		t.Fatalf("error should name the file: %v", err)
	}
	if strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("error leaked file content: %v", err)
	}
}

func TestNormalizeEndpoint(t *testing.T) {
	cases := map[string]string{
		"":                                 DefaultCDPEndpoint,
		"http://127.0.0.1:9222/":           "http://127.0.0.1:9222",
		"http://user:pw@host:1/?token=abc": "http://host:1",
	}
	for input, want := range cases {
		got, err := normalizeEndpoint(input)
		if err != nil {
			t.Fatalf("%q: %v", input, err)
		}
		if got != want {
			t.Fatalf("%q -> %q, want %q", input, got, want)
		}
	}
	for _, bad := range []string{"ftp://127.0.0.1:9222", "https://127.0.0.1:9222", "http://", "127.0.0.1:9222"} {
		if _, err := normalizeEndpoint(bad); err == nil {
			t.Fatalf("%q should fail", bad)
		}
	}
}

func TestLoadRejectsOutOfRangeCDPPort(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, ".omp", "agent", "lite", "chrome-config.json"), `{"cdpPort": 93000}`)
	_, err := Load(LoadOptions{Home: home})
	if err == nil || !strings.Contains(err.Error(), "chrome-config.json") || !strings.Contains(err.Error(), "93000") {
		t.Fatalf("err = %v, want an invalid cdpPort error naming the file", err)
	}
}
