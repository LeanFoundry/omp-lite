// Package testutil provides mock HTTP and file helpers for native tests.
package testutil

import (
	"os"
	"testing"
)

// ReadFile reads a file and fails the test on error.
func ReadFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
