package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestDiscoverLayersUserThenAncestorsNearestLast(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, ".omp", "agent", "AGENTS.md"), "user rules")
	write(t, filepath.Join(home, ".omp", "agent", "skills", "review", "SKILL.md"),
		"---\nname: review\ndescription: Review code\n---\n\nbody")
	write(t, filepath.Join(home, ".omp", "agent", "prompts", "commit.md"), "prompt body")

	project := t.TempDir()
	write(t, filepath.Join(project, "AGENTS.md"), "parent rules")
	child := filepath.Join(project, "sub")
	write(t, filepath.Join(child, "AGENTS.md"), "child rules")
	write(t, filepath.Join(child, ".omp", "skills", "local", "SKILL.md"), "---\nname: local\n---\n")

	ctx := Discover(child)
	if len(ctx.AgentsMD) != 3 {
		t.Fatalf("agents docs = %d, want user+parent+child", len(ctx.AgentsMD))
	}
	if !strings.HasSuffix(ctx.AgentsMD[0].Path, filepath.Join(".omp", "agent", "AGENTS.md")) {
		t.Fatalf("first doc = %s, want user layer", ctx.AgentsMD[0].Path)
	}
	if !strings.HasSuffix(ctx.AgentsMD[1].Path, filepath.Join(project, "AGENTS.md")) {
		t.Fatalf("second doc = %s, want parent", ctx.AgentsMD[1].Path)
	}
	if !strings.HasSuffix(ctx.AgentsMD[2].Path, filepath.Join(child, "AGENTS.md")) {
		t.Fatalf("third doc = %s, want nearest project file", ctx.AgentsMD[2].Path)
	}
	if len(ctx.Skills) != 2 || ctx.Skills[0].Name != "local" || ctx.Skills[1].Description != "Review code" {
		t.Fatalf("skills = %+v", ctx.Skills)
	}
	if len(ctx.Prompts) != 1 || !strings.HasSuffix(ctx.Prompts[0].Path, "commit.md") {
		t.Fatalf("prompts = %+v", ctx.Prompts)
	}

	rendered := Render("base", ctx)
	userAt := strings.Index(rendered, "user rules")
	parentAt := strings.Index(rendered, "parent rules")
	childAt := strings.Index(rendered, "child rules")
	if !(userAt >= 0 && parentAt > userAt && childAt > parentAt) {
		t.Fatalf("render precedence wrong:\n%s", rendered)
	}
	if !strings.Contains(rendered, "- review: Review code") {
		t.Fatalf("skill line missing:\n%s", rendered)
	}
}

func TestDiscoverSkipsBinaryAndEmptyContextRendersBase(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()
	write(t, filepath.Join(project, "AGENTS.md"), "a\x00b")
	ctx := Discover(project)
	if !ctx.Empty() {
		t.Fatalf("binary AGENTS.md must be skipped: %+v", ctx)
	}
	if got := Render("base", ctx); got != "base" {
		t.Fatalf("empty context changed base: %q", got)
	}
}

func TestRenderCapsTotalContext(t *testing.T) {
	big := strings.Repeat("y", maxAgentsBytes)
	ctx := Context{AgentsMD: []Doc{
		{Path: "a", Text: big},
		{Path: "b", Text: big},
		{Path: "c", Text: big},
		{Path: "d", Text: big},
		{Path: "e", Text: big},
	}}
	out := Render("base", ctx)
	if len(out) > len("base")+maxTotalBytes {
		t.Fatalf("rendered %d bytes, over cap", len(out))
	}
	if !strings.Contains(out, "size cap reached") {
		t.Fatalf("cap marker missing")
	}
}

