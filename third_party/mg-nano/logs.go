package mgnano

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/LeanFoundry/mg-nano/internal/serving/accounting"
)

// lineWriter writes whole lines under one lock, so process-log and call-log
// lines never interleave.
type lineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// openLog returns the log destination, the process logger and the file to
// close (nil for stdout and stderr).
func openLog(c Log) (*lineWriter, *slog.Logger, *os.File, error) {
	var w io.Writer = os.Stderr
	var f *os.File
	switch c.Output {
	case "stdout":
		w = os.Stdout
	case "file":
		path := c.File
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, nil, nil, err
			}
			path = filepath.Join(home, rest)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, nil, nil, err
		}
		var err error
		if f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err != nil {
			return nil, nil, nil, err
		}
		w = f
	}
	lw := &lineWriter{w: w}
	var level slog.Level
	_ = level.UnmarshalText([]byte(c.Level)) // validated; "" stays info
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewJSONHandler(lw, opts)
	if c.Format == "text" {
		h = slog.NewTextHandler(lw, opts)
	}
	return lw, slog.New(h), f, nil
}

// callSink is the accounting sink: one JSON line per call log, marked
// "log":"call", or nothing when call logs are off. The call log is best
// effort: a record that cannot be encoded is skipped, and a write failure
// drops the records (accounting.Permanent) instead of keeping them queued,
// where they would fill the queue and make the gateway refuse requests.
type callSink struct {
	w   *lineWriter
	log *slog.Logger
	on  bool
}

func (s callSink) Write(_ context.Context, logs []*accounting.CallLog) (int, error) {
	if !s.on {
		return len(logs), nil
	}
	for i, l := range logs {
		b, err := json.Marshal(l)
		if err != nil {
			s.log.Warn("embedded: call log dropped, it cannot be encoded", "request_id", l.RequestID, "err", err)
			continue
		}
		line := []byte(`{"log":"call"`)
		if rest := strings.TrimSpace(string(b[1:])); rest != "}" {
			line = append(line, ',')
			line = append(line, rest...)
		} else {
			line = append(line, '}')
		}
		if _, err := s.w.Write(append(line, '\n')); err != nil {
			return i, accounting.Permanent(err)
		}
	}
	return len(logs), nil
}
