package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// omp rejects --no-ui outside the rpc modes (main.ts:327-328).
func TestNoUIRequiresAnRPCMode(t *testing.T) {
	newFakeModel(t, pong)
	for _, args := range [][]string{
		{"--no-ui"},
		{"--mode", "text", "--no-ui", "-p", "hi"},
		{"--no-ui", "-p", "hi"},
	} {
		code, out, errOut := runPrintCmd("", args...)
		if code != 1 || out != "" || errOut != "Error: --no-ui requires --mode rpc or --mode rpc-ui\n" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
}

// --probe and --check change nothing without their companion flag.
func TestProbeAndCheckNeedTheirCompanionFlag(t *testing.T) {
	for flag, want := range map[string]string{
		"--probe": "Error: --probe requires --extensions\n",
		"--check": "Error: --check requires --doctor\n",
	} {
		if code, out, errOut := runPrintCmd("", flag); code != 1 || out != "" || errOut != want {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", flag, code, out, errOut)
		}
	}
}

// --no-ui is checked after --version, as omp does (main.ts:1772, 1795).
func TestVersionWinsOverNoUI(t *testing.T) {
	if code, out, errOut := runPrintCmd("", "--no-ui", "--version"); code != 0 || !strings.HasPrefix(out, "omp-lite ") || errOut != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

// toolCallThenPong has the model call one tool, then answer.
func toolCallThenPong(name string, args map[string]string) func(int, http.ResponseWriter) {
	return func(call int, w http.ResponseWriter) {
		if call > 1 {
			pong(call, w)
			return
		}
		raw, _ := json.Marshal(args)
		sse(w,
			fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, name, raw),
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	}
}

// uiConfig makes shell calls ask for approval.
func uiConfig(t *testing.T) string { return approvalConfig(t, "write") }

func approvalConfig(t *testing.T, mode string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("tools:\n  approvalMode: "+mode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settle reads frames until the prompt settles; ui collects the UI requests it
// answers with reply (nil leaves a request unanswered).
func (r *rpcRun) settle(reply func(req map[string]any) string) (ui []map[string]any) {
	r.t.Helper()
	for {
		f := r.frame()
		switch {
		case f["type"] == "session_settled":
			return ui
		case f["type"] == "extension_ui_request":
			ui = append(ui, f)
			if reply != nil {
				fmt.Fprintf(r.in, `{"type":"extension_ui_response","id":%q,%s}`+"\n", f["id"], reply(f))
			}
		}
	}
}

// The four rows of the mode table, end to end through the real registry.
func TestRPCModesRouteDialogs(t *testing.T) {
	const secret = "sk-test-uimode-0123456789"
	modes := []struct {
		name, mode     string
		flags          []string
		approvals, ask bool
	}{
		{"rpc", "rpc", nil, true, false},
		{"rpc --no-ui", "rpc", []string{"--no-ui"}, false, false},
		{"rpc-ui", "rpc-ui", nil, true, true},
		{"rpc-ui --no-ui", "rpc-ui", []string{"--no-ui"}, false, true},
	}
	for _, m := range modes {
		t.Run(m.name+"/approval", func(t *testing.T) {
			t.Setenv("OMPTEST_API_KEY", secret)
			f := newFakeModel(t, toolCallThenPong("bash", map[string]string{"command": "echo approved-" + secret}))
			r := startRPCMode(t, m.mode, append([]string{"--config", uiConfig(t)}, m.flags...)...)
			fmt.Fprintf(r.in, `{"id":"p","type":"prompt","message":"go"}`+"\n")
			ui := r.settle(func(map[string]any) string { return `"value":"Approve"` })
			follow := f.lastRequest()
			if m.approvals {
				raw, _ := json.Marshal(ui)
				if len(ui) != 1 || ui[0]["method"] != "select" || strings.Contains(string(raw), "0123456789") ||
					!strings.Contains(ui[0]["title"].(string), "Allow tool: bash") {
					t.Fatalf("approval requests %s", raw)
				}
				if !strings.Contains(follow, "approved-") {
					t.Fatalf("the approved command did not run: %s", follow)
				}
			} else {
				if len(ui) != 0 || !strings.Contains(follow, "requires approval but no interactive UI available") {
					t.Fatalf("ui %v, follow-up %s", ui, follow)
				}
			}
			r.finish()
		})
		t.Run(m.name+"/ask", func(t *testing.T) {
			f := newFakeModel(t, toolCallThenPong("ask", map[string]string{"question": "Pick?"}))
			r := startRPCMode(t, m.mode, m.flags...)
			fmt.Fprintf(r.in, `{"id":"p","type":"prompt","message":"go"}`+"\n")
			ui := r.settle(func(map[string]any) string { return `"data":{"q1":"blue"}` })
			follow := f.lastRequest()
			if m.ask {
				if len(ui) != 1 || ui[0]["method"] != "form" || !strings.Contains(follow, "answer: blue") {
					t.Fatalf("ui %v, follow-up %s", ui, follow)
				}
			} else if len(ui) != 0 || !strings.Contains(follow, "non-interactive session") {
				t.Fatalf("ui %v, follow-up %s", ui, follow)
			}
			r.finish()
		})
	}
}

// A secret with newlines is JSON-escaped inside the tool arguments: the select
// title must carry its placeholder, not any line of it.
func TestRPCApprovalTitleHidesMultilineSecrets(t *testing.T) {
	const secret = "-----BEGIN KEY-----\nzzSECRETzzLINE2zzQQ\n-----END KEY-----"
	t.Setenv("OMPTEST_API_KEY", secret)
	var f *fakeModel
	f = newFakeModel(t, func(call int, w http.ResponseWriter) {
		if call > 1 {
			pong(call, w)
			return
		}
		placeholder := regexp.MustCompile(`\$\$[A-Za-z0-9_:]+\$\$`).FindString(f.lastRequest())
		toolCallThenPong("write", map[string]string{"path": "k.pem", "content": placeholder})(call, w)
	})
	r := startRPCMode(t, "rpc", "--config", approvalConfig(t, "always-ask"))
	fmt.Fprintf(r.in, `{"id":"p","type":"prompt","message":%q}`+"\n", "use "+secret)
	ui := r.settle(func(map[string]any) string { return `"value":"Deny"` })
	raw, _ := json.Marshal(ui)
	if len(ui) != 1 || !strings.Contains(ui[0]["title"].(string), "Allow tool: write") {
		t.Fatalf("approval requests %s", raw)
	}
	for _, leak := range []string{"zzSECRET", "LINE2", "BEGIN KEY", "END KEY"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("the secret reaches the select frame (%q): %s", leak, raw)
		}
	}
	r.finish()
}
