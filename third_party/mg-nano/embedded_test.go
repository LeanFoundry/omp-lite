package mgnano

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
)

// fakeUpstream is a fake provider that answers Messages, Chat Completions and
// Responses requests by path and records the requests it got.
type fakeUpstream struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []recorded
}

type recorded struct {
	Path string
	Body map[string]any
	Head http.Header
}

func newUpstream(t *testing.T) *fakeUpstream {
	u := &fakeUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.Close)
	return u
}

func (u *fakeUpstream) last(t *testing.T) recorded {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.reqs) == 0 {
		t.Fatal("upstream got no request")
	}
	return u.reqs[len(u.reqs)-1]
}

func (u *fakeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	u.mu.Lock()
	u.reqs = append(u.reqs, recorded{Path: r.URL.Path, Body: body, Head: r.Header.Clone()})
	u.mu.Unlock()
	stream, _ := body["stream"].(bool)
	switch {
	case strings.HasSuffix(r.URL.Path, "/messages"):
		reply(w, stream, messagesJSON, messagesSSE)
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		reply(w, stream, chatJSON, chatSSE)
	case strings.HasSuffix(r.URL.Path, "/responses"):
		reply(w, stream, responsesJSON, responsesSSE)
	default:
		http.NotFound(w, r)
	}
}

func reply(w http.ResponseWriter, stream bool, body, sse string) {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

const messagesJSON = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"thinking","thinking":"hmm","signature":"SIG123"},{"type":"text","text":"hello"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":5}}`

const messagesSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG123"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`

const chatJSON = `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-x","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`

const chatSSE = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-x","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}

data: [DONE]

`

const responsesOutput = `[{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[{"type":"summary_text","text":"think"}]},{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}]`

const responsesJSON = `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-x","output":` + responsesOutput + `,"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`

const responsesSSE = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"gpt-x","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[{"type":"summary_text","text":"think"}]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":3,"output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":4,"item_id":"msg_1","output_index":1,"content_index":0,"delta":"hello"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":5,"output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","sequence_number":6,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-x","output":` + responsesOutput + `,"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}

`

// models are one deployment per upstream API on u.
func models(u *fakeUpstream) []Model {
	return []Model{
		{Name: "claude", Provider: "anthropic", Model: "claude-x", BaseURL: u.URL, APIKey: "ak"},
		{Name: "gpt-chat", Provider: "openai", Model: "gpt-x", BaseURL: u.URL + "/v1", APIKey: "ok"},
		{Name: "gpt-resp", Provider: "openai", Model: "gpt-x", BaseURL: u.URL + "/v1", APIKey: "ok", Mode: "responses"},
	}
}

// start returns a gateway that logs to a file in a temp directory, and that
// file's path. The gateway is closed at the end of the test.
func start(t *testing.T, cfg Config) (*Gateway, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "mg.log")
	if cfg.Log.Output == "" {
		cfg.Log = Log{Output: "file", File: logPath}
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(context.Background()) })
	return g, logPath
}

