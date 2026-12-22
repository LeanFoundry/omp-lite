package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"omp-lite/internal/config"
)

// 256-color styles keep the status line close to omp's theme without assuming
// the terminal supports truecolor. All resets use the shared ansiReset.
const (
	ansiPurple  = "\x1b[38;5;141m"
	ansiMagenta = "\x1b[38;5;213m"
	ansiBlue    = "\x1b[38;5;75m"
	ansiOrange  = "\x1b[38;5;214m"
	ansiGreenL  = "\x1b[38;5;114m"
	ansiRedL    = "\x1b[38;5;203m"
	ansiYellow  = "\x1b[38;5;221m"
	ansiTeal    = "\x1b[38;5;80m"
)

// statusFacts are the inputs a configured status line renders. They are
// gathered from the session on the Bubble Tea update loop so rendering stays
// pure and deterministic.
type statusFacts struct {
	Model        string
	ModelName    string
	Provider     string
	Thinking     string
	Role         string
	Busy         bool
	TurnStarted  time.Time
	Cwd          string
	Home         string
	SessionID    string
	Started      time.Time
	Usage        usageTotals
	TokenRate    float64
	APIDuration  time.Duration
	LastTurn     time.Duration
	Cost         float64
	CostKnown    bool
	Context      int
	ContextLimit int
	Git          *gitFacts
	Subagents    int // running subagents, shown as omp's badge
	Quota        *statusQuota
}

type gitFacts struct {
	Branch    string
	Staged    int
	Unstaged  int
	Untracked int
	Added     int
	Removed   int
}

func (g gitFacts) dirty() bool {
	return g.Staged > 0 || g.Unstaged > 0 || g.Untracked > 0
}

var statusPresets = map[string]struct{ left, right []string }{
	"default": {
		left: []string{"mode", "path", "git", "model", "context_pct", "usage", "token_rate", "cost", "time_spent", "time", "diff"},
	},
	"minimal": {
		left:  []string{"path", "git"},
		right: []string{"context_pct"},
	},
	"compact": {
		left: []string{"mode", "path", "git", "model", "context_pct", "usage", "token_rate", "cost", "time_spent", "time", "diff"},
	},
	"full": {
		left:  []string{"path", "git", "hostname", "model", "mode", "cost", "context_pct"},
		right: []string{"usage", "cache_hit", "token_rate", "time_spent", "time"},
	},
	"nerd": {
		left:  []string{"path", "git", "hostname", "model", "mode", "session", "diff"},
		right: []string{"usage", "cache_read", "cache_write", "token_rate", "cost", "context_pct", "context_total", "time_spent", "time"},
	},
	"ascii": {
		left:  []string{"path", "git", "model", "context_pct", "usage", "cost"},
		right: []string{"time_spent", "time"},
	},
	"custom": {
		// The Custom preset keeps the user's path/branch/model left side and
		// adds the live usage cluster omp shows after a turn. The git segment
		// shows only the branch dirty marker here; the explicit diff segment
		// carries the line counts. `mode` comes first so the working indicator
		// stays visible when the rest of the row has to shrink.
		left:  []string{"mode", "path", "git", "model"},
		right: []string{"context_pct", "usage", "token_rate", "cost", "time_spent", "diff"},
	},
}

// applyStatusDefaults fills the preset's segment options unless the user set
// the same option explicitly. It mirrors omp's default path/model/git look.
func applyStatusDefaults(preset string, cfg config.StatusLineConfig) config.StatusLineConfig {
	opts := cfg.SegmentOptions
	if opts.Model.ShowThinkingLevel == nil {
		opts.Model.ShowThinkingLevel = boolPtr(true)
	}
	if opts.Model.MaxLength == 0 {
		opts.Model.MaxLength = 24
	}
	if opts.Path.Abbreviate == nil {
		opts.Path.Abbreviate = boolPtr(true)
	}
	if opts.Path.StripWorkPrefix == nil {
		opts.Path.StripWorkPrefix = boolPtr(true)
	}
	if opts.Path.MaxLength == 0 {
		opts.Path.MaxLength = 32
	}
	if preset == "custom" {
		// The captured omp target shows the branch dirty marker and the
		// separate diff cluster, not staged/unstaged/untracked counts.
		if opts.Git.ShowStaged == nil {
			opts.Git.ShowStaged = boolPtr(false)
		}
		if opts.Git.ShowUnstaged == nil {
			opts.Git.ShowUnstaged = boolPtr(false)
		}
		if opts.Git.ShowUntracked == nil {
			opts.Git.ShowUntracked = boolPtr(false)
		}
	}
	cfg.SegmentOptions = opts
	if preset == "default" || preset == "compact" {
		cfg.CompactThinkingLevel = true
	}
	return cfg
}

