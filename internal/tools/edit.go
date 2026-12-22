package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"omp-lite/internal/agent"
)

type editHandler struct {
	snapshots *snapshotStore
}

type editArgs struct {
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
	Input      string `json:"input"`
}

const editSchema = `{
  "type": "object",
  "properties": {
    "path": {"type": "string"},
    "old_string": {"type": "string"},
    "new_string": {"type": "string"},
    "replace_all": {"type": "boolean"},
    "input": {"type": "string"}
  },
  "additionalProperties": false
}`

// checkUnchanged fails when another writer changed the file after preflight
// read it, so the commit does not clobber that change.
func checkUnchanged(path, original string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(data) != original {
		return fmt.Errorf("changed since it was read; re-read the file and retry")
	}
	return nil
}

// restoreWritten puts the original content back into files this call wrote,
// except those another writer has changed since; it returns their display names.
func restoreWritten(written []*editTarget) []string {
	var skipped []string
	for i := len(written) - 1; i >= 0; i-- {
		if checkUnchanged(written[i].path, written[i].updated) != nil {
			skipped = append(skipped, written[i].display)
			continue
		}
		_ = writeAtomic(written[i].path, []byte(written[i].original), 0o644)
	}
	return skipped
}

func (h *editHandler) Tool() agent.Tool {
	return agent.Tool{
		Name:  "edit",
		Label: "Edit",
		Description: "Edit files by exact replacement (path + old_string + new_string) or by a hashline patch (input). " +
			"Hashline rows: PUT <N:/PUT >N:/PUT N:/PUT N-M: with +TEXT payload, CUT N, and [path#TAG] sections.",
		Schema:   editSchema,
		Approval: "write",
	}
}

func (h *editHandler) Execute(ctx context.Context, raw json.RawMessage, tc *Context) (agent.ToolResult, error) {
	var args editArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("edit: invalid arguments: %v", err), IsError: true}, nil
	}
	if err := ctx.Err(); err != nil {
		return agent.ToolResult{Content: "edit: canceled", IsError: true}, nil
	}
	if strings.TrimSpace(args.Input) != "" {
		return h.executeHashline(ctx, tc, args)
	}
	if args.Path == "" {
		return agent.ToolResult{Content: "edit: provide either `input` (hashline patch) or `path` with `old_string`/`new_string`", IsError: true}, nil
	}
	return h.executeReplace(ctx, tc, args)
}

// --- exact replacement ------------------------------------------------------

func (h *editHandler) executeReplace(ctx context.Context, tc *Context, args editArgs) (agent.ToolResult, error) {
	if args.OldString == "" {
		return agent.ToolResult{Content: "edit: old_string must not be empty; use write to create a file", IsError: true}, nil
	}
	if args.OldString == args.NewString {
		return agent.ToolResult{Content: "edit: old_string and new_string are identical; nothing to do", IsError: true}, nil
	}
	path, err := resolvePath(tc, args.Path)
	if err != nil {
		return agent.ToolResult{Content: "edit: " + err.Error(), IsError: true}, nil
	}
	display := displayPath(tc, path)
	info, err := os.Stat(path)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, err), IsError: true}, nil
	}
	if !info.Mode().IsRegular() {
		return agent.ToolResult{Content: fmt.Sprintf("edit: %s is not a regular file", display), IsError: true}, nil
	}
	if info.Size() > maxReadSource {
		return agent.ToolResult{Content: fmt.Sprintf("edit: %s is %d bytes; the native editor caps reads at %d MiB", display, info.Size(), maxReadSource>>20), IsError: true}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, err), IsError: true}, nil
	}
	text := string(data)
	if stale := h.staleReason(display, path, text, ""); stale != "" {
		return agent.ToolResult{Content: "edit: " + stale, IsError: true}, nil
	}
	old, replacement := args.OldString, args.NewString
	count := strings.Count(text, old)
	// Strings written with LF also match CRLF lines, and take the file's
	// dominant ending. A \r in either one means the caller chose the endings.
	if !strings.Contains(old+replacement, "\r") {
		if crlf := strings.ReplaceAll(old, "\n", "\r\n"); count == 0 {
			old, count = crlf, strings.Count(text, crlf)
		}
		replacement = strings.ReplaceAll(replacement, "\n", lineEnding(text))
	}
	if count == 0 {
		return agent.ToolResult{Content: notFoundMessage(display, text, args.OldString), IsError: true}, nil
	}
	if count > 1 && !args.ReplaceAll {
		return agent.ToolResult{Content: ambiguousMessage(display, text, args.OldString, count), IsError: true}, nil
	}
	updated := strings.Replace(text, old, replacement, 1)
	if args.ReplaceAll {
		updated = strings.ReplaceAll(text, old, replacement)
	}
	first := firstChangedLine(text, old)
	err = checkUnchanged(path, text)
	if err == nil {
		err = writeAtomic(path, []byte(updated), 0o644)
	}
	if err != nil {
		return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, err), IsError: true}, nil
	}
	snap := h.snapshots.record(path, updated)
	message := fmt.Sprintf("edited %s (%d replacement", display, count)
	if args.ReplaceAll {
		message += "s"
	}
	message += fmt.Sprintf(", first changed line %d, snapshot #%s)", first, snap.Tag)
	return agent.ToolResult{Content: message}, nil
}

