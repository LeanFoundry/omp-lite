package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func pickerOptions() []ModelOption {
	return []ModelOption{
		{Selector: "acme/test", Name: "Test Model", ContextWindow: 272000, CostIn: 0.3, CostOut: 1.2,
			Efforts: []string{"low", "medium", "high"}, TTFT: 1200 * time.Millisecond, TPS: 150},
		{Selector: "cc/deepseek/deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", ContextWindow: 272000, CostIn: 0.15, CostOut: 0.6,
			TTFT: 3700 * time.Millisecond, TPS: 103.4},
		{Selector: "globex/team/alias/opus", Name: "Opus", ContextWindow: 272000},
		{Selector: "big/million", ContextWindow: 1048576, CostIn: 15, CostOut: 75, Efforts: []string{"high"}},
	}
}

// pickerModel returns a model with the picker hook installed and the models
// SetModel was asked for.
func pickerModel(t *testing.T) (*model, *[]string) {
	t.Helper()
	rt, _ := newTestRuntime(t, fakeProvider{})
	var set []string
	rt.Models = func() []ModelOption { return pickerOptions() }
	rt.SetModel = func(key string) (string, error) {
		set = append(set, key)
		return key, nil
	}
	m := newTestModel(t, rt)
	m.modelKey = "acme/test:high"
	return m, &set
}

func altP(m *model) { send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}, Alt: true}) }

func pickerLines(m *model, width int) []string {
	var out []string
	for _, line := range m.modelPickView(width) {
		out = append(out, stripANSI(line))
	}
	return out
}

func TestModelPickerOpensOnCurrentModel(t *testing.T) {
	m, set := pickerModel(t)
	altP(m)
	if m.modelPick == nil {
		t.Fatal("alt+p did not open the picker")
	}
	lines := pickerLines(m, 100)
	if len(lines) != 7 {
		t.Fatalf("picker has %d lines, want title, query, 4 rows and hint: %q", len(lines), lines)
	}
	if lines[0] != "Switch Model · thinking high" {
		t.Fatalf("title = %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "> ") {
		t.Fatalf("query line = %q", lines[1])
	}
	wantRows := []struct{ prefix, parts string }{
		{"❯ acme/test ●", "1.2s 150t/s 272k $0.3/1.2"},
		{"  cc/deepseek/deepseek-v4.1-flash", "3.7s 103t/s 272k $0.15/0.6"},
		{"  globex/team/alias/opus", "272k free"},
		{"  big/million", "1M $15/75"},
	}
	for i, want := range wantRows {
		line := lines[2+i]
		if !strings.HasPrefix(line, want.prefix) || strings.Join(strings.Fields(line[len(want.prefix):]), " ") != want.parts {
			t.Fatalf("row %d = %q, want prefix %q and columns %q", i, line, want.prefix, want.parts)
		}
	}
	if !strings.Contains(lines[6], "↵ use for this session") || !strings.Contains(lines[6], "←/→ thinking") {
		t.Fatalf("hint = %q", lines[6])
	}
	if len(*set) != 0 {
		t.Fatalf("opening called SetModel: %v", *set)
	}
}

func TestModelPickerFiltersByQuery(t *testing.T) {
	m, _ := pickerModel(t)
	altP(m)
	typeText(m, "DEEP")
	lines := pickerLines(m, 100)
	if len(lines) != 4 || !strings.HasPrefix(lines[1], "> DEEP") || !strings.Contains(lines[2], "cc/deepseek/deepseek-v4.1-flash") {
		t.Fatalf("filtered picker = %q", lines)
	}
	// The display name matches too, case-insensitively.
	press(m, tea.KeyBackspace)
	press(m, tea.KeyBackspace)
	press(m, tea.KeyBackspace)
	press(m, tea.KeyBackspace)
	typeText(m, "test model")
	if lines := pickerLines(m, 100); len(lines) != 4 || !strings.Contains(lines[2], "acme/test") {
		t.Fatalf("name filter = %q", lines)
	}
	typeText(m, "zzz")
	if lines := pickerLines(m, 100); len(lines) != 4 || strings.TrimSpace(lines[2]) != "no matching models" {
		t.Fatalf("empty filter = %q", lines)
	}
	press(m, tea.KeyEnter)
	if m.modelPick == nil {
		t.Fatal("enter with no match closed the picker")
	}
}

func TestModelPickerThinkingLevelAndEnter(t *testing.T) {
	m, set := pickerModel(t)
	altP(m)
	press(m, tea.KeyLeft)
	if lines := pickerLines(m, 100); lines[0] != "Switch Model · thinking medium" {
		t.Fatalf("title after left = %q", lines[0])
	}
	press(m, tea.KeyEnter)
	if got := strings.Join(*set, ","); got != "acme/test:medium" {
		t.Fatalf("SetModel calls = %q, want acme/test:medium", got)
	}
	if m.modelPick != nil {
		t.Fatal("enter did not close the picker")
	}
	if m.modelKey != "acme/test:medium" {
		t.Fatalf("modelKey = %q", m.modelKey)
	}
	if last := m.rows[len(m.rows)-1]; last.kind != rowInfo || last.text != "model acme/test:medium" {
		t.Fatalf("last row = %q", last.text)
	}
}

func TestModelPickerThinkingLadderEnds(t *testing.T) {
	m, set := pickerModel(t)
	altP(m)
	for i := 0; i < 6; i++ {
		press(m, tea.KeyLeft)
	}
	if lines := pickerLines(m, 100); lines[0] != "Switch Model · thinking off" {
		t.Fatalf("title at the bottom = %q", lines[0])
	}
	for i := 0; i < 6; i++ {
		press(m, tea.KeyRight)
	}
	press(m, tea.KeyEnter)
	if got := strings.Join(*set, ","); got != "acme/test:high" {
		t.Fatalf("SetModel calls = %q, want acme/test:high", got)
	}
}

// A model whose thinking cannot be turned off has no off step, and one without
// a level of its own starts at its first effort.
func TestModelPickerRequiresEffortHasNoOff(t *testing.T) {
	o := ModelOption{Selector: "p/must", Efforts: []string{"low", "high"}, RequiresEffort: true}
	if got := strings.Join(o.steps(), ","); got != "low,high" {
		t.Fatalf("steps = %q, want low,high", got)
	}
	if got := (&modelPickState{}).level(o); got != "low" {
		t.Fatalf("level = %q, want low", got)
	}
}

func TestModelPickerNonReasoningModelHasNoLevel(t *testing.T) {
	m, set := pickerModel(t)
	altP(m)
	press(m, tea.KeyDown)
	press(m, tea.KeyRight)
	if lines := pickerLines(m, 100); lines[0] != "Switch Model" {
		t.Fatalf("title for a model without efforts = %q", lines[0])
	}
	press(m, tea.KeyEnter)
	if got := strings.Join(*set, ","); got != "cc/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("SetModel calls = %q, want the bare selector", got)
	}
}

