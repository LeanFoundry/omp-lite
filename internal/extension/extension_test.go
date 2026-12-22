package extension

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/session"
)

var (
	fixturePath string
	fixtureErr  error
	fixtureDir  string
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "omp-ext-fixture-")
	if err == nil {
		fixtureDir = dir
		bin := filepath.Join(dir, "fixture")
		cmd := exec.Command("go", "build", "-o", bin, "./testdata/ext")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		out, buildErr := cmd.CombinedOutput()
		if buildErr != nil {
			fixtureErr = fmt.Errorf("build fixture: %v: %s", buildErr, out)
		} else {
			fixturePath = bin
		}
	} else {
		fixtureErr = err
	}
	code := m.Run()
	if fixtureDir != "" {
		_ = os.RemoveAll(fixtureDir)
	}
	os.Exit(code)
}

func fixture(t *testing.T) string {
	t.Helper()
	if fixtureErr != nil {
		t.Fatal(fixtureErr)
	}
	return fixturePath
}

// describe returns the fixture's declared manifest.
func describe(t *testing.T, bin string) map[string]any {
	t.Helper()
	out, err := exec.Command(bin, "describe").Output()
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("describe: %v", err)
	}
	return doc
}

// install writes <root>/<dir>/extension.json plus a copy of the fixture named
// after the mode, so file-name-selected behavior works.
func install(t *testing.T, root, dir, name, binaryName string, mutate func(map[string]any)) string {
	t.Helper()
	bin := fixture(t)
	target := filepath.Join(root, dir)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(target, binaryName)
	raw, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copied, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := describe(t, bin)
	doc["name"] = name
	doc["command"] = "./" + binaryName
	if mutate != nil {
		mutate(doc)
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "extension.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	return target
}

func loadOne(t *testing.T, dir string, host *Host) *Instance {
	t.Helper()
	loader := Load(dir, host, 2*time.Second)
	t.Cleanup(func() { _ = loader.Close() })
	if len(loader.Errors) > 0 {
		t.Fatalf("load errors: %+v", loader.Errors)
	}
	if len(loader.Instances) != 1 {
		t.Fatalf("instances = %d", len(loader.Instances))
	}
	return loader.Instances[0]
}

func TestManifestValidation(t *testing.T) {
	valid := `{"name":"ok","version":"1","protocolVersion":1,"command":"./bin",
		"tools":[{"name":"echo","description":"d","schema":{"type":"object"},"approval":"read"}]}`
	if _, err := ParseManifest([]byte(valid)); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	cases := map[string]string{
		"unknown key":      `{"name":"ok","version":"1","protocolVersion":1,"command":"./bin","extra":true}`,
		"script command":   `{"name":"ok","version":"1","protocolVersion":1,"command":"./legacy.ts"}`,
		"bad protocol":     `{"name":"ok","version":"1","protocolVersion":2,"command":"./bin"}`,
		"unknown event":    `{"name":"ok","version":"1","protocolVersion":1,"command":"./bin","events":["explode"]}`,
		"unknown service":  `{"name":"ok","version":"1","protocolVersion":1,"command":"./bin","hostServices":["shell"]}`,
		"absolute command": `{"name":"ok","version":"1","protocolVersion":1,"command":"/bin/sh"}`,
		"string schema": `{"name":"ok","version":"1","protocolVersion":1,"command":"./bin",
			"tools":[{"name":"echo","description":"d","schema":{"type":"string"},"approval":"read"}]}`,
	}
	for label, raw := range cases {
		if _, err := ParseManifest([]byte(raw)); err == nil {
			t.Errorf("%s: expected an error", label)
		}
	}
	if _, err := ParseManifest([]byte(`{"name":"ok","version":"1","protocolVersion":1,"command":"./legacy.ts"}`)); err == nil ||
		!strings.Contains(err.Error(), "JavaScript module") {
		t.Fatalf("script refusal = %v", err)
	}
}

func TestManifestCommandMustStayBelowManifestDirectory(t *testing.T) {
	for _, command := range []string{"../helper", "../../bin/helper", "bin/../../helper", ".."} {
		raw := `{"name":"ok","version":"1","protocolVersion":1,"command":"` + command + `"}`
		if _, err := ParseManifest([]byte(raw)); err == nil || !strings.Contains(err.Error(), "below the manifest directory") {
			t.Errorf("command %q: error = %v", command, err)
		}
	}
	for _, command := range []string{"./bin", "bin/run", "sub/../bin", "..hidden"} {
		raw := `{"name":"ok","version":"1","protocolVersion":1,"command":"` + command + `"}`
		if _, err := ParseManifest([]byte(raw)); err != nil {
			t.Errorf("command %q rejected: %v", command, err)
		}
	}
}

func TestManifestRejectsTrailingData(t *testing.T) {
	const base = `{"name":"ok","version":"1","protocolVersion":1,"command":"./bin"}`
	for label, raw := range map[string]string{
		"stray brace":   base + ` }`,
		"stray bracket": base + "\n]",
		"second value":  base + ` {}`,
		"garbage":       base + ` x`,
	} {
		if _, err := ParseManifest([]byte(raw)); err == nil || !strings.Contains(err.Error(), "trailing data") {
			t.Errorf("%s: error = %v, want trailing data", label, err)
		}
	}
	if _, err := ParseManifest([]byte(base + "\n")); err != nil {
		t.Fatalf("trailing whitespace rejected: %v", err)
	}
}

func TestLoadRefusals(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "legacy")
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "extension.json"), []byte(
		`{"name":"legacy","version":"1","protocolVersion":1,"command":"./legacy.ts"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing")
	if err := os.MkdirAll(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missing, "extension.json"), []byte(
		`{"name":"missing","version":"1","protocolVersion":1,"command":"./nope"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	loader := Load(root, &Host{}, time.Second)
	if len(loader.Instances) != 0 || len(loader.Errors) != 2 {
		t.Fatalf("instances=%d errors=%+v", len(loader.Instances), loader.Errors)
	}
	joined := loader.Errors[0].Message + " " + loader.Errors[1].Message
	if !strings.Contains(joined, "JavaScript module") || !strings.Contains(joined, "not an executable file") {
		t.Fatalf("messages = %s", joined)
	}
}

func TestHostRequestWithMalformedParamsIsReportedAsMalformed(t *testing.T) {
	manifest := &Manifest{HostServices: []string{"credential_resolve", "artifact_append", "notify"}}
	host := &Host{}
	for _, service := range manifest.HostServices {
		_, err := host.Resolve(context.Background(), "x", manifest, service, json.RawMessage(`"not an object"`))
		if err == nil || !strings.Contains(err.Error(), "malformed params") {
			t.Errorf("%s: error = %v, want malformed params", service, err)
		}
	}
	if _, err := host.Resolve(context.Background(), "x", manifest, "credential_resolve", nil); err == nil || !strings.Contains(err.Error(), "needs a provider") {
		t.Errorf("absent params: error = %v, want a missing-provider error", err)
	}
}

func TestExecutableForWindowsUsesTheExtension(t *testing.T) {
	cases := []struct {
		goos string
		path string
		mode os.FileMode
		want bool
	}{
		{"windows", `C:\ext\tool.exe`, 0o666, true},
		{"windows", `C:\ext\tool.CMD`, 0o666, true},
		{"windows", `C:\ext\tool.txt`, 0o777, false},
		{"linux", "/ext/tool", 0o755, true},
		{"linux", "/ext/tool.exe", 0o644, false},
	}
	for _, c := range cases {
		if got := executableFor(c.goos, c.mode, c.path); got != c.want {
			t.Errorf("executableFor(%s, %v, %s) = %v, want %v", c.goos, c.mode, c.path, got, c.want)
		}
	}
}

// A directory without extension.json is not a lite extension (a shared Node
// package, node_modules): Load skips it without an error.
func TestLoadSkipsDirectoriesWithoutAManifest(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"node-package", "node_modules"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "node-package", "package.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	loader := Load(root, &Host{}, time.Second)
	if len(loader.Instances) != 0 || len(loader.Errors) != 0 {
		t.Fatalf("instances=%d errors=%+v", len(loader.Instances), loader.Errors)
	}
}

func TestHandshakeCallUpdateShutdown(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "ok", "ok", "ok-ext", nil)
	inst := loadOne(t, dir, &Host{})
	var updates []string
	content, isErr, err := inst.Call(context.Background(), "echo", json.RawMessage(`{"text":"hello"}`), func(text string) {
		updates = append(updates, text)
	})
	if err != nil || isErr || content != "hello" {
		t.Fatalf("call = %q isErr=%v err=%v", content, isErr, err)
	}
	if len(updates) == 0 || updates[0] != "working" {
		t.Fatalf("updates = %v", updates)
	}
	if inst.State() != "running" {
		t.Fatalf("state = %s", inst.State())
	}
	if err := inst.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if inst.State() != "closed" {
		t.Fatalf("state after close = %s", inst.State())
	}
}

