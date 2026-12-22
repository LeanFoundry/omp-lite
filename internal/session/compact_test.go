package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/agent"
)

func appendMessageID(t *testing.T, s *Session, msg agent.Message) string {
	t.Helper()
	if err := s.AppendMessage(msg); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	recs, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return recs[len(recs)-1].ID
}

func appendEventID(t *testing.T, s *Session, ev agent.StreamEvent) string {
	t.Helper()
	if err := s.AppendEvent(ev); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}
	recs, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return recs[len(recs)-1].ID
}

func TestCompactPreservesSystemTurnsToolStateAndUsage(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	ctx := context.Background()

	systemID := appendMessageID(t, s, textMessage(agent.RoleSystem, "SYSTEM RULES v1"))
	u1 := agent.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 5, CacheWriteTokens: 7}
	appendEventID(t, s, agent.StreamEvent{Type: "usage", Usage: &u1})
	earlyUserID := appendMessageID(t, s, textMessage(agent.RoleUser, "early question that must be summarized"))
	pendingCallID := appendMessageID(t, s, toolCallMessage("pending-call", "bash", `{"command":"sleep 10"}`))
	for i := range 10 {
		appendMessageID(t, s, textMessage(agent.RoleUser, fmt.Sprintf("turn %d question", i)))
		appendMessageID(t, s, textMessage(agent.RoleAssistant, fmt.Sprintf("turn %d answer", i)))
	}
	u2 := agent.Usage{InputTokens: 40, OutputTokens: 9}
	appendEventID(t, s, agent.StreamEvent{Type: "usage", Usage: &u2})

	beforeUsage, err := s.Usage()
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	wantUsage := UsageTotals{
		Calls: 2, InputTokens: 140, OutputTokens: 29, CacheReadTokens: 5, CacheWriteTokens: 7,
	}
	if beforeUsage != wantUsage {
		t.Fatalf("usage before = %+v, want %+v", beforeUsage, wantUsage)
	}
	before, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var lastFour []string
	for _, rec := range before {
		if rec.Type == "message" && rec.Message != nil && rec.Message.Role != agent.RoleSystem {
			lastFour = append(lastFour, rec.ID)
		}
	}
	lastFour = lastFour[len(lastFour)-4:]

	res, err := s.Compact(ctx, CompactOptions{KeepRecent: 4})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res.Before != len(before) {
		t.Fatalf("result.Before = %d, want %d", res.Before, len(before))
	}
	if res.After >= res.Before || res.After <= 0 {
		t.Fatalf("result.After = %d, before = %d", res.After, res.Before)
	}
	if res.Summary == "" || !strings.Contains(res.Summary, earlyUserID) {
		t.Fatalf("summary does not name the elided source record %s: %q", earlyUserID, res.Summary)
	}
	if !strings.Contains(res.Summary, sourcePrefix) {
		t.Fatalf("summary has no source list: %q", res.Summary)
	}

	after, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after compact: %v", err)
	}
	if len(after) != res.After {
		t.Fatalf("snapshot has %d records, result says %d", len(after), res.After)
	}
	if after[0].Type != "header" || after[0].Header == nil || after[0].Header.ID != s.Header().ID {
		t.Fatalf("compacted transcript lost its header: %+v", after[0])
	}

	var (
		haveSystem, haveSummary, havePending bool
		seenSystem, seenPending              string
		seenUser                             []string
	)
	for _, rec := range after {
		if rec.Type != "message" || rec.Message == nil {
			continue
		}
		if rec.Message.Role == agent.RoleSystem {
			text := rec.Message.Content[0].Text
			if strings.Contains(text, "SYSTEM RULES v1") {
				haveSystem = true
				seenSystem = rec.ID
			}
			if strings.Contains(text, summaryBanner) && strings.Contains(text, earlyUserID) {
				haveSummary = true
			}
			continue
		}
		seenUser = append(seenUser, rec.ID)
		for _, part := range rec.Message.Content {
			if part.ToolCall != nil && part.ToolCall.ID == "pending-call" {
				havePending = true
				seenPending = rec.ID
			}
		}
	}
	if !haveSystem || seenSystem != systemID {
		t.Fatalf("system context was not preserved: id %q, want %q", seenSystem, systemID)
	}
	if !haveSummary {
		t.Fatal("compaction summary record is missing or lacks source ids")
	}
	if !havePending || seenPending != pendingCallID {
		t.Fatalf("pending tool call state was not preserved: id %q, want %q", seenPending, pendingCallID)
	}
	if len(seenUser) < 4 || strings.Join(seenUser[len(seenUser)-4:], ",") != strings.Join(lastFour, ",") {
		t.Fatalf("recent turns = %v, want suffix %v", seenUser, lastFour)
	}

	afterUsage, err := s.Usage()
	if err != nil {
		t.Fatalf("Usage after: %v", err)
	}
	if afterUsage != beforeUsage {
		t.Fatalf("usage after compaction = %+v, want %+v", afterUsage, beforeUsage)
	}

	msgs, err := s.Context()
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	if len(msgs) < 2 || msgs[0].Role != agent.RoleSystem || !strings.Contains(msgs[0].Content[0].Text, "SYSTEM RULES v1") {
		t.Fatalf("context does not start with system context: %+v", msgs)
	}
	if msgs[1].Role != agent.RoleSystem || !strings.Contains(msgs[1].Content[0].Text, summaryBanner) {
		t.Fatalf("second context message is not the summary: %+v", msgs[1])
	}

	// Resume reconstructs exactly the compacted effective context.
	compactedJSON := recordsJSON(t, after)
	contextJSON := messagesJSON(t, msgs)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened, err := Open(s.Dir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reopened.Close()
	resumed, err := reopened.Snapshot()
	if err != nil {
		t.Fatalf("resumed Snapshot: %v", err)
	}
	if recordsJSON(t, resumed) != compactedJSON {
		t.Fatal("resume after compaction changed the transcript")
	}
	resumedMsgs, err := reopened.Context()
	if err != nil {
		t.Fatalf("resumed Context: %v", err)
	}
	if messagesJSON(t, resumedMsgs) != contextJSON {
		t.Fatal("resume after compaction changed the effective context")
	}

	// A writer can continue after compaction without reusing a record id.
	appendMessageID(t, reopened, textMessage(agent.RoleUser, "after compact"))
	final, err := reopened.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	seen := make(map[string]bool, len(final))
	for _, rec := range final {
		if seen[rec.ID] {
			t.Fatalf("duplicate record id after post-compaction append: %q", rec.ID)
		}
		seen[rec.ID] = true
	}
}

