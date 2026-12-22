package tui

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

// markdownParser understands CommonMark plus the GFM extensions the
// transcript uses: tables, strikethrough, task lists and autolinks.
var markdownParser = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()

// mdBlock is one top-level Markdown block. Splitting at block boundaries lets
// the renderer cache finished blocks by their own source text, so a streaming
// assistant row only re-parses the block it is still growing.
type mdBlock struct {
	raw       string
	openFence bool
}

// Renderer renders Markdown to styled terminal lines. Finished blocks are
// cached by raw text, width and plain mode; the final (possibly streaming)
// block is deliberately not cached so the cache never fills with partial text.
type Renderer struct {
	mu     sync.Mutex
	cache  map[mdBlockKey][]string
	order  []mdBlockKey
	bytes  int
	hits   int
	misses int
	parses int
}

type mdBlockKey struct {
	raw   string
	width int
	plain bool
}

const (
	mdCacheMaxBlocks = 1024
	mdCacheMaxBytes  = 4 << 20
	// goldmark parses deeply nested or huge list and quote blocks in superlinear
	// time on the UI goroutine, so past these limits a block is shown as text.
	mdParseMaxBytes      = 256 << 10
	mdParseMaxQuoteDepth = 64
)

// NewRenderer returns an empty Markdown renderer.
func NewRenderer() *Renderer {
	return &Renderer{cache: make(map[mdBlockKey][]string)}
}

// markdownEnabled is the tui.markdown config switch. When false, assistant
// text is wrapped literally instead of parsed as Markdown.
var markdownEnabled atomic.Bool

func init() { markdownEnabled.Store(true) }

// SetMarkdown enables or disables Markdown parsing. It is safe to call before
// Run and does not affect ANSI styling.
func SetMarkdown(on bool) { markdownEnabled.Store(on) }

// defaultMarkdownRenderer backs the package-level helper functions.
var defaultMarkdownRenderer = NewRenderer()

// Render converts Markdown text to terminal lines no wider than width. Styling
// is suppressed when PlainMode reports true.
func (r *Renderer) Render(text string, width int) []string {
	text = sanitize(text)
	if width < 4 {
		width = 4
	}
	plain := PlainMode()
	if !markdownEnabled.Load() {
		return renderPlainBlock(text, width)
	}
	blocks := splitMarkdownBlocks(text)
	if len(blocks) == 0 {
		return nil
	}
	out := r.appendBlocks(nil, blocks, len(blocks)-1, width, plain)
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	for i := range out {
		out[i] = trimStyled(out[i], width)
	}
	return out
}

// appendBlocks renders blocks below out with a blank line between them. The
// first finished blocks are cached.
func (r *Renderer) appendBlocks(out []string, blocks []mdBlock, finished, width int, plain bool) []string {
	for i, block := range blocks {
		var lines []string
		if block.openFence {
			lines = renderPlainBlock(block.raw, width)
		} else {
			key := mdBlockKey{raw: block.raw, width: width, plain: plain}
			if cached, ok := r.cached(key); ok {
				lines = cached
			} else {
				lines = renderBlockSource(block.raw, width, plain)
				r.noteMiss()
				r.noteParse()
				// Only finished blocks are cached. The last block is the one a
				// streaming row is still appending to.
				if i < finished {
					r.store(key, lines)
				}
			}
		}
		if len(lines) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		out = append(out, lines...)
	}
	return out
}

func (r *Renderer) cached(key mdBlockKey) ([]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines, ok := r.cache[key]
	if ok {
		r.hits++
	}
	return lines, ok
}

func (r *Renderer) noteMiss() {
	r.mu.Lock()
	r.misses++
	r.mu.Unlock()
}

func (r *Renderer) noteParse() {
	r.mu.Lock()
	r.parses++
	r.mu.Unlock()
}

func (r *Renderer) store(key mdBlockKey, lines []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.cache[key]; ok {
		return
	}
	// Clone the block text: it is a substring of the whole stream and would
	// otherwise keep the full document alive for the cache's lifetime.
	key.raw = strings.Clone(key.raw)
	size := len(key.raw)
	if size > mdCacheMaxBytes {
		return
	}
	for len(r.order) > 0 && (len(r.order) >= mdCacheMaxBlocks || r.bytes+size > mdCacheMaxBytes) {
		old := r.order[0]
		r.order = r.order[1:]
		if _, ok := r.cache[old]; ok {
			delete(r.cache, old)
			r.bytes -= len(old.raw)
		}
	}
	r.cache[key] = lines
	r.order = append(r.order, key)
	r.bytes += size
}

