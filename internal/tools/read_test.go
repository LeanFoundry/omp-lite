package tools

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry()
	if err := RegisterDefaults(r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReadTextLineNumbersAndSnapshot(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "a.txt")
	writeFile(t, path, "alpha\nbeta\ngamma\n")
	result := callTool(t, r, "read", map[string]any{"path": path}, tc)
	if result.IsError {
		t.Fatalf("read failed: %s", result.Content)
	}
	if !strings.Contains(result.Content, "[a.txt#") {
		t.Errorf("missing hashline header: %q", result.Content)
	}
	for _, want := range []string{"1:alpha", "2:beta", "3:gamma"} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("missing %q in %q", want, result.Content)
		}
	}
}

func TestReadRanges(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "a.txt")
	writeFile(t, path, "l1\nl2\nl3\nl4\nl5\n")
	cases := []struct {
		args map[string]any
		want []string
		not  []string
	}{
		{map[string]any{"path": path + ":2-3"}, []string{"2:l2", "3:l3"}, []string{"1:l1", "4:l4"}},
		{map[string]any{"path": path, "offset": 4}, []string{"4:l4", "5:l5"}, []string{"3:l3"}},
		{map[string]any{"path": path + ":2+2"}, []string{"2:l2", "3:l3"}, []string{"4:l4"}},
		{map[string]any{"path": path + ":-2"}, []string{"4:l4", "5:l5"}, []string{"3:l3"}},
		{map[string]any{"path": path + ":3"}, []string{"3:l3"}, []string{"2:l2"}},
		{map[string]any{"path": path, "offset": 2, "limit": 9223372036854775807}, []string{"2:l2", "5:l5"}, []string{"1:l1", "more lines"}},
	}
	for _, c := range cases {
		result := callTool(t, r, "read", c.args, tc)
		if result.IsError {
			t.Fatalf("%v: %s", c.args, result.Content)
		}
		for _, want := range c.want {
			if !strings.Contains(result.Content, want) {
				t.Errorf("%v: missing %q in %q", c.args, want, result.Content)
			}
		}
		for _, not := range c.not {
			if strings.Contains(result.Content, not) {
				t.Errorf("%v: unexpected %q in %q", c.args, not, result.Content)
			}
		}
	}
	result := callTool(t, r, "read", map[string]any{"path": path + ":99"}, tc)
	if !result.IsError {
		t.Fatal("past-end range accepted")
	}
}

func TestReadDirectory(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	writeFile(t, filepath.Join(tc.Cwd, "dir", "b.txt"), "b")
	writeFile(t, filepath.Join(tc.Cwd, "dir", "a.txt"), "a")
	result := callTool(t, r, "read", map[string]any{"path": filepath.Join(tc.Cwd, "dir")}, tc)
	if result.IsError {
		t.Fatal(result.Content)
	}
	if !strings.Contains(result.Content, "a.txt") || !strings.Contains(result.Content, "b.txt") {
		t.Fatalf("directory listing: %q", result.Content)
	}
	if strings.Index(result.Content, "a.txt") > strings.Index(result.Content, "b.txt") {
		t.Fatal("directory listing is not sorted")
	}
}

func TestReadImage(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32))
	path := filepath.Join(tc.Cwd, "tiny.png")
	if err := os.WriteFile(path, png, 0o644); err != nil {
		t.Fatal(err)
	}
	result := callTool(t, r, "read", map[string]any{"path": path}, tc)
	data := base64.StdEncoding.EncodeToString(png)
	if result.IsError || !strings.HasPrefix(result.Content, "[image ") || !strings.Contains(result.Content, "image/png") || strings.Contains(result.Content, data) {
		t.Fatalf("image read: %v %q", result.IsError, result.Content)
	}
	if result.Image == nil || result.Image.Type != "image" || result.Image.MediaType != "image/png" || result.Image.Data != data {
		t.Fatalf("image part = %+v", result.Image)
	}
}

func TestReadImageTooLargeToReturnInline(t *testing.T) {
	r := newRegistry(t)
	for _, size := range []int{maxSentImage, maxReadSource + 1} {
		tc := testContext(t)
		path := filepath.Join(tc.Cwd, "big.png")
		data := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, size)...)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		result := callTool(t, r, "read", map[string]any{"path": path}, tc)
		if !result.IsError || !strings.Contains(result.Content, "too large") || len(result.Content) > 1024 {
			t.Fatalf("size %d: %v %q", size, result.IsError, tail(result.Content, 200))
		}
	}
}

func TestReadRejectsSpecialFilesAndEscapes(t *testing.T) {
	r := newRegistry(t)
	root := t.TempDir()
	tc := &Context{Cwd: root, Root: root}
	result := callTool(t, r, "read", map[string]any{"path": "../outside.txt"}, tc)
	if !result.IsError || !strings.Contains(result.Content, "escapes") {
		t.Fatalf("escape result: %+v", result)
	}
	// A named pipe is special and must be rejected without blocking.
	fifo := filepath.Join(root, "pipe")
	if err := mkfifo(fifo); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	result = callTool(t, r, "read", map[string]any{"path": fifo}, tc)
	if !result.IsError || !strings.Contains(result.Content, "special") {
		t.Fatalf("special file result: %+v", result)
	}
}

