package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"omp-lite/internal/loop"
	"omp-lite/internal/ompwire"
	"omp-lite/internal/tools"
)

// printModes are the values omp's --mode accepts (cli/flag-tables.ts).
var printModes = []string{"text", "json", "rpc", "rpc-ui", "acp"}

func validMode(mode string) bool {
	for _, m := range printModes {
		if m == mode {
			return true
		}
	}
	return false
}

// invalidModeMessage is omp's text for a --mode value outside its set.
func invalidModeMessage(value string) string {
	quoted, _ := json.Marshal(value)
	return fmt.Sprintf("Error: Invalid --mode value: %s. Expected one of: %s.", quoted, strings.Join(printModes, ", "))
}

// sessionWireVersion is omp's session file version (CURRENT_SESSION_VERSION);
// the json header claims it so omp readers accept the line.
const sessionWireVersion = 3

var (
	ansiPattern    = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)
	controlPattern = regexp.MustCompile(`[\x00-\x08\x0B-\x1F\x7F-\x{9F}]`)
)

// sanitizeText strips terminal escapes and control characters, as omp's
// sanitizeText does for text-mode output.
func sanitizeText(text string) string {
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "")
	}
	text = ansiPattern.ReplaceAllString(text, "")
	return controlPattern.ReplaceAllString(text, "")
}

var lineBreaks = regexp.MustCompile(`[\r\n\t]+`)

func singleLine(text string) string { return lineBreaks.ReplaceAllString(sanitizeText(text), " ") }

// stdinNoticeDelay is how long a piped stdin may stay silent before the
// waiting notice appears; omp waits 1 s.
var stdinNoticeDelay = time.Second

// readPipedInput reads stdin as prompt text, as omp's readPipedInput does:
// nothing for a terminal, nothing for whitespace only, else the text as is.
// A producer that neither writes nor closes gets a notice on stderr.
func readPipedInput(ctx context.Context, stdin io.Reader, stderr io.Writer) (string, error) {
	if file, ok := stdin.(*os.File); ok {
		if info, err := file.Stat(); err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return "", nil
		}
	}
	fired := make(chan struct{})
	timer := time.AfterFunc(stdinNoticeDelay, func() {
		defer close(fired)
		fmt.Fprintln(stderr, "Reading prompt from piped stdin (waiting for EOF; Ctrl+C to abort)\u2026")
	})
	type readResult struct {
		data []byte
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(stdin)
		done <- readResult{data, err}
	}()
	var read readResult
	select {
	case read = <-done:
	case <-ctx.Done():
		read.err = ctx.Err() // the reader goroutine ends with the process
	}
	if !timer.Stop() {
		<-fired
	}
	data, err := read.data, read.err
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", nil
	}
	return string(data), nil
}

// readPrintPrompt resolves the prompt of a print-mode run as omp's
// buildInitialMessage does: piped stdin, then a newline, then the -p text or
// the positional words. fromCLI is false once stdin is part of the prompt,
// whose text is never run as a slash command.
func readPrintPrompt(ctx context.Context, flagPrompt string, words []string, stdin io.Reader, stderr io.Writer) (prompt string, fromCLI bool, err error) {
	body := flagPrompt
	if body == "" {
		body = strings.Join(words, " ")
	}
	piped, err := readPipedInput(ctx, stdin, stderr)
	switch {
	case err != nil:
		return "", false, err
	case piped == "":
		return body, body != "", nil
	case body == "":
		return piped, false, nil
	}
	return piped + "\n" + body, false, nil
}

// lockedWriter serializes whole-line writes: a tool's progress can be reported
// from its own goroutine.
type lockedWriter struct {
	mu   sync.Mutex
	w    io.Writer
	errw io.Writer // where a frame that cannot be encoded is reported
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (l *lockedWriter) line(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(l.errw, "omp-lite: dropped an event that cannot be encoded: %v\n", err)
		return
	}
	l.Write(append(data, '\n'))
}

// isCompactCommand reports whether prompt is /compact, with or without
// arguments, which print mode runs locally (print-mode.ts PRINT_DISPATCHED_COMMANDS).
func isCompactCommand(prompt string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(prompt), "/compact")
	return ok && (rest == "" || rest[0] == ' ' || rest[0] == ':')
}

