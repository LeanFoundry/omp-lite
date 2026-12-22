// Package provider replays the M0 provider SSE fixtures through the same
// state machines the native provider transports use. It only performs local
// requests against throwaway servers; no live gateway is called.
package provider

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// Frame is one dispatched server-sent event. Data joins repeated `data:`
// lines with newlines, as the SSE specification requires.
type Frame struct {
	Event string
	Data  string
}

// ReadFrame reads one SSE frame. A frame ends at a blank line. io.EOF is
// returned only when no frame was pending; a final frame without its blank
// terminator is still delivered once. Any other read error is returned at
// once and drops the pending partial frame.
func ReadFrame(r *bufio.Reader) (Frame, error) {
	var frame Frame
	var data []string
	sawField := false
	for {
		line, err := r.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			// A transport error cuts the frame short: report it rather than
			// deliver the fragment.
			return Frame{}, err
		}
		atEOF := err != nil
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if sawField {
				frame.Data = strings.Join(data, "\n")
				return frame, nil
			}
			if atEOF {
				return Frame{}, io.EOF
			}
			continue
		}
		sawField = true
		switch {
		case strings.HasPrefix(line, "event:"):
			frame.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			data = append(data, value)
		case strings.HasPrefix(line, ":"):
			// SSE comment/keepalive.
		default:
			// Unknown field: ignore its value but keep the frame alive.
		}
		if atEOF {
			if len(data) > 0 {
				frame.Data = strings.Join(data, "\n")
				return frame, nil
			}
			return Frame{}, io.EOF
		}
	}
}