// markdownLines renders assistant text with the package-level renderer.
func markdownLines(text string, width int) []string {
	return defaultMarkdownRenderer.Render(text, width)
}

// renderAssistant is the transcript-facing name for the Markdown renderer.
func renderAssistant(text string, width int) []string { return markdownLines(text, width) }

// --- block splitting --------------------------------------------------------

// splitMarkdownBlocks cuts text at top-level block boundaries without invoking
// the Markdown parser. The cut is conservative: lines that belong to a list,
// fence, table, quote or paragraph stay together, so each block is valid on its
// own. An unclosed fence becomes an openFence block that is rendered literally.
func splitMarkdownBlocks(text string) []mdBlock {
	lines := strings.Split(text, "\n")
	var blocks []mdBlock
	for i := 0; i < len(lines); {
		if strings.TrimSpace(lines[i]) == "" {
			i++
			continue
		}
		start := i
		line := lines[i]
		if marker, size, _, ok := fenceOpen(line); ok {
			i++
			closed := false
			for i < len(lines) {
				if fenceCloses(lines[i], marker, size) {
					i++
					closed = true
					break
				}
				i++
			}
			blocks = append(blocks, mdBlock{raw: strings.Join(lines[start:i], "\n"), openFence: !closed})
			continue
		}
		switch {
		case isATXHeading(line), isThematicBreak(line):
			i++
			blocks = append(blocks, mdBlock{raw: lines[start]})
			continue
		case isQuoteLine(line):
			for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
				i++
			}
			raw := strings.Join(lines[start:i], "\n")
			blocks = append(blocks, mdBlock{raw: raw, openFence: hasUnclosedFence(raw)})
			continue
		case isListStart(line):
			i = consumeList(lines, i)
			raw := strings.Join(lines[start:i], "\n")
			blocks = append(blocks, mdBlock{raw: raw, openFence: hasUnclosedFence(raw)})
			continue
		case isIndentedCode(line):
			i++
			for i < len(lines) && (strings.TrimSpace(lines[i]) == "" || isIndentedCode(lines[i])) {
				i++
			}
			blocks = append(blocks, mdBlock{raw: strings.Join(lines[start:i], "\n")})
			continue
		case looksLikeTableRow(line) && i+1 < len(lines) && isTableDelimiter(lines[i+1]):
			i += 2
			for i < len(lines) {
				if strings.TrimSpace(lines[i]) == "" || !looksLikeTableRow(lines[i]) {
					break
				}
				i++
			}
			blocks = append(blocks, mdBlock{raw: strings.Join(lines[start:i], "\n")})
			continue
		}
		// Paragraph, with setext headings and interrupting blocks handled.
		i++
		for i < len(lines) {
			if strings.TrimSpace(lines[i]) == "" {
				break
			}
			if isSetextUnderline(lines[i]) {
				i++
				break
			}
			if startsBlockLine(lines[i]) {
				break
			}
			if looksLikeTableRow(lines[i]) && i+1 < len(lines) && isTableDelimiter(lines[i+1]) {
				break
			}
			i++
		}
		blocks = append(blocks, mdBlock{raw: strings.Join(lines[start:i], "\n")})
	}
	return blocks
}

// consumeList advances past one list block. Loose items may contain blank
// lines and indented continuations; a blank line followed by an ordinary
// top-level paragraph ends the list.
func consumeList(lines []string, i int) int {
	for i < len(lines) {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			j := i + 1
			for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
				j++
			}
			if j >= len(lines) {
				return j
			}
			next := lines[j]
			if leadingSpaces(next) > 0 || isListStart(next) || isQuoteLine(next) || isIndentedCode(next) {
				i = j
				continue
			}
			return j
		}
		if leadingSpaces(line) > 0 || isListStart(line) {
			i++
			continue
		}
		if startsBlockLine(line) {
			return i
		}
		// Lazy continuation of the item's paragraph.
		i++
	}
	return i
}

