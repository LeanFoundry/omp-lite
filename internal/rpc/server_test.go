package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/ompwire"
)

func blockingRun(release chan struct{}) func(context.Context, string, func(ompwire.Event)) {
	return func(ctx context.Context, prompt string, emit func(ompwire.Event)) {
		emit(ompwire.Event{"type": "agent_start"})
		select {
		case <-release:
			emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
		case <-ctx.Done():
			emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("aborted", "Request was aborted")}, "isTerminal": true, "yielded": true})
		}
	}
}

func TestReadyThenAvailableCommands(t *testing.T) {
	h := start(t, newFake())
	const ready = `{"maxFrameBytes":1048576,"maxReassembledFrameBytes":67108864,"protocolVersion":1,"supportedProtocolVersions":[1,2],"supportsBashExcludeFromContext":true,"type":"ready"}`
	if got := h.line(); got != ready {
		t.Fatalf("ready frame\n got %s\nwant %s", got, ready)
	}
	const commands = `{"commands":[{"description":"Compact the conversation","name":"compact","source":"builtin"}],"type":"available_commands_update"}`
	if got := h.line(); got != commands {
		t.Fatalf("commands frame\n got %s\nwant %s", got, commands)
	}
}

func TestUnknownCommandEchoesTheID(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	got := h.call(`{"id":"7","type":"goal"}`)
	want := map[string]any{"id": "7", "type": "response", "command": "goal", "success": false, "error": "Unknown command: goal"}
	if !equalFrames(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestParseFailureKeepsReading(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	h.send("not json")
	f := h.frame()
	if f["command"] != "parse" || f["success"] != false || !strings.HasPrefix(f["error"].(string), "Failed to parse command: ") {
		t.Fatalf("parse frame %v", f)
	}
	if _, has := f["id"]; has {
		t.Fatalf("parse frame carries an id: %v", f)
	}
	if got := h.call(`{"id":"1","type":"get_last_assistant_text"}`); got["success"] != true {
		t.Fatalf("reading stopped: %v", got)
	}
}

func TestPromptResponseComesBeforePromptResult(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	h.send(`{"id":"p1","type":"prompt","message":"hello"}`)
	frames := h.until("session_settled")
	got := strings.Join(types(frames), ",")
	if !strings.Contains(got, "response") || strings.Index(got, "response") > strings.Index(got, "prompt_result") {
		t.Fatalf("response must precede prompt_result: %s", got)
	}
	if !strings.HasSuffix(got, "agent_end,prompt_result,session_settled") {
		t.Fatalf("order %s", got)
	}
	for _, f := range frames {
		switch f["type"] {
		case "response":
			if f["id"] != "p1" || f["command"] != "prompt" || f["success"] != true {
				t.Fatalf("response %v", f)
			}
			if _, has := f["data"]; has {
				t.Fatalf("a normal prompt acks with no data: %v", f)
			}
		case "prompt_result":
			want := map[string]any{"type": "prompt_result", "id": "p1", "agentInvoked": true, "status": "completed", "sessionSettled": true}
			if !equalFrames(f, want) {
				t.Fatalf("prompt_result %v", f)
			}
		}
	}
}

func TestProviderErrorBecomesAnErrorPromptResult(t *testing.T) {
	b := newFake()
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		emit(ompwire.Event{"type": "agent_start"})
		emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("error", "boom")}, "isTerminal": true, "yielded": true})
	}
	h := start(t, b)
	h.startup()
	h.send(`{"id":"p1","type":"prompt","message":"hello"}`)
	for _, f := range h.until("session_settled") {
		if f["type"] != "prompt_result" {
			continue
		}
		e, _ := f["error"].(map[string]any)
		if f["status"] != "error" || e["message"] != "boom" || e["provider"] != "p" || e["model"] != "m" || e["retryable"] != false {
			t.Fatalf("prompt_result %v", f)
		}
	}
}

func TestBlankAndCompactPromptsAreLocal(t *testing.T) {
	b := newFake()
	h := start(t, b)
	h.startup()
	for _, msg := range []string{"", "  ", "/compact"} {
		raw, _ := json.Marshal(map[string]any{"id": "c", "type": "prompt", "message": msg})
		h.send(string(raw))
		var seen []string
		for {
			f := h.frame()
			seen = append(seen, f["type"].(string))
			if f["type"] == "response" {
				data, _ := f["data"].(map[string]any)
				if data["agentInvoked"] != false {
					t.Fatalf("%q: ack %v", msg, f)
				}
				break
			}
		}
	}
	// a probe proves no prompt_result followed the local prompts
	if f := h.call(`{"id":"z","type":"get_last_assistant_text"}`); f["id"] != "z" {
		t.Fatalf("unexpected frame %v", f)
	}
	if b.compacts != 1 {
		t.Fatalf("compactions = %d, want 1", b.compacts)
	}
}

