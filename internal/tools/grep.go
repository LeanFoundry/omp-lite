package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"omp-lite/internal/agent"
)

const (
	grepMaxFileBytes    = 4 << 20
	grepMaxMatches      = 2000
	grepMultiFileWindow = 20
	grepMultiPerFile    = 10
	grepSinglePerFile   = 50
	grepMatchCapPerFile = 500
)

type grepHandler struct{}

type grepArgs struct {
	Pattern   string `json:"pattern"`
	Path      string `json:"path"`
	Literal   bool   `json:"literal"`
	Case      *bool  `json:"case"`
	Glob      string `json:"glob"`
	Type      string `json:"type"`
	Hidden    *bool  `json:"hidden"`
	Gitignore *bool  `json:"gitignore"`
	Before    int    `json:"before"`
	After     int    `json:"after"`
	Count     bool   `json:"count"`
	Files     bool   `json:"files"`
	Skip      int    `json:"skip"`
}

const grepSchema = `{
  "type": "object",
  "properties": {
    "pattern": {"type": "string"},
    "path": {"type": "string"},
    "literal": {"type": "boolean"},
    "case": {"type": "boolean"},
    "glob": {"type": "string"},
    "type": {"type": "string"},
    "hidden": {"type": "boolean"},
    "gitignore": {"type": "boolean"},
    "before": {"type": "integer", "minimum": 0},
    "after": {"type": "integer", "minimum": 0},
    "count": {"type": "boolean"},
    "files": {"type": "boolean"},
    "skip": {"type": "integer", "minimum": 0}
  },
  "required": ["pattern"],
  "additionalProperties": false
}`

func (h *grepHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "grep",
		Label:       "Grep",
		Description: "Search file contents with RE2 regex (or literal text). Supports context, glob/type filters, count, and file-list modes. Lookaround and backreferences are rejected explicitly.",
		Schema:      grepSchema,
		Approval:    "read",
	}
}

type grepMatch struct {
	line    int
	text    string
	context bool
}

type grepFile struct {
	display string
	matches []grepMatch
	skipped string
	partial bool
	capped  bool // a further match was left out at grepMatchCapPerFile
}

