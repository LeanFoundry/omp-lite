package tui

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ModelOption is one row of the Alt+P model picker.
type ModelOption struct {
	Selector      string // provider/model
	Name          string // display name; matched by the filter, empty = none
	ContextWindow int    // tokens; 0 = unknown
	CostIn        float64
	CostOut       float64       // USD per million tokens; both zero = free
	Efforts       []string      // supported thinking efforts; empty = no level to pick
	Thinking      string        // level the model starts with; empty = off
	TTFT          time.Duration // recorded average time to first token; 0 = no samples
	TPS           float64       // recorded output tokens per second; 0 = no samples
	// RequiresEffort marks a model that has no "off" level.
	RequiresEffort bool
}

const modelPickVisible = 10

// thinkingLevelNames are the suffixes a model key can carry after ":".
var thinkingLevelNames = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true,
	"high": true, "xhigh": true, "max": true, "auto": true, "inherit": true,
}

// modelPickState is the session-only model picker opened by Alt+P or a bare
// /model.
type modelPickState struct {
	opts         []ModelOption
	query        string
	index        int // into the filtered rows
	top          int // first visible filtered row
	levels       map[string]string
	current      string // selector of the active model
	currentLevel string
}

// splitThinkingSuffix splits "provider/model:level" into selector and level. A
// model id may itself contain ":", so only a known level name is a suffix.
func splitThinkingSuffix(key string) (selector, level string) {
	if i := strings.LastIndex(key, ":"); i >= 0 && thinkingLevelNames[key[i+1:]] {
		return key[:i], key[i+1:]
	}
	return key, ""
}

// openModelPick opens the picker on the current model. It reports false when
// this build has no model list or cannot switch models.
func (m *model) openModelPick() bool {
	if m.rt == nil || m.rt.Models == nil || m.rt.SetModel == nil {
		return false
	}
	opts := m.rt.Models()
	if len(opts) == 0 {
		m.rows = append(m.rows, row{kind: rowInfo, text: "no models are configured to pick from"})
		return true
	}
	p := &modelPickState{opts: opts, levels: map[string]string{}}
	p.current, p.currentLevel = splitThinkingSuffix(m.modelKey)
	for i, o := range opts {
		if o.Selector == p.current {
			p.index = i
			break
		}
	}
	p.scrollIntoView(len(opts))
	m.modelPick = p
	return true
}

// filtered returns the option indexes matching the query, in list order.
func (p *modelPickState) filtered() []int {
	query := strings.ToLower(p.query)
	var out []int
	for i, o := range p.opts {
		if query == "" || strings.Contains(strings.ToLower(o.Selector), query) || strings.Contains(strings.ToLower(o.Name), query) {
			out = append(out, i)
		}
	}
	return out
}

func (p *modelPickState) scrollIntoView(rows int) {
	if p.index < p.top {
		p.top = p.index
	}
	if p.index >= p.top+modelPickVisible {
		p.top = p.index - modelPickVisible + 1
	}
	if p.top > rows-modelPickVisible {
		p.top = rows - modelPickVisible
	}
	if p.top < 0 {
		p.top = 0
	}
}

// selected is the highlighted option, or nil when the filter matches nothing.
func (p *modelPickState) selected() *ModelOption {
	rows := p.filtered()
	if p.index < 0 || p.index >= len(rows) {
		return nil
	}
	return &p.opts[rows[p.index]]
}

// steps are the levels ←/→ walk for a model: off (unless the model requires an
// effort), then its efforts. A model without efforts has none.
func (o ModelOption) steps() []string {
	if len(o.Efforts) == 0 {
		return nil
	}
	var steps []string
	if !o.RequiresEffort {
		steps = append(steps, "off")
	}
	for _, e := range o.Efforts {
		if e != "off" {
			steps = append(steps, e)
		}
	}
	return steps
}

// level is the level shown for an option, and the one Enter sends: the one
// picked with ←/→, else the session's for the current model, else the model's
// own default, else its first step. A session level outside the model's steps (auto, or
// one the model lacks) stays as it is until ←/→ steps it.
func (p *modelPickState) level(o ModelOption) string {
	if l, ok := p.levels[o.Selector]; ok {
		return l
	}
	level := o.Thinking
	if o.Selector == p.current {
		level = p.currentLevel
	}
	if level == "" {
		if steps := o.steps(); len(steps) > 0 {
			return steps[0]
		}
		return "off"
	}
	return level
}

func (p *modelPickState) stepLevel(delta int) {
	o := p.selected()
	if o == nil {
		return
	}
	steps := o.steps()
	if len(steps) == 0 {
		return
	}
	at := 0
	for i, step := range steps {
		if step == p.level(*o) {
			at = i
		}
	}
	at += delta
	if at < 0 || at >= len(steps) {
		return
	}
	p.levels[o.Selector] = steps[at]
}

