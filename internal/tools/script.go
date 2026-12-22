package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"omp-lite/internal/agent"
	"omp-lite/internal/config"
	"omp-lite/internal/script"
)

// ScriptDeps carries the script engine configuration and the bridges the
// parent owns. Exec must apply the same shell policy, approval and process
// cancellation as the bash tool; CDP must reuse an existing browser client and
// never start one. A nil callback turns the matching script API into a clear
// capability error.
type ScriptDeps struct {
	Config config.ScriptConfig
	Exec   script.ExecFunc
	CDP    script.CDPFunc
	Log    func(string)
}

type scriptHandler struct {
	deps ScriptDeps
	reg  *Registry
}

// approveExec asks for one omp.exec command exactly when the bash tool would
// ask for it. "Allow for session" is recorded, so later omp.exec calls pass
// silently unless tools.approval.bash says prompt.
func (h *scriptHandler) approveExec(ctx context.Context, tc *Context, command string) error {
	mode, policy := h.reg.approvalSettings("bash")
	always := false
	switch normalizeApprovalPolicy(policy) {
	case approvalAllow:
		return nil
	case approvalPrompt:
		always = true
	default:
		if approvalModeAllows(mode, "shell") {
			return nil
		}
	}
	const tool = "script exec"
	if !always && h.reg.SessionAllowed(tc.SessionID, tool, "shell") {
		return nil
	}
	if tc.Approver == nil {
		return fmt.Errorf("script exec requires shell approval, but this session has no interactive approver")
	}
	decision, err := askBridge(ctx, tc, "exec", "shell", command, map[string]any{"command": command})
	if err == nil && decision == AllowSession {
		h.reg.AllowSession(tc.SessionID, tool, "shell")
	}
	return err
}

// approveCDP asks for one omp.cdp call when tools.approval.browser is prompt.
func (h *scriptHandler) approveCDP(ctx context.Context, tc *Context, method string, params json.RawMessage) error {
	if _, policy := h.reg.approvalSettings("browser"); normalizeApprovalPolicy(policy) != approvalPrompt {
		return nil
	}
	if tc.Approver == nil {
		return fmt.Errorf("script cdp requires approval, but this session has no interactive approver")
	}
	raw := map[string]any{"method": method}
	if len(params) > 0 {
		raw["params"] = params
	}
	_, err := askBridge(ctx, tc, "cdp", "write", strings.TrimSpace(method+" "+string(params)), raw)
	return err
}

// askBridge asks for one call a running script makes. Anything but an explicit
// yes is an error.
func askBridge(ctx context.Context, tc *Context, bridge, tier, preview string, args map[string]any) (ApprovalDecision, error) {
	// Hosts scrub secrets from RawArgs before they cut the preview.
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(args); err != nil {
		return Deny, err
	}
	resume := script.PauseTimeout(ctx) // the user's answer is not the script's time
	decision, err := tc.Approver.Prompt(ctx, ApprovalRequest{Tool: "script", Tier: tier, Args: RenderApprovalArgs([]byte(bridge + ": " + preview)), RawArgs: bytes.TrimSpace(raw.Bytes()), ToolCallID: tc.ToolCallID})
	resume()
	switch {
	case err != nil:
		return Deny, err
	case decision == Deny:
		return Deny, fmt.Errorf("script %s denied", bridge)
	case decision != Allow && decision != AllowSession:
		return Deny, fmt.Errorf("invalid approval decision for script %s", bridge)
	}
	return decision, nil
}

const scriptSchema = `{
  "type": "object",
  "properties": {
    "language": {
      "type": "string",
      "enum": ["lua", "js", "ts"],
      "description": "lua (default, embedded sandbox), js, or ts (host bun/node only)."
    },
    "code": {"type": "string", "description": "Script source. Mutually exclusive with path."},
    "path": {"type": "string", "description": "Script file inside the session root. Mutually exclusive with code."},
    "args": {"description": "JSON value exposed to the script as args and omp.args."},
    "timeout_ms": {"type": "integer", "minimum": 1, "maximum": 3600000}
  },
  "additionalProperties": false
}`

