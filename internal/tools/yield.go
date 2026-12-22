package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"omp-lite/internal/agent"
)

const (
	// maxSchemaRetries is how many results in a row that miss the schema are
	// sent back; the next one is recorded as it is.
	maxSchemaRetries = 3
	// maxYieldErrors is how many rejected calls in a row end the run.
	maxYieldErrors = 6
	yieldHint      = `Submit success as {"data":<your output>} or failure as {"error":"message"}.`
)

// YieldTool takes the result of an --output-schema run, as omp's yield does.
// An accepted call ends the turn. It serves one run, one call at a time.
type YieldTool struct {
	schema      *OutputSchema
	permissive  bool
	definition  agent.Tool
	rejected    int // calls in a row
	schemaFails int // results in a row that missed the schema
	result      *YieldResult
}

// YieldResult is how the run's yield calls ended.
type YieldResult struct {
	Data   json.RawMessage // compact JSON; nil when Error is set
	Issues string          // why Data misses the schema, once the retries are used up
	Error  string          // the model's own failure report, or why the calls were stopped
	// Permissive accepts Data despite Issues.
	Permissive bool
}

// NewYieldTool builds the tool for a schema. permissive accepts a result that
// still misses the schema once the retries are used up.
func NewYieldTool(schema *OutputSchema, permissive bool) (*YieldTool, error) {
	args := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"data":  schema.data,
			"error": map[string]any{"type": "string", "description": "Failure reason; mutually exclusive with data"},
		},
		"additionalProperties": false,
	}
	for key, defs := range schema.defs {
		args[key] = defs
	}
	text, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	return &YieldTool{schema: schema, permissive: permissive, definition: agent.Tool{
		Name:  "yield",
		Label: "Submit Result",
		Description: "Submit the result of this run and end it. " + yieldHint + " Never both; never a bare payload outside `data`.\n" +
			"`data` MUST match its schema. The run has no result until you call this tool: text you write is not returned to the caller.",
		Schema:   string(text),
		Approval: "read",
	}}, nil
}

func (t *YieldTool) Tool() agent.Tool { return t.definition }

// checksOwnArgs keeps the registry from validating the arguments first: the
// tool counts the results it rejects.
func (t *YieldTool) checksOwnArgs() {}

// Result is the run's result, or nil while the model still owes one.
func (t *YieldTool) Result() *YieldResult { return t.result }

func (t *YieldTool) Execute(_ context.Context, args json.RawMessage, _ *Context) (agent.ToolResult, error) {
	result, problem := t.submit(args)
	if problem != "" {
		t.rejected++
		if t.rejected < maxYieldErrors {
			return agent.ToolResult{Content: problem, IsError: true}, nil
		}
		t.result = &YieldResult{Error: fmt.Sprintf("the model submitted invalid yield results %d times; stopped to avoid an infinite submit loop. Last yield error: %s", t.rejected, problem)}
		return agent.ToolResult{Content: problem, IsError: true, EndTurn: true}, nil
	}
	t.result = result
	content := "Result submitted."
	switch {
	case result.Error != "":
		content = "Task aborted: " + result.Error
	case result.Issues != "":
		content = fmt.Sprintf("Result recorded after %d failed attempts, but it does not match the schema.", t.schemaFails+1)
	}
	return agent.ToolResult{Content: content, EndTurn: true}, nil
}

// submit reads one call: the result it settles, or the problem to send back.
func (t *YieldTool) submit(args json.RawMessage) (*YieldResult, string) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil {
		return nil, "yield arguments must be an object. " + yieldHint
	}
	var reason string
	for _, key := range sortedKeys(fields) {
		switch value := fields[key]; {
		case string(value) == "null": // a filled-in optional field
			if key != "data" {
				delete(fields, key)
			}
		case key == "error":
			if json.Unmarshal(value, &reason) != nil {
				return nil, "error must be a string. " + yieldHint
			}
			reason = strings.TrimSpace(reason)
		case key != "data":
			return nil, fmt.Sprintf("yield arguments carry the unsupported field %q; nothing was submitted. Put the entire output inside `data`. %s", key, yieldHint)
		}
	}
	data := fields["data"]
	if reason != "" {
		if data != nil && string(data) != "null" {
			return nil, "data and error are mutually exclusive; nothing was submitted. " + yieldHint
		}
		return &YieldResult{Error: reason}, ""
	}
	if data == nil {
		return nil, "yield must contain either `data` or `error`. " + yieldHint
	}
	issues := t.schema.Validate(data)
	if len(issues) > 0 {
		// Some models send the payload as a JSON string.
		var text string
		if json.Unmarshal(data, &text) == nil && len(t.schema.Validate([]byte(text))) == 0 {
			data, issues = json.RawMessage(text), nil
		}
	}
	why := strings.Join(issues, "; ")
	if why != "" && t.schemaFails < maxSchemaRetries {
		t.schemaFails++
		return nil, fmt.Sprintf("Output does not match schema: %s. Call yield again with the corrected data; %d of %d retries left.",
			why, maxSchemaRetries-t.schemaFails, maxSchemaRetries)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return nil, err.Error()
	}
	return &YieldResult{Data: compact.Bytes(), Issues: why, Permissive: t.permissive}, ""
}
