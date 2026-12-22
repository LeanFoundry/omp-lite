package session

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"omp-lite/internal/agent"
)

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand failing is fatal for id uniqueness; fall back to time and
		// the process id rather than returning a predictable empty suffix.
		return fmt.Sprintf("%x", time.Now().UnixNano())[:n*2]
	}
	return hex.EncodeToString(buf)
}

// Create writes a new transcript and returns it open for appending.
func Create(opts Options) (*Session, error) {
	root := opts.Root
	if root == "" {
		root = DefaultRoot("")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("session: resolve root: %w", err)
	}
	cwd := opts.Cwd
	if cwd == "" {
		cwd, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("session: working directory: %w", err)
		}
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return nil, fmt.Errorf("session: resolve cwd: %w", err)
	}

	parent := filepath.Join(root, cwdSlug(cwd))
	if err := os.MkdirAll(parent, sessionDirPerm); err != nil {
		return nil, fmt.Errorf("session: create root: %w", err)
	}

	now := time.Now().UTC()
	for range 8 {
		id := newSessionID(now)
		dir := filepath.Join(parent, id)
		if err := os.Mkdir(dir, sessionDirPerm); err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("session: create directory: %w", err)
		}
		lock, err := lockDir(dir)
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
		path := filepath.Join(dir, transcriptFile)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, sessionFilePerm)
		if err != nil {
			unlockDir(dir)
			_ = os.RemoveAll(dir)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("session: create transcript: %w", err)
		}
		s := &Session{
			dir:  dir,
			path: path,
			header: agent.SessionHeader{
				Version:   HeaderVersion,
				ID:        id,
				CreatedAt: now,
				Cwd:       cwd,
				Provider:  opts.Provider,
				Model:     opts.Model,
			},
			f:    f,
			lock: lock,
		}
		header := s.header
		if err := s.appendRecord(agent.TranscriptRecord{Type: "header", Header: &header, Time: now}); err != nil {
			_ = f.Close()
			unlockDir(dir)
			_ = os.RemoveAll(dir)
			return nil, err
		}
		return s, nil
	}
	return nil, errors.New("session: could not allocate a unique session id")
}

// Open opens an existing session directory (or transcript file path) for
// append and validates every record before returning a writer. A torn final
// line (no newline, left by a crash) is cut off and kept in transcript.jsonl.torn.
func Open(dir string) (*Session, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("session: open: %w", err)
	}
	path := dir
	sessionDir := dir
	if !info.IsDir() {
		path = dir
		sessionDir = filepath.Dir(dir)
	} else {
		path = filepath.Join(dir, transcriptFile)
	}

	lock, err := lockDir(sessionDir)
	if err != nil {
		return nil, err
	}
	lock.mu.Lock() // no handle of this process is mid-append while the tail is judged
	records, err := readTranscript(path)
	if errors.Is(err, errTruncatedTail) {
		records, err = repairTornTail(path)
	}
	lock.mu.Unlock()
	if err != nil {
		abandonDir(sessionDir)
		return nil, err
	}
	header := *records[0].Header
	if header.Version != HeaderVersion {
		abandonDir(sessionDir)
		return nil, fmt.Errorf("%w: %s: unsupported header version %d at line 1", ErrCorrupt, path, header.Version)
	}

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, sessionFilePerm)
	if err != nil {
		abandonDir(sessionDir)
		return nil, fmt.Errorf("session: open transcript: %w", err)
	}
	if runtime.GOOS != "windows" {
		// Repair permissive modes left by an older writer or an external copy.
		_ = f.Chmod(sessionFilePerm)
	}

	seq := uint64(len(records))
	for _, rec := range records {
		if n, ok := parseRecordSeq(rec.ID); ok && n > seq {
			seq = n
		}
	}
	lock.seedSeq(seq)
	return &Session{dir: sessionDir, path: path, header: header, f: f, lock: lock}, nil
}

// CheckOpenable reports whether the session at dir (a session directory or
// transcript file path) parses, without opening it for append. A torn final
// line (no newline, left by a crash) is accepted when every line before it
// parses, because Open cuts it off. It reports what Open would accept.
func CheckOpenable(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("session: open: %w", err)
	}
	path := dir
	if info.IsDir() {
		path = filepath.Join(dir, transcriptFile)
	}
	_, err = readTranscriptRetry(path)
	if errors.Is(err, errTruncatedTail) {
		data, rerr := os.ReadFile(path)
		if keep := bytes.LastIndexByte(data, '\n') + 1; rerr == nil && keep > 0 {
			_, err = parseTranscript(path, data[:keep])
		}
	}
	return err
}

