package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strings"
	"sync"

	"omp-lite/internal/tools"
)

// Dialogs are the client's dialog surface: approvals, the ask tool's form and
// notifications, sent as extension_ui_request frames and answered by
// extension_ui_response frames (rpc-mode.ts RpcExtensionUIContext).
//
// toolUI is --mode rpc-ui: it enables the ask form (main.ts:2620). headless is
// --no-ui: approvals fail closed and notifications are dropped (rpc-mode.ts:2094),
// while the ask form stays on.
type Dialogs struct {
	toolUI, headless bool

	mu        sync.Mutex
	write     func(map[string]any)
	scrub     func(string) string // plain text
	scrubJSON func(string) string // a JSON document
	pending   map[string]*uiEntry
	seq       int
	closed    string
}

// uiEntry is one pending dialog; sent closes once its request frame is written,
// so a cancel frame never overtakes the request it cancels.
type uiEntry struct {
	reply chan uiReply
	sent  chan struct{}
}

// uiReply is what a waiting dialog receives: the client's frame, or an error.
type uiReply struct {
	frame map[string]json.RawMessage
	err   error
}

// NewDialogs makes the dialogs for one server; Serve binds them to its output.
func NewDialogs(toolUI, headless bool) *Dialogs {
	return &Dialogs{toolUI: toolUI, headless: headless, pending: map[string]*uiEntry{}}
}

func (d *Dialogs) bind(write func(map[string]any), scrub, scrubJSON func(string) string) {
	d.mu.Lock()
	d.write, d.scrub, d.scrubJSON = write, scrub, scrubJSON
	d.mu.Unlock()
}

// Prompter is the approval surface: a select, or a refusal under --no-ui.
func (d *Dialogs) Prompter() tools.Prompter { return d }

// Asker is the ask tool's form; nil unless rpc-ui enabled the tool UI.
func (d *Dialogs) Asker() tools.Asker {
	if !d.toolUI {
		return nil
	}
	return d
}

// nextID returns a fresh frame id; d.mu is held.
func (d *Dialogs) nextID() string {
	d.seq++
	return fmt.Sprintf("ui-%d", d.seq)
}

func (d *Dialogs) scrubbedJSON(raw string) string {
	d.mu.Lock()
	scrub := d.scrubJSON
	d.mu.Unlock()
	if scrub == nil {
		return raw
	}
	return scrub(raw)
}

// send writes one frame to the client; it never holds d.mu, as a write can block.
func (d *Dialogs) send(frame map[string]any) {
	d.mu.Lock()
	write := d.write
	d.mu.Unlock()
	if write != nil {
		write(frame)
	}
}

func (d *Dialogs) scrubbed(text string) string {
	d.mu.Lock()
	scrub := d.scrub
	d.mu.Unlock()
	if scrub == nil {
		return text
	}
	return scrub(text)
}

// request sends a dialog and waits for the client's answer, ctx ending the wait.
// An abandoned dialog is closed on the client with a cancel request, so a late
// answer can never look actionable (rpc-mode.ts:1547-1590).
func (d *Dialogs) request(ctx context.Context, frame map[string]any) (map[string]json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	entry := &uiEntry{reply: make(chan uiReply, 1), sent: make(chan struct{})}
	d.mu.Lock()
	switch {
	case d.closed != "":
		message := d.closed
		d.mu.Unlock()
		return nil, errors.New(message)
	case d.write == nil:
		d.mu.Unlock()
		return nil, errors.New("no RPC client to answer")
	}
	id := d.nextID()
	d.pending[id] = entry
	d.mu.Unlock()

	frame["type"], frame["id"] = "extension_ui_request", id
	d.send(frame)
	close(entry.sent)
	select {
	case r := <-entry.reply:
		return r.frame, r.err
	case <-ctx.Done():
		if e := d.take(id); e != nil {
			d.cancelFrame(id, e)
		}
		return nil, ctx.Err()
	}
}

// take removes a pending dialog; only the caller that removes it settles it.
func (d *Dialogs) take(id string) *uiEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.pending[id]
	delete(d.pending, id)
	return entry
}

// cancelFrame tells the client to close the dialog of request target, once that
// request has been written.
func (d *Dialogs) cancelFrame(target string, e *uiEntry) {
	<-e.sent
	d.mu.Lock()
	id := d.nextID()
	d.mu.Unlock()
	d.send(map[string]any{"type": "extension_ui_request", "id": id, "method": "cancel", "targetId": target})
}

// respond hands the client's extension_ui_response to its dialog. It runs on the
// reader goroutine and never blocks: the reply channel holds one value and a
// dialog is taken out of the table before it is settled. A late answer, a
// duplicate and an unknown id find nothing and are ignored (docs/rpc.md:1422, 1765).
func (d *Dialogs) respond(frame map[string]json.RawMessage) {
	var id string
	json.Unmarshal(frame["id"], &id)
	if e := d.take(id); e != nil {
		e.reply <- uiReply{frame: frame}
	}
}

// cancelAll closes every pending dialog as cancelled and tells the client: an
// abort or a session change leaves nothing to answer.
func (d *Dialogs) cancelAll() {
	d.mu.Lock()
	pending := d.pending
	d.pending = map[string]*uiEntry{}
	d.mu.Unlock()
	for id, e := range pending {
		d.cancelFrame(id, e)
		e.reply <- uiReply{frame: map[string]json.RawMessage{"cancelled": json.RawMessage("true")}}
	}
}

// close fails every pending and later dialog; the client is gone and cannot be told
// (rpc-mode.ts:3326).
func (d *Dialogs) close(message string) {
	d.mu.Lock()
	d.closed = message
	pending := d.pending
	d.pending = map[string]*uiEntry{}
	d.mu.Unlock()
	for _, e := range pending {
		e.reply <- uiReply{err: errors.New(message)}
	}
}

