// Package prompts holds the static Markdown assets the native agent sends to
// models. Prompt text lives in .md files, never in Go string literals.
package prompts

import _ "embed"

//go:embed system.md
var systemPrompt string

// System returns the static native system prompt.
func System() string { return systemPrompt }
