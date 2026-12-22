//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestServeProcess is the child of TestProtocolModesOutliveTheClientPipe: a
// broken pipe on fd 1 behaves unlike one on any other descriptor.
func TestServeProcess(t *testing.T) {
	if mode := os.Getenv("OMP_TEST_SERVE_MODE"); mode != "" {
		os.Exit(run([]string{"--mode", mode, "-model", "acme/plain", "--no-session"}, os.Stdin, os.Stdout, os.Stderr))
	}
}

// A client that goes away must end the protocol modes through their normal
// shutdown, not kill them with SIGPIPE.
func TestProtocolModesOutliveTheClientPipe(t *testing.T) {
	for mode, line := range map[string]string{
		"rpc": `{"type":"get_state"}`,
		"acp": `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`,
	} {
		t.Run(mode, func(t *testing.T) {
			newFakeModel(t, pong)
			tmp := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServeProcess$")
			cmd.Env = append(os.Environ(), "OMP_TEST_SERVE_MODE="+mode, "TMPDIR="+tmp)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			gone, stdout, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			gone.Close()
			cmd.Stdout = stdout
			err = cmd.Start()
			stdout.Close()
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(stdin, line+"\n")
			err = cmd.Wait()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("ended with %v, want exit status 1; stderr %q", err, stderr.String())
			}
			if left, _ := os.ReadDir(tmp); len(left) != 0 {
				t.Fatalf("the --no-session directory is left behind: %v", left)
			}
		})
	}
}
