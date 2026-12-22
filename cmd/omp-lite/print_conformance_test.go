package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
)

// snapshot is a minimal assistant message. omp's json print mode drops the
// `message` and `partial` snapshots of message_update, but the SDK's types
// (the rpc wire) require them, so the test puts one back before decoding.
const snapshot = `{"role":"assistant","content":[],"api":"a","provider":"p","model":"m","stopReason":"stop","timestamp":0,` +
	`"usage":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"totalTokens":0,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}}}`

func restoreSnapshots(t *testing.T, line string) string {
	t.Helper()
	var frame map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &frame); err != nil || string(frame["type"]) != `"message_update"` {
		return line
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(frame["assistantMessageEvent"], &inner); err != nil {
		t.Fatalf("assistantMessageEvent of %s: %v", line, err)
	}
	if _, ok := frame["message"]; ok {
		t.Fatalf("print mode kept the message snapshot: %s", line)
	}
	if _, ok := inner["partial"]; ok {
		t.Fatalf("print mode kept the partial snapshot: %s", line)
	}
	if kind := string(inner["type"]); kind != `"done"` && kind != `"error"` {
		inner["partial"] = json.RawMessage(snapshot)
	}
	frame["message"] = json.RawMessage(snapshot)
	frame["assistantMessageEvent"], _ = json.Marshal(inner)
	out, _ := json.Marshal(frame)
	return string(out)
}

// decodeWithSDK decodes every json-mode line after the header through omp's
// generated Go types and fails on a decode error or an UnknownNotification.
// It returns the decoded frames' type names.
func decodeWithSDK(t *testing.T, out string) []string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	var header struct {
		Type    string `json:"type"`
		Version int    `json:"version"`
		ID      string `json:"id"`
		Cwd     string `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil || header.Type != "session" || header.Version == 0 || header.ID == "" || header.Cwd == "" {
		t.Fatalf("session header = %q (%v)", lines[0], err)
	}
	var names []string
	for _, line := range lines[1:] {
		var frame omprpc.RpcServerFrame
		if err := json.Unmarshal([]byte(restoreSnapshots(t, line)), &frame); err != nil {
			t.Fatalf("SDK cannot decode %s: %v", line, err)
		}
		if unknown, ok := frame.Value.(omprpc.UnknownNotification); ok {
			t.Fatalf("SDK reports UnknownNotification (%q, %v) for %s", unknown.Type, unknown.Err, line)
		}
		names = append(names, fmt.Sprintf("%T", frame.Value))
	}
	return names
}

func TestPrintJSONDecodesThroughOmpSDK(t *testing.T) {
	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, []byte("hello note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	newFakeModel(t, func(call int, w http.ResponseWriter) {
		switch call {
		case 1: // a retryable failure, then a thinking + tool round, then the answer
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"message":"overloaded"}}`)
		case 2:
			args, _ := json.Marshal(map[string]string{"path": file})
			sse(w,
				`{"choices":[{"delta":{"reasoning_content":"let me look"}}]}`,
				`{"choices":[{"delta":{"content":"reading"}}]}`,
				fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":%q}}]}}]}`, args),
				`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":3}}`)
		default:
			sse(w, answer("done")...)
		}
	})
	code, out, errOut := runPrintCmd("", "--mode", "json", "-p", "read it", "-model", "acme/plain")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	names := strings.Join(decodeWithSDK(t, out), " ")
	for _, want := range []string{
		"AutoRetryStartEvent", "AutoRetryEndEvent", "MessageUpdateEvent", "ToolExecutionStartEvent",
		"ToolExecutionEndEvent", "TurnEndEvent", "AgentEndEvent",
	} {
		if !strings.Contains(names, "omprpc."+want) {
			t.Errorf("no %s decoded in %s", want, names)
		}
	}
}

func TestPrintJSONErrorAndCompactDecodeThroughOmpSDK(t *testing.T) {
	newFakeModel(t, func(_ int, w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad key"}}`)
	})
	if code, out, errOut := runPrintCmd("", "--mode", "json", "-p", "hi", "-model", "acme/plain"); code != 1 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	} else {
		decodeWithSDK(t, out)
	}
	code, out, errOut := runPrintCmd("", "--mode", "json", "-p", "/compact", "-model", "acme/plain")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	if names := strings.Join(decodeWithSDK(t, out), " "); !strings.Contains(names, "ManualCompactionStartEvent") || !strings.Contains(names, "ManualCompactionEndEvent") {
		t.Fatalf("compaction frames not decoded: %s", names)
	}
}
