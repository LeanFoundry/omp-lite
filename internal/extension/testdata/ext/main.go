// Test fixture extension for internal/extension tests. It implements the
// JSON-lines contract with a small tool set and behavior selected by its own
// file name, so one binary covers handshake, crash, silence, and slowness
// without test-only environment variables reaching a child process.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type frame map[string]any

type host struct {
	mu       sync.Mutex
	out      *bufio.Writer
	inflight map[string]*int32
	pending  map[string]chan frame
	seq      int
}

var manifest = map[string]any{
	"name":            "fixture",
	"version":         "0.0.0-test",
	"protocolVersion": 1,
	"command":         "./fixture",
	"events":          []string{"turn_start", "session_start", "session_shutdown"},
	"hostServices":    []string{"session_metadata", "config_read", "credential_resolve", "artifact_append", "notify"},
	"tools": []any{
		frame{"name": "echo", "label": "Echo", "description": "Echo text", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{"text": frame{"type": "string"}}, "required": []string{"text"}}},
		frame{"name": "host_info", "label": "Host info", "description": "Ask for session metadata", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{}}},
		frame{"name": "host_probe", "label": "Host probe", "description": "Append an artifact, then ask for session metadata", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{}}},
		frame{"name": "config_info", "label": "Config", "description": "Ask for configuration", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{}}},
		frame{"name": "secret", "label": "Secret", "description": "Resolve a credential", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{}}},
		frame{"name": "unknown", "label": "Unknown", "description": "Always fails", "approval": "read",
			"schema": frame{"type": "object", "properties": frame{}}},
	},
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

func (h *host) log(level, message string) {
	h.send(frame{"type": "log", "level": level, "message": message})
}

// request makes a host_request for the tool call call. A file name containing
// "nocallid" leaves callId out, as an extension written before it existed does.
func (h *host) request(call, service string, params frame) (map[string]any, error) {
	ch := make(chan frame, 1)
	h.mu.Lock()
	h.seq++
	id := fmt.Sprintf("fx-%d", h.seq)
	h.pending[id] = ch
	h.mu.Unlock()
	req := frame{"type": "host_request", "requestId": id, "service": service, "params": params}
	if !strings.Contains(filepath.Base(os.Args[0]), "nocallid") {
		req["callId"] = call
	}
	h.send(req)
	reply := <-ch
	h.log("debug", "host reply "+id)
	h.mu.Lock()
	delete(h.pending, id)
	h.mu.Unlock()
	if raw, ok := reply["error"]; ok && raw != nil {
		return nil, fmt.Errorf("%v", raw)
	}
	result, _ := reply["result"].(map[string]any)
	return result, nil
}

func (h *host) finish(req, call, content string, isErr bool) {
	h.mu.Lock()
	_, live := h.inflight[call]
	delete(h.inflight, call)
	h.mu.Unlock()
	if !live {
		return
	}
	h.send(frame{"type": "tool_result", "requestId": req, "callId": call, "content": content, "isError": isErr})
}

func (h *host) toolCall(in frame) {
	req, _ := in["requestId"].(string)
	call, _ := in["callId"].(string)
	name, _ := in["name"].(string)
	args, _ := in["arguments"].(map[string]any)
	flag := new(int32)
	h.mu.Lock()
	h.inflight[call] = flag
	h.mu.Unlock()

	mode := filepath.Base(os.Args[0])
	if strings.Contains(mode, "crash") {
		os.Exit(3)
	}
	if strings.Contains(mode, "junk") {
		h.mu.Lock()
		h.out.WriteString("not json at all\n{\"type\":\"tool_resul\"}\n")
		h.out.Flush()
		h.mu.Unlock()
	}
	if strings.Contains(mode, "longstderr") {
		// One stderr line past the host's scanner limit, then more output: a
		// host that closes the pipe kills this process with SIGPIPE.
		os.Stderr.WriteString(strings.Repeat("x", 300<<10) + "\n")
		time.Sleep(100 * time.Millisecond)
		os.Stderr.WriteString("after the long line\n")
	}
	h.send(frame{"type": "tool_update", "requestId": req, "callId": call, "text": "working"})
	if strings.Contains(mode, "slowcall") && !strings.Contains(mode, "slowevent") {
		h.send(frame{"type": "tool_update", "requestId": req, "callId": call, "text": "still working"})
	}
	var content string
	var isErr bool
	switch name {
	case "echo":
		text, _ := args["text"].(string)
		if strings.HasPrefix(text, "wait") {
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) && atomic.LoadInt32(flag) == 0 {
				time.Sleep(5 * time.Millisecond)
			}
			if atomic.LoadInt32(flag) != 0 {
				h.send(frame{"type": "tool_result", "requestId": req, "callId": call, "content": "cancelled", "isError": true})
				return
			}
		}
		content = text
	case "host_info":
		result, err := h.request(call, "session_metadata", frame{})
		if err != nil {
			content, isErr = err.Error(), true
		} else {
			raw, _ := json.Marshal(result)
			content = string(raw)
		}
	case "host_probe":
		artifact, err := h.request(call, "artifact_append", frame{"name": "probe.txt", "content": "probe"})
		if err != nil {
			content, isErr = err.Error(), true
			break
		}
		meta, err := h.request(call, "session_metadata", frame{})
		if err != nil {
			content, isErr = err.Error(), true
			break
		}
		raw, _ := json.Marshal(frame{"artifact": artifact, "meta": meta})
		content = string(raw)
	case "config_info":
		result, err := h.request(call, "config_read", frame{})
		if err != nil {
			content, isErr = err.Error(), true
		} else {
			raw, _ := json.Marshal(result)
			content = string(raw)
		}
	case "secret":
		result, err := h.request(call, "credential_resolve", frame{"provider": "test"})
		if err != nil {
			content, isErr = err.Error(), true
		} else {
			key, _ := result["apiKey"].(string)
			h.log("info", "resolved credential "+key)
			content = "obtained"
		}
	case "unknown":
		content, isErr = "unknown tool "+name, true
	default:
		content, isErr = "unknown tool "+name, true
	}
	if strings.Contains(mode, "exitafter") {
		// Leave a backlog in the pipe so the host is still reading when the
		// process is gone.
		h.mu.Lock()
		os.Stdout.WriteString(strings.Repeat(`{"type":"log","level":"debug","message":"backlog"}`+"\n", 1000))
		h.mu.Unlock()
	}
	if atomic.LoadInt32(flag) == 0 {
		h.finish(req, call, content, isErr)
	}
	if strings.Contains(mode, "exitafter") {
		os.Exit(0)
	}
}

