package session

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"omp-lite/internal/agent"
)

func TestListAndResumeByID(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "project")

	s1 := mustCreate(t, root, cwd)
	id1 := s1.Header().ID
	if err := s1.AppendMessage(textMessage(agent.RoleUser, "first")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want, err := os.ReadFile(s1.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	names, err := List(root)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(names) != 1 || names[0] != id1 {
		t.Fatalf("List = %v, want [%s]", names, id1)
	}

	opened, err := Open(s1.Dir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if opened.Header().ID != id1 {
		t.Fatalf("resumed id = %q, want %q", opened.Header().ID, id1)
	}
	got, err := os.ReadFile(opened.Path())
	if err != nil {
		t.Fatalf("ReadFile opened: %v", err)
	}
	if string(got) != string(want) {
		t.Fatal("resumed transcript differs from the closed transcript")
	}
	if err := opened.Close(); err != nil {
		t.Fatalf("Close opened: %v", err)
	}

	// Open also accepts the transcript file itself.
	byFile, err := Open(s1.Path())
	if err != nil {
		t.Fatalf("Open(file): %v", err)
	}
	if byFile.Dir() != s1.Dir() {
		t.Fatalf("Open(file) dir = %q, want %q", byFile.Dir(), s1.Dir())
	}
	byFile.Close()

	s2 := mustCreate(t, root, cwd)
	if err := s2.AppendMessage(textMessage(agent.RoleUser, "second")); err != nil {
		t.Fatalf("append: %v", err)
	}
	other := mustCreate(t, root, filepath.Join(t.TempDir(), "other"))
	if err := other.AppendMessage(textMessage(agent.RoleUser, "other")); err != nil {
		t.Fatalf("append: %v", err)
	}

	names, err = List(root)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(names) != 3 {
		t.Fatalf("List = %v, want 3 sessions", names)
	}

	missing := filepath.Join(root, "missing")
	if names, err := List(missing); err != nil || len(names) != 0 {
		t.Fatalf("List(missing) = %v, %v; want empty nil", names, err)
	}
}

func TestRenameSession(t *testing.T) {
	isolatedHome(t)
	root := t.TempDir()
	cwd := filepath.Join(t.TempDir(), "project")
	s := mustCreate(t, root, cwd)
	if err := s.AppendMessage(textMessage(agent.RoleUser, "keep me")); err != nil {
		t.Fatalf("append: %v", err)
	}
	before, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	oldDir := s.Dir()
	other := mustCreate(t, root, cwd)

	if err := s.Rename("renamed-session"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if base := filepath.Base(s.Dir()); base != "renamed-session" {
		t.Fatalf("renamed dir base = %q", base)
	}
	if s.Header().ID != "renamed-session" {
		t.Fatalf("header id = %q", s.Header().ID)
	}
	if _, err := os.Stat(oldDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old dir still exists (err=%v)", err)
	}
	after, err := s.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after rename: %v", err)
	}
	if len(after) != len(before) || after[0].Header == nil || after[0].Header.ID != "renamed-session" {
		t.Fatalf("renamed transcript = %+v", after)
	}
	if after[0].ID != before[0].ID || after[1].ID != before[1].ID {
		t.Fatal("record ids changed during rename")
	}
	if err := s.AppendMessage(textMessage(agent.RoleAssistant, "after")); err != nil {
		t.Fatalf("append after rename: %v", err)
	}

	reopened, err := Open(s.Dir())
	if err != nil {
		t.Fatalf("Open renamed: %v", err)
	}
	if reopened.Header().ID != "renamed-session" {
		t.Fatalf("reopened id = %q", reopened.Header().ID)
	}
	if records, err := reopened.Snapshot(); err != nil || len(records) != len(after)+1 {
		t.Fatalf("reopened snapshot = %d records, %v", len(records), err)
	}
	reopened.Close()

	if err := s.Rename(other.Header().ID); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Rename to existing error = %v, want fs.ErrExist", err)
	}
	if err := s.Rename("../escape"); err == nil {
		t.Fatal("Rename accepted a path traversal id")
	}
	if err := s.Rename("."); err == nil {
		t.Fatal("Rename accepted '.'")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Rename("after-close"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Rename after close = %v, want ErrClosed", err)
	}
}

func TestResumeStateIdentifiesInterruptedTurnAndPendingCalls(t *testing.T) {
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))

	if err := s.AppendMessage(textMessage(agent.RoleUser, "run the command")); err != nil {
		t.Fatalf("append user: %v", err)
	}
	if err := s.AppendMessage(toolCallMessage("call-1", "bash", `{"command":"pwd"}`)); err != nil {
		t.Fatalf("append tool call: %v", err)
	}
	if err := s.AppendEvent(agent.StreamEvent{Type: "done"}); err != nil {
		t.Fatalf("append done: %v", err)
	}

	state, err := s.ResumeState()
	if err != nil {
		t.Fatalf("ResumeState: %v", err)
	}
	if !state.Interrupted {
		t.Fatal("turn with a pending tool call is not marked interrupted")
	}
	if len(state.PendingToolCalls) != 1 || state.PendingToolCalls[0].ID != "call-1" {
		t.Fatalf("pending = %+v", state.PendingToolCalls)
	}
	records, _ := s.Snapshot()
	if state.LastRecordID != records[len(records)-1].ID {
		t.Fatalf("last record id = %q, want %q", state.LastRecordID, records[len(records)-1].ID)
	}

	// The result closes that call, so it must never run a second time.
	if err := s.AppendMessage(toolResultMessage("call-1", "ok")); err != nil {
		t.Fatalf("append result: %v", err)
	}
	state, err = s.ResumeState()
	if err != nil {
		t.Fatalf("ResumeState: %v", err)
	}
	if len(state.PendingToolCalls) != 0 {
		t.Fatalf("completed call still pending: %+v", state.PendingToolCalls)
	}
	if !state.Interrupted {
		t.Fatal("turn ended on a tool result without a terminal event, want interrupted")
	}

	if err := s.AppendMessage(textMessage(agent.RoleAssistant, "final answer")); err != nil {
		t.Fatalf("append assistant: %v", err)
	}
	state, _ = s.ResumeState()
	if !state.Interrupted {
		t.Fatal("assistant message without done event must be interrupted")
	}
	if err := s.AppendEvent(agent.StreamEvent{Type: "done"}); err != nil {
		t.Fatalf("append done: %v", err)
	}
	state, err = s.ResumeState()
	if err != nil {
		t.Fatalf("ResumeState: %v", err)
	}
	if state.Interrupted {
		t.Fatal("completed turn reported interrupted")
	}
	if len(state.PendingToolCalls) != 0 {
		t.Fatalf("pending after completion = %+v", state.PendingToolCalls)
	}
}

func TestSessionFileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	isolatedHome(t)
	s := mustCreate(t, t.TempDir(), filepath.Join(t.TempDir(), "cwd"))
	if err := s.AppendMessage(textMessage(agent.RoleUser, "x")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := s.Path()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != sessionFilePerm {
		t.Fatalf("closed transcript mode = %v, %v; want %o", info, err, sessionFilePerm)
	}
	reopened, err := Open(s.Dir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer reopened.Close()
	if info, err := os.Stat(reopened.Path()); err != nil || info.Mode().Perm() != sessionFilePerm {
		t.Fatalf("reopened transcript mode = %v, %v; want %o", info, err, sessionFilePerm)
	}
}

func TestListSkipsAnUnreadableSlugDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the user cannot read")
	}
	root := t.TempDir()
	for _, slug := range []string{"bad", "good"} {
		dir := filepath.Join(root, slug, "id-"+slug)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, transcriptFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(root, "bad"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "bad"), 0o700) })
	names, err := List(root)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(names) != 1 || names[0] != "id-good" {
		t.Fatalf("names = %v, want [id-good]", names)
	}
}
