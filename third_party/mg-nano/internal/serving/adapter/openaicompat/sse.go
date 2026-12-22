package openaicompat

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// SSEEvent is one dispatched server-sent event.
type SSEEvent struct {
	// Event is the value of the last `event:` field, or "".
	Event string
	// Data holds the `data:` lines joined with "\n".
	Data []byte
	// Keepalive marks an event that a source other than a byte stream
	// produced to say the stream is alive; it has no data.
	Keepalive bool
}

// ErrSSETooLarge reports an event larger than the reader's limit.
var ErrSSETooLarge = errors.New("server-sent event exceeds the size limit")

// SSEReader parses a server-sent-events stream following the WHATWG
// rules: lines end with CR, LF or CRLF (also when CR and LF arrive in
// different reads), a blank line dispatches the event, lines starting
// with ':' are comments, one space after the field colon is removed, and
// several data lines are joined with "\n". An event without data lines is
// not dispatched.
type SSEReader struct {
	r     io.Reader
	max   int
	buf   []byte
	start int
	end   int
	// skipLF is set after a CR so that a following LF, possibly in the
	// next read, is treated as part of the same line ending.
	skipLF bool
	eof    bool
	line   []byte

	event   string
	data    []byte
	hasData bool
	// pending is true when lines of an unfinished event were read.
	pending bool
}

// NewSSEReader returns a reader for r. maxEvent limits the bytes of one
// event (all its lines together); a value <= 0 means 4 MiB.
func NewSSEReader(r io.Reader, maxEvent int) *SSEReader {
	if maxEvent <= 0 {
		maxEvent = 4 << 20
	}
	return &SSEReader{r: r, max: maxEvent, buf: make([]byte, 32<<10)}
}

// Next returns the next event. It returns io.EOF when the stream ended
// cleanly between events and io.ErrUnexpectedEOF when it ended inside an
// event. Read errors from the underlying reader are returned unchanged.
func (s *SSEReader) Next() (SSEEvent, error) {
	for {
		line, err := s.readLine()
		if err != nil {
			if err == io.EOF && (s.pending || len(s.line) > 0) {
				return SSEEvent{}, io.ErrUnexpectedEOF
			}
			return SSEEvent{}, err
		}
		if len(line) == 0 {
			if s.hasData {
				ev := SSEEvent{Event: s.event, Data: s.data}
				s.event, s.data, s.hasData, s.pending = "", nil, false, false
				return ev, nil
			}
			s.event, s.pending = "", false
			continue
		}
		s.pending = true
		if line[0] == ':' {
			continue
		}
		name, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			name, value = line[:i], line[i+1:]
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
		}
		switch string(name) {
		case "event":
			s.event = string(value)
		case "data":
			if len(s.data)+len(value)+1 > s.max {
				return SSEEvent{}, fmt.Errorf("%w (%d bytes)", ErrSSETooLarge, s.max)
			}
			if s.hasData {
				s.data = append(s.data, '\n')
			}
			s.data = append(s.data, value...)
			s.hasData = true
		}
	}
}

// readLine returns the next line without its line ending. The returned
// slice is valid until the next call.
func (s *SSEReader) readLine() ([]byte, error) {
	s.line = s.line[:0]
	for {
		if s.start == s.end {
			if s.eof {
				return nil, io.EOF
			}
			n, err := s.r.Read(s.buf)
			s.start, s.end = 0, n
			if err == io.EOF {
				s.eof = true
			} else if err != nil {
				return nil, err
			}
			continue
		}
		chunk := s.buf[s.start:s.end]
		if s.skipLF {
			s.skipLF = false
			if chunk[0] == '\n' {
				s.start++
				continue
			}
		}
		i := bytes.IndexAny(chunk, "\r\n")
		if i < 0 {
			if len(s.line)+len(chunk) > s.max {
				return nil, fmt.Errorf("%w (%d bytes)", ErrSSETooLarge, s.max)
			}
			s.line = append(s.line, chunk...)
			s.start = s.end
			continue
		}
		if len(s.line)+i > s.max {
			return nil, fmt.Errorf("%w (%d bytes)", ErrSSETooLarge, s.max)
		}
		s.line = append(s.line, chunk[:i]...)
		s.skipLF = chunk[i] == '\r'
		s.start += i + 1
		return s.line, nil
	}
}
