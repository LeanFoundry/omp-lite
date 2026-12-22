package tui

import (
	"strings"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
)

// mdTableCell is one rendered table cell: styled inline tokens plus the plain
// text and display width used for column sizing.
type mdTableCell struct {
	tokens []mdToken
	plain  string
	width  int
	align  extast.Alignment
}

func (c *renderCtx) tableCells(n ast.Node) []mdTableCell {
	var cells []mdTableCell
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		if cell, ok := child.(*extast.TableCell); ok {
			tokens := c.inlineTokens(cell, mdStyle{})
			plain := tokensPlain(tokens)
			cells = append(cells, mdTableCell{
				tokens: tokens,
				plain:  plain,
				width:  displayWidth(plain),
				align:  cell.Alignment,
			})
			continue
		}
		if child.HasChildren() {
			cells = append(cells, c.tableCells(child)...)
		}
	}
	return cells
}

// renderTable draws a GFM table. Tables that fit get aligned columns with a
// header rule; a table wider than the viewport stacks as "Header: value" lines
// so no cell content is clipped.
func (c *renderCtx) renderTable(n *extast.Table) []string {
	var header []mdTableCell
	var rows [][]mdTableCell
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		switch node := child.(type) {
		case *extast.TableHeader:
			header = c.tableCells(node)
		case *extast.TableRow:
			rows = append(rows, c.tableCells(node))
		}
	}
	columns := len(header)
	for _, row := range rows {
		if len(row) > columns {
			columns = len(row)
		}
	}
	if columns == 0 {
		return nil
	}
	natural := make([]int, columns)
	for i := range natural {
		natural[i] = 3
	}
	for i, cell := range header {
		if cell.width > natural[i] {
			natural[i] = cell.width
		}
	}
	for _, row := range rows {
		for i, cell := range row {
			if cell.width > natural[i] {
				natural[i] = cell.width
			}
		}
	}
	sum := 0
	for _, w := range natural {
		sum += w
	}
	total := sum + 3*columns + 1
	if total > c.width {
		// Stacking reflows every cell at the full width instead of clipping
		// column contents.
		return c.renderTableStacked(header, rows)
	}
	out := make([]string, 0, len(rows)+2)
	if len(header) > 0 {
		out = append(out, c.renderTableRow(header, natural, true))
		out = append(out, c.renderTableRule(natural))
	}
	for _, row := range rows {
		out = append(out, c.renderTableRow(row, natural, false))
	}
	return out
}

func (c *renderCtx) renderTableRow(cells []mdTableCell, widths []int, header bool) string {
	st := c.styles()
	var b strings.Builder
	rule := c.paint(st.tableRule, "│")
	b.WriteString(rule)
	for i, width := range widths {
		var cell mdTableCell
		if i < len(cells) {
			cell = cells[i]
		}
		extra := mdStyle{}
		if header {
			extra = st.tableHead
		}
		text := c.joinTokensExtra(cell.tokens, extra)
		text = fitCell(text, width, cell.align)
		b.WriteString(" ")
		b.WriteString(text)
		b.WriteString(" ")
		b.WriteString(rule)
	}
	return b.String()
}

func (c *renderCtx) renderTableRule(widths []int) string {
	st := c.styles()
	var b strings.Builder
	b.WriteString(c.paint(st.tableRule, "├"))
	for i, width := range widths {
		b.WriteString(c.paint(st.tableRule, strings.Repeat("─", width+2)))
		if i == len(widths)-1 {
			b.WriteString(c.paint(st.tableRule, "┤"))
		} else {
			b.WriteString(c.paint(st.tableRule, "┼"))
		}
	}
	return b.String()
}

// fitCell clamps a styled cell to width and pads it according to alignment.
func fitCell(text string, width int, align extast.Alignment) string {
	if width <= 0 {
		return ""
	}
	if displayWidth(text) > width {
		text = ellipsizeStyled(text, width)
	}
	pad := width - displayWidth(text)
	if pad <= 0 {
		return text
	}
	switch align {
	case extast.AlignRight:
		return strings.Repeat(" ", pad) + text
	case extast.AlignCenter:
		left := pad / 2
		return strings.Repeat(" ", left) + text + strings.Repeat(" ", pad-left)
	default:
		return text + strings.Repeat(" ", pad)
	}
}

// renderTableStacked renders a narrow table as labelled values. It never clips
// a cell: every value is wrapped at the full terminal width.
func (c *renderCtx) renderTableStacked(header []mdTableCell, rows [][]mdTableCell) []string {
	st := c.styles()
	var out []string
	if len(header) > 0 {
		var labels []mdToken
		for i, cell := range header {
			if i > 0 {
				labels = append(labels, mdToken{text: "·", style: st.dim})
			}
			for _, tok := range cell.tokens {
				tok.style = tok.style.with(st.tableHead)
				labels = append(labels, tok)
			}
		}
		if strings.TrimSpace(tokensPlain(labels)) != "" {
			out = append(out, c.wrapTokens(labels, c.width)...)
		}
	}
	columns := len(header)
	for _, row := range rows {
		if len(row) > columns {
			columns = len(row)
		}
	}
	for _, row := range rows {
		var rowLines []string
		for i := 0; i < columns; i++ {
			var cell mdTableCell
			if i < len(row) {
				cell = row[i]
			}
			var label []mdToken
			var labelText string
			if i < len(header) {
				label = header[i].tokens
				labelText = header[i].plain
			}
			if cell.plain == "" {
				continue
			}
			var line []mdToken
			for _, tok := range label {
				tok.style = tok.style.with(st.tableHead)
				line = append(line, tok)
			}
			if labelText != "" && len(line) > 0 {
				line[len(line)-1].text += ":"
			}
			line = append(line, cell.tokens...)
			if len(line) == 0 {
				continue
			}
			for _, l := range c.wrapTokens(line, c.width) {
				if l == "" {
					continue
				}
				rowLines = append(rowLines, l)
			}
		}
		if len(rowLines) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, rowLines...)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}
