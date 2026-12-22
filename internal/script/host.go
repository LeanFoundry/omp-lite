package script

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxBridgeLine = 32 << 20

// runtimeKey identifies a resolution: a changed PATH probes again.
type runtimeKey struct {
	path string
	lang string
}

// resolvedRuntimes caches successful resolutions for the whole process, because
// every tool call builds its own Engine. Failures are not cached, so installing
// node or bun takes effect on the next call. The lock is never held while
// probing, so two concurrent first calls may both probe; the results are equal.
var (
	resolvedMu       sync.Mutex
	resolvedRuntimes = map[runtimeKey]*runtimeInfo{}
)

// runtimeFor resolves bun/node for a host language. It never installs,
// downloads, or invokes a package manager.
func (e *Engine) runtimeFor(lang string) (*runtimeInfo, error) {
	if e.cfg.HostRuntimes == "off" {
		return nil, errors.New("script: host runtimes are disabled by script.hostRuntimes; use language lua")
	}
	if runtime.GOOS == "windows" {
		return nil, errors.New("script: js/ts host runtimes need the Unix file-descriptor bridge; use language lua on this host")
	}
	key := runtimeKey{path: os.Getenv("PATH"), lang: lang}
	resolvedMu.Lock()
	cached := resolvedRuntimes[key]
	resolvedMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	bunPath, _ := exec.LookPath("bun")
	nodePath, _ := exec.LookPath("node")
	var rt *runtimeInfo
	switch lang {
	case "js":
		switch {
		case bunPath != "":
			rt = &runtimeInfo{name: "bun", path: bunPath}
		case nodePath != "":
			rt = &runtimeInfo{name: "node", path: nodePath}
		}
	case "ts":
		switch {
		case bunPath != "":
			rt = &runtimeInfo{name: "bun", path: bunPath}
		case nodePath != "":
			if !nodeStripsTypes(nodePath) {
				return nil, errors.New("script: TypeScript needs Bun, or Node >= 22.6 with native type stripping; omp-lite never installs runtimes")
			}
			rt = &runtimeInfo{name: "node", path: nodePath}
		}
	}
	if rt == nil {
		return nil, fmt.Errorf("script: %s needs bun or node on PATH; omp-lite never installs runtimes", lang)
	}
	rt.version = runtimeVersion(rt.path)
	resolvedMu.Lock()
	resolvedRuntimes[key] = rt
	resolvedMu.Unlock()
	return rt, nil
}

func nodeStripsTypes(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--experimental-strip-types", "--version")
	cmd.Env = scrubbedEnv("")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}

func runtimeVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = scrubbedEnv("")
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// hostShim is prepended to every js/ts entry file. The request/response bridge
// uses dedicated descriptors so console output cannot corrupt the protocol.
const hostShim = `/* omp-lite script shim: host bridge on fd 3 (requests) and fd 4 (responses) */
import { readSync, writeSync } from "node:fs";
import { StringDecoder } from "node:string_decoder";
const __ompReq = 3, __ompRes = 4;
let __ompBuf = "";
const __ompDec = new StringDecoder("utf8");
function __ompReadLine() {
  while (true) {
    const nl = __ompBuf.indexOf("\n");
    if (nl >= 0) { const line = __ompBuf.slice(0, nl); __ompBuf = __ompBuf.slice(nl + 1); return line; }
    const chunk = Buffer.alloc(65536);
    let n;
    try { n = readSync(__ompReq, chunk, 0, chunk.length, null); }
    catch (err) { if (err && (err.code === "EAGAIN" || err.code === "EINTR")) continue; throw err; }
    if (n === 0) throw new Error("omp bridge closed");
    __ompBuf += __ompDec.write(chunk.subarray(0, n));
  }
}
function __ompCall(op, args) {
  writeSync(__ompRes, JSON.stringify({ op, args }) + "\n");
  const line = __ompReadLine();
  const reply = JSON.parse(line);
  if (!reply.ok) throw new Error(reply.error || "omp bridge error");
  return reply.value;
}
const __ompString = (value) => typeof value === "string" ? value : (() => { try { return JSON.stringify(value); } catch { return String(value); } })();
const omp = {
  cwd: __OMP_CWD__, root: __OMP_ROOT__, args: __OMP_ARGS__,
  fs: {
    read: (path) => __ompCall("fs.read", [path]),
    write: (path, body) => __ompCall("fs.write", [path, body]),
    list: (path) => __ompCall("fs.list", [path]),
    glob: (pattern, options) => __ompCall("fs.glob", [pattern, options || null]),
    stat: (path) => __ompCall("fs.stat", [path]),
    replace: (path, old, next, all) => __ompCall("fs.replace", [path, old, next, all === undefined ? true : all]),
  },
  json: {
    decode: (text) => JSON.parse(text),
    encode: (value, pretty) => JSON.stringify(value, null, pretty ? 2 : 0),
  },
  exec: (command, options) => __ompCall("exec", [command, options || null]),
  cdp: (method, params) => __ompCall("cdp", [method, params === undefined ? null : params]),
  log: (...values) => { __ompCall("log", [values.map(__ompString).join("\t")]); },
};
globalThis.omp = omp;
globalThis.args = omp.args;
for (const name of ["log", "info", "warn", "error", "debug"]) {
  console[name] = (...values) => omp.log(...values);
}
`

