package prompts

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Discovery limits keep one hostile or generated tree from bloating every
// request. They apply per file and to the rendered context as a whole.
const (
	maxAgentsBytes = 64 << 10
	maxTotalBytes  = 256 << 10
	maxSkills      = 200
	maxPromptFiles = 200
)

// Doc is one discovered Markdown document and the path it came from.
type Doc struct {
	Path string
	Text string
}

// Skill is one discovered skill directory: only its identity is sent, never
// the body, so unused skills cost one line each.
type Skill struct {
	Name        string
	Description string
	Path        string
}

// Rule is one discovered rules/*.md or *.mdc file. As in omp, a rule with
// alwaysApply: true is sent in full; any other rule sends only its name,
// description and path, and a rule with neither is dropped.
type Rule struct {
	Name        string
	Description string
	Path        string
	Body        string // set only for always-apply rules
}

// Context is the layered prompt context discovered for one working directory.
// Files are ordered by precedence: user layer first, then project files from
// the filesystem root down to cwd, so the nearest project file appears last
// and wins when layers overlap.
type Context struct {
	AgentsMD []Doc
	Skills   []Skill
	Rules    []Rule
	Prompts  []Doc
}

// Discover reads the user layer under home/.omp/agent and the project layer
// from cwd's ancestors: AGENTS.md in each directory, skills/*/SKILL.md (plus
// the user's managed-skills), rules/*.md and prompts/*.md. A missing directory is not an error; unreadable files are
// skipped rather than failing the session.
func Discover(cwd string) Context {
	var ctx Context
	home, _ := os.UserHomeDir()
	if home != "" {
		agent := filepath.Join(home, ".omp", "agent")
		ctx.addAgents(filepath.Join(agent, "AGENTS.md"))
		ctx.addSkills(filepath.Join(agent, "skills"))
		ctx.addSkills(filepath.Join(agent, "managed-skills"))
		ctx.addRules(filepath.Join(agent, "rules"))
		ctx.addPrompts(filepath.Join(agent, "prompts"))
	}

	var dirs []string
	if cwd != "" {
		abs, err := filepath.Abs(cwd)
		if err == nil {
			for dir := abs; ; dir = filepath.Dir(dir) {
				dirs = append(dirs, dir)
				if dir == filepath.Dir(dir) {
					break
				}
			}
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		ctx.addAgents(filepath.Join(dirs[i], "AGENTS.md"))
	}
	if len(dirs) > 0 {
		ctx.addSkills(filepath.Join(dirs[0], ".omp", "skills"))
		ctx.addRules(filepath.Join(dirs[0], ".omp", "rules"))
		ctx.addPrompts(filepath.Join(dirs[0], ".omp", "prompts"))
	}
	return ctx
}

// Empty reports whether discovery found nothing to add.
func (c Context) Empty() bool {
	return len(c.AgentsMD) == 0 && len(c.Skills) == 0 && len(c.Rules) == 0 && len(c.Prompts) == 0
}

const (
	capMarker   = "\n(workspace context size cap reached)\n"
	truncMarker = "\n… (truncated)"
)

// Render appends the discovered context to base. The total size is bounded;
// each AGENTS.md is truncated at maxAgentsBytes with an explicit marker.
func Render(base string, c Context) string {
	if c.Empty() {
		return base
	}
	var b strings.Builder
	b.WriteString(base)
	start := b.Len()
	b.WriteString("\n\n# Workspace context\n")
	// Everything written after base counts against maxTotalBytes: section
	// headers, truncation markers and the cap marker, which is reserved up front.
	limit := maxTotalBytes - len(capMarker)
	left := func() int { return limit - (b.Len() - start) }
	capNoted := false
	noteCap := func() {
		if !capNoted {
			b.WriteString(capMarker)
			capNoted = true
		}
	}
	// section writes a header if it fits; otherwise the cap is noted once.
	section := func(header string) bool {
		if capNoted || len(header) > left() {
			noteCap()
			return false
		}
		b.WriteString(header)
		return true
	}
	if len(c.AgentsMD) > 0 && section("\n## AGENTS.md\n") {
		for _, doc := range c.AgentsMD {
			head := "\n### " + doc.Path + "\n\n"
			room := left() - len(head) - 1 // the newline after the text
			if room <= len(truncMarker) {
				noteCap()
				break
			}
			text := doc.Text
			if len(text) > maxAgentsBytes {
				text = cutUTF8(text, maxAgentsBytes) + truncMarker
			}
			cut := len(text) > room
			if cut {
				text = cutUTF8(text, room-len(truncMarker)) + truncMarker
			}
			b.WriteString(head)
			b.WriteString(strings.TrimSpace(text))
			b.WriteString("\n")
			if cut {
				noteCap()
				break
			}
		}
	}
	// entry writes one list line if it fits in what is left of the budget;
	// otherwise the cap is noted once.
	entry := func(line string) bool {
		if capNoted || len(line) > left() {
			noteCap()
			return false
		}
		b.WriteString(line)
		return true
	}
	if len(c.Skills) > 0 && section("\n## Skills\n") {
		for _, sk := range c.Skills {
			line := "- " + sk.Name
			if sk.Description != "" {
				line += ": " + sk.Description
			}
			if !entry(line + " (" + sk.Path + ")\n") {
				break
			}
		}
	}
	var listed []Rule
	for _, rule := range c.Rules {
		if rule.Body == "" {
			listed = append(listed, rule)
			continue
		}
		if capNoted {
			continue
		}
		head := "\n## Rule: " + rule.Name + "\n\n"
		room := left() - len(head) - 1 // the newline after the text
		if room <= len(truncMarker) {
			noteCap()
			continue
		}
		text := rule.Body
		cut := len(text) > room
		if cut {
			text = cutUTF8(text, room-len(truncMarker)) + truncMarker
		}
		b.WriteString(head)
		b.WriteString(strings.TrimSpace(text))
		b.WriteString("\n")
		if cut {
			noteCap()
		}
	}
	if len(listed) > 0 && section("\n## Rules\nRead a rule's file before work its description names.\n") {
		for _, rule := range listed {
			if !entry("- " + rule.Name + ": " + rule.Description + " (" + rule.Path + ")\n") {
				break
			}
		}
	}
	if len(c.Prompts) > 0 && section("\n## Prompt templates\n") {
		for _, doc := range c.Prompts {
			if !entry("- " + filepath.Base(doc.Path) + " (" + doc.Path + ")\n") {
				break
			}
		}
	}
	return b.String()
}

// cutUTF8 returns the first n bytes of s, backed up to a rune boundary so the
// cut never leaves half of a multi-byte character.
func cutUTF8(s string, n int) string {
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (c *Context) addAgents(path string) {
	if len(c.AgentsMD) >= maxPromptFiles {
		return
	}
	text, ok := readCapped(path, maxAgentsBytes)
	if !ok {
		return
	}
	c.AgentsMD = append(c.AgentsMD, Doc{Path: path, Text: text})
}

func (c *Context) addSkills(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if len(c.Skills) >= maxSkills {
			return
		}
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name(), "SKILL.md")
		text, ok := readCapped(path, maxAgentsBytes)
		if !ok {
			continue
		}
		meta, _ := parseFrontmatter(text)
		name, description := meta["name"], meta["description"]
		if name == "" {
			name = entry.Name()
		}
		if description == "unused" {
			continue
		}
		skill := Skill{Name: name, Description: description, Path: path}
		// A later layer's skill replaces an earlier one of the same name, so
		// skill://<name> opens the nearest file.
		replaced := false
		for i := range c.Skills {
			if c.Skills[i].Name == name {
				c.Skills[i] = skill
				replaced = true
				break
			}
		}
		if !replaced {
			c.Skills = append(c.Skills, skill)
		}
	}
	sort.SliceStable(c.Skills, func(i, j int) bool { return c.Skills[i].Name < c.Skills[j].Name })
}