func post(t *testing.T, rt http.RoundTripper, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://embedded"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer caller-key")
	resp, err := (&http.Client{Transport: rt, Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func mustContain(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in:\n%s", w, got)
		}
	}
}

func TestTranslations(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u)})
	chat := func(model string, stream bool) string {
		b, _ := json.Marshal(map[string]any{"model": model, "stream": stream, "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
		return string(b)
	}
	cases := []struct {
		name, path, body, upstreamSuffix string
		want                             []string
	}{
		{"chat to messages", "/v1/chat/completions", chat("claude", false), "/v1/messages", []string{`"chat.completion"`, "hello"}},
		{"chat to messages, stream", "/v1/chat/completions", chat("claude", true), "/v1/messages", []string{"chat.completion.chunk", "hello", "[DONE]"}},
		{"chat to responses", "/v1/chat/completions", chat("gpt-resp", false), "/v1/responses", []string{`"chat.completion"`, "hello"}},
		{"chat to responses, stream", "/v1/chat/completions", chat("gpt-resp", true), "/v1/responses", []string{"chat.completion.chunk", "hello", "[DONE]"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, body := post(t, g.Transport(), c.path, c.body)
			if status != http.StatusOK {
				t.Fatalf("status %d: %s", status, body)
			}
			mustContain(t, body, c.want...)
			if got := u.last(t).Path; got != c.upstreamSuffix {
				t.Fatalf("upstream path %s, want %s", got, c.upstreamSuffix)
			}
		})
	}
}

func TestUpstreamCredentials(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u)})
	post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","messages":[{"role":"user","content":"hi"}]}`)
	if h := u.last(t).Head; h.Get("x-api-key") != "ak" || strings.Contains(h.Get("Authorization"), "caller-key") {
		t.Fatalf("anthropic upstream headers: x-api-key=%q Authorization=%q", h.Get("x-api-key"), h.Get("Authorization"))
	}
	post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`)
	if got := u.last(t).Head.Get("Authorization"); got != "Bearer ok" {
		t.Fatalf("openai upstream Authorization %q", got)
	}
}

func TestThinkingBlocksRoundTrip(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u)})
	_, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	mustContain(t, body, "thinking_blocks", "SIG123")
	status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"hello","thinking_blocks":[{"type":"thinking","thinking":"hmm","signature":"SIG123"}]},
		{"role":"user","content":"again"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	sent, _ := json.Marshal(u.last(t).Body["messages"])
	mustContain(t, string(sent), `"type":"thinking"`, `"signature":"SIG123"`)
}

func TestReasoningItemsRoundTrip(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u)})
	_, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-resp","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	mustContain(t, body, "reasoning_items", "ENC")
	status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-resp","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"hello","reasoning_items":[{"id":"rs_1","type":"reasoning","encrypted_content":"ENC","summary":[]}]},
		{"role":"user","content":"again"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	sent, _ := json.Marshal(u.last(t).Body["input"])
	mustContain(t, string(sent), `"type":"reasoning"`, `"encrypted_content":"ENC"`)
}

func countCalls(s string) int { return strings.Count(s, `{"log":"call"`) }

func TestCallLogFile(t *testing.T) {
	u := newUpstream(t)
	g, logPath := start(t, Config{Models: models(u)})
	for range 3 {
		post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`)
	}
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := countCalls(string(b)); n != 3 {
		t.Fatalf("%d call lines, want 3:\n%s", n, b)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if !json.Valid([]byte(line)) {
			t.Fatalf("not one JSON object per line: %q", line)
		}
	}
}

func TestNoSpoolDirectory(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	u := newUpstream(t)
	g, logPath := start(t, Config{Models: models(u)})
	post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`)
	assertEmpty := func(when string) {
		t.Helper()
		entries, err := os.ReadDir(tmp)
		if err != nil || len(entries) != 0 {
			t.Fatalf("%s: temp directory holds %v (err %v), want nothing", when, entries, err)
		}
	}
	assertEmpty("after the call")
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertEmpty("after Close")
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if n := countCalls(string(b)); n != 1 {
		t.Fatalf("%d call lines, want 1:\n%s", n, b)
	}
}

func TestCallLogStdStreams(t *testing.T) {
	for _, output := range []string{"stdout", "stderr"} {
		t.Run(output, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			std := &os.Stdout
			if output == "stderr" {
				std = &os.Stderr
			}
			saved := *std
			*std = w
			defer func() { *std = saved }()
			got := make(chan string)
			go func() { b, _ := io.ReadAll(r); got <- string(b) }()

			u := newUpstream(t)
			g, err := New(Config{Models: models(u), Log: Log{Output: output}})
			if err != nil {
				t.Fatal(err)
			}
			post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`)
			if err := g.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			w.Close()
			if n := countCalls(<-got); n != 1 {
				t.Fatalf("%d call lines on %s, want 1", n, output)
			}
		})
	}
}

