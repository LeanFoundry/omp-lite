package rpc

import (
	"strings"
	"testing"
)

func readAll(t *testing.T, input string, max int) (frames, errs []string) {
	t.Helper()
	err := readCommands(strings.NewReader(input), max,
		func(raw []byte) { frames = append(frames, string(raw)) },
		func(message string) { errs = append(errs, message) })
	if err != nil {
		t.Fatal(err)
	}
	return frames, errs
}

func TestReadCommandsSkipsBlankLinesAndTrims(t *testing.T) {
	frames, errs := readAll(t, "\n  {\"type\":\"a\"}  \r\n\n\t\n{\"type\":\"b\"}", MaxReassembledBytes)
	if len(errs) != 0 || len(frames) != 2 || frames[0] != `{"type":"a"}` || frames[1] != `{"type":"b"}` {
		t.Fatalf("frames %q, errors %q", frames, errs)
	}
}

func TestReadCommandsReportsInvalidUTF8AndKeepsReading(t *testing.T) {
	frames, errs := readAll(t, "{\"type\":\"\xff\"}\n{\"type\":\"ok\"}\n", MaxReassembledBytes)
	if len(errs) != 1 || errs[0] != "Failed to parse command: line is not valid UTF-8" || len(frames) != 1 {
		t.Fatalf("frames %q, errors %q (rpc-input.ts:70)", frames, errs)
	}
}

func TestReadCommandsReportsInvalidJSONAndKeepsReading(t *testing.T) {
	frames, errs := readAll(t, "{nope\n{\"type\":\"ok\"}\n", MaxReassembledBytes)
	if len(errs) != 1 || !strings.HasPrefix(errs[0], "Failed to parse command: ") || len(frames) != 1 {
		t.Fatalf("frames %q, errors %q (rpc-input.ts:78)", frames, errs)
	}
}

func TestReadCommandsReportsAnOversizeLineOnceAndSkipsIt(t *testing.T) {
	frames, errs := readAll(t, strings.Repeat("a", 50)+"\n{\"type\":\"ok\"}\n"+strings.Repeat("b", 41), 40)
	want := "Failed to parse command: line is over the 40-byte cap"
	if len(errs) != 2 || errs[0] != want || errs[1] != want || len(frames) != 1 || frames[0] != `{"type":"ok"}` {
		t.Fatalf("frames %q, errors %q (rpc-input.ts:93)", frames, errs)
	}
}
