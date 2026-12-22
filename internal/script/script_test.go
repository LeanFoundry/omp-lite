package script

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"omp-lite/internal/config"
)

func testEngine(t *testing.T, deps Deps) (*Engine, string) {
	t.Helper()
	root := t.TempDir()
	if deps.Root == "" {
		deps.Root = root
	}
	if deps.Cwd == "" {
		deps.Cwd = deps.Root
	}
	cfg := config.ScriptConfig{Lua: true, HostRuntimes: "auto", TimeoutMS: 5000, MaxOutputBytes: 1 << 20}
	return New(cfg, deps), root
}

func runLua(t *testing.T, engine *Engine, code string, spec Spec) Result {
	t.Helper()
	spec.Language = "lua"
	spec.Code = code
	res, err := engine.Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Run returned an internal error: %v", err)
	}
	return res
}

func TestLuaSandboxLibraries(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `return table.concat({
		type(os), type(io), type(package), type(debug),
		type(dofile), type(loadfile), type(load), type(loadstring),
		type(require), type(module), type(collectgarbage),
		type(string.format), type(table.concat), type(math.floor), type(coroutine.create)
	}, ",")`, Spec{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	want := strings.TrimSuffix(strings.Repeat("nil,", 11), ",") + ",function,function,function,function"
	if res.Value != want {
		t.Fatalf("sandbox types = %v, want %s", res.Value, want)
	}
}

func TestLuaDeadline(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	started := time.Now()
	res := runLua(t, engine, `while true do end`, Spec{TimeoutMS: 150})
	elapsed := time.Since(started)
	if !strings.Contains(res.Error, "timeout") {
		t.Fatalf("error = %q, want timeout", res.Error)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("deadline took %s", elapsed)
	}
}

func TestLuaDeadlineInsidePatternMatch(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	started := time.Now()
	res := runLua(t, engine, `return string.rep("a", 30):find("a*a*a*a*a*a*a*a*b")`, Spec{TimeoutMS: 150})
	elapsed := time.Since(started)
	if !strings.Contains(res.Error, "timeout") {
		t.Fatalf("error = %q, want timeout", res.Error)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("deadline took %s", elapsed)
	}
}

func TestLuaOneStatePerCall(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	first := runLua(t, engine, `leaked = (leaked or 0) + 1; return leaked`, Spec{})
	if first.Value != float64(1) {
		t.Fatalf("first value = %v, want 1", first.Value)
	}
	second := runLua(t, engine, `return type(leaked)`, Spec{})
	if second.Value != "nil" {
		t.Fatalf("second call saw a persisted global: %v", second.Value)
	}
}

func TestLuaMemoryCap(t *testing.T) {
	engine, _ := testEngine(t, Deps{MemoryLimitBytes: 8 << 20})
	res := runLua(t, engine, `local t = {} for i = 1, 1000000000 do t[i] = string.rep("x", 4096) end`, Spec{TimeoutMS: 5000})
	if !strings.Contains(res.Error, "memory limit exceeded") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestLuaStringRepGuard(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `return string.rep("x", 100000000)`, Spec{})
	if !strings.Contains(res.Error, "memory budget") {
		t.Fatalf("error = %q", res.Error)
	}
	ok := runLua(t, engine, `return #string.rep("ab", 3)`, Spec{})
	if ok.Error != "" || ok.Value != float64(6) {
		t.Fatalf("normal rep = %#v, error = %s", ok.Value, ok.Error)
	}
}

func TestLuaStringRepNegativeCountIsEmpty(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `return string.rep("x", -1)`, Spec{})
	if res.Error != "" || res.Value != "" {
		t.Fatalf("string.rep(\"x\", -1) = %#v, error = %q, want an empty string like Lua 5.1", res.Value, res.Error)
	}
}

func TestLuaOutputCap(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	engine.cfg.MaxOutputBytes = 256
	res := runLua(t, engine, `for i = 1, 1000 do print(string.rep("x", 100)) end`, Spec{})
	if !strings.Contains(res.Output, "output truncated") {
		t.Fatalf("output was not marked truncated: %q", res.Output)
	}
	if len(res.Output) > 400 {
		t.Fatalf("output cap exceeded: %d bytes", len(res.Output))
	}
}

func TestLuaPrintAndLog(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `print("a"); omp.log("b", 1)`, Spec{})
	if res.Output != "a\nb\t1" {
		t.Fatalf("output = %q", res.Output)
	}
}