func TestCallsOff(t *testing.T) {
	u := newUpstream(t)
	off := false
	logPath := filepath.Join(t.TempDir(), "mg.log")
	g, _ := start(t, Config{Models: models(u), Log: Log{Output: "file", File: logPath, Calls: &off}})
	post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`)
	_ = g.Close(context.Background())
	b, _ := os.ReadFile(logPath)
	if n := countCalls(string(b)); n != 0 {
		t.Fatalf("%d call lines with calls off", n)
	}
}

func TestTwoGateways(t *testing.T) {
	u := newUpstream(t)
	a, _ := start(t, Config{Models: models(u)})
	b, _ := start(t, Config{Models: models(u)})
	var wg sync.WaitGroup
	for _, g := range []*Gateway{a, b, a, b} {
		wg.Go(func() {
			if status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","stream":true,"messages":[{"role":"user","content":"hi"}]}`); status != 200 {
				t.Errorf("status %d: %s", status, body)
			}
		})
	}
	wg.Wait()
}

func TestSetModels(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{})
	if status, _ := post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","messages":[{"role":"user","content":"hi"}]}`); status != http.StatusNotFound {
		t.Fatalf("status %d before SetModels, want 404", status)
	}
	if err := g.SetModels(models(u)); err != nil {
		t.Fatal(err)
	}
	if status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","messages":[{"role":"user","content":"hi"}]}`); status != http.StatusOK {
		t.Fatalf("status %d after SetModels: %s", status, body)
	}
	if err := g.SetModels([]Model{{Name: "x", Provider: "nope", Model: "m"}}); err == nil {
		t.Fatal("SetModels accepted an unknown provider")
	}
}

func TestHandlerKeys(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u), Auth: Auth{Keys: []string{"good"}}})
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	for key, want := range map[string]int{"good": 200, "bad": 401} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("key %s: status %d, want %d", key, resp.StatusCode, want)
		}
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv("MG_TEST_KEY", "sk-test: #not yaml")
	cfg, err := Load(write("ok.yaml", `
listen: 127.0.0.1:4000
log: {output: stdout, format: text, level: debug}
models:
  - {name: a, provider: openai, model: m, api_key: "${MG_TEST_KEY}", params: {max_tokens: 5}}
router: {retries: 0, disable_cooldowns: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models[0].APIKey != "sk-test: #not yaml" || cfg.Router["retries"] != 0 {
		t.Fatalf("loaded %+v", cfg)
	}
	if _, err := Load(write("ok.json", `{"models":[{"name":"a","provider":"anthropic","model":"m"}]}`)); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"unknown key":       "modelz: []",
		"unset variable":    "models: [{name: a, provider: openai, model: m, api_key: '${MG_TEST_UNSET}'}]",
		"file without path": "log: {output: file}",
		"unknown output":    "log: {output: syslog}",
		"unknown provider":  "models: [{name: a, provider: bedrock, model: m}]",
		"missing name":      "models: [{provider: openai, model: m}]",
		"missing model":     "models: [{name: a, provider: openai}]",
	}
	for name, text := range bad {
		if _, err := Load(write("bad.yaml", text)); err == nil {
			t.Errorf("%s: Load accepted %q", name, text)
		}
	}
}

func TestExampleConfig(t *testing.T) {
	for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(k, "k")
	}
	cfg, err := Load("example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var providers []string
	for _, m := range cfg.Models {
		providers = append(providers, m.Provider)
	}
	if got := strings.Join(providers, ","); got != "openai,anthropic,openrouter,custom_openai" {
		t.Fatalf("providers %s", got)
	}
	// The custom entry, moved to a fake upstream with the same /v1 base path.
	u := newUpstream(t)
	cfg.Models[3].BaseURL = u.URL + "/v1"
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close(context.Background())
	if code, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"qwen-local","messages":[{"role":"user","content":"hi"}]}`); code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	if r := u.last(t); r.Path != "/v1/chat/completions" || r.Head.Get("Authorization") != "" {
		t.Fatalf("upstream got %s, Authorization %q", r.Path, r.Head.Get("Authorization"))
	}
}

