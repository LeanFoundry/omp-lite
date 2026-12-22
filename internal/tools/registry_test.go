package tools

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCapOutputCutKeepsRunesWhole(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TEMP", t.TempDir())
	got := capOutput(testContext(t), "out.txt", strings.Repeat("é", 20), 15)
	head, _, _ := strings.Cut(got, "\n\n… output truncated")
	if !utf8.ValidString(head) || head != strings.Repeat("é", 7) {
		t.Fatalf("head = %q", head)
	}
}
