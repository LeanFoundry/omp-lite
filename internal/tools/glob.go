package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"omp-lite/internal/agent"
)

const (
	defaultGlobLimit = 200
	maxGlobLimit     = 2000
)

type globHandler struct{}

type globArgs struct {
	Pattern   string `json:"pattern"`
	Path      string `json:"path"`
	Hidden    *bool  `json:"hidden"`
	Gitignore *bool  `json:"gitignore"`
	Limit     int    `json:"limit"`
}

const globSchema = `{
  "type": "object",
  "properties": {
    "pattern": {"type": "string"},
    "path": {"type": "string"},
    "hidden": {"type": "boolean"},
    "gitignore": {"type": "boolean"},
    "limit": {"type": "integer", "minimum": 1}
  },
  "required": ["pattern"],
  "additionalProperties": false
}`

func (h *globHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "glob",
		Label:       "Glob",
		Description: "Find files by glob pattern (supports **, *, ?, [class], and {a,b}); honours .gitignore and .git by default.",
		Schema:      globSchema,
		Approval:    "read",
	}
}

func (h *globHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args globArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("glob: invalid arguments: %v", err), IsError: true}, nil
	}
	pattern := strings.TrimSpace(args.Pattern)
	if pattern == "" {
		return agent.ToolResult{Content: "glob: pattern must not be empty", IsError: true}, nil
	}
	rootArg := args.Path
	if rootArg == "" {
		rootArg = "."
	}
	root, err := resolvePath(tc, rootArg)
	if err != nil {
		return agent.ToolResult{Content: "glob: " + err.Error(), IsError: true}, nil
	}
	info, err := os.Stat(root)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("glob: %s: %v", displayPath(tc, root), err), IsError: true}, nil
	}
	hidden := true
	if args.Hidden != nil {
		hidden = *args.Hidden
	}
	useGitignore := true
	if args.Gitignore != nil {
		useGitignore = *args.Gitignore
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultGlobLimit
	}
	if limit > maxGlobLimit {
		limit = maxGlobLimit
	}

	matcher, err := newGlobMatcher(pattern)
	if err != nil {
		return agent.ToolResult{Content: "glob: " + err.Error(), IsError: true}, nil
	}
	var matches []string
	var ignoredCount, permissionErrors int
	rootIsFile := !info.IsDir()
	ignore := &ignoreStack{}

	consider := func(path string, isDir bool) {
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = filepath.Base(path)
		}
		name := filepath.Base(path)
		if !hidden && strings.HasPrefix(name, ".") {
			return
		}
		if useGitignore && ignore.ignored(rel, isDir) {
			ignoredCount++
			return
		}
		if matcher.match(rel, isDir) {
			matches = append(matches, rel)
		}
	}

	if rootIsFile {
		consider(root, false)
	} else {
		if useGitignore {
			pushAncestorGitignores(ignore, root)
			if rules, ok := loadGitignore(root); ok {
				ignore.push("", rules)
			}
		}
		// WalkDir does not follow a symlinked root; a trailing separator does.
		walkRoot := root + string(filepath.Separator)
		walkErr := filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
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
			if name == ".git" {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return nil
			}
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if useGitignore {
					if rules, ok := loadGitignore(path); ok {
						ignore.push(rel, rules)
					}
				}
				if !hidden && strings.HasPrefix(name, ".") {
					return fs.SkipDir
				}
				if useGitignore && ignore.ignored(rel, true) {
					ignoredCount++
					return fs.SkipDir
				}
				if matcher.match(rel, true) {
					matches = append(matches, rel)
				}
				return nil
			}
			if !hidden && strings.HasPrefix(name, ".") {
				return nil
			}
			if useGitignore && ignore.ignored(rel, false) {
				ignoredCount++
				return nil
			}
			if matcher.match(rel, false) {
				matches = append(matches, rel)
			}
			return nil
		})
		if walkErr != nil && ctx.Err() == nil {
			return agent.ToolResult{Content: fmt.Sprintf("glob: %v", walkErr), IsError: true}, nil
		}
		if ctx.Err() != nil {
			return agent.ToolResult{Content: "glob: canceled", IsError: true}, nil
		}
	}

	sort.Strings(matches)
	total := len(matches)
	if total > limit {
		matches = matches[:limit]
	}
	var body strings.Builder
	for _, match := range matches {
		full := root
		if !rootIsFile {
			full = filepath.Join(root, filepath.FromSlash(match))
		}
		body.WriteString(displayPath(tc, full))
		body.WriteByte('\n')
	}
	if len(matches) == 0 {
		fmt.Fprintf(&body, "no files matched %q under %s\n", pattern, displayPath(tc, root))
	} else if total > limit {
		fmt.Fprintf(&body, "… %d more matches (limit %d); narrow the pattern or raise limit\n", total-limit, limit)
	}
	if ignoredCount > 0 {
		fmt.Fprintf(&body, "(%d paths skipped by .gitignore)\n", ignoredCount)
	}
	if permissionErrors > 0 {
		fmt.Fprintf(&body, "(%d paths skipped: permission denied)\n", permissionErrors)
	}
	return agent.ToolResult{Content: capOutput(tc, "glob.txt", body.String(), maxReadOutput)}, nil
}