func TestModelPickerEscClosesWithoutSwitching(t *testing.T) {
	for _, key := range []tea.KeyType{tea.KeyEsc, tea.KeyCtrlC} {
		m, set := pickerModel(t)
		altP(m)
		press(m, tea.KeyDown)
		press(m, key)
		if m.modelPick != nil || len(*set) != 0 || m.modelKey != "acme/test:high" || m.quit {
			t.Fatalf("key %v: picker=%v set=%v modelKey=%q quit=%v", key, m.modelPick, *set, m.modelKey, m.quit)
		}
	}
}

func TestModelPickerWorksMidTurn(t *testing.T) {
	m, set := pickerModel(t)
	m.busy, m.inTurn = true, true
	altP(m)
	if m.modelPick == nil {
		t.Fatal("alt+p ignored during a turn")
	}
	press(m, tea.KeyDown)
	press(m, tea.KeyEnter)
	if got := strings.Join(*set, ","); got != "cc/deepseek/deepseek-v4.1-flash" {
		t.Fatalf("SetModel calls = %q", got)
	}
	if !m.busy || !m.inTurn {
		t.Fatal("switching a model must leave the turn running")
	}
}

func TestBareModelCommandOpensPicker(t *testing.T) {
	m, _ := pickerModel(t)
	m.busy, m.inTurn = true, true
	typeText(m, "/model")
	press(m, tea.KeyEnter)
	if m.modelPick == nil {
		t.Fatalf("bare /model did not open the picker; rows=%d", len(m.rows))
	}
	press(m, tea.KeyEsc)
	m.command("/model acme/other")
	if last := m.rows[len(m.rows)-1]; last.text != "model acme/other" {
		t.Fatalf("/model <key> = %q", last.text)
	}
}

func TestModelPickerFallsBackWithoutHook(t *testing.T) {
	rt, _ := newTestRuntime(t, fakeProvider{})
	m := newTestModel(t, rt)
	m.command("/model")
	if m.modelPick != nil || m.rows[len(m.rows)-1].text != "model acme/test" {
		t.Fatalf("bare /model without hook: picker=%v last=%q", m.modelPick, m.rows[len(m.rows)-1].text)
	}
	altP(m)
	if m.modelPick != nil || m.rows[len(m.rows)-1].kind != rowError {
		t.Fatalf("alt+p without hook: picker=%v last=%#v", m.modelPick, m.rows[len(m.rows)-1])
	}
}

