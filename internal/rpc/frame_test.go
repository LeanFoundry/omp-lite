package rpc

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func lines(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	var frames []map[string]any
	for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line)+1 > MaxFrameBytes {
			t.Fatalf("physical frame of %d bytes exceeds the cap", len(line)+1)
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("frame is not JSON: %v", err)
		}
		frames = append(frames, frame)
	}
	return frames
}

func TestEncoderWritesOneLinePerFrame(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	if err := enc.Write(map[string]any{"type": "ready", "a": "<&>"}); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), `{"a":"<&>","type":"ready"}`+"\n"; got != want {
		t.Fatalf("frame = %q, want %q", got, want)
	}
}

func TestEncoderRejectsUnknownVersion(t *testing.T) {
	enc := NewEncoder(&bytes.Buffer{})
	if err := enc.SetVersion(3); err == nil || err.Error() != "Unsupported RPC protocol version: 3" {
		t.Fatalf("SetVersion(3) = %v (rpc-frame.ts:337)", err)
	}
}

func TestV2ChunksAnOversizeFrameAndItReassembles(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	if err := enc.SetVersion(2); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("x", 1_200_000)
	if err := enc.Write(map[string]any{"type": "response", "id": "7", "command": "get_state", "success": true, "data": map[string]any{"text": text}}); err != nil {
		t.Fatal(err)
	}
	frames := lines(t, &out)
	if len(frames) < 5 {
		t.Fatalf("got %d frames, want a 1.2 MB frame split into 256 KiB chunks", len(frames))
	}
	var whole []byte
	for i, f := range frames {
		if f["type"] != "rpc_chunk" || f["chunkId"] != "rpc-1" || int(f["index"].(float64)) != i || int(f["count"].(float64)) != len(frames) {
			t.Fatalf("chunk %d = %v", i, f)
		}
		raw, err := base64.StdEncoding.DecodeString(f["data"].(string))
		if err != nil || len(raw) > 256<<10 {
			t.Fatalf("chunk %d payload: %d bytes, err %v", i, len(raw), err)
		}
		whole = append(whole, raw...)
		if int(f["byteLength"].(float64)) < MaxFrameBytes {
			t.Fatalf("byteLength %v is under the frame cap", f["byteLength"])
		}
	}
	var back struct {
		ID   string
		Data struct{ Text string }
	}
	if err := json.Unmarshal(whole, &back); err != nil || back.ID != "7" || back.Data.Text != text {
		t.Fatalf("reassembled frame differs: err %v", err)
	}
	// The next oversize frame gets the next chunk id.
	out.Reset()
	enc.Write(map[string]any{"type": "x", "text": text})
	if got := lines(t, &out)[0]["chunkId"]; got != "rpc-2" {
		t.Fatalf("second chunk id = %v", got)
	}
}

func TestV2FrameOverTheReassemblyCapGetsTheOverflowFrame(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	enc.SetVersion(2)
	if err := enc.Write(map[string]any{"type": "message_end", "text": strings.Repeat("y", MaxReassembledBytes+1)}); err != nil {
		t.Fatal(err)
	}
	frames := lines(t, &out)
	if len(frames) != 1 || frames[0]["type"] != "rpc_frame_error" || frames[0]["originalType"] != "message_end" ||
		frames[0]["error"] != "RPC frame exceeded the transport limit" {
		t.Fatalf("frames = %v (rpc-frame.ts:263-270)", frames)
	}
}

func TestV1OversizeResponseBecomesAnError(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	err := enc.Write(map[string]any{"type": "response", "id": "9", "command": "get_messages", "success": true, "data": strings.Repeat("z", 2<<20)})
	if err != nil {
		t.Fatal(err)
	}
	frames := lines(t, &out)
	want := map[string]any{"id": "9", "type": "response", "command": "get_messages", "success": false, "error": "RPC response exceeded the transport limit"}
	if len(frames) != 1 || !equalFrames(frames[0], want) {
		t.Fatalf("frames = %v, want %v (rpc-frame.ts:249-258)", frames, want)
	}
}

