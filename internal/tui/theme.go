package tui

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"
)

// Additional SGR attributes used by the Markdown renderer. Foreground colours
// are reused from transcript.go/statusline.go; no style here sets a background
// color so the terminal's own background is always preserved.
const (
	ansiBold      = "\x1b[1m"
	ansiItalic    = "\x1b[3m"
	ansiUnderline = "\x1b[4m"
	ansiStrike    = "\x1b[9m"
)

// tone selects a semantic foreground colour for rendered text.
type tone int

const (
	toneNone tone = iota
	toneAccent
	toneHeading
	toneCode
	toneLink
	toneQuote
	toneDim
)

// mdStyle is a stack of attributes for one inline span. It is intentionally
// small and value-typed so tokens can carry their style without allocations.
type mdStyle struct {
	bold      bool
	dim       bool
	italic    bool
	underline bool
	strike    bool
	tone      tone
}

// with layers other over s. Attributes combine; a non-zero tone wins so a link
// inside emphasis keeps the link colour while gaining the emphasis attribute.
func (s mdStyle) with(other mdStyle) mdStyle {
	s.bold = s.bold || other.bold
	s.dim = s.dim || other.dim
	s.italic = s.italic || other.italic
	s.underline = s.underline || other.underline
	s.strike = s.strike || other.strike
	if other.tone != toneNone {
		s.tone = other.tone
	}
	return s
}

// code returns the opening SGR sequence for s. It returns "" for the zero
// style and in plain mode so callers never emit an empty escape pair.
func (s mdStyle) code(plain bool) string {
	if plain {
		return ""
	}
	var b strings.Builder
	if s.bold {
		b.WriteString(ansiBold)
	}
	if s.dim {
		b.WriteString(ansiDim)
	}
	if s.italic {
		b.WriteString(ansiItalic)
	}
	if s.underline {
		b.WriteString(ansiUnderline)
	}
	if s.strike {
		b.WriteString(ansiStrike)
	}
	switch s.tone {
	case toneAccent:
		b.WriteString(themeColor(ansiAccent, 75, 97, 175, 239))
	case toneHeading:
		b.WriteString(themeColor(ansiCyan, 80, 86, 182, 194))
	case toneCode:
		b.WriteString(themeColor(ansiCyan, 114, 152, 195, 121))
	case toneLink:
		b.WriteString(themeColor(ansiBlue, 75, 97, 175, 239))
	case toneQuote, toneDim:
		b.WriteString(ansiDim)
	}
	return b.String()
}

// colorDepth is the terminal's ANSI colour capability. The constants are the
// SGR forms, not the palette: semantic tones choose a 16-, 256- or truecolor
// sequence per depth.
type colorDepth int

const (
	color16 colorDepth = iota
	color256
	colorTrue
)

func terminalColorDepth() colorDepth {
	term := strings.ToLower(os.Getenv("TERM"))
	colorterm := strings.ToLower(os.Getenv("COLORTERM"))
	if strings.Contains(colorterm, "truecolor") || strings.Contains(colorterm, "24bit") {
		return colorTrue
	}
	if strings.Contains(term, "256color") {
		return color256
	}
	return color16
}

// themeColor returns the depth-appropriate SGR sequence. The 16-color value is
// passed as a ready SGR; 256 and truecolor values are channel numbers.
func themeColor(sgr16 string, index, r, g, b int) string {
	switch terminalColorDepth() {
	case colorTrue:
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", r, g, b)
	case color256:
		return fmt.Sprintf("\x1b[38;5;%dm", index)
	default:
		return sgr16
	}
}

// forcePlain is set by SetPlain for callers (the --plain flag path) that
// already know styling must be disabled.
var forcePlain atomic.Bool

// SetPlain enables or disables unstyled Markdown output. It is safe to call
// before Run; NO_COLOR and TERM=dumb are still honoured independently.
func SetPlain(on bool) { forcePlain.Store(on) }

// PlainMode reports whether rendered text must contain no ANSI styling. A
// present NO_COLOR (per no-color.org) or a dumb terminal forces plain output.
func PlainMode() bool {
	if forcePlain.Load() {
		return true
	}
	if os.Getenv("NO_COLOR") != "" {
		return true
	}
	return os.Getenv("TERM") == "dumb"
}

// markdownStyleSet names the semantic elements the renderer styles. Keeping
// them in one value makes the plain-mode switch a single place.
type markdownStyleSet struct {
	heading1   mdStyle
	heading2   mdStyle
	heading3   mdStyle
	paragraph  mdStyle
	strong     mdStyle
	emphasis   mdStyle
	strike     mdStyle
	code       mdStyle
	link       mdStyle
	quote      mdStyle
	listMarker mdStyle
	tableHead  mdStyle
	tableRule  mdStyle
	dim        mdStyle
}

func currentMarkdownStyles() markdownStyleSet {
	return markdownStyleSet{
		heading1:   mdStyle{tone: toneAccent},
		heading2:   mdStyle{bold: true, tone: toneHeading},
		heading3:   mdStyle{bold: true},
		paragraph:  mdStyle{},
		strong:     mdStyle{bold: true},
		emphasis:   mdStyle{italic: true},
		strike:     mdStyle{strike: true},
		code:       mdStyle{tone: toneCode},
		link:       mdStyle{tone: toneLink, underline: true},
		quote:      mdStyle{tone: toneQuote},
		listMarker: mdStyle{tone: toneDim},
		tableHead:  mdStyle{bold: true},
		tableRule:  mdStyle{tone: toneDim},
		dim:        mdStyle{tone: toneDim},
	}
}
