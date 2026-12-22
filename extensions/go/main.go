// `go-reference` is the Go reference extension (EXT-06), written against the
// published extension contract. It demonstrates the registered tool, an event subscriber, a
// streamed update, a result, cancellation and a clean shutdown.
//
// With no arguments it serves one host on stdin/stdout. `describe` prints the
// manifest for the inventory command and the shared conformance suite.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type frame map[string]any

// hostRequestTimeout bounds how long a host service request waits for its reply.
var hostRequestTimeout = 30 * time.Second

// callState is one in-flight tool call: cancelled is set and done is closed
// when the host cancels it.
type callState struct {
	cancelled int32
	done      chan struct{}
}

type host struct {
	mu         sync.Mutex
	out        *bufio.Writer
	inflight   map[string]*callState
	pending    map[string]chan frame
	pendingSeq int
}

func (h *host) send(f frame) {
	line, err := json.Marshal(f)
	if err != nil {
		return
	}
	h.mu.Lock()
	h.out.Write(append(line, '\n'))
	h.out.Flush()
	h.mu.Unlock()
}

var manifest = frame{
	"name":            "go-reference",
	"version":         "0.0.0-m4",
	"protocolVersion": 1,
	"command":         "./go-reference",
	"events":          []string{"turn_start", "turn_end"},
	"hostServices":    []string{"session_metadata"},
	"tools": []any{
		frame{"name": "echo", "label": "Echo", "description": "Echo the given text", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{"text": frame{"type": "string"}}, "required": []string{"text"}}},
		frame{"name": "sum", "label": "Sum", "description": "Add two integers a and b", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{"a": frame{"type": "integer"}, "b": frame{"type": "integer"}}, "required": []string{"a", "b"}}},
		frame{"name": "host_info", "label": "Host info", "description": "Ask the host for session metadata", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{}}},
	},
}

func runTool(name string, args map[string]any) (string, bool) {
	switch name {
	case "echo":
		if text, ok := args["text"].(string); ok {
			return text, false
		}
		return "echo needs a string 'text'", true
	case "sum":
		a, aok := args["a"].(float64)
		b, bok := args["b"].(float64)
		if aok && bok {
			return fmt.Sprintf("%d", int64(a)+int64(b)), false
		}
		return "sum needs integer 'a' and 'b'", true
	}
	return "unknown tool " + name, true
}

func (h *host) finish(req, call, content string, isErr bool) {
	h.mu.Lock()
	flag, live := h.inflight[call]
	if live {
		delete(h.inflight, call)
	}
	h.mu.Unlock()
	if !live {
		return
	}
	_ = flag
	h.send(frame{"type": "tool_result", "requestId": req, "callId": call, "content": content, "isError": isErr})
}

func (h *host) cancel(in frame) {
	call, _ := in["callId"].(string)
	req, _ := in["requestId"].(string)
	h.mu.Lock()
	flag, live := h.inflight[call]
	if live {
		delete(h.inflight, call)
	}
	h.mu.Unlock()
	if !live {
		return
	}
	atomic.StoreInt32(&flag.cancelled, 1)
	close(flag.done)
	h.send(frame{"type": "tool_result", "requestId": req, "callId": call, "content": "cancelled", "isError": true})
}

func (h *host) toolCall(in frame, flag *callState) {
	req, _ := in["requestId"].(string)
	call, _ := in["callId"].(string)
	name, _ := in["name"].(string)
	args, _ := in["arguments"].(map[string]any)
	h.send(frame{"type": "tool_update", "requestId": req, "callId": call, "text": "working"})
	var content string
	var isErr bool
	if name == "host_info" {
		// A host service request is answered on stdin; the cancel flag decides
		// whether the reply becomes a result.
		res, err := h.request("session_metadata", frame{}, call, flag.done)
		if atomic.LoadInt32(&flag.cancelled) != 0 {
			return
		}
		if err != nil {
			content, isErr = err.Error(), true
		} else {
			raw, _ := json.Marshal(res)
			content = string(raw)
		}
	} else {
		content, isErr = runTool(name, args)
	}
	if atomic.LoadInt32(&flag.cancelled) == 0 {
		h.finish(req, call, content, isErr)
	}
}

// request sends a host_request and waits for the reply frame on its id. The
// serve loop hands replies over through pending. call is the callId of the tool
// call being served, which lets the host answer in that call's session; empty
// leaves it out. It gives up when cancel is closed or hostRequestTimeout
// passes, and drops its pending entry either way.
func (h *host) request(service string, params frame, call string, cancel <-chan struct{}) (map[string]any, error) {
	ch := make(chan frame, 1)
	h.mu.Lock()
	h.pendingSeq++
	id := fmt.Sprintf("ext-%d", h.pendingSeq)
	h.pending[id] = ch
	h.mu.Unlock()
	req := frame{"type": "host_request", "requestId": id, "service": service, "params": params}
	if call != "" {
		req["callId"] = call
	}
	h.send(req)
	timer := time.NewTimer(hostRequestTimeout)
	defer timer.Stop()
	var reply frame
	var err error
	select {
	case reply = <-ch:
	case <-cancel:
		err = fmt.Errorf("host request cancelled")
	case <-timer.C:
		err = fmt.Errorf("host request timed out")
	}
	h.mu.Lock()
	delete(h.pending, id)
	h.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if raw, ok := reply["error"]; ok && raw != nil {
		return nil, fmt.Errorf("%v", raw)
	}
	result, _ := reply["result"].(map[string]any)
	return result, nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "describe" {
		raw, _ := json.Marshal(manifest)
		fmt.Println(string(raw))
		return
	}
	out := bufio.NewWriter(os.Stdout)
	h := &host{out: out, inflight: map[string]*callState{}, pending: map[string]chan frame{}}
	h.send(frame{"type": "log", "level": "info", "message": "go-reference up"})
	reader := bufio.NewReader(os.Stdin)
	for {
		raw, err := reader.ReadString('\n')
		if err != nil && strings.TrimSpace(raw) == "" {
			return
		}
		var in frame
		// Malformed lines are skipped, never fatal.
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &in) == nil {
			id, _ := in["requestId"].(string)
			switch in["type"] {
			case "initialize":
				h.send(frame{"type": "ready", "requestId": id, "version": 1})
				h.send(frame{"type": "register_tools", "requestId": id, "tools": manifest["tools"]})
			case "tool_call":
				call, _ := in["callId"].(string)
				flag := &callState{done: make(chan struct{})}
				h.mu.Lock()
				h.inflight[call] = flag
				h.mu.Unlock()
				go h.toolCall(in, flag)
			case "tool_cancel":
				h.cancel(in)
			case "event":
				name, _ := in["event"].(string)
				h.send(frame{"type": "log", "level": "debug", "message": "event " + name})
			case "ready":
				h.mu.Lock()
				ch := h.pending[id]
				h.mu.Unlock()
				if ch != nil {
					ch <- in
				}
			case "shutdown":
				h.mu.Lock()
				out.Flush()
				h.mu.Unlock()
				os.Exit(0)
			}
		}
		if err != nil {
			return
		}
	}
}
