package script

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lua "github.com/yuin/gopher-lua"
)

const maxLuaErrorBytes = 16 << 10

// luaAbandonGrace is how long runLua waits, after the deadline, for the VM to
// notice the cancelled context before it abandons the running state.
const luaAbandonGrace = 100 * time.Millisecond

// outputBuffer collects omp.log/print/console lines under a byte cap.
type outputBuffer struct {
	mu        sync.Mutex
	b         strings.Builder
	limit     int
	truncated bool
}

func newOutputBuffer(limit int) *outputBuffer {
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	return &outputBuffer{limit: limit}
}

func (o *outputBuffer) add(line string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.truncated {
		return
	}
	if o.b.Len() > 0 {
		if o.b.Len()+1 >= o.limit {
			o.truncated = true
			return
		}
		o.b.WriteByte('\n')
	}
	room := o.limit - o.b.Len()
	if len(line) > room {
		o.b.WriteString(cutUTF8(line, room))
		o.truncated = true
		return
	}
	o.b.WriteString(line)
}

func (o *outputBuffer) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	body := o.b.String()
	if o.truncated {
		body += fmt.Sprintf("\n… output truncated at %d bytes", o.limit)
	}
	return body
}

func (e *Engine) runLua(ctx context.Context, code string, spec Spec, lim limits, hfs *hostFS) (Result, error) {
	res := Result{Language: "lua"}
	out := newOutputBuffer(lim.output)

	runCtx, cancel := withTimeout(ctx, lim.timeout)
	defer cancel()

	var aborted atomic.Bool
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case <-ticker.C:
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				if stats.HeapAlloc > baseline.HeapAlloc+uint64(lim.memory) {
					aborted.Store(true)
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		close(stopWatch)
		<-watchDone
	}()

	L := lua.NewState(lua.Options{
		SkipOpenLibs:        true,
		RegistrySize:        1024 * 64,
		CallStackSize:       256,
		IncludeGoStackTrace: false,
	})
	// A state whose PCall never returns (a runaway pattern match, which
	// gopher-lua cannot interrupt) is abandoned instead of closed.
	abandoned := false
	defer func() {
		if !abandoned {
			L.Close()
		}
	}()
	L.SetContext(runCtx)

	rt := &luaRuntime{e: e, hfs: hfs, lim: lim, out: out, ctx: runCtx}
	rt.install(L, spec.Args)

	fn, err := L.LoadString(code)
	if err != nil {
		res.Error = "lua: " + trimError(err.Error())
		res.Output = out.String()
		return res, nil
	}
	L.Push(fn)
	called := make(chan error, 1)
	go func() { called <- L.PCall(0, lua.MultRet, nil) }()
	var callErr error
	select {
	case callErr = <-called:
	case <-runCtx.Done():
		// The VM polls the context between instructions, so a script in a
		// plain loop returns within the grace period.
		select {
		case callErr = <-called:
		case <-time.After(luaAbandonGrace):
			abandoned = true
			callErr = runCtx.Err()
		}
	}
	if callErr != nil {
		res.Error = luaFailure(runCtx, ctx, &aborted, lim, callErr)
		res.Output = out.String()
		return res, nil
	}

	// A stop during the conversion names its reason, as one during the run does.
	failure := func(convErr error) string {
		if runCtx.Err() != nil {
			return luaFailure(runCtx, ctx, &aborted, lim, convErr)
		}
		return "lua: return value: " + convErr.Error()
	}
	budget := lim.memory
	switch top := L.GetTop(); {
	case top == 0:
		res.Value = nil
	case top == 1:
		value, convErr := luaToGo(runCtx, L.Get(1), &budget)
		if convErr != nil {
			res.Error = failure(convErr)
		} else {
			res.Value = value
		}
	default:
		values := make([]any, 0, top)
		for i := 1; i <= top; i++ {
			value, convErr := luaToGo(runCtx, L.Get(i), &budget)
			if convErr != nil {
				res.Error = failure(convErr)
				values = nil
				break
			}
			values = append(values, value)
		}
		res.Value = values
	}
	res.Output = out.String()
	return res, nil
}

func luaFailure(runCtx, parent context.Context, aborted *atomic.Bool, lim limits, err error) string {
	switch {
	case aborted.Load():
		return fmt.Sprintf("lua: memory limit exceeded (%d bytes)", lim.memory)
	case parent.Err() != nil:
		return "lua: canceled"
	case context.Cause(runCtx) == context.DeadlineExceeded:
		return fmt.Sprintf("lua: timeout after %dms", lim.timeout.Milliseconds())
	case runCtx.Err() == context.Canceled:
		return "lua: canceled"
	default:
		return "lua: " + trimError(err.Error())
	}
}

func trimError(text string) string {
	if len(text) > maxLuaErrorBytes {
		return cutUTF8(text, maxLuaErrorBytes) + "… (error truncated)"
	}
	return text
}

type luaRuntime struct {
	e   *Engine
	hfs *hostFS
	lim limits
	out *outputBuffer
	ctx context.Context
}

