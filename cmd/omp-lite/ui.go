package main

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"omp-lite/internal/line"
	"omp-lite/internal/secrets"
	"omp-lite/internal/tools"
	"omp-lite/internal/tui"
)

// runUI starts the selected interactive front end. The TUI is the primary
// binary; -line selects the line interface without changing the artifact.
func runUI(ctx context.Context, a *app, lineMode bool, uiAsker *tui.Asker) error {
	if lineMode {
		rt := a.runtime()
		rt.SetAsker = func(asker tools.Asker) { a.tools.SetAsker(protectAnswers(asker, a.secrets)) }
		if approver, ok := a.approver.(*consoleApprover); ok {
			rt.SetPromptReader = func(read func(context.Context) (string, error)) { approver.read = read }
		}
		early := ctx.Err() != nil // a signal that came during startup
		err := line.Run(ctx, rt, a.input, a.out)
		// run's ctx is canceled by every SIGINT, also one line.Run took as
		// "abort this turn": only line.Run knows whether a signal ended the run.
		a.ctx = context.WithoutCancel(ctx)
		if early || rt.Signaled {
			stopped, cancel := context.WithCancel(a.ctx)
			cancel()
			a.ctx = stopped
		}
		return err
	}
	// Bubble Tea owns the terminal. A stray slog record on stderr scrolls the
	// alt screen and can leave a partial assistant row visible, so TUI logs go
	// to the agent dir instead of the terminal.
	restoreLog := tuiLogFile(a.home)
	defer restoreLog()
	asker := uiAsker
	if asker == nil {
		asker = tui.NewAsker()
	}
	a.tools.SetAsker(protectAnswers(asker, a.secrets))
	return tui.Run(ctx, &tui.Runtime{
		Asker:         asker,
		Loop:          a.loop,
		Session:       a.sess,
		ModelName:     a.modelName,
		ModelDisplay:  a.modelDisplay,
		SetModel:      a.setModel,
		Models:        a.pickerModels,
		Logins:        a.loginOptions,
		Login:         a.login,
		LoginBlocked:  a.loginBlocked,
		ListSessions:  a.listSessions,
		Resume:        a.resumeSession,
		RoleName:      a.roleName,
		History:       a.historySearch,
		AppendHistory: protectHistory(a.appendPromptHistory, a.secrets),
		Agents:        a.agentRows,
		Cost:          a.usageCost,
		StatusLine:    statusLineConfig(a.cfg),
		StatusCommand: a.statusCommand,
		ContextWindow: a.contextWindow,
		Usage:         a.usageReport,
		Secrets:       a.secrets,
		Plain:         a.plain,
	})
}

// answerScanner registers what the user types into an ask answer, so the same
// text is a placeholder when the tool result goes back to the model.
type answerScanner struct {
	tools.Asker
	secrets *secrets.Obfuscator
}

func (s answerScanner) Ask(ctx context.Context, req tools.AskRequest) (tools.AskAnswer, error) {
	answer, err := s.Asker.Ask(ctx, req)
	if err == nil {
		s.secrets.ScanPrompt(answer.Text)
	}
	return answer, err
}

// protectAnswers wraps an asker so its free-text answers are scanned.
func protectAnswers(asker tools.Asker, obf *secrets.Obfuscator) tools.Asker {
	if obf == nil {
		return asker
	}
	return answerScanner{Asker: asker, secrets: obf}
}

// protectHistory wraps a history writer so detected secrets reach
// history.db as placeholders.
func protectHistory(appendHistory func(string), obf *secrets.Obfuscator) func(string) {
	if obf == nil {
		return appendHistory
	}
	return func(prompt string) {
		obf.ScanPrompt(prompt)
		appendHistory(obf.Obfuscate(prompt))
	}
}

// makeApprover picks the approval surface that belongs to the selected front
// end. The TUI never reads the tty Bubble Tea owns; headless and -line runs
// ask on stdin.
func makeApprover(lineMode, allow bool, in io.Reader, out io.Writer, asker *tui.Asker) tools.Prompter {
	if lineMode {
		return &consoleApprover{allow: allow, in: bufio.NewReader(in), out: out}
	}
	return tuiApprover{allow: allow, asker: asker}
}

// tuiLogMaxBytes is the size past which the next run starts a fresh tui.log.
const tuiLogMaxBytes = 4 << 20

// tuiLogFile redirects slog away from the terminal for the TUI lifetime. If
// the log file cannot be opened, records are discarded so a warning can never
// scroll the alternate screen and corrupt the rendered rows.
func tuiLogFile(home string) func() {
	previous := slog.Default()
	var out io.Writer = io.Discard
	var file *os.File
	if home != "" {
		dir := filepath.Join(agentDir(home), "lite", "logs")
		if err := os.MkdirAll(dir, 0o755); err == nil {
			path := filepath.Join(dir, "tui.log")
			if info, err := os.Stat(path); err == nil && info.Size() > tuiLogMaxBytes {
				_ = os.Rename(path, path+".1") // keep one previous log, so the file cannot grow without bound
			}
			if opened, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				file, out = opened, opened
			}
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelWarn})))
	return func() {
		slog.SetDefault(previous)
		if file != nil {
			_ = file.Close()
		}
	}
}