func boolPtr(value bool) *bool { return &value }

// renderedSegment is one non-empty status segment before joining.
type renderedSegment struct {
	name string
	text string
}

// renderStatusLine builds the configured status line. Segments without native
// facts render empty and are dropped, so a preset copied from omp still works.
//
// The right cluster is fitted first. On a narrow terminal it keeps the usage
// and context facts the user asked for, while low-priority left segments are
// dropped; the wide layout still shows the full path/git/model row.
func renderStatusLine(cfg config.StatusLineConfig, facts statusFacts, width int) string {
	preset := cfg.Preset
	if preset == "" {
		preset = "default"
	}
	segments, ok := statusPresets[preset]
	if !ok {
		segments = statusPresets["default"]
		preset = "default"
	}
	cfg = applyStatusDefaults(preset, cfg)
	leftNames := segments.left
	rightNames := segments.right
	if len(cfg.LeftSegments) > 0 {
		leftNames = cfg.LeftSegments
	}
	if len(cfg.RightSegments) > 0 {
		rightNames = cfg.RightSegments
	}
	sep := statusSeparator(cfg.Separator)
	left := renderSegmentItems(leftNames, cfg, facts)
	right := renderSegmentItems(rightNames, cfg, facts)
	if facts.Subagents > 0 {
		// omp leads the right group with the running-subagent badge,
		// whatever segments the preset lists.
		badge := renderedSegment{name: "subagent_badge", text: ansiCyan + "👥 " + strconv.Itoa(facts.Subagents) + ansiReset}
		right = append([]renderedSegment{badge}, right...)
	}
	if len(left) == 0 && len(right) == 0 {
		return ""
	}
	leftText := joinStatusSegments(left, sep, preset, true)
	rightText := joinStatusSegments(right, sep, preset, false)
	if leftText == "" && rightText == "" {
		return ""
	}
	if leftText == "" {
		return rightText
	}
	if rightText == "" {
		return leftText
	}
	// Preserve the exact wide layout, including padding between clusters.
	if displayWidth(leftText)+displayWidth(rightText) <= width {
		return leftText + strings.Repeat(" ", width-displayWidth(leftText)-displayWidth(rightText)) + rightText
	}
	// Narrow layout: reserve the live working marker, fit the right cluster
	// by priority, then fit the other left segments in the remaining cells.
	// This prevents ellipsizeStyled from cutting either the working indicator
	// or the usage/cost cluster off the end of the line.
	// Keep the working marker and model label even when the right cluster is
	// wide enough to consume the whole row on its own.
	reservedWidth := 0
	reservedCount := 0
	for _, item := range left {
		if item.name == "mode" || item.name == "model" {
			reservedWidth += displayWidth(item.text)
			reservedCount++
		}
	}
	if reservedCount > 1 {
		reservedWidth += (reservedCount - 1) * displayWidth(sep)
	}
	rightBudget := width
	if reservedWidth > 0 {
		rightBudget -= reservedWidth + displayWidth(sep)
	}
	if rightBudget < 0 {
		rightBudget = 0
	}
	right = selectSegments(right, rightBudget, sep, rightPriority)
	rightText = joinStatusSegments(right, sep, preset, false)
	leftBudget := width - displayWidth(rightText)
	if rightText != "" && displayWidth(sep) > 0 {
		leftBudget -= displayWidth(sep)
	}
	left = selectSegments(left, leftBudget, sep, leftPriority)
	leftText = joinStatusSegments(left, sep, preset, true)
	switch {
	case leftText == "":
		return rightText
	case rightText == "":
		return leftText
	default:
		return leftText + sep + rightText
	}
}

