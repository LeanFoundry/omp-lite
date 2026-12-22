package tools

import (
	"strings"
	"testing"

	"omp-lite/internal/config"
)

func TestBashInterceptorRefusesReadsAndAllowsPrograms(t *testing.T) {
	r := newRegistry(t)
	tc := bashContext(t)
	ConfigureBash(r, config.BashConfig{Enabled: true, Interceptor: config.BashInterceptorConfig{Enabled: true}})
	blocked := map[string]string{
		"cat go.mod":                              "`read`",
		"pwd && ls -la":                           "ls",
		"ls local/; cat go.mod; ls docs/":         "ls",
		"head -c 3000 local/review.html":          "`read`",
		"cat SKILL.md | head -80":                 "`read`",
		"sed -n '1,120p' internal/agent/x.go":     "sed -n",
		"cd sub && FOO=1 tail -n 5 log":           "`read`",
		"find . -name '*.go' | xargs wc -l":       "`glob`",
		"sed -i 's/a/b/' file":                    "`edit`",
		"echo start\ncat notes.txt":               "`read`",
		"cat > f <<EOF\nbody\nEOF\ncat notes.txt": "`read`",
		"cat <<< hi; cat notes.txt":               "`read`",
		"cat > f <<EOF && cat notes.txt\nls\nEOF": "`read`",
	}
	for command, want := range blocked {
		result := callTool(t, r, "bash", map[string]any{"command": command}, tc)
		if !result.IsError || !strings.HasPrefix(result.Content, "Blocked: ") || !strings.Contains(result.Content, want) {
			t.Errorf("%q = %q, want a block naming %s", command, result.Content, want)
		}
	}
	allowed := []string{
		"grep -rn foo . || true",
		"rg -n foo || true",
		"git log --oneline -1 | head -1 || true",
		"echo a | cat",
		"echo 'cat x; ls' > /dev/null",
		"cat > out.txt <<'X'\nls\nX",
		"cat 2>/dev/null missing || true",
		"wc -l $(ls)",
		"echo a 2>&1 && true",
	}
	for _, command := range allowed {
		result := callTool(t, r, "bash", map[string]any{"command": command}, tc)
		if strings.HasPrefix(result.Content, "Blocked: ") {
			t.Errorf("%q was blocked: %q", command, result.Content)
		}
	}
}

func TestBashInterceptorConfig(t *testing.T) {
	tc := bashContext(t)
	off := newRegistry(t)
	ConfigureBash(off, config.BashConfig{Enabled: true})
	if result := callTool(t, off, "bash", map[string]any{"command": "cat /dev/null"}, tc); result.IsError {
		t.Fatalf("disabled interceptor blocked: %q", result.Content)
	}

	custom := newRegistry(t)
	ConfigureBash(custom, config.BashConfig{Enabled: true, Interceptor: config.BashInterceptorConfig{
		Enabled:  true,
		Patterns: []config.BashInterceptRule{{Pattern: `^ECHO\s`, Flags: "ig", Tool: "write", Message: "custom rule"}},
	}})
	if result := callTool(t, custom, "bash", map[string]any{"command": "echo hi"}, tc); !strings.Contains(result.Content, "custom rule") {
		t.Fatalf("custom pattern not applied: %q", result.Content)
	}

	noRead := newRegistry(t)
	noRead.SetDeniedTools("read")
	ConfigureBash(noRead, config.BashConfig{Enabled: true, Interceptor: config.BashInterceptorConfig{Enabled: true}})
	if result := callTool(t, noRead, "bash", map[string]any{"command": "cat /dev/null"}, tc); result.IsError {
		t.Fatalf("rule for a denied tool applied: %q", result.Content)
	}
}

func TestShellSegmentsSkipHeredocBodyOnly(t *testing.T) {
	cases := map[string][]string{
		"cat > f <<EOF\nls\nEOF\necho done": {"cat > f <<EOF", "echo done"},
		"cat <<-'X' > f\n\tls\n\tX\npwd":    {"cat <<-'X' > f", "pwd"},
		"cat <<A <<B\none\nA\ntwo\nB\npwd":  {"cat <<A <<B", "pwd"},
		"cat <<EOF && echo hi\nls\nEOF":     {"cat <<EOF", "echo hi"},
		"cat <<EOF\nls without terminator":  {"cat <<EOF"},
		"cat <<< 'a;b'; pwd":                {"cat <<< 'a;b'", "pwd"},
	}
	for command, want := range cases {
		if got := shellSegments(command); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("shellSegments(%q) = %q, want %q", command, got, want)
		}
	}
}