// --- glob matching ----------------------------------------------------------

// globMatcher matches a path against any brace alternative of a pattern.
type globMatcher struct {
	alternatives []globAlternative
}

type globAlternative struct {
	segments []string
	basename bool
	dirOnly  bool // a trailing slash asks for directories only
}

// maxBraceAlternatives bounds what the braces of one pattern may expand to.
const maxBraceAlternatives = 256

func newGlobMatcher(pattern string) (*globMatcher, error) {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	expanded, ok := expandBraces(pattern, maxBraceAlternatives)
	if !ok {
		return nil, fmt.Errorf("pattern %q has more than %d brace alternatives", pattern, maxBraceAlternatives)
	}
	matcher := &globMatcher{}
	for _, one := range expanded {
		one = strings.TrimPrefix(one, "./")
		dirOnly := strings.HasSuffix(one, "/")
		one = strings.TrimRight(one, "/")
		base := !strings.Contains(one, "/")
		matcher.alternatives = append(matcher.alternatives, globAlternative{segments: strings.Split(one, "/"), basename: base, dirOnly: dirOnly})
	}
	return matcher, nil
}

// expandBraces writes out every {a,b} group, nested ones included. A group
// without a comma, an unclosed brace and a brace inside [class] stay literal.
// It reports false when there are more than limit results.
func expandBraces(pattern string, limit int) ([]string, bool) {
	var stack [][]int // per open brace: its position, then its commas
	class := false
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case class:
			class = c != ']'
		case c == '[':
			class = strings.IndexByte(pattern[i+1:], ']') >= 0
		case c == '{':
			stack = append(stack, []int{i})
		case c == ',' && len(stack) > 0:
			stack[len(stack)-1] = append(stack[len(stack)-1], i)
		case c == '}' && len(stack) > 0:
			group := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(group) == 1 {
				continue
			}
			// The first group to close holds no other group with a comma.
			group = append(group, i)
			var results []string
			for part := 1; part < len(group); part++ {
				one := pattern[:group[0]] + pattern[group[part-1]+1:group[part]] + pattern[i+1:]
				expanded, ok := expandBraces(one, limit-len(results))
				if !ok {
					return nil, false
				}
				results = append(results, expanded...)
			}
			return results, true
		}
	}
	return []string{pattern}, limit > 0
}

func (m *globMatcher) match(rel string, isDir bool) bool {
	rel = filepath.ToSlash(rel)
	rel = strings.TrimSuffix(rel, "/")
	for _, alternative := range m.alternatives {
		if alternative.dirOnly && !isDir {
			continue
		}
		candidate := rel
		if alternative.basename {
			candidate = filepath.Base(rel)
		}
		if matchGlobSegments(alternative.segments, strings.Split(candidate, "/")) {
			return true
		}
	}
	return false
}

func matchGlobSegments(pattern, name []string) bool {
	// failed records (remaining pattern, remaining name) pairs known not to
	// match, so several ** segments cannot retry the same splits.
	var failed []bool
	doubles := 0
	for _, segment := range pattern {
		if segment == "**" {
			doubles++
		}
	}
	if doubles > 1 {
		failed = make([]bool, (len(pattern)+1)*(len(name)+1))
	}
	return matchGlobSegmentsAt(pattern, name, failed, len(name)+1)
}

func matchGlobSegmentsAt(pattern, name []string, failed []bool, width int) bool {
	if len(pattern) == 0 {
		return len(name) == 0
	}
	slot := len(pattern)*width + len(name)
	if failed != nil && failed[slot] {
		return false
	}
	matched := matchGlobSegmentsStep(pattern, name, failed, width)
	if !matched && failed != nil {
		failed[slot] = true
	}
	return matched
}