func TestReadBinaryRejected(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "bin.dat")
	if err := os.WriteFile(path, []byte("abc\x00def"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := callTool(t, r, "read", map[string]any{"path": path}, tc)
	if !result.IsError || !strings.Contains(result.Content, "binary") {
		t.Fatalf("binary result: %+v", result)
	}
}

func TestReadOutputCapSpillsToArtifact(t *testing.T) {
	r := newRegistry(t)
	tc := testContext(t)
	path := filepath.Join(tc.Cwd, "big.txt")
	var b strings.Builder
	for i := range 20000 {
		b.WriteString(strings.Repeat("x", 20))
		b.WriteString(string(rune('a' + i%26)))
		b.WriteByte('\n')
	}
	writeFile(t, path, b.String())
	result := callTool(t, r, "read", map[string]any{"path": path}, tc)
	if !strings.Contains(result.Content, "output truncated") {
		t.Fatalf("cap notice missing: %q", tail(result.Content, 200))
	}
	if !strings.Contains(result.Content, "omp-lite-") {
		t.Fatalf("artifact path missing: %q", tail(result.Content, 200))
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func TestReadResolvesRuleAndSkillURLs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agentDir := filepath.Join(home, ".omp", "agent")
	for path, body := range map[string]string{
		filepath.Join(agentDir, "rules", "test-resources.md"):             "---\ndescription: Test budget\n---\nRULE-BODY",
		filepath.Join(agentDir, "managed-skills", "humanize", "SKILL.md"): "---\nname: humanize-prose\ndescription: Rewrite\n---\nSKILL-BODY",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := newRegistry(t)
	tc := testContext(t)
	for url, want := range map[string]string{"rule://test-resources": "RULE-BODY", "skill://humanize-prose": "SKILL-BODY"} {
		result := callTool(t, r, "read", map[string]any{"path": url}, tc)
		if result.IsError || !strings.Contains(result.Content, want) {
			t.Errorf("%s = %+v", url, result)
		}
	}
	if result := callTool(t, r, "read", map[string]any{"path": "rule://missing"}, tc); !result.IsError {
		t.Errorf("missing rule did not fail: %+v", result)
	}
}

func TestReadSourceReportsReadError(t *testing.T) {
	boom := errors.New("input/output error")
	r := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(boom))
	if _, _, err := readSource(r, 100, 1<<20); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}

func TestReadSourceStopsPastTheLimit(t *testing.T) {
	boom := errors.New("must not be reached")
	r := io.MultiReader(strings.NewReader(strings.Repeat("x", 50)), iotest.ErrReader(boom))
	data, total, err := readSource(iotest.OneByteReader(r), 10, 40)
	if err != nil || len(data) != 40 || total != 41 {
		t.Fatalf("len = %d, total = %d, err = %v", len(data), total, err)
	}
}

func TestReadSourceCountsBytesPastTheLimit(t *testing.T) {
	data, total, err := readSource(strings.NewReader(strings.Repeat("x", 100)), 10, 40)
	if err != nil || len(data) != 40 || total != 100 {
		t.Fatalf("len = %d, total = %d, err = %v", len(data), total, err)
	}
}

// A comma list is served as the span from its lowest to its highest line.
func TestReadSelectorList(t *testing.T) {
	for sel, want := range map[string][2]int{
		"5-16,40-80": {5, 76},
		"40-80,5-10": {5, 76},
		"3,1":        {1, 3},
		"10+5,2-3":   {2, 13},
		"8-,2-3":     {2, 0},
		"2-30,5-6":   {2, 29},
	} {
		offset, limit, raw, err := resolveReadSelector(sel)
		if err != nil || raw || offset != want[0] || limit != want[1] {
			t.Errorf("%q = %d, %d, %v, %v; want %d, %d", sel, offset, limit, raw, err, want[0], want[1])
		}
	}
	if _, _, _, err := resolveReadSelector("1-3,-5"); err == nil {
		t.Error("a tail part in a list was accepted")
	}
}

// An image a model or its API cannot take stays out of the history, where it
// would fail every later request.
func TestReadKeepsUnsendableImagesOut(t *testing.T) {
	r := newRegistry(t)
	var tall bytes.Buffer
	if err := png.Encode(&tall, image.NewGray(image.Rect(0, 0, 1, maxImageSide+1))); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"tall.png": tall.Bytes(),
		"old.bmp":  append([]byte("BM"), make([]byte, 64)...),
	} {
		tc := testContext(t)
		path := filepath.Join(tc.Cwd, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		result := callTool(t, r, "read", map[string]any{"path": path}, tc)
		if result.Image != nil || len(result.Content) > 1024 {
			t.Fatalf("%s: %v %q", name, result.IsError, tail(result.Content, 200))
		}
	}
}

func TestReadRefusesAnOversizedWebP(t *testing.T) {
	vp8x := func(width int) []byte {
		data := append([]byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00"), make([]byte, 10)...)
		data[24], data[25] = byte(width-1), byte((width-1)>>8)
		return data
	}
	for name, tt := range map[string]struct {
		data []byte
		sent bool
	}{
		"fits.webp":   {vp8x(maxImageSide), true},
		"wide.webp":   {vp8x(maxImageSide + 1), false},
		"broken.webp": {vp8x(1)[:20], false},
	} {
		tc := testContext(t)
		path := filepath.Join(tc.Cwd, name)
		if err := os.WriteFile(path, tt.data, 0o644); err != nil {
			t.Fatal(err)
		}
		if result := callTool(t, newRegistry(t), "read", map[string]any{"path": path}, tc); (result.Image != nil) != tt.sent {
			t.Errorf("%s: image sent = %v, %q", name, result.Image != nil, result.Content)
		}
	}
}