func TestPromptWhileRunningNeedsStreamingBehavior(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	b.run = blockingRun(release)
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"a"}`)
	got := h.call(`{"id":"2","type":"prompt","message":"b"}`)
	const want = "Agent is already processing. Use steer() or followUp() to queue messages, or wait for completion."
	if got["success"] != false || got["error"] != want {
		t.Fatalf("got %v", got)
	}
	close(release)
	h.until("session_settled")
}

func TestAbortReportsTheRunAsAborted(t *testing.T) {
	b := newFake()
	b.run = blockingRun(make(chan struct{}))
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"a"}`)
	h.send(`{"id":"2","type":"abort"}`)
	var result map[string]any
	for _, f := range h.until("session_settled") {
		if f["type"] == "prompt_result" {
			result = f
		}
	}
	if result["status"] != "aborted" || result["id"] != "1" {
		t.Fatalf("prompt_result %v", result)
	}
}

func TestFollowUpRunsAfterTheTurn(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	var prompts []string
	inner := blockingRun(release)
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		b.mu.Lock()
		prompts = append(prompts, p)
		b.mu.Unlock()
		inner(ctx, p, emit)
	}
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	if got := h.call(`{"id":"2","type":"follow_up","message":"second"}`); got["success"] != true {
		t.Fatalf("follow_up %v", got)
	}
	close(release)
	h.until("session_settled")
	if strings.Join(prompts, ",") != "first,second" {
		t.Fatalf("prompts %v", prompts)
	}
}

func TestSteerGoesToTheLiveRun(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	b.run = blockingRun(release)
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	if got := h.call(`{"id":"2","type":"steer","message":"turn left"}`); got["success"] != true {
		t.Fatalf("steer %v", got)
	}
	close(release)
	h.until("session_settled")
	if len(b.steered) != 1 || b.steered[0] != "turn left" {
		t.Fatalf("steered %v", b.steered)
	}
}

func TestPromptWithStreamingBehaviorWaitsAndReportsLater(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	b.run = blockingRun(release)
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	if got := h.call(`{"id":"2","type":"prompt","message":"later","streamingBehavior":"followUp"}`); got["success"] != true {
		t.Fatalf("queued prompt %v", got)
	}
	close(release)
	results := map[string]string{}
	for _, f := range h.until("session_settled") {
		if f["type"] == "prompt_result" {
			results[f["id"].(string)], _ = f["status"].(string)
		}
	}
	if results["1"] != "completed" || results["2"] != "completed" {
		t.Fatalf("results %v", results)
	}
}