func TestCancellationAnswersOnce(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "ok", "ok", "ok-ext", nil)
	inst := loadOne(t, dir, &Host{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(150*time.Millisecond, cancel)
	start := time.Now()
	content, isErr, err := inst.Call(ctx, "echo", json.RawMessage(`{"text":"wait"}`), nil)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !isErr || content != "canceled" {
		t.Fatalf("canceled call = %q isErr=%v", content, isErr)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancellation took %v", elapsed)
	}
}

func TestCallTimeoutIsReportedAsTimeout(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "ok", "ok", "ok-ext", nil)
	inst := loadOne(t, dir, &Host{})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	content, isErr, err := inst.Call(ctx, "echo", json.RawMessage(`{"text":"wait"}`), nil)
	if err != nil || !isErr || !strings.HasPrefix(content, "timed out after ") {
		t.Fatalf("timed out call = %q isErr=%v err=%v", content, isErr, err)
	}
}

func TestBlockedHostServiceIsCancelledOnClose(t *testing.T) {
	root := t.TempDir()
	started := make(chan struct{})
	returned := make(chan error, 1)
	host := &Host{
		KeyFor: func(ctx context.Context, provider string) (string, error) {
			close(started)
			<-ctx.Done()
			returned <- ctx.Err()
			return "", ctx.Err()
		},
	}
	dir := install(t, root, "ok", "ok", "ok-ext", nil)
	loader := Load(dir, host, 2*time.Second)
	inst := loader.Instances[0]
	go func() { _, _, _ = inst.Call(context.Background(), "secret", json.RawMessage(`{}`), nil) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("host service was never called")
	}
	_ = loader.Close()
	select {
	case err := <-returned:
		if err == nil {
			t.Fatal("host service context ended without an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("host service still blocked after the extension closed")
	}
}

func TestHostServicesGrantsAndRedaction(t *testing.T) {
	root := t.TempDir()
	const secret = "SUPER-SECRET-CREDENTIAL"
	host := &Host{
		KeyFor: func(ctx context.Context, provider string) (string, error) {
			if provider != "test" {
				return "", fmt.Errorf("unknown provider %s", provider)
			}
			return secret, nil
		},
		Metadata: func(context.Context) map[string]any { return map[string]any{"sessionId": "sess-1"} },
	}
	dir := install(t, root, "ok", "ok", "ok-ext", nil)
	inst := loadOne(t, dir, host)
	content, isErr, err := inst.Call(context.Background(), "secret", json.RawMessage(`{}`), nil)
	if err != nil || isErr || content != "obtained" {
		t.Fatalf("secret call = %q isErr=%v err=%v", content, isErr, err)
	}
	logs := strings.Join(inst.Logs(), "\n")
	if strings.Contains(logs, secret) {
		t.Fatalf("credential leaked into logs: %s", logs)
	}
	if !strings.Contains(logs, "[redacted]") {
		t.Fatalf("expected a redacted log line, got: %s", logs)
	}
	content, _, err = inst.Call(context.Background(), "host_info", json.RawMessage(`{}`), nil)
	if err != nil || !strings.Contains(content, "sess-1") {
		t.Fatalf("host_info = %q err=%v", content, err)
	}
	content, _, err = inst.Call(context.Background(), "config_info", json.RawMessage(`{}`), nil)
	if err != nil || !strings.Contains(content, "approvalMode") {
		t.Fatalf("config_info = %q err=%v", content, err)
	}

	// A manifest that does not declare config_read must be refused and the
	// denial recorded.
	restrictedDir := install(t, t.TempDir(), "restricted", "restricted", "restricted-ext", func(doc map[string]any) {
		doc["hostServices"] = []string{"session_metadata"}
	})
	restricted := loadOne(t, restrictedDir, host)
	content, isErr, err = restricted.Call(context.Background(), "config_info", json.RawMessage(`{}`), nil)
	if err != nil || !isErr || !strings.Contains(content, "did not declare") {
		t.Fatalf("ungranted call = %q isErr=%v err=%v", content, isErr, err)
	}
	if denials := host.Denials(); len(denials) == 0 {
		t.Fatalf("expected a recorded denial")
	}
}

func TestEventOrderingAndNonBlocking(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "slow", "slow", "slowevent-ext", nil)
	loader := Load(dir, &Host{}, 2*time.Second)
	defer loader.Close()
	if len(loader.Instances) != 1 {
		t.Fatalf("instances = %d errors=%+v", len(loader.Instances), loader.Errors)
	}
	dispatcher := NewDispatcher(loader, 2*time.Second)
	defer dispatcher.Close()
	start := time.Now()
	dispatcher.Emit("turn_start", map[string]any{"n": 1})
	dispatcher.Emit("session_shutdown", map[string]any{})
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("Emit blocked for %v", elapsed)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		logs := strings.Join(loader.Instances[0].Logs(), "\n")
		if strings.Contains(logs, "event turn_start") && strings.Contains(logs, "event session_shutdown") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events not delivered in time: %s", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	dispatcher.Flush(time.Second)
}

func TestDispatcherStartsSubscribersBeforeTheFirstEvent(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "slowstart", "slowstart", "slowstart-ext", func(doc map[string]any) {
		doc["events"] = []string{"session_shutdown"}
	})
	loader := Load(dir, &Host{}, 2*time.Second)
	defer loader.Close()
	dispatcher := NewDispatcher(loader, 2*time.Second)
	defer dispatcher.Close()
	deadline := time.Now().Add(3 * time.Second)
	for loader.Instances[0].State() != "running" {
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, want the subscriber started without an event", loader.Instances[0].State())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFlushWaitsForInFlightDelivery(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "slowstart", "slowstart", "slowstart-ext", nil)
	loader := Load(dir, &Host{}, 2*time.Second)
	defer loader.Close()
	if len(loader.Instances) != 1 {
		t.Fatalf("instances = %d errors=%+v", len(loader.Instances), loader.Errors)
	}
	inst := loader.Instances[0]
	dispatcher := NewDispatcher(loader, 2*time.Second)
	defer dispatcher.Close()
	dispatcher.Emit("session_shutdown", map[string]any{})
	dispatcher.Flush(5 * time.Second)
	// Ensure holds the instance lock while starting the extension, so a held
	// lock means the dequeued event is still in flight.
	if !inst.mu.TryLock() {
		t.Fatal("Flush returned while the event was still being delivered")
	}
	inst.mu.Unlock()
}

func TestCanceledStartupIsNotSticky(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "slowstart", "slowstart", "slowstart-ext", nil)
	inst := loadOne(t, dir, &Host{})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := inst.Ensure(ctx); err == nil {
		t.Fatal("startup under a canceled context must fail")
	}
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure after a canceled start = %v, want a fresh start", err)
	}
	if inst.State() != "running" {
		t.Fatalf("state = %s", inst.State())
	}
}

