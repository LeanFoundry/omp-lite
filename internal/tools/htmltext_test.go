package tools

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestExtractHTMLPreKeepsIndentAndClosesFence(t *testing.T) {
	page, err := ExtractHTMLText(strings.NewReader("<body><p>intro</p><pre>def f():\n    return   1\n</pre><p>after</p></body>"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := "intro\n\n```\ndef f():\n    return   1\n```\n\nafter"
	if page.Text != want {
		t.Fatalf("text = %q, want %q", page.Text, want)
	}
}

func TestExtractHTMLReportsLinkAndRowCaps(t *testing.T) {
	var doc strings.Builder
	doc.WriteString("<body>")
	for i := 0; i < htmlMaxLinks+5; i++ {
		fmt.Fprintf(&doc, `<p><a href="/p%d">page %d</a></p>`, i, i)
	}
	doc.WriteString("<table>")
	for i := 0; i < htmlMaxTable+7; i++ {
		fmt.Fprintf(&doc, "<tr><td>row %d</td><td>x</td></tr>", i)
	}
	doc.WriteString("</table></body>")
	page, err := ExtractHTMLText(strings.NewReader(doc.String()), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Links) != htmlMaxLinks || len(page.Tables) != htmlMaxTable || !page.Truncated {
		t.Fatalf("links=%d tables=%d truncated=%v", len(page.Links), len(page.Tables), page.Truncated)
	}
	out := FormatExtracted("https://example.test/", page)
	for _, want := range []string{"… 5 more links", "… 7 more rows"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output", want)
		}
	}
}

func TestExtractHTMLCollectsLinksInTableRows(t *testing.T) {
	page, err := ExtractHTMLText(strings.NewReader(`<table><tr><td><a href="/a">alpha</a></td><td>1</td></tr><tr><th><b><a href="/b">beta</a></b></th></tr></table>`), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Links) != 2 || page.Links[0].Href != "/a" || page.Links[1].Text != "beta" {
		t.Fatalf("links = %+v", page.Links)
	}
	if len(page.Tables) != 2 || page.Tables[0][0] != "alpha" {
		t.Fatalf("tables = %+v", page.Tables)
	}
}

func TestExtractHTMLTextCutKeepsRunesWhole(t *testing.T) {
	doc := "<body><p>" + strings.Repeat("\u4e2d", htmlMaxText/3+10) + "</p></body>"
	page, err := ExtractHTMLText(strings.NewReader(doc), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Truncated || !utf8.ValidString(page.Text) {
		t.Fatalf("truncated = %v, valid UTF-8 = %v", page.Truncated, utf8.ValidString(page.Text))
	}
}

func TestExtractHTMLTitleIsNotRepeatedInText(t *testing.T) {
	page, err := ExtractHTMLText(strings.NewReader("<html><head><title>Doc Title</title></head><body><p>body</p></body></html>"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != "Doc Title" || page.Text != "body" {
		t.Fatalf("title = %q, text = %q", page.Title, page.Text)
	}
}

func TestFormatExtractedMarksTruncatedText(t *testing.T) {
	doc := "<body><p>" + strings.Repeat("word ", htmlMaxText/5+10) + "</p></body>"
	page, err := ExtractHTMLText(strings.NewReader(doc), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if out := FormatExtracted("https://example.com/", page); !strings.Contains(out, "… text truncated") {
		t.Fatalf("no truncation marker in %d bytes of output", len(out))
	}
	page, err = ExtractHTMLText(strings.NewReader("<body><p>short</p></body>"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if out := FormatExtracted("https://example.com/", page); strings.Contains(out, "truncated") {
		t.Fatalf("unexpected marker: %q", out)
	}
}

// The whitespace between inline elements separates words and code tokens.
func TestExtractHTMLKeepsSpaceBetweenInlineElements(t *testing.T) {
	page, err := ExtractHTMLText(strings.NewReader("<body><p><b>Hello</b> <i>world</i></p><pre><span>def</span> <span>foo</span>():\n<span>    </span><span>return</span>\t<span>1</span></pre></body>"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	want := "Hello world\n\n```\ndef foo():\n    return\t1\n```"
	if page.Text != want {
		t.Fatalf("text = %q, want %q", page.Text, want)
	}
}