func TestDiscoverRulesAndManagedSkills(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agent := filepath.Join(home, ".omp", "agent")
	write(t, filepath.Join(agent, "rules", "browser.md"), "---\ndescription: Read before browser work\n---\n\nUse port 9222.")
	write(t, filepath.Join(agent, "rules", "always.mdc"), "---\nalwaysApply: true\n---\n\nALWAYS-BODY")
	write(t, filepath.Join(agent, "rules", "bare.md"), "no frontmatter")
	write(t, filepath.Join(agent, "managed-skills", "deploy", "SKILL.md"), "---\nname: deploy\ndescription: Deploy it\n---\n")
	write(t, filepath.Join(agent, "managed-skills", "unused", "SKILL.md"), "---\nname: unused\ndescription: unused\n---\n")
	project := t.TempDir()
	write(t, filepath.Join(project, ".omp", "rules", "local.md"), "---\ndescription: Project rule\n---\n")

	ctx := Discover(project)
	if len(ctx.Skills) != 1 || ctx.Skills[0].Name != "deploy" {
		t.Fatalf("skills = %+v", ctx.Skills)
	}
	if len(ctx.Rules) != 3 {
		t.Fatalf("rules = %+v, want always, browser, local", ctx.Rules)
	}
	rendered := Render("base", ctx)
	for _, want := range []string{
		"- browser: Read before browser work (" + filepath.Join(agent, "rules", "browser.md") + ")",
		"- local: Project rule (",
		"## Rule: always\n\nALWAYS-BODY",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("render missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "Use port 9222") || strings.Contains(rendered, "bare") {
		t.Errorf("rulebook body or undescribed rule leaked:\n%s", rendered)
	}
}

func TestDiscoverTruncatesOversizedAgentsMD(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()
	write(t, filepath.Join(project, "AGENTS.md"), "RULE-START\n"+strings.Repeat("x", maxAgentsBytes*2))
	ctx := Discover(project)
	if len(ctx.AgentsMD) != 1 {
		t.Fatalf("oversized AGENTS.md dropped: %+v", ctx)
	}
	out := Render("base", ctx)
	if !strings.Contains(out, "RULE-START") || !strings.Contains(out, "… (truncated)") {
		t.Fatalf("rendered context lacks the head or the truncation marker")
	}
}

// Render lists a prompt template by path only, so discovery must not keep or
// read its body: a template much larger than the probe comes back with no Text.
func TestDiscoverPromptsKeepOnlyThePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()
	write(t, filepath.Join(project, ".omp", "prompts", "big.md"), "TEMPLATE-BODY\n"+strings.Repeat("x", 4096))
	write(t, filepath.Join(project, ".omp", "prompts", "bin.md"), "a\x00b")
	ctx := Discover(project)
	if len(ctx.Prompts) != 1 || filepath.Base(ctx.Prompts[0].Path) != "big.md" {
		t.Fatalf("prompts = %+v, want only big.md (binary skipped)", ctx.Prompts)
	}
	if ctx.Prompts[0].Text != "" {
		t.Fatalf("prompt body kept: %d bytes", len(ctx.Prompts[0].Text))
	}
}

func TestParseFrontmatterUnterminatedIsNotMetadata(t *testing.T) {
	text := "---\ndescription: header\nbody line\nalwaysApply: true\n"
	meta, body := parseFrontmatter(text)
	if len(meta) != 0 || body != text {
		t.Fatalf("meta = %v, body = %q; an unterminated header must stay text", meta, body)
	}
	meta, body = parseFrontmatter("---\ndescription: d\n---\nrest")
	if meta["description"] != "d" || body != "rest" {
		t.Fatalf("terminated header: meta = %v, body = %q", meta, body)
	}
}

func TestRenderTruncationKeepsValidUTF8(t *testing.T) {
	// An odd-length ASCII prefix puts every cut inside a two-byte rune.
	body := "x" + strings.Repeat("é", maxAgentsBytes)
	out := Render("base", Context{AgentsMD: []Doc{{Path: "a", Text: body}}})
	if !utf8.ValidString(out) || !strings.Contains(out, "… (truncated)") {
		t.Fatalf("per-file cut: valid = %v", utf8.ValidString(out))
	}
	// The remaining-budget cuts leave 100 bytes for the next file or rule.
	fill := []Doc{{Path: "a", Text: strings.Repeat("y", maxAgentsBytes)}, {Path: "b", Text: strings.Repeat("y", maxAgentsBytes)},
		{Path: "c", Text: strings.Repeat("y", maxAgentsBytes)}, {Path: "d", Text: strings.Repeat("y", maxAgentsBytes-100)}}
	next := "x" + strings.Repeat("é", 50)
	out = Render("base", Context{AgentsMD: append(append([]Doc(nil), fill...), Doc{Path: "e", Text: next})})
	if !utf8.ValidString(out) || !strings.Contains(out, "… (truncated)") {
		t.Fatalf("budget cut of a file: valid = %v", utf8.ValidString(out))
	}
	out = Render("base", Context{AgentsMD: fill, Rules: []Rule{{Name: "r", Body: next}}})
	if !utf8.ValidString(out) || !strings.Contains(out, "… (truncated)") {
		t.Fatalf("budget cut of a rule: valid = %v", utf8.ValidString(out))
	}
}

