package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/tools"
)

// Asker is the Bubble Tea modal bridge for tools.Asker. The agent turn runs on
// its own goroutine and blocks in Ask while the update loop owns the keyboard,
// so the question is rendered and answered inside the TUI instead of falling
// back to the non-interactive default.
type Asker struct {
	requests chan askDelivery
}

type askDelivery struct {
	request  tools.AskRequest
	reply    chan tools.AskAnswer
	ctx      context.Context // done once Ask has returned without an answer (timeout or abort)
	approval bool            // the question gates a tool call
}

// NewAsker returns an asker with one pending request slot.
func NewAsker() *Asker { return &Asker{requests: make(chan askDelivery, 1)} }

// Ask implements tools.Asker.
func (a *Asker) Ask(ctx context.Context, request tools.AskRequest) (tools.AskAnswer, error) {
	return a.deliver(ctx, askDelivery{request: request})
}

// AskApproval asks a question that gates a tool call. The modal spells out
// control characters in it, so the user sees exactly what would run.
func (a *Asker) AskApproval(ctx context.Context, request tools.AskRequest) (tools.AskAnswer, error) {
	return a.deliver(ctx, askDelivery{request: request, approval: true})
}

func (a *Asker) deliver(ctx context.Context, delivery askDelivery) (tools.AskAnswer, error) {
	reply := make(chan tools.AskAnswer, 1)
	delivery.reply, delivery.ctx = reply, ctx
	select {
	case a.requests <- delivery:
	case <-ctx.Done():
		return tools.AskAnswer{Canceled: true, TimedOut: ctx.Err() == context.DeadlineExceeded}, ctx.Err()
	}
	select {
	case answer := <-reply:
		return answer, nil
	case <-ctx.Done():
		return tools.AskAnswer{Canceled: true, TimedOut: ctx.Err() == context.DeadlineExceeded}, ctx.Err()
	}
}

type askMsg struct{ delivery askDelivery }

// waitAsk turns the asker channel into a Bubble Tea command.
func waitAsk(asker *Asker) tea.Cmd {
	return func() tea.Msg {
		return askMsg{delivery: <-asker.requests}
	}
}

type askState struct {
	request  tools.AskRequest
	reply    chan tools.AskAnswer
	ctx      context.Context
	cursor   int
	selected map[int]bool
	input    []rune
	approval bool
	// scroll is how many rows a question too tall for the screen is scrolled
	// back from its end; page is one PgUp step. askView sets both.
	scroll, page int
	opened       time.Time
}

const (
	// askHeadRows is how many rows of a tall question stay above the cut: the
	// tool, its tier and the start of its command.
	askHeadRows = 3
	// askAnswerRows is how much of a typed answer stays when space runs out.
	askAnswerRows = 3
	// approvalArmDelay is omp's APPROVE_ARM_MS: Enter is ignored this long after
	// an approval opens, so a key already in flight cannot answer it.
	approvalArmDelay = 500 * time.Millisecond
)

func (m *model) beginAsk(delivery askDelivery) tea.Cmd {
	m.ask = &askState{request: delivery.request, reply: delivery.reply, ctx: delivery.ctx, selected: map[int]bool{}, approval: delivery.approval, opened: m.clock()}
	if delivery.request.Recommended >= 0 && delivery.request.Recommended < len(delivery.request.Options) {
		m.ask.cursor = delivery.request.Recommended
	}
	return nil
}

func (m *model) clock() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

// askExpired reports an open question whose Ask call already returned, so
// nobody is waiting for its answer.
func (m *model) askExpired() bool {
	return m.ask != nil && m.ask.ctx != nil && m.ask.ctx.Err() != nil
}

// closeExpiredAsk drops an expired question and re-arms the ask reader, which
// stays idle until the open question is closed.
func (m *model) closeExpiredAsk() tea.Cmd {
	if !m.askExpired() {
		return nil
	}
	m.ask = nil
	return waitAskCmd(m)
}

