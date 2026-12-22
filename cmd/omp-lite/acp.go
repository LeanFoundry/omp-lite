package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"sync"

	"omp-lite/internal/acp"
	"omp-lite/internal/agent"
	"omp-lite/internal/loop"
	"omp-lite/internal/mcp"
	"omp-lite/internal/ompwire"
	"omp-lite/internal/session"
	"omp-lite/internal/tools"
)

// runACP serves the Agent Client Protocol on stdin and stdout until stdin ends.
func runACP(ctx context.Context, a *app, stdin io.Reader, stdout io.Writer) int {
	allow := false
	if approver, ok := a.approver.(rpcApprover); ok {
		allow = approver.allow
	}
	return acp.Serve(ctx, stdin, stdout, acp.Options{
		Factory:   &acpFactory{a: a, allow: allow},
		Version:   Version,
		Scrub:     a.secrets.Obfuscate,
		ScrubJSON: a.secrets.ObfuscateJSON,
	})
}

// acpFactory opens the sessions of one ACP connection. The app's approver is
// per-session state that buildLoop reads, so mu serializes opening a session.
type acpFactory struct {
	a     *app
	allow bool
	mu    sync.Mutex
}

func (f *acpFactory) New(cwd string, approver tools.Prompter) (acp.Session, error) {
	return f.open(cwd, "", approver)
}

func (f *acpFactory) Open(id, cwd string, approver tools.Prompter) (acp.Session, error) {
	return f.open(cwd, id, approver)
}

func (f *acpFactory) open(cwd, id string, approver tools.Prompter) (acp.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.a.approver = rpcApprover{allow: f.allow, ui: approver}
	reg, err := f.a.sessionRegistry()
	if err != nil {
		return nil, err
	}
	f.a.loopTools = reg
	sess, l, err := f.a.sessionAt(cwd, id)
	if err != nil {
		return nil, err
	}
	s := &acpSession{f: f, sess: sess, loop: l, reg: reg}
	if f.a.events != nil {
		f.a.events.Emit("session_start", s.metadata())
	}
	return s, nil
}

// List reads the header and modification time of every stored session, newest
// first.
func (f *acpFactory) List() ([]acp.SessionInfo, error) {
	var out []acp.SessionInfo
	for _, dir := range f.a.sessionDirs(func(string) bool { return true }) {
		path := filepath.Join(dir, "transcript.jsonl")
		header, ok := readHeader(path)
		stat, err := os.Stat(path)
		if !ok || err != nil {
			continue
		}
		out = append(out, acp.SessionInfo{ID: header.ID, Cwd: header.Cwd, Updated: stat.ModTime(), Size: stat.Size()})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

// readHeader reads the first line of a transcript, its header.
func readHeader(path string) (agent.SessionHeader, bool) {
	file, err := os.Open(path)
	if err != nil {
		return agent.SessionHeader{}, false
	}
	defer file.Close()
	line, err := bufio.NewReader(file).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return agent.SessionHeader{}, false
	}
	var rec agent.TranscriptRecord
	if json.Unmarshal(line, &rec) != nil || rec.Header == nil {
		return agent.SessionHeader{}, false
	}
	return *rec.Header, true
}

// sessionRegistry copies the app's tools for one ACP session, so the MCP
// servers its client passes add tools to that session alone.
func (a *app) sessionRegistry() (*tools.Registry, error) {
	reg := tools.NewRegistry()
	reg.SetApprovalPolicy(a.cfg.ApprovalMode(), a.cfg.Approvals())
	names := append([]string(nil), a.deniedTools...)
	for _, tool := range a.tools.Tools() {
		names = append(names, tool.Name)
	}
	for _, name := range names {
		var err error
		if handler, _ := a.tools.Lookup(name); name == "script" { // it records approvals in its own registry
			err = tools.RegisterScript(reg, a.scriptDeps)
		} else {
			err = reg.Register(handler)
		}
		if err != nil {
			return nil, err
		}
	}
	reg.SetDeniedTools(a.deniedTools...)
	return reg, nil
}

// connectMCP starts the client's servers in cwd. One that fails is reported and
// left out, as a configured server is.
func (a *app) connectMCP(servers []acp.MCPServer, cwd string) (*mcp.Manager, error) {
	clients := make([]*mcp.Client, len(servers))
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			clients[i], errs[i] = mcp.Connect(context.Background(), mcp.Server{
				Name: server.Name, Type: "stdio", Command: server.Command, Args: server.Args, Env: server.Env, Cwd: cwd,
			})
		}()
	}
	wg.Wait()
	manager := &mcp.Manager{}
	for i, client := range clients {
		if errs[i] != nil {
			fmt.Fprintf(a.err, "omp-lite: %v\n", errs[i])
			continue
		}
		manager.Clients = append(manager.Clients, client)
	}
	return manager, errors.Join(errs...)
}

