package tui

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func loginOptions() []LoginOption {
	return []LoginOption{
		{ID: "zai", Name: "Z.AI (GLM Coding Plan)", AuthURL: "https://z.ai/keys", Instructions: "Copy your key",
			Prompt: "Paste your Z.AI API key", Placeholder: "sk-..."},
		{ID: "deepseek", Name: "DeepSeek", Prompt: "Paste your DeepSeek key", Optional: true},
		{ID: "secretlab", Name: "Secret Lab", Prompt: "Key?", Hidden: true},
		{ID: "ollama", Name: "Ollama", Prompt: "Key? (blank is fine)"},
		{ID: "gone", Name: "Gone", Prompt: "Key?", Hidden: true, Disabled: "Gone shut down."},
	}
}

type loginCall struct{ id, key string }

// loginModel installs login hooks that record their calls and answer with
// lines and err.
func loginModel(t *testing.T, lines []string, err error) (*model, *[]loginCall, *Runtime) {
	t.Helper()
	rt, _ := newTestRuntime(t, fakeProvider{})
	var mu sync.Mutex
	var calls []loginCall
	rt.Logins = func() []LoginOption { return loginOptions() }
	rt.Login = func(_ context.Context, id, key string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, loginCall{id, key})
		return lines, err
	}
	return newTestModel(t, rt), &calls, rt
}

func loginLines(m *model) []string {
	var out []string
	for _, line := range m.loginView(100) {
		out = append(out, stripANSI(line))
	}
	return out
}

func rowTexts(m *model) string {
	var b strings.Builder
	for _, r := range m.rows {
		b.WriteString(r.text + "\n")
	}
	return b.String()
}

// submitLogin presses Enter and delivers the hook's result to the model.
func submitLogin(t *testing.T, m *model) {
	t.Helper()
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("submitting a key returned no command")
	}
	m.Update(cmd())
}

func TestLoginPickerFilters(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.command("/login")
	if m.login == nil {
		t.Fatal("/login did not open the picker")
	}
	lines := loginLines(m)
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"zai", "DeepSeek", "ollama"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("picker misses %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "secretlab") || strings.Contains(joined, "Secret Lab") {
		t.Fatalf("picker lists a hidden provider:\n%s", joined)
	}
	typeText(m, "GLM")
	if joined := strings.Join(loginLines(m), "\n"); !strings.Contains(joined, "zai") || strings.Contains(joined, "DeepSeek") {
		t.Fatalf("name filter:\n%s", joined)
	}
	for range 3 {
		press(m, tea.KeyBackspace)
	}
	typeText(m, "olla")
	if joined := strings.Join(loginLines(m), "\n"); !strings.Contains(joined, "ollama") || strings.Contains(joined, "zai") {
		t.Fatalf("id filter:\n%s", joined)
	}
	typeText(m, "zzz")
	if joined := strings.Join(loginLines(m), "\n"); !strings.Contains(joined, "no matching") {
		t.Fatalf("empty filter:\n%s", joined)
	}
	press(m, tea.KeyEnter)
	if m.login == nil || m.login.chosen != nil {
		t.Fatal("enter with no match must stay in the picker")
	}
}

func TestLoginPickerChoosesWithArrows(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.command("/login")
	press(m, tea.KeyDown)
	press(m, tea.KeyEnter)
	if m.login == nil || m.login.chosen == nil || m.login.chosen.ID != "deepseek" {
		t.Fatalf("login = %+v", m.login)
	}
	if joined := strings.Join(loginLines(m), "\n"); !strings.Contains(joined, "Paste your DeepSeek key") {
		t.Fatalf("prompt view:\n%s", joined)
	}
}

func TestLoginPromptMasksInput(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.command("/login zai")
	if m.login == nil || m.login.chosen == nil || m.login.chosen.ID != "zai" {
		t.Fatalf("/login zai did not reach the prompt: %+v", m.login)
	}
	joined := strings.Join(loginLines(m), "\n")
	for _, want := range []string{"Z.AI (GLM Coding Plan)", "https://z.ai/keys", "Copy your key", "Paste your Z.AI API key", "e.g., sk-..."} {
		if !strings.Contains(joined, want) {
			t.Fatalf("prompt view misses %q:\n%s", want, joined)
		}
	}
	typeText(m, "sk-é1")
	view := strings.Join(loginLines(m), "\n")
	if strings.Contains(strings.ReplaceAll(view, "e.g., sk-...", ""), "sk-") {
		t.Fatalf("typed key visible:\n%s", view)
	}
	if got := strings.Count(view, "•"); got != 5 {
		t.Fatalf("%d bullets for 5 runes:\n%s", got, view)
	}
	press(m, tea.KeyBackspace)
	if got := strings.Count(strings.Join(loginLines(m), "\n"), "•"); got != 4 {
		t.Fatalf("%d bullets after backspace", got)
	}
	// A paste is one rune message; newlines inside it are dropped.
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("ab\r\ncd\n"), Paste: true})
	if got := string(m.login.input); got != "sk-éabcd" {
		t.Fatalf("input = %q, want the paste without newlines", got)
	}

	// Without an auth URL and instructions neither line is shown.
	m.login = nil
	m.command("/login deepseek")
	joined = strings.Join(loginLines(m), "\n")
	if strings.Contains(joined, "e.g.,") || strings.Contains(joined, "https://") {
		t.Fatalf("optional lines shown:\n%s", joined)
	}
}

