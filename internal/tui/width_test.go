package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// Bubble Tea cuts each line at the terminal width by its own measure, so layout
// has to count emoji the same way.
func TestDisplayWidthAgreesWithBubbleTea(t *testing.T) {
	for _, s := range []string{
		"✅", "❌", "⭐", "⚡", "⌚", "⚠️", "❤️", "👍🏽", "日本", "한", "é", "plain", "\x1b[31m✅\x1b[0m",
	} {
		if got, want := displayWidth(s), ansi.StringWidth(s); got != want {
			t.Errorf("displayWidth(%+q) = %d, Bubble Tea counts %d", s, got, want)
		}
	}
	lines := NewRenderer().Render("| state | note |\n|---|---|\n| ✅ done | ⚠️ |\n| ❌ | fine |", 40)
	if len(lines) == 0 {
		t.Fatal("no table")
	}
	for _, line := range lines {
		if got, want := ansi.StringWidth(line), ansi.StringWidth(lines[0]); got != want {
			t.Errorf("table edge moved: %d columns, want %d:\n%s", got, want, strings.Join(lines, "\n"))
			break
		}
	}
}