func (e *Engine) runHost(ctx context.Context, lang, code string, spec Spec, lim limits, hfs *hostFS) (Result, error) {
	res := Result{Language: lang}
	rt, err := e.runtimeFor(lang)
	if err != nil {
		res.Error = err.Error()
		return res, nil
	}
	res.Runtime = rt.name
	if rt.version != "" {
		res.Runtime = rt.name + " " + rt.version
	}
	e.logf("script: %s runs on host %s; host code is shell-equivalent, while omp.fs stays confined to %s", lang, res.Runtime, hfs.root)

	dir, err := os.MkdirTemp("", "omp-script-*")
	if err != nil {
		res.Error = "script: " + err.Error()
		return res, nil
	}
	defer os.RemoveAll(dir)
	ext := ".mjs"
	if lang == "ts" {
		ext = ".mts"
	}
	entry := filepath.Join(dir, "entry"+ext)
	argsJSON, err := json.Marshal(spec.Args)
	if err != nil {
		res.Error = "script: args are not JSON-serializable: " + err.Error()
		return res, nil
	}
	cwdJSON, _ := json.Marshal(hfs.display(hfs.cwd))
	rootJSON, _ := json.Marshal(hfs.root)
	shim := strings.NewReplacer(
		"__OMP_ARGS__", string(argsJSON),
		"__OMP_CWD__", string(cwdJSON),
		"__OMP_ROOT__", string(rootJSON),
	).Replace(hostShim)
	var args []string
	if spec.Path != "" {
		// Run the original file so its relative and package imports resolve
		// from its own directory; the shim loads as a preload module.
		scriptPath, err := hfs.resolve(spec.Path)
		if err != nil {
			res.Error = "script: " + err.Error()
			return res, nil
		}
		preload := filepath.Join(dir, "shim.mjs")
		if err := os.WriteFile(preload, []byte(shim+"\n"), 0o600); err != nil {
			res.Error = "script: " + err.Error()
			return res, nil
		}
		if rt.name == "bun" {
			args = []string{"--preload", preload, scriptPath}
		} else {
			args = []string{"--import", (&url.URL{Scheme: "file", Path: filepath.ToSlash(preload)}).String()}
			if lang == "ts" {
				args = append(args, "--experimental-strip-types")
			}
			args = append(args, scriptPath)
		}
	} else {
		body := shim + "\n" + code + "\n"
		if err := os.WriteFile(entry, []byte(body), 0o600); err != nil {
			res.Error = "script: " + err.Error()
			return res, nil
		}
		args = []string{entry}
		if lang == "ts" && rt.name == "node" {
			args = []string{"--experimental-strip-types", entry}
		}
	}

	reqR, reqW, err := os.Pipe()
	if err != nil {
		res.Error = "script: " + err.Error()
		return res, nil
	}
	resR, resW, err := os.Pipe()
	if err != nil {
		reqR.Close()
		reqW.Close()
		res.Error = "script: " + err.Error()
		return res, nil
	}
	closeAll := func() {
		reqR.Close()
		reqW.Close()
		resR.Close()
		resW.Close()
	}
	collector := &cappedWriter{limit: lim.output}
	cmd := exec.Command(rt.path, args...)
	cmd.Dir = hfs.cwd
	if info, statErr := os.Stat(cmd.Dir); statErr != nil || !info.IsDir() {
		cmd.Dir = hfs.root
	}
	cmd.Env = scrubbedEnv(cmd.Dir)
	cmd.Stdout = collector
	cmd.Stderr = collector
	// A detached grandchild can keep the output pipes open after the runtime
	// exits; WaitDelay makes Wait close them instead of blocking until it dies.
	cmd.WaitDelay = 2 * time.Second
	cmd.ExtraFiles = []*os.File{reqR, resW}
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		closeAll()
		res.Error = fmt.Sprintf("script: %s failed to start: %v", rt.name, err)
		return res, nil
	}
	// The child owns these ends now.
	reqR.Close()
	resW.Close()

	runCtx, cancel := withTimeout(ctx, lim.timeout)
	defer cancel()
	out := newOutputBuffer(lim.output)
	b := &bridge{e: e, hfs: hfs, out: out, ctx: runCtx}
	bridgeDone := make(chan struct{})
	go func() {
		defer close(bridgeDone)
		b.serve(resR, reqW)
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	var waitErr error
	timedOut := false
	canceled := false
	select {
	case waitErr = <-waitCh:
		// What the runtime left in its group ends with the call, as with bash;
		// an empty group gets no signal.
		_ = killProcessGroup(cmd)
	case <-runCtx.Done():
		timedOut = context.Cause(runCtx) == context.DeadlineExceeded && ctx.Err() == nil
		canceled = ctx.Err() != nil
		_ = killProcessGroup(cmd)
		waitErr = <-waitCh
	}
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		waitErr = nil
	}
	// Closing the parent's ends unblocks a bridge stuck on a dead child.
	reqW.Close()
	resR.Close()
	select {
	case <-bridgeDone:
	case <-time.After(time.Second):
	}

	res.Output = combineOutput(out.String(), collector.String(), collector.Truncated(), lim.output)
	switch {
	case timedOut:
		res.Error = fmt.Sprintf("script: timeout after %dms", lim.timeout.Milliseconds())
	case canceled:
		res.Error = "script: canceled"
	case waitErr != nil:
		code := exitCode(waitErr)
		res.Error = fmt.Sprintf("%s exited with code %d", rt.name, code)
	}
	return res, nil
}

