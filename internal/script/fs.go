package script

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// hostFS is the filesystem sandbox shared by the Lua bindings and the host
// runtime bridge. Every path is made absolute, cleaned, and checked against
// the root before any operation; existing symlinks may not resolve outside it.
type hostFS struct {
	root     string
	realRoot string // root with symlinks resolved, for comparing resolved paths
	cwd      string
	maxFile  int
}

func newHostFS(root, cwd string, maxFile int) *hostFS {
	root = filepath.Clean(root)
	realRoot := root
	if r, err := filepath.EvalSymlinks(root); err == nil {
		realRoot = r
	}
	return &hostFS{root: root, realRoot: realRoot, cwd: filepath.Clean(cwd), maxFile: maxFile}
}

// fsEntry is the JSON/Lua shape of one list or stat result.
type fsEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Type     string `json:"type"` // file | dir | symlink | other
	Size     int64  `json:"size"`
	Mode     string `json:"mode"`
	Modified string `json:"modified"`
}

func (h *hostFS) resolve(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("empty path")
	}
	path := expandHome(raw)
	if !filepath.IsAbs(path) {
		base := h.cwd
		if base == "" {
			base = h.root
		}
		path = filepath.Join(base, path)
	}
	path = filepath.Clean(path)
	if !withinRoot(h.root, path) {
		return "", fmt.Errorf("path %q escapes the allowed root %q", raw, h.root)
	}
	if resolved, ok := resolveExisting(path); ok && !withinRoot(h.realRoot, resolved) {
		return "", fmt.Errorf("path %q resolves outside the allowed root %q", raw, h.root)
	}
	return path, nil
}

func expandHome(raw string) string {
	if raw == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return raw
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, raw[2:])
		}
	}
	return raw
}

func withinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveExisting(path string) (string, bool) {
	tail := ""
	current := path
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			if tail == "" {
				return resolved, true
			}
			return filepath.Join(resolved, tail), true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		tail = filepath.Join(filepath.Base(current), tail)
		current = parent
	}
}

func (h *hostFS) display(path string) string {
	if h.cwd != "" {
		if rel, err := filepath.Rel(h.cwd, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(path)
}

func (h *hostFS) read(raw string) (string, error) {
	path, err := h.resolve(raw)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", raw)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("refusing to read special file %s (%s)", raw, info.Mode().Type())
	}
	if info.Size() > int64(h.maxFile) {
		return "", fmt.Errorf("%s is %d bytes; limit is %d", raw, info.Size(), h.maxFile)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, int64(h.maxFile)+1))
	if err != nil {
		return "", err
	}
	if len(body) > h.maxFile {
		return "", fmt.Errorf("%s exceeds the %d byte limit", raw, h.maxFile)
	}
	return string(body), nil
}

// write replaces a file atomically: the content goes to a temporary file in
// the same directory and is renamed over the target, preserving an existing
// mode. Temporary files are removed on every failure path.
func (h *hostFS) write(raw, body string) (int, error) {
	if len(body) > h.maxFile {
		return 0, fmt.Errorf("%s body is %d bytes; limit is %d", raw, len(body), h.maxFile)
	}
	target, err := h.resolve(raw)
	if err != nil {
		return 0, err
	}
	if _, err := h.resolve(filepath.Dir(target)); err != nil {
		return 0, err
	}
	if info, statErr := os.Lstat(target); statErr == nil && info.IsDir() {
		return 0, fmt.Errorf("%s is a directory", raw)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, err
	}
	if resolved, ok := resolveExisting(filepath.Dir(target)); ok && !withinRoot(h.realRoot, resolved) {
		return 0, fmt.Errorf("path %q resolves outside the allowed root %q", raw, h.root)
	}
	// Follow a link so the rename updates its target, not replaces the link;
	// resolve has checked that the target is inside the root.
	if info, statErr := os.Lstat(target); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		if resolved, err := filepath.EvalSymlinks(target); err == nil {
			target = resolved
		}
	}
	mode := os.FileMode(0o644)
	if info, statErr := os.Stat(target); statErr == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".omp-tmp-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return 0, err
	}
	if _, err := tmp.WriteString(body); err != nil {
		cleanup()
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	return len(body), nil
}

func (h *hostFS) replace(raw, old, replacement string, all bool) (int, error) {
	if old == "" {
		return 0, errors.New("replace: search text must not be empty")
	}
	body, err := h.read(raw)
	if err != nil {
		return 0, err
	}
	count := strings.Count(body, old)
	if count == 0 {
		return 0, nil
	}
	next := body
	if all {
		next = strings.ReplaceAll(body, old, replacement)
	} else {
		next = strings.Replace(body, old, replacement, 1)
		count = 1
	}
	if _, err := h.write(raw, next); err != nil {
		return 0, err
	}
	return count, nil
}