// Prompt asks the client with a select whose title is the prompt text and whose
// options are Approve, Approve <tool> for this session, and Deny; anything else,
// a cancel included, denies (approval.ts:754-756, 1226-1264, wrapper.ts:571-590).
func (d *Dialogs) Prompt(ctx context.Context, req tools.ApprovalRequest) (tools.ApprovalDecision, error) {
	if d.headless {
		return tools.Deny, tools.ErrApprovalUnavailable
	}
	labels := []string{"Approve", "Approve " + req.Tool + " for this session", "Deny"}
	options := make([]string, len(labels))
	for i, label := range labels {
		options[i] = d.scrubbed(label)
	}
	// The arguments are JSON: scrub the whole document as JSON first (an escaped
	// secret would slip past the text scrub), then truncate, then scrub the
	// title as text (omp sanitizes the full prompt, approval.ts:905-944).
	args := req.Args
	if len(req.RawArgs) > 0 {
		args = tools.RenderApprovalArgs([]byte(d.scrubbedJSON(string(req.RawArgs))))
	}
	title := d.scrubbed("Allow tool: " + req.Tool + "\nArguments:\n" + args)
	frame := map[string]any{"method": "select", "title": title, "options": options, "approval": true}
	if req.ToolCallID != "" {
		frame["toolCallId"] = req.ToolCallID
	}
	got, err := d.request(ctx, frame)
	if err != nil {
		return tools.Deny, err
	}
	var value string
	json.Unmarshal(got["value"], &value)
	switch value {
	case options[0]:
		return tools.Allow, nil
	case options[1]:
		return tools.AllowSession, nil
	}
	return tools.Deny, nil
}

// Ask sends the question as one form (rpc-mode.ts:1450-1480) and reads the
// submitted data by control name.
func (d *Dialogs) Ask(ctx context.Context, req tools.AskRequest) (tools.AskAnswer, error) {
	markup, shown := d.formHTML(req)
	frame := map[string]any{"method": "form", "html": markup}
	if req.Timeout > 0 {
		frame["timeout"] = req.Timeout.Milliseconds()
	}
	got, err := d.request(ctx, frame)
	if err != nil {
		return tools.AskAnswer{}, err
	}
	var cancelled, timedOut bool
	json.Unmarshal(got["cancelled"], &cancelled)
	json.Unmarshal(got["timedOut"], &timedOut)
	if cancelled {
		return tools.AskAnswer{Canceled: !timedOut, TimedOut: timedOut}, nil
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(got["data"], &data) != nil || data == nil {
		return tools.AskAnswer{}, errors.New("Form dialog response must carry a data object")
	}
	var many []string
	if json.Unmarshal(data["q1"], &many) == nil && many != nil {
		for i, value := range many {
			many[i] = original(shown, req, value)
		}
		return tools.AskAnswer{Selected: many}, nil
	}
	var value string
	if err := json.Unmarshal(data["q1"], &value); err != nil && data["q1"] != nil {
		return tools.AskAnswer{}, errors.New(`Form field "q1" must carry a string or an array of strings`)
	}
	for i, label := range shown {
		if value == label {
			return tools.AskAnswer{Selected: []string{req.Options[i].Label}}, nil
		}
	}
	return tools.AskAnswer{Text: value}, nil
}

// original maps a submitted option label back to the label the model offered;
// anything else (an "Other" answer) stays as typed.
func original(shown []string, req tools.AskRequest, value string) string {
	for i, label := range shown {
		if value == label {
			return req.Options[i].Label
		}
	}
	return value
}

// formHTML renders the question as ask.ts legacyQuestionsHtml does (ask.ts:101-124):
// one fieldset, radio or checkbox inputs named q1 with the recommended one
// checked, or a textarea when there are no options. Every string is scrubbed
// first and escaped after, so an obfuscated value cannot break the markup. It
// also returns the scrubbed option labels the client will answer with.
func (d *Dialogs) formHTML(req tools.AskRequest) (markup string, shown []string) {
	text := func(s string) string { return html.EscapeString(d.scrubbed(s)) }
	kind := "radio"
	if req.Multi {
		kind = "checkbox"
	}
	var control strings.Builder
	for i, option := range req.Options {
		shown = append(shown, d.scrubbed(option.Label))
		description := ""
		if option.Description != "" {
			description = " — " + text(option.Description)
		}
		checked := ""
		if req.Recommended == i {
			checked = " checked"
		}
		fmt.Fprintf(&control, `<label><input type="%s" name="q1" value="%s"%s> %s%s</label>`,
			kind, text(option.Label), checked, text(option.Label), description)
	}
	if len(req.Options) == 0 {
		control.WriteString(`<textarea name="q1"></textarea>`)
	}
	return fmt.Sprintf("<form><fieldset><legend>%s</legend>%s</fieldset></form>", text(req.Question), control.String()), shown
}

// Notify sends a fire-and-forget notification; --no-ui drops it (docs/rpc.md:1346).
// It reports false only when the server has not bound its writer yet, so the
// caller can fall back to stderr.
func (d *Dialogs) Notify(message string) bool {
	if d.headless {
		return true
	}
	d.mu.Lock()
	if d.write == nil {
		d.mu.Unlock()
		return false
	}
	id := d.nextID()
	d.mu.Unlock()
	d.send(map[string]any{
		"type": "extension_ui_request", "id": id, "method": "notify",
		"message": d.scrubbed(message), "notifyType": "info",
	})
	return true
}
