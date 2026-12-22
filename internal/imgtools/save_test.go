package imgtools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func sampleImage() DecodedImage {
	return DecodedImage{Data: []byte("pngbytes"), Format: "png", Width: 10, Height: 20}
}

func TestResolveDirModes(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)

	dir, err := ResolveDir(SaveOptions{Mode: SaveProject, Cwd: cwd, SessionID: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(cwd, ".omp", "generated-images", "sess-1"); dir != want {
		t.Errorf("project = %s, want %s", dir, want)
	}

	dir, err = ResolveDir(SaveOptions{Mode: SaveGlobal, Cwd: cwd, SessionID: "sess/2"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".omp", "agent", "generated-images", "sess_2"); dir != want {
		t.Errorf("global = %s, want %s", dir, want)
	}

	dir, err = ResolveDir(SaveOptions{Mode: SaveNone})
	if err != nil || dir != "" {
		t.Errorf("none = %q %v", dir, err)
	}

	// default mode is project
	dir, err = ResolveDir(SaveOptions{Cwd: cwd, SessionID: "s"})
	if err != nil || dir != filepath.Join(cwd, ".omp", "generated-images", "s") {
		t.Errorf("default = %q %v", dir, err)
	}
}

func TestResolveDirCustom(t *testing.T) {
	cwd := t.TempDir()
	outside := t.TempDir()

	dir, err := ResolveDir(SaveOptions{Mode: SaveCustom, Cwd: cwd, SaveDir: "out/images"})
	if err != nil || dir != filepath.Join(cwd, "out", "images") {
		t.Fatalf("relative = %q %v", dir, err)
	}
	absolute := filepath.Join(outside, "pics")
	dir, err = ResolveDir(SaveOptions{Mode: SaveCustom, Cwd: cwd, SaveDir: absolute})
	if err != nil || dir != absolute {
		t.Fatalf("absolute = %q %v", dir, err)
	}
	for _, bad := range []string{"", "  ", "../escape", "a/../../escape"} {
		if _, err := ResolveDir(SaveOptions{Mode: SaveCustom, Cwd: cwd, SaveDir: bad}); err == nil {
			t.Errorf("accepted saveDir %q", bad)
		}
	}
	if _, err := ResolveDir(SaveOptions{Mode: "bogus", Cwd: cwd}); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestSaveImagesWritesExclusiveFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "generated")
	img := sampleImage()
	reports := SaveImages([]DecodedImage{img, img}, dir)
	if len(reports) != 2 {
		t.Fatalf("reports = %d", len(reports))
	}
	namePattern := regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{8}\.png$`)
	seen := map[string]bool{}
	for _, report := range reports {
		if report.SavedPath == "" || report.SaveWarning != "" {
			t.Fatalf("report = %+v", report)
		}
		if seen[report.SavedPath] {
			t.Fatalf("duplicate path %s", report.SavedPath)
		}
		seen[report.SavedPath] = true
		if !namePattern.MatchString(filepath.Base(report.SavedPath)) {
			t.Errorf("name = %s", filepath.Base(report.SavedPath))
		}
		info, err := os.Stat(report.SavedPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("mode = %o", info.Mode().Perm())
		}
		data, _ := os.ReadFile(report.SavedPath)
		if string(data) != string(img.Data) {
			t.Errorf("bytes differ")
		}
		if report.Width != 10 || report.Height != 20 || report.Format != "png" || report.ByteCount != len(img.Data) {
			t.Errorf("metadata = %+v", report)
		}
	}
}

func TestSaveImagesNoneWritesNothing(t *testing.T) {
	dir := t.TempDir()
	reports := SaveImages([]DecodedImage{sampleImage()}, "")
	if len(reports) != 1 || reports[0].SavedPath != "" || reports[0].AttemptedPath != "" {
		t.Fatalf("reports = %+v", reports)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("directory modified: %v", entries)
	}
}

func TestSaveImagesReportsDirectoryFailure(t *testing.T) {
	parent := t.TempDir()
	blocked := filepath.Join(parent, "blocked")
	if err := os.WriteFile(blocked, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := ResolveDir(SaveOptions{Mode: SaveCustom, SaveDir: blocked})
	if err != nil {
		t.Fatal(err)
	}
	reports := SaveImages([]DecodedImage{sampleImage()}, dir)
	if reports[0].SavedPath != "" {
		t.Fatalf("saved into a file path: %+v", reports[0])
	}
	if !strings.Contains(reports[0].SaveWarning, "saving failed") {
		t.Fatalf("warning = %q", reports[0].SaveWarning)
	}
}
