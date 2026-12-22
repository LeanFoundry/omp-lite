package tui

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func mdJoin(lines []string) string { return strings.Join(lines, "\n") }

// mdEnableColor neutralises the test shell's NO_COLOR/TERM=dumb environment
// so styled output can be asserted.
func mdEnableColor(t *testing.T) {
	t.Helper()
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	SetPlain(false)
}

func mdPlainLines(lines []string) string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = stripANSI(line)
	}
	return strings.Join(out, "\n")
}

func mdNoANSI(t *testing.T, lines []string) {
	t.Helper()
	for _, line := range lines {
		if strings.Contains(line, "\x1b") {
			t.Fatalf("ANSI escape in plain output: %q", line)
		}
	}
}

func mdWidths(t *testing.T, lines []string, width int) {
	t.Helper()
	for _, line := range lines {
		if got := displayWidth(line); got > width {
			t.Fatalf("line width %d > %d: %q", got, width, line)
		}
		if !utf8.ValidString(line) {
			t.Fatalf("invalid UTF-8: %q", line)
		}
	}
}

func mdHasBackground(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b || i+1 >= len(s) || s[i+1] != '[' {
			continue
		}
		j := i + 2
		for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';') {
			j++
		}
		if j >= len(s) || s[j] != 'm' {
			continue
		}
		for _, part := range strings.Split(s[i+2:j], ";") {
			n, _ := strconv.Atoi(part)
			if (n >= 40 && n <= 47) || (n >= 100 && n <= 107) {
				return true
			}
		}
	}
	return false
}

func TestMarkdownHeadingsAndInline(t *testing.T) {
	mdEnableColor(t)
	text := "# Title\n\nHello **bold** and *italic* and `code` and ~~gone~~ and [link](https://example.test/x)."
	lines := markdownLines(text, 80)
	joined := mdJoin(lines)
	plain := stripANSI(joined)
	for _, leak := range []string{"#", "**", "`", "~~", "]("} {
		if strings.Contains(plain, leak) {
			t.Fatalf("raw Markdown %q leaked: %q", leak, plain)
		}
	}
	for _, want := range []string{"Title", "bold", "italic", "code", "gone", "link", "https://example.test/x"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q in %q", want, plain)
		}
	}
	for _, style := range []string{"\x1b[38;5;75m", ansiBold, ansiItalic, "\x1b[38;5;114m", ansiStrike} {
		if !strings.Contains(joined, style) {
			t.Fatalf("missing style %q in %q", style, joined)
		}
	}
	if mdHasBackground(joined) {
		t.Fatalf("background colour emitted: %q", joined)
	}
	mdWidths(t, lines, 80)
}

func TestMarkdownResolvesBackslashEscapesAndEntities(t *testing.T) {
	mdEnableColor(t)
	plain := mdPlainLines(markdownLines("snake\\_case \\*not bold\\* R&amp;D &lt;b&gt; \\&amp; `a\\_b &amp;`", 80))
	want := "snake_case *not bold* R&D <b> &amp; a\\_b &amp;"
	if plain != want {
		t.Fatalf("got %q, want %q", plain, want)
	}
}

func TestMarkdownNestedLists(t *testing.T) {
	mdEnableColor(t)
	text := "- first\n- second\n  - nested\n  - deeper\n- third\n\n1. one\n2. two"
	lines := markdownLines(text, 60)
	plain := mdPlainLines(lines)
	for _, want := range []string{"• first", "• second", "• nested", "• deeper", "• third", "1. one", "2. two"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q in:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "\n- ") {
		t.Fatalf("raw list marker leaked:\n%s", plain)
	}
	mdWidths(t, lines, 60)
}