func (m *model) modelPickView(width int) []string {
	p := m.modelPick
	if p == nil {
		return nil
	}
	if width < 30 {
		width = 30
	}
	title := ansiAccent + "Switch Model" + ansiReset
	if o := p.selected(); o != nil && len(o.steps()) > 0 {
		title += ansiDim + " · thinking " + p.level(*o) + ansiReset
	}
	out := []string{title, trimStyled(ansiAccent+"> "+ansiReset+sanitize(p.query)+"_", width)}
	rows := p.filtered()
	if len(rows) == 0 {
		out = append(out, ansiDim+"  no matching models"+ansiReset)
	}
	top := minInt(p.top, len(rows))
	end := minInt(top+modelPickVisible, len(rows))
	priceW := 0
	for _, i := range rows[top:end] {
		priceW = maxInt(priceW, displayWidth(modelPrice(p.opts[i])))
	}
	// prefix, name, gap, then ttft, tps, ctx and price columns.
	nameW := width - 2 - 1 - (4 + 1 + 6 + 2 + 4 + 2 + priceW)
	for r := top; r < end; r++ {
		o := p.opts[rows[r]]
		prefix, style := "  ", ""
		if r == p.index {
			prefix, style = "❯ ", ansiAccent
		}
		name, mark := sanitize(o.Selector), ""
		if o.Selector == p.current {
			mark = " ●"
		}
		name = truncatePlain(name, maxInt(nameW-displayWidth(mark), 1))
		pad := strings.Repeat(" ", maxInt(nameW-displayWidth(name)-displayWidth(mark), 0))
		cols := fmt.Sprintf("%4s %6s  %4s  %s", modelTTFT(o.TTFT), modelTPS(o.TPS), modelContext(o.ContextWindow), modelPrice(o))
		line := style + prefix + name + ansiReset
		if mark != "" {
			line += ansiGreen + mark + ansiReset
		}
		out = append(out, trimStyled(line+pad+" "+ansiDim+cols+ansiReset, width))
	}
	return append(out, trimStyled(ansiDim+"↑/↓ models · ↵ use for this session · ←/→ thinking · esc close"+ansiReset, width))
}

func (m *model) modelPickKey(key tea.KeyMsg) tea.Cmd {
	p := m.modelPick
	if p == nil {
		return nil
	}
	rows := p.filtered()
	switch key.Type {
	case tea.KeyUp:
		if p.index > 0 {
			p.index--
		}
	case tea.KeyDown:
		if p.index+1 < len(rows) {
			p.index++
		}
	case tea.KeyLeft:
		p.stepLevel(-1)
	case tea.KeyRight:
		p.stepLevel(1)
	case tea.KeyEnter:
		if o := p.selected(); o != nil {
			m.modelPick = nil
			selector := o.Selector
			if level, ok := p.levels[selector]; ok {
				selector += ":" + level
			} else if selector == p.current && p.currentLevel != "" {
				selector += ":" + p.currentLevel
			}
			m.switchModel(selector)
		}
	case tea.KeyEsc, tea.KeyCtrlC:
		m.modelPick = nil
	case tea.KeyBackspace:
		if r := []rune(p.query); len(r) > 0 {
			p.query = string(r[:len(r)-1])
			p.index, p.top = 0, 0
		}
	case tea.KeySpace:
		p.query += " "
		p.index, p.top = 0, 0
	case tea.KeyRunes:
		if !key.Alt {
			p.query += strings.ReplaceAll(sanitize(string(key.Runes)), "\n", "")
			p.index, p.top = 0, 0
		}
	}
	p.scrollIntoView(len(p.filtered()))
	return nil
}

func modelTTFT(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if s := d.Seconds(); s >= 10 {
		return strconv.Itoa(int(math.Round(s))) + "s"
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func modelTPS(tps float64) string {
	switch {
	case tps <= 0:
		return ""
	case tps >= 10:
		return strconv.Itoa(int(math.Round(tps))) + "t/s"
	}
	return fmt.Sprintf("%.1ft/s", tps)
}

// modelContext renders a context window as 272k or 1M.
func modelContext(tokens int) string {
	switch {
	case tokens <= 0:
		return ""
	case tokens >= 1_000_000:
		return trimNumber(float64(tokens)/1_000_000, 1) + "M"
	}
	return strconv.Itoa(int(math.Round(float64(tokens)/1000))) + "k"
}

// modelPrice renders the input/output price per million tokens.
func modelPrice(o ModelOption) string {
	if o.CostIn == 0 && o.CostOut == 0 {
		return "free"
	}
	return "$" + trimNumber(o.CostIn, 3) + "/" + trimNumber(o.CostOut, 3)
}

func trimNumber(v float64, decimals int) string {
	scale := math.Pow10(decimals)
	return strconv.FormatFloat(math.Round(v*scale)/scale, 'f', -1, 64)
}
