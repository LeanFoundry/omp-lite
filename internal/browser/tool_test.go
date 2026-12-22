package browser

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

func TestRegisterBrowserTool(t *testing.T) {
	registry := tools.NewRegistry()
	if err := registry.Register(NewBrowserTool()); err != nil {
		t.Fatal(err)
	}
	tool := NewBrowserTool().Tool()
	if tool.Name != "browser" || tool.Approval != "write" {
		t.Fatalf("tool = %+v", tool)
	}
	found := false
	for _, candidate := range registry.Tools() {
		if candidate.Name == "browser" {
			found = true
			if candidate.Approval != "write" {
				t.Fatalf("approval = %q", candidate.Approval)
			}
		}
	}
	if !found {
		t.Fatal("browser tool was not registered")
	}

	var schema map[string]any
	if err := json.Unmarshal([]byte(tool.Schema), &schema); err != nil {
		t.Fatalf("schema is not a JSON object: %v", err)
	}
	valid := []byte(`{"op":"read","selector":"h1","maxBytes":1024}`)
	if err := tools.Validate([]byte(tool.Schema), valid); err != nil {
		t.Fatalf("valid args rejected: %v", err)
	}
	invalid := []byte(`{"op":"download"}`)
	if err := tools.Validate([]byte(tool.Schema), invalid); err == nil {
		t.Fatal("unknown op accepted")
	}
	missing := []byte(`{"selector":"h1"}`)
	if err := tools.Validate([]byte(tool.Schema), missing); err == nil {
		t.Fatal("missing op accepted")
	}
}

func TestExecuteReacquiresPageAfterTargetDetached(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	var detached bool
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		if !detached {
			detached = true
			_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": "No target with given id found"}})
			return true
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"result": map[string]any{"type": "string", "value": "ok"}}})
		return true
	})
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })
	args := json.RawMessage(`{"op":"evaluate","expression":"1"}`)
	first, err := tool.Execute(context.Background(), args, &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	if !first.IsError || !strings.Contains(first.Content, "detached") {
		t.Fatalf("first = %+v, want a detached failure", first)
	}
	second, err := tool.Execute(context.Background(), args, &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	if second.IsError || !strings.Contains(second.Content, "ok") {
		t.Fatalf("second = %+v, want success on a re-acquired page", second)
	}
	attaches, detaches := 0, 0
	for _, cmd := range f.commands() {
		switch cmd.Method {
		case "Target.attachToTarget":
			attaches++
		case "Target.detachFromTarget":
			detaches++
		}
	}
	if attaches != 2 {
		t.Fatalf("Target.attachToTarget sent %d times, want 2 (a fresh session after the detach)", attaches)
	}
	if detaches != 1 {
		t.Fatalf("Target.detachFromTarget sent %d times, want 1 (the dropped session released)", detaches)
	}
}

func TestExecuteSwitchesToExplicitTargetID(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t,
		TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"},
		TargetInfo{ID: "tab-2", Type: "page", URL: "about:blank"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"result": map[string]any{"type": "string", "value": "ok"}}})
		return true
	})
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })
	for _, id := range []string{"tab-1", "tab-2"} {
		args := json.RawMessage(`{"op":"evaluate","expression":"1","targetId":"` + id + `"}`)
		result, err := tool.Execute(context.Background(), args, &tools.Context{})
		if err != nil || result.IsError || !strings.Contains(result.Content, id) {
			t.Fatalf("targetId %s: result = %+v, err = %v; want a result naming that tab", id, result, err)
		}
	}
	var attached []string
	for _, cmd := range f.commands() {
		if cmd.Method == "Target.attachToTarget" {
			attached = append(attached, paramsMap(t, cmd)["targetId"].(string))
		}
	}
	if strings.Join(attached, ",") != "tab-1,tab-2" {
		t.Fatalf("attached = %v, want tab-1 then tab-2", attached)
	}
}

func TestConsoleReportsEventDomainEnableFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		switch cmd.Method {
		case "Log.enable":
			_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": "log enable refused"}})
		case "Runtime.evaluate":
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"result": map[string]any{"type": "string", "value": "ok"}}})
		default:
			return false
		}
		return true
	})
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"op":"evaluate","expression":"1"}`), &tools.Context{}); err != nil {
		t.Fatal(err)
	}
	result, err := tool.Execute(context.Background(), json.RawMessage(`{"op":"console"}`), &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError || !strings.Contains(result.Content, "log enable refused") {
		t.Fatalf("result = %+v, want the enable failure reported", result)
	}
}

func TestExecuteReadAndEvaluateHonourMaxBytes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	text := strings.Repeat("x", 100<<10)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Runtime.evaluate" {
			return false
		}
		var params struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(cmd.Params, &params)
		result := map[string]any{"type": "string", "value": text}
		if strings.Contains(params.Expression, "location.href") {
			result = map[string]any{"type": "object", "value": map[string]any{
				"url": "https://example.com/", "title": "T", "text": text, "elements": []any{}, "totalElements": 0,
			}}
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"result": result}})
		return true
	})
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })

	read, err := tool.Execute(context.Background(), json.RawMessage(`{"op":"read"}`), &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	var readOut struct {
		URL       string `json:"url"`
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
		Preview   string `json:"preview"`
	}
	if err := json.Unmarshal([]byte(read.Content), &readOut); err != nil {
		t.Fatal(err)
	}
	if read.IsError || readOut.Preview != "" || readOut.URL != "https://example.com/" || readOut.Text != text {
		t.Fatalf("read = error %v, url %q, text %d bytes, preview %d bytes; want the structured result", read.IsError, readOut.URL, len(readOut.Text), len(readOut.Preview))
	}

	eval, err := tool.Execute(context.Background(), json.RawMessage(`{"op":"evaluate","expression":"1","maxBytes":200000}`), &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	var evalOut struct {
		Value   string `json:"value"`
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal([]byte(eval.Content), &evalOut); err != nil {
		t.Fatal(err)
	}
	if eval.IsError || evalOut.Preview != "" || evalOut.Value != text {
		t.Fatalf("evaluate = error %v, value %d bytes, preview %d bytes; want the structured result", eval.IsError, len(evalOut.Value), len(evalOut.Preview))
	}
}

func TestTypeSubmitWithKeysPressesOnlyTheChord(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	f.setHandler(inputTestHandler(t, map[string]any{"found": true, "visible": true}))
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })
	args := json.RawMessage(`{"op":"type","selector":"#chat","text":"hi","submit":true,"keys":"Control+Enter"}`)
	result, err := tool.Execute(context.Background(), args, &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("result = %+v", result)
	}
	var downs []map[string]any
	for _, cmd := range f.commands() {
		if cmd.Method == "Input.dispatchKeyEvent" {
			if params := paramsMap(t, cmd); params["type"] != "keyUp" {
				downs = append(downs, params)
			}
		}
	}
	if len(downs) != 1 || downs[0]["key"] != "Enter" || downs[0]["modifiers"] != float64(2) {
		t.Fatalf("key downs = %+v, want one Control+Enter", downs)
	}
}

func TestNavigateCreatesTheNewTabBlank(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t)
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })
	args := json.RawMessage(`{"op":"navigate","url":"https://example.com/","waitUntil":"none"}`)
	if result, err := tool.Execute(context.Background(), args, &tools.Context{}); err != nil || result.IsError {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	cmd, ok := f.command("Target.createTarget")
	if !ok || paramsMap(t, cmd)["url"] != "about:blank" {
		t.Fatalf("createTarget = %+v (sent %v), want a blank tab", cmd, ok)
	}
}

func TestQueuedExecuteGivesUpAtItsOwnDeadline(t *testing.T) {
	tool := NewBrowserTool()
	tool.mu.Lock()
	done := make(chan agent.ToolResult, 1)
	go func() {
		result, _ := tool.Execute(context.Background(), json.RawMessage(`{"op":"console","timeoutMs":50}`), &tools.Context{})
		done <- result
	}()
	select {
	case result := <-done:
		if !result.IsError || !strings.Contains(result.Content, "deadline") {
			t.Fatalf("result = %+v, want a deadline failure", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued Execute stayed blocked behind the running operation")
	}
	tool.mu.Unlock()
	if err := tool.Close(context.Background()); err != nil {
		t.Fatalf("Close after the abandoned wait: %v", err)
	}
}

func TestFailedAttachClosesOnlyTheNewTab(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t, TargetInfo{ID: "old", Type: "page", URL: "https://old.example/"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Target.attachToTarget" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32000, "message": "attach refused"}})
		return true
	})
	tool := NewBrowserTool()
	tool.tabs = NewTabs()
	tool.tabs.Record("old")
	t.Cleanup(func() { tool.Close(context.Background()) })
	args := json.RawMessage(`{"op":"navigate","url":"https://example.com/"}`)
	result, err := tool.Execute(context.Background(), args, &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatalf("result = %+v, want an attach failure", result)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := ""
	for _, target := range f.targets {
		ids += target.ID + " "
	}
	if ids != "old " {
		t.Fatalf("targets left = %q, want the earlier owned tab kept and the new one closed", ids)
	}
}

func TestScreenshotFallbackFilesRemovedOnClose(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMP", tmp)
	f := newFakeCDP(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		if cmd.Method != "Page.captureScreenshot" {
			return false
		}
		_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"data": "aGVsbG8="}})
		return true
	})
	tool := NewBrowserTool()
	result, err := tool.Execute(context.Background(), json.RawMessage(`{"op":"screenshot"}`), &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(result.Content), &out); err != nil || out.Path == "" {
		t.Fatalf("result = %+v (%v)", result, err)
	}
	if _, err := os.Stat(out.Path); err != nil {
		t.Fatalf("screenshot not written: %v", err)
	}
	if err := tool.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out.Path); !os.IsNotExist(err) {
		t.Fatalf("screenshot still on disk after Close: %v", err)
	}
}

// evaluateOK answers every Runtime.evaluate with "ok".
func evaluateOK(ws *fakeWS, cmd fakeCommand) bool {
	if cmd.Method != "Runtime.evaluate" {
		return false
	}
	_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{"result": map[string]any{"type": "string", "value": "ok"}}})
	return true
}

// fakeTool is a browser tool connected to a fake Chrome with these tabs.
func fakeTool(t *testing.T, targets ...TargetInfo) (*BrowserTool, *fakeCDP) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	f := newFakeCDP(t, targets...)
	t.Setenv("OMP_CDP_ENDPOINT", f.server.URL)
	f.setHandler(evaluateOK)
	tool := NewBrowserTool()
	t.Cleanup(func() { tool.Close(context.Background()) })
	return tool, f
}

func execute(t *testing.T, tool *BrowserTool, args string) agent.ToolResult {
	t.Helper()
	result, err := tool.Execute(context.Background(), json.RawMessage(args), &tools.Context{})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestExecuteDropsTheTabTheUserClosed(t *testing.T) {
	blank := func(id string) TargetInfo { return TargetInfo{ID: id, Type: "page", URL: "about:blank"} }
	const evaluate = `{"op":"evaluate","expression":"1"}`

	t.Run("after the detach event", func(t *testing.T) {
		tool, f := fakeTool(t, blank("tab-1"), blank("tab-2"))
		execute(t, tool, evaluate)
		f.mu.Lock()
		f.targets = f.targets[1:]
		f.mu.Unlock()
		f.SendEvent("Target.detachedFromTarget", "", map[string]any{"sessionId": "session-1"})
		deadline := time.Now().Add(2 * time.Second)
		for tool.client.TargetIDForSession("session-1") != "" && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if result := execute(t, tool, evaluate); result.IsError || !strings.Contains(result.Content, "tab-2") {
			t.Fatalf("result = %+v, want the remaining tab", result)
		}
		if cmds := f.commands(); cmds[len(cmds)-1].SessionID != "session-2" {
			t.Fatalf("last command ran in %q, want the new session", cmds[len(cmds)-1].SessionID)
		}
	})

	t.Run("from Chrome's error", func(t *testing.T) {
		tool, f := fakeTool(t, blank("tab-1"))
		f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
			if cmd.Method == "Runtime.evaluate" && cmd.SessionID == "session-1" {
				_ = ws.Write(map[string]any{"id": cmd.ID, "error": map[string]any{"code": -32001, "message": "Session with given id not found."}})
				return true
			}
			return evaluateOK(ws, cmd)
		})
		if first := execute(t, tool, evaluate); !first.IsError || !strings.Contains(first.Content, "detached") {
			t.Fatalf("first = %+v, want a detached failure", first)
		}
		if second := execute(t, tool, evaluate); second.IsError {
			t.Fatalf("second = %+v, want a fresh session", second)
		}
	})
}

// An explicit targetId is the caller's choice: when it is gone no other tab
// stands in for it, and the current tab stays attached.
func TestExecuteRejectsAnUnknownTargetID(t *testing.T) {
	tool, f := fakeTool(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	execute(t, tool, `{"op":"evaluate","expression":"1"}`)
	sent := len(f.commands())
	for _, args := range []string{
		`{"op":"evaluate","expression":"1","targetId":"gone"}`,
		`{"op":"navigate","url":"https://example.com/","targetId":"gone"}`,
	} {
		result := execute(t, tool, args)
		if !result.IsError || !strings.Contains(result.Content, `"gone"`) {
			t.Fatalf("result = %+v, want an error naming the missing id", result)
		}
	}
	for _, cmd := range f.commands()[sent:] {
		if cmd.Method != "Target.getTargets" {
			t.Fatalf("%s was sent for a missing targetId", cmd.Method)
		}
	}
}

// A lost CDP connection says nothing about the tabs: close reconnects, and
// reports what it could not close.
func TestExecuteCloseAfterTheConnectionDropped(t *testing.T) {
	const navigate = `{"op":"navigate","url":"https://example.com/","waitUntil":"none"}`
	drop := func(tool *BrowserTool, f *fakeCDP) {
		t.Helper()
		f.lastConn().conn.Close()
		select {
		case <-tool.client.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("the client did not notice the lost connection")
		}
	}

	t.Run("Chrome still there", func(t *testing.T) {
		tool, f := fakeTool(t)
		execute(t, tool, navigate)
		drop(tool, f)
		if result := execute(t, tool, `{"op":"close"}`); !strings.Contains(result.Content, `"closed":["created-1"]`) {
			t.Fatalf("close = %+v", result)
		}
		if ids := f.targetIDs(); len(ids) != 0 {
			t.Fatalf("tabs still open: %v", ids)
		}
	})

	t.Run("Chrome unreachable", func(t *testing.T) {
		tool, f := fakeTool(t)
		execute(t, tool, navigate)
		f.server.Listener.Close()
		drop(tool, f)
		result := execute(t, tool, `{"op":"close"}`)
		if strings.Contains(result.Content, "created-1") || !strings.Contains(result.Content, `"error"`) {
			t.Fatalf("close = %+v, want an error and nothing reported closed", result)
		}
		if !tool.tabs.Owns("created-1") {
			t.Fatal("the tab was forgotten")
		}
	})
}
