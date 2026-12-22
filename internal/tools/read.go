package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"omp-lite/internal/agent"
	"omp-lite/internal/imgtools"
	"omp-lite/internal/prompts"
)

const (
	maxReadSource = 8 << 20
	maxReadOutput = 128 << 10
	maxImageBytes = 20 << 20
	// Providers refuse an image over 5 MB encoded or 8000 pixels on a side,
	// and a refused one stays in the history and fails every later request.
	maxSentImage  = 3_750_000
	maxImageSide  = 8000
	maxDirEntries = 500
)

type readHandler struct {
	snapshots *snapshotStore
}

type readArgs struct {
	Path   string `json:"path"`
	Offset int    `json:"offset"`
	Limit  int    `json:"limit"`
	Raw    bool   `json:"raw"`
}

const readSchema = `{
  "type": "object",
  "properties": {
    "path": {"type": "string"},
    "offset": {"type": "integer", "minimum": 1},
    "limit": {"type": "integer", "minimum": 1},
    "raw": {"type": "boolean"}
  },
  "required": ["path"],
  "additionalProperties": false
}`

func (h *readHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:        "read",
		Label:       "Read",
		Description: "Read a text file, directory listing, or image. Paths may carry an inline :N-M, :N+K, :N, or :raw selector.",
		Schema:      readSchema,
		Approval:    "read",
	}
}

func (h *readHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args readArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("read: invalid arguments: %v", err), IsError: true}, nil
	}
	pathSpec, selector := splitReadSelector(args.Path)
	pathSpec, err := resolveContextURL(pathSpec, tc.Cwd)
	if err != nil {
		return agent.ToolResult{Content: "read: " + err.Error(), IsError: true}, nil
	}
	path, err := resolvePath(tc, pathSpec)
	if err != nil {
		return agent.ToolResult{Content: "read: " + err.Error(), IsError: true}, nil
	}
	if selector != "" {
		offset, limit, rawFlag, selErr := resolveReadSelector(selector)
		if selErr != nil {
			return agent.ToolResult{Content: "read: " + selErr.Error(), IsError: true}, nil
		}
		if offset != 0 {
			args.Offset = offset
		}
		if limit > 0 {
			args.Limit = limit
		}
		if rawFlag {
			args.Raw = true
		}
	}
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{Content: "read: canceled", IsError: true}, nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("read: %s: %v", displayPath(tc, path), err), IsError: true}, nil
	}
	if info.IsDir() {
		return readDirectory(tc, path, info)
	}
	if !info.Mode().IsRegular() {
		return agent.ToolResult{Content: fmt.Sprintf("read: refusing to read special file %s (%s)", displayPath(tc, path), info.Mode().Type()), IsError: true}, nil
	}
	if info.Size() > maxImageBytes && isImagePath(path) {
		return agent.ToolResult{Content: fmt.Sprintf("read: image %s is %d bytes, over the %d-byte cap", displayPath(tc, path), info.Size(), maxImageBytes), IsError: true}, nil
	}

	limit := int64(maxReadSource)
	truncatedSource := false
	if info.Size() > maxReadSource {
		truncatedSource = true
	}
	file, err := os.Open(path)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("read: %s: %v", displayPath(tc, path), err), IsError: true}, nil
	}
	data, total, readErr := readSource(file, info.Size(), limit)
	file.Close()
	if readErr != nil {
		return agent.ToolResult{Content: fmt.Sprintf("read: %s: %v", displayPath(tc, path), readErr), IsError: true}, nil
	}
	if total > limit {
		truncatedSource = true
	}

	if isImageData(path, data) {
		if truncatedSource {
			return agent.ToolResult{Content: fmt.Sprintf("read: image %s is %d bytes, too large to return inline (limit %d bytes)", displayPath(tc, path), info.Size(), maxSentImage), IsError: true}, nil
		}
		return readImage(tc, path, data)
	}
	if looksBinary(data) {
		return agent.ToolResult{Content: fmt.Sprintf("read: %s looks binary (NUL bytes); use grep for content search", displayPath(tc, path)), IsError: true}, nil
	}

	if len(data) == 0 {
		return agent.ToolResult{Content: fmt.Sprintf("read: %s is empty", displayPath(tc, path))}, nil
	}
	text := string(data)
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" && strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	var snapshot fileSnapshot
	if !truncatedSource {
		snapshot = h.snapshots.record(path, text)
	}

	start := 1
	end := len(lines)
	if args.Offset < 0 {
		// "-N" selector: the last N lines.
		start = len(lines) + args.Offset + 1
		if start < 1 {
			start = 1
		}
	} else if args.Offset > 0 {
		start = args.Offset
	}
	if start > len(lines) {
		if len(lines) == 0 {
			return agent.ToolResult{Content: fmt.Sprintf("read: %s is empty", displayPath(tc, path))}, nil
		}
		return agent.ToolResult{Content: fmt.Sprintf("read: offset %d is past the end of %s (%d lines)", start, displayPath(tc, path), len(lines)), IsError: true}, nil
	}
	if args.Limit > 0 && args.Limit < end-start+1 {
		end = start + args.Limit - 1
	}

	display := displayPath(tc, path)
	var body strings.Builder
	if !args.Raw {
		tag := snapshot.Tag
		if tag == "" {
			tag = SnapshotTag(text)
		}
		fmt.Fprintf(&body, "[%s#%s]\n", display, tag)
	}
	for number := start; number <= end; number++ {
		line := lines[number-1]
		if args.Raw {
			body.WriteString(line)
			if number != end || strings.HasSuffix(text, "\n") {
				body.WriteByte('\n')
			}
		} else {
			fmt.Fprintf(&body, "%d:%s\n", number, line)
		}
	}
	if truncatedSource {
		fmt.Fprintf(&body, "\n… source truncated at %d MiB (file is %d bytes)\n", maxReadSource>>20, info.Size())
	}
	if end < len(lines) && !args.Raw {
		fmt.Fprintf(&body, "… %d more lines\n", len(lines)-end)
	}
	output := capOutput(tc, "read-"+filepath.Base(path)+".txt", body.String(), maxReadOutput)
	return agent.ToolResult{Content: output}, nil
}

