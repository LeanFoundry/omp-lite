package tools

import (
	"strings"
	"testing"
)

func TestParseOutputSchemaRefusesWhatItCannotCheck(t *testing.T) {
	for schema, want := range map[string]string{
		`{`:     "invalid JSON",
		`{} {}`: "trailing data",
		`[1]`:   "must be a JSON object",
		`{}`:    "does not constrain",
		`{"title":"x","$defs":{"a":{"type":"string"}}}`: "does not constrain",
		`{"type":"int32"}`: "schema.type: invalid value",
		`{"properties":{"a":{"patternProperties":{}}}}`:           "schema.properties.a.patternProperties: unsupported keyword",
		`{"optionalProperties":{"a":{"type":"string"}}}`:          "unsupported keyword",
		`{"items":[{"type":"string"}]}`:                           "schema.items: a schema must be",
		`{"pattern":"(?=a)"}`:                                     "schema.pattern:",
		`{"minLength":-1}`:                                        "schema.minLength: invalid value",
		`{"exclusiveMinimum":true}`:                               "schema.exclusiveMinimum: invalid value",
		`{"multipleOf":0}`:                                        "schema.multipleOf: invalid value",
		`{"anyOf":[]}`:                                            "schema.anyOf: invalid value",
		`{"required":[1]}`:                                        "schema.required: invalid value",
		`{"$ref":"#/$defs/nope"}`:                                 "names no entry",
		`{"$ref":"#"}`:                                            "names no entry",
		`{"$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/a"}}}`: "refers to itself",
		`{"$ref":"#/$defs/a","$defs":{"a":{"allOf":[{"$ref":"#/$defs/b"}]},"b":{"not":{"$ref":"#/$defs/a"}}}}`: "refers to itself",
	} {
		if _, err := ParseOutputSchema([]byte(schema)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want %q", schema, err, want)
		}
	}
}

func TestOutputSchemaValidate(t *testing.T) {
	const tree = `{"$ref":"#/$defs/n~1ode","$defs":{"n/ode":{"type":"object","properties":{"v":{"type":"integer"},"kids":{"type":"array","items":{"$ref":"#/$defs/n~1ode"}}},"required":["v"]}}}`
	for _, tc := range []struct{ schema, value, want string }{
		{`{"type":["object","null"]}`, `null`, ""},
		{`{"type":"object"}`, `[]`, "data: expected object, got array"},
		{`{"type":"integer"}`, `2.0`, ""},
		{`{"type":"integer"}`, `2.5`, "expected integer"},
		{`{"enum":["a",1]}`, `1.0`, ""},
		{`{"enum":["a",1]}`, `"b"`, `must be one of ["a",1]`},
		{`{"const":{"a":[1]}}`, `{"a":[1]}`, ""},
		{`{"const":1}`, `2`, "must be 1"},
		{`{"required":["a"],"properties":{"a":{"type":"null"}}}`, `{"a":null}`, ""},
		{`{"required":["a"]}`, `{}`, `missing required property "a"`},
		{`{"properties":{"a":{}},"additionalProperties":false}`, `{"a":1,"b":2}`, `unknown property "b"`},
		{`{"properties":{"a":{}},"additionalProperties":{"type":"string"}}`, `{"a":1,"b":2}`, "data.b: expected string"},
		{`{"properties":{"a":false}}`, `{"a":1}`, "data.a: no value is allowed"},
		{`{"minProperties":1}`, `{}`, "at least this many properties: 1"},
		{`{"maxProperties":1}`, `{"a":1,"b":1}`, "at most this many properties: 1"},
		{`{"minItems":1}`, `[]`, "at least this many items: 1"},
		{`{"maxItems":1}`, `[1,2]`, "at most this many items: 1"},
		{`{"uniqueItems":true}`, `[1,2,1.0]`, "item 2 repeats"},
		{`{"items":{"type":"string"}}`, `["a",1]`, "data[1]: expected string"},
		{`{"minLength":2}`, `"é"`, "at least this many characters: 2"},
		{`{"maxLength":1}`, `"é"`, ""},
		{`{"pattern":"^a+$"}`, `"ab"`, "must match the pattern"},
		{`{"minimum":1}`, `0`, "at least 1"},
		{`{"maximum":1}`, `2`, "at most 1"},
		{`{"exclusiveMinimum":1}`, `1`, "greater than 1"},
		{`{"exclusiveMaximum":1}`, `1`, "less than 1"},
		{`{"multipleOf":0.1}`, `0.3`, ""},
		{`{"multipleOf":2}`, `3`, "multiple of 2"},
		{`{"anyOf":[{"type":"string"},{"type":"null"}]}`, `1`, "option 1: data: expected string, got number; option 2:"},
		{`{"oneOf":[{"type":"number"},{"minimum":1}]}`, `2`, "matches 2 oneOf options"},
		{`{"allOf":[{"minimum":1},{"maximum":3}]}`, `4`, "at most 3"},
		{`{"not":{"type":"null"}}`, `null`, "under not"},
		{tree, `{"v":1,"kids":[{"v":2,"kids":[]}]}`, ""},
		{tree, `{"v":1,"kids":[{"v":"x"}]}`, "data.kids[0].v: expected integer"},
	} {
		s, err := ParseOutputSchema([]byte(tc.schema))
		if err != nil {
			t.Errorf("%s: %v", tc.schema, err)
			continue
		}
		got := strings.Join(s.Validate([]byte(tc.value)), "; ")
		if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
			t.Errorf("%s on %s: %q, want %q", tc.schema, tc.value, got, tc.want)
		}
	}
}

// The definitions a $ref names move to the root of the yield arguments, and
// properties keep the author's order.
func TestYieldToolSchemaKeepsReferencesAndOrder(t *testing.T) {
	s, err := ParseOutputSchema([]byte(`{"$schema":"x","type":"object","properties":{"z":{"$ref":"#/$defs/s"},"a":{"type":"string"}},"$defs":{"s":{"type":"string"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	tool, err := NewYieldTool(s, false)
	if err != nil {
		t.Fatal(err)
	}
	got := tool.Tool().Schema
	if !strings.HasPrefix(got, `{"$defs":{"s":{"type":"string"}},`) || !strings.Contains(got, `"data":{"properties":{"z":{"$ref":"#/$defs/s"},"a":{"type":"string"}},"type":"object"}`) {
		t.Fatalf("schema = %s", got)
	}
}