func TestLoginSubmitReportsResult(t *testing.T) {
	m, calls, _ := loginModel(t, []string{"Successfully logged in to Z.AI", "Credentials saved to /x/agent.db"}, nil)
	m.command("/login zai")
	typeText(m, "sk-abc")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("no command")
	}
	if got := strings.Join(loginLines(m), "\n"); !strings.Contains(got, "Validating API key...") || strings.Contains(got, "sk-abc") {
		t.Fatalf("validating view:\n%s", got)
	}
	if len(m.login.input) != 0 {
		t.Fatal("input kept after submit")
	}
	m.Update(cmd())
	if m.login != nil {
		t.Fatal("overlay stayed open after the result")
	}
	if len(*calls) != 1 || (*calls)[0] != (loginCall{"zai", "sk-abc"}) {
		t.Fatalf("calls = %+v", *calls)
	}
	if got := rowTexts(m); !strings.Contains(got, "Successfully logged in to Z.AI\nCredentials saved to /x/agent.db\n") {
		t.Fatalf("rows:\n%s", got)
	}

	// The optional variant of the progress text.
	m.command("/login deepseek")
	typeText(m, "k")
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got := strings.Join(loginLines(m), "\n"); !strings.Contains(got, "Validating API key (optional)...") {
		t.Fatalf("optional view:\n%s", got)
	}
}

func TestLoginFailureIsReported(t *testing.T) {
	m, _, _ := loginModel(t, nil, errors.New("Z.AI API key validation failed (401)"))
	m.command("/login zai")
	typeText(m, "sk-abc")
	submitLogin(t, m)
	if m.login != nil {
		t.Fatal("overlay stayed open after a failure")
	}
	if got := rowTexts(m); !strings.Contains(got, "Login failed: Z.AI API key validation failed (401)") {
		t.Fatalf("rows:\n%s", got)
	}
}

func TestLoginUnknownProviderAndMissingHooks(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.command("/login sk-live-NOT-A-PROVIDER")
	if m.login != nil {
		t.Fatal("unknown id opened the overlay")
	}
	got := rowTexts(m)
	if !strings.Contains(got, "unknown login provider; run /login to pick one") || strings.Contains(got, "NOT-A-PROVIDER") {
		t.Fatalf("rows:\n%s", got)
	}

	m.rt.Logins = func() []LoginOption { return nil }
	m.command("/login")
	if got := rowTexts(m); !strings.Contains(got, "scripts/install.sh") {
		t.Fatalf("empty list message:\n%s", got)
	}
	m.rt.Logins, m.rt.Login = nil, nil
	m.command("/login")
	if got := rowTexts(m); !strings.Contains(got, "/login is unavailable in this build") {
		t.Fatalf("no hooks message:\n%s", got)
	}
}

func TestLoginKeyNeverRecorded(t *testing.T) {
	const key = "sk-NEVER-RECORD-ME-1234"
	m, _, rt := loginModel(t, []string{"Successfully logged in to Z.AI"}, nil)
	var appended []string
	rt.AppendHistory = func(prompt string) { appended = append(appended, prompt) }

	// Typed into the prompt, while a turn is running, and passed as an argument.
	m.busy, m.inTurn = true, true
	typeText(m, "/login zai")
	press(m, tea.KeyEnter)
	typeText(m, key)
	if got := len(rt.Loop.TakeSteers()); got != 0 {
		t.Fatalf("%d steers queued while typing a key", got)
	}
	press(m, tea.KeyBackspace)
	typeText(m, key[len(key)-1:])
	submitLogin(t, m)
	typeText(m, "/login "+key)
	press(m, tea.KeyEnter)

	leaks := []string{rowTexts(m), strings.Join(m.history, "\n"), strings.Join(appended, "\n"), strings.Join(plainView(m), "\n"), m.editor.String()}
	for _, steer := range rt.Loop.TakeSteers() {
		leaks = append(leaks, steer)
	}
	records, err := m.rt.Session.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		if r.Message != nil {
			for _, part := range r.Message.Content {
				leaks = append(leaks, part.Text)
			}
		}
	}
	for i, text := range leaks {
		if strings.Contains(text, key) || strings.Contains(text, key[:10]) {
			t.Fatalf("leak %d holds the key:\n%s", i, text)
		}
	}
	if len(appended) != 0 || len(m.history) != 0 {
		t.Fatalf("history recorded %q / %q", appended, m.history)
	}
}

