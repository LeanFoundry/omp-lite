package imgtools

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func encodePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{G: 255, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// encodeWebPVP8L builds a header-only lossless WebP carrying width and
// height; no pixel bitstream is needed for dimension inspection.
func encodeWebPVP8L(width, height int) []byte {
	w := width - 1
	h := height - 1
	payload := []byte{
		0x2f,
		byte(w),
		byte((w>>8)&0x3f) | byte((h&0x3)<<6),
		byte((h >> 2) & 0xff),
		byte((h >> 10) & 0xf),
	}
	data := make([]byte, 20+len(payload))
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], uint32(4+len(payload)))
	copy(data[8:12], "WEBP")
	copy(data[12:16], "VP8L")
	binary.LittleEndian.PutUint32(data[16:20], uint32(len(payload)))
	copy(data[20:], payload)
	return data
}

func TestInspectImageFormats(t *testing.T) {
	pngBytes := encodePNG(t, 3, 2)
	format, width, height, err := inspectImage(pngBytes)
	if err != nil || format != "png" || width != 3 || height != 2 {
		t.Fatalf("png = %s %dx%d %v", format, width, height, err)
	}
	jpegBytes := encodeJPEG(t, 5, 4)
	format, width, height, err = inspectImage(jpegBytes)
	if err != nil || format != "jpeg" || width != 5 || height != 4 {
		t.Fatalf("jpeg = %s %dx%d %v", format, width, height, err)
	}
	format, width, height, err = inspectImage(encodeWebPVP8L(9, 7))
	if err != nil || format != "webp" || width != 9 || height != 7 {
		t.Fatalf("webp = %s %dx%d %v", format, width, height, err)
	}
}

func TestInspectImageRejectsBadMagicAndTruncation(t *testing.T) {
	if _, _, _, err := inspectImage([]byte("not an image at all")); err == nil {
		t.Fatal("bad magic accepted")
	}
	if _, _, _, err := inspectImage(append([]byte{}, pngMagic...)); err == nil {
		t.Fatal("header-only PNG accepted")
	}
	if _, _, _, err := inspectImage([]byte{0xff, 0xd8, 0xff}); err == nil {
		t.Fatal("truncated JPEG accepted")
	}
	badWebP := encodeWebPVP8L(4, 4)
	copy(badWebP[12:16], "VP8X")
	if _, _, _, err := inspectImage(badWebP); err == nil {
		t.Fatal("invalid VP8X accepted")
	}
}

func TestDecodeBase64ImageCanonical(t *testing.T) {
	data, err := decodeBase64Image(png1x1Base64)
	if err != nil || len(data) == 0 {
		t.Fatalf("valid base64 = %v", err)
	}
	cases := []string{
		"",
		"YWF=", // non-canonical final bits
		"!!!!",
		"iVBORw0KGgoAA A=",
	}
	for _, encoded := range cases {
		if _, err := decodeBase64Image(encoded); err == nil {
			t.Errorf("accepted %q", encoded)
		}
	}
}

func TestLoadEditImageValidation(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.png")
	if err := os.WriteFile(good, encodePNG(t, 2, 2), 0o600); err != nil {
		t.Fatal(err)
	}
	data, format, err := LoadEditImage(good)
	if err != nil || format != "png" || len(data) == 0 {
		t.Fatalf("good = %s %v", format, err)
	}

	bad := filepath.Join(dir, "bad.png")
	os.WriteFile(bad, []byte("quick brown fox"), 0o600)
	if _, _, err := LoadEditImage(bad); err == nil {
		t.Fatal("bad magic accepted")
	}

	oversize := filepath.Join(dir, "huge.png")
	file, err := os.Create(oversize)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(MaxImageBytes + 1); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, _, err := LoadEditImage(oversize); err == nil || !strings.Contains(err.Error(), "35 MiB") {
		t.Fatalf("oversize = %v", err)
	}

	if _, _, err := LoadEditImage(dir); err == nil {
		t.Fatal("directory accepted as edit input")
	}
	if _, _, err := LoadEditImage(filepath.Join(dir, "missing.png")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestInspectImageRejectsOversizeBytes(t *testing.T) {
	oversized := make([]byte, MaxImageBytes+1)
	copy(oversized, pngMagic)
	if _, _, _, err := inspectImage(oversized); err == nil || !strings.Contains(err.Error(), "35 MiB") {
		t.Fatalf("err = %v", err)
	}
}
