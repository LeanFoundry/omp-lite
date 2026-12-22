package subagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
)

// Files git ignores are not in a child's patch, so the ones it wrote are copied
// back on their own, within these bounds: a dependency or build tree exceeds
// them and is left out whole.
const (
	maxIgnoredFiles = 100
	maxIgnoredBytes = 10 << 20
)

// fileStamp tells whether a file changed since the worktree was created.
type fileStamp struct{ size, modified int64 }

func stampOf(info fs.FileInfo) fileStamp {
	return fileStamp{info.Size(), info.ModTime().UnixNano()}
}

// ignoredEntries lists the ignored files of the tree at dir. With collapse, a
// directory that holds nothing else is one entry ending in "/".
func ignoredEntries(ctx context.Context, dir string, collapse bool) ([]string, error) {
	args := []string{"ls-files", "-z", "--others", "--ignored", "--exclude-standard"}
	if collapse {
		args = append(args, "--directory", "--no-empty-directory")
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}

// ignoredStamps records the ignored files a new worktree already holds, such as
// those a checkout hook made.
func ignoredStamps(ctx context.Context, dir string) map[string]fileStamp {
	names, _ := ignoredEntries(ctx, dir, false)
	stamps := make(map[string]fileStamp, len(names))
	for _, name := range names {
		if info, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			stamps[name] = stampOf(info)
		}
	}
	return stamps
}

// copyIgnored copies the ignored files the child created or changed to the same
// paths in the parent tree, where nothing exists there. It never overwrites and
// never leaves either tree through a symlink. Without apply it copies nothing.
// Each skipped entry carries its reason, except without apply.
func (w *worktree) copyIgnored(ctx context.Context, apply bool) (copied, skipped []string, err error) {
	entries, err := ignoredEntries(ctx, w.Path, true)
	if err != nil || len(entries) == 0 {
		return nil, nil, err
	}
	from, err := os.OpenRoot(w.Path)
	if err != nil {
		return nil, nil, err
	}
	defer from.Close()
	to, err := os.OpenRoot(w.Repo)
	if err != nil {
		return nil, nil, err
	}
	defer to.Close()
	files, size := 0, int64(0)
	for _, entry := range entries {
		names, bytes, err := w.written(from, entry, maxIgnoredFiles-files, maxIgnoredBytes-size)
		if err != nil {
			skipped = append(skipped, entry+" ("+err.Error()+")")
			continue
		}
		files, size = files+len(names), size+bytes
		for _, name := range names {
			if !apply {
				skipped = append(skipped, name)
			} else if err := copyNew(from, to, name); err != nil {
				skipped = append(skipped, name+" ("+err.Error()+")")
			} else {
				copied = append(copied, name)
			}
		}
	}
	return copied, skipped, nil
}

var errCopyLimit = errors.New("over the copy limit")

// written lists the files at or under entry that the child created or changed,
// and their total size. It fails when they exceed the count or size left.
func (w *worktree) written(root *os.Root, entry string, files int, size int64) ([]string, int64, error) {
	var names []string
	var total int64
	add := func(name string, info fs.FileInfo) error {
		if before, ok := w.ignored[name]; ok && before == stampOf(info) {
			return nil
		}
		names, total = append(names, name), total+info.Size()
		if len(names) > files || total > size {
			return errCopyLimit
		}
		return nil
	}
	dir, isDir := strings.CutSuffix(entry, "/")
	if !isDir {
		// Not walked: WalkDir would follow a symlink given as its start.
		info, err := root.Lstat(entry)
		if err != nil {
			return nil, 0, err
		}
		err = add(entry, info)
		return names, total, err
	}
	err := fs.WalkDir(root.FS(), dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return add(name, info)
	})
	return names, total, err
}

// copyNew copies one regular file to a path where nothing exists.
func copyNew(from, to *os.Root, name string) error {
	info, err := from.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	data, err := from.ReadFile(name)
	if err != nil {
		return err
	}
	if err := to.MkdirAll(path.Dir(name), 0o777); err != nil {
		return err
	}
	f, err := to.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if errors.Is(err, fs.ErrExist) {
		return errors.New("already exists")
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = to.Remove(name)
	}
	return err
}

// nameList joins names for a result note, cut after the first twenty.
func nameList(names []string) string {
	const shown = 20
	if len(names) <= shown {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:shown], ", "), len(names)-shown)
}
