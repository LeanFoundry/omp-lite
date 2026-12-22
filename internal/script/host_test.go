package script

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"omp-lite/internal/config"
)

func writeFakeRuntime(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

const fakeBun = `#!/bin/sh
entry="$1"
found_omp=0
found_args=0
while IFS= read -r line; do
  case "$line" in
    *"globalThis.omp"*) found_omp=1 ;;
    *"globalThis.args"*) found_args=1 ;;
  esac
done < "$entry"
[ "$found_omp" = 1 ] && echo SHIM_OK
[ "$found_args" = 1 ] && echo ARGS_OK
printf '%s\n' '{"op":"fs.read","args":["note.txt"]}' >&4
IFS= read -r reply <&3
echo "BRIDGE=$reply"
echo "EXT=${entry##*.}"
`

func hostConfig() config.ScriptConfig {
	return config.ScriptConfig{Lua: true, HostRuntimes: "auto", TimeoutMS: 3000, MaxOutputBytes: 64 << 10}
}

func TestHostRuntimeMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	engine := New(hostConfig(), Deps{Cwd: t.TempDir()})
	res, err := engine.Run(context.Background(), Spec{Language: "js", Code: `console.log("hi")`})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Error, "bun or node") || !strings.Contains(res.Error, "never installs") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestHostRuntimesOff(t *testing.T) {
	cfg := hostConfig()
	cfg.HostRuntimes = "off"
	engine := New(cfg, Deps{Cwd: t.TempDir()})
	res, _ := engine.Run(context.Background(), Spec{Language: "js", Code: `1`})
	if !strings.Contains(res.Error, "disabled by script.hostRuntimes") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestHostFakeRuntimeBridgeAndNoInstall(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "install-marker")
	for _, name := range []string{"npm", "curl", "wget"} {
		writeFakeRuntime(t, bin, name, "#!/bin/sh\ntouch "+marker+"\nexit 1\n")
	}
	writeFakeRuntime(t, bin, "bun", fakeBun)
	t.Setenv("PATH", bin)

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello bridge"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, err := engine.Run(context.Background(), Spec{Language: "js", Code: `console.log("user code")`})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %s (output %q)", res.Error, res.Output)
	}
	for _, want := range []string{"SHIM_OK", "ARGS_OK", `"ok":true`, "hello bridge", "EXT=mjs"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("output missing %q: %q", want, res.Output)
		}
	}
	if !strings.HasPrefix(res.Runtime, "bun") {
		t.Fatalf("runtime = %q", res.Runtime)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a package manager or network tool was invoked")
	}
}

func TestHostFakeTypeScriptUsesBun(t *testing.T) {
	bin := t.TempDir()
	writeFakeRuntime(t, bin, "bun", fakeBun)
	t.Setenv("PATH", bin)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("ts"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, _ := engine.Run(context.Background(), Spec{Language: "ts", Code: `const n: number = 1;`})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if !strings.Contains(res.Output, "EXT=mts") {
		t.Fatalf("output = %q", res.Output)
	}
}

func TestHostNodeWithoutTypeStripping(t *testing.T) {
	bin := t.TempDir()
	writeFakeRuntime(t, bin, "node", "#!/bin/sh\ncase \"$1\" in\n  --experimental-strip-types) exit 1 ;;\nesac\nexit 0\n")
	t.Setenv("PATH", bin)
	engine := New(hostConfig(), Deps{Cwd: t.TempDir()})
	res, _ := engine.Run(context.Background(), Spec{Language: "ts", Code: `const n: number = 1;`})
	if !strings.Contains(res.Error, "type stripping") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestHostRealNode(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	bin := t.TempDir()
	if err := os.Symlink(nodePath, filepath.Join(bin, "node")); err != nil {
		t.Skipf("cannot isolate node: %v", err)
	}
	t.Setenv("PATH", bin)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("bridge"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, err := engine.Run(context.Background(), Spec{Language: "js", Code: `
const text = await omp.fs.read("note.txt");
console.log("hello " + text);
omp.fs.write("out.txt", "from js");
console.log(JSON.stringify(omp.json.decode('{"a":1}')));
`})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %s (output %q)", res.Error, res.Output)
	}
	for _, want := range []string{"hello bridge", `{"a":1}`} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("output missing %q: %q", want, res.Output)
		}
	}
	body, err := os.ReadFile(filepath.Join(root, "out.txt"))
	if err != nil || string(body) != "from js" {
		t.Fatalf("out.txt = %q, err = %v", body, err)
	}
	if !strings.HasPrefix(res.Runtime, "node") {
		t.Fatalf("runtime = %q", res.Runtime)
	}
}

func TestHostRealNodeKeepsRunesSplitAcrossReads(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	bin := t.TempDir()
	if err := os.Symlink(nodePath, filepath.Join(bin, "node")); err != nil {
		t.Skipf("cannot isolate node: %v", err)
	}
	t.Setenv("PATH", bin)
	root := t.TempDir()
	// 3-byte runes cannot all align with the 65536-byte read size.
	body := strings.Repeat("\u20ac", 200000)
	if err := os.WriteFile(filepath.Join(root, "in.txt"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, err := engine.Run(context.Background(), Spec{Language: "js", Code: `omp.fs.write("out.txt", omp.fs.read("in.txt"));`})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %s (output %q)", res.Error, res.Output)
	}
	got, err := os.ReadFile(filepath.Join(root, "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("out.txt differs: %d bytes, want %d; has U+FFFD: %v", len(got), len(body), strings.Contains(string(got), "\ufffd"))
	}
}

func TestHostRealBunTypeScript(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	root := t.TempDir()
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, err := engine.Run(context.Background(), Spec{Language: "ts", Code: `const n: number = 40; console.log(n + 2);`})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %s (output %q)", res.Error, res.Output)
	}
	if !strings.Contains(res.Output, "42") {
		t.Fatalf("output = %q", res.Output)
	}
}

func TestHostRealNodePathScriptImportsSiblings(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	bin := t.TempDir()
	if err := os.Symlink(nodePath, filepath.Join(bin, "node")); err != nil {
		t.Skipf("cannot isolate node: %v", err)
	}
	t.Setenv("PATH", bin)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "util.mjs"), []byte(`export const answer = 42;`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `import { answer } from "./util.mjs"; console.log("answer=" + answer + " cwd=" + omp.cwd);`
	if err := os.WriteFile(filepath.Join(root, "main.mjs"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, err := engine.Run(context.Background(), Spec{Path: "main.mjs"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || !strings.Contains(res.Output, "answer=42") {
		t.Fatalf("error = %q, output = %q", res.Error, res.Output)
	}
}

func TestHostRealBunPathScriptImportsSiblings(t *testing.T) {
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "util.ts"), []byte(`export const answer: number = 42;`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `import { answer } from "./util"; console.log("answer=" + answer);`
	if err := os.WriteFile(filepath.Join(root, "main.ts"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := New(hostConfig(), Deps{Cwd: root, Root: root})
	res, err := engine.Run(context.Background(), Spec{Path: "main.ts"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || !strings.Contains(res.Output, "answer=42") {
		t.Fatalf("error = %q, output = %q", res.Error, res.Output)
	}
}
