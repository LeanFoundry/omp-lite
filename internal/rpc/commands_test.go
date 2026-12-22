package rpc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"omp-lite/internal/ompwire"
)

func TestCommandErrors(t *testing.T) {
	b := newFake()
	b.models = []ModelInfo{{ID: "m", Provider: "p", Name: "M", Input: []string{"text"}}}
	h := start(t, b)
	h.startup()
	for _, tc := range []struct{ line, error, code string }{
		{`{"type":"negotiate_protocol"}`, "Unsupported RPC protocol version: undefined", ""},
		{`{"type":"set_event_filter"}`, "events must be null or an array of non-empty event type strings", ""},
		{`{"type":"set_event_filter","events":[""]}`, "events must be null or an array of non-empty event type strings", ""},
		{`{"type":"set_event_filter","events":null,"messageUpdates":"x"}`, `messageUpdates must be "full" or "delta"`, ""},
		{`{"type":"set_subagent_subscription","level":"all"}`, "Invalid subagent subscription level: all", ""},
		{`{"type":"cancel_subagent"}`, "`subagentId` must be a non-empty string.", ""},
		{`{"type":"cancel_subagent","subagentId":""}`, "`subagentId` must be a non-empty string.", ""},
		{`{"type":"bash","command":"x","excludeFromContext":null}`, "excludeFromContext must be a boolean", ""},
		{`{"type":"get_entries","since":"nope"}`, "Unknown entries cursor: nope", "unknown_since"},
		{`{"type":"get_messages_page","limit":0}`, "RPC message page limit must be between 1 and 256", ""},
		{`{"type":"get_messages_page","limit":257}`, "RPC message page limit must be between 1 and 256", ""},
		{`{"type":"get_messages_page","cursor":"!!"}`, "Invalid RPC message cursor", ""},
		{`{"type":"set_model","provider":"p","modelId":"zz"}`, "Model not found: p/zz", ""},
	} {
		got := h.call(tc.line)
		if got["success"] != false || got["error"] != tc.error {
			t.Errorf("%s\n got %v\nwant error %q", tc.line, got, tc.error)
		}
		if code, _ := got["code"].(string); code != tc.code {
			t.Errorf("%s: code %q, want %q", tc.line, code, tc.code)
		}
	}
}

func data(t *testing.T, f map[string]any) map[string]any {
	t.Helper()
	if f["success"] != true {
		t.Fatalf("not a success: %v", f)
	}
	d, _ := f["data"].(map[string]any)
	return d
}

func TestSimpleCommandResults(t *testing.T) {
	b := newFake()
	h := start(t, b)
	h.startup()
	for _, tc := range []struct{ line, want string }{
		{`{"type":"set_event_filter","events":["agent_end"],"messageUpdates":"delta"}`, `{"events":["agent_end"],"messageUpdates":"delta"}`},
		{`{"type":"set_event_filter","events":null}`, `{"events":null,"messageUpdates":"full"}`},
		{`{"type":"set_subagent_subscription","level":"events"}`, `{"level":"off"}`},
		{`{"type":"cancel_subagent","subagentId":"sub-9"}`, `{"cancelled":false}`},
		{`{"type":"set_ask_dialog","enabled":true}`, `{"enabled":false}`},
		{`{"type":"set_ask_dialog","enabled":"yes"}`, `{"enabled":false}`},
		{`{"type":"get_subagents"}`, `{"subagents":[]}`},
		{`{"type":"get_available_models"}`, `{"models":[]}`},
		{`{"type":"get_last_assistant_text"}`, `{"text":null}`},
		{`{"type":"get_entries"}`, `{"entries":[],"leafId":"r1"}`},
		{`{"type":"bash","command":"echo hi"}`, `{"cancelled":false,"output":"out:echo hi","outputBytes":4,"outputLines":1,"totalBytes":4,"totalLines":1,"truncated":false}`},
		{`{"type":"new_session"}`, `{"cancelled":false}`},
		{`{"type":"open_session","sessionId":"abc"}`, `{"cancelled":false,"resumed":true,"sessionFile":"/tmp/s1","sessionId":"s1"}`},
		{`{"type":"set_host_tools","tools":[]}`, `{"toolNames":[]}`},
		{`{"type":"compact"}`, `{"firstKeptEntryId":"","summary":"sum","tokensBefore":0}`},
	} {
		got, _ := json.Marshal(data(t, h.call(tc.line)))
		if string(got) != tc.want {
			t.Errorf("%s\n got %s\nwant %s", tc.line, got, tc.want)
		}
	}
}

func TestGetLastAssistantText(t *testing.T) {
	b := newFake()
	b.messages = []ompwire.Message{
		ompwire.UserMessage{Role: "user"},
		assistant("completed", ""),
		ompwire.AssistantMessage{Role: "assistant", StopReason: "aborted", Content: []any{}},
	}
	h := start(t, b)
	h.startup()
	if got := data(t, h.call(`{"type":"get_last_assistant_text"}`)); got["text"] != "hi" {
		t.Fatalf("got %v", got)
	}
}

