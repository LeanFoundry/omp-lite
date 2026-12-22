package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"omp-lite/internal/agent"
)

const (
	defaultKeepRecent = 6
	summaryBanner     = "Compaction summary"
	sourcePrefix      = "Source records: "
)

// CompactOptions controls one compaction pass.
type CompactOptions struct {
	// KeepRecent is the number of most recent non-system messages to retain
	// verbatim. Zero selects the default (6); negative is rejected. The kept
	// part starts at a user message, so it can be shorter, or longer for a
	// turn that does not fit the window.
	KeepRecent int
	// Summarize, when non-nil, produces the summary from the elided transcript
	// text. Nil selects a deterministic local summary that lists every elided
	// record and its source id.
	Summarize func(ctx context.Context, transcript string) (string, error)
}

// CompactResult reports the record counts before and after compaction and the
// summary that replaced the elided history.
type CompactResult struct {
	Before  int
	After   int
	Summary string
}

// Compact elides old history while keeping system context, the most recent
// turns, pending tool state, provider usage records, and a summary that names
// every elided source record. The transcript is rewritten atomically, so resume
// reads exactly the effective context that a live session would have used.
func (s *Session) Compact(ctx context.Context, opts CompactOptions) (CompactResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return CompactResult{}, err
	}
	if opts.KeepRecent < 0 {
		return CompactResult{}, fmt.Errorf("session: compact: negative KeepRecent %d", opts.KeepRecent)
	}
	keep := opts.KeepRecent
	if keep == 0 {
		keep = defaultKeepRecent
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return CompactResult{}, ErrClosed
	}
	path := s.path
	records, err := readTranscript(path)
	s.mu.Unlock()
	if err != nil {
		return CompactResult{}, err
	}
	result := CompactResult{Before: len(records)}
	if len(records) <= 1 {
		result.After = len(records)
		return result, nil
	}

	// Indexes of non-system messages: these are the only turns KeepRecent counts.
	var msgIdx []int
	for i, rec := range records {
		if rec.Type == "message" && rec.Message != nil && rec.Message.Role != agent.RoleSystem {
			msgIdx = append(msgIdx, i)
		}
	}
	// The kept part starts at a user message, as providers require of the first
	// turn after the summary: the oldest one within the window. A turn longer
	// than the window is kept whole from its own start, unless that leaves no
	// earlier message to summarize; then the summary covers it too.
	isUser := func(pos int) bool { return records[msgIdx[pos]].Message.Role == agent.RoleUser }
	start := max(len(msgIdx)-keep, 0)
	cutPos := start
	for cutPos < len(msgIdx) && !isUser(cutPos) {
		cutPos++
	}
	if cutPos == len(msgIdx) {
		for pos := start - 1; pos > 0; pos-- {
			if isUser(pos) {
				cutPos = pos
				break
			}
		}
	}
	cutIndex := len(records)
	if cutPos < len(msgIdx) {
		cutIndex = msgIdx[cutPos]
	}

	_, pendingRecordIDs := pendingToolCalls(records)

	preserve := make(map[string]bool, len(records))
	systemRecord := make(map[string]bool, len(records))
	if records[0].ID != "" {
		preserve[records[0].ID] = true
	}
	for i, rec := range records {
		// An earlier summary is input to the new one, not system context to keep.
		if rec.Type == "message" && rec.Message != nil && rec.Message.Role == agent.RoleSystem && !isSummaryRecord(rec) {
			preserve[rec.ID] = true
			systemRecord[rec.ID] = true
		}
		if i >= cutIndex {
			preserve[rec.ID] = true
		}
		if rec.Type == "event" && rec.Event != nil && rec.Event.Usage != nil {
			preserve[rec.ID] = true
		}
		if pendingRecordIDs[rec.ID] {
			preserve[rec.ID] = true
		}
	}

	var elided []agent.TranscriptRecord
	fresh := false // some elided record is not an earlier summary
	for _, rec := range records {
		if !preserve[rec.ID] {
			elided = append(elided, rec)
			fresh = fresh || !isSummaryRecord(rec)
		}
	}
	if !fresh {
		result.After = len(records)
		return result, nil
	}

	transcript := renderRecords(elided)
	var summary string
	if opts.Summarize != nil {
		summary, err = opts.Summarize(ctx, transcript)
		if err != nil {
			return CompactResult{}, fmt.Errorf("session: compact summary: %w", err)
		}
	} else {
		summary = deterministicSummary(elided)
	}
	if !strings.Contains(summary, sourcePrefix) {
		var ids []string
		for _, rec := range elided {
			ids = append(ids, rec.ID)
		}
		summary = strings.TrimRight(summary, "\n") + "\n\n" + sourcePrefix + strings.Join(ids, ", ")
	}
	if err := ctx.Err(); err != nil {
		return CompactResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return CompactResult{}, ErrClosed
	}
	s.lock.mu.Lock()
	defer s.lock.mu.Unlock()
	// Another append during an LLM summary must not be silently dropped.
	current, err := readTranscript(s.path)
	if err != nil {
		return CompactResult{}, err
	}
	if len(current) != len(records) || current[len(current)-1].ID != records[len(records)-1].ID {
		return CompactResult{}, fmt.Errorf("session: compact: transcript changed during summary")
	}

	now := time.Now().UTC()
	summaryMsg := agent.Message{
		Role: agent.RoleSystem,
		Content: []agent.ContentPart{{
			Type: "text",
			Text: summaryBanner + "\n\n" + summary,
		}},
		Time: now,
	}
	summaryRecord := agent.TranscriptRecord{
		Type:    "message",
		ID:      recordID(s.lock.seq + 1),
		Message: &summaryMsg,
		Time:    now,
	}

	newRecords := make([]agent.TranscriptRecord, 0, len(records))
	newRecords = append(newRecords, records[0])
	for _, rec := range records[1:] {
		if systemRecord[rec.ID] {
			newRecords = append(newRecords, rec)
		}
	}
	newRecords = append(newRecords, summaryRecord)
	for _, rec := range records[1:] {
		if systemRecord[rec.ID] || !preserve[rec.ID] {
			continue
		}
		newRecords = append(newRecords, rec)
	}

	if s.f != nil {
		_ = s.f.Sync()
		if err := s.f.Close(); err != nil {
			s.f = nil
			return CompactResult{}, s.reopenAfterFailure(fmt.Errorf("session: compact: close before rewrite: %w", err))
		}
		s.f = nil
	}
	if err := writeRecordsAtomic(s.path, newRecords); err != nil {
		return CompactResult{}, s.reopenAfterFailure(err)
	}
	s.lock.seq++
	if err := s.reopenLocked(); err != nil {
		return CompactResult{}, err
	}
	result.After = len(newRecords)
	result.Summary = summary
	return result, nil
}

