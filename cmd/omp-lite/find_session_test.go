package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A session root or id with glob metacharacters is plain text: the sessions
// under such a root are found and listed, and a wildcard id opens nothing.
func TestSessionLookupTreatsGlobCharactersAsText(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sess[1]*?")
	dir := filepath.Join(root, "slug", "20261208-abc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	header := `{"type":"header","header":{"version":1,"id":"20261208-abc","cwd":"/w"},"time":"2026-12-08T00:00:00Z"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(header), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{sessionRoot: root}
	if got, err := a.findSession("20261208-abc"); err != nil || got != dir {
		t.Fatalf("findSession = %q, %v; want %q", got, err, dir)
	}
	if got, err := a.findSession("*"); err == nil {
		t.Fatalf("findSession(\"*\") = %q, want not found", got)
	}
	list, err := (&acpFactory{a: a}).List()
	if err != nil || len(list) != 1 || list[0].ID != "20261208-abc" {
		t.Fatalf("List = %+v, %v; want the one session", list, err)
	}
}

// Only session directories count toward an id prefix: a stray file beside one
// session does not make the prefix ambiguous.
func TestFindSessionIgnoresFilesWhenCountingPrefixMatches(t *testing.T) {
	root := t.TempDir()
	slug := filepath.Join(root, "slug")
	want := filepath.Join(slug, "20261208-abc")
	if err := os.MkdirAll(want, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slug, "20261208-abc.log"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{sessionRoot: root}
	if got, err := a.findSession("20261208"); err != nil || got != want {
		t.Fatalf("findSession = %q, %v; want %q", got, err, want)
	}

	if err := os.MkdirAll(filepath.Join(slug, "20261208-def"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := a.findSession("20261208"); err == nil {
		t.Fatal("two session directories must stay ambiguous")
	}
}
