package tui

import (
	"math/rand"
	"strings"
	"testing"

	"omp-lite/internal/agent"
)

// A delta must cost what it adds, not what was streamed before it: the work of
// one delta and its frame, counted in allocations, stays flat as the answer or
// the reasoning grows.
func TestStreamingDeltaCostDoesNotGrowWithTheText(t *testing.T) {
	cases := []struct {
		name, kind, open, unit, delta string
		literal                       bool
	}{
		{name: "reasoning lines", kind: "thinking", unit: "a thought on its own line\n", delta: "more "},
		{name: "one long reasoning line", kind: "thinking", unit: "a thought that never ends a line ", delta: "more "},
		{name: "one long reasoning word", kind: "thinking", unit: "Zm9vYmFyYmF6cXV4Zm9vYmFyYmF6cXV4", delta: "QUJD"},
		{name: "paragraphs", kind: "text", unit: "a finished paragraph\n\n", delta: "more "},
		{name: "open code fence", kind: "text", open: "```go\n", unit: "x := 1\n", delta: "y := 2\n"},
		{name: "literal text", kind: "text", unit: "a literal line\n", delta: "more ", literal: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			SetMarkdown(!c.literal)
			defer SetMarkdown(true)
			cost := func(units int) float64 {
				rt, _ := newTestRuntime(t, fakeProvider{})
				m := newTestModel(t, rt)
				send := func(delta string) {
					m.Update(streamMsg{ev: agent.StreamEvent{Type: c.kind, Delta: delta}})
					m.View()
				}
				send(c.open + strings.Repeat(c.unit, units))
				return testing.AllocsPerRun(20, func() { send(c.delta) })
			}
			small, large := cost(50), cost(2000)
			if large > small+100 {
				t.Fatalf("allocations per delta grew from %.0f to %.0f with 40 times the text", small, large)
			}
		})
	}
}

// Rendering as the text arrives shows, at every step, what rendering it all at
// once would.
func TestStreamedRenderMatchesAOneShotRender(t *testing.T) {
	answer := strings.Join([]string{
		"# Title", "",
		"A paragraph with **bold**, a [link](http://example.com) and &amp; that wraps past the narrow width of this test.",
		"continued on a second line", "#hashtag stays in the paragraph", "",
		"- one", "- two", "", "  more of two", "", "1", "1. ordered", "",
		"> quoted", "> ```", "> in quote", "", "",
		"```go", "func main() {", "", "\tprintln(\"a very long line of code that has to be cut at the width\")", "}", "```",
		"after the fence", "h | h", "--|--", "c | d", "",
		"~~~~", "~~~", "still fenced", "~~~~", "Setext", "===", "",
		"    indented code", "", "    more code", "",
		"col\x1b[31mored\x1b]0;title\x07 text\r\nwith CRLF ✅", "",
		"```diff", "@@ -1 +1 @@", "-a", "+b", "```", "", "```", "never closed", "",
	}, "\n")
	reasoning := "\n\nfirst thought\n  indented   with   runs of spaces and a-word-far-longer-than-the-width-of-the-terminal-here then more\n" +
		strings.Repeat("x", 100) + "  tail words after the long one\n日本語の長い行です日本語の長い行です日本語 ✅ done \x1b[2Jcleared\n\nlast"
	// Words and runs of spaces of every length around the width.
	random := rand.New(rand.NewSource(1))
	var words strings.Builder
	for range 150 {
		words.WriteString(strings.Repeat("w", []int{0, 1, 3, 7, 14, 28, 29, 30, 31, 65}[random.Intn(10)]))
		words.WriteString(strings.Repeat(" ", []int{1, 1, 1, 2, 3, 31}[random.Intn(6)]))
		if random.Intn(12) == 0 {
			words.WriteByte('\n')
		}
	}
	for _, markdown := range []bool{true, false} {
		SetMarkdown(markdown)
		for _, step := range []int{1, 3, 11} {
			for name, text := range map[string]string{"answer": answer, "reasoning": reasoning, "words": words.String()} {
				stream := &streamRender{answer: name == "answer"}
				runes := []rune(text)
				for end := 0; end < len(runes); {
					end = minInt(end+step, len(runes))
					prefix := string(runes[:end])
					if strings.HasSuffix(prefix, "\r") {
						continue // waits for the byte that may pair with it
					}
					var want []string
					if stream.answer {
						want = NewRenderer().Render(prefix, 30)
					} else {
						want = renderThinking(prefix, 30)
					}
					for i := range want {
						want[i] = trimStyled(want[i], 30)
					}
					if got := stream.lines(prefix, 30); strings.Join(got, "\n") != strings.Join(want, "\n") || len(got) != len(want) {
						t.Fatalf("%s (markdown %v, step %d) after %q:\ngot  %q\nwant %q", name, markdown, step, prefix, got, want)
					}
				}
			}
		}
	}
	SetMarkdown(true)
}
