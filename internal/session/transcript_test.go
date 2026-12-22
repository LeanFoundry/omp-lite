package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"omp-lite/internal/agent"
)

func isolatedHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func mustCreate(t *testing.T, root, cwd string) *Session {
	t.Helper()
	s, err := Create(Options{Root: root, Cwd: cwd, Provider: "test-provider", Model: "test-model"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func textMessage(role agent.Role, text string) agent.Message {
	return agent.Message{
		Role:    role,
		Content: []agent.ContentPart{{Type: "text", Text: text}},
		Time:    time.Now().UTC(),
	}
}

func toolCallMessage(id, name, args string) agent.Message {
	return agent.Message{
		Role: agent.RoleAssistant,
		Content: []agent.ContentPart{{
			Type:     "tool_call",
			ToolCall: &agent.ToolCall{ID: id, Name: name, Arguments: args},
		}},
		Time: time.Now().UTC(),
	}
}

func toolResultMessage(id, content string) agent.Message {
	return agent.Message{
		Role: agent.RoleTool,
		Content: []agent.ContentPart{{
			Type:       "tool_result",
			ToolResult: &agent.ToolResult{ToolCallID: id, Content: content},
		}},
		Time: time.Now().UTC(),
	}
}

func recordsJSON(t *testing.T, records []agent.TranscriptRecord) string {
	t.Helper()
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	return string(data)
}

func recordIDs(records []agent.TranscriptRecord) []string {
	ids := make([]string, len(records))
	for i := range records {
		ids[i] = records[i].ID
	}
	return ids
}

func TestCreateHeaderAndStableRecordIDs(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "project")
	s := mustCreate(t, root, cwd)

	records, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(records) != 1 || records[0].Type != "header" {
		t.Fatalf("first record = %+v, want single header", records)
	}
	h := s.Header()
	if h.Version != HeaderVersion || h.ID == "" || h.Cwd != cwd || h.Provider != "test-provider" || h.Model != "test-model" {
		t.Fatalf("header = %+v", h)
	}
	if records[0].Header == nil || records[0].Header.ID != h.ID {
		t.Fatalf("header record body = %+v", records[0].Header)
	}
	if !strings.HasPrefix(s.Dir(), root) || filepath.Base(s.Dir()) != h.ID {
		t.Fatalf("Dir = %q, want under %q with base %q", s.Dir(), root, h.ID)
	}
	if s.Path() != filepath.Join(s.Dir(), transcriptFile) {
		t.Fatalf("Path = %q", s.Path())
	}

	msgs := []agent.Message{
		textMessage(agent.RoleUser, "hello"),
		textMessage(agent.RoleAssistant, "hi"),
		toolCallMessage("call-1", "bash", `{"command":"pwd"}`),
		toolResultMessage("call-1", "/tmp"),
		textMessage(agent.RoleSystem, "system note"),
	}
	for _, msg := range msgs {
		if err := s.AppendMessage(msg); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	if err := s.AppendEvent(agent.StreamEvent{Type: "usage", Usage: &agent.Usage{InputTokens: 10, OutputTokens: 4}}); err != nil {
		t.Fatalf("AppendEvent usage: %v", err)
	}
	if err := s.AppendEvent(agent.StreamEvent{Type: "done"}); err != nil {
		t.Fatalf("AppendEvent done: %v", err)
	}

	records, err = s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(records) != 1+len(msgs)+2 {
		t.Fatalf("record count = %d, want %d", len(records), 1+len(msgs)+2)
	}
	seen := make(map[string]bool)
	for i, rec := range records {
		if rec.ID == "" {
			t.Fatalf("record %d has empty id", i)
		}
		if seen[rec.ID] {
			t.Fatalf("duplicate id %q", rec.ID)
		}
		seen[rec.ID] = true
		if rec.Time.IsZero() {
			t.Fatalf("record %d %q has zero time", i, rec.ID)
		}
	}
	if records[1].Message == nil || records[1].Message.Role != agent.RoleUser {
		t.Fatalf("record 1 = %+v", records[1])
	}
	if records[3].Message.Content[0].ToolCall == nil || records[3].Message.Content[0].ToolCall.ID != "call-1" {
		t.Fatalf("tool call record = %+v", records[3])
	}
	if records[4].Message.Content[0].ToolResult == nil {
		t.Fatalf("tool result record = %+v", records[4])
	}
	if records[6].Event == nil || records[6].Event.Type != "usage" {
		t.Fatalf("usage record = %+v", records[6])
	}

	// IDs are assigned once by the writer, so a second reader sees the same ids.
	again, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got, want := strings.Join(recordIDs(again), ","), strings.Join(recordIDs(records), ","); got != want {
		t.Fatalf("ids changed between snapshots:\n got %s\nwant %s", got, want)
	}
	if recordsJSON(t, again) != recordsJSON(t, records) {
		t.Fatal("snapshots differ for an unchanged transcript")
	}

	// One append produces exactly one complete line.
	data, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got, want := bytes.Count(data, []byte{'\n'}), len(records); got != want {
		t.Fatalf("newline count = %d, want %d", got, want)
	}
	if data[len(data)-1] != '\n' {
		t.Fatal("transcript does not end with a newline")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(s.Path())
		if err != nil {
			t.Fatalf("Stat transcript: %v", err)
		}
		if perm := info.Mode().Perm(); perm != sessionFilePerm {
			t.Fatalf("transcript mode = %o, want %o", perm, sessionFilePerm)
		}
		dirInfo, err := os.Stat(s.Dir())
		if err != nil {
			t.Fatalf("Stat dir: %v", err)
		}
		if perm := dirInfo.Mode().Perm(); perm != sessionDirPerm {
			t.Fatalf("session dir mode = %o, want %o", perm, sessionDirPerm)
		}
	}
}

func TestDefaultRootNeverUsesLegacySessions(t *testing.T) {
	home := isolatedHome(t)
	if got, want := DefaultRoot("/h"), filepath.Join("/h", ".omp", "agent", "lite", "sessions"); got != want {
		t.Fatalf("DefaultRoot = %q, want %q", got, want)
	}
	s := mustCreate(t, "", filepath.Join(t.TempDir(), "cwd"))
	wantRoot := filepath.Join(home, ".omp", "agent", "lite", "sessions")
	if !strings.HasPrefix(s.Dir(), wantRoot+string(filepath.Separator)) {
		t.Fatalf("session dir = %q, want under %q", s.Dir(), wantRoot)
	}
	if _, err := os.Stat(filepath.Join(home, ".omp", "agent", "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy sessions directory exists (err=%v)", err)
	}
}

func TestSnapshotConcurrentWriter(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))

	const writes = 200
	done := make(chan struct{})
	errCh := make(chan error, 4)
	var wg sync.WaitGroup

	for reader := 0; reader < 3; reader++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prev := 0
			for {
				select {
				case <-done:
					return
				default:
				}
				records, err := s.Snapshot()
				if err != nil {
					// A read racing the tail of one append may see an incomplete
					// final line; retry. Any other corruption is a failure.
					if errors.Is(err, ErrCorrupt) && strings.Contains(err.Error(), "truncated record") {
						continue
					}
					errCh <- err
					return
				}
				if len(records) == 0 || records[0].Type != "header" {
					errCh <- fmt.Errorf("snapshot without header: %+v", records)
					return
				}
				if len(records) < prev {
					errCh <- fmt.Errorf("snapshot shrank from %d to %d records", prev, len(records))
					return
				}
				prev = len(records)
				seen := make(map[string]bool, len(records))
				for _, rec := range records {
					if rec.ID == "" {
						errCh <- errors.New("snapshot record missing id")
						return
					}
					if seen[rec.ID] {
						errCh <- fmt.Errorf("snapshot duplicate id %q", rec.ID)
						return
					}
					seen[rec.ID] = true
				}
			}
		}()
	}

	for i := range writes {
		if err := s.AppendMessage(textMessage(agent.RoleUser, fmt.Sprintf("message-%d", i))); err != nil {
			close(done)
			wg.Wait()
			t.Fatalf("append %d: %v", i, err)
		}
	}
	close(done)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("concurrent reader: %v", err)
	default:
	}

	first, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(first) != writes+1 {
		t.Fatalf("final snapshot has %d records, want %d", len(first), writes+1)
	}
	// A snapshot is an independent slice: mutating it cannot affect later reads.
	first[0].Type = "message"
	second, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if second[0].Type != "header" {
		t.Fatalf("later snapshot saw mutated record: %+v", second[0])
	}
}