func renderSegmentItems(names []string, cfg config.StatusLineConfig, facts statusFacts) []renderedSegment {
	items := make([]renderedSegment, 0, len(names))
	for _, name := range names {
		if last := len(items) - 1; name == "git" && last >= 0 && items[last].name == "path" && branchIsDirectory(facts) {
			// The path already names the branch: move only its dirty mark there.
			git := *facts.Git
			if show := cfg.SegmentOptions.Git.ShowBranch; git.dirty() && (show == nil || *show) {
				items[last].text += ansiMagenta + "*" + ansiReset
			}
			git.Branch = ""
			facts.Git = &git
		}
		if text := renderSegment(name, cfg, facts); text != "" {
			items = append(items, renderedSegment{name: name, text: text})
		}
		if name == "usage" {
			if text := quotaSegment(facts.Quota); text != "" {
				items = append(items, renderedSegment{name: "usage_quota", text: text})
			}
		}
	}
	return items
}

// branchIsDirectory reports whether the branch is named like the working
// directory, as in a worktree per branch.
func branchIsDirectory(facts statusFacts) bool {
	return facts.Git != nil && facts.Git.Branch != "" && facts.Git.Branch == filepath.Base(facts.Cwd)
}

func joinSegments(items []renderedSegment, sep string) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, item.text)
	}
	return strings.Join(parts, sep)
}

// joinStatusSegments keeps the custom preset's omp grouping: path and branch
// share a dim dot, the model follows a bar, and the context/usage/rate/cost
// cluster is space-separated from the time cluster. Other presets keep the
// configured separator everywhere.
func joinStatusSegments(items []renderedSegment, sep, preset string, left bool) string {
	if preset != "custom" || len(items) == 0 {
		return joinSegments(items, sep)
	}
	var b strings.Builder
	for index, item := range items {
		if index > 0 {
			prev := items[index-1]
			switch {
			case left && prev.name == "path" && item.name == "git":
				b.WriteString(ansiDim + " · " + ansiReset)
			case left && item.name == "model" && (prev.name == "path" || prev.name == "git"):
				b.WriteString(sep)
			case left && prev.name == "mode":
				b.WriteString(sep)
			case !left && isUsageCluster(prev.name) && isUsageCluster(item.name):
				b.WriteString(" ")
			case !left && isTimeCluster(item.name):
				b.WriteString(sep)
			case !left && isTimeCluster(prev.name):
				b.WriteString(" ")
			default:
				b.WriteString(sep)
			}
		}
		b.WriteString(item.text)
	}
	return b.String()
}

func isUsageCluster(name string) bool {
	switch name {
	case "context_pct", "context_total", "usage", "usage_quota", "token_total", "token_in", "token_out", "cache_read", "cache_write", "cache", "cache_hit", "token_rate", "cost":
		return true
	}
	return false
}

func isTimeCluster(name string) bool {
	return name == "time_spent" || name == "time" || name == "diff"
}

// selectSegments keeps the highest-priority segments that fit the budget,
// then restores their configured display order.
func selectSegments(items []renderedSegment, budget int, sep string, priority func(string) int) []renderedSegment {
	if budget <= 0 || len(items) == 0 {
		return nil
	}
	type ranked struct {
		index int
		item  renderedSegment
	}
	ordered := make([]ranked, 0, len(items))
	for index, item := range items {
		ordered = append(ordered, ranked{index: index, item: item})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		pi, pj := priority(ordered[i].item.name), priority(ordered[j].item.name)
		if pi != pj {
			return pi > pj
		}
		return ordered[i].index < ordered[j].index
	})
	chosen := make(map[int]bool, len(items))
	used := 0
	sepWidth := displayWidth(sep)
	for _, candidate := range ordered {
		cost := displayWidth(candidate.item.text)
		if used > 0 {
			cost += sepWidth
		}
		if used+cost <= budget {
			chosen[candidate.index] = true
			used += cost
		}
	}
	out := make([]renderedSegment, 0, len(chosen))
	for index, item := range items {
		if chosen[index] {
			out = append(out, item)
		}
	}
	return out
}

