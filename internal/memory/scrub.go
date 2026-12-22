package memory

import (
	"regexp"
	"slices"
	"strings"
)

// secretPattern pairs a compiled detector with the human name used in the
// refusal message. The patterns are deliberately narrow: they cover credential
// shapes that are unambiguous (prefixed provider keys, bearer headers, private
// key blocks) and key=value assignments with a long value, not every long
// token, so ordinary technical notes still retain.
type secretPattern struct {
	name string
	re   *regexp.Regexp
	code *regexp.Regexp // a match of re that code matches too is source code, not a secret
}

// codeAssignment matches an assignment whose unquoted value is a call, an index
// or a member access of plain words. The group is the name before the bracket.
var codeAssignment = regexp.MustCompile(`[:=]\s*["']?(?:([\w.]*)[(\[]|[A-Za-z_]+(?:\.[A-Za-z_]+)+)$`)

func (p secretPattern) isSecret(match string) bool {
	if p.code == nil {
		return true
	}
	code := p.code.FindStringSubmatch(match)
	// An undotted name with a digit is more likely a password holding a bracket.
	return code == nil || strings.ContainsAny(code[1], "0123456789") && !strings.Contains(code[1], ".")
}

func (p secretPattern) found(text string) bool {
	if p.code == nil {
		return p.re.MatchString(text)
	}
	return slices.ContainsFunc(p.re.FindAllString(text, -1), p.isSecret)
}

var secretPatterns = []secretPattern{
	{name: "private-key-block", re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)},
	{name: "private-key", re: regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)},
	{name: "openai-key", re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`)},
	{name: "stripe-key", re: regexp.MustCompile(`\b(?:sk|rk|pk)_(?:live|test)_[A-Za-z0-9]{16,}`)},
	{name: "github-token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}`)},
	{name: "github-pat", re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`)},
	{name: "gitlab-token", re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`)},
	{name: "aws-access-key", re: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{name: "google-api-key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`)},
	{name: "slack-token", re: regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`)},
	{name: "npm-token", re: regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}`)},
	{name: "pypi-token", re: regexp.MustCompile(`\bpypi-[A-Za-z0-9_-]{30,}`)},
	{name: "huggingface-token", re: regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`)},
	{name: "digitalocean-token", re: regexp.MustCompile(`\b(?:dop|doo)_v1_[a-f0-9]{32,}`)},
	{name: "jwt", re: regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)},
	{name: "bearer-token", re: regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{16,}`)},
	// The keyword may end a longer name (DB_PASSWORD) and be quoted, as in JSON.
	{name: "key-assignment", code: codeAssignment, re: regexp.MustCompile(`(?i)\b[a-z0-9_]*?(?:api[_-]?key|apikey|secret(?:[_-]access)?[_-]key|secret|token|password|passwd|_pass)\b["']?\s*[:=]\s*(?:["'][^"'\n]{12,}["']|["']?[A-Za-z0-9._~+/=-]{12,}[(\[]?)`)},
	{name: "url-credentials", re: regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^/\s:@]{1,64}:[^/\s@]{1,64}@`)},
}

// DetectSecret reports whether text contains credential material and names the
// first pattern that matched. It never returns the match itself, so a caller
// can safely put the name in an error.
func DetectSecret(text string) (kind string, found bool) {
	for _, pattern := range secretPatterns {
		if pattern.found(text) {
			return pattern.name, true
		}
	}
	return "", false
}

// RedactSecrets replaces every credential-looking match with "[REDACTED]".
// Recall applies it to stored rows as defense in depth; Retain refuses them.
func RedactSecrets(text string) string {
	for _, pattern := range secretPatterns {
		if pattern.found(text) {
			text = pattern.re.ReplaceAllStringFunc(text, func(match string) string {
				if pattern.isSecret(match) {
					return "[REDACTED]"
				}
				return match
			})
		}
	}
	return text
}
