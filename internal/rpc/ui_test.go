package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/ompwire"
	"omp-lite/internal/secrets"
	"omp-lite/internal/tools"
)

// uiScenario runs a prompt whose run calls body once; body's result goes to done.
func uiScenario(t *testing.T, d *Dialogs, body func(ctx context.Context) any) (*harness, chan any) {
	t.Helper()
	b := newFake()
	done := make(chan any, 1)
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		emit(ompwire.Event{"type": "agent_start"})
		done <- body(ctx)
		emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
	}
	h := startOpts(t, b, Options{Dialogs: d})
	h.startup()
	h.send(`{"id":"p","type":"prompt","message":"go"}`)
	return h, done
}

// nextUI reads frames up to the next extension_ui_request.
func nextUI(t *testing.T, h *harness) map[string]any {
	t.Helper()
	for {
		if f := h.frame(); f["type"] == "extension_ui_request" {
			return f
		}
	}
}

func answer(h *harness, req map[string]any, payload string) {
	h.t.Helper()
	h.send(fmt.Sprintf(`{"type":"extension_ui_response","id":%q,%s}`, req["id"], payload))
}

// drain discards the rest of the output, so the server's later frames never block it.
func drain(h *harness) { go io.Copy(io.Discard, h.out) }

func result(t *testing.T, done chan any) any {
	t.Helper()
	select {
	case v := <-done:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("the dialog never resolved")
		return nil
	}
}

type approval struct {
	decision tools.ApprovalDecision
	err      error
}

func promptBody(d *Dialogs) func(context.Context) any {
	return func(c context.Context) any {
		got, err := d.Prompter().Prompt(c, tools.ApprovalRequest{Tool: "write", Tier: "write", Args: `{"path":"a"}`, ToolCallID: "call-1"})
		return approval{got, err}
	}
}

func TestApprovalSelect(t *testing.T) {
	cases := []struct {
		name, payload string
		want          tools.ApprovalDecision
	}{
		{"approve", `"value":"Approve"`, tools.Allow},
		{"session", `"value":"Approve write for this session"`, tools.AllowSession},
		{"deny", `"value":"Deny"`, tools.Deny},
		{"other text", `"value":"approve"`, tools.Deny},
		{"cancelled", `"cancelled":true`, tools.Deny},
		{"timed out", `"cancelled":true,"timedOut":true`, tools.Deny},
		{"no value", `"confirmed":true`, tools.Deny},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDialogs(false, false)
			h, done := uiScenario(t, d, promptBody(d))
			req := nextUI(t, h)
			if req["method"] != "select" || req["title"] != "Allow tool: write\nArguments:\n{\"path\":\"a\"}" {
				t.Fatalf("request %v", req)
			}
			if got := req["options"]; !reflect.DeepEqual(got, []any{"Approve", "Approve write for this session", "Deny"}) {
				t.Fatalf("options %v", got)
			}
			if req["approval"] != true || req["toolCallId"] != "call-1" {
				t.Fatalf("approval %v, toolCallId %v; want true, call-1", req["approval"], req["toolCallId"])
			}
			answer(h, req, tc.payload)
			if got := result(t, done).(approval); got.decision != tc.want || got.err != nil {
				t.Fatalf("decision %v, err %v; want %v", got.decision, got.err, tc.want)
			}
		})
	}
}

func TestApprovalFrameIsScrubbed(t *testing.T) {
	d := NewDialogs(false, false)
	h, done := uiScenario(t, d, func(ctx context.Context) any {
		got, err := d.Prompter().Prompt(ctx, tools.ApprovalRequest{Tool: "SECRET_tool", Tier: "write", Args: `{"token":"SECRET"}`})
		return approval{got, err}
	})
	req := nextUI(t, h)
	wire := fmt.Sprint(req)
	if strings.Contains(wire, "SECRET") || !strings.Contains(wire, "<redacted>_tool") {
		t.Fatalf("request not scrubbed: %v", req)
	}
	options := req["options"].([]any)
	answer(h, req, fmt.Sprintf(`"value":%q`, options[1]))
	if got := result(t, done).(approval); got.decision != tools.AllowSession {
		t.Fatalf("the scrubbed session label must answer AllowSession, got %v", got.decision)
	}
}