// Context returns the messages that make up the current effective context, in
// transcript order. After compaction it contains the preserved system context,
// the summary, pending tool state, and the retained turns.
func (s *Session) Context() ([]agent.Message, error) {
	records, err := s.Snapshot()
	if err != nil {
		return nil, err
	}
	msgs := make([]agent.Message, 0, len(records))
	for _, rec := range records {
		if rec.Type == "message" && rec.Message != nil {
			msgs = append(msgs, *rec.Message)
		}
	}
	return msgs, nil
}

// reopenAfterFailure reopens the transcript after a failed rewrite and returns
// the rewrite's error, joined with the reopen error when the session stays unwritable.
func (s *Session) reopenAfterFailure(primary error) error {
	if err := s.reopenLocked(); err != nil {
		return errors.Join(primary, err)
	}
	return primary
}

func (s *Session) reopenLocked() error {
	f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
	if err != nil {
		return fmt.Errorf("session: reopen transcript: %w", err)
	}
	s.f = f
	return nil
}

// pendingToolCalls returns model calls with no matching result, plus the record
// ids that hold those calls so compaction can retain their state.
func pendingToolCalls(records []agent.TranscriptRecord) ([]agent.ToolCall, map[string]bool) {
	pending := make(map[string]agent.ToolCall)
	callRecord := make(map[string]string)
	var order []string
	add := func(call *agent.ToolCall, recordID string) {
		if call == nil || call.ID == "" {
			return
		}
		if _, ok := pending[call.ID]; ok {
			return
		}
		pending[call.ID] = *call
		callRecord[call.ID] = recordID
		order = append(order, call.ID)
	}
	complete := func(id string) {
		delete(pending, id)
		delete(callRecord, id)
	}
	for _, rec := range records {
		switch rec.Type {
		case "event":
			if rec.Event != nil && rec.Event.Type == "tool_call" {
				add(rec.Event.ToolCall, rec.ID)
			}
		case "message":
			if rec.Message == nil {
				continue
			}
			for _, part := range rec.Message.Content {
				switch part.Type {
				case "tool_call":
					add(part.ToolCall, rec.ID)
				case "tool_result":
					if part.ToolResult != nil {
						complete(part.ToolResult.ToolCallID)
					}
				}
			}
		}
	}
	calls := make([]agent.ToolCall, 0, len(pending))
	recordIDs := make(map[string]bool, len(pending))
	for _, id := range order {
		call, ok := pending[id]
		if !ok {
			continue
		}
		calls = append(calls, call)
		recordIDs[callRecord[id]] = true
	}
	return calls, recordIDs
}

