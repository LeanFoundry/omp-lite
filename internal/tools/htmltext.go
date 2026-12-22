package tools

import (
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// ExtractedHTML is the readable projection of one HTML document.
type ExtractedHTML struct {
	Title       string
	Description string
	Text        string
	Links       []HTMLLink
	Tables      [][]string
	MoreLinks   int // links past htmlMaxLinks that were not kept
	MoreRows    int // table rows past htmlMaxTable that were not kept
	Truncated   bool
	// TextTruncated reports that Text was cut short: the input passed
	// maxBytes or the collapsed text passed htmlMaxText.
	TextTruncated bool
}

// HTMLLink is one anchor's text and absolute target.
type HTMLLink struct {
	Text string
	Href string
}

const (
	htmlMaxText  = 256 << 10
	htmlMaxLinks = 200
	htmlMaxTable = 50
)

// runeBoundary returns the largest index <= n at which s does not split a
// UTF-8 sequence, so s[:runeBoundary(s, n)] stays valid when s is.
func runeBoundary[T ~string | ~[]byte](s T, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for back := 0; back < utf8.UTFMax && n > 0 && !utf8.RuneStart(s[n]); back++ {
		n--
	}
	return n
}

// ExtractHTMLText parses HTML and returns readable text, links, tables, and
// metadata without executing scripts or following anything.
func ExtractHTMLText(r io.Reader, maxBytes int64) (ExtractedHTML, error) {
	return ExtractHTML(r, nil, maxBytes)
}

// ExtractHTML is ExtractHTMLText with a base URL for link resolution.
func ExtractHTML(r io.Reader, base *url.URL, maxBytes int64) (ExtractedHTML, error) {
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	limited := io.LimitReader(r, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return ExtractedHTML{}, err
	}
	truncated := int64(len(data)) > maxBytes
	if truncated {
		data = data[:maxBytes]
	}
	doc, err := html.Parse(strings.NewReader(string(data)))
	if err != nil {
		return ExtractedHTML{}, fmt.Errorf("parse HTML: %w", err)
	}
	textTruncated := truncated
	extractor := &htmlExtractor{base: base, tables: [][]string{}}
	extractor.walk(doc)
	text := collapseHTMLText(extractor.builder.String())
	if len(text) > htmlMaxText {
		text = text[:runeBoundary(text, htmlMaxText)]
		truncated = true
		textTruncated = true
	}
	return ExtractedHTML{
		Title:         strings.TrimSpace(extractor.title),
		Description:   strings.TrimSpace(extractor.description),
		Text:          strings.TrimSpace(text),
		Links:         extractor.links,
		Tables:        extractor.tables,
		MoreLinks:     extractor.moreLinks,
		MoreRows:      extractor.moreRows,
		Truncated:     truncated || extractor.moreLinks > 0 || extractor.moreRows > 0,
		TextTruncated: textTruncated,
	}, nil
}

type htmlExtractor struct {
	base        *url.URL
	builder     strings.Builder
	title       string
	description string
	inTitle     bool
	links       []HTMLLink
	tables      [][]string
	moreLinks   int
	moreRows    int
}

func (e *htmlExtractor) walk(node *html.Node) {
	switch node.Type {
	case html.ElementNode:
		switch node.Data {
		case "script", "style", "noscript", "template", "svg", "canvas":
			return
		case "title":
			e.inTitle = true
			defer func() { e.inTitle = false }()
		case "meta":
			if name := attr(node, "name"); strings.EqualFold(name, "description") {
				e.description = attr(node, "content")
			}
			return
		case "a":
			e.addLink(node)
		case "td", "th":
			e.builder.WriteString(strings.TrimSpace(textContent(node)))
			e.builder.WriteString(" | ")
			return
		case "tr":
			var cells []string
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				if child.Type == html.ElementNode && (child.Data == "td" || child.Data == "th") {
					cells = append(cells, strings.TrimSpace(textContent(child)))
					e.collectLinks(child)
				}
			}
			if len(cells) > 0 {
				if len(e.tables) < htmlMaxTable {
					e.tables = append(e.tables, cells)
				} else {
					e.moreRows++
				}
			}
			e.builder.WriteByte('\n')
			return
		case "br":
			e.builder.WriteByte('\n')
		case "p", "div", "section", "article", "header", "footer", "main", "ul", "ol", "table", "blockquote", "form", "fieldset":
			e.builder.WriteByte('\n')
		case "li":
			e.builder.WriteString("\n- ")
		case "h1", "h2", "h3", "h4", "h5", "h6":
			e.builder.WriteByte('\n')
			e.builder.WriteString(strings.Repeat("#", int(node.Data[1]-'0')))
			e.builder.WriteByte(' ')
		case "pre":
			e.builder.WriteString("\n```\n")
		}
	case html.TextNode:
		text := node.Data
		if e.inTitle {
			e.title += text
			return
		}
		e.builder.WriteString(text)
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		e.walk(child)
	}
	if node.Type == html.ElementNode {
		switch node.Data {
		case "p", "div", "section", "article", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote":
			e.builder.WriteByte('\n')
		case "pre":
			e.builder.WriteString("\n```\n")
		}
	}
}

