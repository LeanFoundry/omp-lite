package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Artifacts is the session-local artifact store used for full tool output that
// the UI truncates. Files are published atomically under <session>/artifacts
// and no metadata or credential material is written beside them.
type Artifacts struct {
	session *Session
	mu      sync.Mutex
}

// Artifacts returns the artifact surface for this session. The directory is
// resolved on each write, so a renamed session follows its artifacts.
func (s *Session) Artifacts() *Artifacts {
	return &Artifacts{session: s}
}

func (a *Artifacts) dir() string {
	return filepath.Join(a.session.Dir(), artifactsSubdir)
}

// Write stores content under a unique session-local name and returns its path
// relative to the session directory (for example "artifacts/bash-1.log").
//
// A name that already exists gets a "-2", "-3", ... suffix before its
// extension. Content is staged to a temporary sibling, flushed, and linked
// into place, so a reader never observes a half-written artifact. The name is
// sanitized to a single safe path element: directory components are dropped and
// unsupported characters become '-'.
func (a *Artifacts) Write(name, content string) (string, error) {
	base := safeArtifactName(name)
	if base == "" {
		return "", fmt.Errorf("session: invalid artifact name %q", name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	dir := a.dir()
	if err := os.MkdirAll(dir, sessionDirPerm); err != nil {
		return "", fmt.Errorf("session: create artifact directory: %w", err)
	}

	tmp := filepath.Join(dir, ".tmp-"+randomHex(6))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, sessionFilePerm)
	if err != nil {
		return "", fmt.Errorf("session: stage artifact: %w", err)
	}
	defer os.Remove(tmp)
	writeErr := error(nil)
	if _, err := f.WriteString(content); err != nil {
		writeErr = err
	} else if err := f.Sync(); err != nil {
		writeErr = err
	}
	if err := f.Close(); err != nil && writeErr == nil {
		writeErr = err
	}
	if writeErr != nil {
		return "", fmt.Errorf("session: write artifact: %w", writeErr)
	}

	// Linking fails if the name exists, so the unique name is claimed and the
	// complete content published in one step. A filesystem without hard links
	// (exFAT, some network mounts) gets an exclusive create and a direct write.
	stem, ext := splitArtifactName(base)
	var candidate string
	for n := 1; ; n++ {
		candidate = base
		if n > 1 {
			candidate = fmt.Sprintf("%s-%d%s", stem, n, ext)
		}
		target := filepath.Join(dir, candidate)
		err := linkFile(tmp, target)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			err = writeExclusive(target, content)
			if err == nil {
				break
			}
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("session: publish artifact: %w", err)
		}
	}
	return filepath.ToSlash(filepath.Join(artifactsSubdir, candidate)), nil
}

// linkFile is os.Link; tests replace it to simulate a filesystem without hard links.
var linkFile = os.Link

// writeExclusive creates path, failing with fs.ErrExist when it exists, and
// writes content to it.
func writeExclusive(path, content string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, sessionFilePerm)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// Abs returns the absolute path of a path Write returned, so tools can hand
// the model a path it can read without knowing the session directory.
func (a *Artifacts) Abs(rel string) string {
	return filepath.Join(a.session.Dir(), filepath.FromSlash(rel))
}

// safeArtifactName reduces a requested name to one safe path element.
func safeArtifactName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, "/") {
		return ""
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || out == "." || out == ".." {
		return ""
	}
	return out
}

// splitArtifactName separates the stem from the extension. A dotfile such as
// ".env" is treated as an extensionless stem so suffixes stay readable.
func splitArtifactName(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	stem = strings.TrimSuffix(name, ext)
	if stem == "" {
		return ext, ""
	}
	return stem, ext
}