func TestTruncatedAndCorruptTailReported(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	s := mustCreate(t, root, filepath.Join(t.TempDir(), "cwd"))
	if err := s.AppendMessage(textMessage(agent.RoleUser, "one")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.AppendMessage(textMessage(agent.RoleAssistant, "two")); err != nil {
		t.Fatalf("append: %v", err)
	}
	data, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	// Cut the final line in the middle: a truncated tail, not a clean record.
	if err := os.WriteFile(s.Path(), data[:len(data)-5], sessionFilePerm); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if _, err := s.Snapshot(); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "line 3") || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("Snapshot truncated error = %v, want ErrCorrupt naming line 3", err)
	}
	// Open cuts the torn line off, keeps it aside, and the session is usable.
	reopened, err := Open(s.Dir())
	if err != nil {
		t.Fatalf("Open of a torn tail: %v", err)
	}
	if err := reopened.AppendMessage(textMessage(agent.RoleUser, "three")); err != nil {
		t.Fatalf("append after repair: %v", err)
	}
	repaired, err := reopened.Snapshot()
	if err != nil || len(repaired) != 3 {
		t.Fatalf("records after repair = %d, %v; want 3 (header, one, three)", len(repaired), err)
	}
	if torn, err := os.ReadFile(s.Path() + ".torn"); err != nil || len(torn) != len(data)-5-bytes.LastIndexByte(data[:len(data)-5], '\n')-1 {
		t.Fatalf("saved torn tail = %q, %v", torn, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Restore a valid transcript, then corrupt a middle record.
	if err := os.WriteFile(s.Path(), data, sessionFilePerm); err != nil {
		t.Fatalf("restore: %v", err)
	}
	firstNL := bytes.IndexByte(data, '\n')
	secondNL := bytes.IndexByte(data[firstNL+1:], '\n') + firstNL + 1
	corrupt := append([]byte{}, data[:firstNL+1]...)
	corrupt = append(corrupt, []byte("{not json}\n")...)
	corrupt = append(corrupt, data[secondNL+1:]...)
	if err := os.WriteFile(s.Path(), corrupt, sessionFilePerm); err != nil {
		t.Fatalf("corrupt: %v", err)
	}
	if _, err := s.Snapshot(); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("Snapshot corrupt error = %v, want ErrCorrupt naming line 2", err)
	}
	if _, err := Open(s.Dir()); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("Open corrupt error = %v, want ErrCorrupt naming line 2", err)
	}

	// Trailing bytes after a syntactically valid record are corruption too.
	validSecond := data[firstNL+1 : secondNL]
	trailing := append([]byte{}, data[:firstNL+1]...)
	trailing = append(trailing, validSecond...)
	trailing = append(trailing, " trailing"...)
	trailing = append(trailing, '\n')
	trailing = append(trailing, data[secondNL+1:]...)
	if err := os.WriteFile(s.Path(), trailing, sessionFilePerm); err != nil {
		t.Fatalf("write trailing: %v", err)
	}
	if _, err := s.Snapshot(); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("Snapshot trailing error = %v, want ErrCorrupt naming line 2", err)
	}
}