func leftPriority(name string) int {
	switch name {
	case "mode":
		return 100
	case "model":
		return 90
	case "git":
		return 85
	case "path":
		return 80
	case "pi", "vim":
		return 70
	case "hostname":
		return 60
	default:
		return 10
	}
}

func rightPriority(name string) int {
	switch name {
	case "subagent_badge":
		return 110
	case "usage", "usage_quota", "token_total", "token_in", "token_out":
		return 100
	case "context_pct", "context_total":
		return 95
	case "cost":
		return 90
	case "token_rate":
		return 50
	case "time_spent", "time":
		return 45
	case "diff":
		return 40
	default:
		return 10
	}
}

func statusSeparator(style string) string {
	switch style {
	case "slash":
		return " / "
	case "ascii":
		return " | "
	case "pipe":
		return " | "
	case "block":
		return " █ "
	case "none":
		return " "
	case "powerline", "powerline-thin":
		return " │ "
	default:
		return " | "
	}
}

// segmentText makes untrusted text (cwd, model name, hostname, session id) safe
// for the single-row status line.
func segmentText(s string) string {
	return strings.ReplaceAll(sanitize(s), "\n", " ")
}

func renderSegment(name string, cfg config.StatusLineConfig, facts statusFacts) string {
	switch name {
	case "pi":
		return ansiAccent + "omp-lite" + ansiReset
	case "vim":
		return ""
	case "hostname":
		host, err := os.Hostname()
		if err != nil {
			return ""
		}
		return ansiDim + segmentText(host) + ansiReset
	case "model":
		return ansiBlue + segmentText(modelSegment(cfg, facts)) + ansiReset
	case "mode":
		if facts.Busy {
			return ansiCyan + "● working " + busyElapsed(facts.TurnStarted) + ansiReset
		}
		return ""
	case "stream":
		if facts.Busy {
			return ansiCyan + "working " + busyElapsed(facts.TurnStarted) + ansiReset
		}
		return ""
	case "path":
		path := pathSegment(cfg.SegmentOptions.Path, facts.Cwd, facts.Home)
		if path == "" {
			return ""
		}
		return ansiPurple + segmentText(path) + ansiReset
	case "git":
		body := gitSegment(cfg.SegmentOptions.Git, facts.Git)
		if body == "" {
			return ""
		}
		return ansiMagenta + body + ansiReset
	case "diff":
		if facts.Git == nil || (facts.Git.Added == 0 && facts.Git.Removed == 0) {
			return ""
		}
		out := ansiDim + "✎ " + ansiReset
		if facts.Git.Added > 0 {
			out += ansiGreenL + fmt.Sprintf("+%d", facts.Git.Added) + ansiReset
		}
		if facts.Git.Removed > 0 {
			if facts.Git.Added > 0 {
				out += ansiDim + "·" + ansiReset
			}
			out += ansiRedL + fmt.Sprintf("-%d", facts.Git.Removed) + ansiReset
		}
		return out
	case "session":
		if facts.SessionID == "" {
			return ""
		}
		return ansiDim + "session " + segmentText(shortSession(facts.SessionID)) + ansiReset
	case "session_name":
		if facts.SessionID == "" {
			return ""
		}
		return ansiDim + segmentText(shortSession(facts.SessionID)) + ansiReset
	case "token_in":
		if facts.Usage.inputTokens == 0 {
			return ""
		}
		return ansiGreenL + formatTokens(facts.Usage.inputTokens) + ansiReset
	case "token_out":
		if facts.Usage.outputTokens == 0 {
			return ""
		}
		return ansiYellow + formatTokens(facts.Usage.outputTokens) + ansiReset
	case "token_total":
		total := facts.Usage.inputTokens + facts.Usage.outputTokens
		if total == 0 {
			return ""
		}
		return ansiGreenL + "Σ" + formatTokens(total) + ansiReset
	case "token_rate":
		rate := facts.TokenRate
		if rate == 0 && facts.Usage.outputTokens > 0 && !facts.Started.IsZero() {
			// Direct render tests supply no sampled rate; keep the historical
			// session-average fallback for that case only.
			elapsed := time.Since(facts.Started).Seconds()
			if elapsed >= 1 {
				rate = float64(facts.Usage.outputTokens) / elapsed
			}
		}
		if rate <= 0 {
			return ""
		}
		if rate >= 10 {
			return ansiYellow + fmt.Sprintf("%.0ft/s", rate) + ansiReset
		}
		return ansiYellow + fmt.Sprintf("%.1ft/s", rate) + ansiReset
	case "cache_read":
		if facts.Usage.cacheReadTokens == 0 {
			return ""
		}
		return ansiTeal + formatTokens(facts.Usage.cacheReadTokens) + ansiReset
	case "cache_write":
		if facts.Usage.cacheWriteTokens == 0 {
			return ""
		}
		return ansiTeal + formatTokens(facts.Usage.cacheWriteTokens) + ansiReset
	case "cache":
		total := facts.Usage.cacheReadTokens + facts.Usage.cacheWriteTokens
		if total == 0 {
			return ""
		}
		return ansiTeal + "cache " + formatTokens(total) + ansiReset
	case "cache_hit":
		denom := facts.Usage.inputTokens + facts.Usage.cacheReadTokens
		if denom == 0 {
			return ""
		}
		pct := float64(facts.Usage.cacheReadTokens) * 100 / float64(denom)
		return ansiTeal + fmt.Sprintf("%.0f%% cached", pct) + ansiReset
	case "usage":
		miss := facts.Usage.inputTokens + facts.Usage.cacheWriteTokens
		if miss == 0 && facts.Usage.outputTokens == 0 && facts.Usage.cacheReadTokens == 0 {
			return ""
		}
		parts := []string{
			ansiGreenL + formatTokens(facts.Usage.cacheReadTokens) + ansiReset,
			ansiYellow + formatTokens(miss) + ansiReset,
			ansiTeal + formatTokens(facts.Usage.outputTokens) + ansiReset,
		}
		return ansiDim + "Σ" + ansiReset + strings.Join(parts, ansiDim+"·"+ansiReset)
	case "cost":
		if !facts.CostKnown {
			return ""
		}
		return ansiGreenL + formatCost(facts.Cost) + ansiReset
	case "context_pct":
		if facts.ContextLimit <= 0 {
			return ""
		}
		pct := 0
		if facts.Context > 0 {
			pct = facts.Context * 100 / facts.ContextLimit
		}
		color := ansiGreenL
		if pct >= 80 {
			color = ansiRedL
		} else if pct >= 50 {
			color = ansiYellow
		}
		glyph := "♨ "
		if facts.Usage.cacheReadTokens+facts.Usage.cacheWriteTokens == 0 {
			glyph = "▤ " // no request of this session used the prompt cache
		}
		return ansiOrange + glyph + ansiReset + color + fmt.Sprintf("%d%%", pct) + ansiReset
	case "context_total":
		if facts.ContextLimit <= 0 {
			return ""
		}
		return ansiTeal + formatTokens(int64(facts.Context)) + "/" + formatTokens(int64(facts.ContextLimit)) + ansiReset
	case "time_spent":
		out := ansiTeal + "⏱ " + formatDuration(time.Since(facts.Started)) + ansiReset
		if facts.APIDuration > 0 {
			out += " " + ansiTeal + "⇄ " + formatDuration(facts.APIDuration) + ansiReset
		}
		if !facts.Busy && facts.LastTurn > 0 {
			out += " " + ansiDim + "■" + formatTurn(facts.LastTurn) + ansiReset
		}
		return out
	case "time":
		format := facts.TimeFormat(cfg.SegmentOptions.Time)
		return ansiDim + "◷" + time.Now().Format(format) + ansiReset
	case "status":
		if facts.Busy {
			return ansiCyan + "working" + ansiReset
		}
		return ansiDim + "idle" + ansiReset
	case "pr", "subagents", "collab", "tree":
		return ""
	default:
		return ""
	}
}

