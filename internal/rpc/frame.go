// Package rpc serves omp's --mode rpc protocol: JSON lines on stdio, a command
// dispatcher, prompt results, host tools and the v1/v2 frame transport of
// packages/coding-agent/src/modes/rpc.
package rpc

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"
)

// Transport limits (rpc-frame.ts:8-12, 14).
const (
	// MaxFrameBytes caps one physical frame, its newline included.
	MaxFrameBytes = 1024 * 1024
	// MaxReassembledBytes caps one logical frame under protocol v2.
	MaxReassembledBytes = 64 * 1024 * 1024
	chunkPayloadBytes   = 256 * 1024
	metadataStringCap   = 1024
)

// writeWait is how long one physical line may take to write before the client
// counts as no longer reading and the encoder fails.
var writeWait = 10 * time.Second

// Encoder writes frames to a connection. Under protocol v1 an oversize frame
// is shrunk to fit; under v2 it is split into rpc_chunk frames. Writes are
// serialized, so chunks of one frame are never interleaved with another frame.
// A write that fails or stalls past writeWait fails the encoder for good: every
// later Write returns that first error at once, so nothing waits on a client
// that has stopped reading.
type Encoder struct {
	mu       sync.Mutex
	w        io.Writer
	version  int
	chunkSeq int
	streamed []json.RawMessage // message_end messages of the open run

	failMu  sync.Mutex
	werr    error         // the first write failure
	wfailed chan struct{} // closed with the first write failure
}

// NewEncoder returns an Encoder at protocol v1.
func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w, version: 1, wfailed: make(chan struct{})}
}

// Failed is closed once a write has failed or stalled.
func (e *Encoder) Failed() <-chan struct{} { return e.wfailed }

func (e *Encoder) failure() error {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	return e.werr
}

// fail records the first write failure and returns it.
func (e *Encoder) fail(err error) error {
	e.failMu.Lock()
	defer e.failMu.Unlock()
	if e.werr == nil {
		e.werr = err
		close(e.wfailed)
	}
	return e.werr
}

// writeLines writes the lines in order, each within writeWait. A write that is
// still blocked when the wait ends is left behind; no later line is started.
func (e *Encoder) writeLines(out [][]byte) error {
	res := make(chan error, len(out))
	go func() {
		for _, line := range out {
			_, err := e.w.Write(line)
			res <- err
			if err != nil {
				return
			}
		}
	}()
	for range out {
		timer := time.NewTimer(writeWait)
		select {
		case err := <-res:
			timer.Stop()
			if err != nil {
				return e.fail(err)
			}
		case <-timer.C:
			return e.fail(errors.New("write stalled: the client is not reading"))
		}
	}
	return nil
}

// SetVersion switches the protocol version (rpc-frame.ts:334-338).
func (e *Encoder) SetVersion(version int) error {
	if version != 1 && version != 2 {
		return fmt.Errorf("Unsupported RPC protocol version: %d", version)
	}
	e.mu.Lock()
	e.version = version
	e.mu.Unlock()
	return nil
}

// ResetStreamed forgets the streamed messages of the open run. The server calls
// it at run boundaries, because a client filter may drop the boundary frames
// before they reach Write.
func (e *Encoder) ResetStreamed() {
	e.mu.Lock()
	e.streamed = nil
	e.mu.Unlock()
}

func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// Write encodes one logical frame and writes its physical lines.
func (e *Encoder) Write(frame map[string]any) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.failure(); err != nil {
		return err
	}
	kind, _ := frame["type"].(string)
	if kind == "agent_start" {
		e.streamed = nil
	}
	data, err := marshal(frame)
	if err != nil {
		return err
	}
	var message json.RawMessage
	if kind == "message_end" {
		if m, ok := frame["message"]; ok {
			if message, err = marshal(m); err != nil {
				return err
			}
		}
	}
	out, err := e.encode(frame, kind, data)
	if err != nil {
		return err
	}
	if err := e.writeLines(out); err != nil {
		return err
	}
	switch {
	case message != nil:
		e.streamed = append(e.streamed, message)
	case kind == "agent_end":
		e.streamed = nil
	}
	return nil
}

