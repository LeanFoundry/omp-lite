package tui

import (
	"os"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/session"
)

// focusState shows one subagent's transcript in place of the main one, like
// omp's focused agent session. It is read-only; ←← or Esc returns, and the
// main transcript keeps receiving events underneath.
type focusState struct {
	title      string
	path       string
	size       int64
	rows       []row
	diffs      map[string]*editDiff // by call ID: built once, so a reload never re-reads edited files
	mainScroll int                  // main scroll offset to restore on return
	// mainLines and mainWidth are the main body's size at mainScroll.
	mainLines, mainWidth int
}

// focusAgent opens the transcript at path. An unreadable transcript leaves
// the main view in place and says why.
func (m *model) focusAgent(agent AgentRow) {
	label := agent.Description
	if label == "" {
		label = "(no description)"
	}
	f := &focusState{title: label, path: agent.Session, mainScroll: m.scroll, mainLines: m.bodyLen, mainWidth: m.bodyWidth}
	if err := f.load(m.expandTools); err != nil {
		m.rows = append(m.rows, row{kind: rowError, text: "subagent transcript: " + err.Error()})
		return
	}
	m.focus = f
	m.scroll, m.bodyLen = 0, 0
	m.sel = selection{}
}

func (m *model) unfocus() {
	m.scroll, m.bodyLen, m.bodyWidth = m.focus.mainScroll, m.focus.mainLines, m.focus.mainWidth
	m.focus = nil
	m.sel = selection{}
}

// refreshFocus reloads a transcript that grew, so a running subagent's
// view follows it. A partly written last line keeps the previous rows.
func (m *model) refreshFocus() {
	if m.focus == nil {
		return
	}
	if info, err := os.Stat(m.focus.path); err == nil && info.Size() != m.focus.size {
		_ = m.focus.load(m.expandTools)
	}
}

// load rebuilds the rows from the transcript: user and assistant text, and
// each tool call boxed with its result.
func (f *focusState) load(expanded bool) error {
	info, err := os.Stat(f.path)
	if err != nil {
		return err
	}
	records, err := session.ReadRecords(f.path)
	if err != nil {
		return err
	}
	cwd := records[0].Header.Cwd
	if f.diffs == nil {
		f.diffs = map[string]*editDiff{}
	}
	rows := []row{{kind: rowInfo, text: "subagent · " + f.title + " · ←← or Esc to return"}}
	calls := map[string]int{}
	for _, rec := range records {
		if rec.Message == nil {
			continue
		}
		for _, part := range rec.Message.Content {
			switch {
			case part.Type == "text" && part.Text != "" && rec.Message.Role == "user":
				rows = append(rows, row{kind: rowUser, text: part.Text})
			case part.Type == "text" && part.Text != "" && rec.Message.Role == "assistant":
				rows = append(rows, row{kind: rowAssistant, text: part.Text})
			case part.Type == "tool_call" && part.ToolCall != nil:
				call := part.ToolCall
				rows = append(rows, row{kind: rowToolCall, name: call.Name, args: call.Arguments, callID: call.ID, expanded: expanded})
				if call.ID != "" {
					calls[call.ID] = len(rows) - 1
				}
			case part.Type == "tool_result" && part.ToolResult != nil:
				result := part.ToolResult
				i, ok := calls[result.ToolCallID]
				if !ok {
					rows = append(rows, row{kind: rowToolResult, text: compactToolResult(result.Content), failed: result.IsError})
					continue
				}
				r := &rows[i]
				r.complete = true
				r.result = compactToolResult(result.Content)
				r.failed = result.IsError
				if !r.failed {
					diff, built := f.diffs[r.callID]
					if !built {
						diff = toolDiff(r.name, r.args, r.result, cwd)
						f.diffs[r.callID] = diff
					}
					r.diff = diff
				}
			}
		}
	}
	f.rows = rows
	f.size = info.Size()
	return nil
}

// focusKey drives the focused view: scrolling and ctrl+o work, ←← or Esc
// returns, and other keys are ignored so nothing is sent to the main session
// by accident. Ctrl+C is left to the main handler and reports false.
func (m *model) focusKey(key tea.KeyMsg) bool {
	switch key.Type {
	case tea.KeyCtrlC:
		return false
	case tea.KeyEsc:
		m.unfocus()
	case tea.KeyLeft:
		if m.detectLeftDoubleTap() {
			m.unfocus()
		}
	case tea.KeyUp:
		m.scrollBy(1)
	case tea.KeyDown:
		m.scrollBy(-1)
	case tea.KeyPgUp:
		m.scrollBy(m.pageSize())
	case tea.KeyPgDown:
		m.scrollBy(-m.pageSize())
	case tea.KeyCtrlO:
		m.toggleToolExpansion()
	}
	return true
}
