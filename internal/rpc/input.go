package rpc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// ReadCommands reads newline-delimited JSON from r until EOF (rpc-input.ts
// readRpcInputFrames). onFrame gets each non-blank JSON value; onParseError
// gets the text of a line that is not UTF-8, is not JSON, or is over the
// 64 MiB cap, and reading continues. A line over the cap is reported once and
// skipped, so memory never holds more than the cap.
func ReadCommands(r io.Reader, onFrame func(json.RawMessage), onParseError func(string)) error {
	return readCommands(r, MaxReassembledBytes, func(raw []byte) { onFrame(raw) }, onParseError)
}

func readCommands(r io.Reader, maxRecord int, onFrame func([]byte), onParseError func(string)) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	var record []byte
	overflowed := false
	for {
		chunk, err := reader.ReadSlice('\n')
		complete := err == nil
		if err != nil && err != bufio.ErrBufferFull && err != io.EOF {
			return err
		}
		body := chunk
		if complete {
			body = chunk[:len(chunk)-1]
		}
		if !overflowed {
			if len(record)+len(body) > maxRecord {
				overflowed, record = true, nil
				onParseError(fmt.Sprintf("Failed to parse command: line is over the %d-byte cap", maxRecord))
			} else {
				record = append(record, body...)
			}
		}
		if complete || err == io.EOF {
			if !overflowed {
				parseRecord(record, onFrame, onParseError)
			}
			record, overflowed = nil, false
			if !complete {
				return nil
			}
		}
	}
}

func parseRecord(record []byte, onFrame func([]byte), onParseError func(string)) {
	if !utf8.Valid(record) {
		onParseError("Failed to parse command: line is not valid UTF-8")
		return
	}
	text := bytes.TrimSpace(record)
	if len(text) == 0 {
		return
	}
	if !json.Valid(text) {
		var probe any
		message := "invalid JSON"
		if err := json.Unmarshal(text, &probe); err != nil {
			message = err.Error()
		}
		onParseError("Failed to parse command: " + message)
		return
	}
	onFrame(text)
}
