package tui

import (
	"bufio"
	"bytes"
	"html"
	"strings"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	htmlrender "github.com/yuin/goldmark/renderer/html"
)

// mdToken is one styled word or a hard line break. Tokens are the unit the
// wrapper lays out, so ANSI sequences never count against the column budget.
// glue marks a word that touched the previous word in the source, so it is
// joined without a space; spaceAfter marks whitespace that followed the word.
type mdToken struct {
	text       string
	style      mdStyle
	brk        bool
	glue       bool
	spaceAfter bool
}

// inlineTokens renders the inline children of n into style-tagged tokens.
func (c *renderCtx) inlineTokens(n ast.Node, style mdStyle) []mdToken {
	var out []mdToken
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		c.inlineNode(child, style, &out)
	}
	return out
}

// textValue is the text of n with CommonMark backslash escapes and character
// references resolved, as goldmark's own HTML writer does. The writer
// HTML-escapes its output, so unescaping it again yields plain text. A
// reference can spell an escape sequence or a line break, so the decoded text
// is filtered here, after the source was.
func textValue(n *ast.Text, src []byte) string {
	raw := n.Segment.Value(src)
	if n.IsRaw() || !bytes.ContainsAny(raw, "\\&") {
		return string(raw)
	}
	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	htmlrender.DefaultWriter.Write(w, raw)
	w.Flush()
	return segmentText(html.UnescapeString(buf.String()))
}

func (c *renderCtx) inlineNode(n ast.Node, st mdStyle, out *[]mdToken) {
	switch node := n.(type) {
	case *ast.Text:
		appendTokenText(out, textValue(node, c.src), st)
		if node.SoftLineBreak() {
			markSpaceAfter(out)
		}
		if node.HardLineBreak() {
			*out = append(*out, mdToken{brk: true})
		}
	case *ast.String:
		appendTokenText(out, string(node.Value), st)
	case *ast.CodeSpan:
		var b strings.Builder
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			if t, ok := child.(*ast.Text); ok {
				b.Write(t.Segment.Value(c.src))
			}
		}
		text := strings.ReplaceAll(b.String(), "\n", " ")
		appendTokenText(out, text, st.with(c.styles().code))
	case *ast.Emphasis:
		next := c.styles().emphasis
		if node.Level >= 2 {
			next = c.styles().strong
		}
		c.inlineChildren(node, st.with(next), out)
	case *extast.Strikethrough:
		c.inlineChildren(node, st.with(c.styles().strike), out)
	case *ast.Link:
		linkStyle := c.styles().link
		c.inlineChildren(node, st.with(linkStyle), out)
		if dest := strings.TrimSpace(string(node.Destination)); dest != "" && !strings.HasPrefix(dest, "#") {
			*out = append(*out, mdToken{text: "(" + dest + ")", style: st.with(c.styles().dim)})
		}
	case *ast.Image:
		*out = append(*out, mdToken{text: "🖼", style: st.with(c.styles().dim), spaceAfter: true})
		c.inlineChildren(node, st.with(c.styles().link), out)
		if dest := strings.TrimSpace(string(node.Destination)); dest != "" {
			*out = append(*out, mdToken{text: "(" + dest + ")", style: st.with(c.styles().dim)})
		}
	case *ast.AutoLink:
		appendTokenText(out, string(node.URL(c.src)), st.with(c.styles().link))
	case *extast.TaskCheckBox:
		mark := "[ ]"
		if node.IsChecked {
			mark = "[x]"
		}
		appendTokenText(out, mark, st.with(c.styles().dim))
		markSpaceAfter(out)
	case *ast.RawHTML:
		// Tags are presentation, never content: drop them and keep the text
		// nodes between them.
	default:
		if n.HasChildren() {
			c.inlineChildren(n, st, out)
		}
	}
}

func (c *renderCtx) inlineChildren(n ast.Node, st mdStyle, out *[]mdToken) {
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		c.inlineNode(child, st, out)
	}
}

// appendTokenText splits s on whitespace and appends one token per word, so
// wrapping can reflow prose. Newlines become hard breaks. A first word that
// starts s, with no whitespace between it and the previous word, is glued to
// it.
func appendTokenText(out *[]mdToken, s string, st mdStyle) {
	start := -1
	touching := len(*out) > 0 && !(*out)[len(*out)-1].brk && !(*out)[len(*out)-1].spaceAfter
	flush := func(end int) {
		if start >= 0 && end > start {
			*out = append(*out, mdToken{text: s[start:end], style: st, glue: touching && start == 0})
			touching = false
		}
		start = -1
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r':
			flush(i)
		case '\n':
			flush(i)
			touching = false
			*out = append(*out, mdToken{brk: true})
		default:
			if start < 0 {
				start = i
			}
		}
	}
	flush(len(s))
	if s != "" && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\r' || s[len(s)-1] == '\n') {
		markSpaceAfter(out)
	}
}

// markSpaceAfter records that whitespace followed the last token.
func markSpaceAfter(out *[]mdToken) {
	if n := len(*out); n > 0 {
		(*out)[n-1].spaceAfter = true
	}
}

// joinTokens renders one line of tokens with single spaces between words.
func (c *renderCtx) joinTokens(tokens []mdToken) string {
	return c.joinTokensExtra(tokens, mdStyle{})
}

func (c *renderCtx) joinTokensExtra(tokens []mdToken, extra mdStyle) string {
	if len(tokens) == 0 {
		return ""
	}
	var b strings.Builder
	for i, tok := range tokens {
		if i > 0 && !tok.glue {
			b.WriteByte(' ')
		}
		style := tok.style
		if extra != (mdStyle{}) {
			style = style.with(extra)
		}
		b.WriteString(c.paint(style, tok.text))
	}
	return b.String()
}

// wrapTokens greedily fills lines of at most width columns. Words wider than
// the line are hard-split, and a style never spans a line break.
func (c *renderCtx) wrapTokens(tokens []mdToken, width int) []string {
	if width < 1 {
		width = 1
	}
	var lines []string
	var cur []mdToken
	curWidth := 0
	flush := func() {
		lines = append(lines, c.joinTokens(cur))
		cur = nil
		curWidth = 0
	}
	for _, tok := range tokens {
		if tok.brk {
			flush()
			continue
		}
		if tok.text == "" {
			continue
		}
		tw := displayWidth(tok.text)
		if curWidth > 0 {
			gap := 1
			if tok.glue {
				gap = 0
			}
			if curWidth+gap+tw <= width {
				cur = append(cur, tok)
				curWidth += gap + tw
				continue
			}
			flush()
		}
		if tw <= width {
			cur = append(cur, tok)
			curWidth = tw
			continue
		}
		chunks := hardWrap(tok.text, width)
		for i, chunk := range chunks {
			if i == len(chunks)-1 {
				cur = append(cur, mdToken{text: chunk, style: tok.style})
				curWidth = displayWidth(chunk)
				continue
			}
			lines = append(lines, c.paint(tok.style, chunk))
		}
	}
	if len(cur) > 0 || len(lines) == 0 {
		flush()
	}
	return lines
}

// tokensPlain is the unstyled text of a token slice, used for width
// calculations and for plain narrow-table stacks.
func tokensPlain(tokens []mdToken) string {
	var b strings.Builder
	for i, tok := range tokens {
		if tok.brk {
			b.WriteByte(' ')
			continue
		}
		if i > 0 && !tok.glue {
			b.WriteByte(' ')
		}
		b.WriteString(tok.text)
	}
	return b.String()
}
