package rpc

import (
	"context"
	"encoding/json"
	"errors"

	"omp-lite/internal/ompwire"
	"omp-lite/internal/tools"
)

// Backend is what the server drives: one agent session and the host around it.
type Backend interface {
	// Run runs prompt as one agent run: every omp event goes to emit in order,
	// the last one a terminal agent_end, which carries any failure.
	Run(ctx context.Context, prompt string, emit func(ompwire.Event))
	// Steer queues text into the live run.
	Steer(text string)
	// DropSteers discards the steering the run did not deliver; the server
	// re-queues the client's own as follow-ups. It is called under the server's
	// lock, in the same step that ends the run, so no Steer falls between.
	DropSteers()
	// Compact summarizes the older history of the session.
	Compact(ctx context.Context) (Compaction, error)
	// Session describes the open session.
	Session() SessionInfo
	// Messages are the session's messages in omp's shape.
	Messages() ([]ompwire.Message, error)
	// Entries are the session's append-history; with since, only the entries
	// after that id. An unknown since returns *UnknownSinceError.
	Entries(since string, hasSince bool) (Entries, error)
	// Usage totals the provider-reported tokens of the session.
	Usage() (Usage, error)
	// NewSession starts a fresh session.
	NewSession() error
	// OpenSession switches to the session id names, or starts one when none
	// exists; sessionDir moves the session root first when set.
	OpenSession(sessionDir, id string) (resumed bool, err error)
	// FindSession reports whether target (a session id or a transcript path)
	// names an existing, readable session. A target that names none returns
	// an error wrapping ErrSessionNotFound.
	FindSession(target string) error
	// Models lists the selectable models.
	Models() []ModelInfo
	// SetModel selects a model; an unknown one returns an error.
	SetModel(provider, modelID string) (ModelInfo, error)
	// Bash runs a shell command as the user; unless excludeFromContext, the
	// command and its output join the session context.
	Bash(ctx context.Context, command string, excludeFromContext bool) (BashResult, error)
	// Subagents lists the children of the session.
	Subagents() []Subagent
	// SetHostTools replaces the host-owned tools; hidden names are kept from the model.
	SetHostTools(handlers []tools.Handler, hidden []string) error
	// Scrub obfuscates secrets in text bound for the client.
	Scrub(text string) string
	// ScrubJSON obfuscates the string values of a JSON document, so a secret
	// that JSON escapes (a newline, a quote, a backslash) is still found.
	ScrubJSON(raw string) string
}

// SessionInfo describes the open session.
type SessionInfo struct {
	ID     string
	File   string
	LeafID string // id of the last record; empty for an empty session
	Model  *ModelInfo
	// Efforts are the thinking efforts the model accepts, and Thinking the
	// level it runs at ("" = off). RequiresEffort marks a model that has no
	// "off" level.
	Efforts        []string
	Thinking       string
	RequiresEffort bool
}

// ModelInfo is omp's ModelInfo (wire/state.ts).
type ModelInfo struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	API           string    `json:"api"`
	Provider      string    `json:"provider"`
	BaseURL       string    `json:"baseUrl"`
	Reasoning     bool      `json:"reasoning"`
	Input         []string  `json:"input"`
	Cost          ModelCost `json:"cost"`
	ContextWindow *int      `json:"contextWindow"`
	MaxTokens     *int      `json:"maxTokens"`
}

// ModelCost is the price per million tokens.
type ModelCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

// Compaction is omp's CompactionResult.
type Compaction struct {
	Summary          string `json:"summary"`
	FirstKeptEntryID string `json:"firstKeptEntryId"`
	TokensBefore     int    `json:"tokensBefore"`
}

// Entries is omp's SessionEntries: entries as raw JSON, and the leaf id.
type Entries struct {
	Entries []json.RawMessage `json:"entries"`
	LeafID  *string           `json:"leafId"`
}

// ErrSessionNotFound is what FindSession wraps when no session matches.
var ErrSessionNotFound = errors.New("session not found")

// UnknownSinceError is a get_entries cursor that matches no entry.
type UnknownSinceError struct{ Since string }

func (e *UnknownSinceError) Error() string { return "Unknown entries cursor: " + e.Since }

// Usage is the provider-reported token total of a session.
type Usage struct {
	Input, Output, CacheRead, CacheWrite int64
}

// BashResult is omp's BashResult.
type BashResult struct {
	Output      string `json:"output"`
	ExitCode    *int   `json:"exitCode,omitempty"`
	Cancelled   bool   `json:"cancelled"`
	TimedOut    bool   `json:"timedOut,omitempty"`
	Truncated   bool   `json:"truncated"`
	TotalLines  int    `json:"totalLines"`
	TotalBytes  int64  `json:"totalBytes"`
	OutputLines int    `json:"outputLines"`
	OutputBytes int    `json:"outputBytes"`
}

// Subagent is one child agent as get_subagents lists it.
type Subagent struct {
	ID          string
	Status      string // pending | running | completed | failed | aborted
	Description string
	SessionFile string
	LastUpdate  int64 // Unix milliseconds
}