func TestMarkdownTableAligned(t *testing.T) {
	mdEnableColor(t)
	text := "| Name | Qty |\n|:-----|----:|\n| alpha | 3 |\n| βeta | 12 |"
	lines := markdownLines(text, 80)
	joined := mdJoin(lines)
	plain := stripANSI(joined)
	if strings.Contains(plain, "|") {
		t.Fatalf("raw table pipe leaked:\n%s", plain)
	}
	for _, want := range []string{"Name", "Qty", "alpha", "βeta", "│", "─"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q in:\n%s", want, plain)
		}
	}
	if !strings.Contains(joined, ansiBold+"Name") {
		t.Fatalf("header not bold: %q", joined)
	}
	mdWidths(t, lines, 80)
	var widths []int
	for _, line := range lines {
		widths = append(widths, displayWidth(line))
	}
	for i := 1; i < len(widths); i++ {
		if widths[i] != widths[0] {
			t.Fatalf("table rows misaligned: %v\n%s", widths, plain)
		}
	}
}

func TestMarkdownNarrowTableStacks(t *testing.T) {
	mdEnableColor(t)
	text := "| Name | Description | Owner | State |\n|---|---|---|---|\n| a | b | c | d |"
	lines := markdownLines(text, 24)
	plain := mdPlainLines(lines)
	if strings.Contains(plain, "│") {
		t.Fatalf("narrow table should stack, got columns:\n%s", plain)
	}
	if !strings.Contains(plain, "Name: a") {
		t.Fatalf("stacked row missing labelled value:\n%s", plain)
	}
	mdWidths(t, lines, 24)
}

func TestMarkdownWideTableStacksWithoutClipping(t *testing.T) {
	mdEnableColor(t)
	text := "| Path | Note |\n|---|---|\n| /a/b | " + strings.Repeat("word ", 20) + "|"
	lines := markdownLines(text, 60)
	plain := mdPlainLines(lines)
	if strings.Contains(plain, "│") || strings.Contains(plain, "...") {
		t.Fatalf("wide table clipped instead of stacking:\n%s", plain)
	}
	if got := strings.Count(plain, "word"); got != 20 {
		t.Fatalf("stacked table lost content: %d/20 words\n%s", got, plain)
	}
	mdWidths(t, lines, 60)
}

func TestMarkdownFencedCodeIsLiteral(t *testing.T) {
	mdEnableColor(t)
	text := "```go\nfmt.Println(\"**not bold**\")\n\tif x {\n```"
	lines := markdownLines(text, 60)
	joined := mdJoin(lines)
	if strings.Contains(joined, "```") {
		t.Fatalf("fence marker leaked: %q", joined)
	}
	if !strings.Contains(joined, `fmt.Println("**not bold**")`) {
		t.Fatalf("code text altered: %q", joined)
	}
	if strings.Contains(joined, ansiBold) {
		t.Fatalf("code interior was emphasised: %q", joined)
	}
	if strings.Contains(joined, "\t") {
		t.Fatalf("tab not expanded: %q", joined)
	}
	mdWidths(t, lines, 60)
}

func TestMarkdownOpenFenceStaysPlain(t *testing.T) {
	mdEnableColor(t)
	text := "```go\n**literal** text\n"
	lines := markdownLines(text, 60)
	joined := mdJoin(lines)
	if !strings.Contains(joined, "**literal**") {
		t.Fatalf("open fence content was interpreted: %q", joined)
	}
	if strings.Contains(joined, ansiBold) {
		t.Fatalf("open fence was styled: %q", joined)
	}
}

func TestMarkdownNestedOpenFenceStaysPlain(t *testing.T) {
	mdEnableColor(t)
	text := "- item\n  ```go\n  **literal**\n"
	lines := markdownLines(text, 60)
	joined := mdJoin(lines)
	if !strings.Contains(joined, "**literal**") {
		t.Fatalf("nested open fence content was interpreted: %q", joined)
	}
	if strings.Contains(joined, ansiBold) {
		t.Fatalf("nested open fence was styled: %q", joined)
	}
}