func (e *htmlExtractor) addLink(node *html.Node) {
	text := strings.TrimSpace(textContent(node))
	href := attr(node, "href")
	if href == "" || text == "" {
		return
	}
	if e.base != nil {
		if resolved, err := e.base.Parse(href); err == nil {
			href = resolved.String()
		}
	}
	if len(e.links) < htmlMaxLinks {
		e.links = append(e.links, HTMLLink{Text: text, Href: href})
	} else {
		e.moreLinks++
	}
}

// collectLinks adds the anchors below node; the tr case reads its cells
// without walking them.
func (e *htmlExtractor) collectLinks(node *html.Node) {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type != html.ElementNode {
			continue
		}
		switch child.Data {
		case "script", "style", "noscript", "template", "svg", "canvas":
		case "a":
			e.addLink(child)
		default:
			e.collectLinks(child)
		}
	}
}

func attr(node *html.Node, name string) string {
	for _, a := range node.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val
		}
	}
	return ""
}

func textContent(node *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
		}
		if n.Type == html.ElementNode && (n.Data == "script" || n.Data == "style") {
			return
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return b.String()
}

func collapseHTMLText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	blank := false
	inFence := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "```" {
			if inFence {
				for len(out) > 0 && out[len(out)-1] == "" {
					out = out[:len(out)-1]
				}
			}
			inFence = !inFence
			blank = false
			out = append(out, "```")
			continue
		}
		if inFence {
			out = append(out, strings.TrimRight(line, " \t"))
			continue
		}
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			if !blank && len(out) > 0 {
				out = append(out, "")
			}
			blank = true
			continue
		}
		blank = false
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// FormatExtracted renders extracted HTML for a fetch result.
func FormatExtracted(sourceURL string, page ExtractedHTML) string {
	var b strings.Builder
	if page.Title != "" {
		fmt.Fprintf(&b, "# %s\n", page.Title)
	} else {
		b.WriteString("# (untitled)\n")
	}
	fmt.Fprintf(&b, "URL: %s\n", sourceURL)
	if page.Description != "" {
		fmt.Fprintf(&b, "Description: %s\n", page.Description)
	}
	b.WriteString("\n")
	if page.Text != "" {
		b.WriteString(page.Text)
		b.WriteString("\n")
	}
	if page.TextTruncated {
		b.WriteString("… text truncated\n")
	}
	if len(page.Links) > 0 {
		b.WriteString("\n## Links\n")
		for _, link := range page.Links {
			fmt.Fprintf(&b, "- %s <%s>\n", link.Text, link.Href)
		}
		if page.MoreLinks > 0 {
			fmt.Fprintf(&b, "… %d more links not shown\n", page.MoreLinks)
		}
	}
	if len(page.Tables) > 0 {
		b.WriteString("\n## Tables\n")
		for _, row := range page.Tables {
			b.WriteString("| ")
			b.WriteString(strings.Join(row, " | "))
			b.WriteString(" |\n")
		}
		if page.MoreRows > 0 {
			fmt.Fprintf(&b, "… %d more rows not shown\n", page.MoreRows)
		}
	}
	return b.String()
}
