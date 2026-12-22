package imgtools

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SaveMode selects where generated images are written.
type SaveMode string

const (
	// SaveNone keeps bytes out of the filesystem and transcript.
	SaveNone SaveMode = "none"
	// SaveProject writes under <cwd>/.omp/generated-images/<session>/.
	SaveProject SaveMode = "project"
	// SaveGlobal writes under ~/.omp/agent/generated-images/<session>/.
	SaveGlobal SaveMode = "global"
	// SaveCustom writes under SaveDir, which must be absolute or under cwd.
	SaveCustom SaveMode = "custom"
)

// SaveOptions describes one save decision.
type SaveOptions struct {
	Mode      SaveMode
	SaveDir   string
	Cwd       string
	SessionID string
}

// SavedImage is the per-image save report returned to the model.
type SavedImage struct {
	SavedPath     string `json:"savedPath,omitempty"`
	AttemptedPath string `json:"attemptedPath,omitempty"`
	SaveWarning   string `json:"saveWarning,omitempty"`
	Format        string `json:"format"`
	ByteCount     int    `json:"byteCount"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	RevisedPrompt string `json:"revisedPrompt,omitempty"`
}

// ResolveDir validates the save mode and returns the directory that will hold
// the images, or "" for save=none. Custom directories must be absolute or
// stay under the working directory; a relative path may not escape it.
func ResolveDir(opts SaveOptions) (string, error) {
	mode := opts.Mode
	if mode == "" {
		mode = SaveProject
	}
	switch mode {
	case SaveNone:
		return "", nil
	case SaveProject:
		cwd, err := saveCwd(opts.Cwd)
		if err != nil {
			return "", err
		}
		return filepath.Join(cwd, ".omp", "generated-images", sessionPart(opts.SessionID)), nil
	case SaveGlobal:
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("save=global: could not locate the home directory: %w", err)
		}
		return filepath.Join(home, ".omp", "agent", "generated-images", sessionPart(opts.SessionID)), nil
	case SaveCustom:
		return resolveCustomDir(opts)
	default:
		return "", fmt.Errorf("unknown save mode %q", mode)
	}
}

func resolveCustomDir(opts SaveOptions) (string, error) {
	raw := strings.TrimSpace(opts.SaveDir)
	if raw == "" {
		return "", errors.New("save=custom requires saveDir")
	}
	if strings.ContainsRune(raw, 0) {
		return "", errors.New("saveDir contains a NUL byte")
	}
	raw = expandHome(raw)
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	cwd, err := saveCwd(opts.Cwd)
	if err != nil {
		return "", err
	}
	dir := filepath.Clean(filepath.Join(cwd, raw))
	rel, err := filepath.Rel(cwd, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("saveDir %q escapes the working directory; pass an absolute path instead", opts.SaveDir)
	}
	return dir, nil
}

func saveCwd(cwd string) (string, error) {
	if strings.TrimSpace(cwd) != "" {
		return cwd, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("could not determine the working directory: %w", err)
	}
	return dir, nil
}

func sessionPart(id string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, id)
	if cleaned == "" {
		return "session"
	}
	return cleaned
}

func expandHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// SaveImages writes every decoded image into dir. An empty dir (save=none)
// writes nothing. A filesystem failure is reported as a saveWarning on that
// image rather than failing the whole call, because the provider work is
// already billed.
func SaveImages(images []DecodedImage, dir string) []SavedImage {
	reports := make([]SavedImage, 0, len(images))
	for _, img := range images {
		report := SavedImage{
			Format:        img.Format,
			ByteCount:     len(img.Data),
			Width:         img.Width,
			Height:        img.Height,
			RevisedPrompt: img.RevisedPrompt,
		}
		if dir != "" {
			report.AttemptedPath, report.SavedPath, report.SaveWarning = writeImage(dir, img)
		}
		reports = append(reports, report)
	}
	return reports
}

func writeImage(dir string, img DecodedImage) (attemptedPath, savedPath, warning string) {
	ext := img.Format
	if ext == "jpeg" {
		ext = "jpg"
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return filepath.Join(dir, "image."+ext), "", "image is available from the provider but saving failed: " + err.Error()
	}
	for range 8 {
		name := time.Now().UTC().Format("20060102-150405") + "-" + randomSuffix() + "." + ext
		attemptedPath = filepath.Join(dir, name)
		file, err := os.OpenFile(attemptedPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return attemptedPath, "", "image is available from the provider but saving failed: " + err.Error()
		}
		_, writeErr := file.Write(img.Data)
		closeErr := file.Close()
		if writeErr == nil {
			writeErr = closeErr
		}
		if writeErr != nil {
			_ = os.Remove(attemptedPath)
			return attemptedPath, "", "image is available from the provider but saving failed: " + writeErr.Error()
		}
		return attemptedPath, attemptedPath, ""
	}
	return attemptedPath, "", "image is available from the provider but saving failed: could not allocate a unique file name"
}

func randomSuffix() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(buf[:])
}