func parseRecordSeq(id string) (uint64, bool) {
	if !strings.HasPrefix(id, "r") {
		return 0, false
	}
	n, err := strconv.ParseUint(id[1:], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ReadRecords parses a transcript file read-only, for viewing a session
// another writer owns.
func ReadRecords(path string) ([]agent.TranscriptRecord, error) { return readTranscriptRetry(path) }

// readTranscriptRetry reads a transcript another writer may be appending to. A
// read that raced the tail of the in-flight append can observe a partial line,
// and a large record takes more than one page to write. It retries with a
// short backoff; a genuinely truncated file fails every read and is still
// reported.
func readTranscriptRetry(path string) ([]agent.TranscriptRecord, error) {
	records, err := readTranscript(path)
	for delay := time.Millisecond; err != nil && errors.Is(err, errTruncatedTail) && delay <= 64*time.Millisecond; delay *= 2 {
		time.Sleep(delay)
		records, err = readTranscript(path)
	}
	return records, err
}

// readTranscript parses a JSONL transcript. It never skips a bad line: a
// truncated final line (no trailing newline), malformed JSON, a missing record
// type/body, a repeated id, or a non-header first record is an error that names
// the file and the 1-based line.
func readTranscript(path string) ([]agent.TranscriptRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("session: read transcript: %w", err)
	}
	return parseTranscript(path, data)
}

func parseTranscript(path string, data []byte) ([]agent.TranscriptRecord, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: %s: empty transcript", ErrCorrupt, path)
	}
	if data[len(data)-1] != '\n' {
		line := bytes.Count(data, []byte{'\n'}) + 1
		return nil, fmt.Errorf("%w: %s: %w at line %d (missing newline)", ErrCorrupt, path, errTruncatedTail, line)
	}
	lines := bytes.Split(data[:len(data)-1], []byte{'\n'})
	records := make([]agent.TranscriptRecord, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	for i, raw := range lines {
		line := i + 1
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, fmt.Errorf("%w: %s: blank record at line %d", ErrCorrupt, path, line)
		}
		var rec agent.TranscriptRecord
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&rec); err != nil {
			return nil, fmt.Errorf("%w: %s: malformed record at line %d: %v", ErrCorrupt, path, line, err)
		}
		if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: %s: trailing data after record at line %d", ErrCorrupt, path, line)
		}
		if err := validateRecord(rec, i); err != nil {
			return nil, fmt.Errorf("%w: %s: %v at line %d", ErrCorrupt, path, err, line)
		}
		if rec.ID == "" {
			return nil, fmt.Errorf("%w: %s: missing record id at line %d", ErrCorrupt, path, line)
		}
		if _, dup := seen[rec.ID]; dup {
			return nil, fmt.Errorf("%w: %s: duplicate record id %q at line %d", ErrCorrupt, path, rec.ID, line)
		}
		seen[rec.ID] = struct{}{}
		records = append(records, rec)
	}
	if len(records) == 0 || records[0].Type != "header" {
		return nil, fmt.Errorf("%w: %s: first record is not a session header", ErrCorrupt, path)
	}
	return records, nil
}