// askKey handles keys while a question is open. It returns handled=false for
// keys the editor should still see.
func (m *model) askKey(key tea.KeyMsg) (handled bool, cmd tea.Cmd) {
	if m.ask == nil || m.askExpired() {
		return false, nil
	}
	req := m.ask.request
	switch key.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		m.answerAsk(tools.AskAnswer{Canceled: true})
		return true, waitAskCmd(m)
	case tea.KeyUp:
		if m.ask.cursor > 0 {
			m.ask.cursor--
		}
		return true, nil
	case tea.KeyDown:
		if m.ask.cursor+1 < len(req.Options) {
			m.ask.cursor++
		}
		return true, nil
	case tea.KeyPgUp:
		m.ask.scroll += m.ask.page
		return true, nil
	case tea.KeyPgDown:
		m.ask.scroll -= m.ask.page
		return true, nil
	case tea.KeySpace:
		if req.Multi && len(req.Options) > 0 && len(m.ask.input) == 0 {
			m.ask.selected[m.ask.cursor] = !m.ask.selected[m.ask.cursor]
			return true, nil
		}
		m.ask.input = append(m.ask.input, ' ')
		return true, nil
	case tea.KeyEnter:
		if m.ask.approval && m.clock().Sub(m.ask.opened) < approvalArmDelay {
			return true, nil
		}
		if len(req.Options) == 0 {
			text := strings.TrimSpace(string(m.ask.input))
			if text == "" {
				text = req.Default
			}
			m.answerAsk(tools.AskAnswer{Text: text})
			return true, waitAskCmd(m)
		}
		if text := strings.TrimSpace(string(m.ask.input)); text != "" {
			m.answerAsk(tools.AskAnswer{Text: text})
			return true, waitAskCmd(m)
		}
		if req.Multi {
			var labels []string
			for i, option := range req.Options {
				if m.ask.selected[i] {
					labels = append(labels, option.Label)
				}
			}
			if len(labels) == 0 && req.Recommended >= 0 && req.Recommended < len(req.Options) {
				labels = []string{req.Options[req.Recommended].Label}
			}
			m.answerAsk(tools.AskAnswer{Selected: labels})
			return true, waitAskCmd(m)
		}
		m.answerAsk(tools.AskAnswer{Selected: []string{req.Options[m.ask.cursor].Label}})
		return true, waitAskCmd(m)
	case tea.KeyBackspace:
		if len(m.ask.input) > 0 {
			m.ask.input = m.ask.input[:len(m.ask.input)-1]
		}
		return true, nil
	case tea.KeyRunes:
		// Once an answer is being typed, a digit belongs to it.
		if len(req.Options) > 0 && len(m.ask.input) == 0 {
			if len(key.Runes) == 1 {
				if index, err := strconv.Atoi(string(key.Runes[0])); err == nil && index >= 1 && index <= len(req.Options) {
					if req.Multi {
						m.ask.selected[index-1] = !m.ask.selected[index-1]
					} else {
						m.ask.cursor = index - 1
					}
					return true, nil
				}
			}
		}
		// The answer is one row: drop control bytes and flatten pasted newlines.
		m.ask.input = append(m.ask.input, []rune(strings.ReplaceAll(sanitize(string(key.Runes)), "\n", " "))...)
		return true, nil
	}
	return true, nil
}

func (m *model) answerAsk(answer tools.AskAnswer) {
	if m.ask == nil {
		return
	}
	select {
	case m.ask.reply <- answer:
	default:
	}
	m.ask = nil
}

// waitAskCmd continues listening for the next question after one is answered.
func waitAskCmd(m *model) tea.Cmd {
	if m.rt == nil || m.rt.Asker == nil {
		return nil
	}
	return waitAsk(m.rt.Asker)
}

// askView renders the open question above the input line. Every text is
// wrapped to the width, so the row count the frame reserves matches what is
// drawn. A question too tall for the screen keeps its first rows and the
// options, and the rest of it scrolls.
func (m *model) askView(width int) []string {
	if m.ask == nil || m.askExpired() {
		return nil
	}
	req := m.ask.request
	var lines []string
	add := func(style, prefix, text string) {
		indent := strings.Repeat(" ", displayWidth(prefix))
		for _, part := range strings.Split(sanitize(text), "\n") {
			for _, row := range wrapPlain(part, width-len(indent)) {
				lines = append(lines, style+prefix+row+ansiReset)
				prefix = indent
			}
		}
	}
	question := req.Question
	if m.ask.approval {
		question = VisibleControls(question)
	}
	add("", ansiAccent+"[question] "+ansiReset, question)
	asked := lines
	lines = nil
	for i, option := range req.Options {
		cursor := " "
		if i == m.ask.cursor {
			cursor = ">"
		}
		box := ""
		if req.Multi {
			if m.ask.selected[i] {
				box = "[x] "
			} else {
				box = "[ ] "
			}
		}
		add("", fmt.Sprintf(" %s %d) %s", cursor, i+1, box), option.Label)
		if option.Description != "" {
			add(ansiDim, "      — ", option.Description)
		}
	}
	if req.Default != "" {
		add(ansiDim, " default: ", req.Default)
	}
	lines = append(lines, trimStyled(ansiDim+" enter submit · esc cancel · ↑/↓ move"+ansiReset, width))
	options := lines
	lines = nil
	if len(m.ask.input) > 0 {
		add("", "> ", string(m.ask.input))
	}
	answer := lines

	height := m.height
	if height <= 0 {
		height = 30
	}
	// The input, the status line and one transcript row are drawn as well.
	room := height - len(m.pendingView(width)) - len(m.inputView(width)) - len(m.loginView(width)) - 2 - len(options)
	if len(asked)+len(answer) > room && len(answer) > askAnswerRows {
		answer = answer[len(answer)-askAnswerRows:]
	}
	out := append(m.ask.window(asked, room-len(answer), width), options...)
	return append(out, answer...)
}

// window fits the question rows into room. The first rows stay; of the rest it
// shows a window that starts at the end and that PgUp and PgDn move, with a
// marker counting the rows left out on each side.
func (a *askState) window(rows []string, room, width int) []string {
	if len(rows) <= room {
		a.scroll, a.page = 0, 0
		return rows
	}
	head := minInt(askHeadRows, maxInt(room-1, 1))
	rest := rows[head:]
	size := minInt(maxInt(room-head-1, 0), len(rest))
	hidden := len(rest) - size
	a.scroll = minInt(maxInt(a.scroll, 0), hidden)
	a.page = maxInt(size-1, 1)
	above := hidden - a.scroll
	top := above
	if above > 0 && a.scroll > 0 && size > 1 {
		size-- // the second marker takes a row
	}
	below := len(rest) - top - size
	marker := func(n int) string {
		return trimStyled(fmt.Sprintf("%s … hidden rows: %d · PgUp/PgDn to scroll%s", ansiAccent, n, ansiReset), width)
	}
	out := append([]string(nil), rows[:head]...)
	if above > 0 {
		out = append(out, marker(above))
	}
	out = append(out, rest[top:top+size]...)
	if below > 0 {
		out = append(out, marker(below))
	}
	return out
}
