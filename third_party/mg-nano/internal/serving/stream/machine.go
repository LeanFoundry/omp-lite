package stream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// State is the lifecycle state of one Messages message (proposal page 10,
// "Translated message lifecycle").
type State int

const (
	// Waiting means no message_start has been accepted yet.
	Waiting State = iota
	// Open means message_start was accepted and the message has not ended.
	Open
	// Completed means message_stop was accepted after all blocks closed and
	// a terminal message_delta. It is final.
	Completed
	// Failed means a protocol violation, a provider error event, malformed
	// data or an early end. It is final.
	Failed
	// Canceled means the attempt was canceled or timed out. It is final.
	Canceled
)

// String returns the lowercase state name.
func (s State) String() string {
	switch s {
	case Waiting:
		return "waiting"
	case Open:
		return "open"
	case Completed:
		return "completed"
	case Failed:
		return "failed"
	case Canceled:
		return "canceled"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Final reports whether no event may follow.
func (s State) Final() bool { return s == Completed || s == Failed || s == Canceled }

// ErrProtocol marks an event sequence that breaks the Messages lifecycle
// rules. Errors returned by Machine.Accept for rejected events wrap it.
var ErrProtocol = errors.New("messages protocol violation")

// ErrErrorEvent marks a provider `error` event. Machine.Accept returns an
// error wrapping it when it accepts such an event; the message has then
// failed.
var ErrErrorEvent = errors.New("provider sent an error event")

// blockDeltas lists, per content-block kind, the delta types a block of that
// kind accepts. A block whose kind is not listed accepts no delta.
var blockDeltas = map[string][]string{
	"text":            {"text_delta", "citations_delta"},
	"thinking":        {"thinking_delta", "signature_delta"},
	"tool_use":        {"input_json_delta"},
	"server_tool_use": {"input_json_delta"},
	"mcp_tool_use":    {"input_json_delta"},
}

// Block is the state of one content-block index.
type Block struct {
	Index int
	// Kind is content_block.type from content_block_start.
	Kind string
	// Open is true from content_block_start until content_block_stop.
	Open bool
}

// Machine checks one Messages event sequence and records the usage it
// carries. The zero value is not ready; use NewMachine.
//
// Rules (proposal page 10):
//   - exactly one message_start, first among content events;
//   - content_block_start creates an unused index with a kind;
//     content_block_delta must match the kind of an open block;
//     content_block_stop closes an open block once;
//   - one message_delta, only after every block closed;
//   - message_stop only after the message_delta, and it completes the
//     message;
//   - ping and unknown event types leave the state unchanged;
//   - an `error` event fails the message.
//
// A rejected event moves the machine to Failed; it never repairs or skips.
type Machine struct {
	state     State
	failure   error
	messageID string
	blocks    map[int]*Block
	open      int // number of open blocks
	delta     bool
	usage     Usage
}

// NewMachine returns a machine waiting for message_start.
func NewMachine() *Machine {
	return &Machine{blocks: make(map[int]*Block)}
}

// State returns the current state.
func (m *Machine) State() State { return m.state }

// Err returns why the message failed or was canceled, or nil.
func (m *Machine) Err() error { return m.failure }

// MessageID returns message.id from message_start, or "".
func (m *Machine) MessageID() string { return m.messageID }

// Usage returns the usage observed so far.
func (m *Machine) Usage() Usage { return m.usage }

// Fail moves an unfinished message to Failed, for example when the provider
// stream ends early. It does nothing in a final state.
func (m *Machine) Fail(err error) {
	if m.state.Final() {
		return
	}
	m.state, m.failure = Failed, err
}

// Cancel moves an unfinished message to Canceled for cancellation or a
// timeout. It does nothing in a final state.
func (m *Machine) Cancel(err error) {
	if m.state.Final() {
		return
	}
	m.state, m.failure = Canceled, err
}

// wireEvent holds the fields the machine inspects. Pointers tell a missing
// field from a zero value.
type wireEvent struct {
	Type    *string `json:"type"`
	Index   *int    `json:"index"`
	Message *struct {
		ID    string     `json:"id"`
		Usage *wireUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type *string `json:"type"`
	} `json:"content_block"`
	Delta *struct {
		Type *string `json:"type"`
	} `json:"delta"`
	Usage *wireUsage `json:"usage"`
}

// Accept checks ev against the current state and applies it.
//
// It returns nil when the event is accepted. Otherwise the machine is
// Failed and the error wraps ErrProtocol, or ErrErrorEvent for a provider
// error event. Events after a final state are rejected without changing it.
func (m *Machine) Accept(ev Event) error {
	if m.state.Final() {
		return fmt.Errorf("%w: %s event after the message is %s", ErrProtocol, ev.Name, m.state)
	}
	var w wireEvent
	if !isObject(ev.Data) {
		return m.reject("%s event data is not a JSON object", ev.Name)
	}
	if err := json.Unmarshal(ev.Data, &w); err != nil {
		return m.reject("%s event data: %v", ev.Name, err)
	}
	if w.Type == nil || *w.Type != ev.Name {
		return m.reject("event %q data type does not match the event name", ev.Name)
	}

	switch ev.Name {
	case "message_start":
		return m.messageStart(&w)
	case "content_block_start":
		return m.blockStart(&w)
	case "content_block_delta":
		return m.blockDelta(&w)
	case "content_block_stop":
		return m.blockStop(&w)
	case "message_delta":
		return m.messageDelta(&w)
	case "message_stop":
		if m.state != Open || !m.delta {
			return m.reject("message_stop before the terminal message_delta")
		}
		m.state = Completed
		return nil
	case "error":
		err := fmt.Errorf("%w: %s", ErrErrorEvent, truncate(ev.Data, 512))
		m.state, m.failure = Failed, err
		return err
	default:
		// ping and permitted unknown events leave the state unchanged.
		return nil
	}
}

func (m *Machine) messageStart(w *wireEvent) error {
	if m.state != Waiting {
		return m.reject("second message_start")
	}
	if w.Message == nil {
		return m.reject("message_start without message")
	}
	m.state = Open
	m.messageID = w.Message.ID
	if u := w.Message.Usage; u != nil {
		u.start(&m.usage)
	}
	return nil
}

func (m *Machine) blockStart(w *wireEvent) error {
	if m.state != Open {
		return m.reject("content_block_start outside an open message")
	}
	if m.delta {
		return m.reject("content_block_start after message_delta")
	}
	if w.Index == nil || *w.Index < 0 {
		return m.reject("content_block_start without a valid index")
	}
	if w.ContentBlock == nil || w.ContentBlock.Type == nil || *w.ContentBlock.Type == "" {
		return m.reject("content_block_start %d without a content_block type", *w.Index)
	}
	if _, used := m.blocks[*w.Index]; used {
		return m.reject("content_block_start reuses index %d", *w.Index)
	}
	m.blocks[*w.Index] = &Block{Index: *w.Index, Kind: *w.ContentBlock.Type, Open: true}
	m.open++
	return nil
}

func (m *Machine) blockDelta(w *wireEvent) error {
	if m.state != Open {
		return m.reject("content_block_delta outside an open message")
	}
	b, err := m.openBlock(w, "content_block_delta")
	if err != nil {
		return err
	}
	if w.Delta == nil || w.Delta.Type == nil {
		return m.reject("content_block_delta %d without a delta type", b.Index)
	}
	for _, t := range blockDeltas[b.Kind] {
		if t == *w.Delta.Type {
			return nil
		}
	}
	return m.reject("%s delta for %s block %d", *w.Delta.Type, b.Kind, b.Index)
}

func (m *Machine) blockStop(w *wireEvent) error {
	if m.state != Open {
		return m.reject("content_block_stop outside an open message")
	}
	b, err := m.openBlock(w, "content_block_stop")
	if err != nil {
		return err
	}
	b.Open = false
	m.open--
	return nil
}

// openBlock returns the open block the event's index names.
func (m *Machine) openBlock(w *wireEvent, name string) (*Block, error) {
	if w.Index == nil {
		return nil, m.reject("%s without an index", name)
	}
	b := m.blocks[*w.Index]
	switch {
	case b == nil:
		return nil, m.reject("%s for unknown index %d", name, *w.Index)
	case !b.Open:
		return nil, m.reject("%s for closed index %d", name, *w.Index)
	}
	return b, nil
}

func (m *Machine) messageDelta(w *wireEvent) error {
	if m.state != Open {
		return m.reject("message_delta outside an open message")
	}
	if m.delta {
		return m.reject("second message_delta")
	}
	if m.open > 0 {
		return m.reject("message_delta while %d block(s) are open", m.open)
	}
	m.delta = true
	if u := w.Usage; u != nil {
		u.delta(&m.usage)
		if u.OutputTokens != nil {
			m.usage.Final = true
		}
	}
	return nil
}

// reject fails the message with a protocol error.
func (m *Machine) reject(format string, args ...any) error {
	err := fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
	m.state, m.failure = Failed, err
	return err
}

// isObject reports whether data is a JSON object (after leading spaces).
func isObject(data []byte) bool {
	data = bytes.TrimLeft(data, " \t\r\n")
	return len(data) > 0 && data[0] == '{'
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}