func readDirectory(tc *Context, path string, info os.FileInfo) (agent.ToolResult, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("read: %s: %v", displayPath(tc, path), err), IsError: true}, nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var body strings.Builder
	fmt.Fprintf(&body, "directory %s (%d entries)\n", displayPath(tc, path), len(entries))
	for i, entry := range entries {
		if i >= maxDirEntries {
			fmt.Fprintf(&body, "… %d more entries\n", len(entries)-maxDirEntries)
			break
		}
		name := entry.Name()
		if entry.IsDir() {
			name += "/"
		}
		body.WriteString(name)
		body.WriteByte('\n')
	}
	return agent.ToolResult{Content: capOutput(tc, "read-dir.txt", body.String(), maxReadOutput)}, nil
}

// readImage returns the header the TUI preview parses, with the image itself
// as a part for the model.
func readImage(tc *Context, path string, data []byte) (agent.ToolResult, error) {
	if len(data) > maxSentImage {
		return agent.ToolResult{Content: fmt.Sprintf("read: image %s is %d bytes, too large to return inline (limit %d bytes)", displayPath(tc, path), len(data), maxSentImage), IsError: true}, nil
	}
	mime := http.DetectContentType(data)
	header := fmt.Sprintf("[image %s (%s, %d bytes)]", displayPath(tc, path), mime, len(data))
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return agent.ToolResult{Content: header + "\nNot shown: models take only PNG, JPEG, GIF and WebP."}, nil
	}
	size, _, err := image.DecodeConfig(bytes.NewReader(data))
	if mime == "image/webp" { // the standard library has no WebP decoder
		if size.Width, size.Height, err = imgtools.WebPDimensions(data); err != nil {
			return agent.ToolResult{Content: fmt.Sprintf("read: image %s: %v", displayPath(tc, path), err), IsError: true}, nil
		}
	}
	if err == nil && max(size.Width, size.Height) > maxImageSide {
		return agent.ToolResult{Content: fmt.Sprintf("read: image %s is %dx%d pixels, over the %d-pixel limit", displayPath(tc, path), size.Width, size.Height, maxImageSide), IsError: true}, nil
	}
	return agent.ToolResult{Content: header, Image: &agent.ContentPart{Type: "image", MediaType: mime, Data: base64.StdEncoding.EncodeToString(data)}}, nil
}

// splitReadSelector peels a trailing :range or :raw selector from a path.
// resolveContextURL maps omp's rule://<name> and skill://<name> to the file
// that discovery lists in the system prompt; other paths pass through.
func resolveContextURL(spec, cwd string) (string, error) {
	scheme, name, ok := strings.Cut(spec, "://")
	if !ok || (scheme != "rule" && scheme != "skill") {
		return spec, nil
	}
	found := prompts.Discover(cwd)
	if scheme == "rule" {
		for _, rule := range found.Rules {
			if rule.Name == name {
				return rule.Path, nil
			}
		}
	} else {
		for _, skill := range found.Skills {
			if skill.Name == name {
				return skill.Path, nil
			}
		}
	}
	return "", fmt.Errorf("no %s named %q", scheme, name)
}

