package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"omp-lite/internal/session"
)

// A subagent is offered no tool that --tools denied to its parent.
func TestSubagentKeepsTheParentsToolsList(t *testing.T) {
	f := newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call != 1 {
			pong(call, w)
			return
		}
		sse(w,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"task","arguments":"{\"tasks\":[{\"task\":\"do it\",\"model\":\"acme/plain\"}]}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	})
	code, _, errOut := runPrintCmd("", "-p", "go", "-model", "acme/plain", "--tools", "task,read")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) < 2 {
		t.Fatalf("%d model requests, want the parent's and the child's", len(f.requests))
	}
	var child struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(f.requests[1]), &child); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range child.Tools {
		names = append(names, tool.Function.Name)
	}
	if len(names) != 1 || names[0] != "read" {
		t.Fatalf("the child was offered %v, want only read", names)
	}
}

// open_session with a sessionDir moves the subagents' transcripts there too,
// and one that fails leaves both on the old root.
func TestOpenSessionMovesTheSubagentsSessionRoot(t *testing.T) {
	f := newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call != 1 {
			pong(call, w)
			return
		}
		sse(w,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"task","arguments":"{\"tasks\":[{\"task\":\"do it\",\"model\":\"acme/plain\"}]}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	})
	first, second := t.TempDir(), t.TempDir()
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := startRPC(t, "--session-dir", first)
	r.data(map[string]any{"type": "open_session", "sessionDir": second})
	if f := r.call(map[string]any{"type": "open_session", "sessionDir": notADir}); f["success"] != false {
		t.Fatalf("open_session under a file = %v", f)
	}
	r.data(map[string]any{"type": "new_session"}) // still works: the root is the second one
	r.call(map[string]any{"type": "prompt", "message": "go"})
	r.until("agent_end")
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
	if len(f.requests) != 3 {
		t.Fatalf("%d model requests, want parent, child, parent", len(f.requests))
	}
	old, err := session.List(first)
	if err != nil || len(old) != 1 { // the launch's session
		t.Fatalf("sessions under the launch root = %v, %v", old, err)
	}
	moved, err := session.List(second)
	if err != nil || len(moved) != 3 {
		t.Fatalf("sessions under the new root = %v, %v; want the two sessions and the child", moved, err)
	}
}