func (c *Context) addRules(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if len(c.Rules) >= maxPromptFiles {
			return
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if entry.IsDir() || (ext != ".md" && ext != ".mdc") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		text, ok := readCapped(path, maxAgentsBytes)
		if !ok {
			continue
		}
		meta, body := parseFrontmatter(text)
		rule := Rule{Name: strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())), Description: meta["description"], Path: path}
		if meta["alwaysApply"] == "true" {
			rule.Body = body
		} else if rule.Description == "" {
			continue
		}
		// A later layer's rule replaces an earlier one of the same name, so
		// rule://<name> opens the nearest file.
		replaced := false
		for i := range c.Rules {
			if c.Rules[i].Name == rule.Name {
				c.Rules[i] = rule
				replaced = true
				break
			}
		}
		if !replaced {
			c.Rules = append(c.Rules, rule)
		}
	}
}

func (c *Context) addPrompts(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if len(c.Prompts) >= maxPromptFiles {
			return
		}
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".md") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		// Only the path is rendered: probe readability on the first bytes and
		// keep no body.
		if _, ok := readCapped(path, 512); !ok {
			continue
		}
		c.Prompts = append(c.Prompts, Doc{Path: path})
	}
}

// readCapped reads a regular file, returning false for anything absent,
// unreadable, or binary-looking. It reads at most cap+1 bytes, so a larger file
// comes back one byte over cap and the caller's truncation marker fires.
func readCapped(path string, cap int) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(cap)+1))
	if err != nil {
		return "", false
	}
	if looksBinary(data) {
		return "", false
	}
	return string(data), true
}

func looksBinary(data []byte) bool {
	limit := len(data)
	if limit > 512 {
		limit = 512
	}
	for _, b := range data[:limit] {
		if b == 0 {
			return true
		}
	}
	return false
}

// parseFrontmatter returns the one-line scalars of a leading YAML block and
// the text after it. It is deliberately minimal: one-line scalars only, which
// is what skill and rule files use; quotes around a value are stripped.
func parseFrontmatter(text string) (map[string]string, string) {
	meta := map[string]string{}
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return meta, text
	}
	for i, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "---" {
			return meta, strings.Join(lines[i+2:], "\n")
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		meta[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	// No closing delimiter: the file is not frontmatter, so none of it is metadata.
	return map[string]string{}, text
}