func TestLoginWhileBusy(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.busy, m.inTurn = true, true
	typeText(m, "/login")
	press(m, tea.KeyEnter)
	if m.login == nil {
		t.Fatal("/login is blocked during a turn")
	}
	if strings.Contains(rowTexts(m), "unavailable while working") {
		t.Fatal("/login treated as a transcript-replacing command")
	}
	if busyBlocked["/login"] {
		t.Fatal("/login in busyBlocked")
	}
}

func TestLoginSurvivesTurnEnd(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.busy, m.inTurn = true, true
	m.command("/login zai")
	typeText(m, "sk-abc")
	m.ask = nil
	m.Update(turnDoneMsg{})
	if m.login == nil || m.login.chosen == nil || string(m.login.input) != "sk-abc" {
		t.Fatalf("turn end disturbed the login: %+v", m.login)
	}
	// Keys still go to the overlay, not the editor.
	typeText(m, "d")
	if m.editor.String() != "" || string(m.login.input) != "sk-abcd" {
		t.Fatalf("editor %q input %q", m.editor.String(), string(m.login.input))
	}
}

func TestLoginEscCancels(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.command("/login")
	press(m, tea.KeyEsc)
	if m.login != nil {
		t.Fatal("esc did not close the picker")
	}
	m.command("/login zai")
	typeText(m, "sk-abc")
	press(m, tea.KeyCtrlC)
	if m.login != nil || m.editor.String() != "" {
		t.Fatal("ctrl+c did not cancel the prompt")
	}

	// Esc during validation cancels the context. A late result with an error is
	// dropped; one without an error means the key was stored, so it is reported.
	rt := m.rt
	var hookCalls []loginCall
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	var result error
	rt.Login = func(ctx context.Context, id, key string) ([]string, error) {
		hookCalls = append(hookCalls, loginCall{id, key})
		started <- ctx
		<-release
		return []string{"Successfully logged in to Z.AI"}, result
	}
	escDuringValidation := func() string {
		release = make(chan struct{})
		m.command("/login zai")
		typeText(m, "sk-abc")
		before := len(m.rows) // after the auth URL row
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
		done := make(chan tea.Msg, 1)
		go func() { done <- cmd() }()
		ctx := <-started
		press(m, tea.KeyEsc)
		if m.login != nil {
			t.Fatal("esc during validation kept the overlay")
		}
		if ctx.Err() == nil {
			t.Fatal("esc during validation did not cancel the context")
		}
		close(release)
		m.Update(<-done)
		var b strings.Builder
		for _, r := range m.rows[before:] {
			b.WriteString(r.text + "\n")
		}
		return b.String()
	}
	result = errors.New("Login cancelled")
	if got := escDuringValidation(); got != "" {
		t.Fatalf("a cancelled login reported:\n%s", got)
	}
	result = nil
	if got := escDuringValidation(); got != "Successfully logged in to Z.AI\n" {
		t.Fatalf("a login that stored its key after esc reported:\n%q", got)
	}
	if want := []loginCall{{"zai", "sk-abc"}, {"zai", "sk-abc"}}; !reflect.DeepEqual(hookCalls, want) {
		t.Fatalf("hook calls = %+v, want %+v", hookCalls, want)
	}
}

func TestLoginDisabledProviderRefusesBeforePrompt(t *testing.T) {
	m, calls, _ := loginModel(t, nil, nil)
	m.command("/login gone")
	if m.login != nil {
		t.Fatal("a disabled provider opened the prompt")
	}
	if got := rowTexts(m); !strings.Contains(got, "gone is turned off: Gone shut down.") {
		t.Fatalf("rows:\n%s", got)
	}
	m.command("/login")
	if joined := strings.Join(loginLines(m), "\n"); strings.Contains(joined, "Gone") {
		t.Fatalf("picker lists a disabled provider:\n%s", joined)
	}
	if len(*calls) != 0 {
		t.Fatalf("calls = %+v", *calls)
	}
}