func TestLuaJSONRoundTrip(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `
		local v = omp.json.decode('{"a":[1,2,{"b":true}],"s":"x"}')
		return omp.json.encode(v)`, Spec{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(res.Value.(string)), &decoded); err != nil {
		t.Fatalf("encoded value is invalid JSON: %v", err)
	}
	list, _ := decoded["a"].([]any)
	if len(list) != 3 || decoded["s"] != "x" {
		t.Fatalf("round trip = %#v", decoded)
	}
}

func TestLuaJSONNullRoundTrip(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `
		local v = omp.json.decode('{"list":[1,null,3],"tail":[1,null],"a":null}')
		assert(v.list[2] == omp.json.null and v.a == omp.json.null)
		return omp.json.encode(v)`, Spec{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(res.Value.(string)), &decoded); err != nil {
		t.Fatalf("encoded value is invalid JSON: %v", err)
	}
	list, _ := decoded["list"].([]any)
	tail, _ := decoded["tail"].([]any)
	if len(list) != 3 || list[1] != nil || list[2] != float64(3) || len(tail) != 2 || tail[1] != nil {
		t.Fatalf("arrays = %#v, %#v", list, tail)
	}
	if v, ok := decoded["a"]; !ok || v != nil {
		t.Fatalf("object null lost: %#v", decoded)
	}
}

func TestLuaJSONNullRefusesAMetatable(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `local ok = pcall(setmetatable, omp.json.null, {__index = function() return 1 end}) return ok`, Spec{})
	if res.Error != "" || res.Value != false {
		t.Fatalf("setmetatable on omp.json.null = %v, %q, want a refusal", res.Value, res.Error)
	}
}

func TestLuaJSONRejectsCycleAndFunctions(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	cycle := runLua(t, engine, `local t = {}; t.self = t; return omp.json.encode(t)`, Spec{})
	if !strings.Contains(cycle.Error, "cycle") {
		t.Fatalf("cycle error = %q", cycle.Error)
	}
	fn := runLua(t, engine, `return omp.json.encode(print)`, Spec{})
	if !strings.Contains(fn.Error, "not JSON-serializable") {
		t.Fatalf("function error = %q", fn.Error)
	}
}

func TestLuaArgs(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `return {n = args.n, m = omp.args.n}`, Spec{Args: map[string]any{"n": 7}})
	value, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("value = %#v", res.Value)
	}
	if value["n"] != float64(7) || value["m"] != float64(7) {
		t.Fatalf("args not exposed: %#v", value)
	}
}