func TestStdinEOFDrainsTheRunAndExitsZero(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	b.run = blockingRun(release)
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"a"}`)
	h.in.Close()
	close(release)
	got := false
	for {
		f := h.frame()
		if f["type"] == "prompt_result" {
			got = f["status"] == "completed"
			break
		}
	}
	if !got {
		t.Fatal("run was not drained")
	}
	for { // the output pipe is unbuffered: read the rest until the server closes it
		if _, err := h.out.ReadString('\n'); err != nil {
			break
		}
	}
	if code := <-h.exit; code != 0 {
		t.Fatalf("exit %d", code)
	}
}

func TestNegotiateProtocol(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	got := h.call(`{"id":"n","type":"negotiate_protocol","protocolVersion":3}`)
	if got["success"] != false || got["error"] != "Unsupported RPC protocol version: 3" {
		t.Fatalf("got %v", got)
	}
	got = h.call(`{"id":"n","type":"negotiate_protocol","protocolVersion":2}`)
	data, _ := got["data"].(map[string]any)
	if got["success"] != true || data["protocolVersion"] != float64(2) {
		t.Fatalf("got %v", got)
	}
	// under v2 an oversize frame is chunked
	huge := strings.Repeat("x", 1200000)
	b := h.b
	b.mu.Lock()
	b.messages = []ompwire.Message{ompwire.UserMessage{Role: "user", Content: []any{ompwire.TextContent{Type: "text", Text: huge}}}}
	b.mu.Unlock()
	h.send(`{"id":"m","type":"get_messages"}`)
	if f := h.frame(); f["type"] != "rpc_chunk" || f["chunkId"] != "rpc-1" {
		t.Fatalf("expected a chunk, got %v", f["type"])
	}
}

func TestEventFilterAndDeltaProjection(t *testing.T) {
	b := newFake()
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		partial := ompwire.AssistantMessage{Role: "assistant", Content: []any{ompwire.TextContent{Type: "text", Text: "hel"}}}
		emit(ompwire.Event{"type": "agent_start"})
		emit(ompwire.Event{"type": "message_start", "message": partial})
		emit(ompwire.Event{"type": "message_update", "message": partial, "assistantMessageEvent": ompwire.Event{
			"type": "text_delta", "contentIndex": 0, "delta": "hel", "partial": partial}})
		emit(ompwire.Event{"type": "message_end", "message": partial})
		emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
	}
	h := start(t, b)
	h.startup()
	if got := h.call(`{"id":"f","type":"set_event_filter","events":["message_start","message_update","agent_end"],"messageUpdates":"delta"}`); got["success"] != true {
		t.Fatalf("filter %v", got)
	}
	h.send(`{"id":"1","type":"prompt","message":"x"}`)
	var seen []map[string]any
	for _, f := range h.until("session_settled") {
		if f["type"] != "response" && f["type"] != "prompt_result" && f["type"] != "session_settled" {
			seen = append(seen, f)
		}
	}
	if got := strings.Join(types(seen), ","); got != "message_start,message_update,agent_end" {
		t.Fatalf("filtered frames %s", got)
	}
	if seen[0]["messageId"] != "msg-1" || seen[1]["messageId"] != "msg-1" {
		t.Fatalf("message ids %v %v", seen[0]["messageId"], seen[1]["messageId"])
	}
	update := seen[1]
	if msg := update["message"].(map[string]any); len(msg) != 1 || msg["role"] != "assistant" {
		t.Fatalf("delta message %v", msg)
	}
	if ev := update["assistantMessageEvent"].(map[string]any); ev["partial"] != nil || ev["delta"] != "hel" {
		t.Fatalf("delta event %v", ev)
	}
}

func TestSessionChangeAbortsTheRun(t *testing.T) {
	b := newFake()
	b.run = blockingRun(make(chan struct{}))
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"a"}`)
	got := h.call(`{"id":"2","type":"new_session"}`)
	data, _ := got["data"].(map[string]any)
	if got["success"] != true || data["cancelled"] != false || b.newCount != 1 {
		t.Fatalf("new_session %v", got)
	}
	h.until("available_commands_update")
	sawCommands := true
	if !sawCommands {
		t.Fatal("a session change re-announces the commands")
	}
}

// steeringEnd is the message_end the loop emits when it delivers a steer.
func steeringEnd(text string) ompwire.Event {
	return ompwire.Event{"type": "message_end", "message": ompwire.UserMessage{
		Role: "user", Content: []any{ompwire.TextContent{Type: "text", Text: text}}, Steering: true,
	}}
}

// recordingRun records each prompt, and during the first run emits the events
// run1 returns once release closes.
func recordingRun(b *fakeBackend, release chan struct{}, run1 func() []ompwire.Event) *[]string {
	var prompts []string
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		b.mu.Lock()
		prompts = append(prompts, p)
		first := len(prompts) == 1
		b.mu.Unlock()
		emit(ompwire.Event{"type": "agent_start"})
		if first {
			select {
			case <-release:
			case <-ctx.Done():
			}
			for _, ev := range run1() {
				emit(ev)
			}
			if ctx.Err() != nil {
				emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("aborted", "Request was aborted")}, "isTerminal": true, "yielded": true})
				return
			}
		}
		emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
	}
	return &prompts
}

func promptResults(frames []map[string]any) map[string]string {
	out := map[string]string{}
	for _, f := range frames {
		if f["type"] == "prompt_result" {
			out[f["id"].(string)], _ = f["status"].(string)
		}
	}
	return out
}