func TestLoginPromptWrapsToWidth(t *testing.T) {
	const url = "https://wandb.ai/settings/some/long/path/that/keeps/going/and/going/until/it/is/longer/than/eighty/columns"
	const instructions = "Create or select a CoreWeave Serverless Inference project, add export COREWEAVE_PROJECT=<team>/<project> to your shell startup file (for example ~/.zshrc, ~/.bashrc, or your shell's profile/rc file) for the OpenAI-Project header, then copy your API key from account settings"
	m, _, rt := loginModel(t, nil, nil)
	rt.Logins = func() []LoginOption {
		return []LoginOption{{ID: "coreweave", Name: "CoreWeave", AuthURL: url, Instructions: instructions,
			Prompt: "Paste your CoreWeave Serverless Inference API key and then press enter to validate it against the endpoint", Placeholder: "api-key"}}
	}
	m.command("/login coreweave")
	lines := m.loginView(80)
	for _, line := range lines {
		if w := displayWidth(stripANSI(line)); w > 80 {
			t.Fatalf("line is %d columns wide: %q", w, stripANSI(line))
		}
	}
	var plain []string
	for _, line := range lines {
		plain = append(plain, stripANSI(line))
	}
	view := strings.Join(plain, "\n")
	if !strings.Contains(strings.ReplaceAll(view, "\n", ""), url) {
		t.Fatalf("auth URL cut off:\n%s", view)
	}
	if !strings.Contains(strings.Join(strings.Fields(view), " "), instructions) {
		t.Fatalf("instructions cut off:\n%s", view)
	}
	if !strings.Contains(strings.Join(strings.Fields(view), " "), "press enter to validate it against the endpoint") {
		t.Fatalf("prompt cut off:\n%s", view)
	}
	// The URL is also a transcript row, so it can be selected and copied.
	var found int
	for _, r := range m.rows {
		if r.text == url {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("URL appears in %d transcript rows:\n%s", found, rowTexts(m))
	}
}

func TestLoginPickerDropsPaste(t *testing.T) {
	m, _, _ := loginModel(t, nil, nil)
	m.command("/login")
	send(m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("sk-secret-123"), Paste: true})
	if m.login.query != "" {
		t.Fatalf("query = %q, want the paste dropped", m.login.query)
	}
	if joined := strings.Join(loginLines(m), "\n"); strings.Contains(joined, "sk-secret-123") {
		t.Fatalf("pasted key shown in the picker:\n%s", joined)
	}
}

func TestLoginShowsKeyPageURLWithoutInstructions(t *testing.T) {
	const url = "https://example.com/keys"
	m, _, rt := loginModel(t, nil, nil)
	rt.Logins = func() []LoginOption {
		return []LoginOption{{ID: "acme", Name: "Acme", AuthURL: url, Prompt: "Paste your key", Placeholder: "api-key"}}
	}
	m.command("/login acme")
	var plain []string
	for _, line := range m.loginView(80) {
		plain = append(plain, stripANSI(line))
	}
	if view := strings.Join(plain, "\n"); !strings.Contains(view, url) {
		t.Fatalf("key page URL missing from the prompt:\n%s", view)
	}
	var found int
	for _, r := range m.rows {
		if r.text == url {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("URL appears in %d transcript rows:\n%s", found, rowTexts(m))
	}
}

func TestLoginPickerSanitizesProviderID(t *testing.T) {
	m, _, rt := loginModel(t, nil, nil)
	rt.Logins = func() []LoginOption {
		return []LoginOption{{ID: "ev\x1b[31mil", Name: "Evil", Prompt: "Key?"}}
	}
	m.command("/login")
	for _, line := range m.loginView(80) {
		if strings.Contains(line, "\x1b[31m") {
			t.Fatalf("provider id escape reached the picker: %q", line)
		}
	}
}

// Where a key cannot be stored, /login says what to do instead of asking for one.
func TestLoginBlockedShowsTheWayOut(t *testing.T) {
	m, calls, rt := loginModel(t, nil, nil)
	rt.LoginBlocked = func() string { return "create models.yml" }
	for _, command := range []string{"/login", "/login deepseek"} {
		m.rows = nil
		m.command(command)
		if m.login != nil || rowTexts(m) != "create models.yml\n" {
			t.Fatalf("%s: overlay %v, rows %q", command, m.login != nil, rowTexts(m))
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("calls = %v", *calls)
	}
}