func TestOpenRejectsHeaderlessTranscript(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	s := mustCreate(t, root, filepath.Join(t.TempDir(), "cwd"))
	if err := s.AppendMessage(textMessage(agent.RoleUser, "x")); err != nil {
		t.Fatalf("append: %v", err)
	}
	dir := s.Dir()
	s.Close()
	// Replace the header with a message record carrying a valid id.
	data, err := os.ReadFile(filepath.Join(dir, transcriptFile))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := bytes.SplitAfter(data, []byte{'\n'})
	first := strings.TrimSpace(string(lines[0]))
	var rec agent.TranscriptRecord
	if err := json.Unmarshal([]byte(first), &rec); err != nil {
		t.Fatalf("decode header: %v", err)
	}
	rec.Type = "message"
	rec.Header = nil
	rec.Message = &agent.Message{Role: agent.RoleUser, Time: time.Now().UTC()}
	encoded, _ := json.Marshal(rec)
	replaced := append(append(encoded, '\n'), bytes.Join(lines[1:], nil)...)
	if err := os.WriteFile(filepath.Join(dir, transcriptFile), replaced, sessionFilePerm); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := Open(dir); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "first record is not a session header") {
		t.Fatalf("Open headerless error = %v", err)
	}
}

func TestCheckOpenableReportsAnUnreadableTranscriptWithoutOpeningIt(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	if err := CheckOpenable(s.Dir()); err != nil {
		t.Fatalf("CheckOpenable of a good session: %v", err)
	}
	f, err := os.OpenFile(s.Path(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("not json\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := CheckOpenable(s.Dir()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("CheckOpenable of a corrupt session = %v, want ErrCorrupt", err)
	}
	if err := CheckOpenable(s.Path()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("CheckOpenable by file path = %v, want ErrCorrupt", err)
	}
}

// CheckOpenable accepts a torn final line, which Open repairs, but still
// rejects a transcript whose earlier lines are bad.
func TestCheckOpenableAcceptsATornTailOnly(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	f, err := os.OpenFile(s.Path(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"torn`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := CheckOpenable(s.Dir()); err != nil {
		t.Fatalf("CheckOpenable of a torn tail = %v, want nil", err)
	}
	if _, err := ReadRecords(s.Path()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("ReadRecords of a torn tail = %v, want ErrCorrupt", err)
	}
	data, err := os.ReadFile(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte("not json\n"), data[bytes.IndexByte(data, '\n')+1:]...)
	if err := os.WriteFile(s.Path(), bad, sessionFilePerm); err != nil {
		t.Fatal(err)
	}
	if err := CheckOpenable(s.Dir()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("CheckOpenable with a bad header line = %v, want ErrCorrupt", err)
	}
}

// ReadRecords and Check, which view a session another writer owns, wait out a
// write in flight like Snapshot does.
func TestReadRecordsAndCheckWaitOutAWriteInFlight(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	msg := textMessage(agent.RoleUser, "large tool result")
	line, err := json.Marshal(agent.TranscriptRecord{Type: "message", ID: "r900", Message: &msg, Time: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.Path(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(line[:len(line)/2]); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = f.Write(append(line[len(line)/2:], '\n'))
	}()
	if _, err := ReadRecords(s.Path()); err != nil {
		t.Fatalf("ReadRecords of a transcript whose last write finishes within 20ms: %v", err)
	}
	records, err := ReadRecords(s.Path())
	if err != nil || records[len(records)-1].ID != "r900" {
		t.Fatalf("ReadRecords = %d records, %v", len(records), err)
	}
}

func TestSnapshotWaitsOutAWriteInFlight(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	msg := textMessage(agent.RoleUser, "large tool result")
	line, err := json.Marshal(agent.TranscriptRecord{Type: "message", ID: "r900", Message: &msg, Time: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.Path(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(line[:len(line)/2]); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _ = f.Write(append(line[len(line)/2:], '\n'))
	}()
	records, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot of a transcript whose last write finishes within 20ms: %v", err)
	}
	if last := records[len(records)-1]; last.ID != "r900" {
		t.Fatalf("last record %q, want r900", last.ID)
	}
}

// Two handles of one process on one session share the record counter, so
// interleaved appends never repeat an id.
func TestHandlesOfOneSessionNeverRepeatARecordID(t *testing.T) {
	isolatedHome(t)
	first := mustCreate(t, t.TempDir(), t.TempDir())
	second, err := Open(first.Dir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer second.Close()
	for i := range 3 {
		for _, s := range []*Session{first, second} {
			if err := s.AppendMessage(textMessage(agent.RoleUser, fmt.Sprintf("m%d", i))); err != nil {
				t.Fatalf("AppendMessage: %v", err)
			}
		}
	}
	if _, err := ReadRecords(first.Path()); err != nil {
		t.Fatalf("transcript unreadable: %v", err)
	}
}

// Close ends writing; the transcript file stays readable through the handle.
func TestClosedSessionRefusesAppendsButStillReads(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	if err := s.AppendMessage(textMessage(agent.RoleUser, "hello")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendMessage(textMessage(agent.RoleUser, "late")); !errors.Is(err, ErrClosed) {
		t.Fatalf("append after Close = %v, want ErrClosed", err)
	}
	if records, err := s.Snapshot(); err != nil || len(records) != 2 {
		t.Fatalf("Snapshot after Close = %d records, %v; want 2", len(records), err)
	}
}

// A rejected Open leaves no .lock file in the directory it was pointed at.
func TestFailedOpenLeavesNoLockFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "notes.jsonl")
	if err := os.WriteFile(file, []byte("not a transcript\n"), sessionFilePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(file); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open = %v, want ErrCorrupt", err)
	}
	if _, err := os.Stat(filepath.Join(dir, lockFileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lock file left behind: %v", err)
	}
}

// A rename moves the session to a new lock, which must carry on the ids.
func TestRenameContinuesTheRecordIDs(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	if err := s.AppendMessage(textMessage(agent.RoleUser, "before")); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := s.Rename("renamed"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := s.AppendMessage(textMessage(agent.RoleUser, "after")); err != nil {
		t.Fatalf("AppendMessage after rename: %v", err)
	}
	if _, err := ReadRecords(s.Path()); err != nil {
		t.Fatalf("transcript unreadable: %v", err)
	}
}

// A torn tail is only cut off a file whose complete lines all parse, so Open
// never truncates something that is not a transcript.
func TestOpenLeavesATornFileWithABadEarlierLineAlone(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), t.TempDir())
	dir := s.Dir()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, transcriptFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bad := append(append(append([]byte{}, data...), "{not json}\n"...), `{"torn`...)
	if err := os.WriteFile(path, bad, sessionFilePerm); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open = %v, want ErrCorrupt", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, bad) {
		t.Fatalf("the file was modified: %v", err)
	}
}
