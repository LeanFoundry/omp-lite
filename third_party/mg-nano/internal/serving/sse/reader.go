// Package sse reads and writes server-sent events (proposal page 10, "Parse
// event boundaries").
//
// Network reads never define event boundaries: a read may end inside a line,
// inside a UTF-8 sequence or between the CR and LF of a line ending, and one
// read may hold several events. The Reader keeps the unfinished part of the
// current event between reads, bounded by a per-event byte limit, so a
// provider cannot make it buffer without end.
package sse

import (
	"bytes"
	"errors"
	"io"
	"unicode/utf8"
)

// ErrEventTooLarge is returned when one event, counted as the bytes of its
// lines and line endings as received, exceeds the Reader's limit.
var ErrEventTooLarge = errors.New("sse: event exceeds the byte limit")

// ErrInvalidUTF8 is returned when a complete line is not valid UTF-8. A
// sequence split across reads is complete once its last byte arrives, so it
// never causes this error by itself.
var ErrInvalidUTF8 = errors.New("sse: line is not valid UTF-8")

// Event is one dispatched server-sent event.
type Event struct {
	// Name is the value of the last "event:" field, or "" when the event
	// had none (the SSE default type "message" is left to the caller).
	Name string
	// Data is the "data:" field values joined with "\n". It is a fresh
	// slice owned by the caller.
	Data []byte
}

// readSize is the size of one read from the underlying reader.
const readSize = 32 << 10

// Reader parses server-sent events from an io.Reader.
//
// It accepts LF, CRLF and CR line endings, including a CR at the end of one
// read followed by LF at the start of the next, multi-line data, comment
// lines and several events per read. A leading byte order mark is skipped.
// Fields other than "event" and "data" (id, retry and unknown names) are
// ignored, as are events without data, as the SSE specification requires.
type Reader struct {
	r   io.Reader
	max int

	buf        []byte // bytes read but not yet parsed are buf[start:end]
	start, end int

	line       []byte // an unfinished line carried across reads
	skipLF     bool   // the previous line ended with CR; drop one LF
	eventBytes int    // bytes of the current event's complete lines
	bomChecked bool

	name    string
	data    []byte
	hasData bool

	err error // sticky error
}

// NewReader returns a Reader that fails with ErrEventTooLarge once one event
// is longer than maxEventBytes. maxEventBytes must be positive.
func NewReader(r io.Reader, maxEventBytes int) *Reader {
	if maxEventBytes <= 0 {
		panic("sse: maxEventBytes must be positive")
	}
	return &Reader{r: r, max: maxEventBytes, buf: make([]byte, readSize)}
}

// Next returns the next event.
//
// It returns io.EOF when the input ends at an event boundary (no unfinished
// line and no undispatched data) and io.ErrUnexpectedEOF when it ends inside
// an event. An underlying io.ErrUnexpectedEOF (a chunked or sized body cut
// short) counts as the end of the input too, so a provider that drops the
// connection after its last event ends the stream quietly; the event
// machine decides whether the message was complete.
// Any other error comes from the underlying reader or is ErrEventTooLarge
// or ErrInvalidUTF8. Errors are sticky.
func (p *Reader) Next() (Event, error) {
	if p.err != nil {
		return Event{}, p.err
	}
	for {
		ev, ok, err := p.parseBuffered()
		if err != nil {
			p.err = err
			return Event{}, err
		}
		if ok {
			return ev, nil
		}
		if err := p.fill(); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = p.endOfInput()
			}
			p.err = err
			return Event{}, err
		}
	}
}

// fill reads more bytes into the empty buffer.
func (p *Reader) fill() error {
	p.start, p.end = 0, 0
	for {
		n, err := p.r.Read(p.buf)
		if n > 0 {
			p.end = n
			return nil
		}
		if err != nil {
			return err
		}
		// A reader may return 0, nil; read again.
	}
}

// endOfInput decides between a clean and a truncated end.
func (p *Reader) endOfInput() error {
	if len(p.line) > 0 || p.hasData || p.name != "" {
		return io.ErrUnexpectedEOF
	}
	return io.EOF
}

// parseBuffered consumes complete lines from the buffer until an event is
// dispatched or the buffer is empty. The unfinished tail moves to p.line.
func (p *Reader) parseBuffered() (Event, bool, error) {
	for p.start < p.end {
		if p.skipLF {
			p.skipLF = false
			if p.buf[p.start] == '\n' {
				p.start++
				continue
			}
		}
		chunk := p.buf[p.start:p.end]
		i := bytes.IndexAny(chunk, "\r\n")
		if i < 0 {
			if p.eventBytes+len(p.line)+len(chunk) > p.max {
				return Event{}, false, ErrEventTooLarge
			}
			p.line = append(p.line, chunk...)
			p.start = p.end
			return Event{}, false, nil
		}
		if chunk[i] == '\r' {
			p.skipLF = true
		}
		var line []byte
		if len(p.line) > 0 {
			p.line = append(p.line, chunk[:i]...)
			line = p.line
		} else {
			line = chunk[:i]
		}
		p.start += i + 1
		// The line and its one-byte terminator count toward the event; a
		// CRLF's LF is skipped without counting, so the limit does not
		// depend on the line-ending style.
		p.eventBytes += len(line) + 1
		if p.eventBytes > p.max {
			return Event{}, false, ErrEventTooLarge
		}
		ev, ok, err := p.processLine(line)
		p.line = p.line[:0]
		if err != nil || ok {
			return ev, ok, err
		}
	}
	return Event{}, false, nil
}

// processLine applies one complete line. It reports an event when the line
// is blank and data was collected.
func (p *Reader) processLine(line []byte) (Event, bool, error) {
	if !p.bomChecked {
		p.bomChecked = true
		line = bytes.TrimPrefix(line, []byte("\uFEFF"))
	}
	if !utf8.Valid(line) {
		return Event{}, false, ErrInvalidUTF8
	}
	if len(line) == 0 {
		return p.dispatch()
	}
	if line[0] == ':' {
		return Event{}, false, nil // comment
	}
	field, value := line, []byte(nil)
	if i := bytes.IndexByte(line, ':'); i >= 0 {
		field, value = line[:i], line[i+1:]
		value = bytes.TrimPrefix(value, []byte(" "))
	}
	switch string(field) {
	case "event":
		p.name = string(value)
	case "data":
		if p.hasData {
			p.data = append(p.data, '\n')
		}
		p.data = append(p.data, value...)
		p.hasData = true
	}
	return Event{}, false, nil
}

// dispatch ends the current event at a blank line.
func (p *Reader) dispatch() (Event, bool, error) {
	ev := Event{Name: p.name, Data: bytes.Clone(p.data)}
	ok := p.hasData
	p.name, p.data, p.hasData, p.eventBytes = "", p.data[:0], false, 0
	if ok && ev.Data == nil {
		ev.Data = []byte{}
	}
	return ev, ok, nil
}
