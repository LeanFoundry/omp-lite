package tui

import (
	"context"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

// LoginOption is one provider /login can store an API key for.
type LoginOption struct {
	ID           string
	Name         string
	AuthURL      string
	Instructions string
	Prompt       string
	Placeholder  string
	// Optional marks a validation probe that only rejects a key on an auth
	// failure; it changes the progress text.
	Optional bool
	// Hidden providers are reachable by id but left out of the picker
	// (hidden, not listed yet, or disabled).
	Hidden bool
	// Disabled is the reason the provider is turned off now; /login <id>
	// refuses it before the prompt opens.
	Disabled string
}

const loginPickVisible = 10

// loginState is the /login overlay: a provider picker, then a masked key
// prompt, then the wait for validation. It is separate from the ask modal and
// the editor, and a turn ending does not close it.
type loginState struct {
	opts   []LoginOption
	query  string
	index  int // into the filtered rows
	top    int
	chosen *LoginOption
	input  []rune
	// cancel stops the Login call while it validates; nil outside that stage.
	cancel context.CancelFunc
}

// loginDoneMsg carries the result of one rt.Login call. It is ignored unless
// its overlay is still the open one, so a cancelled login reports nothing.
type loginDoneMsg struct {
	state *loginState
	lines []string
	err   error
}

// openLogin handles /login [id]. An argument is only ever matched against the
// provider ids and never echoed: someone may have pasted a key there.
func (m *model) openLogin(args []string) {
	if m.rt.Logins == nil || m.rt.Login == nil {
		m.rows = append(m.rows, row{kind: rowError, text: "/login is unavailable in this build"})
		return
	}
	if m.rt.LoginBlocked != nil {
		if text := m.rt.LoginBlocked(); text != "" {
			m.rows = append(m.rows, row{kind: rowError, text: text})
			return
		}
	}
	opts := m.rt.Logins()
	if len(opts) == 0 {
		m.rows = append(m.rows, row{kind: rowError, text: "the model catalog has no login list; reinstall it with scripts/install.sh"})
		return
	}
	state := &loginState{opts: opts}
	if len(args) > 0 {
		for i := range opts {
			if opts[i].ID == args[0] {
				if opts[i].Disabled != "" {
					m.rows = append(m.rows, row{kind: rowError, text: opts[i].ID + " is turned off: " + opts[i].Disabled})
					return
				}
				m.login = state
				m.chooseLogin(&opts[i])
				return
			}
		}
		m.rows = append(m.rows, row{kind: rowError, text: "unknown login provider; run /login to pick one"})
		return
	}
	m.login = state
}

// chooseLogin moves the overlay to the key prompt. The key page URL, which is
// no secret, also goes to the transcript so it can be selected and copied.
func (m *model) chooseLogin(o *LoginOption) {
	m.login.chosen = o
	if o.AuthURL != "" {
		m.rows = append(m.rows, row{kind: rowInfo, text: o.AuthURL})
	}
}

// filtered returns the indexes of the listed options matching the query.
func (s *loginState) filtered() []int {
	query := strings.ToLower(s.query)
	var out []int
	for i, o := range s.opts {
		if o.Hidden {
			continue
		}
		if query == "" || strings.Contains(strings.ToLower(o.ID), query) || strings.Contains(strings.ToLower(o.Name), query) {
			out = append(out, i)
		}
	}
	return out
}

func (s *loginState) scrollIntoView(rows int) {
	if s.index < s.top {
		s.top = s.index
	}
	if s.index >= s.top+loginPickVisible {
		s.top = s.index - loginPickVisible + 1
	}
	if s.top > rows-loginPickVisible {
		s.top = rows - loginPickVisible
	}
	if s.top < 0 {
		s.top = 0
	}
}

// loginKey handles every key while the overlay is open.
func (m *model) loginKey(key tea.KeyMsg) tea.Cmd {
	s := m.login
	if s == nil {
		return nil
	}
	if key.Type == tea.KeyEsc || key.Type == tea.KeyCtrlC {
		m.closeLogin()
		return nil
	}
	switch {
	case s.cancel != nil: // validating: only cancel is live
	case s.chosen == nil:
		m.loginPickKey(key)
	default:
		return m.loginPromptKey(key)
	}
	return nil
}

// closeLogin drops the overlay, stopping a validation in flight and zeroing
// the typed key.
func (m *model) closeLogin() {
	s := m.login
	m.login = nil
	if s == nil {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	clear(s.input)
	s.input = nil
}

func (m *model) loginPickKey(key tea.KeyMsg) {
	s := m.login
	rows := s.filtered()
	switch key.Type {
	case tea.KeyUp:
		if s.index > 0 {
			s.index--
		}
	case tea.KeyDown:
		if s.index+1 < len(rows) {
			s.index++
		}
	case tea.KeyEnter:
		if s.index >= 0 && s.index < len(rows) {
			m.chooseLogin(&s.opts[rows[s.index]])
		}
	case tea.KeyBackspace:
		if r := []rune(s.query); len(r) > 0 {
			s.query = string(r[:len(r)-1])
			s.index, s.top = 0, 0
		}
	case tea.KeySpace:
		s.query += " "
		s.index, s.top = 0, 0
	case tea.KeyRunes:
		// A paste here is most likely the key itself, pasted before a
		// provider was chosen; drop it so it never shows in clear text.
		if !key.Alt && !key.Paste {
			s.query += strings.ReplaceAll(sanitize(string(key.Runes)), "\n", "")
			s.index, s.top = 0, 0
		}
	}
	s.scrollIntoView(len(s.filtered()))
}

func (m *model) loginPromptKey(key tea.KeyMsg) tea.Cmd {
	s := m.login
	switch key.Type {
	case tea.KeyBackspace:
		if len(s.input) > 0 {
			s.input[len(s.input)-1] = 0
			s.input = s.input[:len(s.input)-1]
		}
	case tea.KeySpace:
		s.input = append(s.input, ' ')
	case tea.KeyRunes:
		if key.Alt {
			return nil
		}
		for _, r := range key.Runes {
			if !unicode.IsControl(r) {
				s.input = append(s.input, r)
			}
		}
	case tea.KeyEnter:
		return m.submitLogin()
	}
	return nil
}

// submitLogin runs rt.Login on the typed key off the update loop.
func (m *model) submitLogin() tea.Cmd {
	s := m.login
	id, key := s.chosen.ID, string(s.input)
	clear(s.input)
	s.input = nil
	ctx, cancel := context.WithCancel(m.baseCtx)
	s.cancel = cancel
	login := m.rt.Login
	return func() tea.Msg {
		lines, err := login(ctx, id, key)
		return loginDoneMsg{state: s, lines: lines, err: err}
	}
}

// loginDone prints a finished login. A login the user dismissed meanwhile
// reports only a result that stored the key, never a failure.
func (m *model) loginDone(msg loginDoneMsg) {
	if m.login == msg.state {
		m.closeLogin()
	} else if msg.err != nil {
		return // the user dismissed the login; a failure has nothing to report
	}
	// A result without an error after esc still means the key was stored.
	if msg.err != nil {
		m.rows = append(m.rows, row{kind: rowError, text: "Login failed: " + msg.err.Error()})
	}
	for _, line := range msg.lines {
		m.rows = append(m.rows, row{kind: rowInfo, text: line})
	}
	if m.scroll == 0 {
		m.followTail()
	}
}

func (m *model) loginView(width int) []string {
	s := m.login
	if s == nil {
		return nil
	}
	if width < 30 {
		width = 30
	}
	if s.chosen != nil {
		return m.loginPromptView(width)
	}
	out := []string{ansiAccent + "Login" + ansiReset, trimStyled(ansiAccent+"> "+ansiReset+sanitize(s.query)+"_", width)}
	rows := s.filtered()
	if len(rows) == 0 {
		out = append(out, ansiDim+"  no matching providers"+ansiReset)
	}
	top := minInt(s.top, len(rows))
	end := minInt(top+loginPickVisible, len(rows))
	for r := top; r < end; r++ {
		o := s.opts[rows[r]]
		prefix, style := "  ", ""
		if r == s.index {
			prefix, style = "❯ ", ansiAccent
		}
		out = append(out, trimStyled(style+prefix+sanitize(o.ID)+ansiReset+"  "+ansiDim+sanitize(o.Name)+ansiReset, width))
	}
	return append(out, trimStyled(ansiDim+"↑/↓ providers · ↵ select · esc close"+ansiReset, width))
}

// loginPromptView renders the key prompt, wrapping each text to the width so
// a long URL or instruction is never cut off.
func (m *model) loginPromptView(width int) []string {
	s := m.login
	o := s.chosen
	var out []string
	add := func(style, text string) {
		for _, line := range wrapPlain(sanitize(text), width) {
			out = append(out, style+line+ansiReset)
		}
	}
	add(ansiAccent, "Login to "+o.Name)
	if o.AuthURL != "" {
		add(ansiDim, o.AuthURL)
	}
	if o.Instructions != "" {
		add("", o.Instructions)
	}
	add("", o.Prompt)
	if o.Placeholder != "" {
		add(ansiDim, "e.g., "+o.Placeholder)
	}
	if s.cancel != nil {
		progress := "Validating API key..."
		if o.Optional {
			progress = "Validating API key (optional)..."
		}
		return append(out, trimStyled(ansiDim+progress+" esc cancels"+ansiReset, width))
	}
	out = append(out, trimStyled(ansiAccent+"> "+ansiReset+strings.Repeat("•", len(s.input))+"_", width))
	return append(out, trimStyled(ansiDim+"↵ submit · esc cancel"+ansiReset, width))
}
