package tui

import (
	"strings"
	"testing"
)

func TestRenderInfoAndErrorSplitEmbeddedNewlines(t *testing.T) {
	text := "line one\nline two\n\nline four"
	for name, lines := range map[string][]string{
		"info":  renderInfo(text, 40),
		"error": renderError(text, 40),
	} {
		if len(lines) != 4 {
			t.Fatalf("%s: %d lines, want 4: %q", name, len(lines), lines)
		}
		for _, line := range lines {
			if strings.Contains(line, "\n") {
				t.Fatalf("%s: line holds a newline: %q", name, line)
			}
		}
	}
	if first := renderError(text, 40)[0]; !strings.Contains(first, "! line one") {
		t.Fatalf("error prefix missing: %q", first)
	}
}

func TestSanitizeDropsC1Controls(t *testing.T) {
	if got := sanitize("a\u009b31mb\u009d0;title\u0007c\u0085d"); got != "a31mb0;titlecd" {
		t.Fatalf("sanitize = %q", got)
	}
}

func TestSkipEscapeHandlesDesignatorsAndStringSequences(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"a\x1b(Bb", "ab"},
		{"a\x1b%Gb", "ab"},
		{"a\x1b#8b", "ab"},
		{"a\x1b7b", "ab"},
		{"a\x1bPq#0;2;0\x1b\\b", "ab"},
		{"a\x1b_Gf=100;AAAA\x1b\\b", "ab"},
		{"a\x1b^private\u009cb", "ab"},
		{"a\x1bXjunk\x1b\\b", "ab"},
		{"a\x1b[31mb\x1b]0;t\x07c", "abc"},
	} {
		if got := sanitize(tc.in); got != tc.want {
			t.Fatalf("sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := stripANSI(tc.in); got != tc.want {
			t.Fatalf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
