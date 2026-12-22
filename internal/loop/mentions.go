package loop

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Mention expansion embeds referenced files in the user message. Content is
// capped so one prompt cannot pull an unbounded tree into the request; missing,
// binary, and oversized files are named in place instead of silently dropped.
const (
	maxMentionBytes = 256 << 10
	maxMentionTotal = 1 << 20
)

var mentionRE = regexp.MustCompile(`(^|\s)@([^\s]+)`)

// expandMentions replaces @path tokens relative to cwd with <file> blocks.
// Tokens that do not resolve keep a <mention .../> note so the model and the
// transcript both record what was referenced but unavailable. A non-empty root
// is the tool sandbox: paths outside it, as a child agent's registry enforces
// for its file tools, are noted and never read.
func expandMentions(text, cwd, root string) string {
	if !strings.Contains(text, "@") {
		return text
	}
	var b strings.Builder
	last := 0
	budget := maxMentionTotal
	for _, m := range mentionRE.FindAllStringSubmatchIndex(text, -1) {
		token := text[m[4]:m[5]]
		note, ok := mentionNote(token, cwd, root, &budget)
		if !ok {
			continue
		}
		b.WriteString(text[last:m[0]])
		b.WriteString(text[m[2]:m[4]])
		b.WriteString(note)
		last = m[1]
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

// mentionNote returns the replacement for one @token. ok is false when the
// token is not a path mention at all (for example an e-mail address).
func mentionNote(token, cwd, root string, budget *int) (string, bool) {
	candidate := strings.Trim(token, "`\"'")
	for {
		path := candidate
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, candidate)
		}
		if !insideRoot(root, path) {
			return "<mention path=" + quoteAttr(candidate) + " outside-root />", true
		}
		info, err := os.Stat(path)
		if err == nil && info.Mode().IsRegular() {
			note := mentionBlock(path, candidate, budget)
			return note, true
		}
		if err == nil && info.IsDir() && looksLikePath(candidate) {
			return "<mention path=" + quoteAttr(candidate) + " dir />", true
		}
		trimmed := strings.TrimRight(candidate, ".,;:!?)]}\"'")
		if trimmed == candidate || trimmed == "" {
			if !looksLikePath(candidate) {
				return "", false
			}
			return "<mention path=" + quoteAttr(candidate) + " missing />", true
		}
		candidate = trimmed
	}
}

// insideRoot reports whether path lies within root, following symlinks of an
// existing path. An empty root allows everything.
func insideRoot(root, path string) bool {
	if root == "" {
		return true
	}
	within := func(base, target string) bool {
		rel, err := filepath.Rel(base, target)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	root = filepath.Clean(root)
	if !within(root, filepath.Clean(path)) {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
			root = resolvedRoot
		}
		return within(root, resolved)
	}
	return true
}

// mentionBlock reads one referenced file. The block is only produced when it
// fits the remaining mention budget; otherwise the token becomes a note.
func mentionBlock(path, display string, budget *int) string {
	f, err := os.Open(path)
	if err != nil {
		return "<mention path=" + quoteAttr(display) + " unreadable />"
	}
	defer f.Close()
	// One byte past the cap tells a truncated file from one of exactly the cap.
	data, err := io.ReadAll(io.LimitReader(f, maxMentionBytes+1))
	if err != nil {
		return "<mention path=" + quoteAttr(display) + " unreadable />"
	}
	if looksBinary(data) {
		return "<mention path=" + quoteAttr(display) + " binary />"
	}
	truncated := false
	if len(data) > maxMentionBytes {
		data = data[:maxMentionBytes]
		truncated = true
	}
	if len(data) > *budget {
		return "<mention path=" + quoteAttr(display) + " over-budget />"
	}
	*budget -= len(data)
	var b strings.Builder
	b.WriteString("<file path=")
	b.WriteString(quoteAttr(display))
	b.WriteString(">")
	b.WriteByte('\n')
	b.Write(data)
	if truncated {
		b.WriteString("\n… (truncated at 256 KiB)")
	}
	b.WriteString("\n</file>")
	return b.String()
}

// looksLikePath rejects tokens such as "@user" in an e-mail or "@scope/pkg"
// npm names that cannot be files. A token with a separator or an extension is
// treated as a path even when missing, so a typo is reported.
func looksLikePath(token string) bool {
	if strings.ContainsAny(token, `/\`) {
		return true
	}
	if strings.Contains(token, ".") {
		return true
	}
	return false
}

// binarySniffBytes is the header window checked, as omp's BINARY_SNIFF_BYTES.
const binarySniffBytes = 8192

// looksBinary mirrors omp's isProbablyBinaryHeader: a NUL, or bytes that are not
// UTF-8 in the header. A multibyte sequence cut by the window edge is tolerated.
func looksBinary(data []byte) bool {
	cut := len(data) > binarySniffBytes
	if cut {
		data = data[:binarySniffBytes]
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	if cut {
		for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
			if utf8.RuneStart(data[i]) {
				if !utf8.FullRune(data[i:]) {
					data = data[:i]
				}
				break
			}
		}
	}
	return !utf8.Valid(data)
}

func quoteAttr(s string) string {
	return `"` + strings.NewReplacer(`&`, "&amp;", `"`, "&quot;", `<`, "&lt;", `>`, "&gt;").Replace(s) + `"`
}