func TestReasoningEffortToAnthropic(t *testing.T) {
	u := newUpstream(t)
	cases := []struct{ model, effort, thinking, config string }{
		{"claude-opus-5-5", "xhigh", `{"type":"adaptive"}`, `{"effort":"xhigh"}`},
		{"claude-fable-5-2", "minimal", `{"type":"adaptive"}`, `{"effort":"low"}`},
		{"claude-sonnet-4-6", "xhigh", `{"type":"adaptive"}`, `{"effort":"high"}`},
		{"claude-opus-4-7", "max", `{"type":"adaptive"}`, `{"effort":"max"}`},
		{"claude-sonnet-4-5-20250929", "minimal", `{"budget_tokens":1024,"type":"enabled"}`, `null`},
		{"claude-sonnet-4-20250514", "max", `{"budget_tokens":16384,"type":"enabled"}`, `null`},
		{"claude-3-7-sonnet-20250219", "high", `{"budget_tokens":4096,"type":"enabled"}`, `null`},
	}
	var list []Model
	for _, c := range cases {
		list = append(list, Model{Name: c.model, Provider: "anthropic", Model: c.model, BaseURL: u.URL, APIKey: "ak"})
	}
	g, _ := start(t, Config{Models: list})
	for _, c := range cases {
		status, body := post(t, g.Transport(), "/v1/chat/completions",
			`{"model":"`+c.model+`","max_tokens":32000,"reasoning_effort":"`+c.effort+`","messages":[{"role":"user","content":"hi"}]}`)
		if status != http.StatusOK {
			t.Fatalf("%s: status %d: %s", c.model, status, body)
		}
		sent := u.last(t).Body
		thinking, _ := json.Marshal(sent["thinking"])
		config, _ := json.Marshal(sent["output_config"])
		if string(thinking) != c.thinking || string(config) != c.config {
			t.Errorf("%s %s: thinking %s output_config %s, want %s %s", c.model, c.effort, thinking, config, c.thinking, c.config)
		}
	}
}

func TestThinkingBudgetFitsClientMaxTokens(t *testing.T) {
	u := newUpstream(t)
	model := "claude-sonnet-4-5-20250929"
	g, _ := start(t, Config{Models: []Model{{Name: "c", Provider: "anthropic", Model: model, BaseURL: u.URL, APIKey: "ak"}}})
	cases := []struct{ limit, effort, thinking string }{
		{`"max_tokens":16384`, "max", `{"budget_tokens":15360,"type":"enabled"}`},
		{`"max_completion_tokens":5000`, "high", `{"budget_tokens":3976,"type":"enabled"}`},
		{`"max_tokens":1500`, "high", `null`},
		{`"max_tokens":32000`, "high", `{"budget_tokens":4096,"type":"enabled"}`},
	}
	for _, c := range cases {
		status, body := post(t, g.Transport(), "/v1/chat/completions",
			`{"model":"c",`+c.limit+`,"reasoning_effort":"`+c.effort+`","messages":[{"role":"user","content":"hi"}]}`)
		if status != http.StatusOK {
			t.Fatalf("%s: status %d: %s", c.limit, status, body)
		}
		thinking, _ := json.Marshal(u.last(t).Body["thinking"])
		if string(thinking) != c.thinking {
			t.Errorf("%s %s: thinking %s, want %s", c.limit, c.effort, thinking, c.thinking)
		}
	}
}