func TestGetStateLeavesOutOffWhenTheModelRequiresAnEffort(t *testing.T) {
	b := newFake()
	b.session.Efforts = []string{"low", "high"}
	b.session.Thinking = "low"
	b.session.RequiresEffort = true
	h := start(t, b)
	h.startup()
	got := data(t, h.call(`{"type":"get_state"}`))
	if levels, _ := json.Marshal(got["thinkingLevels"]); string(levels) != `["low","high"]` {
		t.Errorf("thinkingLevels %s", levels)
	}
}

func TestGetStateHasTheRequiredFields(t *testing.T) {
	b := newFake()
	b.session.Efforts = []string{"low", "high", "weird"}
	b.session.Thinking = "weird"
	b.messages = []ompwire.Message{ompwire.UserMessage{Role: "user"}, assistant("completed", "")}
	h := start(t, b)
	h.startup()
	got := data(t, h.call(`{"type":"get_state"}`))
	for key, want := range map[string]any{
		"sessionId": "s1", "sessionFile": "/tmp/s1", "isStreaming": false, "isCompacting": false,
		"steeringMode": "one-at-a-time", "followUpMode": "one-at-a-time", "interruptMode": "immediate",
		"messageCount": float64(2), "queuedMessageCount": float64(0), "isSettled": true,
		"hasPendingAsyncWork": false, "thinkingLevel": "off", "autoCompactionEnabled": false,
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	if levels, _ := json.Marshal(got["thinkingLevels"]); string(levels) != `["off","low","high"]` {
		t.Errorf("thinkingLevels %s", levels)
	}
	for _, key := range []string{"tokensPerSecond", "goal"} {
		if v, has := got[key]; !has || v != nil {
			t.Errorf("%s must be present and null, got %v", key, v)
		}
	}
	queued, _ := json.Marshal(got["queuedMessages"])
	if string(queued) != `{"followUp":[],"liveSteered":0,"steering":[]}` {
		t.Errorf("queuedMessages %s", queued)
	}
	for _, key := range []string{"todoPhases", "systemPrompt", "dumpTools"} {
		if list, ok := got[key].([]any); !ok || len(list) != 0 {
			t.Errorf("%s must be an empty array, got %v", key, got[key])
		}
	}
}

func TestSessionStats(t *testing.T) {
	b := newFake()
	call := ompwire.ToolCall{Type: "toolCall", ID: "c", Name: "read"}
	a := ompwire.AssistantMessage{Role: "assistant", Content: []any{call}, Usage: ompwire.Usage{Cost: ompwire.UsageCost{Total: 0.5}}}
	b.messages = []ompwire.Message{ompwire.UserMessage{Role: "user"}, a, ompwire.ToolResultMessage{Role: "toolResult"}, assistant("completed", "")}
	h := start(t, b)
	h.startup()
	got := data(t, h.call(`{"type":"get_session_stats"}`))
	for key, want := range map[string]any{
		"sessionId": "s1", "userMessages": float64(1), "assistantMessages": float64(2), "toolCalls": float64(1),
		"toolResults": float64(1), "totalMessages": float64(4), "premiumRequests": float64(0), "cost": 0.5,
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}
	tokens, _ := json.Marshal(got["tokens"])
	if string(tokens) != `{"cacheRead":0,"cacheWrite":0,"input":3,"output":4,"reasoning":0,"total":7}` {
		t.Errorf("tokens %s", tokens)
	}
}

func TestMessagePaging(t *testing.T) {
	b := newFake()
	for i := 0; i < 5; i++ {
		b.messages = append(b.messages, ompwire.UserMessage{Role: "user", Timestamp: int64(i)})
	}
	h := start(t, b)
	h.startup()
	var stamps []float64
	cursor := ""
	for pages := 0; ; pages++ {
		line := `{"type":"get_messages_page","limit":2}`
		if cursor != "" {
			line = fmt.Sprintf(`{"type":"get_messages_page","limit":2,"cursor":%q}`, cursor)
		}
		page := data(t, h.call(line))
		if page["totalMessages"] != float64(5) {
			t.Fatalf("total %v", page["totalMessages"])
		}
		for _, m := range page["messages"].([]any) {
			stamps = append(stamps, m.(map[string]any)["timestamp"].(float64))
		}
		next, _ := page["nextCursor"].(string)
		if next == "" {
			break
		}
		if pages > 5 {
			t.Fatal("paging does not end")
		}
		cursor = next
	}
	if fmt.Sprint(stamps) != "[0 1 2 3 4]" {
		t.Fatalf("paged %v", stamps)
	}

	// a cursor from before the session changed is stale
	b.mu.Lock()
	b.messages = append(b.messages, ompwire.UserMessage{Role: "user"})
	b.mu.Unlock()
	cur := base64.RawURLEncoding.EncodeToString([]byte(`{"version":1,"sessionId":"s1","leafId":"r1","messageCount":5,"offset":2}`))
	got := h.call(fmt.Sprintf(`{"type":"get_messages_page","cursor":%q}`, cur))
	if got["error"] != "RPC message cursor is stale" || got["code"] != "stale_cursor" {
		t.Fatalf("stale %v", got)
	}
}

func TestMessagePagingWhileStreamingIsBusy(t *testing.T) {
	b := newFake()
	b.run = blockingRun(make(chan struct{}))
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"a"}`)
	got := h.call(`{"type":"get_messages_page"}`)
	if got["error"] != "Cannot page messages while the session is changing" || got["code"] != "session_busy" {
		t.Fatalf("busy %v", got)
	}
	st := data(t, h.call(`{"type":"get_state"}`))
	if st["isStreaming"] != true || st["isSettled"] != false {
		t.Fatalf("state %v", st)
	}
}

func TestBashOutputIsScrubbed(t *testing.T) {
	b := newFake()
	h := start(t, b)
	h.startup()
	got := data(t, h.call(`{"type":"bash","command":"echo SECRET"}`))
	if out := got["output"].(string); strings.Contains(out, "SECRET") {
		t.Fatalf("secret leaked: %q", out)
	}
}

// A session change that cannot reach its target must leave the live run alone.
func TestFailedSessionChangeKeepsTheRun(t *testing.T) {
	cases := []struct {
		command string
		findErr error
		fails   bool
	}{
		{`{"type":"switch_session","sessionId":"bad"}`, fmt.Errorf("corrupt"), true},
		{`{"type":"open_session","sessionId":"bad"}`, fmt.Errorf("ambiguous"), true},
		{`{"type":"open_session","sessionId":"new-id"}`, fmt.Errorf("%w: new-id", ErrSessionNotFound), false},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			b := newFake()
			b.findErr = tc.findErr
			release := make(chan struct{})
			cancelled := make(chan struct{})
			b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
				emit(ompwire.Event{"type": "agent_start"})
				select {
				case <-ctx.Done():
					close(cancelled)
				case <-release:
				}
				emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
			}
			h := start(t, b)
			h.startup()
			h.send(`{"id":"p","type":"prompt","message":"go"}`)
			h.until("agent_start")
			h.send(strings.Replace(tc.command, `{`, `{"id":"c",`, 1))
			var got map[string]any
			for got == nil || got["id"] != "c" {
				got = h.frame()
			}
			if (got["success"] == false) != tc.fails {
				t.Fatalf("%s -> %v, want failure=%v", tc.command, got, tc.fails)
			}
			select {
			case <-cancelled:
				if tc.fails {
					t.Fatalf("%s aborted the live run although the target failed", tc.command)
				}
			default:
				if !tc.fails {
					t.Fatalf("%s did not abort the live run", tc.command)
				}
				close(release)
			}
			go io.Copy(io.Discard, h.out) // the run's closing frames
			h.finish()
		})
	}
}

// omp-lite has no way to attach an image to a turn, so a command that carries
// images fails instead of running without them.
func TestPromptImagesAreRefused(t *testing.T) {
	b := newFake()
	ran := make(chan string, 8)
	b.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) { ran <- prompt }
	h := start(t, b)
	h.startup()
	const images = `"images":[{"type":"image","data":"aGk=","mimeType":"image/png"}]`
	for _, kind := range []string{"prompt", "steer", "follow_up", "abort_and_prompt"} {
		got := h.call(fmt.Sprintf(`{"type":%q,"message":"what is this?",%s}`, kind, images))
		if got["success"] != false || got["command"] != kind || got["error"] != "images are not supported" {
			t.Errorf("%s: %v", kind, got)
		}
	}
	h.finish()
	if n := len(ran); n != 0 {
		t.Fatalf("%d runs started", n)
	}
}

func TestPromptWithAnEmptyImageListRuns(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	for _, images := range []string{"[]", "null"} {
		if got := h.call(`{"type":"prompt","message":"hi","images":` + images + `}`); got["success"] != true {
			t.Fatalf("images %s: %v", images, got)
		}
		h.until("session_settled")
	}
}

// A blank steer or follow_up is handled without a run, as in omp.
func TestBlankSteerAndFollowUpStartNothing(t *testing.T) {
	b := newFake()
	ran := make(chan string, 2)
	b.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) { ran <- prompt }
	h := start(t, b)
	h.startup()
	for _, kind := range []string{"steer", "follow_up"} {
		if got := h.call(fmt.Sprintf(`{"type":%q,"message":" \n"}`, kind)); got["success"] != true {
			t.Errorf("%s: %v", kind, got)
		}
	}
	h.finish()
	if n := len(ran); n != 0 {
		t.Fatalf("%d runs started", n)
	}
}
