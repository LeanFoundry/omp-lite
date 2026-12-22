package websearch

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestParsePerplexityResults(t *testing.T) {
	body := []byte(`{"results":[
		{"title":"Native core notes","url":"https://example.test/native","snippet":"A native core removes the runtime.","date":"2026-12-01"},
		{"title":"","url":"https://example.test/empty-title","snippet":"Title falls back to the URL."},
		{"title":"no url","snippet":"dropped"},
		{"title":"numeric url","url":42}
	]}`)
	sources, err := ParseSources(ModelPerplexity, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 {
		t.Fatalf("sources = %+v", sources)
	}
	if sources[0].Title != "Native core notes" || sources[0].Date != "2026-12-01" || !strings.Contains(sources[0].Text, "native core") {
		t.Errorf("first = %+v", sources[0])
	}
	if sources[1].Title != "https://example.test/empty-title" {
		t.Errorf("fallback title = %q", sources[1].Title)
	}
}

func TestParseParallelResults(t *testing.T) {
	body := []byte(`{"results":[{"title":"Parallel source","url":"https://example.test/parallel","excerpts":["first excerpt","second excerpt"],"publish_date":"2026-11-20"}]}`)
	sources, err := ParseSources(ModelParallel, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 {
		t.Fatalf("sources = %+v", sources)
	}
	if sources[0].Text != "first excerpt\n…\nsecond excerpt" {
		t.Errorf("text = %q", sources[0].Text)
	}
	if sources[0].Date != "2026-11-20" {
		t.Errorf("date = %q", sources[0].Date)
	}
}

func TestParseResultsErrors(t *testing.T) {
	if _, err := ParseSources(ModelPerplexity, []byte(`{"answer":"no results key"}`)); err == nil || !strings.Contains(err.Error(), "no results array") {
		t.Errorf("missing array err = %v", err)
	}
	if _, err := ParseSources(ModelPerplexity, []byte(`{not json}`)); err == nil || !strings.Contains(err.Error(), "invalid JSON") {
		t.Errorf("malformed err = %v", err)
	}
	if _, err := ParseSources(ModelPerplexity, []byte(`{"results":{}}`)); err == nil || !strings.Contains(err.Error(), "no results array") {
		t.Errorf("object results err = %v", err)
	}
}

func TestParseEmptyResultsFormatsNoResults(t *testing.T) {
	sources, err := ParseSources(ModelPerplexity, []byte(`{"results":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 0 {
		t.Fatalf("sources = %+v", sources)
	}
	if got := FormatSources(sources); got != "No results." {
		t.Errorf("text = %q", got)
	}
}

func TestParseResultsCapsAt20(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"results":[`)
	for i := range 30 {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"title":"t%d","url":"https://example.test/%d"}`, i, i)
	}
	b.WriteString(`]}`)
	sources, err := ParseSources(ModelPerplexity, []byte(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != MaxLimit {
		t.Errorf("len = %d, want %d", len(sources), MaxLimit)
	}
}

func TestFormatSources(t *testing.T) {
	got := FormatSources([]Source{
		{Title: "First", URL: "https://example.test/1", Date: "2026-12-01", Text: "line one\nline two"},
		{Title: "Second", URL: "https://example.test/2"},
	})
	want := "1. First — https://example.test/1\n   Date: 2026-12-01\n   line one\n   line two\n\n2. Second — https://example.test/2"
	if got != want {
		t.Errorf("format =\n%q\nwant\n%q", got, want)
	}
}

func TestParseResultsTolerantOfItemTypes(t *testing.T) {
	body, err := json.Marshal(map[string]any{"results": []any{"not an object", map[string]any{"url": "https://example.test/x", "snippet": 7}}})
	if err != nil {
		t.Fatal(err)
	}
	sources, err := ParseSources(ModelPerplexity, body)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Title != "https://example.test/x" || sources[0].Text != "" {
		t.Errorf("sources = %+v", sources)
	}
}