func TestAnthropicBaseEndingInMessages(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: []Model{
		{Name: "proxy", Provider: "anthropic", Model: "claude-x", BaseURL: u.URL + "/v1/anthropic/messages", APIKey: "ak"},
		{Name: "plain", Provider: "anthropic", Model: "claude-x", BaseURL: u.URL + "/anthropic", APIKey: "ak"},
	}})
	for _, c := range []struct{ route, body, want string }{
		{"/v1/chat/completions", `{"model":"proxy","messages":[{"role":"user","content":"hi"}]}`, "/v1/anthropic/messages"},
		{"/v1/chat/completions", `{"model":"plain","messages":[{"role":"user","content":"hi"}]}`, "/anthropic/v1/messages"},
	} {
		if status, body := post(t, g.Transport(), c.route, c.body); status != http.StatusOK {
			t.Fatalf("%s: status %d: %s", c.route, status, body)
		}
		if got := u.last(t).Path; got != c.want {
			t.Errorf("%s %s: upstream path %s, want %s", c.route, c.body, got, c.want)
		}
	}
}

func TestAnthropicStartBlocksAndCacheWrites(t *testing.T) {
	sse := `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"plan","signature":"SIG9"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read","input":{"path":"a"}}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	t.Cleanup(up.Close)
	g, _ := start(t, Config{Models: []Model{{Name: "claude", Provider: "anthropic", Model: "claude-x", BaseURL: up.URL, APIKey: "ak"}}})
	status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","stream":true,"stream_options":{"include_usage":true},
		"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	mustContain(t, body, `"reasoning_content":"plan"`, `"signature":"SIG9"`, `"arguments":"{\"path\":\"a\"}"`,
		`"prompt_tokens":15`, `"cached_tokens":3`, `"cache_write_tokens":2`)
}

// Open-weight models on the Responses API (DeepSeek and others) stream
// their reasoning as reasoning_text rather than a summary, and want it
// passed back on the next turn.
func TestResponsesReasoningText(t *testing.T) {
	item := `{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"deep"}]}`
	output := `[` + item + `,{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}]`
	var mu sync.Mutex
	var sent map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		sent = body
		mu.Unlock()
		reply(w, body["stream"] == true, `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"ds","output":`+output+`,"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`,
			`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","created_at":1,"status":"in_progress","model":"ds","output":[]}}

data: {"type":"response.reasoning_text.delta","sequence_number":1,"item_id":"rs_1","output_index":0,"content_index":0,"delta":"deep"}

data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":`+item+`}

data: {"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_1","output_index":1,"content_index":0,"delta":"hello"}

data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"ds","output":`+output+`,"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}

`)
	}))
	t.Cleanup(up.Close)
	g, _ := start(t, Config{Models: []Model{{Name: "ds", Provider: "openai", Model: "ds", BaseURL: up.URL + "/v1", APIKey: "ok", Mode: "responses"}}})
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		b, _ := json.Marshal(sent)
		return string(b)
	}

	_, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"ds","stream":true,"reasoning_effort":"max","messages":[{"role":"user","content":"hi"}]}`)
	mustContain(t, body, `"reasoning_content":"deep"`, `"reasoning_text"`)
	mustContain(t, last(), `"reasoning":{"effort":"max"}`)

	_, body = post(t, g.Transport(), "/v1/chat/completions", `{"model":"ds","messages":[{"role":"user","content":"hi"}]}`)
	mustContain(t, body, `"reasoning_content":"deep"`, `"reasoning_text"`)

	status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"ds","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"hello","reasoning_items":[`+item+`]},
		{"role":"user","content":"again"}]}`)
	if status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	mustContain(t, last(), `"content":[{"text":"deep","type":"reasoning_text"}]`)
}

// Closing a streaming response body through Transport cancels the request to
// the upstream.
func TestTransportCancelStopsUpstream(t *testing.T) {
	canceled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.SplitN(chatSSE, "\n\n", 2)[0]+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	}))
	t.Cleanup(up.Close)
	g, _ := start(t, Config{Models: []Model{{Name: "m", Provider: "hosted_vllm", Model: "x", BaseURL: up.URL + "/v1"}}})
	req, _ := http.NewRequest(http.MethodPost, "http://embedded/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.Transport().RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case <-canceled:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream request was not canceled")
	}
}