func (f statusFacts) TimeFormat(options config.StatusLineTimeOptions) string {
	format := "15:04"
	if options.Format == "12h" {
		format = "3:04 PM"
	}
	if options.ShowSeconds != nil && *options.ShowSeconds {
		if options.Format == "12h" {
			format = "3:04:05 PM"
		} else {
			format = "15:04:05"
		}
	}
	return format
}

func modelSegment(cfg config.StatusLineConfig, facts statusFacts) string {
	options := cfg.SegmentOptions.Model
	name := facts.ModelName
	if name == "" {
		name = facts.Model
	}
	if strings.HasPrefix(name, "Claude ") {
		name = strings.TrimPrefix(name, "Claude ")
	}
	switch options.Display {
	case "id":
		name = facts.Model
	case "full":
		if facts.Model != "" && facts.Model != name {
			name = facts.Model + " (" + name + ")"
		}
	}
	if options.MaxLength > 0 {
		name = middleClip(name, options.MaxLength)
	}
	showThinking := true
	if options.ShowThinkingLevel != nil {
		showThinking = *options.ShowThinkingLevel
	}
	showProvider := false
	if options.ShowProvider != nil {
		showProvider = *options.ShowProvider
	}
	if showProvider && facts.Provider != "" {
		switch {
		case strings.HasPrefix(name, facts.Provider+"/"):
			// Display "full" already carries the provider.
		case strings.Contains(name, "/"):
			name += " (" + facts.Provider + ")"
		default:
			name = facts.Provider + "/" + name
		}
	}
	if showThinking && facts.Thinking != "" && facts.Thinking != "off" {
		if glyph := thinkingGlyph(facts.Thinking); glyph != "" {
			name += " " + glyph
		}
	}
	return name
}

