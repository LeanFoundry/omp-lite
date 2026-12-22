package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// LoadError is one manifest that could not be loaded. The message is what the
// inventory prints; it never contains environment or credential values.
type LoadError struct {
	Path    string
	Message string
}

// Instance is one validated extension, started on first use and kept alive for
// the session. There is no automatic restart: after a crash the instance stays
// failed, and every later call returns the recorded error instead of spawning
// again.
type Instance struct {
	Manifest Manifest
	Dir      string
	Path     string // the manifest file it was loaded from

	host    *Host
	timeout time.Duration

	mu       sync.Mutex
	proc     *process
	startErr error
	closed   bool
}

// Name is the manifest name.
func (e *Instance) Name() string { return e.Manifest.Name }

// State reports loaded, running, or failed.
func (e *Instance) State() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.closed:
		return "closed"
	case e.startErr != nil:
		return "failed"
	case e.proc != nil && e.proc.Err() == nil:
		return "running"
	case e.proc != nil:
		return "failed"
	default:
		return "loaded"
	}
}

// Err is the recorded startup or crash error, if any.
func (e *Instance) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.startErr != nil {
		return e.startErr
	}
	if e.proc != nil {
		return e.proc.Err()
	}
	return nil
}

// Logs returns the extension's own redacted log lines.
func (e *Instance) Logs() []string {
	e.mu.Lock()
	proc := e.proc
	e.mu.Unlock()
	if proc == nil {
		return nil
	}
	return proc.Logs()
}

// StderrTail returns the redacted stderr tail.
func (e *Instance) StderrTail(n int) []string {
	e.mu.Lock()
	proc := e.proc
	e.mu.Unlock()
	if proc == nil {
		return nil
	}
	return proc.StderrTail(n)
}

// Ensure starts the extension if it is not running yet.
func (e *Instance) Ensure(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return fmt.Errorf("extension %q is closed", e.Manifest.Name)
	}
	if e.startErr != nil {
		return e.startErr
	}
	if e.proc != nil {
		if err := e.proc.Err(); err != nil {
			return fmt.Errorf("extension %q exited: %w", e.Manifest.Name, e.host.RedactError(err))
		}
		return nil
	}
	proc, err := startProcess(ctx, e.Dir, &e.Manifest, e.host, e.timeout)
	if err != nil {
		if ctx.Err() != nil {
			// The caller gave up, which says nothing about the extension.
			return e.host.RedactError(err)
		}
		e.startErr = e.host.RedactError(err)
		return e.startErr
	}
	e.proc = proc
	return nil
}

// Call runs one tool. Updates are forwarded as they stream; a canceled context
// sends tool_cancel and returns an explicit canceled result.
func (e *Instance) Call(ctx context.Context, tool string, args json.RawMessage, onUpdate func(string)) (string, bool, error) {
	if err := e.Ensure(ctx); err != nil {
		return "", false, err
	}
	e.mu.Lock()
	proc := e.proc
	e.mu.Unlock()
	if proc == nil {
		return "", false, fmt.Errorf("extension %q is not running", e.Manifest.Name)
	}
	callCtx := ctx
	if deadline, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, DefaultCallTimeout)
		defer cancel()
	} else if time.Until(deadline) > DefaultCallTimeout {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, DefaultCallTimeout)
		defer cancel()
	}
	content, isErr, err := proc.call(callCtx, nextCallID(), tool, args, onUpdate)
	if err != nil {
		return "", false, e.host.RedactError(err)
	}
	return content, isErr, nil
}

// Notify delivers one subscribed event. It starts the extension on demand so a
// session_start reaches a subscriber even before its first tool call.
func (e *Instance) Notify(ctx context.Context, event string, payload any) error {
	if !e.Manifest.Subscribed(event) {
		return nil
	}
	if err := e.Ensure(ctx); err != nil {
		return err
	}
	e.mu.Lock()
	proc := e.proc
	e.mu.Unlock()
	if proc == nil {
		return nil
	}
	if err := proc.notify(ctx, event, payload); err != nil {
		return e.host.RedactError(err)
	}
	return nil
}

// Close shuts the process down and reaps it.
func (e *Instance) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	proc := e.proc
	e.proc = nil
	e.mu.Unlock()
	if proc == nil {
		return nil
	}
	return proc.close()
}

// Loader holds every manifest found in one extension directory.
type Loader struct {
	Dir       string
	Instances []*Instance
	Errors    []LoadError
}

// Load reads every manifest under dir: `<name>/extension.json` directories and
// top-level `*.json` files. A missing directory is not an error.
func Load(dir string, host *Host, timeout time.Duration) *Loader {
	if host == nil {
		host = &Host{}
	}
	l := &Loader{Dir: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			l.Errors = append(l.Errors, LoadError{Path: dir, Message: err.Error()})
		}
		return l
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	seen := make(map[string]string)
	for _, name := range names {
		path := filepath.Join(dir, name)
		isDir := false
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			path = filepath.Join(path, "extension.json")
			isDir = true
		} else if filepath.Ext(name) != ".json" {
			continue
		}
		raw, readErr := os.ReadFile(path)
		if isDir && errors.Is(readErr, os.ErrNotExist) {
			continue // a directory that is not a lite extension, such as a Node package
		}
		if readErr != nil {
			l.Errors = append(l.Errors, LoadError{Path: path, Message: readErr.Error()})
			continue
		}
		manifest, parseErr := ParseManifest(raw)
		if parseErr != nil {
			l.Errors = append(l.Errors, LoadError{Path: path, Message: parseErr.Error()})
			continue
		}
		if previous, dup := seen[manifest.Name]; dup {
			l.Errors = append(l.Errors, LoadError{Path: path, Message: fmt.Sprintf("extension name %q is already declared by %s", manifest.Name, previous)})
			continue
		}
		target := filepath.Join(filepath.Dir(path), manifest.Command)
		if info, statErr := os.Stat(target); statErr != nil || info.IsDir() || !executableFor(runtime.GOOS, info.Mode(), target) {
			l.Errors = append(l.Errors, LoadError{Path: path, Message: fmt.Sprintf("command %q is not an executable file", manifest.Command)})
			continue
		}
		seen[manifest.Name] = path
		l.Instances = append(l.Instances, &Instance{
			Manifest: manifest,
			Dir:      filepath.Dir(path),
			Path:     path,
			host:     host,
			timeout:  timeout,
		})
	}
	return l
}

// Close shuts every started instance down, collecting the first error.
func (l *Loader) Close() error {
	var first error
	for _, inst := range l.Instances {
		if err := inst.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// executableFor reports whether a file may be run. Go derives no exec bits for
// Windows files, so there the extension decides.
func executableFor(goos string, mode os.FileMode, path string) bool {
	if goos == "windows" {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".exe", ".com", ".bat", ".cmd":
			return true
		}
		return false
	}
	return mode&0o111 != 0
}

// ErrNotFound is returned by a probe for a manifest that never loaded.
var ErrNotFound = errors.New("extension not found")