func TestTransportAfterClose(t *testing.T) {
	g, _ := start(t, Config{})
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://embedded/v1/chat/completions", strings.NewReader(`{}`))
	if _, err := g.Transport().RoundTrip(req); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("RoundTrip after Close: %v, want net.ErrClosed", err)
	}
}

// A handler that panics fails its own request and nothing else.
func TestTransportHandlerPanic(t *testing.T) {
	var logs bytes.Buffer
	tr := &keyTransport{master: "m", log: slog.New(slog.NewTextHandler(&logs, nil))}
	tr.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/late" {
			_, _ = io.WriteString(w, "partial")
			w.(http.Flusher).Flush()
		}
		panic("boom")
	})
	get := func(path string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodGet, "http://embedded"+path, nil)
		return tr.RoundTrip(req)
	}
	if _, err := get("/early"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("panic before the header: %v, want io.ErrUnexpectedEOF", err)
	}
	resp, err := get("/late")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("panic after the header: body read %v, want io.ErrUnexpectedEOF", err)
	}
	resp.Body.Close()
	if err := tr.close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "boom") {
		t.Fatalf("panic not logged: %s", logs.String())
	}
}

// Chat Completions is the only inbound API.
func TestOtherRoutesAreNotServed(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u)})
	status, body := post(t, g.Transport(), "/v1/messages", `{"model":"claude","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusNotFound {
		t.Fatalf("POST /v1/messages: status %d, want 404: %s", status, body)
	}
}

// Transport serves the APIs and the model list. Health and metrics are the
// server's routes and answer only through Handler.
func TestTransportServesOnlyTheAPIs(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u)})
	do := func(rt http.RoundTripper, method, url string) int {
		t.Helper()
		req, _ := http.NewRequest(method, url, nil)
		resp, err := (&http.Client{Transport: rt, Timeout: 30 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/v1/models", 200}, {"GET", "/models", 200},
		{"GET", "/healthz", 404}, {"GET", "/readyz", 404}, {"GET", "/metrics", 404},
		{"GET", "/v1/chat/completions", 405},
	} {
		if got := do(g.Transport(), c.method, "http://embedded"+c.path); got != c.want {
			t.Errorf("Transport %s %s: status %d, want %d", c.method, c.path, got, c.want)
		}
	}
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/v1/models"} {
		if got := do(http.DefaultTransport, "GET", srv.URL+path); got != 200 {
			t.Errorf("Handler GET %s: status %d, want 200", path, got)
		}
	}
}

// A program that uses only New and Transport links the request path, not
// the server's routes or the metrics output.
func TestTransportLinksOnlyTheRequestPath(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a program")
	}
	bin := filepath.Join(t.TempDir(), "linkcheck")
	build := exec.Command("go", "build", "-o", bin, "./testdata/linkcheck")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	syms, err := exec.Command("go", "tool", "nm", bin).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"/internal/serving/server.newMux", "/internal/serving/metrics.(*Registry).WriteText", "net/http.(*ServeMux).Handle"} {
		if bytes.Contains(syms, []byte(s)) {
			t.Errorf("a Transport-only program links %s", s)
		}
	}
}

// The caller reads the response header after a Flush; a Write after it must
// not change that header.
func TestTransportHeaderFrozenAfterFlush(t *testing.T) {
	tr := &keyTransport{master: "m", log: slog.New(slog.DiscardHandler)}
	tr.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "hello")
	})
	req, _ := http.NewRequest(http.MethodGet, "http://embedded/", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		t.Fatalf("Content-Type %q set after the response was handed to the caller", ct)
	}
}

// The request context ends once the handler has returned, as with net/http,
// and the body still ends with io.EOF.
func TestTransportCancelsContextAfterHandler(t *testing.T) {
	tr := &keyTransport{master: "m", log: slog.New(slog.DiscardHandler)}
	ctxs := make(chan context.Context, 1)
	tr.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxs <- r.Context()
		_, _ = io.WriteString(w, "ok")
	})
	for range 200 {
		req, _ := http.NewRequest(http.MethodGet, "http://embedded/", nil)
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "ok" {
			t.Fatalf("body %q, err %v; want ok, nil", b, err)
		}
		select {
		case <-(<-ctxs).Done():
		case <-time.After(2 * time.Second):
			t.Fatal("request context still live after the handler returned")
		}
		if _, err := resp.Body.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("read after the end: %v, want io.EOF", err)
		}
		resp.Body.Close()
	}
}

// A caller that never reads the body cannot hold the handler past
// SERVING_WRITE_TIMEOUT.
func TestWriteTimeoutAppliesToStalledReader(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u), Env: map[string]string{"SERVING_WRITE_TIMEOUT": "200ms"}})
	req, _ := http.NewRequest(http.MethodPost, "http://embedded/v1/chat/completions", strings.NewReader(`{"model":"gpt-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.Transport().RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		t.Fatalf("handler still blocked on the unread body: %v", err)
	}
	if _, err := io.ReadAll(resp.Body); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("body read: %v, want os.ErrDeadlineExceeded", err)
	}
}