func matchGlobSegmentsStep(pattern, name []string, failed []bool, width int) bool {
	if pattern[0] == "**" {
		if matchGlobSegmentsAt(pattern[1:], name, failed, width) {
			return true
		}
		for i := range name {
			if matchGlobSegmentsAt(pattern[1:], name[i+1:], failed, width) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	if !matchSegment(pattern[0], name[0]) {
		return false
	}
	return matchGlobSegmentsAt(pattern[1:], name[1:], failed, width)
}

func matchSegment(pattern, name string) bool {
	// failed records (pattern, name) positions already known not to match, so
	// several stars cannot retry the same split points exponentially.
	var failed []bool
	if strings.Count(pattern, "*") > 1 {
		failed = make([]bool, (len(pattern)+1)*(len(name)+1))
	}
	return matchSegmentAt(pattern, name, 0, 0, failed)
}

func matchSegmentAt(pattern, name string, pi, ni int, failed []bool) bool {
	for pi < len(pattern) {
		switch pattern[pi] {
		case '*':
			for pi+1 < len(pattern) && pattern[pi+1] == '*' {
				pi++
			}
			if pi == len(pattern)-1 {
				return true
			}
			for k := ni; k <= len(name); k++ {
				slot := (pi+1)*(len(name)+1) + k
				if failed != nil && failed[slot] {
					continue
				}
				if matchSegmentAt(pattern, name, pi+1, k, failed) {
					return true
				}
				if failed != nil {
					failed[slot] = true
				}
			}
			return false
		case '?':
			if ni >= len(name) {
				return false
			}
			pi++
			ni++
		case '[':
			end := strings.IndexByte(pattern[pi+1:], ']')
			if end < 0 {
				if ni >= len(name) || name[ni] != '[' {
					return false
				}
				pi++
				ni++
				continue
			}
			class := pattern[pi+1 : pi+1+end]
			negate := false
			if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
				negate = true
				class = class[1:]
			}
			if ni >= len(name) {
				return false
			}
			matched := matchClass(class, name[ni])
			if matched == negate {
				return false
			}
			pi += end + 2
			ni++
		default:
			if ni >= len(name) || pattern[pi] != name[ni] {
				return false
			}
			pi++
			ni++
		}
	}
	return ni == len(name)
}

func matchClass(class string, r byte) bool {
	for i := 0; i < len(class); i++ {
		if i+2 < len(class) && class[i+1] == '-' {
			if r >= class[i] && r <= class[i+2] {
				return true
			}
			i += 2
			continue
		}
		if class[i] == r {
			return true
		}
	}
	return false
}

// --- gitignore --------------------------------------------------------------

type ignoreRule struct {
	base     string
	prefix   string // path from an ancestor's directory down to the search root, with a trailing slash
	pattern  string
	negate   bool
	dirOnly  bool
	anchored bool
}

type ignoreStack struct {
	rules []ignoreRule
	// coverDir lets a trailing ** also match the directory before it.
	coverDir bool
}

func loadGitignore(dir string) ([]ignoreRule, bool) {
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return nil, false
	}
	var rules []ignoreRule
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := ignoreRule{}
		if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		rule.anchored = strings.HasPrefix(line, "/") || strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		rule.pattern = line
		rules = append(rules, rule)
	}
	return rules, true
}

// pushAncestorGitignores loads the .gitignore files above root up to the
// enclosing repository, so a search started in a subdirectory still honours
// repo-wide rules. A root those rules ignore was asked for by name, so they are
// dropped and its own contents are searched.
func pushAncestorGitignores(s *ignoreStack, root string) {
	var dirs []string
	for dir := root; ; {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return
		}
		dir = parent
		dirs = append(dirs, dir)
	}
	var rules []ignoreRule
	for i := len(dirs) - 1; i >= 0; i-- {
		loaded, ok := loadGitignore(dirs[i])
		if !ok {
			continue
		}
		prefix, err := filepath.Rel(dirs[i], root)
		if err != nil {
			return
		}
		for j := range loaded {
			loaded[j].prefix = filepath.ToSlash(prefix) + "/"
		}
		rules = append(rules, loaded...)
	}
	if (&ignoreStack{rules: rules, coverDir: true}).ignored("", true) {
		return
	}
	s.rules = append(s.rules, rules...)
}

func (s *ignoreStack) push(base string, rules []ignoreRule) {
	for i := range rules {
		rules[i].base = base
	}
	s.rules = append(s.rules, rules...)
}

func (s *ignoreStack) ignored(rel string, isDir bool) bool {
	ignored := false
	for _, rule := range s.rules {
		if rule.dirOnly && !isDir {
			continue
		}
		target := rel
		if rule.prefix != "" {
			target = strings.TrimSuffix(rule.prefix+rel, "/")
		}
		if rule.base != "" {
			if rel == rule.base {
				// A directory's own .gitignore covers only its contents.
				continue
			} else if strings.HasPrefix(rel, rule.base+"/") {
				target = strings.TrimPrefix(rel, rule.base+"/")
			} else {
				continue
			}
		}
		matched := false
		if rule.anchored || strings.Contains(rule.pattern, "/") {
			segments := strings.Split(rule.pattern, "/")
			if last := len(segments) - 1; !s.coverDir && segments[last] == "**" {
				// As in git, "dir/**" matches what is inside dir, not dir.
				segments = append(segments[:last], "*", "**")
			}
			matched = matchGlobSegments(segments, strings.Split(target, "/"))
		} else {
			for _, part := range strings.Split(target, "/") {
				if matchSegment(rule.pattern, part) {
					matched = true
					break
				}
			}
		}
		if matched {
			ignored = !rule.negate
		}
	}
	return ignored
}