func TestMarkdownIncompleteTableStaysPlain(t *testing.T) {
	mdEnableColor(t)
	text := "| a | b |\n| not a delimiter |"
	lines := markdownLines(text, 60)
	plain := mdJoin(lines)
	if !strings.Contains(plain, "| a | b |") {
		t.Fatalf("incomplete table was not left literal: %q", plain)
	}
	if strings.Contains(plain, "│") {
		t.Fatalf("incomplete table rendered as a table: %q", plain)
	}
}

func TestMarkdownDiffs(t *testing.T) {
	mdEnableColor(t)
	text := "```diff\n@@ -1 +1 @@\n-old\n+new\n```"
	lines := markdownLines(text, 60)
	joined := mdJoin(lines)
	for _, want := range []string{ansiDim + "@@", ansiRed + "-old", ansiGreen + "+new"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing diff style %q in %q", want, joined)
		}
	}
	if strings.Contains(joined, "```") {
		t.Fatalf("fence marker leaked: %q", joined)
	}

	raw := "--- a.txt\n+++ b.txt\n@@ -1 +1 @@\n-old\n+new"
	lines = markdownLines(raw, 60)
	joined = mdJoin(lines)
	if !strings.Contains(joined, ansiGreen+"+new") || !strings.Contains(joined, ansiRed+"-old") {
		t.Fatalf("unfenced diff not coloured: %q", joined)
	}
}

func TestMarkdownWidthsAndUnicode(t *testing.T) {
	mdEnableColor(t)
	text := "# 見出し e\u0301mphasis 🚀\n\n" +
		"- 日本語のテキストと emoji 🚀 and combining e\u0301\n" +
		"- **太字** and a very long token " + strings.Repeat("x", 150) + "\n\n" +
		"| 名前 | 数量 |\n|------|------|\n| 日本語 | 12 |\n| cell | " + strings.Repeat("y", 80) + " |"
	for _, width := range []int{40, 60, 80, 120, 200} {
		lines := markdownLines(text, width)
		mdWidths(t, lines, width)
		if joined := mdJoin(lines); mdHasBackground(joined) {
			t.Fatalf("width %d: background colour emitted", width)
		}
		if !strings.Contains(mdJoin(lines), "e\u0301") {
			t.Fatalf("width %d: combining mark split from base", width)
		}
		if got := displayWidth("🚀"); got != 2 {
			t.Fatalf("emoji width = %d, want 2", got)
		}
	}
}

func TestMarkdownPlainModeStripsStyling(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	SetPlain(false)
	defer SetPlain(false)
	text := "# Heading\n\n**bold** `code` ~~gone~~ [link](https://example.test)\n\n```diff\n@@ -1 +1 @@\n-old\n+new\n```\n\n| a | b |\n|---|---|\n| 1 | 2 |"
	lines := markdownLines(text, 80)
	mdNoANSI(t, lines)
	plain := mdJoin(lines)
	for _, want := range []string{"Heading", "bold", "code", "gone", "https://example.test", "+new", "-old"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("plain output missing %q:\n%s", want, plain)
		}
	}
}

func TestMarkdownSetPlainForcesPlainOutput(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	SetPlain(true)
	defer SetPlain(false)
	lines := markdownLines("**bold** and `code`", 40)
	mdNoANSI(t, lines)
	if !strings.Contains(mdJoin(lines), "bold") {
		t.Fatalf("text lost in plain mode: %#v", lines)
	}
}

func TestMarkdownIndentedLineContinuesAParagraph(t *testing.T) {
	if blocks := splitMarkdownBlocks("prose line\n    indented continuation"); len(blocks) != 1 {
		t.Fatalf("a lazy continuation split the paragraph into %d blocks", len(blocks))
	}
	if blocks := splitMarkdownBlocks("prose line\n\n    code"); len(blocks) != 2 {
		t.Fatalf("indented code after a blank line is %d blocks, want 2", len(blocks))
	}
}

