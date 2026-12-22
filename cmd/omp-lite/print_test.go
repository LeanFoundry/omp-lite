package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeModel serves an openai-completions endpoint from handler and points a
// temporary HOME at it as provider acme, model plain.
type fakeModel struct {
	mu       sync.Mutex
	requests []string
	calls    atomic.Int32
}

func (f *fakeModel) lastRequest() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

func newFakeModel(t *testing.T, handler func(call int, w http.ResponseWriter)) *fakeModel {
	t.Helper()
	f := &fakeModel{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, string(body))
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		handler(int(f.calls.Add(1)), w)
	}))
	t.Cleanup(srv.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ACME_API_KEY", "")
	yml := fmt.Sprintf("providers:\n  acme:\n    api: openai-completions\n    apiKey: literal-key\n    baseUrl: %s/v1\n    models:\n      - id: plain\n", srv.URL)
	path := filepath.Join(home, ".omp", "agent", "models.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

func sse(w http.ResponseWriter, frames ...string) {
	for _, frame := range frames {
		io.WriteString(w, "data: "+frame+"\n\n")
	}
	io.WriteString(w, "data: [DONE]\n\n")
}

func answer(text string) []string {
	return []string{
		fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, text),
		`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`,
	}
}

func pong(_ int, w http.ResponseWriter) { sse(w, answer("pong")...) }

func runPrintCmd(stdin string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestPrintTextMode(t *testing.T) {
	newFakeModel(t, pong)
	for _, args := range [][]string{
		{"--mode", "text", "-p", "ping", "-model", "acme/plain"},
		{"-p", "ping", "-model", "acme/plain"}, // plain -p is text mode
	} {
		code, out, errOut := runPrintCmd("", args...)
		if code != 0 || out != "pong\n" {
			t.Fatalf("%v: exit = %d, stdout = %q, stderr = %q", args, code, out, errOut)
		}
		if errOut != "Working...\n" {
			t.Fatalf("%v: stderr = %q, want only the working indicator", args, errOut)
		}
	}
}

// A json frame that cannot be encoded is reported, not dropped silently.
func TestLockedWriterReportsUnencodableFrame(t *testing.T) {
	var out, errOut bytes.Buffer
	w := &lockedWriter{w: &out, errw: &errOut}
	w.line(map[string]any{"cost": math.NaN()})
	if out.Len() != 0 || !strings.Contains(errOut.String(), "dropped an event that cannot be encoded") {
		t.Fatalf("stdout = %q, stderr = %q", out.String(), errOut.String())
	}
}

// Positional words outside a print run are no prompt; the user is told.
func TestPositionalWordsOutsidePrintRunAreReported(t *testing.T) {
	newFakeModel(t, pong)
	code, _, errOut := runPrintCmd("", "--mode", "acp", "-model", "acme/plain", "say", "hi")
	if code != 0 || !strings.Contains(errOut, "ignoring unexpected arguments: say hi") {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
}

// omp's print mode makes no model call at exit, so -p skips memory
// auto-retain.
func TestPrintSkipsAutoRetain(t *testing.T) {
	f := newFakeModel(t, pong)
	enableAutoRetain(t)
	if code, out, errOut := runPrintCmd("", "-p", "ping", "-model", "acme/plain"); code != 0 {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("%d model calls, want 1 (no auto-retain summary)", n)
	}
}

func TestPrintJSONMode(t *testing.T) {
	newFakeModel(t, pong)
	code, out, errOut := runPrintCmd("", "--mode", "json", "-p", "ping", "-model", "acme/plain")
	if code != 0 || errOut != "" {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	var header map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil {
		t.Fatalf("header: %v", err)
	}
	cwd, _ := os.Getwd()
	if header["type"] != "session" || header["version"] != float64(3) || header["id"] == "" || header["cwd"] != cwd {
		t.Fatalf("header = %v", header)
	}
	if ts, _ := header["timestamp"].(string); !strings.HasSuffix(ts, "Z") || len(ts) != len("2006-01-02T15:04:05.000Z") {
		t.Fatalf("timestamp = %v", header["timestamp"])
	}
	var types []string
	var events []map[string]any
	for _, line := range lines[1:] {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		events = append(events, ev)
		types = append(types, ev["type"].(string))
	}
	want := "agent_start turn_start message_start message_end message_start message_update message_update message_update message_end turn_end agent_end"
	if got := strings.Join(types, " "); got != want {
		t.Fatalf("events:\n got  %s\n want %s", got, want)
	}
	update := events[5]
	if _, ok := update["message"]; ok {
		t.Errorf("message_update keeps its message snapshot")
	}
	end := events[len(events)-1]
	if end["isTerminal"] != true || end["yielded"] != true || len(end["messages"].([]any)) != 2 {
		t.Fatalf("agent_end = %v", end)
	}
	asst := events[8]["message"].(map[string]any)
	if asst["stopReason"] != "stop" || asst["provider"] != "acme" || asst["model"] != "plain" {
		t.Fatalf("assistant message = %v", asst)
	}
	if usage := asst["usage"].(map[string]any); usage["input"] != float64(5) || usage["totalTokens"] != float64(6) {
		t.Fatalf("usage = %v", usage)
	}
}

func TestPrintJSONToolRound(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(file, []byte("hello note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call == 1 {
			args, _ := json.Marshal(map[string]string{"path": file})
			sse(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":%q}}]}}]}`, args),
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			return
		}
		sse(w, answer("done")...)
	})
	code, out, errOut := runPrintCmd("", "--mode", "json", "-p", "read it", "-model", "acme/plain")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	var types []string
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n")[1:] {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		label := ev["type"].(string)
		if label == "tool_execution_end" {
			if ev["isError"] != false || !strings.Contains(line, "hello note") {
				t.Fatalf("tool_execution_end = %s", line)
			}
		}
		types = append(types, label)
	}
	joined := strings.Join(types, " ")
	for _, want := range []string{"message_update", "tool_execution_start", "tool_execution_end", "turn_end turn_start", "agent_end"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
}

func TestPrintProviderErrorExitsOne(t *testing.T) {
	newFakeModel(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad key"}}`)
	})
	code, out, errOut := runPrintCmd("", "-p", "ping", "-model", "acme/plain")
	if code != 1 || out != "" || !strings.Contains(errOut, "Working...") || !strings.Contains(errOut, "bad key") {
		t.Fatalf("text: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	code, out, errOut = runPrintCmd("", "--mode", "json", "-p", "ping", "-model", "acme/plain")
	if code != 1 {
		t.Fatalf("json: exit = %d, stderr = %q", code, errOut)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	var end map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &end); err != nil {
		t.Fatal(err)
	}
	msgs := end["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if end["type"] != "agent_end" || last["stopReason"] != "error" || !strings.Contains(last["errorMessage"].(string), "bad key") {
		t.Fatalf("agent_end = %s", lines[len(lines)-1])
	}
}

func TestPrintRetriesGoToStderr(t *testing.T) {
	newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"message":"overloaded"}}`)
			return
		}
		sse(w, answer("pong")...)
	})
	code, out, errOut := runPrintCmd("", "--mode", "text", "-p", "ping", "-model", "acme/plain")
	if code != 0 || out != "pong\n" {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if !strings.Contains(errOut, "Working...\n") || !strings.Contains(errOut, "Retrying (1/3): ") || !strings.Contains(errOut, "overloaded") {
		t.Fatalf("stderr = %q", errOut)
	}
}

func TestPrintPromptSources(t *testing.T) {
	model := newFakeModel(t, pong)
	last := func() string { return model.lastRequest() }
	// positional words
	if code, out, errOut := runPrintCmd("", "--mode", "text", "-model", "acme/plain", "say", "hi"); code != 0 || out != "pong\n" {
		t.Fatalf("positional: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if !strings.Contains(last(), "say hi") {
		t.Fatalf("positional prompt not sent: %s", last())
	}
	// piped stdin alone
	if code, out, errOut := runPrintCmd("from the pipe\n", "--mode", "text", "-model", "acme/plain"); code != 0 || out != "pong\n" {
		t.Fatalf("stdin: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if !strings.Contains(last(), "from the pipe") {
		t.Fatalf("stdin prompt not sent: %s", last())
	}
	// stdin is prepended to -p and to positional words, as omp does
	runPrintCmd("the log", "--mode", "text", "-p", "explain", "-model", "acme/plain")
	if !strings.Contains(last(), `the log\nexplain`) {
		t.Fatalf("-p with stdin: %s", last())
	}
	runPrintCmd("the log", "--mode", "text", "-model", "acme/plain", "explain", "it")
	if !strings.Contains(last(), `the log\nexplain it`) {
		t.Fatalf("positional with stdin: %s", last())
	}
}

func TestReadPrintPrompt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flag    string
		words   []string
		stdin   string
		want    string
		fromCLI bool
	}{
		{"flag only", "do it", nil, "", "do it", true},
		{"words only", "", []string{"a", "b"}, "", "a b", true},
		{"stdin only keeps its text", "", nil, "  data\n", "  data\n", false},
		{"blank stdin is no stdin", "do it", nil, " \n\t", "do it", true},
		{"stdin before flag", "do it", nil, "data", "data\ndo it", false},
		{"stdin before words", "", []string{"do", "it"}, "data\n", "data\n\ndo it", false},
		{"nothing", "", nil, "", "", false},
	} {
		got, fromCLI, err := readPrintPrompt(context.Background(), tc.flag, tc.words, strings.NewReader(tc.stdin), io.Discard)
		if err != nil || got != tc.want || fromCLI != tc.fromCLI {
			t.Errorf("%s: got (%q, %v, %v), want (%q, %v)", tc.name, got, fromCLI, err, tc.want, tc.fromCLI)
		}
	}
}

func TestReadPrintPromptNoticesASlowPipe(t *testing.T) {
	old := stdinNoticeDelay
	stdinNoticeDelay = 20 * time.Millisecond
	t.Cleanup(func() { stdinNoticeDelay = old })
	pr, pw := io.Pipe()
	go func() {
		time.Sleep(150 * time.Millisecond)
		io.WriteString(pw, "late data")
		pw.Close()
	}()
	var notice bytes.Buffer
	got, _, err := readPrintPrompt(context.Background(), "", nil, pr, &notice)
	if err != nil || got != "late data" {
		t.Fatalf("got (%q, %v)", got, err)
	}
	if want := "Reading prompt from piped stdin (waiting for EOF; Ctrl+C to abort)\u2026\n"; notice.String() != want {
		t.Fatalf("notice = %q, want %q", notice.String(), want)
	}
	// a pipe that answers at once prints no notice
	stdinNoticeDelay = time.Hour
	notice.Reset()
	if _, _, err := readPrintPrompt(context.Background(), "", nil, strings.NewReader("quick"), &notice); err != nil || notice.Len() != 0 {
		t.Fatalf("quick pipe: err = %v, notice = %q", err, notice.String())
	}
}

func TestPrintWithoutPromptPrintsOnlyTheHeader(t *testing.T) {
	newFakeModel(t, pong)
	code, out, errOut := runPrintCmd("", "--mode", "json", "-model", "acme/plain")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || errOut != "" || len(lines) != 1 || !strings.Contains(lines[0], `"type":"session"`) {
		t.Fatalf("json: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if code, out, errOut := runPrintCmd("  \n", "--mode", "text", "-model", "acme/plain"); code != 0 || out != "" || errOut != "" {
		t.Fatalf("text: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
}

func TestPrintToolOutputKeepsSecretsOut(t *testing.T) {
	const secret = "zz-test-splitsecret-0123456789"
	t.Setenv("OMPTEST_API_KEY", secret)
	newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call == 1 {
			// the secret reaches stdout in two chunks, 500 ms apart
			args, _ := json.Marshal(map[string]string{"command": "printf 'live zz-test-split'; sleep 0.5; printf 'secret-0123456789 done\\n'; sleep 0.4"})
			sse(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":%q}}]}}]}`, args),
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
			return
		}
		sse(w, answer("done")...)
	})
	code, out, errOut := runPrintCmd("", "--mode", "json", "-y", "-p", "run it", "-model", "acme/plain")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("the raw secret reached stdout: %s", out)
	}
	var updates []string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, `"tool_execution_update"`) {
			updates = append(updates, line)
			var ev struct {
				PartialResult struct{ Content []struct{ Text string } }
			}
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatal(err)
			}
			// the command itself names the secret's first part; the output must not
			for _, c := range ev.PartialResult.Content {
				if strings.Contains(c.Text, "zz-test-split") {
					t.Fatalf("live output shows the secret's first part: %q", c.Text)
				}
			}
		}
	}
	if len(updates) < 2 || !strings.Contains(updates[len(updates)-1], "live $$") {
		t.Fatalf("live updates = %q, want 2 or more, the last with the secret as a placeholder", updates)
	}
}