func fits(data []byte) bool { return len(data)+1 <= MaxFrameBytes }

func line(data []byte) []byte { return append(append([]byte{}, data...), '\n') }

// encode returns the physical lines for one frame (RpcFrameEncoder.encodeFrames).
func (e *Encoder) encode(frame map[string]any, kind string, data []byte) ([][]byte, error) {
	if fits(data) {
		return [][]byte{line(data)}, nil
	}
	if e.version == 1 && kind == "response" {
		return overflow(frame, kind)
	}
	compacted, compactedData := frame, data
	if kind == "agent_end" {
		var err error
		if compacted, compactedData, err = e.compactAgentEnd(frame, data); err != nil {
			return nil, err
		}
	}
	if fits(compactedData) {
		return [][]byte{line(compactedData)}, nil
	}
	if e.version == 1 || len(compactedData) > MaxReassembledBytes {
		return overflow(compacted, kind)
	}
	e.chunkSeq++
	id := fmt.Sprintf("rpc-%d", e.chunkSeq)
	count := (len(compactedData) + chunkPayloadBytes - 1) / chunkPayloadBytes
	var out [][]byte
	for i := 0; i < count; i++ {
		end := min((i+1)*chunkPayloadBytes, len(compactedData))
		chunk, err := marshal(map[string]any{
			"type": "rpc_chunk", "chunkId": id, "index": i, "count": count,
			"byteLength": len(compactedData), "data": base64.StdEncoding.EncodeToString(compactedData[i*chunkPayloadBytes : end]),
		})
		if err != nil {
			return nil, err
		}
		if !fits(chunk) {
			return nil, fmt.Errorf("RPC chunk exceeded the transport limit")
		}
		out = append(out, line(chunk))
	}
	return out, nil
}

// compactAgentEnd drops the leading messages the client already received as
// message_end frames and adds messageCount (rpc-frame.ts:233-258).
func (e *Encoder) compactAgentEnd(frame map[string]any, data []byte) (map[string]any, []byte, error) {
	var parsed struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(data, &parsed) != nil || parsed.Messages == nil {
		return frame, data, nil
	}
	streamed := 0
	for streamed < len(e.streamed) && streamed < len(parsed.Messages) {
		var one bytes.Buffer
		if json.Compact(&one, parsed.Messages[streamed]) != nil || !bytes.Equal(one.Bytes(), e.streamed[streamed]) {
			break
		}
		streamed++
	}
	compacted := make(map[string]any, len(frame)+1)
	for k, v := range frame {
		compacted[k] = v
	}
	compacted["messages"] = parsed.Messages[streamed:]
	compacted["messageCount"] = len(parsed.Messages)
	out, err := marshal(compacted)
	return compacted, out, err
}

func shrink(value any) any {
	text, ok := value.(string)
	if !ok || len(text) <= metadataStringCap {
		return value
	}
	head := metadataStringCap - 80
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	return fmt.Sprintf("%s\n…[%d chars elided for RPC frame]", text[:head], len(text)-head)
}

// overflow is the frame sent in place of one that cannot be delivered
// (rpc-frame.ts:245-277).
func overflow(frame map[string]any, kind string) ([][]byte, error) {
	var out map[string]any
	switch kind {
	case "response":
		command := any("unknown")
		if c, ok := frame["command"].(string); ok {
			command = shrink(c)
		}
		out = map[string]any{"type": "response", "command": command, "success": false, "error": "RPC response exceeded the transport limit"}
		if id, ok := frame["id"].(string); ok {
			out["id"] = shrink(id)
		}
	case "agent_end":
		count := 0
		if n, ok := frame["messageCount"].(int); ok {
			count = n
		}
		out = map[string]any{"type": "agent_end", "messages": []any{}, "messageCount": count}
	default:
		out = map[string]any{"type": "rpc_frame_error", "error": "RPC frame exceeded the transport limit"}
		if kind != "" {
			out["originalType"] = shrink(kind)
		}
	}
	data, err := marshal(out)
	return [][]byte{line(data)}, err
}