// runPrint runs one prompt in omp's print mode and returns the exit code.
// mode "json" writes the session header and one omp event per line on stdout;
// "text" writes the final answer after the run, with the working indicator
// and retries on stderr. fromCLI is false when the prompt came from stdin. With
// yield, the --output-schema tool, the run's result is what it took.
func runPrint(ctx context.Context, a *app, mode, prompt string, fromCLI bool, yield *tools.YieldTool) int {
	stdout := &lockedWriter{w: a.out, errw: a.err}
	if mode == "json" {
		header := a.sess.Header()
		stdout.line(map[string]any{
			"type":      "session",
			"version":   sessionWireVersion,
			"id":        header.ID,
			"timestamp": header.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z"),
			"cwd":       header.Cwd,
		})
	}
	if prompt == "" {
		if yield != nil {
			return printYield(a, mode, stdout, nil)
		}
		return 0 // omp prints the header and exits when there is nothing to run
	}
	if fromCLI && isCompactCommand(prompt) {
		code := printCompact(ctx, a, mode, stdout)
		if code == 0 && yield != nil {
			return printYield(a, mode, stdout, nil)
		}
		return code
	}

	var finalMessages []ompwire.Message
	adapter := ompwire.NewAdapter(a.wireMeta, func(ev ompwire.Event) {
		if mode == "json" {
			stdout.line(ompwire.Printable(ev))
		}
		switch ev["type"] {
		case "auto_retry_start":
			fmt.Fprintf(a.err, "Retrying (%d/%d): %s\n", ev["attempt"], ev["maxAttempts"], singleLine(ev["errorMessage"].(string)))
		case "agent_end":
			finalMessages, _ = ev["messages"].([]ompwire.Message)
		}
	})
	adapter.SetScrub(a.secrets.Obfuscate)
	adapter.SetHold(a.secrets.PartialSecretLen)
	a.loop.SetOut(adapter.Handle)
	turn := func(prompt string) (last *ompwire.AssistantMessage, failed bool, err error) {
		a.secrets.ScanPrompt(prompt)
		adapter.Begin(a.secrets.Obfuscate(prompt))
		err = a.loop.Turn(ctx, prompt)
		adapter.End(err)
		for i := len(finalMessages) - 1; i >= 0 && last == nil; i-- {
			if msg, ok := finalMessages[i].(ompwire.AssistantMessage); ok {
				last = &msg
			}
		}
		return last, last != nil && (last.StopReason == "error" || last.StopReason == "aborted"), err
	}
	if mode == "text" {
		fmt.Fprintln(a.err, "Working...")
	}
	last, failed, err := turn(prompt)
	for n := 1; yield != nil && n <= maxYieldReminders && !failed && err == nil && yield.Result() == nil; n++ {
		last, failed, err = turn(yieldReminder(n))
	}
	if mode == "text" {
		switch {
		case failed:
			text := last.ErrorMessage
			if text == "" {
				text = "Request " + last.StopReason
			}
			fmt.Fprintln(a.err, sanitizeText(text))
		case last != nil && yield == nil:
			for _, block := range last.Content {
				if text, ok := block.(ompwire.TextContent); ok {
					fmt.Fprintln(stdout, sanitizeText(text.Text))
				}
			}
		}
	}
	if failed {
		return 1
	}
	if err != nil {
		var paused *loop.RoundLimitError
		if errors.As(err, &paused) || last == nil {
			fmt.Fprintf(a.err, "omp-lite: %v\n", err)
		}
		return 1
	}
	if yield != nil {
		return printYield(a, mode, stdout, yield.Result())
	}
	return 0
}

// printCompact runs /compact locally and reports the outcome on stderr as omp
// does. In json mode the compaction frames bracket it, as omp's session events
// do. A focus argument is dropped: the local summary takes none.
func printCompact(ctx context.Context, a *app, mode string, stdout *lockedWriter) int {
	if mode == "json" {
		stdout.line(ompwire.Event{"type": "manual_compaction_start"})
	}
	err := a.compact(ctx)
	if mode == "json" {
		end := ompwire.Event{"type": "manual_compaction_end", "aborted": errors.Is(err, context.Canceled)}
		if err != nil {
			end["errorMessage"] = err.Error()
		}
		stdout.line(end)
	}
	switch {
	case err == nil:
		fmt.Fprintln(a.err, "Compaction complete.")
		return 0
	case errors.Is(err, context.Canceled):
		// omp stays silent after an interrupt
	default:
		fmt.Fprintf(a.err, "Compaction failed: %v\n", err)
	}
	return 1
}

// wireMeta describes the active model for the omp wire adapter.
func (a *app) wireMeta() ompwire.Meta { return wireMetaOf(a.loop) }

// wireMetaOf is wireMeta for one loop.
func wireMetaOf(l *loop.Loop) ompwire.Meta {
	model := l.Model()
	return ompwire.Meta{
		Key: model.Key, Provider: model.Provider, Model: model.Model, API: model.API, MaxRetries: l.MaxRetries(),
	}
}