func messagesJSON(t *testing.T, msgs []agent.Message) string {
	t.Helper()
	data, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal messages: %v", err)
	}
	return string(data)
}

func TestCompactCustomSummaryAndFailure(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	for i := range 8 {
		appendMessageID(t, s, textMessage(agent.RoleUser, fmt.Sprintf("question %d", i)))
		appendMessageID(t, s, textMessage(agent.RoleAssistant, fmt.Sprintf("answer %d", i)))
	}
	before, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	elidedID := before[1].ID

	type ctxKey string
	var gotTranscript string
	called := false
	ctx := context.WithValue(context.Background(), ctxKey("k"), "v")
	res, err := s.Compact(ctx, CompactOptions{
		KeepRecent: 2,
		Summarize: func(c context.Context, transcript string) (string, error) {
			called = true
			if c.Value(ctxKey("k")) != "v" {
				t.Error("summary context was not propagated")
			}
			gotTranscript = transcript
			return "CUSTOM SUMMARY", nil
		},
	})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if !called {
		t.Fatal("Summarize was not called")
	}
	if !strings.Contains(gotTranscript, "question 0") || !strings.Contains(gotTranscript, elidedID) {
		t.Fatalf("summary input lacks elided content: %q", gotTranscript)
	}
	if !strings.Contains(res.Summary, "CUSTOM SUMMARY") || !strings.Contains(res.Summary, elidedID) {
		t.Fatalf("result summary = %q", res.Summary)
	}

	// A failed summary leaves the transcript untouched.
	beforeFailure, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	boom := errors.New("summary backend down")
	if _, err := s.Compact(context.Background(), CompactOptions{
		KeepRecent: 1,
		Summarize:  func(context.Context, string) (string, error) { return "", boom },
	}); !errors.Is(err, boom) {
		t.Fatalf("Compact error = %v, want %v", err, boom)
	}
	afterFailure, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if recordsJSON(t, afterFailure) != recordsJSON(t, beforeFailure) {
		t.Fatal("failed compaction modified the transcript")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Compact(canceled, CompactOptions{KeepRecent: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Compact canceled error = %v, want context.Canceled", err)
	}
	if _, err := s.Compact(context.Background(), CompactOptions{KeepRecent: -1}); err == nil {
		t.Fatal("Compact accepted a negative KeepRecent")
	}
}

func TestCompactNoOpWhenNothingElapses(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	appendMessageID(t, s, textMessage(agent.RoleUser, "one"))
	appendMessageID(t, s, textMessage(agent.RoleAssistant, "two"))
	before, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	res, err := s.Compact(context.Background(), CompactOptions{KeepRecent: 10})
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if res.Before != len(before) || res.After != len(before) || res.Summary != "" {
		t.Fatalf("no-op compact = %+v, before %d", res, len(before))
	}
	after, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if recordsJSON(t, after) != recordsJSON(t, before) {
		t.Fatal("no-op compaction rewrote the transcript")
	}
}

// Each compaction folds the earlier summary into the new one, so the context
// keeps one summary and the system rules.
func TestCompactFoldsEarlierSummaries(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	ctx := context.Background()
	appendMessageID(t, s, textMessage(agent.RoleSystem, "SYSTEM RULES v1"))
	for round := range 3 {
		for i := range 4 {
			appendMessageID(t, s, textMessage(agent.RoleUser, fmt.Sprintf("round %d turn %d", round, i)))
		}
		var seen string
		res, err := s.Compact(ctx, CompactOptions{KeepRecent: 2, Summarize: func(_ context.Context, transcript string) (string, error) {
			seen = transcript
			return fmt.Sprintf("summary %d", round), nil
		}})
		if err != nil {
			t.Fatalf("Compact round %d: %v", round, err)
		}
		if round > 0 && !strings.Contains(seen, fmt.Sprintf("summary %d", round-1)) {
			t.Errorf("round %d: earlier summary missing from the summarized input: %q", round, seen)
		}
		if res.Summary == "" {
			t.Fatalf("round %d: no summary written", round)
		}
	}
	msgs, err := s.Context()
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	var summaries, rules int
	for _, m := range msgs {
		switch {
		case m.Role == agent.RoleSystem && strings.HasPrefix(m.Content[0].Text, summaryBanner):
			summaries++
		case m.Role == agent.RoleSystem && m.Content[0].Text == "SYSTEM RULES v1":
			rules++
		}
	}
	if summaries != 1 || rules != 1 {
		t.Fatalf("context has %d summaries and %d system rules, want 1 and 1: %s", summaries, rules, messagesJSON(t, msgs))
	}
}

func TestUsageUsesProviderReportsOnly(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	appendMessageID(t, s, textMessage(agent.RoleUser, strings.Repeat("long prompt with no tokenizer ", 500)))
	appendMessageID(t, s, textMessage(agent.RoleAssistant, strings.Repeat("long answer ", 500)))

	totals, err := s.Usage()
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if totals != (UsageTotals{}) {
		t.Fatalf("usage without provider reports = %+v, want zero", totals)
	}

	events := []agent.Usage{
		{InputTokens: 1000, OutputTokens: 250},
		{InputTokens: 500, OutputTokens: 25, CacheReadTokens: 400, CacheWriteTokens: 60},
	}
	for i := range events {
		appendEventID(t, s, agent.StreamEvent{Type: "usage", Usage: &events[i]})
	}
	// A done event that echoes usage must not be counted twice.
	echo := agent.Usage{InputTokens: 9999, OutputTokens: 9999}
	appendEventID(t, s, agent.StreamEvent{Type: "done", Usage: &echo})
	totals, err = s.Usage()
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	want := UsageTotals{
		Calls: 2, InputTokens: 1500, OutputTokens: 275, CacheReadTokens: 400, CacheWriteTokens: 60,
	}
	if totals != want {
		t.Fatalf("usage = %+v, want %+v", totals, want)
	}
	if totals.TotalTokens() != 2235 {
		t.Fatalf("TotalTokens = %d, want 2235", totals.TotalTokens())
	}
}

func TestCompactKeepsTheCallOfARetainedToolResult(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	appendMessageID(t, s, textMessage(agent.RoleUser, "old question"))
	appendMessageID(t, s, textMessage(agent.RoleAssistant, "old answer"))
	appendMessageID(t, s, textMessage(agent.RoleUser, "run both"))
	callID := appendMessageID(t, s, agent.Message{
		Role: agent.RoleAssistant,
		Content: []agent.ContentPart{
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c1", Name: "bash", Arguments: "{}"}},
			{Type: "tool_call", ToolCall: &agent.ToolCall{ID: "c2", Name: "bash", Arguments: "{}"}},
		},
	})
	appendMessageID(t, s, toolResultMessage("c1", "one"))
	appendMessageID(t, s, toolResultMessage("c2", "two"))
	appendMessageID(t, s, textMessage(agent.RoleAssistant, "done"))

	// Keeping 3 would start the window at the first tool result.
	if _, err := s.Compact(context.Background(), CompactOptions{KeepRecent: 3}); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	after, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	called := false
	for _, rec := range after {
		if rec.ID == callID {
			called = true
		}
	}
	if !called {
		t.Fatalf("the tool_call record %s was elided but its results were kept", callID)
	}
}

func TestFailedRewriteReportsAFailedReopen(t *testing.T) {
	primary := errors.New("session: compact: stage transcript: disk full")
	s := &Session{path: t.TempDir()} // a directory cannot be reopened for appending
	err := s.reopenAfterFailure(primary)
	if !errors.Is(err, primary) || !strings.Contains(err.Error(), "reopen transcript") {
		t.Fatalf("error %v lacks the reopen failure", err)
	}
	if s.f != nil {
		t.Fatal("transcript marked open after a failed reopen")
	}
	file := filepath.Join(t.TempDir(), "x.jsonl")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	healthy := &Session{path: file}
	if got := healthy.reopenAfterFailure(primary); got != primary {
		t.Fatalf("error %v changed with no reopen failure", got)
	}
	healthy.f.Close()
}

// The summary is system context, so the first kept message is the first turn a
// provider sees: it has to be the user's.
func TestCompactKeptPartStartsAtAUserMessage(t *testing.T) {
	turn := func(prompt string, rounds int) []agent.Message {
		out := []agent.Message{textMessage(agent.RoleUser, prompt)}
		for i := range rounds {
			id := fmt.Sprintf("%s-%d", prompt, i)
			out = append(out, toolCallMessage(id, "bash", "{}"), toolResultMessage(id, "out"))
		}
		return append(out, textMessage(agent.RoleAssistant, prompt+" answered"))
	}
	for _, tc := range []struct {
		name     string
		messages []agent.Message
		keep     int
		want     string // first kept message and how many are kept
	}{
		{"the next user message in the window", append(append(turn("one", 0), turn("two", 0)...), turn("three", 0)...), 3, "three 2"},
		{"a turn longer than the window is kept whole", append(turn("one", 0), turn("two", 4)...), 6, "two 10"},
		{"a lone turn longer than the window is summarized", turn("one", 4), 6, " 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolatedHome(t)
			s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
			for _, msg := range tc.messages {
				appendMessageID(t, s, msg)
			}
			if _, err := s.Compact(context.Background(), CompactOptions{KeepRecent: tc.keep}); err != nil {
				t.Fatalf("Compact: %v", err)
			}
			records, err := s.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			first, kept := "", 0
			for _, rec := range records {
				if rec.Message == nil || rec.Message.Role == agent.RoleSystem {
					continue
				}
				if kept == 0 {
					first = string(rec.Message.Role) + " " + rec.Message.Content[0].Text
				}
				kept++
			}
			got := fmt.Sprintf("%s %d", strings.TrimPrefix(first, "user "), kept)
			if got != tc.want {
				t.Fatalf("kept = %q, want %q", got, tc.want)
			}
		})
	}
}
