package tools

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixturePath(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "..", "oh-my-pi", "crates", "edit", "tests", "fixtures", "hashline", "parity_core_contracts.json")
}

// TestCoreHashlineCases is the edit contract: every core case either applies
// exactly or rejects with the fixture's error, and every example is reported.
func TestCoreHashlineCases(t *testing.T) {
	path := fixturePath(t)
	if _, err := os.Stat(path); err != nil {
		t.Skipf("hashline fixture unavailable: %v", err)
	}
	report, err := EditFixtureReport(path)
	if err != nil {
		t.Fatalf("edit report: %v", err)
	}
	if len(report.Cases) == 0 {
		t.Fatal("no core apply cases ran")
	}
	for _, result := range report.Cases {
		if !result.Pass {
			t.Errorf("case %q (%s) failed: got %+v want %+v", result.Case, result.Kind, result.Got, result.Want)
		}
	}
	if len(report.Unsupported) != 0 {
		t.Errorf("unsupported cases: %+v", report.Unsupported)
	}
	seen := map[string]bool{}
	for _, result := range report.Cases {
		seen[result.Case] = true
	}
	for _, name := range supportedEditCases {
		if !seen[name] {
			t.Errorf("core case %q did not run", name)
		}
	}
}

// TestHashlineFixtureInventory pins the fixture case count so a fixture change
// that adds a case surfaces as an unsupported entry rather than silence.
func TestHashlineFixtureInventory(t *testing.T) {
	path := fixturePath(t)
	if _, err := os.Stat(path); err != nil {
		t.Skipf("hashline fixture unavailable: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture editFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) != 14 {
		t.Fatalf("fixture cases = %d, want 14", len(fixture.Cases))
	}
}

func TestHashlineParsedSectionsAreReusable(t *testing.T) {
	patch, err := ParseHashlinePatch("PUT >2:\n+tail")
	if err != nil {
		t.Fatal(err)
	}
	first, err := ApplyHashlineText("aaa\nbbb", patch)
	if err != nil {
		t.Fatal(err)
	}
	if first.Text != "aaa\nbbb\ntail" {
		t.Fatalf("first apply = %q", first.Text)
	}
	second, err := ApplyHashlineText("aaa\nbbb\nccc", patch)
	if err != nil {
		t.Fatal(err)
	}
	if second.Text != "aaa\nbbb\ntail\nccc" {
		t.Fatalf("second apply = %q", second.Text)
	}
}

func TestHashlineAbortStopsParsing(t *testing.T) {
	patch, err := ParseHashlinePatch("PUT >1:\n+HELLO\n*** Abort\nPUT >99:\n+never")
	if err != nil {
		t.Fatal(err)
	}
	if !patch.Aborted || patch.EditCount() != 1 {
		t.Fatalf("abort patch: %+v count=%d", patch, patch.EditCount())
	}
}

func TestHashlineRejectsUnsupportedSyntax(t *testing.T) {
	cases := map[string]string{
		"block":     "PUT 2*:\n+X",
		"clipboard": "CUT 2 @a",
		"inline":    "2.=2=replacement\n",
	}
	for name, input := range cases {
		if _, err := ParseHashlinePatch(input); err == nil {
			t.Errorf("%s: expected an explicit error", name)
		}
	}
}

// EditCaseResult is one fixture example outcome.
type EditCaseResult struct {
	Case  string      `json:"case"`
	Kind  string      `json:"kind"` // parse | apply
	Input string      `json:"input"`
	Pass  bool        `json:"pass"`
	Got   EditOutcome `json:"got"`
	Want  EditOutcome `json:"want"`
}

// EditOutcome is every field the fixture can assert.
type EditOutcome struct {
	EditCount        int      `json:"editCount,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
	Text             string   `json:"text,omitempty"`
	FirstChangedLine *int     `json:"firstChangedLine,omitempty"`
	Error            string   `json:"error,omitempty"`
}

// UnsupportedCase is a fixture case outside the core contract set.
type UnsupportedCase struct {
	Case   string `json:"case"`
	Reason string `json:"reason"`
}

// EditReport is the result of every fixture case.
type EditReport struct {
	Cases       []EditCaseResult  `json:"cases"`
	Unsupported []UnsupportedCase `json:"unsupported"`
}

// supportedEditCases is the complete core contract set implemented by the
// native hashline engine. Cases not listed are reported as unsupported.
var supportedEditCases = []string{
	"keeps parsed sections reusable across target snapshots",
	"applies canonical PUT/CUT operations against concrete anchors",
	"inserts after the final line without falling off the file",
	"preserves whitespace-bearing and sigil-leading payload exactly",
	"strips copied read-output prefixes only inside pasted bare body rows",
	"rejects overlapping replacement ranges",
	"rejects obsolete line-hash anchors and applies line-number anchors without per-anchor hashes",
	"preflights write policy for every section before committing a batch",
	"returns null when neither patch recovery nor replay can land",
	"recovers from an older in-session snapshot after the current file advanced",
	"terminates parsing without surfacing a warning",
	"applies inline cut operations",
	"treats old inline replacement syntax as orphan body",
	"preserves explicit blank replacement rows",
}

type editFixture struct {
	Cases []struct {
		Name  string `json:"name"`
		Parse []struct {
			Input  string `json:"input"`
			Error  string `json:"error"`
			Expect struct {
				EditCount int      `json:"editCount"`
				Warnings  []string `json:"warnings"`
			} `json:"expect"`
		} `json:"parse"`
		Apply []struct {
			Text   string `json:"text"`
			Input  string `json:"input"`
			Path   string `json:"path"`
			Error  string `json:"error"`
			Expect struct {
				Text             string   `json:"text"`
				FirstChangedLine *int     `json:"firstChangedLine"`
				Warnings         []string `json:"warnings"`
			} `json:"expect"`
		} `json:"apply"`
	} `json:"cases"`
}

// EditFixtureReport runs every core contract example and lists unknown fixture
// cases as unsupported with a reason.
func EditFixtureReport(path string) (*EditReport, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var fixture editFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		return nil, err
	}
	supported := map[string]bool{}
	for _, name := range supportedEditCases {
		supported[name] = true
	}
	report := &EditReport{Cases: []EditCaseResult{}, Unsupported: []UnsupportedCase{}}
	seen := map[string]bool{}
	for _, c := range fixture.Cases {
		if !supported[c.Name] {
			report.Unsupported = append(report.Unsupported, UnsupportedCase{Case: c.Name, Reason: "not in the core hashline contract set"})
			continue
		}
		seen[c.Name] = true
		for _, example := range c.Parse {
			got := EditOutcome{Warnings: []string{}}
			patch, parseErr := ParseHashlinePatch(example.Input)
			if parseErr != nil {
				got.Error = parseErr.Error()
			} else {
				got.EditCount = patch.EditCount()
				got.Warnings = append(got.Warnings, patch.Warnings...)
			}
			want := EditOutcome{EditCount: example.Expect.EditCount, Warnings: nonNil(example.Expect.Warnings), Error: stripErrorPrefix(example.Error)}
			report.Cases = append(report.Cases, EditCaseResult{
				Case: c.Name, Kind: "parse", Input: example.Input,
				Pass: outcomeEqual(got, want), Got: got, Want: want,
			})
		}
		for _, example := range c.Apply {
			got := EditOutcome{Warnings: []string{}}
			patch, parseErr := ParseHashlinePatch(example.Input)
			if parseErr != nil {
				got.Error = parseErr.Error()
			} else if applied, applyErr := ApplyHashlineText(example.Text, patch); applyErr != nil {
				got.Error = applyErr.Error()
			} else {
				got.Text = applied.Text
				got.FirstChangedLine = applied.FirstChangedLine
				got.Warnings = append(got.Warnings, applied.Warnings...)
			}
			want := EditOutcome{
				Text:             example.Expect.Text,
				FirstChangedLine: example.Expect.FirstChangedLine,
				Warnings:         nonNil(example.Expect.Warnings),
				Error:            stripErrorPrefix(example.Error),
			}
			report.Cases = append(report.Cases, EditCaseResult{
				Case: c.Name, Kind: "apply", Input: example.Input,
				Pass: outcomeEqual(got, want), Got: got, Want: want,
			})
		}
	}
	for _, name := range supportedEditCases {
		if !seen[name] {
			return nil, fmt.Errorf("fixture is missing core case %q", name)
		}
	}
	return report, nil
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func stripErrorPrefix(message string) string {
	return strings.TrimPrefix(strings.TrimPrefix(message, "Error: "), "InvalidAbsoluteRangeError: ")
}

func outcomeEqual(a, b EditOutcome) bool {
	if a.Error != b.Error || a.Text != b.Text || a.EditCount != b.EditCount {
		return false
	}
	if strings.Join(a.Warnings, "\x00") != strings.Join(b.Warnings, "\x00") {
		return false
	}
	if (a.FirstChangedLine == nil) != (b.FirstChangedLine == nil) {
		return false
	}
	if a.FirstChangedLine != nil && *a.FirstChangedLine != *b.FirstChangedLine {
		return false
	}
	return true
}

// EditCount is the number of low-level edits, as published by the fixture.
func (p *HLPatch) EditCount() int { return len(p.Edits) }
