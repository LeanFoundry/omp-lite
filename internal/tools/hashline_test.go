package tools

import (
	"fmt"
	"strings"
	"testing"
)

func TestHashlineTwoDisjointCutsParse(t *testing.T) {
	patch, err := ParseHashlinePatch("CUT 1-2\nCUT 5-6\n")
	if err != nil {
		t.Fatalf("disjoint CUT hunks rejected: %v", err)
	}
	result, err := ApplyHashlineText("1\n2\n3\n4\n5\n6\n7\n", patch)
	if err != nil {
		t.Fatal(err)
	}
	if result.Text != "3\n4\n7\n" {
		t.Fatalf("text = %q", result.Text)
	}
}

func TestHashlineOverlappingCutsStillRejected(t *testing.T) {
	if _, err := ParseHashlinePatch("CUT 1-3\nCUT 3-4\n"); err == nil {
		t.Fatal("overlapping CUT hunks accepted")
	}
}

func TestHashlineRejectsHugeRange(t *testing.T) {
	for _, input := range []string{"CUT 1-100000000\n", "PUT 1-9223372036854775807:\n+x\n"} {
		if _, err := ParseHashlinePatch(input); err == nil || !strings.Contains(err.Error(), "spans more than") {
			t.Errorf("%q: err = %v", input, err)
		}
	}
}

func TestHashlineRejectsManyLargeRangesInOneCall(t *testing.T) {
	var input strings.Builder
	for i := 0; i < 5; i++ {
		fmt.Fprintf(&input, "CUT %d-%d\n", i*99999+1, (i+1)*99999)
	}
	if _, err := ParseHashlinePatch(input.String()); err == nil || !strings.Contains(err.Error(), "in total") {
		t.Fatalf("err = %v", err)
	}
}

func TestHashlineCutRejectsBody(t *testing.T) {
	_, err := ParseHashlinePatch("CUT 3-4\n+new line\n")
	if err == nil || !strings.Contains(err.Error(), "CUT takes no body") {
		t.Fatalf("CUT with a payload row: err = %v", err)
	}
}

func TestHashlineBareRowsStartingWithTwoAreBodyRows(t *testing.T) {
	for input, want := range map[string]string{
		"PUT 1:\n21:foo":             "foo\n",
		"PUT 1:\n2:foo":              "foo\n",
		"PUT 1:\n2024-01-01 release": "2024-01-01 release\n",
	} {
		patch, err := ParseHashlinePatch(input)
		if err != nil {
			t.Errorf("%q: %v", input, err)
			continue
		}
		applied, err := ApplyHashlineText("old\n", patch)
		if err != nil || applied.Text != want {
			t.Errorf("%q applied = %q, %v; want %q", input, applied.Text, err, want)
		}
	}
}

// Inserted and replaced lines take the file's dominant ending; other lines
// keep their own bytes.
func TestHashlineKeepsLineEndings(t *testing.T) {
	for _, tt := range []struct {
		text, patch, want string
	}{
		{"a\r\nb\r\nc\r\n", "PUT 2:\n+x\n+y", "a\r\nx\r\ny\r\nc\r\n"},
		{"a\r\nb", "PUT >$:\n+x", "a\r\nb\r\nx"},
		{"a\r\nb\r\nc", "CUT 3", "a\r\nb"},
		{"a\r\nb\nc\r\n", "PUT >1:\n+x", "a\r\nx\r\nb\nc\r\n"},
		{"a\nb\nc\r\n", "PUT >1:\n+x", "a\nx\nb\nc\r\n"},
		{"a\nb", "PUT <1:\n+x", "x\na\nb"},
	} {
		patch, err := ParseHashlinePatch(tt.patch)
		if err != nil {
			t.Fatalf("%q: %v", tt.patch, err)
		}
		got, err := ApplyHashlineText(tt.text, patch)
		if err != nil || got.Text != tt.want {
			t.Errorf("%q on %q = %q, %v; want %q", tt.patch, tt.text, got.Text, err, tt.want)
		}
	}
}

func applyHashline(t *testing.T, text, input string) (string, []string, error) {
	t.Helper()
	patch, err := ParseHashlinePatch(input)
	if err != nil {
		return "", nil, err
	}
	applied, err := ApplyHashlineText(text, patch)
	if err != nil {
		t.Fatalf("%q: %v", input, err)
	}
	return applied.Text, patch.Warnings, nil
}

// A bare `-` row is never written as the old row of a diff: it is dropped
// beside `+` rows, kept when it is a Markdown bullet, and refused otherwise.
func TestHashlineMinusRows(t *testing.T) {
	for _, tt := range []struct{ input, want, warning string }{
		{"PUT 2:\n-b\n+B", "a\nB\nc\n", diffOldRowsWarn},
		{"PUT >1:\n-x\n+y", "a\ny\nb\nc\n", diffOldRowsWarn},
		{"PUT 2:\n- one\n- two", "a\n- one\n- two\nc\n", bulletRowsWarn},
		{"PUT 2:\n+- one\n- two", "a\n- one\n- two\nc\n", bulletRowsWarn},
	} {
		got, warnings, err := applyHashline(t, "a\nb\nc\n", tt.input)
		if err != nil || got != tt.want || strings.Join(warnings, "|") != tt.warning {
			t.Errorf("%q = %q, %q, %v; want %q, %q", tt.input, got, warnings, err, tt.want, tt.warning)
		}
	}
	// The last one is ambiguous: a bullet beside a `+` row that is none.
	for _, input := range []string{"PUT 2:\n-b", "PUT 2:\n-b\nB", "PUT 2:\n- bullet\n+text"} {
		if got, _, err := applyHashline(t, "a\nb\nc\n", input); err == nil || !strings.Contains(err.Error(), "`-` rows are not valid") {
			t.Errorf("%q = %q, %v; want a refusal", input, got, err)
		}
	}
}

// A blank line between body rows is content; around the body it is not.
func TestHashlineBlankBodyRows(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{"PUT 2:\n\nfunc a() {}\n\n\nfunc b() {}\n\n", "a\nfunc a() {}\n\n\nfunc b() {}\nc\n"},
		{"PUT 2:\n+x\n\n+y\n\nCUT 3", "a\nx\n\ny\n"},
		{"PUT 2:\n12:x\n\n14:y", "a\nx\n\ny\nc\n"},
	} {
		if got, _, err := applyHashline(t, "a\nb\nc\n", tt.input); err != nil || got != tt.want {
			t.Errorf("%q = %q, %v; want %q", tt.input, got, err, tt.want)
		}
	}
}
