package browser

import (
	"strings"
	"testing"
	"time"
)

func openDialog(ws *fakeWS, kind, message string) {
	_ = ws.Write(map[string]any{
		"method":    "Page.javascriptDialogOpening",
		"sessionId": "session-1",
		"params":    map[string]any{"type": kind, "message": message},
	})
}

// A confirm or prompt stops the page's script until it is answered: the op that
// opened it ends at once, later ops say why they cannot run, and op dialog
// answers it.
func TestExecuteReportsAndAnswersDialogs(t *testing.T) {
	tool, f := fakeTool(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	point := inputTestHandler(t, map[string]any{"found": true, "visible": true, "x": 1, "y": 1})
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		switch {
		case cmd.Method == "Input.dispatchMouseEvent" && paramsMap(t, cmd)["type"] == "mouseReleased":
			openDialog(ws, "confirm", "Delete it?")
			return true // Chrome answers only once the dialog is closed.
		case cmd.Method == "Runtime.evaluate" && strings.Contains(string(cmd.Params), "askName"):
			openDialog(ws, "prompt", "Name?")
			return true
		case point(ws, cmd):
			return true
		}
		return evaluateOK(ws, cmd)
	})
	sent := func(method string) (count int) {
		for _, cmd := range f.commands() {
			if cmd.Method == method {
				count++
			}
		}
		return count
	}
	start := time.Now()

	clicked := execute(t, tool, `{"op":"click","selector":"#delete","timeoutMs":5000}`)
	if clicked.IsError || !strings.Contains(clicked.Content, "confirm dialog") || !strings.Contains(clicked.Content, "Delete it?") {
		t.Fatalf("click = %+v, want success naming the confirm", clicked)
	}
	evaluations := sent("Runtime.evaluate")
	blocked := execute(t, tool, `{"op":"evaluate","expression":"1","timeoutMs":5000}`)
	if !blocked.IsError || !strings.Contains(blocked.Content, "Delete it?") || !strings.Contains(blocked.Content, "op dialog") {
		t.Fatalf("evaluate with a dialog open = %+v, want an error saying how to answer", blocked)
	}
	if sent("Runtime.evaluate") != evaluations {
		t.Fatal("evaluate was sent to a page stopped in a dialog")
	}
	if result := execute(t, tool, `{"op":"dialog"}`); !result.IsError || !strings.Contains(result.Content, "accept") {
		t.Fatalf("dialog without accept = %+v", result)
	}
	if result := execute(t, tool, `{"op":"dialog","accept":false}`); result.IsError {
		t.Fatalf("dismiss = %+v", result)
	}
	answer, _ := f.command("Page.handleJavaScriptDialog")
	if params := paramsMap(t, answer); params["accept"] != false || answer.SessionID != "session-1" {
		t.Fatalf("answer = %s %v", answer.SessionID, params)
	}
	if result := execute(t, tool, `{"op":"evaluate","expression":"1"}`); result.IsError {
		t.Fatalf("evaluate after the answer = %+v", result)
	}

	asked := execute(t, tool, `{"op":"evaluate","expression":"askName()","timeoutMs":5000}`)
	if !asked.IsError || !strings.Contains(asked.Content, "prompt dialog") || !strings.Contains(asked.Content, "Name?") {
		t.Fatalf("evaluate that opened a prompt = %+v", asked)
	}
	if result := execute(t, tool, `{"op":"dialog","accept":true,"text":"Ada"}`); result.IsError {
		t.Fatalf("accept = %+v", result)
	}
	commands := f.commands()
	if params := paramsMap(t, commands[len(commands)-1]); params["accept"] != true || params["promptText"] != "Ada" {
		t.Fatalf("answer = %v", params)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("a dialog held an op until its timeout (%s)", took)
	}
}

// As in omp, alert and beforeunload are accepted without asking.
func TestExecuteAcceptsAlerts(t *testing.T) {
	tool, f := fakeTool(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	answered := make(chan fakeCommand, 1)
	var evaluate fakeCommand
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		switch cmd.Method {
		case "Runtime.evaluate":
			evaluate = cmd
			openDialog(ws, "alert", "Saved")
			return true
		case "Page.handleJavaScriptDialog":
			answered <- cmd
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
			return evaluateOK(ws, evaluate)
		}
		return false
	})
	result := execute(t, tool, `{"op":"evaluate","expression":"alert('Saved')","timeoutMs":5000}`)
	if result.IsError || !strings.Contains(result.Content, `"value":"ok"`) {
		t.Fatalf("result = %+v", result)
	}
	if params := paramsMap(t, <-answered); params["accept"] != true {
		t.Fatalf("answer = %v", params)
	}
}

// A page may open its next dialog before the reply to the first answer arrives.
func TestAnsweringADialogKeepsTheNextOne(t *testing.T) {
	tool, f := fakeTool(t, TargetInfo{ID: "tab-1", Type: "page", URL: "about:blank"})
	f.setHandler(func(ws *fakeWS, cmd fakeCommand) bool {
		switch cmd.Method {
		case "Runtime.evaluate":
			openDialog(ws, "confirm", "First?")
			return true
		case "Page.handleJavaScriptDialog":
			openDialog(ws, "confirm", "Second?")
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if d := tool.client.pendingDialog("session-1"); d != nil && d.Message == "Second?" {
					break
				}
			}
			_ = ws.Write(map[string]any{"id": cmd.ID, "result": map[string]any{}})
			return true
		}
		return false
	})
	execute(t, tool, `{"op":"evaluate","expression":"ask()","timeoutMs":5000}`)
	if result := execute(t, tool, `{"op":"dialog","accept":true}`); result.IsError {
		t.Fatalf("accept = %+v", result)
	}
	if result := execute(t, tool, `{"op":"evaluate","expression":"1","timeoutMs":2000}`); !result.IsError || !strings.Contains(result.Content, "Second?") {
		t.Fatalf("evaluate = %+v, want an error naming the second dialog", result)
	}
}