func combineOutput(logs, process string, processCut bool, limit int) string {
	body := logs
	if process != "" {
		if body != "" {
			body += "\n"
		}
		body += process
	}
	// Cut first, so the notices below are never what gets cut off.
	cut := limit > 0 && len(body) > limit
	if cut {
		body = cutUTF8(body, limit)
	}
	if processCut {
		body += fmt.Sprintf("\n… process output truncated at %d bytes", limit)
	}
	if cut {
		body += fmt.Sprintf("\n… output truncated at %d bytes", limit)
	}
	return body
}

// cutUTF8 keeps at most limit bytes of text without splitting a rune.
func cutUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return trimPartialRune(text[:limit])
}

// trimPartialRune drops an incomplete rune from the end of text.
func trimPartialRune(text string) string {
	for i := len(text) - 1; i >= 0 && i > len(text)-utf8.UTFMax; i-- {
		if utf8.RuneStart(text[i]) {
			if !utf8.FullRuneInString(text[i:]) {
				return text[:i]
			}
			break
		}
	}
	return text
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func scrubbedEnv(cwd string) []string {
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"TERM": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true,
		"TMPDIR": true, "TMP": true, "TEMP": true, "PWD": true,
		"SYSTEMROOT": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true,
		"USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true,
	}
	var env []string
	havePWD := false
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if !allowed[upper] {
			continue
		}
		if upper == "PWD" {
			havePWD = true
		}
		env = append(env, entry)
	}
	if !havePWD && cwd != "" {
		env = append(env, "PWD="+cwd)
	}
	env = append(env, "NODE_NO_WARNINGS=1")
	sort.Strings(env)
	return env
}

