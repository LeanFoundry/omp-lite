package tui

import "strings"

// streamRender turns a reply or reasoning that is still arriving into terminal
// lines. What can no longer change is rendered once and kept, so a delta costs
// what it adds rather than what came before it. An unfinished Markdown block
// other than a code fence is still rendered as a whole.
type streamRender struct {
	answer bool // a Markdown answer; otherwise reasoning
	// The settings the kept lines were rendered with.
	width    int
	plain    bool
	markdown bool

	read  int             // bytes of the raw text sanitized into clean
	clean strings.Builder // the sanitized text
	shown bool            // something other than blanks arrived
	done  []string        // lines that no longer change
	from  int             // offset in clean of the text done does not cover
	seen  int             // offset in clean searched for finished blocks
	// midWord marks from as inside a word too long for one line.
	midWord bool

	// An open code fence, whose lines are literal and final until it closes.
	fence     byte // its marker, 0 outside a fence
	fenceSize int
	fenceFrom int // offset of its opening line
	fenceDone int // len(done) before it
	lineFrom  int // offset of the line from is in
}

// lines renders raw, which must extend what the previous call was given.
func (s *streamRender) lines(raw string, width int) []string {
	plain, markdown := PlainMode(), markdownEnabled.Load()
	if width != s.width || plain != s.plain || markdown != s.markdown || len(raw) < s.read {
		*s = streamRender{answer: s.answer, width: width, plain: plain, markdown: markdown}
	}
	s.take(raw)
	text := s.clean.String()
	if s.answer && s.markdown {
		return s.blocks(text)
	}
	if !s.answer && !s.shown {
		return nil
	}
	s.wholeLines(text)
	return s.add(s.done, s.tail(text))
}

// take sanitizes what raw gained, holding back a trailing CR or an escape
// sequence that the next delta may complete.
func (s *streamRender) take(raw string) {
	end := len(raw)
	if strings.HasSuffix(raw[s.read:], "\r") {
		end--
	}
	for i := s.read; i < end; i++ {
		if raw[i] != 0x1b {
			continue
		}
		next := skipEscape(raw[:end], i)
		if next >= end {
			end = i
			break
		}
		i = next - 1
	}
	part := sanitize(raw[s.read:end])
	s.read = end
	s.shown = s.shown || strings.TrimSpace(part) != ""
	s.clean.WriteString(part)
}

// split wraps one line, or the rest of one, the way the one-shot renderers do:
// reasoning at words, literal answer text at the width.
func (s *streamRender) split(line string) []string {
	if s.answer {
		return hardWrap(line, maxInt(s.width, 4))
	}
	if !s.midWord {
		return wrapPlain(line, s.width)
	}
	word, after, _ := strings.Cut(line, " ")
	rows := hardWrap(word, s.width)
	if after = strings.TrimLeft(after, " "); after != "" {
		rows = append(rows, wrapPlain(after, s.width)...)
	}
	return rows
}

// add appends wrapped rows to out in the transcript's style.
func (s *streamRender) add(out, rows []string) []string {
	for _, line := range rows {
		if !s.answer {
			line = ansiDim + line + ansiReset
		}
		out = append(out, trimStyled(line, s.width))
	}
	return out
}

// wholeLines keeps the complete lines past from. It reports false when one of
// them closes the open fence: the block then renders again, as code.
func (s *streamRender) wholeLines(text string) bool {
	for {
		nl := strings.IndexByte(text[s.from:], '\n')
		if nl < 0 {
			return true
		}
		end := s.from + nl
		if s.fence != 0 && fenceCloses(text[s.lineFrom:end], s.fence, s.fenceSize) {
			s.done = s.done[:s.fenceDone]
			s.from, s.seen, s.fence = s.fenceFrom, s.fenceFrom, 0
			return false
		}
		s.done = s.add(s.done, s.split(text[s.from:end]))
		s.from, s.lineFrom, s.midWord = end+1, end+1, false
	}
}

// tail wraps the unfinished line. Of a long one, only the last row can still
// change, so the rows above it are kept.
func (s *streamRender) tail(text string) []string {
	rest := text[s.from:]
	settled := rest
	if !s.answer {
		settled = strings.TrimRight(rest, " ") // word wrapping drops some of these
	}
	rows := s.split(settled)
	if last := rows[len(rows)-1]; len(rows) > 1 && strings.HasSuffix(settled, last) {
		s.done = s.add(s.done, rows[:len(rows)-1])
		at := len(settled) - len(last)
		s.midWord = !s.answer && settled[at-1] != ' '
		s.from += at
		rest = rest[at:]
	}
	return s.split(rest)
}

// blocks renders a Markdown answer: finished blocks and the lines of an open
// code fence once, the block still growing on every call.
func (s *streamRender) blocks(text string) []string {
	for {
		if s.fence == 0 {
			s.finishBlocks(text)
		}
		if s.fence == 0 || s.wholeLines(text) {
			break
		}
	}
	var out []string
	switch {
	case s.fence == 0:
		blocks := splitMarkdownBlocks(text[s.from:])
		out = s.render(s.done, blocks, len(blocks)-1)
	case fenceCloses(text[s.lineFrom:], s.fence, s.fenceSize):
		// The closing line is still arriving: the block already shows as code.
		blocks := splitMarkdownBlocks(text[s.fenceFrom:])
		out = s.render(s.done[:s.fenceDone:s.fenceDone], blocks, len(blocks)-1)
	default:
		tail := s.tail(text) // moves rows to done, so it runs first
		out = s.add(s.done, tail)
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// finishBlocks keeps the blocks that the complete lines have closed, and
// enters a code fence that is still open.
func (s *streamRender) finishBlocks(text string) {
	end := strings.LastIndexByte(text, '\n')
	if end < s.seen || end < s.from {
		return
	}
	s.seen = end + 1
	// A partial line can still turn into something else, so it is left out.
	head := text[s.from:end]
	blocks := splitMarkdownBlocks(head)
	if len(blocks) == 0 {
		return
	}
	last := blocks[len(blocks)-1]
	s.done = s.render(s.done, blocks[:len(blocks)-1], len(blocks)-1)
	s.from += strings.LastIndex(head, last.raw)
	if !last.openFence {
		return
	}
	opener, _, _ := strings.Cut(text[s.from:], "\n")
	marker, size, _, ok := fenceOpen(opener)
	if !ok {
		return // a fence inside a list or quote
	}
	s.fence, s.fenceSize, s.fenceFrom, s.fenceDone = marker, size, s.from, len(s.done)
	if len(s.done) > 0 && s.done[len(s.done)-1] != "" {
		s.done = append(s.done, "")
	}
	s.done = s.add(s.done, s.split(opener))
	s.from += len(opener) + 1
	s.lineFrom = s.from
}

// render appends blocks to out, the first finished of them cached.
func (s *streamRender) render(out []string, blocks []mdBlock, finished int) []string {
	n := len(out)
	out = defaultMarkdownRenderer.appendBlocks(out, blocks, finished, maxInt(s.width, 4), s.plain)
	for i := n; i < len(out); i++ {
		out[i] = trimStyled(out[i], s.width)
	}
	return out
}