func TestStartupTimeoutIsRecordedAndNotRetried(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "silent", "silent", "silent-ext", nil)
	loader := Load(dir, &Host{}, 150*time.Millisecond)
	defer loader.Close()
	inst := loader.Instances[0]
	err := inst.Ensure(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ready") {
		t.Fatalf("startup error = %v", err)
	}
	if second := inst.Ensure(context.Background()); second == nil || second.Error() != err.Error() {
		t.Fatalf("second ensure = %v", second)
	}
	if inst.State() != "failed" {
		t.Fatalf("state = %s", inst.State())
	}
}

// A subscriber that hangs in its handshake is spawned once: the dispatcher's
// own start records the timeout instead of passing for a caller that gave up.
func TestDispatcherStartupTimeoutIsRecorded(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "silent", "silent", "silent-ext", func(doc map[string]any) {
		doc["events"] = []string{"turn_start"}
	})
	loader := Load(dir, &Host{}, 300*time.Millisecond)
	defer loader.Close()
	dispatcher := NewDispatcher(loader, 300*time.Millisecond)
	defer dispatcher.Close()
	time.Sleep(100 * time.Millisecond)                           // the dispatcher is now in the handshake
	if state := loader.Instances[0].State(); state != "failed" { // waits for it
		t.Fatalf("state = %s, want failed", state)
	}
}