func equalFrames(a, b map[string]any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func TestV1OversizeOtherFrameBecomesRPCFrameError(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	enc.Write(map[string]any{"type": "tool_execution_end", "result": strings.Repeat("z", 2<<20)})
	frames := lines(t, &out)
	want := map[string]any{"type": "rpc_frame_error", "originalType": "tool_execution_end", "error": "RPC frame exceeded the transport limit"}
	if len(frames) != 1 || !equalFrames(frames[0], want) {
		t.Fatalf("frames = %v, want %v (rpc-frame.ts:271-276)", frames, want)
	}
}

func message(role, text string) map[string]any {
	return map[string]any{"role": role, "content": []any{map[string]any{"type": "text", "text": text}}}
}

func TestOversizeAgentEndDropsTheMessagesAlreadyStreamed(t *testing.T) {
	for _, version := range []int{1, 2} {
		var out bytes.Buffer
		enc := NewEncoder(&out)
		enc.SetVersion(version)
		enc.Write(map[string]any{"type": "agent_start"})
		first, big := message("user", "hi"), message("assistant", strings.Repeat("b", 1_100_000))
		enc.Write(map[string]any{"type": "message_end", "message": first})
		out.Reset()
		// big was never streamed, so it stays in the compacted frame.
		enc.Write(map[string]any{"type": "agent_end", "messages": []any{first, message("assistant", "x"), big}, "isTerminal": true})
		frames := lines(t, &out)
		var body map[string]any
		if version == 1 {
			// big does not fit in a v1 frame even after compaction.
			if len(frames) != 1 || frames[0]["type"] != "agent_end" || frames[0]["messageCount"] != float64(3) || len(frames[0]["messages"].([]any)) != 0 {
				t.Fatalf("v1 frames = %v (rpc-frame.ts:259-263)", frames)
			}
			continue
		}
		if len(frames) < 2 || frames[0]["type"] != "rpc_chunk" {
			t.Fatalf("v2 frames = %d, want chunks", len(frames))
		}
		var whole []byte
		for _, f := range frames {
			raw, _ := base64.StdEncoding.DecodeString(f["data"].(string))
			whole = append(whole, raw...)
		}
		json.Unmarshal(whole, &body)
		if msgs := body["messages"].([]any); len(msgs) != 2 || body["messageCount"] != float64(3) {
			t.Fatalf("v2 agent_end carries %d messages, count %v; want the 2 not yet streamed of 3", len(msgs), body["messageCount"])
		}
	}
}

func TestV1AgentEndThatFitsAfterCompactionIsSent(t *testing.T) {
	var out bytes.Buffer
	enc := NewEncoder(&out)
	enc.Write(map[string]any{"type": "agent_start"})
	big := message("assistant", strings.Repeat("c", 700_000))
	enc.Write(map[string]any{"type": "message_end", "message": big})
	out.Reset()
	enc.Write(map[string]any{"type": "agent_end", "messages": []any{big, big}, "isTerminal": true})
	frames := lines(t, &out)
	if len(frames) != 1 || frames[0]["type"] != "agent_end" || len(frames[0]["messages"].([]any)) != 1 || frames[0]["messageCount"] != float64(2) {
		t.Fatalf("frames = %v", frames)
	}
}

// stalledWriter is a client that has stopped reading: every Write blocks until release.
type stalledWriter struct{ release chan struct{} }

func (w stalledWriter) Write([]byte) (int, error) {
	<-w.release
	return 0, io.ErrClosedPipe
}

func TestStalledWriteFailsWithinTheWaitAndLaterWritesFailAtOnce(t *testing.T) {
	old := writeWait
	writeWait = 50 * time.Millisecond
	t.Cleanup(func() { writeWait = old })
	w := stalledWriter{release: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	enc := NewEncoder(w)
	done := make(chan error, 1)
	go func() { done <- enc.Write(map[string]any{"type": "ready"}) }()
	var first error
	select {
	case first = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a write to a client that is not reading never returned")
	}
	if first == nil {
		t.Fatal("the stalled write reported no error")
	}
	select {
	case <-enc.Failed():
	default:
		t.Fatal("Failed is not signalled after a stalled write")
	}
	start := time.Now()
	if err := enc.Write(map[string]any{"type": "response"}); err != first {
		t.Fatalf("later write = %v, want the first failure %v", err, first)
	}
	if time.Since(start) > 25*time.Millisecond {
		t.Fatalf("later write waited %v instead of failing at once", time.Since(start))
	}
}

func TestShrinkKeepsMultiByteRunesWhole(t *testing.T) {
	text := "a" + strings.Repeat("é", 600)
	got, _ := shrink(text).(string)
	if !utf8.ValidString(got) {
		t.Fatalf("shrink cut a rune: %q", got[:960])
	}
}