func leadingSpaces(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

// fenceOpen reports a line that opens a fenced code block: up to three spaces,
// at least three backticks or tildes, then an info string.
func fenceOpen(line string) (marker byte, size int, info string, ok bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
		return 0, 0, "", false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info = strings.TrimSpace(trimmed[n:])
	if ch == '`' && strings.Contains(info, "`") {
		return 0, 0, "", false
	}
	return ch, n, info, true
}

// fenceCloses reports whether line closes a fence opened with size marker
// bytes: the same character, at least as many of them, and nothing else. A
// closing fence may be indented arbitrarily inside a list.
func fenceCloses(line string, marker byte, size int) bool {
	trimmed := strings.TrimLeft(line, " ")
	trimmed = strings.TrimRight(trimmed, " \t")
	if trimmed == "" || trimmed[0] != marker {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == marker {
		n++
	}
	return n >= size && n == len(trimmed)
}

func isATXHeading(line string) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || trimmed == "" || trimmed[0] != '#' {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == '#' {
		n++
	}
	if n > 6 {
		return false
	}
	return n == len(trimmed) || trimmed[n] == ' ' || trimmed[n] == '\t'
}

func isThematicBreak(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	var mark byte
	count := 0
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c == ' ' || c == '\t' {
			continue
		}
		if c != '*' && c != '-' && c != '_' {
			return false
		}
		if mark == 0 {
			mark = c
		} else if c != mark {
			return false
		}
		count++
	}
	return count >= 3
}

func isSetextUnderline(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}
	mark := trimmed[0]
	if mark != '=' && mark != '-' {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != mark {
			return false
		}
	}
	return true
}

func isQuoteLine(line string) bool {
	trimmed := strings.TrimLeft(line, " ")
	return len(line)-len(trimmed) <= 3 && strings.HasPrefix(trimmed, ">")
}

func isIndentedCode(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	return leadingSpaces(line) >= 4
}

func isListStart(line string) bool {
	trimmed := strings.TrimLeft(line, " ")
	indent := len(line) - len(trimmed)
	if indent >= 4 || trimmed == "" {
		return false
	}
	if trimmed[0] == '-' || trimmed[0] == '+' || trimmed[0] == '*' {
		return len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t'
	}
	n := 0
	for n < len(trimmed) && trimmed[n] >= '0' && trimmed[n] <= '9' {
		n++
	}
	if n == 0 || n > 9 || n == len(trimmed) {
		return false
	}
	if trimmed[n] != '.' && trimmed[n] != ')' {
		return false
	}
	n++
	return n == len(trimmed) || trimmed[n] == ' ' || trimmed[n] == '\t'
}

func startsBlockLine(line string) bool {
	if _, _, _, ok := fenceOpen(line); ok {
		return true
	}
	if isATXHeading(line) || isThematicBreak(line) || isQuoteLine(line) || isListStart(line) {
		return true
	}
	return false
}

func looksLikeTableRow(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	for i := 0; i < len(line); i++ {
		if line[i] == '\\' {
			i++
			continue
		}
		if line[i] == '|' {
			return true
		}
	}
	return false
}

func isTableDelimiter(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.Contains(trimmed, "|") {
		return false
	}
	trimmed = strings.Trim(trimmed, "|")
	cells := strings.Split(trimmed, "|")
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		cell = strings.TrimSpace(cell)
		if cell == "" {
			return false
		}
		if cell[0] == ':' {
			cell = cell[1:]
		}
		if cell != "" && cell[len(cell)-1] == ':' {
			cell = cell[:len(cell)-1]
		}
		if cell == "" {
			return false
		}
		for i := 0; i < len(cell); i++ {
			if cell[i] != '-' {
				return false
			}
		}
	}
	return true
}

// --- block rendering --------------------------------------------------------

// renderBlockSource parses one finished block and renders its top-level nodes.
func renderBlockSource(raw string, width int, plain bool) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	src := []byte(raw)
	ctx := &renderCtx{src: src, width: width, plain: plain}
	if !startsWithFence(raw) && isUnifiedDiff(raw) {
		return ctx.renderDiff(raw)
	}
	if len(raw) > mdParseMaxBytes || nestedQuoteDepth(raw) > mdParseMaxQuoteDepth {
		return renderPlainBlock(raw, width)
	}
	doc := markdownParser.Parse(text.NewReader(src))
	return ctx.renderChildren(doc)
}

