package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"omp-lite/internal/agent"
)

// List returns the session directory names below root, sorted ascending.
// Sessions live two levels down (root/<cwd-slug>/<session-id>); a directory is
// listed only when it contains a transcript file. A missing root is an empty
// list, not an error.
func List(root string) ([]string, error) {
	if root == "" {
		root = DefaultRoot("")
	}
	slugs, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("session: list root: %w", err)
	}
	var names []string
	for _, slug := range slugs {
		if !slug.IsDir() {
			continue
		}
		sessions, err := os.ReadDir(filepath.Join(root, slug.Name()))
		if err != nil {
			continue // one unreadable slug directory must not hide the other sessions
		}
		for _, entry := range sessions {
			if !entry.IsDir() {
				continue
			}
			path := filepath.Join(root, slug.Name(), entry.Name(), transcriptFile)
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				names = append(names, entry.Name())
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

// Rename changes the session directory and header id. The transcript's record
// ids and content are preserved; only the header's id changes. It refuses ids
// that are not a single safe path element or that already exist.
func (s *Session) Rename(newID string) error {
	if err := validateSessionID(newID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	oldID := filepath.Base(s.dir)
	if newID == oldID {
		return nil
	}
	target := filepath.Join(filepath.Dir(s.dir), newID)
	if _, err := os.Stat(target); err == nil {
		return fmt.Errorf("session: rename: %w", fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("session: rename: %w", err)
	}

	if s.f != nil {
		if err := s.f.Sync(); err != nil {
			return fmt.Errorf("session: rename: sync: %w", err)
		}
		if err := s.f.Close(); err != nil {
			return fmt.Errorf("session: rename: close: %w", err)
		}
		s.f = nil
	}
	oldDir := s.dir
	oldPath := s.path
	seq := s.lock.lastSeq()
	adopt := func(l *dirLock) { // a fresh lock of the renamed directory must not restart the ids
		l.seedSeq(seq)
		s.lock = l
	}
	unlockDir(oldDir) // an open lock file would block the rename on Windows
	if err := os.Rename(oldDir, target); err != nil {
		// Reopen the original transcript so the session remains usable.
		err = fmt.Errorf("session: rename: %w", err)
		if l, lerr := lockDir(oldDir); lerr != nil {
			err = errors.Join(err, lerr)
		} else {
			adopt(l)
		}
		s.f, _ = os.OpenFile(oldPath, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
		return err
	}
	l, err := lockDir(target)
	if err != nil {
		// Put the directory back, so the session is not left unlocked under a
		// new name.
		err = fmt.Errorf("session: rename: %w", err)
		if rerr := os.Rename(target, oldDir); rerr != nil {
			// The session stays usable at the new name, without its lock.
			s.dir = target
			s.path = filepath.Join(target, transcriptFile)
			s.f, _ = os.OpenFile(s.path, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
			return errors.Join(err, fmt.Errorf("session: rename: undo: %w", rerr))
		}
		if l, lerr := lockDir(oldDir); lerr != nil {
			err = errors.Join(err, lerr)
		} else {
			adopt(l)
		}
		s.f, _ = os.OpenFile(oldPath, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
		return err
	}
	adopt(l)
	s.dir = target
	s.path = filepath.Join(target, transcriptFile)
	s.header.ID = newID
	if err := rewriteHeader(s.path, s.header); err != nil {
		s.f, _ = os.OpenFile(s.path, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
		return fmt.Errorf("session: rename header: %w", err)
	}
	f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
	if err != nil {
		return fmt.Errorf("session: reopen after rename: %w", err)
	}
	s.f = f
	return nil
}

// rewriteHeader replaces the first transcript line in place via a staged
// sibling and an atomic rename, leaving every other byte untouched.
func rewriteHeader(path string, header agent.SessionHeader) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	idx := bytes.IndexByte(data, '\n')
	if idx < 0 {
		return fmt.Errorf("%w: %s: truncated header", ErrCorrupt, path)
	}
	var rec agent.TranscriptRecord
	if err := json.Unmarshal(data[:idx], &rec); err != nil || rec.Type != "header" || rec.Header == nil {
		return fmt.Errorf("%w: %s: malformed header", ErrCorrupt, path)
	}
	rec.Header = &header
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	out := make([]byte, 0, len(line)+1+len(data)-idx-1)
	out = append(out, line...)
	out = append(out, '\n')
	out = append(out, data[idx+1:]...)

	tmp := path + ".tmp-" + randomHex(4)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, sessionFilePerm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(out)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(tmp)
		return writeErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// ResumeState scans the transcript and reports unfinished work. Completed tool
// calls are omitted from PendingToolCalls, so a resumed agent executes each
// pending call once and never replays a call that already has its result.
func (s *Session) ResumeState() (ResumeState, error) {
	records, err := s.Snapshot()
	if err != nil {
		return ResumeState{}, err
	}
	state := ResumeState{}
	if len(records) > 0 {
		state.LastRecordID = records[len(records)-1].ID
	}

	type pendingCall struct {
		call agent.ToolCall
	}
	pending := make(map[string]*pendingCall)
	var order []string
	completed := make(map[string]bool)
	addCall := func(call *agent.ToolCall) {
		if call == nil || call.ID == "" {
			return
		}
		if completed[call.ID] {
			return
		}
		if _, ok := pending[call.ID]; ok {
			return
		}
		cp := *call
		pending[call.ID] = &pendingCall{call: cp}
		order = append(order, call.ID)
	}
	completeCall := func(id string) {
		if id == "" {
			return
		}
		completed[id] = true
		delete(pending, id)
	}

	lastMessage := -1
	for i, rec := range records {
		switch rec.Type {
		case "event":
			if rec.Event == nil {
				continue
			}
			if rec.Event.Type == "tool_call" {
				addCall(rec.Event.ToolCall)
			}
		case "message":
			if rec.Message == nil {
				continue
			}
			if rec.Message.Role != agent.RoleSystem {
				lastMessage = i
			}
			for _, part := range rec.Message.Content {
				switch part.Type {
				case "tool_call":
					addCall(part.ToolCall)
				case "tool_result":
					if part.ToolResult != nil {
						completeCall(part.ToolResult.ToolCallID)
					}
				}
			}
		}
	}
	for _, id := range order {
		if call, ok := pending[id]; ok {
			state.PendingToolCalls = append(state.PendingToolCalls, call.call)
		}
	}

	// A terminal event only closes the turn when it follows the newest
	// non-system message. A done event from the provider round that requested a
	// tool, followed by a tool result, still leaves the turn unfinished.
	if lastMessage >= 0 {
		terminal := false
		for _, rec := range records[lastMessage+1:] {
			if rec.Type == "event" && rec.Event != nil &&
				(rec.Event.Type == "done" || rec.Event.Type == "error") {
				terminal = true
			}
		}
		state.Interrupted = !terminal
	}
	if len(state.PendingToolCalls) > 0 {
		state.Interrupted = true
	}
	return state, nil
}
