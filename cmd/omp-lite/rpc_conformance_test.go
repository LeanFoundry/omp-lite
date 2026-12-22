package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
)

// rpcFrameLog records every frame the SDK client delivers, so a test can fail
// on frames the SDK cannot decode (UnknownNotification).
type rpcFrameLog struct {
	mu       sync.Mutex
	counts   map[string]int
	unknowns []omprpc.UnknownNotification
	done     chan struct{}
}

func (l *rpcFrameLog) waitFor(t *testing.T, frameType string, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		l.mu.Lock()
		got := l.counts[frameType]
		l.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("saw %d of %d %s frames", got, n, frameType)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func rpcFrameType(t *testing.T, frame omprpc.RpcServerFrame) string {
	t.Helper()
	var head struct {
		Type string `json:"type"`
	}
	data, err := frame.MarshalJSON()
	if err == nil {
		err = json.Unmarshal(data, &head)
	}
	if err != nil {
		t.Errorf("re-encode %T: %v", frame.Value, err)
	}
	return head.Type
}

func messageText(content omprpc.MessageContent) string {
	if content.String != nil {
		return *content.String
	}
	var text strings.Builder
	for _, block := range content.Array {
		if value, ok := block.Value.(omprpc.TextContent); ok {
			text.WriteString(value.Text)
		}
	}
	return text.String()
}

// startOmpLiteRPC runs the built bin/omp-lite in rpc mode against the current
// HOME (set by newFakeModel) and returns the SDK client and its frame log.
func startOmpLiteRPC(t *testing.T, options ...omprpc.Option) (*omprpc.Client, *rpcFrameLog, func()) {
	t.Helper()
	return startOmpLiteRPCWith(t, nil, nil, options...)
}

// startOmpLiteRPCWith adds launch flags after --mode rpc (a later --mode wins)
// and hands each extension UI request to onUI on the frame goroutine.
func startOmpLiteRPCWith(t *testing.T, extraArgs []string, onUI func(*omprpc.Client, omprpc.ExtensionUiRequest), options ...omprpc.Option) (*omprpc.Client, *rpcFrameLog, func()) {
	t.Helper()
	bin, err := filepath.Abs("../../bin/omp-lite")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("bin/omp-lite is missing; build it with ./scripts/build-native.sh")
	}
	cmd := omprpc.LaunchOptions{Executable: bin, Model: "acme/plain", NoSession: true, NoSkills: true, ExtraArgs: extraArgs}.Command()
	cmd.Dir = t.TempDir()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client, err := omprpc.Start(ctx, cmd, options...)
	if err != nil {
		t.Fatalf("start: %v\n%s", err, stderr.String())
	}
	t.Cleanup(func() { _ = client.Close() })
	if client.ProtocolVersion() != 2 {
		t.Fatalf("negotiated protocol %d", client.ProtocolVersion())
	}
	log := &rpcFrameLog{counts: map[string]int{}, done: make(chan struct{})}
	go func() {
		defer close(log.done)
		for frame := range client.Frames() {
			log.mu.Lock()
			if unknown, ok := frame.Value.(omprpc.UnknownNotification); ok {
				log.unknowns = append(log.unknowns, unknown)
			} else {
				log.counts[rpcFrameType(t, frame)]++
			}
			log.mu.Unlock()
			if ui, ok := frame.Value.(omprpc.ExtensionUiRequest); ok && onUI != nil {
				onUI(client, ui)
			}
		}
	}()
	return client, log, func() {
		if err := client.Close(); err != nil {
			t.Errorf("close: %v\n%s", err, stderr.String())
		}
		<-log.done
		log.mu.Lock()
		defer log.mu.Unlock()
		for _, unknown := range log.unknowns {
			t.Errorf("unknown frame %q (err %v): %.300s", unknown.Type, unknown.Err, unknown.Raw)
		}
		if stderr.Len() != 0 {
			t.Logf("stderr: %s", stderr.String())
		}
	}
}