func TestMarkdownPathologicalBlocksFallBackToPlainText(t *testing.T) {
	mdEnableColor(t)
	deep := strings.Repeat(">", mdParseMaxQuoteDepth+1) + " x"
	if got := mdPlainLines(markdownLines(deep, 200)); got != deep {
		t.Fatalf("deep quote was parsed: %q", got)
	}
	huge := "- " + strings.Repeat("item\n- ", mdParseMaxBytes/7)
	if lines := markdownLines(huge, 40); len(lines) == 0 || !strings.HasPrefix(stripANSI(lines[0]), "- item") {
		t.Fatalf("huge list was parsed: %d lines", len(lines))
	}
}

func TestMarkdownCacheSkipsBlocksOverTheByteCap(t *testing.T) {
	r := NewRenderer()
	r.store(mdBlockKey{raw: strings.Repeat("x", mdCacheMaxBytes+1), width: 72}, []string{"x"})
	if len(r.cache) != 0 || r.bytes != 0 {
		t.Fatalf("oversized block cached: %d entries, %d bytes", len(r.cache), r.bytes)
	}
}

func TestMarkdownCacheReusesFinishedBlocks(t *testing.T) {
	mdEnableColor(t)
	r := NewRenderer()
	base := "alpha paragraph\n\nbeta paragraph\n\ngamma"
	if lines := r.Render(base, 72); len(lines) == 0 {
		t.Fatal("no output")
	}
	firstParses, firstHits := r.parses, r.hits
	if firstParses != 3 {
		t.Fatalf("first render parses = %d, want 3", firstParses)
	}
	if firstHits != 0 {
		t.Fatalf("first render hits = %d, want 0", firstHits)
	}
	r.Render(base+" tail", 72)
	if got := r.parses - firstParses; got != 1 {
		t.Fatalf("streaming re-parsed %d blocks, want 1", got)
	}
	if got := r.hits - firstHits; got != 2 {
		t.Fatalf("streaming hit %d cached blocks, want 2", got)
	}
	hits := r.hits
	r.Render(base+" tail", 60)
	if got := r.hits - hits; got != 0 {
		t.Fatalf("width change reused %d wrong-width blocks", got)
	}
}

func TestRenderAssistantMatchesMarkdownLines(t *testing.T) {
	mdEnableColor(t)
	text := "## heading\n\n- item with **bold**"
	got := renderAssistant(text, 50)
	want := markdownLines(text, 50)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("renderAssistant differs from markdownLines")
	}
	mdWidths(t, got, 50)
}