func TestHandshakeAcceptsRegisterToolsBeforeReady(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "reversed", "reversed", "reversed-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure = %v, want a successful handshake in either frame order", err)
	}
	if inst.State() != "running" {
		t.Fatalf("state = %s", inst.State())
	}
}

func TestHandshakeRejectsWrongVersionAndUndeclaredTools(t *testing.T) {
	for mode, want := range map[string]string{
		"badversion": "version 2",
		"badtools":   "omits manifest tool",
	} {
		dir := install(t, t.TempDir(), mode, mode, mode+"-ext", nil)
		inst := loadOne(t, dir, &Host{})
		if err := inst.Ensure(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: Ensure = %v, want an error containing %q", mode, err, want)
		}
	}
}

func TestDiscardedFramesAreRecordedInTheStderrTail(t *testing.T) {
	dir := install(t, t.TempDir(), "junk", "junk", "junk-ext", nil)
	inst := loadOne(t, dir, &Host{})
	content, isErr, err := inst.Call(context.Background(), "echo", json.RawMessage(`{"text":"ok"}`), nil)
	if err != nil || isErr || content != "ok" {
		t.Fatalf("call = %q isErr=%v err=%v, want the junk lines skipped", content, isErr, err)
	}
	tail := strings.Join(inst.StderrTail(10), "\n")
	if !strings.Contains(tail, "malformed frame: not json at all") || !strings.Contains(tail, "unknown frame type: tool_resul") {
		t.Fatalf("stderr tail = %q, want both discarded lines", tail)
	}
}

