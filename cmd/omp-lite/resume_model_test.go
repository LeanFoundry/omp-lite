package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"omp-lite/internal/session"
)

// A reopened session keeps the model it last used, however it was chosen,
// unless --model names one; a model that is gone falls back with a notice.
func TestResumeRestoresTheSessionsModel(t *testing.T) {
	f := newFakeModel(t, pong)
	home, _ := os.UserHomeDir()
	agent := filepath.Join(home, ".omp", "agent")
	models := filepath.Join(agent, "models.yml")
	one, err := os.ReadFile(models)
	if err != nil {
		t.Fatal(err)
	}
	two := string(one) + "      - id: other\n"
	write := func(path, doc string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(models, two)
	config := filepath.Join(agent, "config.yml")
	role := func(model string) { write(config, "modelRoles:\n  default: "+model+"\n") }
	role("acme/plain")
	dir := t.TempDir()
	var id string
	ask := func(want string, args ...string) string {
		t.Helper()
		args = append([]string{"-p", "hi", "--session-dir", dir}, args...)
		if id != "" {
			args = append(args, "--resume", id)
		}
		code, _, errOut := runPrintCmd("", args...)
		if code != 0 {
			t.Fatalf("%v: exit %d, stderr %q", args, code, errOut)
		}
		if got := regexp.MustCompile(`"model":"(\w+)"`).FindStringSubmatch(f.lastRequest())[1]; got != want {
			t.Fatalf("%v asked model %q, want %q (stderr %q)", args, got, want, errOut)
		}
		return errOut
	}

	ask("plain")
	listed, err := session.List(dir)
	if err != nil || len(listed) != 1 {
		t.Fatalf("sessions = %v, %v", listed, err)
	}
	id = listed[0]
	role("acme/other")
	ask("plain") // the model it was created with, not the new default
	role("acme/plain")

	code, out, errOut := runPrintCmd(`{"id":"1","type":"set_model","provider":"acme","modelId":"other"}`+"\n",
		"--mode", "rpc", "--session-dir", dir, "--resume", id)
	if code != 0 || !strings.Contains(out, `"success":true`) {
		t.Fatalf("set_model: exit %d, %s %s", code, out, errOut)
	}
	ask("other")
	ask("plain", "--model", "acme/plain")
	ask("plain")

	cwd, _ := os.Getwd()
	r := startACP(t, "--session-dir", dir)
	r.call("initialize", map[string]any{"protocolVersion": 1}, nil)
	r.call("session/load", map[string]any{"sessionId": id, "cwd": cwd}, nil)
	r.call("session/set_config_option", map[string]any{"sessionId": id, "configId": "model", "value": "acme/other"}, nil)
	if code := r.finish(); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, r.stderr.String())
	}
	ask("other")

	write(models, string(one))
	notice := fmt.Sprintf("omp-lite: could not restore model %s, using %s\n", "acme/other", "acme/plain")
	if errOut := ask("plain"); !strings.Contains(errOut, notice) {
		t.Fatalf("stderr = %q, want %q", errOut, notice)
	}
}
