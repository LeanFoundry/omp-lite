package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
)

// OutputSchema is the JSON Schema of an --output-schema run. Unlike Validate,
// which skips keywords it does not know, it accepts only what it can check.
type OutputSchema struct {
	root     map[string]any
	patterns map[string]*regexp.Regexp
	// data is the schema as the model sees it, in the author's key order,
	// without the definitions, which move to the root of the yield arguments.
	data json.RawMessage
	defs map[string]json.RawMessage
}

// schemaKeywords maps each supported keyword to the kind of its value; "note"
// marks an annotation, which constrains nothing.
var schemaKeywords = map[string]string{
	"type": "type", "enum": "list", "const": "any",
	"properties": "schemaMap", "required": "names", "additionalProperties": "schema",
	"minProperties": "count", "maxProperties": "count",
	"items": "schema", "minItems": "count", "maxItems": "count", "uniqueItems": "bool",
	"minLength": "count", "maxLength": "count", "pattern": "pattern",
	"minimum": "number", "maximum": "number", "exclusiveMinimum": "number", "exclusiveMaximum": "number", "multipleOf": "positive",
	"anyOf": "schemas", "oneOf": "schemas", "allOf": "schemas", "not": "schema", "$ref": "ref",
	"$defs": "defs", "definitions": "defs",
	"title": "note", "description": "note", "default": "note", "examples": "note", "format": "note",
	"deprecated": "note", "readOnly": "note", "writeOnly": "note", "$schema": "note", "$id": "note", "$comment": "note",
}

var schemaTypes = []string{"object", "array", "string", "number", "integer", "boolean", "null"}

// ParseOutputSchema reads a JSON Schema and refuses one that cannot be fully
// checked or that constrains nothing.
func ParseOutputSchema(text []byte) (*OutputSchema, error) {
	v, err := decodeJSON(text)
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("invalid output schema: it must be a JSON object")
	}
	s := &OutputSchema{root: root, patterns: map[string]*regexp.Regexp{}, defs: map[string]json.RawMessage{}}
	if err := s.check(root, "schema"); err != nil {
		return nil, fmt.Errorf("invalid output schema: %w", err)
	}
	if !slices.ContainsFunc(sortedKeys(root), func(key string) bool {
		return schemaKeywords[key] != "note" && schemaKeywords[key] != "defs"
	}) {
		return nil, errors.New("the schema does not constrain the result")
	}
	if err := s.checkCycles(); err != nil {
		return nil, fmt.Errorf("invalid output schema: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(text, &raw); err != nil {
		return nil, err
	}
	for _, key := range []string{"$defs", "definitions"} {
		if defs, ok := raw[key]; ok {
			s.defs[key] = defs
			delete(raw, key)
		}
	}
	delete(raw, "$schema")
	delete(raw, "$id")
	s.data, err = json.Marshal(raw)
	return s, err
}