func TestLuaFSOperations(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	res := runLua(t, engine, `
		omp.fs.write("sub/a.txt", "hello world")
		local replaced = omp.fs.replace("sub/a.txt", "world", "there")
		local body = omp.fs.read("sub/a.txt")
		local entries = omp.fs.list("sub")
		local matches = omp.fs.glob("**/*.txt")
		local st = omp.fs.stat("sub/a.txt")
		return {replaced = replaced, body = body, entries = #entries, matches = #matches, size = st.size, kind = st.type}`, Spec{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	value := res.Value.(map[string]any)
	if value["replaced"] != float64(1) || value["body"] != "hello there" {
		t.Fatalf("replace/read = %#v", value)
	}
	if value["entries"] != float64(1) || value["matches"] != float64(1) {
		t.Fatalf("list/glob = %#v", value)
	}
	if value["size"] != float64(len("hello there")) || value["kind"] != "file" {
		t.Fatalf("stat = %#v", value)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "sub", "a.txt"))
	if err != nil || string(onDisk) != "hello there" {
		t.Fatalf("disk content = %q, err = %v", onDisk, err)
	}
}

func TestLuaFSListRefusesATruncatedListing(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	for i := range 5001 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res := runLua(t, engine, `return #omp.fs.list(".")`, Spec{})
	if !strings.Contains(res.Error, "more than 5000 entries") {
		t.Fatalf("result = %+v, want an error instead of a cut listing", res)
	}
}

func TestLuaFSTraversalRejected(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	cases := []string{
		`return omp.fs.read("../outside.txt")`,
		`return omp.fs.read("/etc/hostname")`,
		`return omp.fs.write("../evil.txt", "x")`,
		`return omp.fs.list("..")`,
	}
	for _, code := range cases {
		res := runLua(t, engine, code, Spec{})
		if !strings.Contains(res.Error, "escapes the allowed root") {
			t.Fatalf("%s: error = %q", code, res.Error)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "..", "evil.txt")); err == nil {
		t.Fatal("write escaped the root")
	}
}

func TestLuaFSSymlinkEscapeRejected(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	res := runLua(t, engine, `return omp.fs.read("link/secret.txt")`, Spec{})
	if !strings.Contains(res.Error, "resolves outside the allowed root") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestLuaFSAtomicWrite(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	target := filepath.Join(root, "mode.txt")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runLua(t, engine, `return omp.fs.write("mode.txt", "new")`, Spec{})
	if res.Error != "" || res.Value != float64(3) {
		t.Fatalf("write result = %#v, error = %s", res.Value, res.Error)
	}
	body, err := os.ReadFile(target)
	if err != nil || string(body) != "new" {
		t.Fatalf("content = %q, err = %v", body, err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".omp-tmp-") {
			t.Fatalf("temporary file left behind: %s", entry.Name())
		}
	}
}

func TestLuaFSWriteDirectoryRejected(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	if err := os.Mkdir(filepath.Join(root, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := runLua(t, engine, `return omp.fs.write("adir", "x")`, Spec{})
	if !strings.Contains(res.Error, "is a directory") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestLuaScriptPath(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts", "a.lua"), []byte(`return 7`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := engine.Run(context.Background(), Spec{Path: "scripts/a.lua"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || res.Value != float64(7) {
		t.Fatalf("result = %#v, error = %s", res.Value, res.Error)
	}
	bad, err := engine.Run(context.Background(), Spec{Path: "../a.lua"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bad.Error, "escapes the allowed root") {
		t.Fatalf("traversal error = %q", bad.Error)
	}
}

func TestLuaSpecValidation(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	empty, _ := engine.Run(context.Background(), Spec{Language: "lua"})
	if !strings.Contains(empty.Error, "provide code or path") {
		t.Fatalf("empty error = %q", empty.Error)
	}
	both, _ := engine.Run(context.Background(), Spec{Language: "lua", Code: "return 1", Path: "a.lua"})
	if !strings.Contains(both.Error, "mutually exclusive") {
		t.Fatalf("both error = %q", both.Error)
	}
	unknown, _ := engine.Run(context.Background(), Spec{Language: "ruby", Code: "1"})
	if !strings.Contains(unknown.Error, "unsupported language") {
		t.Fatalf("unknown error = %q", unknown.Error)
	}
	engine.cfg.Lua = false
	disabled, _ := engine.Run(context.Background(), Spec{Language: "lua", Code: "return 1"})
	if !strings.Contains(disabled.Error, "disabled") {
		t.Fatalf("disabled error = %q", disabled.Error)
	}
}

func TestLuaExecCallbackContract(t *testing.T) {
	var got ExecRequest
	engine, root := testEngine(t, Deps{Exec: func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		got = req
		return ExecResult{Stdout: "hi", ExitCode: 0}, nil
	}})
	res := runLua(t, engine, `
		local r = omp.exec("echo hi", {timeout_ms = 123, max_output_bytes = 512})
		return {code = r.code, out = r.stdout, err = r.error}`, Spec{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	value := res.Value.(map[string]any)
	if value["code"] != float64(0) || value["out"] != "hi" {
		t.Fatalf("exec result = %#v", value)
	}
	if _, present := value["err"]; present {
		t.Fatalf("unexpected error field: %#v", value)
	}
	if got.Command != "echo hi" || got.Dir != root || got.TimeoutMS != 123 || got.MaxOutputBytes != 512 {
		t.Fatalf("request = %#v", got)
	}
}

func TestLuaExecErrorsAndCaps(t *testing.T) {
	engine, _ := testEngine(t, Deps{Exec: func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		return ExecResult{}, errors.New("approval denied")
	}})
	res := runLua(t, engine, `local r = omp.exec("ls"); return r.error`, Spec{})
	if res.Error != "" || res.Value != "approval denied" {
		t.Fatalf("exec error result = %#v, error = %s", res.Value, res.Error)
	}

	capped, _ := testEngine(t, Deps{Exec: func(ctx context.Context, req ExecRequest) (ExecResult, error) {
		return ExecResult{Stdout: strings.Repeat("x", 1000), ExitCode: 0}, nil
	}})
	res = runLua(t, capped, `
		local r = omp.exec("big", {max_output_bytes = 10})
		return {len = #r.stdout, truncated = r.truncated}`, Spec{})
	value := res.Value.(map[string]any)
	if value["len"] != float64(10) || value["truncated"] != true {
		t.Fatalf("cap result = %#v", value)
	}

	none, _ := testEngine(t, Deps{})
	res = runLua(t, none, `local r = omp.exec("ls"); return r.error`, Spec{})
	if !strings.Contains(res.Value.(string), "no shell bridge configured") {
		t.Fatalf("missing bridge error = %#v", res.Value)
	}
}

func TestLuaCDPCallsPassWithoutApproval(t *testing.T) {
	var calls []string
	var params string
	engine, _ := testEngine(t, Deps{
		CDP: func(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, error) {
			calls = append(calls, method)
			params = string(raw)
			return json.RawMessage(`{"frameId":"f1"}`), nil
		},
	})
	res := runLua(t, engine, `return omp.cdp("Page.getLayoutMetrics").frameId`, Spec{})
	if res.Error != "" || res.Value != "f1" {
		t.Fatalf("read result = %#v, error = %s", res.Value, res.Error)
	}
	for _, method := range []string{"Page.navigate", "Runtime.evaluate"} {
		res = runLua(t, engine, `return omp.cdp("`+method+`", {url = "https://example.com"})`, Spec{})
		if res.Error != "" {
			t.Fatalf("%s error = %s", method, res.Error)
		}
	}
	if !strings.Contains(params, `"url":"https://example.com"`) {
		t.Fatalf("params = %s", params)
	}
	if len(calls) != 3 {
		t.Fatalf("calls = %v", calls)
	}

	none, _ := testEngine(t, Deps{})
	res = runLua(t, none, `return omp.cdp("Page.getLayoutMetrics")`, Spec{})
	if !strings.Contains(res.Error, "no browser bridge") {
		t.Fatalf("error = %q", res.Error)
	}
}

func TestLuaJSONEmptyArrayRoundTrip(t *testing.T) {
	engine, _ := testEngine(t, Deps{})
	res := runLua(t, engine, `return omp.json.encode(omp.json.decode('{"files":[],"o":{}}'))`, Spec{})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if res.Value != `{"files":[],"o":{}}` {
		t.Fatalf("round trip = %v, want the empty array kept", res.Value)
	}
	res = runLua(t, engine, `return omp.json.decode('[]')`, Spec{})
	if got, ok := res.Value.([]any); !ok || len(got) != 0 {
		t.Fatalf("returned value = %#v, want an empty array", res.Value)
	}
}

// A write through a symlink updates its target and keeps the link.
func TestLuaFSWriteFollowsSymlink(t *testing.T) {
	engine, root := testEngine(t, Deps{})
	target := filepath.Join(root, "AGENTS.md")
	link := filepath.Join(root, "CLAUDE.md")
	if err := os.WriteFile(target, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("AGENTS.md", link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	res := runLua(t, engine, `omp.fs.replace("CLAUDE.md", "a", "b"); return omp.fs.read("AGENTS.md")`, Spec{})
	if res.Error != "" || res.Value != "b" {
		t.Fatalf("target = %#v, error = %s", res.Value, res.Error)
	}
	res = runLua(t, engine, `omp.fs.write("CLAUDE.md", "c")`, Spec{})
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	if body, err := os.ReadFile(target); err != nil || string(body) != "c" {
		t.Fatalf("target = %q, err = %v", body, err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v %v", info, err)
	}
}

// Shared tables and strings are written out once per reference, so a small
// value can be huge: its conversion stops at the memory budget.
func TestLuaReturnValueIsBounded(t *testing.T) {
	engine := New(hostConfig(), Deps{Cwd: t.TempDir(), MemoryLimitBytes: 4 << 20})
	for _, code := range []string{
		`local t = {1} for i = 1, 18 do t = {t, t} end return t`,
		`local t = {1} for i = 1, 18 do t = {a = t, b = t} end return t`,
		`local s = string.rep("x", 100000) local t = {} for i = 1, 100 do t[i] = s end return t`,
		`local s = string.rep("x", 100000) local t = {} for i = 1, 100 do t[i] = s end return unpack(t)`,
		`local t = {1} for i = 1, 18 do t = {t, t} end omp.json.encode(t)`,
	} {
		res, err := engine.Run(context.Background(), Spec{Language: "lua", Code: code})
		if err != nil || (!strings.Contains(res.Error, "too large") && !strings.Contains(res.Error, "memory limit")) {
			t.Errorf("%s: error %q, %v", code, res.Error, err)
		}
	}
	// A conversion the timeout ends says so.
	roomy := New(hostConfig(), Deps{Cwd: t.TempDir(), MemoryLimitBytes: 1 << 30})
	res, err := roomy.Run(context.Background(), Spec{Language: "lua", TimeoutMS: 50, Code: `local t = {1} for i = 1, 40 do t = {t, t} end return t`})
	if err != nil || res.Error != "lua: timeout after 50ms" {
		t.Errorf("a slow conversion: %q, %v", res.Error, err)
	}
	res, err = engine.Run(context.Background(), Spec{Language: "lua", Code: `local t = {} for i = 1, 1000 do t[i] = {name = "n" .. i} end return t`})
	if err != nil || res.Error != "" {
		t.Errorf("an ordinary value: %q, %v", res.Error, err)
	}
}

func TestLuaConversionStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	budget := 1 << 20
	if _, err := luaToGo(ctx, lua.LTrue, &budget); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
