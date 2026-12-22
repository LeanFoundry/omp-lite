package agent

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// The transcript schema admits every content part a session stores.
func TestTranscriptSchemaListsEveryContentPart(t *testing.T) {
	raw, err := os.ReadFile("../../protocol/transcript.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs struct {
			ContentPart struct {
				Properties struct {
					Type struct{ Enum []string }
				}
			}
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	enum := schema.Defs.ContentPart.Properties.Type.Enum
	for _, kind := range []string{"text", "thinking", "redacted_thinking", "image", "tool_call", "tool_result"} {
		if !slices.Contains(enum, kind) {
			t.Errorf("contentPart type %q is not in %v", kind, enum)
		}
	}
}