// thinkingGlyph maps the omp effort levels to the same circle glyphs the
// status-line extension uses.
func thinkingGlyph(level string) string {
	switch strings.ToLower(level) {
	case "off", "minimal":
		return "○"
	case "auto":
		return "◌"
	case "low":
		return "◔"
	case "medium":
		return "◑"
	case "high":
		return "◕"
	case "xhigh":
		return "●"
	case "max":
		return "◉"
	default:
		return "●"
	}
}

func pathSegment(options config.StatusLinePathOptions, cwd, home string) string {
	if cwd == "" {
		return ""
	}
	path := cwd
	abbreviate := true
	if options.Abbreviate != nil {
		abbreviate = *options.Abbreviate
	}
	if options.StripWorkPrefix != nil && *options.StripWorkPrefix {
		if home != "" {
			work := filepath.Join(home, "work")
			if strings.HasPrefix(path, work+"/") {
				path = strings.TrimPrefix(path, work+"/")
			}
		}
	}
	if abbreviate && home != "" && (path == home || strings.HasPrefix(path, home+"/")) {
		path = "~" + strings.TrimPrefix(path, home)
	}
	if options.MaxLength > 0 {
		path = abbreviatePath(path, options.MaxLength)
	}
	return path
}

// abbreviatePath keeps the root (~ or /) and the trailing directories that
// fit: ~/…/native/omp-lite. A last directory too long on its own is cut.
func abbreviatePath(path string, max int) string {
	if max <= 0 || displayWidth(path) <= max {
		return path
	}
	parts := strings.Split(path, "/")
	last := len(parts) - 1
	if last >= 2 {
		tail := parts[last]
		for i := last - 1; i > 0; i-- {
			longer := parts[i] + "/" + tail
			if displayWidth(parts[0]+"/…/"+longer) > max {
				break
			}
			tail = longer
		}
		path = parts[0] + "/…/" + tail
	}
	if displayWidth(path) > max {
		return trimStyled(path, max-1) + "…"
	}
	return path
}

