package tui

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

const (
	previewMaxBytes  = 5 << 20
	previewMaxPixels = 40_000_000 // declared width*height; decoders allocate all of it
	previewMaxCols   = 80
	previewMaxRows   = 24 // terminal cells; each cell carries two pixel rows
)

var (
	pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	jpegSOI      = []byte{0xff, 0xd8, 0xff}
)

// renderPreview chooses ANSI cells or, when the runtime says the terminal
// cannot show them or plain mode forbids ANSI, a metadata line with the saved
// path and dimensions.
func (m *model) renderPreview(path string) ([]string, error) {
	if !PlainMode() && (m.rt == nil || m.rt.PreviewImages == nil || m.rt.PreviewImages()) {
		return renderImageFile(path)
	}
	img, size, err := loadImageFile(path)
	if err != nil {
		return nil, err
	}
	bounds := img.Bounds()
	dim, reset := ansiDim, ansiReset
	if PlainMode() {
		dim, reset = "", ""
	}
	return []string{fmt.Sprintf("%simage %s (%dx%d, %d bytes)%s",
		dim, path, bounds.Dx(), bounds.Dy(), size, reset)}, nil
}

func (m *model) resolveImagePath(spec string) (string, error) {
	spec = strings.TrimSpace(strings.Trim(spec, "\"'"))
	if spec == "" {
		return "", fmt.Errorf("preview: empty path")
	}
	if strings.HasPrefix(spec, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			spec = filepath.Join(home, spec[2:])
		}
	}
	var candidates []string
	if filepath.IsAbs(spec) {
		candidates = []string{spec}
	} else {
		// The session cwd comes first: the model read the file relative to it.
		if m.rt != nil && m.rt.Session != nil && m.rt.Session.Header().Cwd != "" {
			candidates = append(candidates, filepath.Join(m.rt.Session.Header().Cwd, spec))
		}
		candidates = append(candidates, spec)
		if m.rt != nil && m.rt.Session != nil {
			header := m.rt.Session.Header()
			if header.Cwd != "" {
				candidates = append(candidates, filepath.Join(header.Cwd, spec))
			}
			dir := m.rt.Session.Dir()
			candidates = append(candidates, filepath.Join(dir, spec), filepath.Join(dir, "artifacts", spec))
		}
		if cwd, err := os.Getwd(); err == nil {
			candidates = append(candidates, filepath.Join(cwd, spec))
		}
	}
	seen := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("preview: %s not found", spec)
}

// loadImageFile validates the size and format before decoding. Only PNG and
// JPEG are accepted; every other format gets an explicit rejection.
func loadImageFile(path string) (image.Image, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, fmt.Errorf("preview: %s: %v", path, err)
	}
	if info.Size() > previewMaxBytes {
		return nil, 0, fmt.Errorf("preview: %s is %d bytes, over the %d MiB preview cap", path, info.Size(), previewMaxBytes>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("preview: %s: %v", path, err)
	}
	if int64(len(data)) > previewMaxBytes {
		return nil, 0, fmt.Errorf("preview: %s is %d bytes, over the %d MiB preview cap", path, len(data), previewMaxBytes>>20)
	}
	var decodeConfig func(io.Reader) (image.Config, error)
	var decode func(io.Reader) (image.Image, error)
	switch {
	case bytes.HasPrefix(data, pngSignature):
		decodeConfig, decode = png.DecodeConfig, png.Decode
	case bytes.HasPrefix(data, jpegSOI):
		decodeConfig, decode = jpeg.DecodeConfig, jpeg.Decode
	default:
		return nil, 0, fmt.Errorf("preview: %s is not PNG or JPEG (only PNG and JPEG previews are supported)", path)
	}
	// The header alone says how big the bitmap will be; check it before the
	// decoder allocates it.
	var img image.Image
	cfg, err := decodeConfig(bytes.NewReader(data))
	if err == nil {
		if int64(cfg.Width)*int64(cfg.Height) > previewMaxPixels {
			return nil, 0, fmt.Errorf("preview: %s is %dx%d, over the %d million pixel preview cap", path, cfg.Width, cfg.Height, previewMaxPixels/1_000_000)
		}
		img, err = decode(bytes.NewReader(data))
	}
	if err != nil {
		return nil, 0, fmt.Errorf("preview: decode %s: %v", path, err)
	}
	return img, info.Size(), nil
}