func (h *host) cancel(in frame) {
	call, _ := in["callId"].(string)
	req, _ := in["requestId"].(string)
	h.mu.Lock()
	flag, live := h.inflight[call]
	delete(h.inflight, call)
	h.mu.Unlock()
	if !live {
		return
	}
	atomic.StoreInt32(flag, 1)
	h.send(frame{"type": "tool_result", "requestId": req, "callId": call, "content": "cancelled", "isError": true})
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "describe" {
		raw, _ := json.Marshal(manifest)
		fmt.Println(string(raw))
		return
	}
	mode := filepath.Base(os.Args[0])
	out := bufio.NewWriter(os.Stdout)
	h := &host{out: out, inflight: map[string]*int32{}, pending: map[string]chan frame{}}
	h.log("info", "fixture up")
	reader := bufio.NewReader(os.Stdin)
	for {
		raw, err := reader.ReadString('\n')
		if err != nil && strings.TrimSpace(raw) == "" {
			return
		}
		var in frame
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &in) == nil {
			id, _ := in["requestId"].(string)
			switch in["type"] {
			case "initialize":
				if strings.Contains(mode, "silent") {
					// Stay alive but never answer the handshake.
					continue
				}
				if strings.Contains(mode, "slowstart") {
					time.Sleep(300 * time.Millisecond)
				}
				if strings.Contains(mode, "reversed") {
					// A conforming extension may send the two handshake frames in either order.
					h.send(frame{"type": "register_tools", "requestId": id, "tools": manifest["tools"]})
					h.send(frame{"type": "ready", "requestId": id, "version": 1})
					continue
				}
				version, registered := 1, manifest["tools"]
				if strings.Contains(mode, "badversion") {
					version = 2
				}
				if strings.Contains(mode, "badtools") {
					registered = []any{}
				}
				h.send(frame{"type": "ready", "requestId": id, "version": version})
				h.send(frame{"type": "register_tools", "requestId": id, "tools": registered})
				if strings.Contains(mode, "grandchild") {
					// Leave a grandchild behind and record its pid.
					gc := exec.Command("sleep", "5")
					if strings.Contains(mode, "holdstdout") {
						gc.Stdout = os.Stdout
					}
					if gc.Start() == nil {
						_ = os.WriteFile("grandchild.pid", []byte(fmt.Sprint(gc.Process.Pid)), 0o644)
					}
				}
				if strings.Contains(mode, "deaf") {
					// Stay alive but never read stdin again.
					time.Sleep(time.Minute)
					return
				}
			case "tool_call":
				go h.toolCall(in)
			case "tool_cancel":
				h.cancel(in)
			case "event":
				name, _ := in["event"].(string)
				if strings.Contains(mode, "slowevent") {
					time.Sleep(300 * time.Millisecond)
				}
				h.log("debug", "event "+name)
			case "ready", "host_reply":
				h.mu.Lock()
				ch := h.pending[id]
				h.mu.Unlock()
				if ch != nil {
					ch <- in
				}
			case "shutdown":
				out.Flush()
				return
			}
		}
		if err != nil {
			return
		}
	}
}
