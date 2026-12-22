package sse

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/stream"
)

// WriteEvent writes ev as one server-sent event in a single Write call. A
// named event is written as
//
//	event: <name>
//	data: <json>
//
// A data-only event (ev.DataOnly) is written as
//
//	data: <payload>
//
// which is how Chat Completions chunks and the closing [DONE] are framed. A
// keepalive (ev.Keepalive) is the comment line
//
//	: keepalive
//
// which a client ignores and a proxy counts as traffic.
//
// The data must be one line, so JSON containing line breaks (pretty-printed
// provider output joined from several data lines) is compacted first; JSON
// strings cannot hold raw line breaks, so compacting never changes a value.
func WriteEvent(w io.Writer, ev stream.Event) error {
	if ev.Keepalive {
		_, err := io.WriteString(w, ": keepalive\n\n")
		return err
	}
	if ev.DataOnly {
		if ev.Name != "" {
			return errors.New("sse: data-only event has a name")
		}
	} else if ev.Name == "" || strings.ContainsAny(ev.Name, "\r\n") {
		return errors.New("sse: event name is empty or contains a line break")
	}
	data := ev.Data
	if bytes.ContainsAny(data, "\r\n") {
		var compact bytes.Buffer
		compact.Grow(len(data))
		if err := json.Compact(&compact, data); err != nil {
			return err
		}
		data = compact.Bytes()
	}
	out := make([]byte, 0, len("event: \ndata: \n\n")+len(ev.Name)+len(data))
	if !ev.DataOnly {
		out = append(out, "event: "...)
		out = append(out, ev.Name...)
		out = append(out, '\n')
	}
	out = append(out, "data: "...)
	out = append(out, data...)
	out = append(out, "\n\n"...)
	_, err := w.Write(out)
	return err
}