func TestModelPickerSetModelErrorIsReported(t *testing.T) {
	m, _ := pickerModel(t)
	m.rt.SetModel = func(string) (string, error) { return "", errors.New("no key") }
	altP(m)
	press(m, tea.KeyEnter)
	if last := m.rows[len(m.rows)-1]; last.kind != rowError || last.text != "no key" || m.modelPick != nil {
		t.Fatalf("last row = %#v, picker=%v", last, m.modelPick)
	}
	if m.modelKey != "acme/test:high" {
		t.Fatalf("modelKey = %q", m.modelKey)
	}
}

func TestModelPickerFitsNarrowWidth(t *testing.T) {
	m, _ := pickerModel(t)
	m.rt.Models = func() []ModelOption {
		return []ModelOption{{Selector: "provider/" + strings.Repeat("very-long-model-name-", 5), ContextWindow: 272000, CostIn: 0.3, CostOut: 1.2,
			TTFT: 1200 * time.Millisecond, TPS: 150}}
	}
	altP(m)
	for _, width := range []int{40, 60} {
		lines := pickerLines(m, width)
		row := lines[2]
		if displayWidth(row) > width {
			t.Fatalf("row is %d wide at width %d: %q", displayWidth(row), width, row)
		}
		fields := strings.Fields(row)
		if tail := strings.Join(fields[len(fields)-4:], " "); !strings.Contains(row, "…") || tail != "1.2s 150t/s 272k $0.3/1.2" {
			t.Fatalf("row at width %d = %q, want a trimmed name and the right columns", width, row)
		}
	}
}

func TestModelPickerScrollsWindow(t *testing.T) {
	m, _ := pickerModel(t)
	var many []ModelOption
	for i := 0; i < 25; i++ {
		many = append(many, ModelOption{Selector: "p/m" + string(rune('a'+i))})
	}
	m.rt.Models = func() []ModelOption { return many }
	m.modelKey = "p/ma"
	altP(m)
	for i := 0; i < 15; i++ {
		press(m, tea.KeyDown)
	}
	lines := pickerLines(m, 80)
	if len(lines) != 2+10+1 {
		t.Fatalf("window is %d lines: %q", len(lines), lines)
	}
	if !strings.HasPrefix(lines[len(lines)-2], "❯ p/mp") {
		t.Fatalf("selected row is not at the window's end: %q", lines)
	}
}

func TestModelPickerShowsWhatEnterSends(t *testing.T) {
	// A session level outside the model's steps is shown as it is and sent as
	// it is, until the user steps it.
	for _, level := range []string{"auto", "minimal"} {
		m, set := pickerModel(t)
		m.modelKey = "acme/test:" + level
		altP(m)
		if lines := pickerLines(m, 100); lines[0] != "Switch Model · thinking "+level {
			t.Fatalf("title = %q, want thinking %s", lines[0], level)
		}
		press(m, tea.KeyEnter)
		if got := strings.Join(*set, ","); got != "acme/test:"+level {
			t.Fatalf("SetModel calls = %q, want acme/test:%s", got, level)
		}
	}
	m, set := pickerModel(t)
	m.modelKey = "acme/test:auto"
	altP(m)
	press(m, tea.KeyRight)
	press(m, tea.KeyEnter)
	if got := strings.Join(*set, ","); got != "acme/test:low" {
		t.Fatalf("after stepping, SetModel calls = %q, want acme/test:low", got)
	}
}

func TestModelPickerQueryDropsNewlines(t *testing.T) {
	m, _ := pickerModel(t)
	altP(m)
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("de\nep\r\n"), Paste: true})
	lines := pickerLines(m, 100)
	if len(lines) != 4 || lines[1] != "> deep_" || !strings.Contains(lines[2], "cc/deepseek") {
		t.Fatalf("picker after a multi-line paste = %q", lines)
	}
}

func TestModelPickerSanitizesSelector(t *testing.T) {
	m, _ := pickerModel(t)
	rt := m.rt
	rt.Models = func() []ModelOption {
		return append(pickerOptions(), ModelOption{Selector: "ev\x1b[31mil/model"})
	}
	altP(m)
	for _, line := range m.modelPickView(100) {
		if strings.Contains(line, "\x1b[31m") {
			t.Fatalf("selector escape reached the picker: %q", line)
		}
	}
}