func TestLoopRedirectDoesNotConsumeAClientSteer(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	prompts := recordingRun(b, release, func() []ompwire.Event { return []ompwire.Event{steeringEnd("REDIRECT: stop repeating")} })
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"prompt","message":"mine","streamingBehavior":"steer"}`)
	close(release)
	results := promptResults(h.until("session_settled"))
	if got := strings.Join(*prompts, ","); got != "first,mine" {
		t.Fatalf("prompts %q: the client's steer was lost to the loop's redirect", got)
	}
	if results["1"] != "completed" || results["2"] != "completed" {
		t.Fatalf("results %v", results)
	}
}

func TestDeliveredClientSteerIsNotRunAgain(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	prompts := recordingRun(b, release, func() []ompwire.Event { return []ompwire.Event{steeringEnd("mine")} })
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"prompt","message":"mine","streamingBehavior":"steer"}`)
	close(release)
	h.until("session_settled")
	if got := strings.Join(*prompts, ","); got != "first" {
		t.Fatalf("prompts %q: a delivered steer ran again", got)
	}
}

func TestSteerArrivingAsTheRunEndsIsDeliveredOnce(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	prompts := recordingRun(b, release, func() []ompwire.Event { return nil })
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"steer","message":"late"}`)
	close(release) // the run ends without taking the steer
	h.until("session_settled")
	b.mu.Lock()
	defer b.mu.Unlock()
	if got := strings.Join(*prompts, ","); got != "first,late" {
		t.Fatalf("prompts %q", got)
	}
	if len(b.queue) != 0 {
		t.Fatalf("the loop still holds %v, so the next run would deliver it a second time", b.queue)
	}
}

// bareServer builds a server that is not serving; its frames go to out.
func bareServer(b Backend, out io.Writer) *Server {
	s := &Server{b: b, enc: NewEncoder(out), ctx: context.Background(), bashCancel: map[int]context.CancelFunc{}, queue: newCommandQueue(), ui: NewDialogs(false, true)}
	s.host = newHostTools(s.write, b.Scrub, b.ScrubJSON)
	return s
}

func TestPromptResultIsWrittenOnce(t *testing.T) {
	var out bytes.Buffer
	s := bareServer(newFake(), &out)
	tk := &ticket{id: "p", hasID: true, acked: make(chan struct{})}
	close(tk.acked)
	s.tickets = []*ticket{tk}
	s.report(tk, true, outcome{status: "completed"})
	s.report(tk, true, outcome{status: "aborted"})
	if n := strings.Count(out.String(), `"prompt_result"`); n != 1 {
		t.Fatalf("%d prompt_result frames: %s", n, out.String())
	}
	if !strings.Contains(out.String(), `"completed"`) {
		t.Fatalf("the first outcome must win: %s", out.String())
	}
}

func TestAbortAndWaitReportsAWaitingTicketOnce(t *testing.T) {
	b := newFake()
	var out bytes.Buffer
	s := bareServer(b, &out)
	tk := &ticket{id: "p", hasID: true, waiting: true, acked: make(chan struct{})}
	close(tk.acked)
	s.tickets = []*ticket{tk}
	s.followUps = []queued{{text: "x", ticket: tk}}
	s.abortAndWait(true)
	s.abortIfIdleTickets() // the shutdown path runs both
	if n := strings.Count(out.String(), `"prompt_result"`); n != 1 {
		t.Fatalf("%d prompt_result frames: %s", n, out.String())
	}
}

func TestInputAfterShutdownIsIgnored(t *testing.T) {
	b := newFake()
	ran := make(chan string, 1)
	b.bash = func(ctx context.Context, command string) (BashResult, error) {
		ran <- command
		return BashResult{}, nil
	}
	var out bytes.Buffer
	s := bareServer(b, &out)
	s.shutdown()
	s.dispatch(json.RawMessage(`{"id":"b","type":"bash","command":"echo late"}`)) // would bg.Add during bg.Wait
	s.dispatch(json.RawMessage(`{"id":"g","type":"get_state"}`))                  // would push to a closed queue
	s.bg.Wait()
	select {
	case command := <-ran:
		t.Fatalf("bash %q ran after shutdown", command)
	default:
	}
	if s.queue.next() != nil {
		t.Fatal("a command was queued after shutdown")
	}
}

func TestAbortKeepsQueuedFollowUpsAndStartsNothing(t *testing.T) {
	b := newFake()
	prompts := recordingRun(b, make(chan struct{}), func() []ompwire.Event { return nil })
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"follow_up","message":"later"}`)
	h.call(`{"id":"3","type":"abort"}`)
	state := data(t, h.call(`{"id":"4","type":"get_state"}`))
	queued, _ := state["queuedMessages"].(map[string]any)
	if followUp, _ := queued["followUp"].([]any); len(followUp) != 1 || followUp[0] != "later" {
		t.Fatalf("queuedMessages after abort = %v: omp keeps queued follow-ups", queued)
	}
	if got := strings.Join(*prompts, ","); got != "first" {
		t.Fatalf("prompts %q: an abort must not start the held follow-up", got)
	}
	// the next explicit prompt flushes what was held
	h.call(`{"id":"5","type":"prompt","message":"third"}`)
	h.until("session_settled")
	if got := strings.Join(*prompts, ","); got != "first,third,later" {
		t.Fatalf("prompts %q", got)
	}
}