type discardCloser struct{ io.Writer }

func (discardCloser) Close() error { return nil }

func TestHostRequestsAreCappedAndNeedARequestID(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	host := &Host{Metadata: func(context.Context) map[string]any {
		started <- struct{}{}
		<-release
		return map[string]any{}
	}}
	p := &process{
		stdin:    discardCloser{io.Discard},
		writeSem: make(chan struct{}, 1),
		hostSem:  make(chan struct{}, 2),
		callCtx:  map[string]context.Context{},
		stderr:   newLineRing(maxLogLines),
		host:     host,
		manifest: &Manifest{HostServices: []string{"session_metadata"}},
		hostCtx:  context.Background(),
	}
	request := func(id string) Frame {
		return Frame{Type: "host_request", Request: id, Service: "session_metadata"}
	}
	p.route(request("a"))
	p.route(request("b"))
	p.route(request("c"))
	p.route(request(""))
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("an allowed host request was never answered")
		}
	}
	close(release)
	select {
	case <-started:
		t.Fatal("a request over the cap or without a requestId was answered")
	case <-time.After(200 * time.Millisecond):
	}
	tail := strings.Join(p.stderr.snapshot(), "\n")
	if !strings.Contains(tail, "over the concurrency limit") || !strings.Contains(tail, "without requestId") {
		t.Fatalf("stderr ring = %q, want both rejections recorded", tail)
	}
}