func notFoundMessage(display, text, old string) string {
	firstLine := strings.SplitN(strings.ReplaceAll(old, "\r\n", "\n"), "\n", 2)[0]
	needle := strings.TrimSpace(firstLine)
	if needle != "" {
		for index, line := range strings.Split(text, "\n") {
			if strings.Contains(strings.TrimSpace(line), needle) {
				return fmt.Sprintf("edit: old_string was not found in %s; line %d contains its first line %q — check the surrounding whitespace and the rest of the block", display, index+1, needle)
			}
		}
	}
	return fmt.Sprintf("edit: old_string was not found in %s (%d lines); no line contains even its first line %q", display, strings.Count(text, "\n")+1, needle)
}

func ambiguousMessage(display, text, old string, count int) string {
	needle := strings.TrimSpace(strings.SplitN(strings.ReplaceAll(old, "\r\n", "\n"), "\n", 2)[0])
	var lines []int
	for index, line := range strings.Split(text, "\n") {
		if needle != "" && strings.Contains(strings.TrimSpace(line), needle) {
			lines = append(lines, index+1)
		}
	}
	if len(lines) > 10 {
		lines = lines[:10]
	}
	location := ""
	if len(lines) > 0 {
		parts := make([]string, len(lines))
		for i, line := range lines {
			parts[i] = fmt.Sprintf("%d", line)
		}
		location = fmt.Sprintf(" (first line appears at lines %s)", strings.Join(parts, ", "))
	}
	return fmt.Sprintf("edit: old_string occurs %d times in %s%s; include more context or pass replace_all", count, display, location)
}

func firstChangedLine(original, old string) int {
	index := strings.Index(original, old)
	if index < 0 {
		return 0
	}
	return strings.Count(original[:index], "\n") + 1
}

// staleReason returns a user-visible explanation when the file advanced past
// the last snapshot, or "" when the edit may proceed.
func (h *editHandler) staleReason(display, path, current, suppliedTag string) string {
	currentTag := SnapshotTag(current)
	if suppliedTag != "" && suppliedTag != currentTag {
		reason := fmt.Sprintf("%s is stale: patch is anchored to #%s but the file is now #%s", display, suppliedTag, currentTag)
		if old, ok := h.snapshots.findTag(path, suppliedTag); ok && old.Hash != hashText(current) {
			reason += "; the tag matches an older in-session snapshot, and snapshot recovery is not available in the native editor — re-read the file and apply the patch again"
		}
		return reason
	}
	if previous, ok := h.snapshots.latest(path); ok && previous.Complete && previous.Hash != hashText(current) {
		return fmt.Sprintf("%s changed since it was read (snapshot #%s, current #%s); re-read the file before editing",
			display, previous.Tag, currentTag)
	}
	return ""
}

// --- hashline ---------------------------------------------------------------

type editTarget struct {
	path      string
	display   string
	tag       string
	original  string
	updated   string
	edits     int
	firstLine int
}