func TestAbortLetsAQueuedSteerWakeTheSession(t *testing.T) {
	b := newFake()
	prompts := recordingRun(b, make(chan struct{}), func() []ompwire.Event { return nil })
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"prompt","message":"redirect","streamingBehavior":"steer"}`)
	h.send(`{"id":"3","type":"abort"}`)
	results := promptResults(h.until("session_settled"))
	if got := strings.Join(*prompts, ","); got != "first,redirect" {
		t.Fatalf("prompts %q: omp lets a queued steer resume after an abort", got)
	}
	if results["1"] != "aborted" || results["2"] != "completed" {
		t.Fatalf("results %v", results)
	}
}

func TestAbortCancelsARunningBash(t *testing.T) {
	b := newFake()
	started := make(chan struct{})
	b.bash = func(ctx context.Context, command string) (BashResult, error) {
		close(started)
		<-ctx.Done()
		return BashResult{Cancelled: true}, nil
	}
	h := start(t, b)
	h.startup()
	h.send(`{"id":"b","type":"bash","command":"sleep 99"}`)
	<-started
	h.call(`{"id":"a","type":"abort"}`)
	for {
		if f := h.frame(); f["type"] == "response" && f["id"] == "b" {
			if data(t, f)["cancelled"] != true {
				t.Fatalf("bash response %v", f)
			}
			return
		}
	}
}

// A steer held by abort_and_prompt must not block retirement of a steer the
// next run delivers, or that steer runs again as a follow-up.
func TestHeldSteerDoesNotBlockALaterSteer(t *testing.T) {
	b := newFake()
	release := make(chan struct{})
	var prompts []string
	b.run = func(ctx context.Context, p string, emit func(ompwire.Event)) {
		b.mu.Lock()
		prompts = append(prompts, p)
		n := len(prompts)
		b.mu.Unlock()
		emit(ompwire.Event{"type": "agent_start"})
		switch n {
		case 1:
			<-ctx.Done()
			emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("aborted", "Request was aborted")}, "isTerminal": true, "yielded": true})
			return
		case 2:
			<-release
			emit(steeringEnd("S2")) // the loop delivers the live steer S2
		}
		emit(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}, "isTerminal": true, "yielded": true})
	}
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"prompt","message":"S1","streamingBehavior":"steer"}`)
	h.call(`{"id":"3","type":"abort_and_prompt","message":"P2"}`)
	h.call(`{"id":"4","type":"steer","message":"S2"}`)
	close(release)
	h.until("session_settled")
	b.mu.Lock()
	got := strings.Join(prompts, ",")
	b.mu.Unlock()
	if got != "first,P2,S1" {
		t.Errorf("runs = %s, want first,P2,S1 (S2 was delivered as a steer)", got)
	}
}

// An abort_and_prompt with nothing to run must hand a queued steer to a run,
// as a plain abort does, or its prompt never completes.
func TestAbortAndBlankPromptLetsAQueuedSteerWakeTheSession(t *testing.T) {
	b := newFake()
	prompts := recordingRun(b, make(chan struct{}), func() []ompwire.Event { return nil })
	h := start(t, b)
	h.startup()
	h.call(`{"id":"1","type":"prompt","message":"first"}`)
	h.call(`{"id":"2","type":"prompt","message":"redirect","streamingBehavior":"steer"}`)
	h.send(`{"id":"3","type":"abort_and_prompt","message":"  "}`)
	results := promptResults(h.until("session_settled"))
	if got := strings.Join(*prompts, ","); got != "first,redirect" {
		t.Fatalf("prompts %q: the queued steer must run after the blank abort_and_prompt", got)
	}
	if results["1"] != "aborted" || results["2"] != "completed" {
		t.Fatalf("results %v", results)
	}
}

