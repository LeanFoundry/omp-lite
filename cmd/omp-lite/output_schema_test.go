package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const countSchema = `{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}`

// callTool streams one round with a call per args value.
func callTool(w http.ResponseWriter, name string, args ...string) {
	var frames []string
	for i, a := range args {
		frames = append(frames, fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":%d,"id":"call_%d","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, i, i, name, a))
	}
	sse(w, append(frames, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)...)
}

func TestOutputSchemaRun(t *testing.T) {
	bad := `{"data":{"n":"x"}}`
	text := func(s string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { sse(w, answer(s)...) }
	}
	yield := func(args ...string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { callTool(w, "yield", args...) }
	}
	for name, tc := range map[string]struct {
		args   []string
		rounds []func(http.ResponseWriter) // the last one repeats
		calls  int32
		code   int
		out    string
		stderr string
	}{
		"valid":              {nil, []func(http.ResponseWriter){yield(`{"data":{"n": 12345678901234567890}}`)}, 1, 0, `{"n":12345678901234567890}` + "\n", ""},
		"no tools":           {[]string{"--no-tools"}, []func(http.ResponseWriter){yield(`{"data":{"n":1},"error":null}`)}, 1, 0, `{"n":1}` + "\n", ""},
		"json string":        {nil, []func(http.ResponseWriter){yield(`{"data":"{\"n\":1}"}`)}, 1, 0, `{"n":1}` + "\n", ""},
		"later calls skip":   {nil, []func(http.ResponseWriter){yield(`{"data":{"n":1}}`, `{"data":{"n":2}}`)}, 1, 0, `{"n":1}` + "\n", ""},
		"retry":              {nil, []func(http.ResponseWriter){yield(bad), yield(`{"data":{"n":2}}`)}, 2, 0, `{"n":2}` + "\n", ""},
		"reminded":           {nil, []func(http.ResponseWriter){text("it is 3"), yield(`{"data":{"n":3}}`)}, 2, 0, `{"n":3}` + "\n", ""},
		"never yields":       {nil, []func(http.ResponseWriter){text("it is 3")}, 4, 4, "", "Error: the run ended without a yield result."},
		"model error":        {nil, []func(http.ResponseWriter){yield(`{"error":"no such\nfile"}`)}, 1, 4, "", "Error: no such file"},
		"strict violation":   {nil, []func(http.ResponseWriter){yield(bad)}, 4, 4, "", "Error: schema_violation: data.n: expected integer, got string"},
		"permissive":         {[]string{"--output-schema-mode", "permissive"}, []func(http.ResponseWriter){yield(bad)}, 4, 0, `{"n":"x"}` + "\n", "Warning: the result does not match --output-schema: data.n: expected integer"},
		"rejected six times": {nil, []func(http.ResponseWriter){yield(`{"n":1}`)}, 6, 4, "", "Error: the model submitted invalid yield results 6 times"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeModel(t, func(call int, w http.ResponseWriter) { tc.rounds[min(call, len(tc.rounds))-1](w) })
			args := append([]string{"-p", "count", "-model", "acme/plain", "--output-schema", countSchema}, tc.args...)
			code, out, errOut := runPrintCmd("", args...)
			if code != tc.code || out != tc.out || !strings.Contains(errOut, tc.stderr) {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
			}
			if tc.stderr == "" && errOut != "Working...\n" {
				t.Fatalf("stderr = %q, want only the working indicator", errOut)
			}
			if n := f.calls.Load(); n != tc.calls {
				t.Fatalf("%d model calls, want %d", n, tc.calls)
			}
		})
	}
}

func TestOutputSchemaReminderReachesTheModel(t *testing.T) {
	f := newFakeModel(t, pong)
	if code, _, errOut := runPrintCmd("", "--mode", "json", "-p", "count", "-model", "acme/plain", "--output-schema", countSchema); code != 4 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut)
	}
	if last := f.lastRequest(); !strings.Contains(last, "Reminder 3 of 3") || !strings.Contains(last, "This is the last reminder") {
		t.Fatalf("last request = %s", last)
	}
}

// A provider failure is the run's failure, not a missing result.
func TestOutputSchemaProviderErrorExitsOne(t *testing.T) {
	f := newFakeModel(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) })
	code, out, _ := runPrintCmd("", "-p", "count", "-model", "acme/plain", "--output-schema", countSchema)
	if code != 1 || out != "" || f.calls.Load() != 1 {
		t.Fatalf("exit = %d, stdout = %q, %d calls", code, out, f.calls.Load())
	}
}

// The result keeps the placeholder the model saw, as the text answer does.
func TestOutputSchemaResultKeepsSecretsOut(t *testing.T) {
	const secret = "sk-test-abcdefghijklmnopqrstuvwxyz123456"
	var f *fakeModel
	f = newFakeModel(t, func(_ int, w http.ResponseWriter) {
		body := f.lastRequest()
		start := strings.Index(body, "KEY=") + len("KEY=")
		end := start + strings.IndexAny(body[start:], ` "\`)
		callTool(w, "yield", `{"data":"`+body[start:end]+`"}`)
	})
	t.Setenv("MY_API_KEY", secret)
	home, _ := os.UserHomeDir()
	if err := os.WriteFile(filepath.Join(home, ".omp", "agent", "config.yml"), []byte("secrets:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runPrintCmd("", "-p", "KEY="+secret+" ok", "-model", "acme/plain", "--output-schema", `{"type":"string"}`)
	if code != 0 || strings.Contains(out, secret) || len(out) < 5 || strings.Contains(f.lastRequest(), secret) {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
}

func TestOutputSchemaUsageErrors(t *testing.T) {
	f := newFakeModel(t, pong)
	file := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(file, []byte(`{"type":"nope"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for want, args := range map[string][]string{
		"--output-schema-mode requires --output-schema.":               {"-p", "x", "--output-schema-mode", "strict"},
		`Invalid --output-schema-mode value: "loose"`:                  {"-p", "x", "--output-schema", countSchema, "--output-schema-mode", "loose"},
		"--output-schema requires a headless run":                      {"--mode", "rpc", "--output-schema", countSchema},
		"--output-schema: cannot read the schema":                      {"-p", "x", "--output-schema", file + ".missing"},
		"--output-schema: invalid output schema: schema.type: invalid": {"-p", "x", "--output-schema", file},
		"--output-schema: the schema does not constrain the result":    {"-p", "x", "--output-schema", "{}"},
	} {
		if code, out, errOut := runPrintCmd("", args...); code != 2 || out != "" || !strings.Contains(errOut, "Error: "+want) {
			t.Errorf("%v: exit = %d, stdout = %q, stderr = %q", args, code, out, errOut)
		}
	}
	if n := f.calls.Load(); n != 0 {
		t.Fatalf("%d model calls, want 0", n)
	}
	if code, _, _ := runPrintCmd("", "--mode", "text", "-model", "acme/plain", "--output-schema", countSchema); code != 4 {
		t.Fatalf("no prompt: exit = %d, want 4", code)
	}
}
