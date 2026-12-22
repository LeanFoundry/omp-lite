package script

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// testBridge builds a bridge over a temp root, as runHost does.
func testBridge(t *testing.T, deps Deps) (*bridge, string) {
	t.Helper()
	root := t.TempDir()
	deps.Root, deps.Cwd = root, root
	engine := New(hostConfig(), deps)
	return &bridge{e: engine, hfs: newHostFS(root, root, 1<<20), out: newOutputBuffer(1 << 20), ctx: context.Background()}, root
}

func bridgeArgs(t *testing.T, values ...any) []json.RawMessage {
	t.Helper()
	var out []json.RawMessage
	for _, v := range values {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, raw)
	}
	return out
}

func TestBridgeReplaceRejectsNonBoolAll(t *testing.T) {
	b, root := testBridge(t, Deps{})
	file := filepath.Join(root, "f.txt")
	if err := os.WriteFile(file, []byte("a a a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, all := range []any{"false", 0, 1} {
		resp := b.handle(bridgeRequest{Op: "fs.replace", Args: bridgeArgs(t, "f.txt", "a", "b", all)})
		if resp.OK || !strings.Contains(resp.Error, "must be a boolean") {
			t.Fatalf("all=%v: resp = %+v, want a type error", all, resp)
		}
	}
	if body, _ := os.ReadFile(file); string(body) != "a a a" {
		t.Fatalf("file changed to %q", body)
	}
	resp := b.handle(bridgeRequest{Op: "fs.replace", Args: bridgeArgs(t, "f.txt", "a", "b", false)})
	if !resp.OK || resp.Value != 1 {
		t.Fatalf("all=false: resp = %+v", resp)
	}
}

func TestBridgeExecClampsMaxOutputBytes(t *testing.T) {
	var got int
	b, _ := testBridge(t, Deps{Exec: func(_ context.Context, req ExecRequest) (ExecResult, error) {
		got = req.MaxOutputBytes
		return ExecResult{}, nil
	}})
	b.out = newOutputBuffer(4096)
	resp := b.handle(bridgeRequest{Op: "exec", Args: bridgeArgs(t, "true", map[string]any{"maxOutputBytes": 1 << 30})})
	if !resp.OK || got != 4096 {
		t.Fatalf("resp = %+v, maxOutputBytes passed on = %d, want 4096", resp, got)
	}
}

func TestCombineOutputCutsOnARuneBoundaryAndKeepsBothNotices(t *testing.T) {
	got := combineOutput("aaé", "bb", true, 3)
	if !utf8.ValidString(got) {
		t.Fatalf("output %q is not valid UTF-8", got)
	}
	if !strings.HasPrefix(got, "aa\n") || !strings.Contains(got, "process output truncated") || !strings.Contains(got, "\n… output truncated at 3 bytes") {
		t.Fatalf("output = %q, want the cut body then both notices", got)
	}
}

func TestCappedWriterDropsASplitRune(t *testing.T) {
	w := &cappedWriter{limit: 3}
	_, _ = w.Write([]byte("aéé"))
	if got := w.String(); got != "aé" || !w.Truncated() {
		t.Fatalf("String = %q truncated = %v, want %q and truncated", got, w.Truncated(), "aé")
	}
}

func TestBridgeAnswersAnOversizedRequest(t *testing.T) {
	b, _ := testBridge(t, Deps{})
	huge := `{"op":"log","args":["` + strings.Repeat("x", maxBridgeLine) + `"]}` + "\n"
	input := huge + `{"op":"log","args":["after"]}` + "\n"
	var out bytes.Buffer
	b.serve(strings.NewReader(input), &out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "too large") || !strings.Contains(lines[1], `"ok":true`) {
		t.Fatalf("responses = %q, want an error then an ok", lines)
	}
	if b.out.String() != "after" {
		t.Fatalf("log output = %q, want only the request after the oversized one", b.out.String())
	}
}

func TestLuaCapsKeepRunesWhole(t *testing.T) {
	buf := newOutputBuffer(3)
	buf.add("aéé")
	if got := buf.String(); !utf8.ValidString(got) || !strings.HasPrefix(got, "aé") {
		t.Fatalf("outputBuffer = %q, want valid UTF-8", got)
	}
	if got, cut := capText("aéé", 4); !cut || got != "aé" {
		t.Fatalf("capText = %q, %v, want %q", got, cut, "aé")
	}
	if got := trimError("a" + strings.Repeat("é", maxLuaErrorBytes)); !utf8.ValidString(got) {
		t.Fatalf("trimError = %q, want valid UTF-8", got)
	}
}
