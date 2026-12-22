package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestHelpFlagExitsZero(t *testing.T) {
	for _, flagName := range []string{"-h", "--help"} {
		var stderr bytes.Buffer
		if code := run([]string{flagName}, strings.NewReader(""), &bytes.Buffer{}, &stderr); code != 0 {
			t.Errorf("%s: exit %d, want 0", flagName, code)
		}
		if !strings.Contains(stderr.String(), "usage: omp-lite") {
			t.Errorf("%s: usage not printed: %q", flagName, stderr.String())
		}
	}
	if code := run([]string{"--no-such-flag"}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
		t.Errorf("bad flag: exit %d, want 2", code)
	}
}