func TestCrashIsTerminal(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "crash", "crash", "crash-ext", nil)
	inst := loadOne(t, dir, &Host{})
	_, _, err := inst.Call(context.Background(), "echo", json.RawMessage(`{"text":"x"}`), nil)
	if err == nil {
		t.Fatal("expected a crash error")
	}
	_, _, second := inst.Call(context.Background(), "echo", json.RawMessage(`{"text":"y"}`), nil)
	if second == nil {
		t.Fatal("second call after crash must fail, not respawn")
	}
	if inst.State() != "failed" {
		t.Fatalf("state = %s", inst.State())
	}
}

func TestResultBeforeExitIsNotLost(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "exitafter", "exitafter", "exitafter-ext", nil)
	for i := 0; i < 20; i++ {
		inst := loadOne(t, dir, &Host{})
		content, isErr, err := inst.Call(context.Background(), "echo", json.RawMessage(`{"text":"last words"}`), nil)
		if err != nil || isErr || content != "last words" {
			t.Fatalf("run %d: call = %q isErr=%v err=%v, want the result sent just before exit", i, content, isErr, err)
		}
	}
}

func TestStderrLineOverScannerLimitDoesNotKillChild(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "longstderr", "longstderr", "longstderr-ext", nil)
	inst := loadOne(t, dir, &Host{})
	content, isErr, err := inst.Call(context.Background(), "echo", json.RawMessage(`{"text":"alive"}`), nil)
	if err != nil || isErr || content != "alive" {
		t.Fatalf("call = %q isErr=%v err=%v, want the child to survive a long stderr line", content, isErr, err)
	}
}

func TestRegistryNamesAreDeterministic(t *testing.T) {
	if got := RegistryToolName("My-Ext", "Do_Thing"); got != "ext__my-ext__do_thing" {
		t.Fatalf("name = %q", got)
	}
}

func TestRegistryNamesAreCappedAndStayDistinct(t *testing.T) {
	long := strings.Repeat("a", 60)
	first, second := RegistryToolName(long, "one"), RegistryToolName(long, "two")
	if len(first) != maxToolNameLen || len(second) != maxToolNameLen {
		t.Fatalf("lengths = %d, %d, want %d", len(first), len(second), maxToolNameLen)
	}
	if first == second {
		t.Fatalf("two long names both became %q", first)
	}
	if again := RegistryToolName(long, "one"); again != first {
		t.Fatalf("name not deterministic: %q vs %q", first, again)
	}
}

func TestRedactorAddIgnoresDuplicates(t *testing.T) {
	var r Redactor
	for i := 0; i < 5; i++ {
		r.Add("sk-secret-value")
	}
	if len(r.values) != 1 {
		t.Fatalf("redactor holds %d values, want 1", len(r.values))
	}
	if got := r.Redact("key sk-secret-value"); got != "key [redacted]" {
		t.Fatalf("Redact = %q", got)
	}
}

func TestScrubEnvMatchesWindowsNamesCaseInsensitively(t *testing.T) {
	environ := []string{`Path=C:\bin`, `ComSpec=C:\cmd.exe`, "SECRET_TOKEN=x", "path=lower"}
	got := strings.Join(scrubEnv(environ, "windows"), ";")
	if got != `Path=C:\bin;ComSpec=C:\cmd.exe;path=lower` {
		t.Fatalf("windows env = %q", got)
	}
	// Unix names are case-sensitive: none of these is PATH.
	if got := scrubEnv(environ, "linux"); len(got) != 0 {
		t.Fatalf("linux env = %q, want no entry", got)
	}
}