func TestInvalidModeIsRejected(t *testing.T) {
	code, out, errOut := runPrintCmd("", "--mode", "bogus", "-p", "x")
	want := `Error: Invalid --mode value: "bogus". Expected one of: text, json, rpc, rpc-ui, acp.` + "\n"
	if code != 2 || out != "" || errOut != want {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
}

func TestSanitizeText(t *testing.T) {
	for in, want := range map[string]string{
		"plain\ttab\nline":      "plain\ttab\nline",
		"\x1b[31mred\x1b[0m":    "red",
		"a\rb\x00c\x7fd":        "abcd",
		"ok\xffbad":             "okbad",
		"\x1b]0;title\x07after": "after",
		"keep é and ☃":          "keep é and ☃",
		"a\u009bb":              "ab",               // a C1 control
		"caf\u00c2 \u00e9":      "caf\u00c2 \u00e9", // a literal Â is not a control
	} {
		if got := sanitizeText(in); got != want {
			t.Errorf("sanitizeText(%q) = %q, want %q", in, got, want)
		}
	}
}

func (f *fakeModel) sawText(text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, body := range f.requests {
		if strings.Contains(body, text) {
			return true
		}
	}
	return false
}

func TestPrintCompactRunsLocally(t *testing.T) {
	model := newFakeModel(t, pong)
	code, out, errOut := runPrintCmd("", "--mode", "json", "-p", "/compact", "-model", "acme/plain")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], `"manual_compaction_start"`) || !strings.Contains(lines[2], `"manual_compaction_end"`) {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	if errOut != "Compaction complete.\n" {
		t.Fatalf("stderr = %q, want omp's notice", errOut)
	}
	if model.sawText("/compact") {
		t.Fatalf("/compact reached the model")
	}
	// a focus argument is accepted and dropped
	if code, out, errOut := runPrintCmd("", "--mode", "text", "-p", "/compact keep the API notes", "-model", "acme/plain"); code != 0 || out != "" || errOut != "Compaction complete.\n" {
		t.Fatalf("with focus: exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
	// A /compact piped on stdin is text for the model, never a command.
	runPrintCmd("/compact", "--mode", "text", "-model", "acme/plain")
	if !model.sawText("/compact") {
		t.Fatalf("stdin /compact never reached the model")
	}
}

func TestReadPrintPromptStopsWaitingWhenCanceled(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { pw.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	done := make(chan error, 1)
	go func() {
		_, _, err := readPrintPrompt(ctx, "", nil, pr, io.Discard)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("readPrintPrompt is still blocked on the silent pipe after cancel")
	}
}
