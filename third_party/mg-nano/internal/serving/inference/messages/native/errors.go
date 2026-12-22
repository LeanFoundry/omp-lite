package native

import "strings"

// isInvalidThinkingSignature reports whether a provider 400 body complains
// about an invalid thinking block signature, which a retry without thinking
// blocks resolves.
func isInvalidThinkingSignature(text string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "invalid") && strings.Contains(lower, "signature") &&
		strings.Contains(lower, "thinking") && strings.Contains(lower, "block") {
		return true
	}
	return strings.Contains(lower, "thinking") && strings.Contains(lower, "signature") &&
		strings.Contains(lower, "input should be a valid string")
}
