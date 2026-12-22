package provider

import (
	"context"
	"os"
	"testing"
)

// TestMain keeps the gateway's log out of the real home and closes the
// gateway, which writes its queued call-log lines.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "omp-lite-provider-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", dir)
	code := m.Run()
	_ = CloseGateway(context.Background())
	os.RemoveAll(dir)
	os.Exit(code)
}
