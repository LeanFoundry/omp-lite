package tui

import (
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pngHeader returns a PNG signature and IHDR that declare w x h pixels and
// nothing else, so it is tiny and a decoder that trusts it would allocate w*h.
func pngHeader(w, h uint32) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6 // 8-bit RGBA
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(ihdr)))
	chunk = append(chunk, "IHDR"...)
	chunk = append(chunk, ihdr...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	return append(append([]byte{}, pngSignature...), chunk...)
}

func TestLoadImageFileRejectsHugeDeclaredDimensions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bomb.png")
	if err := os.WriteFile(path, pngHeader(30000, 30000), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadImageFile(path); err == nil || !strings.Contains(err.Error(), "pixel preview cap") {
		t.Fatalf("error = %v, want a pixel-budget rejection", err)
	}
}

func TestRenderPreviewIsPlainTextInPlainMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dot.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	file.Close()
	SetPlain(true)
	t.Cleanup(func() { SetPlain(false) })
	lines, err := (&model{}).renderPreview(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(lines, "\n"); strings.Contains(got, "\x1b") || !strings.Contains(got, "image "+path) {
		t.Fatalf("plain preview = %q", got)
	}
}

func TestResolveImagePathPrefersSessionCwdOverProcessCwd(t *testing.T) {
	rt, sess := newTestRuntime(t, fakeProvider{})
	launch := t.TempDir()
	t.Chdir(launch)
	for _, dir := range []string{launch, sess.Header().Cwd} {
		if err := os.WriteFile(filepath.Join(dir, "x.png"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&model{rt: rt}).resolveImagePath("x.png")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(sess.Header().Cwd, "x.png"); got != want {
		t.Fatalf("resolved %q, want the session cwd file %q", got, want)
	}
}