func splitReadSelector(raw string) (string, string) {
	index := strings.LastIndexByte(raw, ':')
	if index <= 0 || index == len(raw)-1 {
		return raw, ""
	}
	// Windows drive letters: C:\... has a one-letter prefix.
	if index == 1 && len(raw) > 2 && (raw[2] == '\\' || raw[2] == '/') {
		return raw, ""
	}
	sel := raw[index+1:]
	if strings.EqualFold(sel, "raw") {
		return raw[:index], "raw"
	}
	if looksLikeLineRange(sel) {
		return raw[:index], sel
	}
	return raw, ""
}

func looksLikeLineRange(sel string) bool {
	if sel == "" {
		return false
	}
	for _, r := range sel {
		if (r < '0' || r > '9') && r != '-' && r != '+' && r != ',' {
			return false
		}
	}
	return strings.ContainsAny(sel, "0123456789")
}

// resolveReadSelector converts a selector into offset/limit/raw.
func resolveReadSelector(sel string) (int, int, bool, error) {
	if strings.EqualFold(sel, "raw") {
		return 0, 0, true, nil
	}
	if strings.Contains(sel, ",") {
		// A comma list is served as the span from its lowest to its highest line.
		start, end, open := 0, 0, false
		for _, part := range strings.Split(sel, ",") {
			offset, limit, _, err := resolveReadSelector(strings.TrimSpace(part))
			if err != nil || offset < 1 {
				return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
			}
			if start == 0 || offset < start {
				start = offset
			}
			if limit == 0 || limit > math.MaxInt-offset {
				open = true
			} else {
				end = max(end, offset+limit-1)
			}
		}
		if open {
			return start, 0, false, nil
		}
		return start, end - start + 1, false, nil
	}
	if strings.HasPrefix(sel, "-") {
		count, err := strconv.Atoi(sel[1:])
		if err != nil || count < 1 {
			return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
		}
		return -count, 0, false, nil // negative offset = last N lines
	}
	if strings.Contains(sel, "+") {
		parts := strings.SplitN(sel, "+", 2)
		start, err := strconv.Atoi(parts[0])
		if err != nil || start < 1 {
			return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
		}
		count, err := strconv.Atoi(parts[1])
		if err != nil || count < 1 {
			return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
		}
		return start, count, false, nil
	}
	if strings.Contains(sel, "-") {
		parts := strings.SplitN(sel, "-", 2)
		start, err := strconv.Atoi(parts[0])
		if err != nil || start < 1 {
			return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
		}
		if parts[1] == "" {
			return start, 0, false, nil
		}
		end, err := strconv.Atoi(parts[1])
		if err != nil || end < start {
			return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
		}
		return start, end - start + 1, false, nil
	}
	line, err := strconv.Atoi(sel)
	if err != nil || line < 1 {
		return 0, 0, false, fmt.Errorf("invalid line selector %q", sel)
	}
	return line, 1, false, nil
}

func looksBinary(data []byte) bool {
	window := data
	if len(window) > 8*1024 {
		window = window[:8*1024]
	}
	return strings.IndexByte(string(window), 0) >= 0
}

func isImagePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg", ".ico", ".avif", ".tiff", ".tif":
		return true
	}
	return false
}

func isImageData(path string, data []byte) bool {
	if !isImagePath(path) {
		return false
	}
	if len(data) < 8 {
		return false
	}
	if strings.HasPrefix(string(data), "\x89PNG") || strings.HasPrefix(string(data), "\xff\xd8\xff") {
		return true
	}
	return strings.HasPrefix(string(data), "GIF8") || (len(data) > 12 && string(data[8:12]) == "WEBP") || strings.HasPrefix(string(data), "BM")
}

// readSource reads r, keeping the first limit bytes, and stops once it has
// seen a byte past the limit. total counts the bytes read, so a file that grew
// after Stat shows as total > limit. A failure other than io.EOF is returned
// instead of a short prefix.
func readSource(r io.Reader, size, limit int64) ([]byte, int64, error) {
	data := make([]byte, 0, minInt64(size, limit))
	buf := make([]byte, 64*1024)
	var total int64
	for {
		n, err := r.Read(buf)
		if n > 0 {
			total += int64(n)
			room := limit - int64(len(data))
			if room > 0 {
				data = append(data, buf[:min(int64(n), room)]...)
			}
		}
		if err == io.EOF || (err == nil && total > limit) {
			return data, total, nil
		}
		if err != nil {
			return nil, total, err
		}
	}
}

func minInt64(a, b int64) int {
	if a < 0 {
		return 0
	}
	if a < b {
		return int(a)
	}
	return int(b)
}