// nestedQuoteDepth is the largest count of leading '>' markers on one line.
func nestedQuoteDepth(raw string) int {
	deepest := 0
	for _, line := range strings.Split(raw, "\n") {
		depth := 0
		for i := 0; i < len(line) && (line[i] == '>' || line[i] == ' ' || line[i] == '\t'); i++ {
			if line[i] == '>' {
				depth++
			}
		}
		deepest = maxInt(deepest, depth)
	}
	return deepest
}

// renderPlainBlock renders a block without Markdown interpretation. It is used
// for an unclosed fence, whose contents must stay literal while streaming.
// hasUnclosedFence reports a fence opened inside a list or quote that has not
// closed yet, so streaming text with such a fence stays literal.
func hasUnclosedFence(raw string) bool {
	open := false
	var marker byte
	size := 0
	for _, line := range strings.Split(raw, "\n") {
		line = stripContainerPrefix(line)
		if !open {
			if ch, n, _, ok := fenceOpen(line); ok {
				marker, size, open = ch, n, true
			}
			continue
		}
		trimmed := strings.TrimRight(line, " \t")
		if len(trimmed) < size || trimmed[0] != marker {
			continue
		}
		n := 0
		for n < len(trimmed) && trimmed[n] == marker {
			n++
		}
		if n >= size && n == len(trimmed) {
			open = false
		}
	}
	return open
}

// stripContainerPrefix removes any leading blockquote markers so a fence
// nested in a quote is recognised.
func stripContainerPrefix(line string) string {
	for {
		line = strings.TrimLeft(line, " ")
		if !strings.HasPrefix(line, ">") {
			return line
		}
		line = strings.TrimPrefix(line, ">")
		line = strings.TrimPrefix(line, " ")
	}
}

// startsWithFence reports whether the first non-blank line opens a fence.
func startsWithFence(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		_, _, _, ok := fenceOpen(line)
		return ok
	}
	return false
}

func renderPlainBlock(raw string, width int) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			out = append(out, "")
			continue
		}
		out = append(out, hardWrap(line, width)...)
	}
	return out
}

// renderCtx carries the source bytes and width through one block render.
type renderCtx struct {
	src   []byte
	width int
	plain bool
}

func (c *renderCtx) paint(style mdStyle, text string) string {
	if text == "" {
		return ""
	}
	code := style.code(c.plain)
	if code == "" {
		return text
	}
	return code + text + ansiReset
}

func (c *renderCtx) styles() markdownStyleSet { return currentMarkdownStyles() }

func (c *renderCtx) renderChildren(parent ast.Node) []string {
	var out []string
	for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
		lines := c.renderBlock(n)
		if len(lines) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1] != "" {
			out = append(out, "")
		}
		out = append(out, lines...)
	}
	return out
}

func (c *renderCtx) renderBlock(n ast.Node) []string {
	st := c.styles()
	switch node := n.(type) {
	case *ast.Heading:
		style := st.heading3
		switch {
		case node.Level == 1:
			style = st.heading1
		case node.Level == 2:
			style = st.heading2
		}
		tokens := c.inlineTokens(n, style)
		return c.wrapTokens(tokens, c.width)
	case *ast.Paragraph:
		return c.wrapTokens(c.inlineTokens(n, st.paragraph), c.width)
	case *ast.TextBlock:
		return c.wrapTokens(c.inlineTokens(n, st.paragraph), c.width)
	case *ast.List:
		return c.renderList(node)
	case *ast.Blockquote:
		return c.renderBlockquote(node)
	case *ast.FencedCodeBlock:
		info := ""
		if node.Info != nil {
			info = string(node.Info.Segment.Value(c.src))
		}
		return c.renderCode(info, string(node.Lines().Value(c.src)))
	case *ast.CodeBlock:
		return c.renderCode("", string(node.Lines().Value(c.src)))
	case *ast.ThematicBreak:
		line := strings.Repeat("─", maxInt(c.width, 4))
		return []string{c.paint(st.dim, line)}
	case *extast.Table:
		return c.renderTable(node)
	case *ast.HTMLBlock:
		return c.renderHTMLBlock(node)
	default:
		if n.HasChildren() {
			return c.renderChildren(n)
		}
		return nil
	}
}