func TestFormAnswers(t *testing.T) {
	single := tools.AskRequest{Question: "Which?", Recommended: 1, Options: []tools.AskOption{{Label: "A"}, {Label: "B", Description: "second"}}}
	multi := tools.AskRequest{Question: "Which?", Multi: true, Recommended: -1, Options: []tools.AskOption{{Label: "A"}, {Label: "B"}}}
	free := tools.AskRequest{Question: "Name?", Recommended: -1}
	cases := []struct {
		name    string
		req     tools.AskRequest
		html    string
		payload string
		want    tools.AskAnswer
	}{
		{"single", single,
			`<form><fieldset><legend>Which?</legend><label><input type="radio" name="q1" value="A"> A</label>` +
				`<label><input type="radio" name="q1" value="B" checked> B &#8212; second</label></fieldset></form>`,
			`"data":{"q1":"A"}`, tools.AskAnswer{Selected: []string{"A"}}},
		{"other text beside options", single, "", `"data":{"q1":"C"}`, tools.AskAnswer{Text: "C"}},
		{"multi", multi,
			`<form><fieldset><legend>Which?</legend><label><input type="checkbox" name="q1" value="A"> A</label>` +
				`<label><input type="checkbox" name="q1" value="B"> B</label></fieldset></form>`,
			`"data":{"q1":["A","B"]}`, tools.AskAnswer{Selected: []string{"A", "B"}}},
		{"free text", free,
			`<form><fieldset><legend>Name?</legend><textarea name="q1"></textarea></fieldset></form>`,
			`"data":{"q1":"Ada"}`, tools.AskAnswer{Text: "Ada"}},
		{"cancelled", single, "", `"cancelled":true`, tools.AskAnswer{Canceled: true}},
		{"timed out", single, "", `"cancelled":true,"timedOut":true`, tools.AskAnswer{TimedOut: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDialogs(true, false)
			h, done := uiScenario(t, d, func(ctx context.Context) any {
				got, err := d.Asker().Ask(ctx, tc.req)
				if err != nil {
					return err
				}
				return got
			})
			req := nextUI(t, h)
			if req["method"] != "form" {
				t.Fatalf("request %v", req)
			}
			if _, has := req["timeout"]; has {
				t.Fatalf("no timeout was asked for: %v", req)
			}
			if tc.html != "" && req["html"] != strings.ReplaceAll(tc.html, "&#8212;", "—") {
				t.Fatalf("html\n got %v\nwant %v", req["html"], tc.html)
			}
			answer(h, req, tc.payload)
			if got := result(t, done); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("answer %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestFormEscapesAfterScrubbing(t *testing.T) {
	d := NewDialogs(true, false)
	req := tools.AskRequest{
		Question: `SECRET <b>"quoted"</b>`, Recommended: -1,
		Options: []tools.AskOption{{Label: `SECRET "x" onclick=1`, Description: "d <i>"}},
	}
	h, done := uiScenario(t, d, func(ctx context.Context) any {
		got, err := d.Asker().Ask(ctx, req)
		if err != nil {
			return err
		}
		return got
	})
	frame := nextUI(t, h)
	html, _ := frame["html"].(string)
	if strings.Contains(html, "SECRET") || strings.Contains(html, "<redacted>") || strings.Contains(html, `"x"`) ||
		strings.Contains(html, "<b>") || strings.Contains(html, "<i>") {
		t.Fatalf("html is not scrubbed and escaped: %s", html)
	}
	if !strings.Contains(html, "&lt;redacted&gt;") {
		t.Fatalf("the placeholder must be escaped, not dropped: %s", html)
	}
	if strings.Count(html, "<input") != 1 {
		t.Fatalf("an obfuscated value broke the markup: %s", html)
	}
	// the client answers with the label it was shown; the model gets the original
	answer(h, frame, `"data":{"q1":"<redacted> \"x\" onclick=1"}`)
	if got := result(t, done); !reflect.DeepEqual(got, tools.AskAnswer{Selected: []string{`SECRET "x" onclick=1`}}) {
		t.Fatalf("answer %#v", got)
	}
}

func TestFormAnswerMapsBackToTheOriginalLabel(t *testing.T) {
	d := NewDialogs(true, false)
	req := tools.AskRequest{Question: "Which?", Recommended: -1, Options: []tools.AskOption{{Label: "SECRET key"}, {Label: "B"}}}
	h, done := uiScenario(t, d, func(ctx context.Context) any {
		got, err := d.Asker().Ask(ctx, req)
		if err != nil {
			return err
		}
		return got
	})
	frame := nextUI(t, h)
	answer(h, frame, `"data":{"q1":"<redacted> key"}`)
	if got := result(t, done); !reflect.DeepEqual(got, tools.AskAnswer{Selected: []string{"SECRET key"}}) {
		t.Fatalf("answer %#v", got)
	}
}

func TestFormMalformedAnswerFails(t *testing.T) {
	d := NewDialogs(true, false)
	h, done := uiScenario(t, d, func(ctx context.Context) any {
		_, err := d.Asker().Ask(ctx, tools.AskRequest{Question: "Q", Recommended: -1})
		return err
	})
	answer(h, nextUI(t, h), `"value":"x"`)
	if err, _ := result(t, done).(error); err == nil || !strings.Contains(err.Error(), "data object") {
		t.Fatalf("want a data object error, got %v", err)
	}
}

func TestFormTimeoutEmitsCancelAndIgnoresLateAnswer(t *testing.T) {
	d := NewDialogs(true, false)
	h, done := uiScenario(t, d, func(ctx context.Context) any {
		ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		_, err := d.Asker().Ask(ctx, tools.AskRequest{Question: "Q", Recommended: -1, Timeout: 50 * time.Millisecond})
		return err
	})
	req := nextUI(t, h)
	if req["timeout"] != float64(50) {
		t.Fatalf("timeout is in milliseconds: %v", req)
	}
	cancel := nextUI(t, h)
	if err, _ := result(t, done).(error); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the deadline error, got %v", err)
	}
	if cancel["method"] != "cancel" || cancel["targetId"] != req["id"] || cancel["id"] == req["id"] || cancel["id"] == "" {
		t.Fatalf("cancel frame %v", cancel)
	}
	// a late answer and an unknown id are ignored and answered with no frame
	answer(h, req, `"data":{"q1":"late"}`)
	answer(h, req, `"data":{"q1":"later"}`)
	h.send(`{"type":"extension_ui_response","id":"nope","cancelled":true}`)
	if got := h.call(`{"id":"s","type":"get_state"}`); got["id"] != "s" {
		t.Fatalf("the server stopped answering: %v", got)
	}
}

// A pending dialog must resolve on every event that ends the run's interest in
// it, even when the run's own context is not what ends (the run here ignores ctx).
func TestPendingDialogResolvesOn(t *testing.T) {
	cases := []struct{ name, command string }{
		{"abort", `{"id":"x","type":"abort"}`},
		{"abort_and_prompt", `{"id":"x","type":"abort_and_prompt","message":"again"}`},
		{"new_session", `{"id":"x","type":"new_session"}`},
		{"switch_session", `{"id":"x","type":"switch_session","sessionId":"s2"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDialogs(true, false)
			calls := make(chan struct{}, 2)
			b := newFake()
			done := make(chan any, 2)
			b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
				emit(ompwire.Event{"type": "agent_start"})
				if p == "go" {
					calls <- struct{}{}
					got, err := d.Prompter().Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Tier: "write", Args: "{}"})
					done <- approval{got, err}
				}
				emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
			}
			h := startOpts(t, b, Options{Dialogs: d})
			h.startup()
			h.send(`{"id":"p","type":"prompt","message":"go"}`)
			req := nextUI(t, h)
			h.send(tc.command)
			cancel := nextUI(t, h)
			if cancel["method"] != "cancel" || cancel["targetId"] != req["id"] {
				t.Fatalf("cancel frame %v", cancel)
			}
			drain(h)
			if got := result(t, done).(approval); got.decision != tools.Deny {
				t.Fatalf("a cancelled approval denies, got %v", got)
			}
			if code := h.finish(); code != 0 {
				t.Fatalf("exit %d", code)
			}
		})
	}
}

func TestStdinEOFRejectsPendingDialogs(t *testing.T) {
	d := NewDialogs(true, false)
	h, done := uiScenario(t, d, func(ctx context.Context) any {
		_, err := d.Asker().Ask(context.Background(), tools.AskRequest{Question: "Q", Recommended: -1})
		_, err2 := d.Prompter().Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Args: "{}"})
		return []error{err, err2}
	})
	nextUI(t, h)
	drain(h)
	h.in.Close()
	errs := result(t, done).([]error)
	for _, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "RPC client disconnected") {
			t.Fatalf("want the disconnect error, got %v", err)
		}
	}
	select {
	case <-h.exit:
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not return after stdin ended")
	}
}

func TestResponsesArriveWhileTheWorkerIsBusy(t *testing.T) {
	d := NewDialogs(false, false)
	h, done := uiScenario(t, d, promptBody(d))
	req := nextUI(t, h)
	// the worker is free here; a response must still not wait behind a serial command
	h.send(`{"id":"s","type":"get_state"}`)
	answer(h, req, `"value":"Approve"`)
	if got := result(t, done).(approval); got.decision != tools.Allow {
		t.Fatalf("decision %v", got.decision)
	}
}

func TestResponseWithoutIDOrOfAnotherKindDoesNotResolve(t *testing.T) {
	d := NewDialogs(false, false)
	h, done := uiScenario(t, d, promptBody(d))
	req := nextUI(t, h)
	h.send(`{"type":"extension_ui_response","value":"Approve"}`)
	select {
	case v := <-done:
		t.Fatalf("a response with no id resolved the dialog: %v", v)
	case <-time.After(100 * time.Millisecond):
	}
	answer(h, req, `"value":"Deny"`)
	if got := result(t, done).(approval); got.decision != tools.Deny {
		t.Fatalf("decision %v", got.decision)
	}
}

func TestNotifyIsScrubbed(t *testing.T) {
	d := NewDialogs(false, false)
	h := startOpts(t, newFake(), Options{Dialogs: d})
	h.startup()
	go d.Notify("token SECRET")
	f := h.frame()
	if f["type"] != "extension_ui_request" || f["method"] != "notify" || f["message"] != "token <redacted>" || f["notifyType"] != "info" || f["id"] == "" {
		t.Fatalf("notify frame %v", f)
	}
}

// The four rows of the mode table: approvals, ask and notify per variant.
func TestDialogModes(t *testing.T) {
	cases := []struct {
		name             string
		toolUI, headless bool
		approvals        bool
		ask, notify      bool
	}{
		{"rpc", false, false, true, false, true},
		{"rpc --no-ui", false, true, false, false, false},
		{"rpc-ui", true, false, true, true, true},
		{"rpc-ui --no-ui", true, true, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDialogs(tc.toolUI, tc.headless)
			var got struct {
				approval approval
				asked    bool
			}
			h, done := uiScenario(t, d, func(ctx context.Context) any {
				dec, err := d.Prompter().Prompt(ctx, tools.ApprovalRequest{Tool: "write", Tier: "write", Args: "{}"})
				got.approval = approval{dec, err}
				return nil
			})
			if tc.approvals {
				answer(h, nextUI(t, h), `"value":"Approve"`)
			} else {
				h.until("agent_start") // no dialog is sent: the run goes straight on
			}
			result(t, done)
			if tc.approvals != (got.approval.err == nil) || (!tc.approvals && !errors.Is(got.approval.err, tools.ErrApprovalUnavailable)) {
				t.Fatalf("approval %+v", got.approval)
			}
			if (d.Asker() != nil) != tc.ask {
				t.Fatalf("asker present = %v, want %v", d.Asker() != nil, tc.ask)
			}
			go d.Notify("hello")
			go func() { time.Sleep(200 * time.Millisecond); h.send(`{"id":"end","type":"get_state"}`) }()
			sawNotify := false
			for {
				f := h.frame()
				if f["method"] == "notify" {
					sawNotify = true
				}
				if f["id"] == "end" {
					break
				}
				if f["method"] == "select" || f["method"] == "form" {
					t.Fatalf("an unexpected dialog %v", f)
				}
			}
			if sawNotify != tc.notify {
				t.Fatalf("notify sent = %v, want %v", sawNotify, tc.notify)
			}
		})
	}
}

func TestDialogsAnswerNothingBeforeServe(t *testing.T) {
	d := NewDialogs(true, false)
	if _, err := d.Prompter().Prompt(context.Background(), tools.ApprovalRequest{Tool: "write"}); err == nil {
		t.Fatal("an unbound prompter must fail")
	}
	d.Notify("x") // must not panic
}

// The arguments are JSON, so a secret with a newline is escaped there and a
// plain-text scrub misses it; truncation can also cut a secret in two. The
// title scrubs the raw arguments as JSON first, then truncates.
func TestApprovalTitleHidesEscapedAndTruncatedSecrets(t *testing.T) {
	const secret = "-----BEGIN KEY-----\nzzSECRETzzLINE2zzQQ\n-----END KEY-----"
	obf, _, err := secrets.Load(secrets.Options{Mode: secrets.ModeOn, Env: []string{"MY_API_TOKEN=" + secret},
		LiteDir: t.TempDir(), AgentDir: t.TempDir(), Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"escaped":   secret,
		"truncated": strings.Repeat("a", 1950) + secret, // approvalArgsLimit cuts inside the secret
	} {
		t.Run(name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"path": "k.pem", "content": content})
			d := NewDialogs(true, false)
			got := make(chan map[string]any, 1)
			d.bind(func(f map[string]any) { got <- f }, obf.Obfuscate, obf.ObfuscateJSON)
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			go d.Prompt(ctx, tools.ApprovalRequest{Tool: "write", Tier: "write", Args: tools.RenderApprovalArgs(raw), RawArgs: raw})
			title, _ := (<-got)["title"].(string)
			for _, leak := range []string{"zzSECRET", "LINE2", "BEGIN KEY", "END KEY"} {
				if strings.Contains(title, leak) {
					t.Fatalf("the secret reaches the select title (%q): %q", leak, title)
				}
			}
			if !strings.HasPrefix(title, "Allow tool: write\nArguments:\n") || !strings.Contains(title, "k.pem") {
				t.Fatalf("title %q", title)
			}
		})
	}
}

// A script approval has no JSON arguments: its text goes through the text scrub.
func TestApprovalWithoutRawArgsScrubsTheText(t *testing.T) {
	d := NewDialogs(true, false)
	got := make(chan map[string]any, 1)
	d.bind(func(f map[string]any) { got <- f }, func(s string) string { return strings.ReplaceAll(s, "SECRET", "<redacted>") }, func(s string) string { return "json:" + s })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	go d.Prompt(ctx, tools.ApprovalRequest{Tool: "script", Tier: "shell", Args: "run SECRET"})
	if title, _ := (<-got)["title"].(string); title != "Allow tool: script\nArguments:\nrun <redacted>" {
		t.Fatalf("title %q", title)
	}
}

// A cancel frame must never reach the client before the request it cancels.
func TestCancelFollowsItsRequestFrame(t *testing.T) {
	d := NewDialogs(true, false)
	gate := make(chan struct{})
	var mu sync.Mutex
	var order []string
	d.bind(func(f map[string]any) {
		if f["method"] == "select" {
			<-gate // the request frame is still being written
		}
		mu.Lock()
		order = append(order, f["method"].(string))
		mu.Unlock()
	}, func(s string) string { return s }, func(s string) string { return s })
	done := make(chan struct{})
	go func() {
		d.Prompt(context.Background(), tools.ApprovalRequest{Tool: "write", Args: "{}"})
		close(done)
	}()
	for registered := false; !registered; time.Sleep(time.Millisecond) {
		d.mu.Lock()
		registered = len(d.pending) == 1
		d.mu.Unlock()
	}
	go d.cancelAll()
	time.Sleep(50 * time.Millisecond)
	close(gate)
	<-done
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		mu.Lock()
		n := len(order)
		mu.Unlock()
		if n == 2 {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(order, []string{"select", "cancel"}) {
		t.Fatalf("frame order %v, want the request first", order)
	}
}

// Notify says whether the dialogs took the message: before Serve binds the
// writer it did not, and the caller falls back to stderr.
func TestNotifyReportsWhetherItWasHandled(t *testing.T) {
	if NewDialogs(false, false).Notify("x") {
		t.Fatal("an unbound Notify claimed to handle the message")
	}
	if !NewDialogs(false, true).Notify("x") {
		t.Fatal("--no-ui drops the message; that is handled")
	}
	d := NewDialogs(false, false)
	d.bind(func(map[string]any) {}, func(s string) string { return s }, func(s string) string { return s })
	if !d.Notify("x") {
		t.Fatal("a bound Notify did not handle the message")
	}
}
