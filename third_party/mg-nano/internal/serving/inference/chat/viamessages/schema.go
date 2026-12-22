package viamessages

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

// schemaConstraints are the keywords Anthropic's structured output does not
// accept. They are removed from a schema and described in its description
// instead.
var schemaConstraints = []struct{ key, label string }{
	{"maxItems", "maximum number of items"},
	{"minItems", "minimum number of items"},
	{"minimum", "minimum value"},
	{"maximum", "maximum value"},
	{"exclusiveMinimum", "exclusive minimum value"},
	{"exclusiveMaximum", "exclusive maximum value"},
	{"minLength", "minimum length"},
	{"maxLength", "maximum length"},
}

// filterOutputSchema prepares a response_format schema for Anthropic's
// output_format. Empty definitions and $defs are dropped; non-empty ones
// would have to be inlined, which is not supported. The remaining schema is
// filtered node by node.
func filterOutputSchema(raw json.RawMessage) (json.RawMessage, error) {
	obj, ok := openaicompat.Members(raw)
	if !ok {
		return nil, unsupported("response_format", "the response schema must be an object")
	}
	for _, k := range []string{"definitions", "$defs"} {
		if v, has := obj.Get(k); has {
			if openaicompat.Truthy(v) {
				return nil, unsupported("response_format", "a response schema with %s is not supported with this model", k)
			}
			obj.Delete(k)
		}
	}
	data, _ := obj.MarshalJSON()
	return filterSchemaNode(data)
}

// filterSchemaNode filters one schema node: the constraint keywords are
// removed and noted in the description, which then comes first; sub-schemas
// are filtered; objects get additionalProperties false unless set.
func filterSchemaNode(raw json.RawMessage) (json.RawMessage, error) {
	obj, ok := openaicompat.Members(raw)
	if !ok {
		return normalize(raw), nil
	}
	var notes []string
	for _, c := range schemaConstraints {
		v, has := obj.Get(c.key)
		if !has {
			continue
		}
		notes = append(notes, "Note: "+c.label+": "+string(bytes.TrimSpace(v))+".")
	}
	out := openaicompat.Object{}
	if len(notes) > 0 {
		desc := strings.Join(notes, " ")
		if d, has := obj.Get("description"); has {
			s, isStr := openaicompat.String(d)
			if !isStr {
				return nil, unsupported("response_format", "a description in the response schema must be a string")
			}
			desc = s + " " + desc
		}
		out = append(out, openaicompat.F("description", desc))
	}
	for _, f := range obj {
		if len(notes) > 0 && f.Key == "description" {
			continue
		}
		if isConstraint(f.Key) {
			continue
		}
		var value json.RawMessage
		var err error
		switch f.Key {
		case "properties", "$defs":
			value, err = filterSchemaMap(f.Value)
		case "items":
			value, err = filterSchemaNode(f.Value)
		case "anyOf", "allOf", "oneOf":
			value, err = filterSchemaList(f.Value)
		default:
			value = normalize(f.Value)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, openaicompat.FRaw(f.Key, value))
	}
	if typ, _ := openaicompat.String(mustGet(obj, "type")); typ == "object" && !obj.Has("additionalProperties") {
		out.Set("additionalProperties", false)
	}
	data, _ := out.MarshalJSON()
	return data, nil
}

func isConstraint(key string) bool {
	for _, c := range schemaConstraints {
		if key == c.key {
			return true
		}
	}
	return false
}

func filterSchemaMap(raw json.RawMessage) (json.RawMessage, error) {
	m, ok := openaicompat.Members(raw)
	if !ok {
		return normalize(raw), nil
	}
	out := make(openaicompat.Object, 0, len(m))
	for _, f := range m {
		v, err := filterSchemaNode(f.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, openaicompat.FRaw(f.Key, v))
	}
	data, _ := out.MarshalJSON()
	return data, nil
}

func filterSchemaList(raw json.RawMessage) (json.RawMessage, error) {
	items, ok := openaicompat.Array(raw)
	if !ok {
		return normalize(raw), nil
	}
	for i := range items {
		v, err := filterSchemaNode(items[i])
		if err != nil {
			return nil, err
		}
		items[i] = v
	}
	return openaicompat.Marshal(items), nil
}
