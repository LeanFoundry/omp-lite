package server

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/router"
)

// maxMetadataBytes bounds the x-mg-metadata header.
const maxMetadataBytes = 16 << 10

// readControls reads what the client attaches to the request besides the
// body fields the provider sees: tags (body metadata.tags and x-mg-tags),
// the x-mg-metadata object, the session marker and the per-request
// timeouts. Tags and metadata are attribution only; they never reject a
// request. A malformed x-mg-metadata or timeout is a client error.
func (c *Call) readControls() *Rejection {
	md, _ := c.Obj["metadata"].(map[string]any)
	if list, ok := md["tags"].([]any); ok {
		for _, item := range list {
			if tag, ok := item.(string); ok {
				c.tags = mergeTags(c.tags, []string{tag})
			}
		}
	}
	for _, line := range c.R.Header.Values("x-mg-tags") {
		for _, tag := range strings.Split(line, ",") {
			if tag = strings.TrimSpace(tag); tag != "" {
				c.tags = mergeTags(c.tags, []string{tag})
			}
		}
	}
	if raw := strings.TrimSpace(c.R.Header.Get("x-mg-metadata")); raw != "" {
		if len(raw) > maxMetadataBytes {
			return InvalidParam("x-mg-metadata", "x-mg-metadata is larger than 16 KiB")
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil || obj == nil {
			return InvalidParam("x-mg-metadata", "x-mg-metadata must be a JSON object")
		}
		c.metadata = obj
	}
	c.readSession()
	c.timeouts = router.TimeoutInput{
		Stream: c.Stream, Timeout: c.Obj["timeout"],
		RequestTimeout: c.Obj["request_timeout"], StreamTimeout: c.Obj["stream_timeout"],
	}
	if err := router.ValidateClientTimeouts(c.timeouts); err != nil {
		return InvalidInput(err.Error())
	}
	return nil
}

// mergeTags appends the tags of add that dst does not hold yet, keeping order.
func mergeTags(dst, add []string) []string {
	for _, tag := range add {
		if !slices.Contains(dst, tag) {
			dst = append(dst, tag)
		}
	}
	return dst
}