// A call log that cannot be encoded is skipped with a warning; the records
// around it are written.
func TestCallSinkSkipsUnencodableRecord(t *testing.T) {
	var out, logs bytes.Buffer
	s := callSink{w: &lineWriter{w: &out}, log: slog.New(slog.NewTextHandler(&logs, nil)), on: true}
	ok := func(id string) *accounting.CallLog { return &accounting.CallLog{RequestID: id} }
	n, err := s.Write(context.Background(), []*accounting.CallLog{ok("a"), {RequestID: "bad", Cost: math.NaN()}, ok("b")})
	if n != 3 || err != nil {
		t.Fatalf("Write = %d, %v; want 3, nil", n, err)
	}
	if got := countCalls(out.String()); got != 2 || !strings.Contains(out.String(), `"request_id":"b"`) {
		t.Fatalf("%d call lines, want a and b:\n%s", got, out.String())
	}
	if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), "request_id=bad") {
		t.Fatalf("want one warning naming the record:\n%s", logs.String())
	}
}

var errDisk = errors.New("disk full")

// failAfter accepts ok writes, then fails with errDisk.
type failAfter struct{ ok int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.ok == 0 {
		return 0, errDisk
	}
	f.ok--
	return len(p), nil
}

// A write failure reports how many records were written, so a retry does not
// repeat lines.
func TestCallSinkWriteFailureCountsWritten(t *testing.T) {
	s := callSink{w: &lineWriter{w: &failAfter{ok: 1}}, log: slog.New(slog.DiscardHandler), on: true}
	n, err := s.Write(context.Background(), []*accounting.CallLog{{RequestID: "a"}, {RequestID: "b"}, {RequestID: "c"}})
	if n != 1 || !errors.Is(err, errDisk) {
		t.Fatalf("Write = %d, %v; want 1 and the write error", n, err)
	}
}