func (h *scriptHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:  "script",
		Label: "Script",
		Description: "Run a Lua 5.1 script in an embedded sandbox, or JavaScript/TypeScript on an existing host runtime (bun or node; never installed or downloaded; shell-equivalent, approved like bash). " +
			"Lua gets omp.fs (root-confined read/write/list/glob/stat/replace), omp.json (decode/encode; omp.json.null is JSON null inside tables), omp.log, and gated omp.exec (shell policy) and omp.cdp (any CDP method on an existing browser) bridges. " +
			"Provide code or a path inside the session root. Output is capped and Lua return values are JSON-serialized.",
		Schema:   scriptSchema,
		Approval: "write",
	}
}

type scriptArgs struct {
	Language  string          `json:"language"`
	Code      string          `json:"code"`
	Path      string          `json:"path"`
	Args      json.RawMessage `json:"args"`
	TimeoutMS int             `json:"timeout_ms"`
}

func (h *scriptHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args scriptArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("script: invalid arguments: %v", err), IsError: true}, nil
	}
	var specArgs any
	if len(args.Args) > 0 {
		if err := json.Unmarshal(args.Args, &specArgs); err != nil {
			return agent.ToolResult{Content: fmt.Sprintf("script: args must be valid JSON: %v", err), IsError: true}, nil
		}
	}
	deps := script.Deps{
		Cwd:  tc.Cwd,
		Root: tc.Root,
		Exec: h.deps.Exec,
		CDP:  h.deps.CDP,
		Log:  h.deps.Log,
	}
	if deps.Exec != nil {
		exec := deps.Exec
		deps.Exec = func(ctx context.Context, req script.ExecRequest) (script.ExecResult, error) {
			if message := h.execRefusal(req.Command); message != "" {
				return script.ExecResult{ExitCode: -1}, fmt.Errorf("%s", message)
			}
			if err := h.approveExec(ctx, tc, req.Command); err != nil {
				return script.ExecResult{ExitCode: -1}, err
			}
			return exec(ctx, req)
		}
	}
	if deps.CDP != nil {
		cdp := deps.CDP
		deps.CDP = func(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
			if message := h.cdpRefusal(); message != "" {
				return nil, fmt.Errorf("%s", message)
			}
			if err := h.approveCDP(ctx, tc, method, params); err != nil {
				return nil, err
			}
			return cdp(ctx, method, params)
		}
	}
	engine := script.New(h.deps.Config, deps)
	result, err := engine.Run(ctx, script.Spec{
		Language:  args.Language,
		Code:      args.Code,
		Path:      args.Path,
		Args:      specArgs,
		TimeoutMS: args.TimeoutMS,
	})
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("script: %v", err), IsError: true}, nil
	}
	content, isError := scriptResultContent(result)
	return agent.ToolResult{Content: content, IsError: isError}, nil
}

// callLanguage is the language the engine will run a call in, "" when the
// arguments do not tell.
func callLanguage(raw json.RawMessage) string {
	var args scriptArgs
	if json.Unmarshal(raw, &args) != nil {
		return ""
	}
	lang, err := script.Language(args.Language, args.Path)
	if err != nil {
		return ""
	}
	return lang
}

// callTier keeps write for the Lua sandbox only: js and ts run unsandboxed on
// the host, so they, and anything unclear, need the shell tier.
func (h *scriptHandler) callTier(raw json.RawMessage) string {
	if callLanguage(raw) == "lua" {
		return "write"
	}
	return "shell"
}

// promptsLike names the tool whose prompt policy a call follows as well: js and
// ts can run any command, so a bash that always asks makes them ask too.
func (h *scriptHandler) promptsLike(raw json.RawMessage) string {
	if callLanguage(raw) == "lua" {
		return ""
	}
	return "bash"
}

// intercept refuses js and ts, before any approval prompt, when the bash tool
// is disabled or denied.
func (h *scriptHandler) intercept(raw json.RawMessage) string {
	lang := callLanguage(raw)
	if lang == "lua" {
		return ""
	}
	return h.bashRefusal(strings.TrimSpace("script " + lang))
}