func (h *grepHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args grepArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("grep: invalid arguments: %v", err), IsError: true}, nil
	}
	re, err := compileGrepPattern(args.Pattern, args.Literal, args.Case)
	if err != nil {
		return agent.ToolResult{Content: "grep: " + err.Error(), IsError: true}, nil
	}
	rootArg := args.Path
	if rootArg == "" {
		rootArg = "."
	}
	root, err := resolvePath(tc, rootArg)
	if err != nil {
		return agent.ToolResult{Content: "grep: " + err.Error(), IsError: true}, nil
	}
	info, err := os.Stat(root)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("grep: %s: %v", displayPath(tc, root), err), IsError: true}, nil
	}
	hidden := false
	if args.Hidden != nil {
		hidden = *args.Hidden
	}
	useGitignore := true
	if args.Gitignore != nil {
		useGitignore = *args.Gitignore
	}
	var glob *globMatcher
	if strings.TrimSpace(args.Glob) != "" {
		if glob, err = newGlobMatcher(args.Glob); err != nil {
			return agent.ToolResult{Content: "grep: " + err.Error(), IsError: true}, nil
		}
	}
	types := parseTypeFilter(args.Type)

	files := make([]grepFile, 0, 32)
	binarySkipped, permissionErrors, oversized, special, unreadable := 0, 0, 0, 0, 0
	capped := false
	ignore := &ignoreStack{}

	searchFile := func(path string) {
		if ctx.Err() != nil {
			return
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = filepath.Base(path)
		}
		result := searchOneFile(path, displayPath(tc, path), re, args.Before, args.After)
		if result == nil {
			binarySkipped++
			return
		}
		if result.skipped == "oversized" {
			oversized++
		}
		if result.skipped == "special" {
			special++
		}
		if result.skipped == "unreadable" {
			unreadable++
		}
		if len(result.matches) > 0 {
			files = append(files, *result)
		}
		capped = capped || result.capped
		if totalMatches(files) >= grepMaxMatches {
			capped = true
			return
		}
	}

	if !info.IsDir() {
		searchFile(root)
	} else {
		if useGitignore {
			pushAncestorGitignores(ignore, root)
			if rules, ok := loadGitignore(root); ok {
				ignore.push("", rules)
			}
		}
		// WalkDir does not follow a symlinked root; a trailing separator does.
		walkRoot := root + string(filepath.Separator)
		walkErr := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if walkErr != nil {
				permissionErrors++
				if d != nil && d.IsDir() && path != walkRoot {
					return fs.SkipDir
				}
				return nil
			}
			if path == walkRoot {
				return nil
			}
			name := d.Name()
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if name == ".git" {
					return fs.SkipDir
				}
				if useGitignore {
					if rules, ok := loadGitignore(path); ok {
						ignore.push(rel, rules)
					}
				}
				if !hidden && strings.HasPrefix(name, ".") {
					return fs.SkipDir
				}
				if useGitignore && ignore.ignored(rel, true) {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				// A link could point outside the sandbox root.
				return nil
			}
			if !hidden && strings.HasPrefix(name, ".") {
				return nil
			}
			if useGitignore && ignore.ignored(rel, false) {
				return nil
			}
			if glob != nil && !glob.match(rel, false) {
				return nil
			}
			if len(types) > 0 {
				ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
				if !types[ext] {
					return nil
				}
			}
			searchFile(path)
			if totalMatches(files) >= grepMaxMatches {
				capped = true
				return fs.SkipAll
			}
			return nil
		})
		if walkErr != nil && ctx.Err() == nil && walkErr != fs.SkipAll {
			return agent.ToolResult{Content: fmt.Sprintf("grep: %v", walkErr), IsError: true}, nil
		}
		if ctx.Err() != nil {
			return agent.ToolResult{Content: "grep: canceled", IsError: true}, nil
		}
	}

	sort.Slice(files, func(i, j int) bool { return files[i].display < files[j].display })
	var body strings.Builder
	totalFiles := len(files)
	if args.Files {
		start := clampSkip(args.Skip, totalFiles)
		for _, file := range files[start:] {
			body.WriteString(file.display)
			body.WriteByte('\n')
		}
		if start >= totalFiles && totalFiles > 0 {
			fmt.Fprintf(&body, "no more files (skip=%d is past the %d matching files)\n", args.Skip, totalFiles)
		}
	} else if args.Count {
		total := 0
		for _, file := range files {
			body.WriteString(file.display)
			body.WriteByte(':')
			body.WriteString(strconv.Itoa(countMatchLines(file.matches)))
			body.WriteByte('\n')
			total += countMatchLines(file.matches)
		}
		if totalFiles == 0 {
			body.WriteString("no matches\n")
		} else {
			fmt.Fprintf(&body, "\n%d matches in %d files\n", total, totalFiles)
		}
	} else {
		matchCount := 0
		for _, file := range files {
			matchCount += countMatchLines(file.matches)
		}
		start := 0
		end := totalFiles
		if !info.IsDir() {
			start = 0
		} else {
			start = clampSkip(args.Skip, totalFiles)
			if start+grepMultiFileWindow < end {
				end = start + grepMultiFileWindow
			}
		}
		for _, file := range files[start:end] {
			lineCap := grepMultiPerFile
			if !info.IsDir() {
				lineCap = grepSinglePerFile
			}
			shown := 0
			lastShown := 0
			for _, match := range file.matches {
				if shown >= lineCap {
					// Past the cap only the trailing context of the last shown match is kept.
					if !match.context || match.line > lastShown+args.After {
						break
					}
				}
				if !match.context {
					shown++
					lastShown = match.line
				}
				body.WriteString(file.display)
				if match.context {
					body.WriteString("-")
				} else {
					body.WriteString(":")
				}
				body.WriteString(strconv.Itoa(match.line))
				body.WriteString(":")
				body.WriteString(clipMatchLine(tc, re, match))
				body.WriteByte('\n')
			}
			if shown < countMatchLines(file.matches) {
				fmt.Fprintf(&body, "%s: … more matches in this file (per-file cap %d)\n", file.display, lineCap)
			}
			body.WriteString("--\n")
		}
		if totalFiles == 0 {
			fmt.Fprintf(&body, "no matches for %q under %s\n", args.Pattern, displayPath(tc, root))
		} else if end < totalFiles {
			fmt.Fprintf(&body, "showing files %d-%d of %d; use skip=%d for the next page\n", start+1, end, totalFiles, end)
		} else {
			fmt.Fprintf(&body, "%d matches in %d files\n", matchCount, totalFiles)
			if start > 0 {
				fmt.Fprintf(&body, "showing files %d-%d of %d\n", start+1, end, totalFiles)
			}
		}
	}
	if capped {
		fmt.Fprintf(&body, "… results truncated at %d matches in total, %d per file (narrow the pattern)\n", grepMaxMatches, grepMatchCapPerFile)
	}
	if binarySkipped > 0 {
		fmt.Fprintf(&body, "(%d binary files skipped)\n", binarySkipped)
	}
	if oversized > 0 {
		fmt.Fprintf(&body, "(%d files larger than %d MiB were searched only in their leading window)\n", oversized, grepMaxFileBytes>>20)
	}
	if special > 0 {
		fmt.Fprintf(&body, "(%d non-regular files skipped)\n", special)
	}
	if unreadable > 0 {
		fmt.Fprintf(&body, "(%d files could not be read)\n", unreadable)
	}
	if permissionErrors > 0 {
		fmt.Fprintf(&body, "(%d paths skipped: permission denied)\n", permissionErrors)
	}
	return agent.ToolResult{Content: capOutput(tc, "grep.txt", body.String(), maxReadOutput)}, nil
}

func totalMatches(files []grepFile) int {
	total := 0
	for _, file := range files {
		total += countMatchLines(file.matches)
	}
	return total
}