func (h *hostFS) list(raw string) ([]fsEntry, error) {
	path, err := h.resolve(raw)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	// A cut listing would pass for the whole directory, so refuse it.
	if len(entries) > 5000 {
		return nil, errors.New("directory has more than 5000 entries; narrow it with omp.fs.glob")
	}
	out := make([]fsEntry, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, h.entry(filepath.Join(path, entry.Name()), entry.Name(), info))
	}
	return out, nil
}

func (h *hostFS) stat(raw string) (fsEntry, error) {
	path, err := h.resolve(raw)
	if err != nil {
		return fsEntry{}, err
	}
	link, linkErr := os.Lstat(path)
	info, err := os.Stat(path)
	if err != nil {
		// A dangling symlink still has useful metadata.
		if linkErr == nil && link.Mode()&os.ModeSymlink != 0 {
			return h.entry(path, filepath.Base(path), link), nil
		}
		return fsEntry{}, err
	}
	return h.entry(path, filepath.Base(path), info), nil
}

func (h *hostFS) entry(path, name string, info fs.FileInfo) fsEntry {
	kind := "other"
	if link, err := os.Lstat(path); err == nil && link.Mode()&os.ModeSymlink != 0 {
		kind = "symlink"
	} else {
		switch {
		case info.IsDir():
			kind = "dir"
		case info.Mode().IsRegular():
			kind = "file"
		}
	}
	return fsEntry{
		Name:     name,
		Path:     filepath.ToSlash(path),
		Type:     kind,
		Size:     info.Size(),
		Mode:     info.Mode().String(),
		Modified: info.ModTime().UTC().Format(time.RFC3339Nano),
	}
}

// glob matches files under base. Patterns are relative to base unless absolute
// (then relative to the root); ** matches across separators. Symlinks are not
// followed, and every returned path was reachable through the sandbox. limit 0
// means the caller set none: more matches than the default is then an error.
func (h *hostFS) glob(ctx context.Context, pattern, base string, limit int) ([]string, error) {
	pattern = filepath.ToSlash(expandHome(strings.TrimSpace(pattern)))
	if pattern == "" {
		return nil, errors.New("empty glob pattern")
	}
	stop := limit
	if limit <= 0 {
		limit = defaultGlobLimit
		stop = limit + 1 // one more tells a full list from a cut one
	}
	var basePath string
	if filepath.IsAbs(pattern) {
		cleaned := filepath.Clean(pattern)
		if !withinRoot(h.root, cleaned) {
			return nil, fmt.Errorf("pattern %q escapes the allowed root %q", pattern, h.root)
		}
		rel, err := filepath.Rel(h.root, cleaned)
		if err != nil {
			return nil, err
		}
		basePath = h.root
		pattern = filepath.ToSlash(rel)
	} else {
		if base == "" {
			base = "."
		}
		var err error
		basePath, err = h.resolve(base)
		if err != nil {
			return nil, err
		}
	}
	if !strings.ContainsAny(pattern, "*?[") {
		target, err := h.resolve(filepath.Join(basePath, filepath.FromSlash(pattern)))
		if err != nil {
			return nil, err
		}
		if _, err := os.Stat(target); err != nil {
			return nil, err
		}
		return []string{h.display(target)}, nil
	}
	re, err := globToRegexp(pattern)
	if err != nil {
		return nil, err
	}
	var out []string
	walkErr := filepath.WalkDir(basePath, func(path string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(basePath, path)
		if relErr != nil || rel == "." {
			return nil
		}
		if re.MatchString(filepath.ToSlash(rel)) {
			out = append(out, h.display(path))
			if len(out) >= stop {
				return fs.SkipAll
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.SkipAll) {
		return nil, walkErr
	}
	if len(out) > limit {
		return nil, fmt.Errorf("more than %d matches; narrow the pattern or set limit (at most %d)", limit, maxGlobLimit)
	}
	sort.Strings(out)
	return out, nil
}

const (
	defaultGlobLimit = 2000
	maxGlobLimit     = 5000
)

// globToRegexp translates a slash-separated glob with ** support into an
// anchored regular expression.
func globToRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					b.WriteString("(?:[^/]+/)*")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				return nil, fmt.Errorf("invalid glob pattern %q: unclosed character class", pattern)
			}
			class := pattern[i+1 : i+1+end]
			i += end + 1
			b.WriteByte('[')
			if strings.HasPrefix(class, "!") {
				b.WriteByte('^')
				class = class[1:]
			}
			b.WriteString(strings.ReplaceAll(class, `\`, `\\`))
			b.WriteByte(']')
		default:
			// Byte by byte, as is: string(c) would turn each byte of a
			// multi-byte rune into a rune of its own.
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