func deterministicSummary(elided []agent.TranscriptRecord) string {
	var b strings.Builder
	msgCount := 0
	for _, rec := range elided {
		if rec.Type == "message" {
			msgCount++
		}
	}
	fmt.Fprintf(&b, "Compacted %d earlier transcript records (%d messages) into this summary.\n", len(elided), msgCount)
	for _, rec := range elided {
		b.WriteString("- ")
		b.WriteString(rec.ID)
		b.WriteString(" ")
		b.WriteString(describeRecord(rec))
		b.WriteByte('\n')
	}
	return b.String()
}

func renderRecords(records []agent.TranscriptRecord) string {
	var b strings.Builder
	for _, rec := range records {
		b.WriteString("[")
		b.WriteString(rec.ID)
		b.WriteString("] ")
		b.WriteString(describeRecord(rec))
		b.WriteByte('\n')
	}
	return b.String()
}

func describeRecord(rec agent.TranscriptRecord) string {
	switch rec.Type {
	case "message":
		if rec.Message == nil {
			return "message (empty)"
		}
		var b strings.Builder
		b.WriteString("message role=")
		b.WriteString(string(rec.Message.Role))
		for _, part := range rec.Message.Content {
			switch part.Type {
			case "text":
				limit := 500
				if isSummaryRecord(rec) {
					limit = len(part.Text) // an earlier summary folds in whole
				}
				b.WriteString(" text=")
				b.WriteString(clip(part.Text, limit))
			case "thinking":
				b.WriteString(" thinking=")
				b.WriteString(clip(part.Text, 200))
			case "image":
				b.WriteString(" image=")
				b.WriteString(part.MediaType)
			case "tool_call":
				if part.ToolCall != nil {
					fmt.Fprintf(&b, " tool_call=%s(%s)", part.ToolCall.Name, clip(part.ToolCall.Arguments, 200))
				}
			case "tool_result":
				if part.ToolResult != nil {
					fmt.Fprintf(&b, " tool_result=%s error=%t content=%s",
						part.ToolResult.ToolCallID, part.ToolResult.IsError, clip(part.ToolResult.Content, 200))
				}
			}
		}
		return b.String()
	case "event":
		if rec.Event == nil {
			return "event (empty)"
		}
		switch rec.Event.Type {
		case "usage":
			if rec.Event.Usage != nil {
				u := rec.Event.Usage
				return fmt.Sprintf("event usage input=%d output=%d cacheRead=%d cacheWrite=%d",
					u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheWriteTokens)
			}
			return "event usage"
		case "error":
			return "event error=" + clip(rec.Event.Error, 300)
		case "tool_call":
			if rec.Event.ToolCall != nil {
				return fmt.Sprintf("event tool_call=%s(%s)", rec.Event.ToolCall.Name, clip(rec.Event.ToolCall.Arguments, 200))
			}
			return "event tool_call"
		default:
			return "event " + rec.Event.Type + " " + clip(rec.Event.Delta, 300)
		}
	case "header":
		return "header"
	default:
		return rec.Type
	}
}

// isSummaryRecord reports whether rec is a summary written by Compact.
func isSummaryRecord(rec agent.TranscriptRecord) bool {
	m := rec.Message
	return rec.Type == "message" && m != nil && m.Role == agent.RoleSystem &&
		len(m.Content) > 0 && m.Content[0].Type == "text" && strings.HasPrefix(m.Content[0].Text, summaryBanner+"\n\n")
}

func clip(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

// writeRecordsAtomic stages a complete transcript beside path, flushes it, and
// renames it into place so readers see either the old or the new file.
func writeRecordsAtomic(path string, records []agent.TranscriptRecord) error {
	tmp := path + ".tmp-" + randomHex(6)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, sessionFilePerm)
	if err != nil {
		return fmt.Errorf("session: compact: stage transcript: %w", err)
	}
	w := bufio.NewWriterSize(f, 64*1024)
	writeErr := error(nil)
	for _, rec := range records {
		line, err := json.Marshal(rec)
		if err != nil {
			writeErr = err
			break
		}
		if _, err := w.Write(line); err != nil {
			writeErr = err
			break
		}
		if err := w.WriteByte('\n'); err != nil {
			writeErr = err
			break
		}
	}
	if writeErr == nil {
		writeErr = w.Flush()
	}
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := f.Close(); err != nil && writeErr == nil {
		writeErr = err
	}
	if writeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("session: compact: write transcript: %w", writeErr)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("session: compact: publish transcript: %w", err)
	}
	syncDir(filepath.Dir(path))
	return nil
}

// syncDir flushes a directory entry so a rename survives a crash. It is best
// effort: the rename has already happened, and some platforms cannot sync a
// directory.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
