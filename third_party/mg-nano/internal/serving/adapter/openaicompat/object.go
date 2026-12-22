// Package openaicompat holds the pieces the Responses and Chat Completions
// adapters share: an ordered JSON object for building provider bodies, a
// server-sent-events reader, usage-class conversion, provider error mapping,
// deployment parameters and the HTTP send helper.
package openaicompat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// Field is one member of a JSON object.
type Field struct {
	Key   string
	Value json.RawMessage
}

// Object is a JSON object that keeps its members in insertion order. Use it to build provider bodies with a stable key order.
type Object []Field

// ParseObject decodes raw as a JSON object, keeping member order. A key that
// appears twice keeps its first position and its last value. ParseObject
// fails when raw is not a JSON object.
func ParseObject(raw []byte) (Object, error) {
	if obj, ok := parseObjectFast(raw); ok {
		return obj, nil
	}
	return parseObjectSlow(raw)
}

// parseObjectSlow is the encoding/json implementation that ParseObject falls
// back to for input the fast path does not take. It defines the results and
// the error text.
func parseObjectSlow(raw []byte) (Object, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("JSON value is not an object")
	}
	var obj Object
	// index maps a key to its slot in obj so wide objects parse in O(n).
	index := map[string]int{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		if i, ok := index[key]; ok {
			obj[i].Value = value
			continue
		}
		index[key] = len(obj)
		obj = append(obj, Field{Key: key, Value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after JSON object")
	}
	return obj, nil
}

// Get returns the raw value stored under key.
func (o Object) Get(key string) (json.RawMessage, bool) {
	for _, f := range o {
		if f.Key == key {
			return f.Value, true
		}
	}
	return nil, false
}

// Has reports whether key is present, even with a null value.
func (o Object) Has(key string) bool {
	_, ok := o.Get(key)
	return ok
}

// SetRaw stores raw under key. An existing key keeps its position.
func (o *Object) SetRaw(key string, raw json.RawMessage) {
	for i := range *o {
		if (*o)[i].Key == key {
			(*o)[i].Value = raw
			return
		}
	}
	*o = append(*o, Field{Key: key, Value: raw})
}

// Set marshals v and stores it under key. An existing key keeps its
// position.
func (o *Object) Set(key string, v any) {
	o.SetRaw(key, Marshal(v))
}

// Delete removes key when present.
func (o *Object) Delete(key string) {
	for i := range *o {
		if (*o)[i].Key == key {
			*o = append((*o)[:i], (*o)[i+1:]...)
			return
		}
	}
}

// DropParams removes deployment-configured request keys from a provider body.
// It is intentionally applied after extra_body and protocol transforms so a
// deployment cannot reintroduce a key it asked to drop.
func DropParams(body *Object, target Target) {
	if len(target.DropParams) == 0 {
		return
	}
	out := (*body)[:0]
	for _, f := range *body {
		if !target.DropParams[f.Key] {
			out = append(out, f)
		}
	}
	*body = out
}

// MarshalJSON writes the members in order.
func (o Object) MarshalJSON() ([]byte, error) {
	size := 2
	for _, f := range o {
		size += len(f.Key) + len(f.Value) + 4
	}
	buf := make([]byte, 0, size)
	buf = append(buf, '{')
	for i, f := range o {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendQuoted(buf, f.Key)
		buf = append(buf, ':')
		if len(f.Value) == 0 {
			buf = append(buf, "null"...)
		} else {
			buf = append(buf, f.Value...)
		}
	}
	buf = append(buf, '}')
	return buf, nil
}

// Marshal encodes v as compact JSON without HTML escaping. Values that
// cannot be encoded (channels, functions) never occur in this package's
// callers; Marshal panics on them to surface the programming error.
func Marshal(v any) json.RawMessage {
	// The scalars the adapters build bodies from skip the reflection-based
	// encoder, whose Encoder and buffer cost several allocations a call.
	switch x := v.(type) {
	case string:
		if plainString(x) {
			return appendQuoted(make([]byte, 0, len(x)+2), x)
		}
	case int:
		return strconv.AppendInt(nil, int64(x), 10)
	case int64:
		return strconv.AppendInt(nil, x, 10)
	case bool:
		if x {
			return json.RawMessage("true")
		}
		return json.RawMessage("false")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(fmt.Sprintf("openaicompat: cannot encode %T: %v", v, err))
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// IsNull reports whether raw is missing or the JSON literal null.
func IsNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

// Truthy reports whether raw is a non-empty value: null, false, 0, "", []
// and {} are false; everything else is true.
func Truthy(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case 'n', 'f':
		return false
	case 't':
		return true
	case '"':
		return len(raw) > 2
	case '[', '{':
		var v any
		if json.Unmarshal(raw, &v) != nil {
			return false
		}
		switch x := v.(type) {
		case []any:
			return len(x) > 0
		case map[string]any:
			return len(x) > 0
		}
		return false
	default:
		var f float64
		if json.Unmarshal(raw, &f) != nil {
			return true
		}
		return f != 0
	}
}

// String returns raw as a Go string when it is a JSON string.
func String(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	if s, ok := stringFast(raw); ok {
		return s, true
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// Number returns raw as a float64 when it is a JSON number.
func Number(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	if f, ok := numberFast(raw); ok {
		return f, true
	}
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		return 0, false
	}
	return f, true
}

// Kind returns the JSON type of raw: "null", "bool", "number", "string",
// "array", "object", or "" when raw is empty.
func Kind(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	switch raw[0] {
	case 'n':
		return "null"
	case 't', 'f':
		return "bool"
	case '"':
		return "string"
	case '[':
		return "array"
	case '{':
		return "object"
	}
	return "number"
}

// Array splits a JSON array into its raw elements. It returns nil, false
// when raw is not an array.
func Array(raw json.RawMessage) ([]json.RawMessage, bool) {
	if Kind(raw) != "array" {
		return nil, false
	}
	if items, ok := arrayFast(raw); ok {
		return items, true
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	return items, true
}

// Members returns raw as an ordered Object when it is a JSON object.
func Members(raw json.RawMessage) (Object, bool) {
	if Kind(raw) != "object" {
		return nil, false
	}
	obj, err := ParseObject(raw)
	if err != nil {
		return nil, false
	}
	return obj, true
}

// ArrayLen returns the number of elements of a JSON array without splitting
// or copying it. It returns 0, false when raw is not an array.
func ArrayLen(raw json.RawMessage) (int, bool) {
	if Kind(raw) != "array" {
		return 0, false
	}
	if n, ok := arrayLenFast(raw); ok {
		return n, true
	}
	items, ok := Array(raw)
	return len(items), ok
}

// GetString returns the string stored under key, or "" when the key is
// missing or not a string.
func (o Object) GetString(key string) string {
	raw, _ := o.Get(key)
	s, _ := String(raw)
	return s
}