// A call log that cannot be written must not fill the queue: the gateway
// keeps answering after more requests than the queue holds.
func TestCallLogWriteFailureDoesNotRefuseRequests(t *testing.T) {
	u := newUpstream(t)
	g, _ := start(t, Config{Models: models(u), Env: map[string]string{
		"SERVING_ACCOUNTING_MAX_PENDING": "3", "SERVING_LOG_FLUSH_INTERVAL": "20ms",
	}})
	_ = g.logFile.Close() // every later write fails
	for i := range 10 {
		if status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`); status != http.StatusOK {
			t.Fatalf("request %d: status %d: %s", i, status, body)
		}
		time.Sleep(60 * time.Millisecond)
	}
}

// A record whose cost is infinite cannot be encoded; it must not block the
// later records or refuse requests.
func TestUnencodableCallLogDoesNotBlockLaterRecords(t *testing.T) {
	u := newUpstream(t)
	ms := models(u)
	ms[1].Price = map[string]any{"schema": 1, "currency": "USD", "unit_tokens": 1,
		"rate_sets": []any{map[string]any{"rates": map[string]any{"input": 1e308, "output": 1e308}}}}
	g, logPath := start(t, Config{Models: ms, Env: map[string]string{
		"SERVING_ACCOUNTING_MAX_PENDING": "3", "SERVING_LOG_FLUSH_INTERVAL": "20ms",
	}})
	for i := range 8 {
		if status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`); status != http.StatusOK {
			t.Fatalf("request %d: status %d: %s", i, status, body)
		}
		time.Sleep(60 * time.Millisecond)
	}
	post(t, g.Transport(), "/v1/chat/completions", `{"model":"claude","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`)
	if err := g.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(logPath)
	if n := strings.Count(string(b), `"model_group":"claude"`); n != 1 {
		t.Fatalf("%d call lines of the model after the unencodable ones, want 1:\n%s", n, b)
	}
	if !strings.Contains(string(b), "cannot be encoded") {
		t.Fatalf("no warning about the dropped records:\n%s", b)
	}
}

// An API key is used as given, even one that happens to be valid base64 of
// sealed-value length, as an OpenAI project key (164 URL-safe characters) is.
func TestBase64ShapedAPIKey(t *testing.T) {
	u := newUpstream(t)
	key := "sk-proj-" + strings.Repeat("Ab3_x-Q9", 19) + "abcd"
	g, _ := start(t, Config{Models: []Model{{Name: "m", Provider: "openai", Model: "gpt-x", BaseURL: u.URL + "/v1", APIKey: key}}})
	if status, body := post(t, g.Transport(), "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	if got := u.last(t).Head.Get("Authorization"); got != "Bearer "+key {
		t.Fatalf("upstream Authorization %q", got)
	}
}

// A provider's long Retry-After reaches the client on the gateway's own
// error, so the caller can wait it out instead of retrying at once.
func TestProviderRetryAfterReachesTheClient(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error"}}`)
	}))
	t.Cleanup(up.Close)
	g, _ := start(t, Config{Models: []Model{{Name: "gpt-chat", Provider: "openai", Model: "gpt-x", BaseURL: up.URL + "/v1", APIKey: "ok"}}})
	req, _ := http.NewRequest(http.MethodPost, "http://embedded/v1/chat/completions", strings.NewReader(`{"model":"gpt-chat","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer caller-key")
	resp, err := (&http.Client{Transport: g.Transport(), Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got == "" {
		t.Fatalf("no Retry-After on the 429: %s", body)
	} else if n, _ := strconv.Atoi(got); n < 100 || n > 120 {
		t.Fatalf("Retry-After = %q, want about 120", got)
	}
}

// A provider's x-should-retry: false reaches the client, which then skips its
// own retries of the same model.
func TestProviderShouldRetryFalseReachesTheClient(t *testing.T) {
	for _, value := range []string{"false", "true", ""} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if value != "" {
				w.Header().Set("X-Should-Retry", value)
			}
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"out of quota"}}`)
		}))
		t.Cleanup(up.Close)
		g, _ := start(t, Config{Models: []Model{{Name: "claude", Provider: "anthropic", Model: "claude-x", BaseURL: up.URL, APIKey: "ok"}}})
		req, _ := http.NewRequest(http.MethodPost, "http://embedded/v1/chat/completions", strings.NewReader(`{"model":"claude","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Transport: g.Transport(), Timeout: 60 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := ""
		if value == "false" {
			want = "false"
		}
		if got := resp.Header.Get("X-Should-Retry"); got != want || resp.Header.Get("Retry-After") == "" {
			t.Errorf("provider sent %q: X-Should-Retry = %q, want %q; Retry-After = %q", value, got, want, resp.Header.Get("Retry-After"))
		}
	}
}
