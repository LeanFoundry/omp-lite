package openaicompat

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
)

// NewMessageID returns "msg_" plus a random UUID version 4 in its dashed
// form.
func NewMessageID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("msg_%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// F builds a Field from a Go value.
func F(key string, v any) Field {
	return Field{Key: key, Value: Marshal(v)}
}

// FRaw builds a Field from raw JSON.
func FRaw(key string, raw json.RawMessage) Field {
	return Field{Key: key, Value: raw}
}