func TestRPCModeThroughOmpSDK(t *testing.T) {
	var model *fakeModel
	model = newFakeModel(t, func(call int, w http.ResponseWriter) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(model.lastRequest()), &req); err != nil || len(req.Messages) == 0 {
			t.Errorf("model request: %v", err)
		}
		last := req.Messages[len(req.Messages)-1]
		switch {
		case last.Role == "tool":
			sse(w, answer("tool said: host:hello")...)
		case strings.Contains(fmt.Sprint(last.Content), "please use echo_host"):
			sse(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"echo_host","arguments":%q}}]}}]}`, `{"message":"hello"}`),
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":3}}`)
		default:
			sse(w, answer("pong")...)
		}
	})

	var calls atomic.Int32
	var callArgs atomic.Value
	echoHost := omprpc.HostTool{
		Definition: omprpc.HostToolDefinition{
			Name:        "echo_host",
			Description: "Echo a message back from the host.",
			Parameters: map[string]json.RawMessage{
				"type":       json.RawMessage(`"object"`),
				"properties": json.RawMessage(`{"message":{"type":"string"}}`),
				"required":   json.RawMessage(`["message"]`),
			},
			LoadMode: omprpc.Ptr(omprpc.ToolLoadModeEssential),
		},
		Handler: func(ctx context.Context, call *omprpc.HostToolCall, args json.RawMessage) (omprpc.HostToolResultPayload, error) {
			calls.Add(1)
			callArgs.Store(string(args))
			var params struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return omprpc.HostToolResultPayload{}, err
			}
			if err := call.SendUpdate(omprpc.TextResult("echoing")); err != nil {
				return omprpc.HostToolResultPayload{}, err
			}
			return omprpc.TextResult("host:" + params.Message), nil
		},
	}
	client, log, finish := startOmpLiteRPC(t, omprpc.WithHostTools(echoHost))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	state, err := client.GetState(ctx)
	if err != nil {
		t.Fatalf("get_state: %v", err)
	}
	if state.SessionID == "" || !state.IsSettled {
		t.Fatalf("get_state: sessionId=%q isSettled=%v", state.SessionID, state.IsSettled)
	}
	commands, err := client.GetAvailableCommands(ctx)
	if err != nil {
		t.Fatalf("get_available_commands: %v", err)
	}
	if len(commands) != 1 || commands[0].Name != "compact" {
		t.Fatalf("get_available_commands: %#v", commands)
	}
	log.waitFor(t, "available_commands_update", 1)

	if events, err := client.SetEventFilter(ctx, omprpc.SetEventFilterCommand{Events: nil}); err != nil || events != nil {
		t.Fatalf("set_event_filter: %v %v", events, err)
	}
	_, err = client.GetEntries(ctx, omprpc.GetEntriesCommand{Since: omprpc.Ptr("no-such-entry")})
	var failure *omprpc.CommandError
	if !errors.As(err, &failure) || failure.Code != "unknown_since" {
		t.Fatalf("get_entries: %v", err)
	}
	if cancelled, err := client.CancelSubagent(ctx, omprpc.CancelSubagentCommand{SubagentID: "no-such-subagent"}); err != nil || cancelled {
		t.Fatalf("cancel_subagent: %v %v", cancelled, err)
	}
	bash, err := client.Bash(ctx, omprpc.BashCommand{Command: "echo hi"})
	if err != nil || strings.TrimSpace(bash.Output) != "hi" {
		t.Fatalf("bash: %#v %v", bash, err)
	}

	turn, err := client.PromptAndWait(ctx, omprpc.PromptCommand{Message: "say hi"}, 0)
	if err != nil {
		t.Fatalf("say hi: %v", err)
	}
	if deref(turn.AssistantText) != "pong" || turn.Result == nil || turn.Result.Status != omprpc.PromptStatusCompleted {
		t.Fatalf("say hi: text=%q result=%#v", deref(turn.AssistantText), turn.Result)
	}

	turn, err = client.PromptAndWait(ctx, omprpc.PromptCommand{Message: "please use echo_host"}, 0)
	if err != nil {
		t.Fatalf("echo_host: %v", err)
	}
	if deref(turn.AssistantText) != "tool said: host:hello" || calls.Load() != 1 {
		t.Fatalf("echo_host: text=%q calls=%d", deref(turn.AssistantText), calls.Load())
	}
	if args, _ := callArgs.Load().(string); args != `{"message":"hello"}` {
		t.Fatalf("echo_host arguments %s", args)
	}
	seen := map[string]string{}
	for _, event := range turn.Events {
		switch value := event.Value.(type) {
		case omprpc.ToolExecutionStartEvent:
			seen["start"] = value.ToolName
		case omprpc.ToolExecutionUpdateEvent:
			seen["update"] = value.ToolName
		case omprpc.ToolExecutionEndEvent:
			seen["end"] = value.ToolName
		}
	}
	for _, kind := range []string{"start", "update", "end"} {
		if seen[kind] != "echo_host" {
			t.Fatalf("tool_execution_%s toolName %q (all: %v)", kind, seen[kind], seen)
		}
	}

	big := strings.Repeat("x", 1_200_000) + " say hi"
	turn, err = client.PromptAndWait(ctx, omprpc.PromptCommand{Message: big}, 0)
	if err != nil {
		t.Fatalf("large prompt: %v", err)
	}
	echoed := false
	for _, event := range turn.Events {
		if end, ok := event.Value.(omprpc.MessageEndEvent); ok {
			if user, ok := end.Message.Value.(omprpc.UserMessage); ok && messageText(user.Content) == big {
				echoed = true
			}
		}
	}
	if !echoed || deref(turn.AssistantText) != "pong" {
		t.Fatalf("large prompt: user message_end echoed=%v text=%q", echoed, deref(turn.AssistantText))
	}

	state, err = client.GetState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := client.GetMessages(ctx)
	if err != nil || int64(len(messages)) != state.MessageCount {
		t.Fatalf("get_messages: %d messages, messageCount %d, %v", len(messages), state.MessageCount, err)
	}

	_, err = client.Goal(ctx, omprpc.GoalCommand{Op: omprpc.GoalOpPause})
	assertUnknownCommand(t, err, "goal")
	_, err = client.SetTodos(ctx, omprpc.SetTodosCommand{})
	assertUnknownCommand(t, err, "set_todos")
	_, err = client.PredictWord(ctx, omprpc.PredictWordCommand{Text: "hello wor", Cursor: 9})
	assertUnknownCommand(t, err, "predict_word")
	finish()
}

