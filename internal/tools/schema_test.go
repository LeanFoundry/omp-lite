package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"omp-lite/internal/agent"
)

func TestValidateEnumComparesStructuredValues(t *testing.T) {
	schema := []byte(`{"enum": [{"a": 1}, [1, 2]]}`)
	for value, ok := range map[string]bool{
		`{"a": 1}`:   true,
		`{"a": 1.0}`: true,
		`[1, 2]`:     true,
		`{"a": "1"}`: false,
		`[2, 1]`:     false,
		`{"b": 1}`:   false,
	} {
		if err := Validate(schema, []byte(value)); (err == nil) != ok {
			t.Errorf("Validate(%s) err = %v, want ok = %v", value, err, ok)
		}
	}
}

// A required property may be null when its schema allows null.
func TestValidateRequiredNullableProperty(t *testing.T) {
	schema := []byte(`{"type":"object","required":["cursor","name"],"properties":{"cursor":{"type":["string","null"]},"name":{"type":"string"}}}`)
	if err := Validate(schema, []byte(`{"cursor":null,"name":"a"}`)); err != nil {
		t.Errorf("nullable required property: %v", err)
	}
	err := Validate(schema, []byte(`{"cursor":"a","name":null}`))
	if err == nil || err.Error() != "args.name: expected string, got null" {
		t.Errorf("non-nullable required property: %v", err)
	}
}

// A model filling unused fields with null does not lose the call: optional
// nulls the schema rejects are dropped before the handler sees them.
func TestCallDropsOptionalNulls(t *testing.T) {
	handler := &nullRecorder{}
	r := NewRegistry()
	if err := r.Register(handler); err != nil {
		t.Fatal(err)
	}
	tc := &Context{Cwd: t.TempDir()}
	for _, tt := range []struct{ args, want string }{
		{`{"name":"a<b","limit":null,"items":[{"id":1,"note":null}],"any":null}`, `{"any":null,"items":[{"id":1}],"name":"a<b"}`},
		{`{"name":"a","limit":9007199254740993}`, `{"name":"a","limit":9007199254740993}`},
	} {
		result, err := r.Call(context.Background(), "record", json.RawMessage(tt.args), tc)
		if err != nil || result.IsError || handler.args != tt.want {
			t.Errorf("%s: got %s, %q, %v; want %s", tt.args, handler.args, result.Content, err, tt.want)
		}
	}
	result, err := r.Call(context.Background(), "record", json.RawMessage(`{"name":null}`), tc)
	if err != nil || !result.IsError || !strings.Contains(result.Content, "args.name: expected string, got null") {
		t.Errorf("required null: %q, %v", result.Content, err)
	}
}

type nullRecorder struct{ args string }

func (*nullRecorder) Tool() agent.Tool {
	return agent.Tool{Name: "record", Approval: "read", Schema: `{"type":"object","required":["name"],"properties":{
		"name":{"type":"string"},"limit":{"type":"integer"},"any":{},
		"items":{"type":"array","items":{"type":"object","properties":{"id":{"type":"integer"},"note":{"type":"string"}}}}}}`}
}

func (h *nullRecorder) Execute(_ context.Context, args json.RawMessage, _ *Context) (agent.ToolResult, error) {
	h.args = string(args)
	return agent.ToolResult{}, nil
}