func decodeJSON(text []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return v, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// check verifies every keyword of schema and its subschemas.
func (s *OutputSchema) check(schema any, path string) error {
	if _, ok := schema.(bool); ok {
		return nil
	}
	m, ok := schema.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: a schema must be an object or a boolean", path)
	}
	for _, key := range sortedKeys(m) {
		at, value := path+"."+key, m[key]
		number, isNumber := numberKeyword(m, key)
		list, isList := value.([]any)
		var ok bool
		switch schemaKeywords[key] {
		case "note", "any":
			ok = true
		case "bool":
			_, ok = value.(bool)
		case "number":
			ok = isNumber
		case "positive":
			ok = isNumber && number > 0
		case "count":
			ok = isNumber && number >= 0 && number == math.Trunc(number)
		case "list":
			ok = isList && len(list) > 0
		case "names":
			ok = isList && !slices.ContainsFunc(list, func(v any) bool { _, isString := v.(string); return !isString })
		case "type":
			if !isList {
				list = []any{value}
			}
			ok = len(list) > 0 && !slices.ContainsFunc(list, func(v any) bool {
				name, _ := v.(string)
				return !slices.Contains(schemaTypes, name)
			})
		case "pattern":
			var pattern string
			if pattern, ok = value.(string); ok {
				re, err := regexp.Compile(pattern)
				if err != nil {
					return fmt.Errorf("%s: %w", at, err)
				}
				s.patterns[pattern] = re
			}
		case "ref":
			var ref string
			if ref, ok = value.(string); ok {
				if _, found := s.resolve(ref); !found {
					return fmt.Errorf("%s: %q names no entry of the root $defs or definitions", at, ref)
				}
			}
		case "schema":
			if err := s.check(value, at); err != nil {
				return err
			}
			ok = true
		case "schemas":
			for i, sub := range list {
				if err := s.check(sub, fmt.Sprintf("%s[%d]", at, i)); err != nil {
					return err
				}
			}
			ok = len(list) > 0
		case "schemaMap", "defs":
			var subs map[string]any
			subs, ok = value.(map[string]any)
			for _, name := range sortedKeys(subs) {
				if err := s.check(subs[name], at+"."+name); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("%s: unsupported keyword", at)
		}
		if !ok {
			return fmt.Errorf("%s: invalid value", at)
		}
	}
	return nil
}

// resolve finds the definition a "#/$defs/name" or "#/definitions/name"
// reference names.
func (s *OutputSchema) resolve(ref string) (any, bool) {
	parts := strings.Split(ref, "/")
	if len(parts) != 3 || parts[0] != "#" || parts[1] != "$defs" && parts[1] != "definitions" {
		return nil, false
	}
	defs, _ := s.root[parts[1]].(map[string]any)
	schema, ok := defs[strings.NewReplacer("~1", "/", "~0", "~").Replace(parts[2])]
	return schema, ok
}

// checkCycles refuses a reference that leads back to itself without going
// into a property or an item, which no value could ever satisfy or fail.
func (s *OutputSchema) checkCycles() error {
	done := map[string]bool{}
	var walk func(schema any, active []string) error
	walk = func(schema any, active []string) error {
		m, ok := schema.(map[string]any)
		if !ok {
			return nil
		}
		if ref, ok := m["$ref"].(string); ok && !done[ref] {
			if slices.Contains(active, ref) {
				return fmt.Errorf("%q refers to itself", ref)
			}
			target, _ := s.resolve(ref)
			if err := walk(target, append(active, ref)); err != nil {
				return err
			}
			done[ref] = true
		}
		subs := []any{m["not"]}
		for _, key := range []string{"allOf", "anyOf", "oneOf"} {
			list, _ := m[key].([]any)
			subs = append(subs, list...)
		}
		for _, sub := range subs {
			if err := walk(sub, active); err != nil {
				return err
			}
		}
		return nil
	}
	for _, key := range []string{"$defs", "definitions"} {
		defs, _ := s.root[key].(map[string]any)
		for _, name := range sortedKeys(defs) {
			escaped := strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
			if err := walk(map[string]any{"$ref": "#/" + key + "/" + escaped}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// Validate returns what is wrong with a JSON value, or nil when it matches.
func (s *OutputSchema) Validate(value []byte) []string {
	v, err := decodeJSON(value)
	if err != nil {
		return []string{"invalid JSON: " + err.Error()}
	}
	return s.issues(s.root, v, "data")
}

func (s *OutputSchema) issues(schema, v any, path string) []string {
	m, ok := schema.(map[string]any)
	if !ok {
		if schema == false {
			return []string{path + ": no value is allowed here"}
		}
		return nil
	}
	var out []string
	fail := func(format string, args ...any) { out = append(out, path+": "+fmt.Sprintf(format, args...)) }
	limit := func(key string, breaks func(limit float64) bool, what string) {
		if n, ok := numberKeyword(m, key); ok && breaks(n) {
			fail("%s %s", what, formatNumber(n))
		}
	}
	if types, ok := m["type"]; ok && !matchesType(types, v) {
		return []string{fmt.Sprintf("%s: expected %s, got %s", path, typeName(types), kindOf(v))}
	}
	if enum, ok := m["enum"].([]any); ok && !slices.ContainsFunc(enum, func(c any) bool { return jsonEqual(c, v) }) {
		allowed, _ := json.Marshal(enum)
		fail("must be one of %s", allowed)
	}
	if want, ok := m["const"]; ok && !jsonEqual(want, v) {
		text, _ := json.Marshal(want)
		fail("must be %s", text)
	}

	switch value := v.(type) {
	case map[string]any:
		required, _ := m["required"].([]any)
		for _, name := range required {
			if _, present := value[name.(string)]; !present {
				fail("missing required property %q", name)
			}
		}
		properties, _ := m["properties"].(map[string]any)
		additional, closed := m["additionalProperties"]
		for _, key := range sortedKeys(value) {
			if sub, known := properties[key]; known {
				out = append(out, s.issues(sub, value[key], path+"."+key)...)
			} else if additional == false {
				fail("unknown property %q", key)
			} else if closed {
				out = append(out, s.issues(additional, value[key], path+"."+key)...)
			}
		}
		n := float64(len(value))
		limit("minProperties", func(l float64) bool { return n < l }, "needs at least this many properties:")
		limit("maxProperties", func(l float64) bool { return n > l }, "allows at most this many properties:")
	case []any:
		n := float64(len(value))
		limit("minItems", func(l float64) bool { return n < l }, "needs at least this many items:")
		limit("maxItems", func(l float64) bool { return n > l }, "allows at most this many items:")
		if m["uniqueItems"] == true {
			for i, item := range value {
				if slices.ContainsFunc(value[:i], func(earlier any) bool { return jsonEqual(earlier, item) }) {
					fail("item %d repeats an earlier one", i)
				}
			}
		}
		if items, ok := m["items"]; ok {
			for i, item := range value {
				out = append(out, s.issues(items, item, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	case string:
		n := float64(len([]rune(value)))
		limit("minLength", func(l float64) bool { return n < l }, "needs at least this many characters:")
		limit("maxLength", func(l float64) bool { return n > l }, "allows at most this many characters:")
		if pattern, ok := m["pattern"].(string); ok && !s.patterns[pattern].MatchString(value) {
			fail("must match the pattern %s", pattern)
		}
	case json.Number:
		f, err := value.Float64()
		if err != nil {
			fail("the number is out of range")
			break
		}
		limit("minimum", func(l float64) bool { return f < l }, "must be at least")
		limit("maximum", func(l float64) bool { return f > l }, "must be at most")
		limit("exclusiveMinimum", func(l float64) bool { return f <= l }, "must be greater than")
		limit("exclusiveMaximum", func(l float64) bool { return f >= l }, "must be less than")
		limit("multipleOf", func(l float64) bool {
			q := f / l // 0.3/0.1 is not a whole number in binary
			return math.Abs(q-math.Round(q)) > 1e-9*math.Max(1, math.Abs(q))
		}, "must be a multiple of")
	}

	if ref, ok := m["$ref"].(string); ok {
		target, _ := s.resolve(ref)
		out = append(out, s.issues(target, v, path)...)
	}
	all, _ := m["allOf"].([]any)
	for _, sub := range all {
		out = append(out, s.issues(sub, v, path)...)
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		subs, ok := m[key].([]any)
		if !ok {
			continue
		}
		matches := 0
		var reasons []string
		for i, sub := range subs {
			if found := s.issues(sub, v, path); len(found) == 0 {
				matches++
			} else {
				reasons = append(reasons, fmt.Sprintf("option %d: %s", i+1, found[0]))
			}
		}
		if matches == 0 {
			fail("matches no %s option (%s)", key, strings.Join(reasons, "; "))
		} else if key == "oneOf" && matches > 1 {
			fail("matches %d oneOf options, must match exactly one", matches)
		}
	}
	if not, ok := m["not"]; ok && len(s.issues(not, v, path)) == 0 {
		fail("matches the schema under not")
	}
	return out
}