// bashRefusal is why a disabled or denied bash tool refuses what, or "".
func (h *scriptHandler) bashRefusal(what string) string {
	if h.reg.ToolDenied("bash") {
		return fmt.Sprintf(`tool "bash" is disabled in this session; %s is refused`, what)
	}
	if _, policy := h.reg.approvalSettings("bash"); normalizeApprovalPolicy(policy) == approvalDeny {
		return fmt.Sprintf(`tool "bash" is blocked by tools.approval; %s is refused`, what)
	}
	return ""
}

// execRefusal applies the bash tool's policy to omp.exec: a denied or blocked
// bash tool, and the bash interceptor rules, refuse the command.
func (h *scriptHandler) execRefusal(command string) string {
	if message := h.bashRefusal("script exec"); message != "" {
		return message
	}
	h.reg.mu.RLock()
	bash, _ := h.reg.byName["bash"].(*bashHandler)
	h.reg.mu.RUnlock()
	if bash == nil {
		return ""
	}
	return interceptBash(command, bash.rules)
}

// cdpRefusal applies the browser tool's deny policy to omp.cdp, as
// execRefusal does for bash.
func (h *scriptHandler) cdpRefusal() string {
	if h.reg.ToolDenied("browser") {
		return `tool "browser" is disabled in this session; script cdp is refused`
	}
	if _, policy := h.reg.approvalSettings("browser"); normalizeApprovalPolicy(policy) == approvalDeny {
		return `tool "browser" is blocked by tools.approval; script cdp is refused`
	}
	return ""
}

func scriptResultContent(result script.Result) (string, bool) {
	var body strings.Builder
	if output := strings.TrimRight(result.Output, "\n"); output != "" {
		body.WriteString(output)
	}
	if result.Error != "" {
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		language := result.Language
		if language == "" {
			language = "script"
		}
		fmt.Fprintf(&body, "script %s failed: %s", language, result.Error)
		return body.String(), true
	}
	if result.Value != nil {
		encoded, err := json.Marshal(result.Value)
		if err != nil {
			if body.Len() > 0 {
				body.WriteByte('\n')
			}
			fmt.Fprintf(&body, "script result is not JSON-serializable: %v", err)
			return body.String(), true
		}
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		fmt.Fprintf(&body, "result: %s", encoded)
	}
	if body.Len() == 0 {
		language := result.Language
		if language == "" {
			language = "script"
		}
		fmt.Fprintf(&body, "script %s completed with no output", language)
	}
	if result.Language == "js" || result.Language == "ts" {
		runtimeName := result.Runtime
		if runtimeName == "" {
			runtimeName = result.Language
		}
		fmt.Fprintf(&body, "\n[%s via %s: host runtime is shell-equivalent; omp.fs paths remain confined to the session root]", result.Language, runtimeName)
	}
	return body.String(), false
}

// RegisterScript registers the script tool with the supplied bridges.
func RegisterScript(r *Registry, deps ScriptDeps) error {
	if r == nil {
		return fmt.Errorf("tools: nil registry")
	}
	return r.Register(&scriptHandler{deps: deps, reg: r})
}

// ScriptExec is the shell bridge for the script tool. It uses the same
// process-group, timeout and output-cap path as bash; the script handler wraps
// it with the bash tool's approval policy before a command runs.
func ScriptExec(ctx context.Context, req script.ExecRequest) (script.ExecResult, error) {
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultBashTimeout
	}
	if timeout > maxBashTimeout {
		timeout = maxBashTimeout
	}
	dir := req.Dir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	cap := req.MaxOutputBytes
	if cap <= 0 {
		cap = maxBashRetained
	}
	outcome, err := runProcess(ctx, execSpec{
		Command: req.Command,
		Dir:     dir,
		Env:     withHelperDir(scrubbedEnv(nil, dir), resolveHelperDir()),
		Timeout: timeout,
		Cap:     cap,
	})
	if err != nil {
		return script.ExecResult{ExitCode: -1}, err
	}
	result := script.ExecResult{
		Stdout:    outcome.Retained,
		ExitCode:  outcome.ExitCode,
		Truncated: outcome.Truncated,
	}
	if outcome.TimedOut {
		result.Stderr = fmt.Sprintf("timed out after %s; process group killed", timeout)
	}
	if outcome.Canceled {
		result.Stderr = "canceled; process group killed"
	}
	return result, nil
}
