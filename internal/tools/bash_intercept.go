package tools

import (
	"regexp"
	"strings"

	"omp-lite/internal/config"
)

// defaultBashInterceptRules mirror omp's bashInterceptor defaults that Go's
// regexp can express, plus ls and sed -n. grep, rg, ag and ack stay allowed
// because omp-lite ships an rg helper for shell searches.
var defaultBashInterceptRules = []config.BashInterceptRule{
	{
		Pattern: `^(?:head|tail|less|more)\s+|^cat(?:\s+[^\s<>]+)+$`,
		Tool:    "read",
		Message: "Use the `read` tool instead of cat/head/tail. It provides better context and handles binary files.",
	},
	{
		Pattern: `^ls(?:\s|$)`,
		Tool:    "read",
		Message: "Use the `read` tool on the directory, or `glob`, instead of ls.",
	},
	{
		Pattern: `^sed\s+(?:-[a-zA-Z]*n[a-zA-Z]*|--quiet|--silent)\s`,
		Tool:    "read",
		Message: "Use the `read` tool with a line range instead of sed -n.",
	},
	{
		Pattern: `^(?:find|fd|locate)\s+.*(?:-name|-iname|-type|--type|-glob)`,
		Tool:    "glob",
		Message: "Use the `glob` tool instead of find/fd. It respects .gitignore and is faster for glob patterns.",
	},
	{
		Pattern: `^sed\s+(?:-[a-zA-Z]*i|--in-place)`,
		Tool:    "edit",
		Message: "Use the `edit` tool instead of sed -i. It provides diff preview and fuzzy matching.",
	},
	{
		Pattern: `^awk\s+.*-i\s+inplace`,
		Tool:    "edit",
		Message: "Use the `edit` tool instead of awk -i inplace. It provides diff preview and fuzzy matching.",
	},
}

type bashInterceptRule struct {
	re      *regexp.Regexp
	tool    string
	message string
}

// compileBashInterceptRules returns the configured rules followed by the
// defaults, keeping only rules whose suggested tool is available.
func compileBashInterceptRules(cfg config.BashInterceptorConfig, available func(string) bool) []bashInterceptRule {
	if !cfg.Enabled {
		return nil
	}
	var rules []bashInterceptRule
	for _, rule := range append(append([]config.BashInterceptRule{}, cfg.Patterns...), defaultBashInterceptRules...) {
		if !available(rule.Tool) {
			continue
		}
		flags := ""
		for _, f := range rule.Flags {
			if strings.ContainsRune("ims", f) {
				flags += string(f)
			}
		}
		pattern := rule.Pattern
		if flags != "" {
			pattern = "(?" + flags + ")" + pattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			continue
		}
		rules = append(rules, bashInterceptRule{re: re, tool: rule.Tool, message: rule.Message})
	}
	return rules
}

// interceptBash returns the refusal for a command with a segment a dedicated
// tool should handle, or "" when the command may run.
func interceptBash(command string, rules []bashInterceptRule) string {
	for _, segment := range shellSegments(command) {
		for _, rule := range rules {
			if rule.re.MatchString(segment) {
				return "Blocked: " + rule.message + "\n\nOriginal command: " + command
			}
		}
	}
	return ""
}

var leadingAssignments = regexp.MustCompile(`^(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)+`)

// shellSegments splits a command at unquoted &&, ||, ;, |, & and newlines,
// outside $(…) and backticks. A segment reading piped stdin is dropped since
// no dedicated tool can replace it, and a heredoc body is skipped so it is not
// taken for commands. Leading VAR=value assignments are removed.
func shellSegments(command string) []string {
	var segments []string
	var cur strings.Builder
	piped := false
	flush := func(nextPiped bool) {
		text := strings.TrimSpace(leadingAssignments.ReplaceAllString(strings.TrimSpace(cur.String()), ""))
		if text != "" && !piped {
			segments = append(segments, text)
		}
		cur.Reset()
		piped = nextPiped
	}
	var quote byte
	var docs []heredoc
	depth := 0
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(command) {
				cur.WriteByte(c)
				i++
				c = command[i]
			}
		case c == '\\' && i+1 < len(command):
			cur.WriteByte(c)
			i++
			c = command[i]
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '$' && i+1 < len(command) && command[i+1] == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case depth > 0:
		case c == '<' && strings.HasPrefix(command[i:], "<<<"):
			cur.WriteString("<<<")
			i += 2
			continue
		case c == '<' && strings.HasPrefix(command[i:], "<<"):
			end, doc := heredocAt(command, i)
			cur.WriteString(command[i:end])
			docs = append(docs, doc)
			i = end - 1
			continue
		case c == '\n':
			flush(false)
			i = skipHeredocBodies(command, i+1, docs) - 1
			docs = nil
			continue
		case c == '|' && i+1 < len(command) && command[i+1] == '|',
			c == '&' && i+1 < len(command) && command[i+1] == '&':
			flush(false)
			i++
			continue
		case c == '|':
			flush(true)
			continue
		case c == '&' && (i == 0 || command[i-1] != '>') && (i+1 >= len(command) || command[i+1] != '>'),
			c == ';':
			flush(false)
			continue
		}
		cur.WriteByte(c)
	}
	flush(false)
	return segments
}

// heredoc is a pending << redirect whose body starts after the current line.
type heredoc struct {
	delim string
	strip bool // <<- allows tab-indented terminator lines
}

// heredocAt parses the << redirect at command[i:] and returns the index after
// its delimiter word.
func heredocAt(command string, i int) (int, heredoc) {
	doc := heredoc{}
	i += 2
	if i < len(command) && command[i] == '-' {
		doc.strip = true
		i++
	}
	for i < len(command) && (command[i] == ' ' || command[i] == '\t') {
		i++
	}
	var word strings.Builder
	var quote byte
	for ; i < len(command); i++ {
		c := command[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
		} else if c == '\'' || c == '"' {
			quote = c
			continue
		} else if c == '\\' {
			continue
		} else if strings.IndexByte(" \t\n;&|<>()", c) >= 0 {
			break
		}
		word.WriteByte(c)
	}
	doc.delim = word.String()
	return i, doc
}

// skipHeredocBodies returns the index after the terminator lines of docs, which
// start at command[start:]. A missing terminator consumes the rest.
func skipHeredocBodies(command string, start int, docs []heredoc) int {
	pos := start
	for _, doc := range docs {
		for pos < len(command) {
			eol := strings.IndexByte(command[pos:], '\n')
			line := command[pos:]
			next := len(command)
			if eol >= 0 {
				line = command[pos : pos+eol]
				next = pos + eol + 1
			}
			if doc.strip {
				line = strings.TrimLeft(line, "\t")
			}
			pos = next
			if line == doc.delim {
				break
			}
		}
	}
	return pos
}
