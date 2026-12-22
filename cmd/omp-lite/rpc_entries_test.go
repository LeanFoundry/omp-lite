package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/session"
)

// After a compaction get_entries pairs every entry with its own message, and
// the summary carries no banner.
func TestRPCEntriesPairWithMessagesAfterCompaction(t *testing.T) {
	newFakeModel(t, pong)
	a, _, closeApp, code := newApp(context.Background(), appOptions{lineMode: true, modelOverride: "acme/plain", noSession: true}, strings.NewReader(""), io.Discard, io.Discard)
	if code != 0 {
		t.Fatalf("newApp exit %d", code)
	}
	t.Cleanup(closeApp)
	if _, _, err := a.resumeSession(""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		for _, role := range []agent.Role{agent.RoleUser, agent.RoleAssistant} {
			msg := agent.Message{Role: role, Content: []agent.ContentPart{{Type: "text", Text: fmt.Sprintf("%s %d", role, i)}}, Time: time.Now()}
			if err := a.sess.AppendMessage(msg); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := a.sess.Compact(context.Background(), session.CompactOptions{KeepRecent: 2}); err != nil {
		t.Fatal(err)
	}
	b := &rpcBackend{a: a}
	msgs, err := b.Messages()
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Entries("", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != len(msgs) {
		t.Fatalf("%d entries for %d messages", len(got.Entries), len(msgs))
	}
	for i, raw := range got.Entries {
		var entry struct {
			Message json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(msgs[i])
		if string(entry.Message) != string(want) {
			t.Fatalf("entry %d carries %s, want %s", i, entry.Message, want)
		}
	}
	if s, _ := json.Marshal(msgs); strings.Contains(string(s), "Compaction summary") {
		t.Fatalf("summary keeps the banner: %s", s)
	}
}