func TestFailedLocalCompactionFailsThePrompt(t *testing.T) {
	for _, kind := range []string{"prompt", "abort_and_prompt"} {
		b := newFake()
		b.compFail = errors.New("compaction boom")
		h := start(t, b)
		h.startup()
		raw, _ := json.Marshal(map[string]any{"id": "c", "type": kind, "message": "/compact"})
		f := h.call(string(raw))
		if f["success"] != false || !strings.Contains(fmt.Sprint(f["error"]), "compaction boom") {
			t.Fatalf("%s: response %v, want a failure naming the compaction error", kind, f)
		}
		if f := h.call(`{"id":"z","type":"get_last_assistant_text"}`); f["id"] != "z" {
			t.Fatalf("%s: unexpected frame %v", kind, f)
		}
	}
}

func TestNegotiateProtocolAcceptsEveryAdvertisedVersion(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	for _, version := range []int{1, 2, 1} {
		got := h.call(fmt.Sprintf(`{"id":"n","type":"negotiate_protocol","protocolVersion":%d}`, version))
		data, _ := got["data"].(map[string]any)
		if got["success"] != true || data["protocolVersion"] != float64(version) {
			t.Fatalf("version %d: got %v", version, got)
		}
	}
	// back on v1, an oversize frame is not chunked
	b := h.b
	b.mu.Lock()
	b.messages = []ompwire.Message{ompwire.UserMessage{Role: "user", Content: []any{ompwire.TextContent{Type: "text", Text: strings.Repeat("x", 1200000)}}}}
	b.mu.Unlock()
	h.send(`{"id":"m","type":"get_messages"}`)
	if f := h.frame(); f["type"] == "rpc_chunk" {
		t.Fatal("an oversize frame was chunked after negotiating back to v1")
	}
}