func TestRedactorAppliesScrub(t *testing.T) {
	r := Redactor{Scrub: func(text string) string { return strings.ReplaceAll(text, "host-known-secret", "<scrubbed>") }}
	r.Add("sk-resolved-value")
	if got := r.Redact("a host-known-secret and sk-resolved-value"); got != "a <scrubbed> and [redacted]" {
		t.Fatalf("Redact = %q, want both the registered and the scrubbed value removed", got)
	}
}

func TestRedactorIgnoresShortValues(t *testing.T) {
	var r Redactor
	r.Add("ollama")
	if got := r.Redact("talking to ollama"); got != "talking to ollama" {
		t.Fatalf("Redact = %q, want a short value left alone", got)
	}
}

func TestSendAfterStdinClosedDoesNotFailConnection(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "ok", "ok", "ok-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := inst.proc
	p.closeStdin()
	if err := p.send(context.Background(), Frame{Type: "event", Event: "turn_start"}); err == nil {
		t.Fatal("send after the stdin close must be refused")
	}
	// The fixture exits on stdin EOF, so the reader may record "extension closed
	// stdout" first; only a write error is a defect here.
	if err := p.Err(); err != nil && strings.Contains(err.Error(), "write to extension") {
		t.Fatalf("a refused send recorded %v as the connection error", err)
	}
}

// bigPayload is larger than a pipe buffer, so a write to a child that does not
// read blocks.
func bigPayload() map[string]any {
	return map[string]any{"data": strings.Repeat("x", 1<<20)}
}

// A frame that times out before any of it was written is lost alone: a slow
// subscriber keeps its connection.
func TestNotifyTimeoutWithNothingWrittenKeepsTheExtension(t *testing.T) {
	dir := install(t, t.TempDir(), "deaf", "deaf", "deaf-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	// lines under PIPE_BUF go out whole or not at all
	payload := map[string]string{"text": strings.Repeat("x", 1000)}
	var err error
	for i := 0; i < 2000 && err == nil; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err = inst.Notify(ctx, "turn_start", payload)
		cancel()
	}
	if err == nil {
		t.Fatal("the pipe never filled")
	}
	if state := inst.State(); state != "running" {
		t.Fatalf("state = %s after %v", state, err)
	}
}

func TestNotifyToChildThatStoppedReadingHonoursContext(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "deaf", "deaf", "deaf-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- inst.Notify(ctx, "turn_start", bigPayload()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a notify the child never reads must fail")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("notify ignored its context while stdin was blocked")
	}
}

func TestCloseWithBlockedStdinWriteIsBounded(t *testing.T) {
	root := t.TempDir()
	dir := install(t, root, "deaf", "deaf", "deaf-ext", nil)
	inst := loadOne(t, dir, &Host{})
	if err := inst.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A write with a long deadline is stuck on the full pipe when Close runs.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	go func() { _ = inst.Notify(ctx, "turn_start", bigPayload()) }()
	time.Sleep(200 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		_ = inst.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownGrace + 3*time.Second):
		t.Fatal("Close hung on a stdin write the child never drains")
	}
}

type callerKey struct{}

// callerOf names the session a context was made for; "none" is the host's
// app-level fallback.
func callerOf(ctx context.Context) string {
	if id, ok := ctx.Value(callerKey{}).(string); ok {
		return id
	}
	return "none"
}