func (r *luaRuntime) install(L *lua.LState, args any) {
	lua.OpenBase(L)
	L.Pop(1)
	lua.OpenTable(L)
	L.Pop(1)
	lua.OpenString(L)
	L.Pop(1)
	lua.OpenMath(L)
	L.Pop(1)
	lua.OpenCoroutine(L)
	L.Pop(1)

	if stringTable, ok := L.GetGlobal("string").(*lua.LTable); ok {
		original := stringTable.RawGetString("rep")
		stringTable.RawSetString("rep", L.NewFunction(func(L *lua.LState) int {
			text := L.CheckString(1)
			count := L.CheckInt(2)
			if count > 0 && len(text) > 0 && count > r.lim.memory/len(text) {
				L.RaiseError("string.rep result exceeds the %d byte memory budget", r.lim.memory)
				return 0
			}
			L.Push(original)
			L.Push(lua.LString(text))
			L.Push(lua.LNumber(count))
			L.Call(2, 1)
			return 1
		}))
	}

	// The base library also installs the loadlib helpers; remove every escape
	// hatch and every process-level library even though io/os/debug were never
	// opened.
	for _, name := range []string{
		"os", "io", "package", "debug",
		"dofile", "loadfile", "load", "loadstring", "require", "module",
		"collectgarbage", "_printregs",
	} {
		L.SetGlobal(name, lua.LNil)
	}

	L.SetGlobal("args", goToLua(L, args))
	L.SetGlobal("print", L.NewFunction(func(L *lua.LState) int {
		r.logValues(L)
		return 0
	}))

	omp := L.NewTable()
	L.SetGlobal("omp", omp)
	omp.RawSetString("cwd", lua.LString(r.hfs.display(r.hfs.cwd)))
	omp.RawSetString("root", lua.LString(r.hfs.root))
	omp.RawSetString("args", goToLua(L, args))

	fsTable := L.NewTable()
	omp.RawSetString("fs", fsTable)
	fsTable.RawSetString("read", L.NewFunction(r.fsRead))
	fsTable.RawSetString("write", L.NewFunction(r.fsWrite))
	fsTable.RawSetString("list", L.NewFunction(r.fsList))
	fsTable.RawSetString("glob", L.NewFunction(r.fsGlob))
	fsTable.RawSetString("stat", L.NewFunction(r.fsStat))
	fsTable.RawSetString("replace", L.NewFunction(r.fsReplace))

	jsonTable := L.NewTable()
	omp.RawSetString("json", jsonTable)
	jsonTable.RawSetString("decode", L.NewFunction(r.jsonDecode))
	jsonTable.RawSetString("encode", L.NewFunction(r.jsonEncode))
	jsonTable.RawSetString("null", luaNull)

	omp.RawSetString("exec", L.NewFunction(r.exec))
	omp.RawSetString("cdp", L.NewFunction(r.cdp))
	omp.RawSetString("log", L.NewFunction(func(L *lua.LState) int {
		r.logValues(L)
		return 0
	}))
}

func (r *luaRuntime) logValues(L *lua.LState) {
	parts := make([]string, 0, L.GetTop())
	for i := 1; i <= L.GetTop(); i++ {
		parts = append(parts, luaText(L, L.Get(i)))
	}
	line := strings.Join(parts, "\t")
	r.out.add(line)
}

func luaText(L *lua.LState, value lua.LValue) string {
	switch v := value.(type) {
	case *lua.LNilType:
		return "nil"
	case lua.LString:
		return string(v)
	case lua.LNumber:
		return v.String()
	case lua.LBool:
		return v.String()
	default:
		return L.ToStringMeta(value).String()
	}
}

func (r *luaRuntime) fsRead(L *lua.LState) int {
	path := L.CheckString(1)
	body, err := r.hfs.read(path)
	if err != nil {
		L.RaiseError("omp.fs.read: %s", err)
		return 0
	}
	L.Push(lua.LString(body))
	return 1
}

func (r *luaRuntime) fsWrite(L *lua.LState) int {
	path := L.CheckString(1)
	body := L.CheckString(2)
	written, err := r.hfs.write(path, body)
	if err != nil {
		L.RaiseError("omp.fs.write: %s", err)
		return 0
	}
	L.Push(lua.LNumber(written))
	return 1
}

func (r *luaRuntime) fsList(L *lua.LState) int {
	path := L.OptString(1, ".")
	entries, err := r.hfs.list(path)
	if err != nil {
		L.RaiseError("omp.fs.list: %s", err)
		return 0
	}
	L.Push(goToLua(L, entries))
	return 1
}

func (r *luaRuntime) fsStat(L *lua.LState) int {
	path := L.CheckString(1)
	entry, err := r.hfs.stat(path)
	if err != nil {
		L.RaiseError("omp.fs.stat: %s", err)
		return 0
	}
	L.Push(goToLua(L, entry))
	return 1
}