// repairTornTail cuts a transcript whose last line lacks its newline (a crash
// during an append) back to the last complete line, once every record before
// it parses. The dropped bytes are kept in path+".torn". The caller holds the
// session lock.
func repairTornTail(path string) ([]agent.TranscriptRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("session: read transcript: %w", err)
	}
	keep := bytes.LastIndexByte(data, '\n') + 1
	if keep == 0 || data[len(data)-1] == '\n' {
		return parseTranscript(path, data)
	}
	records, err := parseTranscript(path, data[:keep])
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path+".torn", data[keep:], sessionFilePerm); err != nil {
		return nil, fmt.Errorf("session: save torn tail of %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, sessionFilePerm)
	if err != nil {
		return nil, fmt.Errorf("session: repair %s: %w", path, err)
	}
	defer f.Close()
	if err := f.Truncate(int64(keep)); err != nil {
		return nil, fmt.Errorf("session: repair %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("session: repair %s: %w", path, err)
	}
	return records, nil
}

func validateRecord(rec agent.TranscriptRecord, index int) error {
	switch rec.Type {
	case "header":
		if index != 0 {
			return fmt.Errorf("unexpected header record")
		}
		if rec.Header == nil {
			return errors.New("header record has no header body")
		}
		if rec.Header.Version != HeaderVersion {
			return fmt.Errorf("unsupported header version %d", rec.Header.Version)
		}
		if rec.Header.ID == "" {
			return errors.New("header has no session id")
		}
		if rec.Header.Cwd == "" {
			return errors.New("header has no cwd")
		}
	case "message":
		if rec.Message == nil {
			return errors.New("message record has no message body")
		}
	case "event":
		if rec.Event == nil {
			return errors.New("event record has no event body")
		}
	default:
		return fmt.Errorf("unknown record type %q", rec.Type)
	}
	return nil
}

// appendRecord assigns the stable record id, then writes exactly one complete
// JSON line with a single Write call while holding the writer mutex.
func (s *Session) appendRecord(rec agent.TranscriptRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.f == nil {
		return errors.New("session: transcript is not open for writing")
	}
	s.lock.mu.Lock()
	defer s.lock.mu.Unlock()
	s.lock.seq++
	rec.ID = recordID(s.lock.seq)
	if rec.Time.IsZero() {
		rec.Time = time.Now().UTC()
	}
	line, err := json.Marshal(rec)
	if err != nil {
		s.lock.seq--
		return fmt.Errorf("session: encode record: %w", err)
	}
	line = append(line, '\n')
	info, err := s.f.Stat()
	if err != nil {
		s.lock.seq--
		return fmt.Errorf("session: append %s: %w", s.path, err)
	}
	n, err := s.f.Write(line)
	if err == nil && n != len(line) {
		err = io.ErrShortWrite
	}
	if err != nil {
		s.lock.seq--
		if n > 0 {
			// Drop the written prefix, or every reader rejects the torn line. If
			// that fails, stop writing: the next append would extend the torn
			// line, and Open cuts it off later.
			if terr := s.f.Truncate(info.Size()); terr != nil {
				err = errors.Join(err, terr)
				_ = s.f.Close()
				s.f = nil
			}
		}
		return fmt.Errorf("session: append %s: %w", s.path, err)
	}
	return nil
}

// AppendMessage appends one message record.
func (s *Session) AppendMessage(msg agent.Message) error {
	msg = cloneMessage(msg)
	return s.appendRecord(agent.TranscriptRecord{Type: "message", Message: &msg})
}

// AppendEvent appends one normalized stream event (text, thinking, tool_call,
// usage, done, or error).
func (s *Session) AppendEvent(ev agent.StreamEvent) error {
	ev = cloneEvent(ev)
	return s.appendRecord(agent.TranscriptRecord{Type: "event", Event: &ev})
}

func cloneMessage(msg agent.Message) agent.Message {
	if msg.Content != nil {
		msg.Content = append([]agent.ContentPart(nil), msg.Content...)
	}
	for i := range msg.Content {
		if call := msg.Content[i].ToolCall; call != nil {
			cp := *call
			msg.Content[i].ToolCall = &cp
		}
		if result := msg.Content[i].ToolResult; result != nil {
			cp := *result
			msg.Content[i].ToolResult = &cp
		}
	}
	return msg
}

func cloneEvent(ev agent.StreamEvent) agent.StreamEvent {
	if ev.ToolCall != nil {
		cp := *ev.ToolCall
		ev.ToolCall = &cp
	}
	if ev.Usage != nil {
		cp := *ev.Usage
		ev.Usage = &cp
	}
	return ev
}

// Snapshot decodes the whole transcript into a fresh slice. The returned
// records share nothing with the session or with each other across calls, so a
// caller may keep a snapshot while the writer appends. The writer lock is held
// only for its own appends; Snapshot reads the file without blocking it.
func (s *Session) Snapshot() ([]agent.TranscriptRecord, error) {
	s.mu.Lock()
	path := s.path
	s.mu.Unlock()
	if path == "" {
		return nil, ErrClosed
	}
	return readTranscriptRetry(path)
}

// Header returns the immutable session header.
func (s *Session) Header() agent.SessionHeader {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.header
}

// Dir returns the session directory.
func (s *Session) Dir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

// Path returns the transcript file path.
func (s *Session) Path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.path
}

// Close flushes and closes the transcript. It is safe to call repeatedly.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	defer unlockDir(s.dir)
	if s.f == nil {
		return nil
	}
	syncErr := s.f.Sync()
	closeErr := s.f.Close()
	s.f = nil
	if syncErr != nil {
		return fmt.Errorf("session: sync transcript: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("session: close transcript: %w", closeErr)
	}
	return nil
}
