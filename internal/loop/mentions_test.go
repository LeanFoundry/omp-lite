package loop

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, data string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

func TestExpandMentionsEmbedsFileRelativeToCwd(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, cwd, "notes.txt", "hello")
	got := expandMentions("read @notes.txt and summarize", cwd, "")
	if !strings.Contains(got, `<file path="notes.txt">`) || !strings.Contains(got, "hello") {
		t.Fatalf("expanded = %s", got)
	}
	if strings.Contains(got, "@notes.txt") {
		t.Fatalf("token must be replaced: %s", got)
	}
}

func TestExpandMentionsRecordsMissingAndBinary(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, cwd, "blob.bin", "ab\x00cd")
	missing := expandMentions("open @nope.txt", cwd, "")
	if !strings.Contains(missing, "missing />") {
		t.Fatalf("missing note = %s", missing)
	}
	if got := expandMentions("open @blob.bin", cwd, ""); !strings.Contains(got, "binary />") {
		t.Fatalf("binary note = %s", got)
	}
}

func TestExpandMentionsNamesDirectoriesInsteadOfMissing(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, cwd, "pkg/sub/a.txt", "x")
	for _, in := range []string{"look in @pkg/sub", "look in @pkg/sub."} {
		got := expandMentions(in, cwd, "")
		if !strings.Contains(got, `<mention path="pkg/sub" dir />`) || strings.Contains(got, "missing") {
			t.Fatalf("%q expanded to %q", in, got)
		}
	}
}

func TestLooksBinarySniffsLikeOmp(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"text", []byte("plain text\n"), false},
		{"utf8", []byte("caf\u00e9 \u4e16\u754c"), false},
		{"late nul in window", append(bytes.Repeat([]byte("a"), 2000), 0), true},
		{"invalid utf8 without nul", append(bytes.Repeat([]byte("a"), 600), 0xff, 0xfe, 0x80), true},
		{"rune cut by the window edge", append(bytes.Repeat([]byte("a"), binarySniffBytes-1), []byte("\u00e9 and more")...), false},
	}
	for _, tc := range cases {
		if got := looksBinary(tc.data); got != tc.want {
			t.Errorf("%s: looksBinary = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestExpandMentionsConfinesToTheSandboxRoot(t *testing.T) {
	outer := t.TempDir()
	root := filepath.Join(outer, "root")
	writeFile(t, root, "in.txt", "inside body")
	secret := writeFile(t, outer, "secret.txt", "outside body")
	if err := os.Symlink(secret, filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"../secret.txt", secret, "link.txt"} {
		got := expandMentions("read @"+token, root, root)
		if !strings.Contains(got, "outside-root />") || strings.Contains(got, "outside body") {
			t.Fatalf("%s expanded to %q", token, got)
		}
	}
	if got := expandMentions("read @in.txt", root, root); !strings.Contains(got, "inside body") {
		t.Fatalf("inside file not embedded: %q", got)
	}
}

func TestExpandMentionsIgnoresNonPathTokens(t *testing.T) {
	cwd := t.TempDir()
	for _, in := range []string{"ask @bob", "ping @team about it"} {
		if got := expandMentions(in, cwd, ""); got != in {
			t.Fatalf("%q changed to %q", in, got)
		}
	}
	// A trailing sentence period must not prevent resolution.
	writeFile(t, cwd, "a.txt", "x")
	if got := expandMentions("see @a.txt.", cwd, ""); !strings.Contains(got, `<file path="a.txt">`) {
		t.Fatalf("punctuation token = %s", got)
	}
}

func TestExpandMentionsStopsAtTotalBudget(t *testing.T) {
	cwd := t.TempDir()
	chunk := strings.Repeat("x", 250<<10)
	var prompt strings.Builder
	for i := 0; i < 5; i++ {
		name := "f" + string(rune('a'+i)) + ".txt"
		writeFile(t, cwd, name, chunk)
		prompt.WriteString("@" + name + " ")
	}
	got := expandMentions(prompt.String(), cwd, "")
	if !strings.Contains(got, "over-budget />") {
		t.Fatalf("budget note missing; expanded bytes = %d", len(got))
	}
}

func TestExpandMentionsTruncatesAtCapAndKeepsExactCapWhole(t *testing.T) {
	cwd := t.TempDir()
	writeFile(t, cwd, "exact.txt", strings.Repeat("Z", maxMentionBytes))
	writeFile(t, cwd, "big.txt", strings.Repeat("Q", maxMentionBytes+4096))
	exact := expandMentions("@exact.txt", cwd, "")
	if strings.Contains(exact, "truncated") || strings.Count(exact, "Z") != maxMentionBytes {
		t.Fatalf("a file of exactly the cap must stay whole (%d Z, truncated=%v)", strings.Count(exact, "Z"), strings.Contains(exact, "truncated"))
	}
	big := expandMentions("@big.txt", cwd, "")
	if !strings.Contains(big, "truncated at 256 KiB") || strings.Count(big, "Q") != maxMentionBytes {
		t.Fatalf("an oversized file must keep exactly the cap (%d Q)", strings.Count(big, "Q"))
	}
}