func TestRenderSpentBudgetEmitsNoEmptyRuleHeaders(t *testing.T) {
	var docs []Doc
	for _, name := range []string{"a", "b", "c", "d"} {
		docs = append(docs, Doc{Path: name, Text: strings.Repeat("y", maxAgentsBytes)})
	}
	out := Render("base", Context{AgentsMD: docs, Rules: []Rule{{Name: "r1", Body: "one"}, {Name: "r2", Body: "two"}}})
	if strings.Contains(out, "## Rule:") || strings.Count(out, "size cap reached") != 1 {
		t.Fatalf("spent budget: %d markers, rule headers present = %v", strings.Count(out, "size cap reached"), strings.Contains(out, "## Rule:"))
	}
	// A rule that straddles the budget keeps its head and spends the rest.
	// Size the last document so that exactly 10 bytes of the first rule fit.
	used := len(Render("", Context{AgentsMD: docs[:3]}))
	docs[3].Text = strings.Repeat("y", maxTotalBytes-len(capMarker)-used-len("\n### d\n\n")-1-len("\n## Rule: r1\n\n")-10-len(truncMarker)-1)
	out = Render("base", Context{AgentsMD: docs, Rules: []Rule{{Name: "r1", Body: strings.Repeat("z", 50)}, {Name: "r2", Body: "two"}}})
	if !strings.Contains(out, "## Rule: r1\n\n"+strings.Repeat("z", 10)+"\n… (truncated)") || strings.Contains(out, "## Rule: r2") {
		t.Fatalf("straddling rule:\n%s", out[len(out)-200:])
	}
}

func TestDiscoverProjectRuleAndSkillShadowUserOfSameName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	agent := filepath.Join(home, ".omp", "agent")
	write(t, filepath.Join(agent, "rules", "shared.md"), "---\ndescription: user rule\n---\n")
	write(t, filepath.Join(agent, "skills", "deploy", "SKILL.md"), "---\nname: deploy\ndescription: user skill\n---\n")
	project := t.TempDir()
	write(t, filepath.Join(project, ".omp", "rules", "shared.md"), "---\ndescription: project rule\n---\n")
	write(t, filepath.Join(project, ".omp", "skills", "deploy", "SKILL.md"), "---\nname: deploy\ndescription: project skill\n---\n")

	ctx := Discover(project)
	if len(ctx.Rules) != 1 || !strings.HasPrefix(ctx.Rules[0].Path, project) {
		t.Errorf("rules = %+v, want only the project rule", ctx.Rules)
	}
	if len(ctx.Skills) != 1 || !strings.HasPrefix(ctx.Skills[0].Path, project) {
		t.Errorf("skills = %+v, want only the project skill", ctx.Skills)
	}
}

func TestRenderCountsHeadersAgainstTheCap(t *testing.T) {
	var ctx Context
	for i := 0; i < maxPromptFiles; i++ {
		ctx.Rules = append(ctx.Rules, Rule{Name: "rule-with-a-long-name", Body: strings.Repeat("x", 3000)})
	}
	out := Render("base", ctx)
	if len(out) > len("base")+maxTotalBytes {
		t.Fatalf("rendered %d bytes, %d over the %d cap", len(out), len(out)-len("base")-maxTotalBytes, maxTotalBytes)
	}
	if strings.Count(out, "size cap reached") != 1 {
		t.Fatalf("want one cap marker, got %d", strings.Count(out, "size cap reached"))
	}
}

func TestRenderCapsSkillRuleAndPromptLists(t *testing.T) {
	long := strings.Repeat("d", 4000)
	var ctx Context
	for i := 0; i < maxSkills; i++ {
		ctx.Skills = append(ctx.Skills, Skill{Name: "s", Description: long, Path: "p"})
		ctx.Rules = append(ctx.Rules, Rule{Name: "r", Description: long, Path: "p"})
	}
	out := Render("base", ctx)
	if len(out) > len("base")+maxTotalBytes {
		t.Fatalf("rendered %d bytes, over the %d cap", len(out), maxTotalBytes)
	}
	if strings.Count(out, "size cap reached") != 1 {
		t.Fatalf("want one cap marker, got %d", strings.Count(out, "size cap reached"))
	}
	// Prompt templates share the budget.
	prompts := Context{Prompts: []Doc{{Path: strings.Repeat("p", maxTotalBytes)}, {Path: "second"}}}
	if out := Render("base", prompts); strings.Contains(out, "second") || !strings.Contains(out, "size cap reached") {
		t.Fatalf("prompt list ignored the budget")
	}
}