type cappedWriter struct {
	mu        sync.Mutex
	buf       []byte
	limit     int
	total     int64
	truncated bool
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total += int64(len(p))
	room := w.limit - len(w.buf)
	if room > 0 {
		if len(p) > room {
			w.buf = append(w.buf, p[:room]...)
			w.truncated = true
		} else {
			w.buf = append(w.buf, p...)
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	return len(p), nil
}

func (w *cappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.truncated {
		return trimPartialRune(string(w.buf))
	}
	return string(w.buf)
}

func (w *cappedWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated || w.total > int64(len(w.buf))
}

// execOutcome is the normalized omp.exec result shared by Lua and the bridge.
type execOutcome struct {
	Code      int
	Stdout    string
	Stderr    string
	Err       string
	Truncated bool
}

func (e *Engine) callExec(ctx context.Context, dir, command string, timeoutMS, maxOut int) execOutcome {
	out := execOutcome{Code: -1}
	if e.deps.Exec == nil {
		out.Err = "no shell bridge configured"
		return out
	}
	if timeoutMS <= 0 {
		timeoutMS = int(e.limits(Spec{}).timeout / time.Millisecond)
	}
	if maxOut <= 0 {
		maxOut = e.limits(Spec{}).output
	}
	result, err := e.deps.Exec(ctx, ExecRequest{
		Command:        command,
		Dir:            dir,
		TimeoutMS:      timeoutMS,
		MaxOutputBytes: maxOut,
	})
	stdout, stdoutCut := capText(result.Stdout, maxOut)
	stderr, stderrCut := capText(result.Stderr, maxOut)
	out.Code = result.ExitCode
	out.Stdout = stdout
	out.Stderr = stderr
	out.Truncated = result.Truncated || stdoutCut || stderrCut
	if err != nil {
		out.Err = err.Error()
	}
	return out
}

func (e *Engine) callCDP(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if e.deps.CDP == nil {
		return nil, errors.New("no browser bridge configured")
	}
	return e.deps.CDP(ctx, method, params)
}

// bridge serves the line-delimited JSON protocol a host runtime uses for
// omp.fs/exec/cdp/log. One request is outstanding at a time.
type bridge struct {
	e   *Engine
	hfs *hostFS
	out *outputBuffer
	ctx context.Context
}

type bridgeRequest struct {
	Op   string            `json:"op"`
	Args []json.RawMessage `json:"args"`
}

type bridgeResponse struct {
	OK    bool   `json:"ok"`
	Value any    `json:"value"`
	Error string `json:"error,omitempty"`
}

func (b *bridge) serve(reader io.Reader, writer io.Writer) {
	buf := bufio.NewReaderSize(reader, 64*1024)
	for {
		line, err := readBridgeLine(buf, maxBridgeLine)
		if err != nil && !errors.Is(err, errBridgeLineTooLong) {
			return
		}
		if err == nil && len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var req bridgeRequest
		var resp bridgeResponse
		if err != nil {
			// Reply, or the child waits for an answer until the script times out.
			resp = bridgeResponse{Error: "bridge request too large: over " + strconv.Itoa(maxBridgeLine) + " bytes"}
		} else if err := json.Unmarshal(line, &req); err != nil {
			resp = bridgeResponse{Error: "invalid bridge request: " + err.Error()}
		} else {
			resp = b.handle(req)
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			raw, _ = json.Marshal(bridgeResponse{Error: "bridge response: " + err.Error()})
		}
		raw = append(raw, '\n')
		if _, err := writer.Write(raw); err != nil {
			return
		}
	}
}

var errBridgeLineTooLong = errors.New("bridge request exceeds the line limit")

// readBridgeLine reads one request line. A line over limit is read to its end
// and dropped, so the stream stays in step, and errBridgeLineTooLong is
// returned.
func readBridgeLine(reader *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	tooLong := false
	for {
		fragment, err := reader.ReadSlice('\n')
		if !tooLong && len(line)+len(fragment) > limit {
			tooLong, line = true, nil
		}
		if !tooLong {
			line = append(line, fragment...)
		}
		switch err {
		case nil:
			if tooLong {
				return nil, errBridgeLineTooLong
			}
			return line, nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if tooLong {
				return nil, errBridgeLineTooLong
			}
			if len(line) == 0 {
				return nil, io.EOF
			}
			return line, nil
		default:
			return nil, err
		}
	}
}

func (b *bridge) handle(req bridgeRequest) (resp bridgeResponse) {
	defer func() {
		if r := recover(); r != nil {
			resp = bridgeResponse{Error: fmt.Sprintf("bridge panic: %v", r)}
		}
	}()
	switch req.Op {
	case "fs.read":
		path, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		body, err := b.hfs.read(path)
		if err != nil {
			return bridgeResponse{Error: "omp.fs.read: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: body}
	case "fs.write":
		path, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		body, err := bridgeArg(req.Args, 1)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		written, err := b.hfs.write(path, body)
		if err != nil {
			return bridgeResponse{Error: "omp.fs.write: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: written}
	case "fs.list":
		path := "."
		if len(req.Args) > 0 {
			path, _ = bridgeArg(req.Args, 0)
		}
		entries, err := b.hfs.list(path)
		if err != nil {
			return bridgeResponse{Error: "omp.fs.list: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: entries}
	case "fs.stat":
		path, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		entry, err := b.hfs.stat(path)
		if err != nil {
			return bridgeResponse{Error: "omp.fs.stat: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: entry}
	case "fs.glob":
		pattern, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		base := "."
		limit := 0
		if len(req.Args) > 1 && len(req.Args[1]) > 0 && string(req.Args[1]) != "null" {
			var opts struct {
				Path  string `json:"path"`
				Limit int    `json:"limit"`
			}
			if err := json.Unmarshal(req.Args[1], &opts); err != nil {
				return bridgeResponse{Error: "fs.glob options: " + err.Error()}
			}
			if opts.Path != "" {
				base = opts.Path
			}
			if opts.Limit > 0 {
				limit = opts.Limit
			}
		}
		if limit > maxGlobLimit {
			limit = maxGlobLimit
		}
		matches, err := b.hfs.glob(b.ctx, pattern, base, limit)
		if err != nil {
			return bridgeResponse{Error: "omp.fs.glob: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: matches}
	case "fs.replace":
		path, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		old, err := bridgeArg(req.Args, 1)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		next, err := bridgeArg(req.Args, 2)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		all := true
		if len(req.Args) > 3 {
			var value bool
			if err := json.Unmarshal(req.Args[3], &value); err != nil {
				return bridgeResponse{Error: "omp.fs.replace: all must be a boolean"}
			}
			all = value
		}
		count, err := b.hfs.replace(path, old, next, all)
		if err != nil {
			return bridgeResponse{Error: "omp.fs.replace: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: count}
	case "exec":
		command, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		timeoutMS := 0
		maxOut := b.out.limit
		if len(req.Args) > 1 && len(req.Args[1]) > 0 && string(req.Args[1]) != "null" {
			var opts struct {
				TimeoutMS      int `json:"timeoutMs"`
				MaxOutputBytes int `json:"maxOutputBytes"`
			}
			if err := json.Unmarshal(req.Args[1], &opts); err != nil {
				return bridgeResponse{Error: "exec options: " + err.Error()}
			}
			timeoutMS = opts.TimeoutMS
			if opts.MaxOutputBytes > 0 && opts.MaxOutputBytes < maxOut {
				maxOut = opts.MaxOutputBytes
			}
		}
		if timeoutMS <= 0 {
			if left, ok := timeLeft(b.ctx); ok {
				timeoutMS = int(left.Milliseconds())
				if timeoutMS < 1 {
					timeoutMS = 1
				}
			}
		}
		outcome := b.e.callExec(b.ctx, b.hfs.cwd, command, timeoutMS, maxOut)
		return bridgeResponse{OK: true, Value: map[string]any{
			"code":      outcome.Code,
			"stdout":    outcome.Stdout,
			"stderr":    outcome.Stderr,
			"error":     nullableString(outcome.Err),
			"truncated": outcome.Truncated,
		}}
	case "cdp":
		method, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		var params json.RawMessage
		if len(req.Args) > 1 && len(req.Args[1]) > 0 && string(req.Args[1]) != "null" {
			params = req.Args[1]
		}
		raw, err := b.e.callCDP(b.ctx, method, params)
		if err != nil {
			return bridgeResponse{Error: "omp.cdp: " + err.Error()}
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return bridgeResponse{OK: true, Value: nil}
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return bridgeResponse{Error: "omp.cdp: invalid result: " + err.Error()}
		}
		return bridgeResponse{OK: true, Value: value}
	case "log":
		message, err := bridgeArg(req.Args, 0)
		if err != nil {
			return bridgeResponse{Error: err.Error()}
		}
		b.out.add(message)
		return bridgeResponse{OK: true, Value: nil}
	default:
		return bridgeResponse{Error: fmt.Sprintf("unknown bridge operation %q", req.Op)}
	}
}

func bridgeArg(args []json.RawMessage, index int) (string, error) {
	if index >= len(args) {
		return "", fmt.Errorf("bridge: missing argument %d", index)
	}
	var value string
	if err := json.Unmarshal(args[index], &value); err != nil {
		return "", fmt.Errorf("bridge: argument %d is not a string", index)
	}
	return value, nil
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