func (r *luaRuntime) fsGlob(L *lua.LState) int {
	pattern := L.CheckString(1)
	base := "."
	limit := 0
	if second := L.Get(2); second != lua.LNil {
		switch v := second.(type) {
		case lua.LString:
			base = string(v)
		case *lua.LTable:
			base = optTableString(v, "path", base)
			limit = optTableInt(v, "limit", limit)
		default:
			L.ArgError(2, "expected a base path or options table")
			return 0
		}
	}
	if limit > maxGlobLimit {
		limit = maxGlobLimit
	}
	matches, err := r.hfs.glob(r.ctx, pattern, base, limit)
	if err != nil {
		L.RaiseError("omp.fs.glob: %s", err)
		return 0
	}
	L.Push(goToLua(L, matches))
	return 1
}

func (r *luaRuntime) fsReplace(L *lua.LState) int {
	path := L.CheckString(1)
	old := L.CheckString(2)
	replacement := L.CheckString(3)
	all := L.OptBool(4, true)
	count, err := r.hfs.replace(path, old, replacement, all)
	if err != nil {
		L.RaiseError("omp.fs.replace: %s", err)
		return 0
	}
	L.Push(lua.LNumber(count))
	return 1
}

func (r *luaRuntime) jsonDecode(L *lua.LState) int {
	raw := L.CheckString(1)
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		L.RaiseError("omp.json.decode: %s", err)
		return 0
	}
	L.Push(goToLua(L, value))
	return 1
}

func (r *luaRuntime) jsonEncode(L *lua.LState) int {
	budget := r.lim.memory
	value, err := luaToGo(r.ctx, L.Get(1), &budget)
	if err != nil {
		L.RaiseError("omp.json.encode: %s", err)
		return 0
	}
	pretty := L.OptBool(2, false)
	var raw []byte
	if pretty {
		raw, err = json.MarshalIndent(value, "", "  ")
	} else {
		raw, err = json.Marshal(value)
	}
	if err != nil {
		L.RaiseError("omp.json.encode: %s", err)
		return 0
	}
	L.Push(lua.LString(raw))
	return 1
}

func (r *luaRuntime) exec(L *lua.LState) int {
	command := L.CheckString(1)
	maxOut := r.lim.output
	timeoutMS := int(r.lim.timeout / time.Millisecond)
	if opts := L.OptTable(2, nil); opts != nil {
		if v := optTableInt(opts, "timeout_ms", 0); v > 0 {
			timeoutMS = v
		}
		if v := optTableInt(opts, "max_output_bytes", 0); v > 0 {
			maxOut = v
		}
	}
	if timeoutMS <= 0 || timeoutMS > int(MaxTimeoutMS) {
		timeoutMS = int(r.lim.timeout / time.Millisecond)
	}
	if maxOut <= 0 || maxOut > r.lim.output {
		maxOut = r.lim.output
	}
	result := L.NewTable()
	result.RawSetString("code", lua.LNumber(-1))
	result.RawSetString("stdout", lua.LString(""))
	result.RawSetString("stderr", lua.LString(""))
	result.RawSetString("error", lua.LNil)
	result.RawSetString("truncated", lua.LFalse)
	outcome := r.e.callExec(r.ctx, r.hfs.cwd, command, timeoutMS, maxOut)
	result.RawSetString("code", lua.LNumber(outcome.Code))
	result.RawSetString("stdout", lua.LString(outcome.Stdout))
	result.RawSetString("stderr", lua.LString(outcome.Stderr))
	result.RawSetString("truncated", lua.LBool(outcome.Truncated))
	if outcome.Err != "" {
		result.RawSetString("error", lua.LString(outcome.Err))
	}
	L.Push(result)
	return 1
}

func (r *luaRuntime) cdp(L *lua.LState) int {
	method := strings.TrimSpace(L.CheckString(1))
	if method == "" {
		L.ArgError(1, "method must not be empty")
		return 0
	}
	var params json.RawMessage
	if value := L.Get(2); value != lua.LNil {
		budget := r.lim.memory
		converted, err := luaToGo(r.ctx, value, &budget)
		if err != nil {
			L.RaiseError("omp.cdp: params: %s", err)
			return 0
		}
		if converted != nil {
			raw, err := json.Marshal(converted)
			if err != nil {
				L.RaiseError("omp.cdp: params: %s", err)
				return 0
			}
			params = raw
		}
	}
	if r.e.deps.CDP == nil {
		L.RaiseError("omp.cdp: no browser bridge configured")
		return 0
	}
	raw, err := r.e.callCDP(r.ctx, method, params)
	if err != nil {
		L.RaiseError("omp.cdp: %s", err)
		return 0
	}
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		L.Push(lua.LNil)
		return 1
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		L.RaiseError("omp.cdp: %s: invalid result: %s", method, err)
		return 0
	}
	L.Push(goToLua(L, value))
	return 1
}

func optTableString(table *lua.LTable, key, fallback string) string {
	value := table.RawGetString(key)
	if text, ok := value.(lua.LString); ok {
		return string(text)
	}
	return fallback
}

func optTableInt(table *lua.LTable, key string, fallback int) int {
	value := table.RawGetString(key)
	if number, ok := value.(lua.LNumber); ok {
		return int(number)
	}
	return fallback
}

func capText(text string, limit int) (string, bool) {
	if limit <= 0 || len(text) <= limit {
		return text, false
	}
	return cutUTF8(text, limit), true
}