func TestMarkdownColorDepth(t *testing.T) {
	// NO_COLOR wins over every depth.
	t.Setenv("NO_COLOR", "1")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	if got := markdownLines("**bold**", 40); strings.Contains(strings.Join(got, ""), "\x1b[") {
		t.Fatalf("NO_COLOR still styled: %q", got)
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("COLORTERM", "truecolor")
	t.Setenv("TERM", "xterm-256color")
	if got := strings.Join(markdownLines("**bold** and `code`", 40), ""); !strings.Contains(got, "\x1b[38;2;") {
		t.Fatalf("truecolor path missing: %q", got)
	}

	t.Setenv("COLORTERM", "")
	t.Setenv("TERM", "xterm-256color")
	if got := strings.Join(markdownLines("**bold** and `code`", 40), ""); !strings.Contains(got, "\x1b[38;5;") {
		t.Fatalf("256-color path missing: %q", got)
	}

	t.Setenv("COLORTERM", "")
	t.Setenv("TERM", "xterm")
	if got := strings.Join(markdownLines("**bold** and `code`", 40), ""); !strings.Contains(got, "\x1b[1m") || strings.Contains(got, "\x1b[38;") {
		t.Fatalf("16-color path wrong: %q", got)
	}
}

func TestMarkdownGolden(t *testing.T) {
	mdEnableColor(t)
	golden, err := os.ReadFile("testdata/tui/markdown.golden")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	text := "# Plan\n\nA short **bold** paragraph with `code`.\n\n- first\n  - nested\n- second\n\n| Name | Value |\n|:--|--:|\n| alpha | 1 |\n| beta | 22 |\n\n```go\nfunc main() { fmt.Println(\"hi\") }\n```\n\n```diff\n-old\tline\n+new\tline\n```\n"
	got := stripANSI(strings.Join(markdownLines(text, 60), "\n"))
	want := strings.TrimRight(string(golden), "\n")
	if got != want {
		t.Fatalf("golden mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestMarkdownGoldenWidths(t *testing.T) {
	text := "# Plan\n\nA short **bold** paragraph with `code`.\n\n- first\n  - nested\n- second\n\n| Name | Value |\n|:--|--:|\n| alpha | 1 |\n| beta | 22 |\n\n```go\nfunc main() { fmt.Println(\"hi\") }\n```\n\n```diff\n-old\tline\n+new\tline\n```\n"
	for _, width := range []int{40, 60, 80, 120, 200} {
		golden, err := os.ReadFile(fmt.Sprintf("testdata/tui/markdown-%d.golden", width))
		if err != nil {
			t.Fatalf("read %d golden: %v", width, err)
		}
		t.Setenv("NO_COLOR", "1")
		got := strings.Join(markdownLines(text, width), "\n")
		want := strings.TrimRight(string(golden), "\n")
		if got != want {
			t.Fatalf("width %d golden mismatch:\n--- got ---\n%s\n--- want ---\n%s", width, got, want)
		}
	}
}

func TestSplitMarkdownBlocksClosesFenceWithMatchingMarkerAndLength(t *testing.T) {
	for name, tc := range map[string]struct {
		text string
		want int // blocks
	}{
		"longer opener ignores shorter fence": {"````md\n```go\nx\n```\n````\n\nafter", 2},
		"tilde does not close backticks":      {"```\ncode\n~~~\nmore\n```\n\nafter", 2},
		"longer closer closes":                {"```\ncode\n`````\n\nafter", 2},
	} {
		blocks := splitMarkdownBlocks(tc.text)
		if len(blocks) != tc.want {
			t.Errorf("%s: %d blocks, want %d: %+v", name, len(blocks), tc.want, blocks)
			continue
		}
		if blocks[0].openFence || !strings.HasPrefix(blocks[1].raw, "after") {
			t.Errorf("%s: fence split early: %+v", name, blocks)
		}
	}
}

func TestFenceOpenRejectsBacktickInfoStringWithBackticks(t *testing.T) {
	if _, _, _, ok := fenceOpen("```x```"); ok {
		t.Fatal("a backtick fence whose info string holds a backtick is not a fence")
	}
	if _, _, _, ok := fenceOpen("~~~x```"); !ok {
		t.Fatal("a tilde fence may carry backticks in its info string")
	}
}

func TestMarkdownHTMLBlockKeepsTextAfterUnmatchedAngle(t *testing.T) {
	mdEnableColor(t)
	plain := mdPlainLines(markdownLines("<div>\na < b\n</div>", 60))
	if !strings.Contains(plain, "a < b") {
		t.Fatalf("text after a lone '<' was dropped:\n%s", plain)
	}
	if got := stripHTMLTags("<b>bold</b> x"); got != "bold x" {
		t.Fatalf("stripHTMLTags = %q", got)
	}
	if got := stripHTMLTags("<p>a < b and c > d</p>"); got != "a < b and c > d" {
		t.Fatalf("stripHTMLTags dropped literal comparison text: %q", got)
	}
}

func TestMarkdownPlainDiffIsCapped(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("TERM", "xterm-256color")
	SetPlain(false)
	defer SetPlain(false)
	var b strings.Builder
	b.WriteString("```diff\n@@ -1 +1 @@\n")
	for i := 0; i < diffLineCap+50; i++ {
		b.WriteString("+line\n")
	}
	b.WriteString("```")
	lines := markdownLines(b.String(), 80)
	if len(lines) > diffLineCap+1 {
		t.Fatalf("plain diff has %d lines, want at most %d", len(lines), diffLineCap+1)
	}
	if last := lines[len(lines)-1]; !strings.Contains(last, "more diff lines") {
		t.Fatalf("last line = %q, want the more-lines marker", last)
	}
}

func TestMarkdownOrderedListKeepsZeroStart(t *testing.T) {
	mdEnableColor(t)
	plain := mdPlainLines(markdownLines("0. zero\n1. one\n2. two", 60))
	for _, want := range []string{"0. zero", "1. one", "2. two"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q in:\n%s", want, plain)
		}
	}
}

func TestMarkdownListItemKeepsBulletBeforeBlankFirstLine(t *testing.T) {
	mdEnableColor(t)
	plain := mdPlainLines(markdownLines("- first\n-\n  ```\n\n  code\n  ```\n- last", 60))
	if got := strings.Count(plain, "•"); got != 3 {
		t.Fatalf("bullets = %d, want 3:\n%s", got, plain)
	}
}

func TestMarkdownInlineKeepsSourceSpacing(t *testing.T) {
	mdEnableColor(t)
	for _, tc := range []struct{ src, want string }{
		{"*a*b", "ab"},
		{"**bold**text", "boldtext"},
		{"`cmd`--flag", "cmd--flag"},
		{"x **bold** y", "x bold y"},
		{"soft\nbreak and `code`.", "soft break and code."},
		{"a **b**, c", "a b, c"},
		{"[k](https://e.test/x) next", "k (https://e.test/x) next"},
		{"![alt](p.png) end", "🖼 alt (p.png) end"},
		{"- [x] done", "• [x] done"},
	} {
		if got := mdPlainLines(markdownLines(tc.src, 60)); got != tc.want {
			t.Fatalf("%q rendered %q, want %q", tc.src, got, tc.want)
		}
	}
	// Glued words count no gap column when wrapping.
	if lines := markdownLines("`ab`cd `ef`", 5); len(lines) != 2 || mdPlainLines(lines) != "abcd\nef" {
		t.Fatalf("wrapped = %q", mdPlainLines(lines))
	}
}

func TestMarkdownStackedTableEmptyRowAddsNoBlankLine(t *testing.T) {
	mdEnableColor(t)
	text := "| Name | Description | Owner | State |\n|---|---|---|---|\n| a | b | c | d |\n| | | | |\n| e | f | g | h |"
	plain := mdPlainLines(markdownLines(text, 24))
	if strings.Contains(plain, "\n\n\n") {
		t.Fatalf("empty row left two blank lines:\n%q", plain)
	}
	if !strings.Contains(plain, "Name: e") {
		t.Fatalf("row after the empty one missing:\n%s", plain)
	}
}

// Character references are decoded after Render sanitized the source, so the
// decoded text must be filtered again before it reaches the terminal.
func TestRenderSanitizesDecodedCharacterReferences(t *testing.T) {
	SetPlain(true)
	defer SetPlain(false)
	const osc = "&#27;]52;c;QUJD&#7;"
	for name, src := range map[string]string{
		"paragraph":  "a " + osc + " b",
		"hex":        "a &#x1b;[2J &#x9b;2J b",
		"heading":    "# t " + osc,
		"link text":  "[t " + osc + "](http://example.com)",
		"image alt":  "![t " + osc + "](x.png)",
		"emphasis":   "**" + osc + "** and ~~" + osc + "~~",
		"list":       "- item " + osc,
		"quote":      "> quoted " + osc,
		"table cell": "| a | b |\n|---|---|\n| " + osc + " | c |",
	} {
		out := strings.Join(NewRenderer().Render(src, 80), "\n")
		if strings.ContainsAny(out, "\x1b\x07\u009b") {
			t.Errorf("%s: control bytes reached the output: %q", name, out)
		}
	}
	// A decoded line break stays a space: it must not split a heading or cell.
	lines := NewRenderer().Render("# one&#10;two&#13;three", 80)
	if len(lines) != 1 || lines[0] != "one two three" {
		t.Fatalf("decoded line breaks = %q", lines)
	}
}