func gitSegment(options config.StatusLineGitOptions, git *gitFacts) string {
	if git == nil {
		return ""
	}
	showBranch := true
	if options.ShowBranch != nil {
		showBranch = *options.ShowBranch
	}
	showStaged := true
	if options.ShowStaged != nil {
		showStaged = *options.ShowStaged
	}
	showUnstaged := true
	if options.ShowUnstaged != nil {
		showUnstaged = *options.ShowUnstaged
	}
	showUntracked := true
	if options.ShowUntracked != nil {
		showUntracked = *options.ShowUntracked
	}
	parts := make([]string, 0, 4)
	if showBranch && git.Branch != "" {
		branch := middleClip(git.Branch, 18)
		if git.dirty() {
			branch += "*"
		}
		parts = append(parts, branch)
	}
	if showStaged && git.Staged > 0 {
		parts = append(parts, fmt.Sprintf("+%d", git.Staged))
	}
	if showUnstaged && git.Unstaged > 0 {
		parts = append(parts, fmt.Sprintf("~%d", git.Unstaged))
	}
	if showUntracked && git.Untracked > 0 {
		parts = append(parts, fmt.Sprintf("?%d", git.Untracked))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ")
}

// middleClip keeps the beginning and end of a long branch name.
func middleClip(s string, limit int) string {
	runes := []rune(s)
	if limit <= 2 || len(runes) <= limit {
		return s
	}
	keep := limit - 3
	left := keep / 2
	right := keep - left
	return string(runes[:left]) + "..." + string(runes[len(runes)-right:])
}

func shortSession(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

// busyElapsed is the live-turn timer shown next to the working marker.
func busyElapsed(started time.Time) string {
	if started.IsZero() {
		return ""
	}
	return formatTurn(time.Since(started))
}

// formatTurn is formatDuration with the seconds kept below an hour: 2m05s.
func formatTurn(d time.Duration) string {
	if d < time.Minute || d >= time.Hour {
		return formatDuration(d)
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	hours := int(d.Hours())
	minutes := int(d.Minutes()) % 60
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

// readGitFacts fills the git segment with one bounded git call. A missing
// repository, missing git, or timeout leaves the segment empty.
func readGitFacts(cwd string) *gitFacts {
	if cwd == "" {
		return nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	output, ok := runGitBounded(cwd, nil, "status", "--porcelain", "--branch")
	if !ok {
		return nil
	}
	facts := &gitFacts{}
	lines := strings.Split(strings.TrimRight(string(output), "\n"), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			branch := strings.TrimPrefix(line, "## ")
			branch = strings.TrimPrefix(branch, "No commits yet on ")
			if idx := strings.Index(branch, "..."); idx >= 0 {
				branch = branch[:idx]
			}
			if idx := strings.Index(branch, " "); idx >= 0 {
				branch = branch[:idx]
			}
			if branch == "HEAD" { // detached: show the commit
				id, _ := runGitBounded(cwd, nil, "rev-parse", "--short=7", "HEAD")
				branch = strings.TrimSpace(string(id))
			}
			facts.Branch = branch
			continue
		}
		if len(line) < 3 {
			continue
		}
		x, y := line[0], line[1]
		if x == '?' && y == '?' {
			facts.Untracked++
			continue
		}
		if x != ' ' && x != '?' {
			facts.Staged++
		}
		if y != ' ' && y != '?' {
			facts.Unstaged++
		}
	}
	if facts.Staged > 0 || facts.Unstaged > 0 {
		facts.Added, facts.Removed = gitDiffNumstat(cwd)
	}
	return facts
}

// gitDiffNumstat sums tracked line changes for the diff segment. HEAD includes
// staged and unstaged edits; a repository without commits falls back to the
// working-tree diff.
func gitDiffNumstat(cwd string) (added, removed int) {
	output, ok := runGitBounded(cwd, nil, "diff", "--numstat", "HEAD")
	if !ok {
		output, ok = runGitBounded(cwd, nil, "diff", "--numstat")
	}
	if !ok {
		return 0, 0
	}
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			continue
		}
		a, errA := strconv.Atoi(fields[0])
		r, errR := strconv.Atoi(fields[1])
		if errA == nil {
			added += a
		}
		if errR == nil {
			removed += r
		}
	}
	return added, removed
}

// runGitBounded runs one read-only git command with a short deadline so the
// status tick can never stall the TUI on a slow filesystem.
func runGitBounded(cwd string, extraEnv []string, args ...string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", cwd}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	cmd.Env = append(cmd.Env, extraEnv...)
	// A git child that outlives the kill must not keep Output waiting on the pipes.
	cmd.WaitDelay = 250 * time.Millisecond
	output, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	return output, true
}
