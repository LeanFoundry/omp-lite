package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Validate checks value against a subset of JSON Schema: type (object/array/string/number/integer/boolean/null),
// required, properties, items, enum, additionalProperties, minimum/maximum,
// minLength/maxLength, minItems/maxItems. Unknown keywords are ignored.
func Validate(schema, value []byte) error {
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	var spec any
	if err := dec.Decode(&spec); err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	dec = json.NewDecoder(bytes.NewReader(value))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("invalid JSON value: %w", err)
	}
	if dec.More() {
		return fmt.Errorf("invalid JSON value: trailing data")
	}
	return validateValue(spec, v, "args")
}

// dropOptionalNulls removes each null that the schema rejects in a property it
// does not require, as omp does: models fill unused fields with null. Anything
// else is returned as it came, for Validate to report.
func dropOptionalNulls(schema, value []byte) []byte {
	var spec, v any
	for _, one := range []struct {
		data []byte
		into *any
	}{{schema, &spec}, {value, &v}} {
		dec := json.NewDecoder(bytes.NewReader(one.data))
		dec.UseNumber()
		if dec.Decode(one.into) != nil {
			return value
		}
	}
	if !dropNulls(spec, v) {
		return value
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false) // approval prompts show these arguments
	if enc.Encode(v) != nil {
		return value
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// dropNulls deletes those nulls from v in place and reports whether any went.
func dropNulls(spec, v any) bool {
	m, ok := spec.(map[string]any)
	if !ok {
		return false
	}
	dropped := false
	switch value := v.(type) {
	case map[string]any:
		properties, _ := m["properties"].(map[string]any)
		required, _ := m["required"].([]any)
		for key, sub := range properties {
			child, present := value[key]
			switch {
			case !present:
			case child != nil:
				dropped = dropNulls(sub, child) || dropped
			case !slices.Contains(required, any(key)) && validateValue(sub, nil, "") != nil:
				delete(value, key)
				dropped = true
			}
		}
	case []any:
		for _, child := range value {
			dropped = dropNulls(m["items"], child) || dropped
		}
	}
	return dropped
}

func validateValue(spec, v any, path string) error {
	m, ok := spec.(map[string]any)
	if !ok {
		return nil // boolean schemas and non-object schemas are ignored
	}
	if types, ok := m["type"]; ok && !matchesType(types, v) {
		return fmt.Errorf("%s: expected %s, got %s", path, typeName(types), kindOf(v))
	}
	if enum, ok := m["enum"].([]any); ok {
		found := false
		for _, candidate := range enum {
			if jsonEqual(candidate, v) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s: value is not one of the allowed values", path)
		}
	}

	switch value := v.(type) {
	case map[string]any:
		if required, ok := m["required"].([]any); ok {
			for _, name := range required {
				key, _ := name.(string)
				if _, present := value[key]; !present {
					return fmt.Errorf("%s.%s: required property is missing", path, key)
				}
			}
		}
		properties, _ := m["properties"].(map[string]any)
		for key, sub := range properties {
			if child, present := value[key]; present {
				if err := validateValue(sub, child, path+"."+key); err != nil {
					return err
				}
			}
		}
		if additional, ok := m["additionalProperties"]; ok {
			switch extra := additional.(type) {
			case bool:
				if !extra {
					for key := range value {
						if _, known := properties[key]; !known {
							return fmt.Errorf("%s.%s: unknown property", path, key)
						}
					}
				}
			case map[string]any:
				for key, child := range value {
					if _, known := properties[key]; known {
						continue
					}
					if err := validateValue(extra, child, path+"."+key); err != nil {
						return err
					}
				}
			}
		}
	case []any:
		if min, ok := numberKeyword(m, "minItems"); ok && float64(len(value)) < min {
			return fmt.Errorf("%s: array has %d items, minimum %s", path, len(value), formatNumber(min))
		}
		if max, ok := numberKeyword(m, "maxItems"); ok && float64(len(value)) > max {
			return fmt.Errorf("%s: array has %d items, maximum %s", path, len(value), formatNumber(max))
		}
		if items, ok := m["items"].(map[string]any); ok {
			for i, child := range value {
				if err := validateValue(items, child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	case string:
		if min, ok := numberKeyword(m, "minLength"); ok && float64(len([]rune(value))) < min {
			return fmt.Errorf("%s: string is shorter than %s characters", path, formatNumber(min))
		}
		if max, ok := numberKeyword(m, "maxLength"); ok && float64(len([]rune(value))) > max {
			return fmt.Errorf("%s: string is longer than %s characters", path, formatNumber(max))
		}
	case json.Number:
		f, err := value.Float64()
		if err != nil {
			return fmt.Errorf("%s: invalid number", path)
		}
		if min, ok := numberKeyword(m, "minimum"); ok && f < min {
			return fmt.Errorf("%s: %s is less than the minimum %s", path, value, formatNumber(min))
		}
		if max, ok := numberKeyword(m, "maximum"); ok && f > max {
			return fmt.Errorf("%s: %s is greater than the maximum %s", path, value, formatNumber(max))
		}
	}
	return nil
}

func matchesType(types any, v any) bool {
	switch t := types.(type) {
	case string:
		return matchesSingleType(t, v)
	case []any:
		for _, entry := range t {
			if name, ok := entry.(string); ok && matchesSingleType(name, v) {
				return true
			}
		}
		return false
	}
	return true
}

func matchesSingleType(name string, v any) bool {
	switch name {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if _, err := n.Int64(); err == nil {
			return true
		}
		f, err := n.Float64()
		return err == nil && !math.IsInf(f, 0) && f == math.Trunc(f)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	}
	return true
}

func typeName(types any) string {
	switch t := types.(type) {
	case string:
		return t
	case []any:
		names := make([]string, 0, len(t))
		for _, entry := range t {
			if name, ok := entry.(string); ok {
				names = append(names, name)
			}
		}
		return strings.Join(names, " or ")
	}
	return "value"
}

func kindOf(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case nil:
		return "null"
	}
	return "value"
}

func jsonEqual(a, b any) bool {
	an, aok := a.(json.Number)
	bn, bok := b.(json.Number)
	if aok && bok {
		af, _ := an.Float64()
		bf, _ := bn.Float64()
		return af == bf
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for key, value := range av {
			other, present := bv[key]
			if !present || !jsonEqual(value, other) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	}
	return fmt.Sprintf("%T:%v", a, a) == fmt.Sprintf("%T:%v", b, b)
}

func numberKeyword(m map[string]any, key string) (float64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	switch n := raw.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	}
	return 0, false
}

func formatNumber(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}