func clampSkip(skip, total int) int {
	if skip < 0 {
		return 0
	}
	if skip > total {
		return total
	}
	return skip
}

func compileGrepPattern(pattern string, literal bool, caseSensitive *bool) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, fmt.Errorf("pattern must not be empty")
	}
	if hasUnsupportedRegex(pattern, literal) {
		return nil, fmt.Errorf("invalid regex %q: RE2 syntax does not support lookaround or backreferences; rewrite the pattern", pattern)
	}
	expr := pattern
	if literal {
		expr = regexp.QuoteMeta(pattern)
	}
	ignoreCase := caseSensitive == nil || !*caseSensitive
	if ignoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid regex %q: %v (RE2 syntax)", pattern, err)
	}
	return re, nil
}

func hasUnsupportedRegex(pattern string, literal bool) bool {
	if literal {
		return false
	}
	for _, marker := range []string{"(?=", "(?!", "(?<=", "(?<!", "\\k<"} {
		if strings.Contains(pattern, marker) {
			return true
		}
	}
	for i := 0; i+1 < len(pattern); i++ {
		if pattern[i] != '\\' {
			continue
		}
		if pattern[i+1] >= '1' && pattern[i+1] <= '9' {
			return true
		}
		i++ // the escaped character cannot start another escape
	}
	return false
}

func parseTypeFilter(raw string) map[string]bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(strings.TrimPrefix(part, "."))
		if part != "" {
			out[strings.ToLower(part)] = true
		}
	}
	return out
}

// searchOneFile returns nil for a binary file, a result with skipped set for an
// oversized/unreadable file, or the matching lines.
func searchOneFile(path, display string, re *regexp.Regexp, before, after int) *grepFile {
	info, err := os.Stat(path)
	if err != nil {
		return &grepFile{display: display, skipped: "unreadable"}
	}
	if !info.Mode().IsRegular() {
		// A FIFO would block the read and a device such as /dev/zero would
		// never end; both report size 0.
		return &grepFile{display: display, skipped: "special"}
	}
	if info.Size() > grepMaxFileBytes {
		data, err := readWindow(path, grepMaxFileBytes)
		if err != nil {
			return &grepFile{display: display, skipped: "unreadable"}
		}
		if looksBinary(data) {
			return nil
		}
		lines := splitFileLines(string(data))
		matches, capped := collectMatches(lines, re, before, after)
		return &grepFile{display: display, matches: matches, skipped: "oversized", capped: capped}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return &grepFile{display: display, skipped: "unreadable"}
	}
	if looksBinary(data) {
		return nil
	}
	lines := splitFileLines(string(data))
	matches, capped := collectMatches(lines, re, before, after)
	return &grepFile{display: display, matches: matches, capped: capped}
}

func readWindow(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(io.LimitReader(file, limit))
}

func splitFileLines(text string) []string {
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// collectMatches also reports whether a match beyond grepMatchCapPerFile was left out.
func collectMatches(lines []string, re *regexp.Regexp, before, after int) ([]grepMatch, bool) {
	matched := map[int]bool{}
	capped := false
	for index, line := range lines {
		if re.MatchString(line) {
			if len(matched) >= grepMatchCapPerFile {
				capped = true
				break
			}
			matched[index+1] = true
		}
	}
	if len(matched) == 0 {
		return nil, false
	}
	// Context beyond the file adds nothing; clamping also keeps line±n from overflowing.
	before = min(before, len(lines))
	after = min(after, len(lines))
	include := map[int]bool{}
	for line := range matched {
		for target := line - before; target <= line+after; target++ {
			if target >= 1 && target <= len(lines) {
				include[target] = true
			}
		}
	}
	out := make([]grepMatch, 0, len(include))
	for line := 1; line <= len(lines); line++ {
		if include[line] {
			out = append(out, grepMatch{line: line, text: lines[line-1], context: !matched[line]})
		}
	}
	return out, capped
}

// grepMaxColumn is omp's DEFAULT_MAX_COLUMN, in bytes.
const grepMaxColumn = 512

// clipMatchLine cuts a long line to a window around its first match; context
// lines keep their start. Secrets are hidden first: a cut one may no longer be
// recognized.
func clipMatchLine(tc *Context, re *regexp.Regexp, match grepMatch) string {
	text := match.text
	if len(text) > grepMaxColumn && tc.Redact != nil {
		text = tc.Redact(text)
	}
	if len(text) <= grepMaxColumn {
		return text
	}
	start := 0
	if !match.context {
		if found := re.FindStringIndex(text); found != nil {
			start = max(0, min(found[0]-grepMaxColumn/4, len(text)-grepMaxColumn))
		}
	}
	end := start + grepMaxColumn
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	clipped := text[start:end]
	if start > 0 {
		clipped = "…" + clipped
	}
	if end < len(text) {
		clipped += "…"
	}
	return clipped
}

func countMatchLines(matches []grepMatch) int {
	count := 0
	for _, match := range matches {
		if !match.context {
			count++
		}
	}
	return count
}