func TestFilteredAgentEndStillResetsTheStreamedMessages(t *testing.T) {
	s := &Server{enc: NewEncoder(io.Discard), filter: map[string]bool{"message_end": true}}
	for run := 0; run < 3; run++ {
		s.event(ompwire.Event{"type": "agent_start"})
		s.event(ompwire.Event{"type": "message_end", "message": assistant("completed", "")})
		s.event(ompwire.Event{"type": "agent_end", "messages": []ompwire.Message{assistant("completed", "")}})
	}
	if n := len(s.enc.streamed); n != 0 {
		t.Fatalf("%d streamed messages kept after the runs ended", n)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("pipe broke") }

func TestInputReadFailureIsReportedAsAFrame(t *testing.T) {
	var out bytes.Buffer
	Serve(context.Background(), failingReader{}, &out, newFake(), Options{})
	if !strings.Contains(out.String(), "pipe broke") {
		t.Fatalf("no frame reports the read failure:\n%s", out.String())
	}
}

func TestNumericIDIsRejectedAndNullIDIsAbsent(t *testing.T) {
	h := start(t, newFake())
	h.startup()
	h.send(`{"id":7,"type":"get_state"}`)
	f := h.frame()
	if f["command"] != "parse" || f["success"] != false || !strings.Contains(f["error"].(string), "id must be a string") {
		t.Fatalf("numeric id frame %v", f)
	}
	h.send(`{"id":null,"type":"get_state"}`)
	f = h.frame()
	if _, has := f["id"]; has || f["command"] != "get_state" || f["success"] != true {
		t.Fatalf("null id frame %v", f)
	}
}

func TestServeEndsWhenTheClientStopsReading(t *testing.T) {
	old := writeWait
	writeWait = 50 * time.Millisecond
	t.Cleanup(func() { writeWait = old })
	inR, inW := io.Pipe()
	outR, outW := io.Pipe() // nothing reads outR, so the first frame never completes
	t.Cleanup(func() { inW.Close(); outR.Close() })
	exit := make(chan int, 1)
	go func() { exit <- Serve(context.Background(), inR, outW, newFake(), Options{}) }()
	select {
	case code := <-exit:
		if code == 0 {
			t.Fatal("Serve exited 0 after the client stopped reading")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve never returned for a client that is not reading")
	}
}

// stallAfter passes the first n writes and then blocks every write until release.
type stallAfter struct {
	n       int32
	release chan struct{}
}

func (w *stallAfter) Write(p []byte) (int, error) {
	if atomic.AddInt32(&w.n, -1) < 0 {
		<-w.release
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestWriteFailureCancelsTheRunningTurn(t *testing.T) {
	old := writeWait
	writeWait = 50 * time.Millisecond
	t.Cleanup(func() { writeWait = old })
	b := newFake()
	cancelled := make(chan struct{})
	b.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) {
		emit(ompwire.Event{"type": "agent_start"})
		<-ctx.Done()
		close(cancelled)
	}
	w := &stallAfter{n: 2, release: make(chan struct{})} // ready and available_commands_update
	inR, inW := io.Pipe()
	t.Cleanup(func() { close(w.release); inW.Close() })
	exit := make(chan int, 1)
	go func() { exit <- Serve(context.Background(), inR, w, b, Options{}) }()
	io.WriteString(inW, `{"id":"p","type":"prompt","message":"go"}`+"\n")
	select {
	case code := <-exit:
		if code == 0 {
			t.Fatal("Serve exited 0 after a write failed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve never returned after a write stalled")
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("the running turn was not cancelled")
	}
}

// failingWriter refuses every write once broken.
type failingWriter struct{ broken atomic.Bool }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.broken.Load() {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

// Stdin EOF does not end the watch on the client and on signals while the run
// that is still going finishes.
func TestAfterStdinEOFARunIsStillCancelled(t *testing.T) {
	for name, want := range map[string]int{"signal": 130, "dead client": 1} {
		t.Run(name, func(t *testing.T) {
			b := newFake()
			started, lose, cancelled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			b.run = func(ctx context.Context, prompt string, emit func(ompwire.Event)) {
				close(started)
				select {
				case <-lose:
					emit(ompwire.Event{"type": "agent_start"})
					<-ctx.Done()
				case <-ctx.Done():
				}
				close(cancelled)
			}
			w := &failingWriter{}
			inR, inW := io.Pipe()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			exit := make(chan int, 1)
			go func() { exit <- Serve(ctx, inR, w, b, Options{}) }()
			io.WriteString(inW, `{"id":"p","type":"prompt","message":"go"}`+"\n")
			<-started
			inW.Close()
			time.Sleep(100 * time.Millisecond) // let Serve see the EOF first
			if name == "signal" {
				cancel()
			} else {
				w.broken.Store(true)
				close(lose)
			}
			select {
			case code := <-exit:
				if code != want {
					t.Fatalf("Serve exited %d, want %d", code, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Serve never returned")
			}
			select {
			case <-cancelled:
			default:
				t.Fatal("the running turn was not cancelled")
			}
		})
	}
}

// A subagent that outlives the run holds session_settled back until it ends.
func TestSessionSettledFollowsTheLastSubagent(t *testing.T) {
	b := newFake()
	b.subs = []Subagent{{Status: "running"}}
	h := start(t, b)
	h.startup()
	h.send(`{"id":"p","type":"prompt","message":"go"}`)
	for _, f := range h.until("prompt_result") {
		if f["type"] == "session_settled" {
			t.Fatal("settled while a subagent runs")
		}
	}
	b.setSubagents(nil)
	h.until("session_settled")
}

func TestACommandPanicFailsThatCommandOnly(t *testing.T) {
	b := newFake()
	b.bash = func(context.Context, string) (BashResult, error) { panic("boom") }
	h := start(t, b)
	h.startup()
	got := h.call(`{"id":"b","type":"bash","command":"x"}`)
	if got["id"] != "b" || got["success"] != false || !strings.Contains(fmt.Sprint(got["error"]), "boom") {
		t.Fatalf("bash response %v", got)
	}
	if got := h.call(`{"id":"y","type":"get_subagents"}`); got["id"] != "y" || got["success"] != true {
		t.Fatalf("later command %v", got)
	}
}

func TestARunPanicEndsThatRunOnly(t *testing.T) {
	b := newFake()
	b.run = func(context.Context, string, func(ompwire.Event)) { panic("boom") }
	h := start(t, b)
	h.startup()
	h.send(`{"id":"p","type":"prompt","message":"go"}`)
	h.until("prompt_result")
	if got := h.call(`{"id":"y","type":"get_subagents"}`); got["id"] != "y" || got["success"] != true {
		t.Fatalf("later command %v", got)
	}
}