// acpSession is one session and its loop, as the ACP agent drives it.
type acpSession struct {
	f    *acpFactory
	sess *session.Session
	loop *loop.Loop
	reg  *tools.Registry // the loop's tools

	mu       sync.Mutex // the client's MCP servers, below
	servers  []acp.MCPServer
	mcp      *mcp.Manager
	mcpTools []string
	mcpErr   error // servers that did not start; the next prompt tells the client
	closed   bool
}

func (s *acpSession) SetMCPServers(servers []acp.MCPServer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	running := s.mcp != nil && len(s.mcp.Clients) == len(servers) && reflect.DeepEqual(servers, s.servers)
	if s.closed || running {
		return
	}
	a := s.f.a
	var shadowed []tools.Handler // configured tools a client's server had replaced
	for _, name := range s.mcpTools {
		if handler, ok := a.tools.Lookup(name); ok && !a.tools.ToolDenied(name) {
			shadowed = append(shadowed, handler)
		}
	}
	if err := s.reg.Replace(s.mcpTools, shadowed); err != nil {
		fmt.Fprintf(a.err, "omp-lite: mcp: %v\n", err)
	}
	_ = s.mcp.Close()
	s.mcp, s.mcpErr = a.connectMCP(servers, s.Cwd())
	s.mcpTools, s.servers = nil, servers
	handlers := s.mcp.Handlers()
	for _, name := range slices.Sorted(maps.Keys(handlers)) {
		if a.allowTool != nil && !a.allowTool(name) {
			continue
		}
		// a client's server wins over a configured one of the same name, as in omp
		if err := s.reg.Replace([]string{name}, []tools.Handler{handlers[name]}); err != nil {
			fmt.Fprintf(a.err, "omp-lite: mcp: tool %q skipped: %v\n", name, err)
			continue
		}
		s.mcpTools = append(s.mcpTools, name)
	}
}

func (s *acpSession) metadata() map[string]any {
	header := s.sess.Header()
	model := s.loop.Model()
	return map[string]any{"sessionId": header.ID, "cwd": header.Cwd, "provider": model.Provider, "model": model.Model}
}

func (s *acpSession) ID() string  { return s.sess.Header().ID }
func (s *acpSession) Cwd() string { return s.sess.Header().Cwd }

// acpSessionKey carries the acpSession that runs a turn in the turn's context,
// so an extension's host request, made while serving one of its tool calls, is
// answered for that session: the app has no session of its own in ACP mode.
type acpSessionKey struct{}

func acpSessionOf(ctx context.Context) *acpSession {
	s, _ := ctx.Value(acpSessionKey{}).(*acpSession)
	return s
}

func (s *acpSession) Run(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
	ctx = context.WithValue(ctx, acpSessionKey{}, s)
	s.mu.Lock()
	failed := s.mcpErr
	s.mcpErr = nil
	s.mu.Unlock()
	if failed != nil {
		emit(ompwire.Event{"type": "message_update", "assistantMessageEvent": ompwire.Event{
			"type": "text_delta", "delta": "MCP servers that did not start:\n" + failed.Error() + "\n\n"}})
	}
	return runWire(ctx, s.f.a, s.loop, prompt, emit)
}

func (s *acpSession) History() ([]ompwire.Message, error) {
	records, err := s.sess.Snapshot()
	if err != nil {
		return nil, err
	}
	return ompwire.Messages(records, wireMetaOf(s.loop)), nil
}

func (s *acpSession) Model() string {
	model := s.loop.Model()
	return model.Provider + "/" + model.Model
}

func (s *acpSession) Models() []acp.Model {
	var out []acp.Model
	for _, m := range (&rpcBackend{a: s.f.a}).Models() {
		out = append(out, acp.Model{ID: m.Provider + "/" + m.ID, Name: m.Name})
	}
	return out
}

func (s *acpSession) SetModel(id string) error {
	chain, err := loop.NewModelChain(s.f.a.cfg, "default", id)
	if err != nil {
		return err
	}
	s.loop.SetModels(chain)
	recordModel(s.sess, chain.Current().Key)
	return nil
}

func (s *acpSession) Close() {
	if s.f.a.events != nil {
		s.f.a.events.Emit("session_shutdown", s.metadata())
	}
	s.mu.Lock()
	s.closed = true
	_ = s.mcp.Close()
	s.mu.Unlock()
	s.f.a.tools.DropTodos(s.ID())
	s.sess.Close()
}