// A host_request that echoes its tool call's callId is answered in that call's
// context, so concurrent calls from different sessions reach their own session.
func TestHostRequestIsResolvedInItsCallsContext(t *testing.T) {
	sessions := map[string]*session.Session{}
	for _, id := range []string{"one", "two"} {
		s, err := session.Create(session.Options{Root: t.TempDir(), Cwd: t.TempDir(), Provider: "p", Model: id})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		sessions[id] = s
	}
	host := &Host{
		Artifacts: func(ctx context.Context) *session.Artifacts {
			if s := sessions[callerOf(ctx)]; s != nil {
				return s.Artifacts()
			}
			return nil
		},
		Metadata: func(ctx context.Context) map[string]any { return map[string]any{"sessionId": callerOf(ctx)} },
	}
	inst := loadOne(t, install(t, t.TempDir(), "ok", "ok", "ok-ext", nil), host)
	var wg sync.WaitGroup
	for id, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.WithValue(context.Background(), callerKey{}, id)
			content, isErr, err := inst.Call(ctx, "host_probe", json.RawMessage(`{}`), nil)
			if err != nil || isErr || !strings.Contains(content, `"sessionId":"`+id+`"`) {
				t.Errorf("%s: host_probe = %q isErr=%v err=%v", id, content, isErr, err)
			}
			if _, err := os.Stat(filepath.Join(s.Dir(), "artifacts", "probe.txt")); err != nil {
				t.Errorf("%s: its artifact is missing: %v", id, err)
			}
		}()
	}
	wg.Wait()
}

// A call canceled while its host_request is being answered still gets the
// reply written: the reply does not depend on the call's context.
func TestHostReplyIsWrittenAfterItsCallIsCanceled(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	host := &Host{Metadata: func(context.Context) map[string]any {
		close(started)
		<-release
		return map[string]any{"sessionId": "s"}
	}}
	inst := loadOne(t, install(t, t.TempDir(), "ok", "ok", "ok-ext", nil), host)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		_, _, _ = inst.Call(ctx, "host_info", json.RawMessage(`{}`), nil)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("host service was never called")
	}
	cancel()
	<-done
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(strings.Join(inst.Logs(), "\n"), "host reply") {
		if time.Now().After(deadline) {
			t.Fatal("the host reply was dropped after its call was canceled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A host_request without a callId keeps the host's app-level behavior: it is
// answered in the host context, which carries no session.
func TestHostRequestWithoutCallIDKeepsTheHostContext(t *testing.T) {
	host := &Host{Metadata: func(ctx context.Context) map[string]any { return map[string]any{"sessionId": callerOf(ctx)} }}
	inst := loadOne(t, install(t, t.TempDir(), "ok", "ok", "nocallid-ext", nil), host)
	ctx := context.WithValue(context.Background(), callerKey{}, "one")
	content, isErr, err := inst.Call(ctx, "host_info", json.RawMessage(`{}`), nil)
	if err != nil || isErr || !strings.Contains(content, `"sessionId":"none"`) {
		t.Fatalf("host_info = %q isErr=%v err=%v", content, isErr, err)
	}
}

// The host_request frame carries callId in the schema and in Frame.
func TestSchemaHostRequestAllowsCallID(t *testing.T) {
	if _, ok := schemaFrameProperties(t, "host_request")["callId"]; !ok {
		t.Fatal("the host_request schema has no callId property")
	}
}

// A host reply is a ready frame with result or error, so the schema allows both.
func TestSchemaReadyAllowsHostReplyFields(t *testing.T) {
	props := schemaFrameProperties(t, "ready")
	for _, name := range []string{"result", "error"} {
		if _, ok := props[name]; !ok {
			t.Errorf("the ready schema has no %s property", name)
		}
	}
}

// schemaFrameProperties returns the properties of the frame variant typ in
// protocol/extension.schema.json.
func schemaFrameProperties(t *testing.T, typ string) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "protocol", "extension.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs struct {
			Frame struct {
				OneOf []struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"oneOf"`
			} `json:"frame"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	for _, variant := range schema.Defs.Frame.OneOf {
		if string(variant.Properties["type"]) == `{"const": "`+typ+`"}` {
			return variant.Properties
		}
	}
	t.Fatalf("no %s frame in the schema", typ)
	return nil
}