// rpc-ui through the SDK: the client answers one approval select and one ask form.
func TestRPCUIThroughOmpSDK(t *testing.T) {
	var model *fakeModel
	model = newFakeModel(t, func(call int, w http.ResponseWriter) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(model.lastRequest()), &req); err != nil || len(req.Messages) == 0 {
			t.Errorf("model request: %v", err)
		}
		last := req.Messages[len(req.Messages)-1]
		toolCall := func(name, args string) {
			sse(w,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, name, args),
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":3}}`)
		}
		switch text := fmt.Sprint(last.Content); {
		case last.Role == "tool":
			sse(w, answer("tool said: "+strings.TrimSpace(text))...)
		case strings.Contains(text, "please run bash"):
			toolCall("bash", `{"command":"echo approved"}`)
		case strings.Contains(text, "please ask"):
			toolCall("ask", `{"question":"Pick?","options":["red","blue"],"recommended":0}`)
		default:
			sse(w, answer("pong")...)
		}
	})
	config := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(config, []byte("tools:\n  approvalMode: write\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []omprpc.ExtensionUiRequestVariant
	client, _, finish := startOmpLiteRPCWith(t, []string{"--mode", "rpc-ui", "--config", config},
		func(client *omprpc.Client, ui omprpc.ExtensionUiRequest) {
			mu.Lock()
			requests = append(requests, ui.Value)
			mu.Unlock()
			switch req := ui.Value.(type) {
			case omprpc.SelectUiRequest:
				client.Send(omprpc.ValueUiResponse{ID: req.ID, Value: "Approve"})
			case omprpc.FormUiRequest:
				client.Send(omprpc.DataUiResponse{ID: req.ID, Data: map[string]json.RawMessage{"q1": json.RawMessage(`"blue"`)}})
			}
		})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	turn, err := client.PromptAndWait(ctx, omprpc.PromptCommand{Message: "please run bash"}, 0)
	if err != nil || !strings.Contains(deref(turn.AssistantText), "approved") {
		t.Fatalf("approval turn: text=%q err=%v", deref(turn.AssistantText), err)
	}
	turn, err = client.PromptAndWait(ctx, omprpc.PromptCommand{Message: "please ask"}, 0)
	if err != nil || !strings.Contains(deref(turn.AssistantText), "answer: blue") {
		t.Fatalf("ask turn: text=%q err=%v", deref(turn.AssistantText), err)
	}
	mu.Lock()
	got := append([]omprpc.ExtensionUiRequestVariant(nil), requests...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("ui requests %#v", got)
	}
	if sel, ok := got[0].(omprpc.SelectUiRequest); !ok || !strings.HasPrefix(sel.Title, "Allow tool: bash") ||
		strings.Join(sel.Options, "|") != "Approve|Approve bash for this session|Deny" {
		t.Fatalf("approval request %#v", got[0])
	}
	if form, ok := got[1].(omprpc.FormUiRequest); !ok || !strings.Contains(form.HTML, `<input type="radio" name="q1" value="red" checked>`) {
		t.Fatalf("form request %#v", got[1])
	}
	finish()
}

func assertUnknownCommand(t *testing.T, err error, name string) {
	t.Helper()
	var failure *omprpc.CommandError
	if !errors.As(err, &failure) || failure.Message != "Unknown command: "+name {
		t.Fatalf("%s: err = %v, want Unknown command", name, err)
	}
}

func deref[T any](value *T) T {
	var zero T
	if value == nil {
		return zero
	}
	return *value
}
