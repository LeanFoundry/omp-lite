package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"omp-lite/internal/tools"
)

const (
	// noResultExitCode is omp's exit status of an --output-schema run that
	// ended without a valid result.
	noResultExitCode = 4
	// maxYieldReminders is how often a model that stops without a result is
	// asked for it.
	maxYieldReminders = 3
)

// schemaFlags are --output-schema and --output-schema-mode.
type schemaFlags struct {
	value, mode *string // nil = not given
}

func (f *schemaFlags) register(fs *flag.FlagSet) {
	fs.Func("output-schema", "with -p or --mode text|json: end the run with a result that matches this JSON `schema`, inline or a file path; exit 4 without one", func(v string) error {
		f.value = &v
		return nil
	})
	fs.Func("output-schema-mode", "with --output-schema: `strict` (default), or permissive to accept a result that still misses the schema after the retries", func(v string) error {
		f.mode = &v
		return nil
	})
}

// tool builds the yield tool the flags ask for, or nil without them. An error
// is a usage error.
func (f *schemaFlags) tool(printMode bool) (*tools.YieldTool, error) {
	if f.mode != nil && *f.mode != "strict" && *f.mode != "permissive" {
		return nil, fmt.Errorf("Invalid --output-schema-mode value: %q. Expected one of: strict, permissive.", *f.mode)
	}
	if f.value == nil {
		if f.mode != nil {
			return nil, errors.New("--output-schema-mode requires --output-schema.")
		}
		return nil, nil
	}
	if !printMode {
		return nil, errors.New("--output-schema requires a headless run (-p or --mode text|json).")
	}
	text := strings.TrimSpace(*f.value)
	if !strings.HasPrefix(text, "{") {
		data, err := os.ReadFile(text)
		if err != nil {
			return nil, fmt.Errorf("--output-schema: cannot read the schema: %w", err)
		}
		text = string(data)
	}
	schema, err := tools.ParseOutputSchema([]byte(text))
	if err != nil {
		return nil, fmt.Errorf("--output-schema: %w", err)
	}
	return tools.NewYieldTool(schema, f.mode != nil && *f.mode == "permissive")
}

// yieldReminder asks a model that stopped without a result for it, the nth time.
func yieldReminder(n int) string {
	next := "If work remains, continue with the next tool call. If it is complete, call `yield` with the whole result in `data`."
	if n == maxYieldReminders {
		next = "This is the last reminder. Call `yield` now with the whole result in `data`; do not call any other tool. If the work is incomplete, yield what you have and say what is missing."
	}
	return fmt.Sprintf("<system-reminder>\nThe last turn ended without a result. Reminder %d of %d.\n%s\n"+
		"Call `yield` with `error` only for a real, concrete blocker, and name it. NEVER end this turn with text only.\n</system-reminder>", n, maxYieldReminders, next)
}

// printYield reports the result of an --output-schema run and returns the exit
// code. In json mode the result is already in the stream, as the yield call.
func printYield(a *app, mode string, stdout *lockedWriter, result *tools.YieldResult) int {
	switch {
	case result == nil:
		fmt.Fprintln(a.err, "Error: the run ended without a yield result.")
		return noResultExitCode
	case result.Error != "":
		fmt.Fprintf(a.err, "Error: %s\n", singleLine(result.Error))
		return noResultExitCode
	case result.Issues != "" && !result.Permissive:
		fmt.Fprintf(a.err, "Error: schema_violation: %s\n", singleLine(result.Issues))
		return noResultExitCode
	case result.Issues != "":
		fmt.Fprintf(a.err, "Warning: the result does not match --output-schema: %s\n", singleLine(result.Issues))
	}
	if mode == "text" {
		fmt.Fprintf(stdout, "%s\n", result.Data)
	}
	return 0
}