func (c *renderCtx) renderHTMLBlock(n ast.Node) []string {
	raw := string(n.Lines().Value(c.src))
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(stripHTMLTags(line))
		if line == "" {
			continue
		}
		out = append(out, wrapPlain(line, c.width)...)
	}
	return out
}

// stripHTMLTags removes angle-bracket tags from one line. It is deliberately
// conservative: unmatched angle brackets stay visible as text.
func stripHTMLTags(line string) string {
	var b strings.Builder
	inTag := false
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '<' && !inTag:
			if !looksLikeHTMLTag(line[i:]) {
				b.WriteByte('<')
				continue
			}
			inTag = true
		case line[i] == '>' && inTag:
			inTag = false
		case !inTag:
			b.WriteByte(line[i])
		}
	}
	return b.String()
}

// looksLikeHTMLTag reports whether s, which starts at a '<', opens a tag,
// closing tag or comment that ends with a later '>', as opposed to literal
// text such as "a < b and c > d".
func looksLikeHTMLTag(s string) bool {
	if len(s) < 2 {
		return false
	}
	c := s[1]
	if !(c == '/' || c == '!' || (c|0x20 >= 'a' && c|0x20 <= 'z')) {
		return false
	}
	return strings.Contains(s, ">")
}

func (c *renderCtx) renderCode(info, content string) []string {
	lang := ""
	if fields := strings.Fields(info); len(fields) > 0 {
		lang = strings.ToLower(fields[0])
	}
	content = strings.TrimRight(content, "\n")
	if strings.TrimSpace(content) == "" {
		return nil
	}
	if lang == "diff" || lang == "patch" || lang == "udiff" || (lang == "" && isUnifiedDiff(content)) {
		return c.renderDiff(content)
	}
	var out []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			out = append(out, "")
			continue
		}
		for _, chunk := range hardWrap(line, maxInt(c.width-2, 1)) {
			out = append(out, "  "+chunk)
		}
	}
	return out
}

func (c *renderCtx) renderDiff(content string) []string {
	if c.plain {
		var out []string
		lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
		for i, line := range lines {
			if i >= diffLineCap {
				out = append(out, "  … "+itoa(len(lines)-diffLineCap)+" more diff lines")
				break
			}
			for _, chunk := range hardWrap(line, maxInt(c.width-2, 1)) {
				out = append(out, "  "+chunk)
			}
		}
		return out
	}
	lines := renderDiff(content, maxInt(c.width-2, 4))
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = "  " + line
	}
	return out
}

func (c *renderCtx) renderBlockquote(n ast.Node) []string {
	inner := &renderCtx{src: c.src, width: maxInt(c.width-2, 1), plain: c.plain}
	body := inner.renderChildren(n)
	prefix := c.paint(c.styles().quote, "│") + " "
	out := make([]string, 0, len(body))
	for _, line := range body {
		if line == "" {
			out = append(out, "")
			continue
		}
		out = append(out, prefix+line)
	}
	return out
}

func (c *renderCtx) renderList(n *ast.List) []string {
	var out []string
	index := n.Start
	for item := n.FirstChild(); item != nil; item = item.NextSibling() {
		li, ok := item.(*ast.ListItem)
		if !ok {
			continue
		}
		marker := "•"
		if n.IsOrdered() {
			marker = itoa(index) + "."
			index++
		}
		out = append(out, c.renderListItem(li, marker, n.IsTight)...)
	}
	return out
}

func (c *renderCtx) renderListItem(li *ast.ListItem, marker string, tight bool) []string {
	markerWidth := displayWidth(marker) + 1
	innerWidth := maxInt(c.width-markerWidth, 1)
	inner := &renderCtx{src: c.src, width: innerWidth, plain: c.plain}
	var out []string
	first := true
	for child := li.FirstChild(); child != nil; child = child.NextSibling() {
		block := inner.renderBlock(child)
		if len(block) == 0 {
			continue
		}
		if !first {
			if !tight {
				out = append(out, "")
			}
		}
		lead := strings.Repeat(" ", markerWidth)
		for _, line := range block {
			if line == "" {
				out = append(out, "")
				continue
			}
			prefix := lead
			if first {
				prefix = c.paint(c.styles().listMarker, marker) + " "
				first = false
			}
			out = append(out, prefix+line)
		}
	}
	if len(out) == 0 {
		out = append(out, c.paint(c.styles().listMarker, marker)+" ")
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