func renderImageFile(path string) ([]string, error) {
	img, _, err := loadImageFile(path)
	if err != nil {
		return nil, err
	}
	return renderHalfBlocks(img, previewMaxCols, previewMaxRows), nil
}

// renderHalfBlocks samples the image with nearest-neighbour into at most
// maxCols x maxRows terminal cells, preserving the source aspect ratio. Each
// cell is a "▀" whose foreground is the upper pixel and background the lower.
func renderHalfBlocks(img image.Image, maxCols, maxRows int) []string {
	if img == nil || maxCols < 1 || maxRows < 1 {
		return nil
	}
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW < 1 || srcH < 1 {
		return nil
	}
	scale := math.Min(1, math.Min(float64(maxCols)/float64(srcW), float64(maxRows*2)/float64(srcH)))
	cols := int(math.Round(float64(srcW) * scale))
	if cols < 1 {
		cols = 1
	}
	if cols > maxCols {
		cols = maxCols
	}
	pixelRows := int(math.Round(float64(srcH) * scale))
	if pixelRows < 1 {
		pixelRows = 1
	}
	if pixelRows > maxRows*2 {
		pixelRows = maxRows * 2
	}
	cells := (pixelRows + 1) / 2
	if cells > maxRows {
		cells = maxRows
	}
	out := make([]string, 0, cells)
	for cy := range cells {
		var line strings.Builder
		topRow := 2 * cy
		bottomRow := topRow + 1
		for cx := range cols {
			sx := bounds.Min.X + int((float64(cx)+0.5)*float64(srcW)/float64(cols))
			if sx >= bounds.Max.X {
				sx = bounds.Max.X - 1
			}
			topY := bounds.Min.Y + int((float64(topRow)+0.5)*float64(srcH)/float64(pixelRows))
			if topY >= bounds.Max.Y {
				topY = bounds.Max.Y - 1
			}
			bottomY := bounds.Min.Y + int((float64(bottomRow)+0.5)*float64(srcH)/float64(pixelRows))
			if bottomY >= bounds.Max.Y {
				bottomY = bounds.Max.Y - 1
			}
			tr, tg, tb, _ := img.At(sx, topY).RGBA()
			br, bg, bb, _ := img.At(sx, bottomY).RGBA()
			fmt.Fprintf(&line, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀",
				tr>>8, tg>>8, tb>>8, br>>8, bg>>8, bb>>8)
		}
		line.WriteString(ansiReset)
		out = append(out, line.String())
	}
	return out
}

var imagePathPattern = regexp.MustCompile(`(?i)[A-Za-z0-9_./~:-][^\s()\[\]{}"'<>]*\.(?:png|jpe?g)`)

// previewMsg is the decoded image for the row numbered id.
type previewMsg struct {
	id     int
	failed rowKind // what the row turns into on an error
	lines  []string
	err    error
}

// queuePreview appends an empty image row and queues the decode that fills it:
// a large image takes too long to decode inside Update.
func (m *model) queuePreview(path string, failed rowKind) {
	m.previews++
	id := m.previews
	m.rows = append(m.rows, row{kind: rowImage, preview: id})
	m.queued = append(m.queued, func() tea.Msg {
		lines, err := m.renderPreview(path)
		return previewMsg{id: id, failed: failed, lines: lines, err: err}
	})
}

// finishPreview fills the waiting row, unless the transcript has dropped it.
func (m *model) finishPreview(msg previewMsg) {
	for i := range m.rows {
		if m.rows[i].preview != msg.id {
			continue
		}
		if msg.err != nil {
			m.rows[i] = row{kind: msg.failed, text: msg.err.Error()}
		} else {
			m.rows[i] = row{kind: rowImage, image: msg.lines}
		}
		return
	}
}

// previewFromToolResult appends an image row when a read result is an image
// payload whose "[image <path> ...]" header names a renderable PNG or JPEG. A
// path that exists but is rejected reports the reason; text and directory
// results that merely mention an image are ignored.
func (m *model) previewFromToolResult(content string) {
	header, _, _ := strings.Cut(content, "\n")
	if !strings.HasPrefix(header, "[image ") {
		return
	}
	for _, match := range imagePathPattern.FindAllString(header, 8) {
		spec := strings.TrimRight(match, ".,;:")
		path, err := m.resolveImagePath(spec)
		if err != nil {
			continue
		}
		m.queuePreview(path, rowInfo)
		return
	}
}