func (h *editHandler) executeHashline(ctx context.Context, tc *Context, args editArgs) (agent.ToolResult, error) {
	sections, err := ParseHashlineSections(args.Input)
	if err != nil {
		return agent.ToolResult{Content: "edit: " + err.Error(), IsError: true}, nil
	}
	if len(sections) == 0 {
		return agent.ToolResult{Content: "edit: the hashline patch has no file sections or edits", IsError: true}, nil
	}

	// Group same-path sections so anchors stay relative to one snapshot.
	type group struct {
		path   string
		tag    string
		parsed *HLPatch
	}
	groups := map[string]*group{}
	var order []string
	for _, section := range sections {
		rawPath := section.Path
		if strings.TrimSpace(rawPath) == "" {
			rawPath = args.Path
		}
		if strings.TrimSpace(rawPath) == "" {
			return agent.ToolResult{Content: "edit: a hashline section has no path; add a [path#TAG] header or pass `path`", IsError: true}, nil
		}
		path, resolveErr := resolvePath(tc, rawPath)
		if resolveErr != nil {
			return agent.ToolResult{Content: "edit: " + resolveErr.Error(), IsError: true}, nil
		}
		g, ok := groups[path]
		if !ok {
			g = &group{path: path, tag: section.Tag, parsed: &HLPatch{}}
			groups[path] = g
			order = append(order, path)
		} else if g.tag == "" {
			g.tag = section.Tag
		}
		if g.tag != "" && section.Tag != "" && g.tag != section.Tag {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s has sections with different snapshot tags (#%s and #%s)", displayPath(tc, path), g.tag, section.Tag), IsError: true}, nil
		}
		// Line is section-relative; shift it past the earlier sections so
		// each hunk keeps a distinct line for the overlap check.
		offset := 0
		for _, edit := range g.parsed.Edits {
			offset = max(offset, edit.Line)
		}
		for _, edit := range section.Parsed.Edits {
			edit.Line += offset
			g.parsed.Edits = append(g.parsed.Edits, edit)
		}
		g.parsed.Warnings = append(g.parsed.Warnings, section.Parsed.Warnings...)
		g.parsed.Aborted = g.parsed.Aborted || section.Parsed.Aborted
	}

	targets := make([]*editTarget, 0, len(order))
	// Preflight: read, check staleness, and apply every patch before writing
	// any file, so a bad section cannot leave a half-applied batch.
	for _, path := range order {
		g := groups[path]
		display := displayPath(tc, path)
		info, statErr := os.Stat(path)
		if statErr != nil {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, statErr), IsError: true}, nil
		}
		if !info.Mode().IsRegular() {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s is not a regular file", display), IsError: true}, nil
		}
		if info.Size() > maxReadSource {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s is %d bytes; the native editor caps reads at %d MiB", display, info.Size(), maxReadSource>>20), IsError: true}, nil
		}
		if len(g.parsed.Edits) == 0 {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s: the patch has no edits", display), IsError: true}, nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, readErr), IsError: true}, nil
		}
		current := string(data)
		if stale := h.staleReason(display, path, current, g.tag); stale != "" {
			return agent.ToolResult{Content: "edit: " + stale, IsError: true}, nil
		}
		if overlapErr := rejectOverlaps(g.parsed); overlapErr != nil {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, overlapErr), IsError: true}, nil
		}
		applied, applyErr := ApplyHashlineText(current, g.parsed)
		if applyErr != nil {
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v", display, applyErr), IsError: true}, nil
		}
		first := 0
		if applied.FirstChangedLine != nil {
			first = *applied.FirstChangedLine
		}
		targets = append(targets, &editTarget{
			path: path, display: display, tag: g.tag, original: current,
			updated: applied.Text, edits: len(g.parsed.Edits), firstLine: first,
		})
	}

	// Commit. If a later write fails, restore the already-written files.
	written := make([]*editTarget, 0, len(targets))
	for _, target := range targets {
		err := checkUnchanged(target.path, target.original)
		if err == nil {
			err = writeAtomic(target.path, []byte(target.updated), 0o644)
		}
		if err != nil {
			note := "earlier files in the batch were restored"
			if skipped := restoreWritten(written); len(skipped) > 0 {
				note = "not restored because they changed after this call wrote them: " + strings.Join(skipped, ", ")
			}
			return agent.ToolResult{Content: fmt.Sprintf("edit: %s: %v (%s)", target.display, err, note), IsError: true}, nil
		}
		written = append(written, target)
	}
	var messages []string
	tags := make([]string, 0, len(targets))
	for _, target := range targets {
		snap := h.snapshots.record(target.path, target.updated)
		tags = append(tags, snap.Tag)
		messages = append(messages, fmt.Sprintf("%s (%d edits, first changed line %d, snapshot #%s)", target.display, target.edits, target.firstLine, snap.Tag))
	}
	sort.Strings(messages)
	content := "edited " + strings.Join(messages, "; ")
	var warned []string
	for _, path := range order {
		for _, warning := range groups[path].parsed.Warnings {
			if !slices.Contains(warned, warning) {
				warned = append(warned, warning)
				content += "\nwarning: " + warning
			}
		}
	}
	return agent.ToolResult{Content: content}, nil
}
