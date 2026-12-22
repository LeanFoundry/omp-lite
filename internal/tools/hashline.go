package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// This file is the hashline engine: the patch grammar shared by the M0 probe
// and the edit tool. It implements the core contracts exercised by
// crates/edit/tests/fixtures/hashline/parity_core_contracts.json:
//
//	PUT <N: / PUT >N: / PUT >$:   insert payload rows before/after line N
//	PUT N: / PUT N-M:             replace an inclusive line range
//	CUT N / CUT N-M               delete an inclusive line range
//	*** Abort                     stop parsing without a warning
//	*** Begin Patch / *** End Patch
//	[PATH] / [PATH#TAG]           file sections
//
// Bare body rows are auto-prefixed when they were pasted from a numbered
// read, with a warning. Obsolete line-hash anchors and orphan body rows fail
// with the same message the reference parser emits.

// hlCursor says where an insert lands relative to its anchor.
type hlCursor int

const (
	hlBefore hlCursor = iota
	hlAfter
	hlBof
	hlEof
)

type hlKind int

const (
	hlInsert hlKind = iota
	hlDelete
	hlCut
)

// HLEdit is one low-level edit. A range replacement decomposes into one
// insert per payload row plus one delete per consumed line, so the edit
// count matches the fixture's editCount.
type HLEdit struct {
	Kind   hlKind
	Cursor hlCursor
	Anchor int // 1-indexed anchor; 0 for BOF/EOF sentinels
	Start  int
	End    int
	Text   string
	Line   int // patch source line the edit came from
}

// HLPatch is one parsed hashline body.
type HLPatch struct {
	Edits    []HLEdit
	Warnings []string
	Aborted  bool
}

// HLApplyResult is the applied text plus the first changed line.
type HLApplyResult struct {
	Text             string
	FirstChangedLine *int
	Warnings         []string
}

// HLSection is one file section of a hashline patch.
type HLSection struct {
	Path   string
	Tag    string
	Parsed *HLPatch
}

const (
	orphanBodyHint  = "payload line has no preceding hunk header. Use `PUT N.=M:`, `PUT N*:`, or `PUT <N:`/`PUT >N:` above the body."
	bareBodyWarn    = "Auto-prefixed bare body row(s) with `+`. Body rows must be `+TEXT` literal lines."
	bulletRowsWarn  = "Auto-prefixed bare `- ` bullet row(s) as literal content. `-` rows never remove lines — the range does that; always prefix literal body rows with `+`: `+- item`."
	diffOldRowsWarn = "Ignored unified-diff `-old` row(s); the range already removes old content, so only `+new` rows were kept."
	minusRowError   = "`-` rows are not valid; the range already names the lines being changed. For Markdown bullets or other literal `-` lines, prefix the literal row with `+`: `+- item`."
)

// hlRow is one body row of a hunk.
type hlRow struct {
	text  string
	line  int
	bare  bool // written without the `+` prefix
	minus bool // bare and starting with `-`
}

type pendingHunk struct {
	kind    hlKind
	cursor  hlCursor
	start   int
	end     int
	payload []hlRow
	line    int
	emptyOK bool
}

// ParseHashlinePatch parses one hashline body.
func ParseHashlinePatch(input string) (*HLPatch, error) {
	lines := strings.Split(strings.ReplaceAll(input, "\n", "\n"), "\n")
	patch := &HLPatch{Edits: []HLEdit{}, Warnings: []string{}}
	var pending *pendingHunk
	var blanks []hlRow // blank lines, content if a body row follows
	bare := false
	expanded := 0

	flush := func() error {
		if pending == nil {
			return nil
		}
		hunk := pending
		pending, blanks = nil, nil
		if hunk.kind != hlCut {
			rows, warning, err := resolveMinusRows(hunk.payload)
			if err != nil {
				return err
			}
			hunk.payload = rows
			if warning != "" && !slices.Contains(patch.Warnings, warning) {
				patch.Warnings = append(patch.Warnings, warning)
			}
		}
		if hunk.kind != hlInsert && hunk.kind != hlCut && len(hunk.payload) == 0 {
			return fmt.Errorf("line %d: empty replacement; add at least one `+TEXT` payload row", hunk.line)
		}
		if hunk.kind != hlInsert {
			expanded += hunk.end - hunk.start + 1
			if expanded > maxHLRangeLines {
				return fmt.Errorf("line %d: ranges span more than %d lines in total", hunk.line, maxHLRangeLines)
			}
		}
		switch hunk.kind {
		case hlInsert:
			if len(hunk.payload) == 0 {
				return fmt.Errorf("line %d: empty insert; add at least one `+TEXT` payload row", hunk.line)
			}
			for _, row := range hunk.payload {
				patch.Edits = append(patch.Edits, HLEdit{Kind: hlInsert, Cursor: hunk.cursor, Anchor: hunk.start, Text: row.text, Line: hunk.line})
			}
		case hlCut:
			if len(hunk.payload) > 0 {
				return fmt.Errorf("line %d: CUT takes no body; use `PUT N-M:` with `+TEXT` rows to replace lines", hunk.line)
			}
			patch.Edits = append(patch.Edits, HLEdit{Kind: hlCut, Start: hunk.start, End: hunk.end, Line: hunk.line})
			for line := hunk.start; line <= hunk.end; line++ {
				patch.Edits = append(patch.Edits, HLEdit{Kind: hlDelete, Anchor: line, Line: hunk.line})
			}
		default: // hlDelete (range replacement)
			for _, row := range hunk.payload {
				patch.Edits = append(patch.Edits, HLEdit{Kind: hlInsert, Cursor: hlBefore, Anchor: hunk.start, Text: row.text, Line: hunk.line})
			}
			for line := hunk.start; line <= hunk.end; line++ {
				patch.Edits = append(patch.Edits, HLEdit{Kind: hlDelete, Anchor: line, Line: hunk.line})
			}
		}
		return nil
	}

	for index, raw := range lines {
		lineNum := index + 1
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if pending != nil && len(pending.payload) > 0 {
				blanks = append(blanks, hlRow{text: line, line: lineNum, bare: true})
			}
			continue
		}
		if strings.HasPrefix(trimmed, "*** Abort") {
			patch.Aborted = true
			break
		}
		if strings.HasPrefix(trimmed, "*** End Patch") {
			break
		}
		if strings.HasPrefix(trimmed, "*** Begin Patch") {
			continue
		}
		if isSectionHeader(trimmed) || isUpdateFileHeader(trimmed) {
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		}
		if pending != nil && strings.HasPrefix(line, "+") {
			pending.payload = append(append(pending.payload, blanks...), hlRow{text: line[1:], line: lineNum})
			blanks = nil
			continue
		}
		if hunk, ok, err := parseHLHeader(line, lineNum); err != nil {
			return nil, err
		} else if ok {
			if err := flush(); err != nil {
				return nil, err
			}
			pending = hunk
			continue
		}
		if pending != nil && !looksLikePatchRow(line) {
			minus := strings.HasPrefix(trimmed, "-")
			pending.payload = append(append(pending.payload, blanks...), hlRow{text: stripReadPrefix(line), line: lineNum, bare: true, minus: minus})
			blanks = nil
			bare = bare || !minus
			continue
		}
		return nil, fmt.Errorf("line %d: %s Got %q.", lineNum, orphanBodyHint, line)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if bare {
		patch.Warnings = append(patch.Warnings, bareBodyWarn)
	}
	if err := rejectOverlaps(patch); err != nil {
		return nil, err
	}
	return patch, nil
}

// resolveMinusRows reads bare `-` rows as omp does (parser.rs
// resolve_minus_rows): Markdown bullets are content, the old rows of a diff are
// dropped beside `+` rows, and anything else is refused.
func resolveMinusRows(rows []hlRow) ([]hlRow, string, error) {
	first, explicit, bulletBeside := 0, false, false
	bullets := true
	for _, row := range rows {
		switch {
		case row.minus:
			if first == 0 {
				first = row.line
			}
			bullets = bullets && markdownBullet(row.text)
		case !row.bare:
			explicit = true
			bulletBeside = bulletBeside || markdownBullet(row.text)
		}
	}
	switch {
	case first == 0:
		return rows, "", nil
	case bullets && (!explicit || bulletBeside):
		return rows, bulletRowsWarn, nil
	case explicit && !bullets:
		return slices.DeleteFunc(rows, func(row hlRow) bool { return row.minus }), diffOldRowsWarn, nil
	}
	return nil, "", fmt.Errorf("line %d: %s", first, minusRowError)
}

// markdownBullet reports a `- item` row.
func markdownBullet(text string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), "- ")
	return ok && rest != "" && rest == strings.TrimSpace(rest)
}

// ParseHashlineSections splits a patch into file sections. A body before the
// first header belongs to the caller-supplied default path.
func ParseHashlineSections(input string) ([]HLSection, error) {
	lines := strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n")
	var sections []HLSection
	var current *strings.Builder
	var path, tag string
	flush := func() error {
		if current == nil {
			return nil
		}
		body := current.String()
		if strings.TrimSpace(body) == "" {
			return nil
		}
		parsed, err := ParseHashlinePatch(body)
		if err != nil {
			return err
		}
		sections = append(sections, HLSection{Path: path, Tag: tag, Parsed: parsed})
		return nil
	}
	start := func(newPath, newTag string) error {
		if err := flush(); err != nil {
			return err
		}
		path, tag = newPath, newTag
		current = &strings.Builder{}
		return nil
	}
	for _, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "*** Begin Patch" {
			continue
		}
		if strings.HasPrefix(trimmed, "*** Abort") {
			if current == nil {
				current = &strings.Builder{}
			}
			current.WriteString("*** Abort\n")
			break
		}
		if strings.HasPrefix(trimmed, "*** End Patch") {
			break
		}
		if p, t, ok := parseSectionHeader(trimmed); ok {
			if err := start(p, t); err != nil {
				return nil, err
			}
			continue
		}
		if current == nil {
			current = &strings.Builder{}
		}
		current.WriteString(line)
		current.WriteByte('\n')
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return sections, nil
}

func parseHLHeader(line string, lineNum int) (*pendingHunk, bool, error) {
	trimmed := strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(trimmed, "CUT "):
		spec := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(trimmed, "CUT ")), ":")
		if strings.ContainsAny(spec, "*@") {
			return nil, true, fmt.Errorf("line %d: block/clipboard CUT forms are not supported by the native edit tool", lineNum)
		}
		start, end, err := parseHLRange(spec)
		if err != nil {
			return nil, true, fmt.Errorf("line %d: %w", lineNum, err)
		}
		return &pendingHunk{kind: hlCut, start: start, end: end, line: lineNum}, true, nil
	case strings.HasPrefix(trimmed, "PUT "):
		spec := strings.TrimSpace(strings.TrimPrefix(trimmed, "PUT "))
		spec = strings.TrimSuffix(spec, ":")
		if spec == "" {
			return nil, true, fmt.Errorf("line %d: missing PUT target", lineNum)
		}
		if strings.ContainsAny(spec, "*@") || strings.Contains(spec, ".=") {
			return nil, true, fmt.Errorf("line %d: unsupported hashline syntax %q; the native editor supports `PUT N:`, `PUT N-M:`, `PUT <N:`, and `PUT >N:`", lineNum, trimmed)
		}
		switch {
		case strings.HasPrefix(spec, "<"):
			anchor, err := parseHLAnchor(spec[1:], false)
			if err != nil {
				return nil, true, fmt.Errorf("line %d: %w", lineNum, err)
			}
			return &pendingHunk{kind: hlInsert, cursor: hlBefore, start: anchor, line: lineNum}, true, nil
		case strings.HasPrefix(spec, ">"):
			anchor, err := parseHLAnchor(spec[1:], true)
			if err != nil {
				return nil, true, fmt.Errorf("line %d: %w", lineNum, err)
			}
			cursor := hlAfter
			if anchor == 0 {
				cursor = hlEof
			}
			return &pendingHunk{kind: hlInsert, cursor: cursor, start: anchor, line: lineNum}, true, nil
		default:
			start, end, err := parseHLRange(spec)
			if err != nil {
				return nil, true, fmt.Errorf("line %d: %w", lineNum, err)
			}
			return &pendingHunk{kind: hlDelete, start: start, end: end, line: lineNum}, true, nil
		}
	}
	return nil, false, nil
}

func parseHLAnchor(spec string, eof bool) (int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "$" {
		if eof {
			return 0, nil
		}
		return 0, fmt.Errorf("`PUT <$` is not a valid anchor; use `PUT >$` to append")
	}
	value, err := strconv.Atoi(spec)
	if err != nil || value < 1 {
		return 0, fmt.Errorf("invalid anchor %q", spec)
	}
	return value, nil
}

// maxHLRangeLines bounds one PUT/CUT range, and the sum over a whole patch, which is expanded into one edit per line.
const maxHLRangeLines = 100000

func parseHLRange(spec string) (int, int, error) {
	if spec == "" {
		return 0, 0, fmt.Errorf("missing line range")
	}
	parts := strings.SplitN(spec, "-", 2)
	start, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || start < 1 {
		return 0, 0, fmt.Errorf("invalid range %q", spec)
	}
	end := start
	if len(parts) == 2 {
		end, err = strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || end < start {
			return 0, 0, fmt.Errorf("invalid range %q", spec)
		}
		if end-start >= maxHLRangeLines {
			return 0, 0, fmt.Errorf("range %q spans more than %d lines", spec, maxHLRangeLines)
		}
	}
	return start, end, nil
}

func looksLikePatchRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, prefix := range []string{"PUT ", "CUT ", "MV ", "REM ", "***", "["} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return obsoleteInlineRow.MatchString(trimmed)
}

// obsoleteInlineRow is the `N.=` shape of the obsolete inline syntax.
var obsoleteInlineRow = regexp.MustCompile(`^[0-9]+\.=`)

// stripReadPrefix removes a pasted `N:` or `N|` read-output prefix.
func stripReadPrefix(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i > 0 && i < len(trimmed) && (trimmed[i] == ':' || trimmed[i] == '|') {
		return trimmed[i+1:]
	}
	return line
}

func isSectionHeader(trimmed string) bool {
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return false
	}
	body := trimmed[1 : len(trimmed)-1]
	return body != "" && !strings.ContainsAny(body, "[]")
}

func isUpdateFileHeader(trimmed string) bool {
	return strings.HasPrefix(trimmed, "*** Update File:") || strings.HasPrefix(trimmed, "*** Add File:") || strings.HasPrefix(trimmed, "*** Delete File:")
}

func parseSectionHeader(trimmed string) (string, string, bool) {
	if isSectionHeader(trimmed) {
		body := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
		if path, tag, ok := splitSectionTag(body); ok {
			return path, tag, true
		}
		return body, "", true
	}
	for _, prefix := range []string{"*** Update File:", "*** Add File:", "*** Delete File:"} {
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix)), "", true
		}
	}
	return "", "", false
}

// splitSectionTag splits a trailing `#TAG` whose tag is a 4-character
// uppercase hex snapshot tag, so a filename containing `#` survives.
func splitSectionTag(body string) (string, string, bool) {
	index := strings.LastIndexByte(body, '#')
	if index < 0 {
		return body, "", false
	}
	tag := body[index+1:]
	if len(tag) != 4 {
		return body, "", false
	}
	for _, r := range tag {
		if !((r >= '0' && r <= '9') || (r >= 'A' && r <= 'F')) {
			return body, "", false
		}
	}
	return body[:index], tag, true
}

// SnapshotTag is the 4-character uppercase tag shown in a read header.
func SnapshotTag(content string) string {
	sum := sha256.Sum256([]byte(content))
	return strings.ToUpper(hex.EncodeToString(sum[:2]))
}

func rejectOverlaps(patch *HLPatch) error {
	type hunk struct {
		line  int
		lines []int
	}
	hunks := map[int]*hunk{}
	var order []int
	add := func(line, target int) {
		h, ok := hunks[line]
		if !ok {
			h = &hunk{line: line}
			hunks[line] = h
			order = append(order, line)
		}
		h.lines = append(h.lines, target)
	}
	for _, edit := range patch.Edits {
		switch edit.Kind {
		case hlDelete:
			add(edit.Line, edit.Anchor)
		case hlCut:
			for line := edit.Start; line <= edit.End; line++ {
				add(edit.Line, line)
			}
		}
	}
	sort.Ints(order)
	owner := map[int]int{}
	for _, line := range order {
		h := hunks[line]
		overlaps := make([]int, 0, len(h.lines))
		for _, target := range h.lines {
			if _, taken := owner[target]; taken {
				overlaps = append(overlaps, target)
			}
		}
		if len(overlaps) > 0 {
			sort.Ints(overlaps)
			target := overlaps[0]
			return fmt.Errorf("line %d: anchor line %d is already targeted by another hunk on line %d. Issue ONE hunk per range; payload is only the final desired content, never a before/after pair.", h.line, target, owner[target])
		}
		for _, target := range h.lines {
			owner[target] = h.line
		}
	}
	return nil
}

// ApplyHashlineText applies a parsed patch to text. Anchors refer to the
// original file; operations never renumber each other. Inserted rows take the
// text's dominant line ending; the other lines keep their own.
func ApplyHashlineText(text string, patch *HLPatch) (HLApplyResult, error) {
	if patch == nil {
		return HLApplyResult{}, fmt.Errorf("nil patch")
	}
	lines := splitAddressableLines(text)
	eol := lineEnding(text)
	trailingNewline := strings.HasSuffix(text, "\n")
	before := map[int][]string{}
	after := map[int][]string{}
	var tail []string
	deleted := map[int]bool{}
	first := 0
	touch := func(line int) {
		if line < 1 {
			line = 1
		}
		if len(lines) > 0 && line > len(lines) {
			line = len(lines)
		}
		if first == 0 || line < first {
			first = line
		}
	}
	for _, edit := range patch.Edits {
		switch edit.Kind {
		case hlInsert:
			switch edit.Cursor {
			case hlBof:
				before[1] = append(before[1], edit.Text)
				if len(lines) > 0 {
					touch(1)
				}
			case hlEof:
				tail = append(tail, edit.Text)
				if len(lines) > 0 {
					touch(len(lines))
				}
			case hlBefore:
				if edit.Anchor < 1 || edit.Anchor > len(lines) {
					return HLApplyResult{}, fmt.Errorf("line %d: anchor %d is outside the file (%d lines)", edit.Line, edit.Anchor, len(lines))
				}
				before[edit.Anchor] = append(before[edit.Anchor], edit.Text)
				touch(edit.Anchor)
			case hlAfter:
				anchor := edit.Anchor
				if anchor < 1 || anchor > len(lines) {
					return HLApplyResult{}, fmt.Errorf("line %d: anchor %d is outside the file (%d lines)", edit.Line, anchor, len(lines))
				}
				after[anchor] = append(after[anchor], edit.Text)
				touch(anchor)
			}
		case hlDelete:
			if edit.Anchor < 1 || edit.Anchor > len(lines) {
				return HLApplyResult{}, fmt.Errorf("line %d: anchor %d is outside the file (%d lines)", edit.Line, edit.Anchor, len(lines))
			}
			deleted[edit.Anchor] = true
			touch(edit.Anchor)
		case hlCut:
			if edit.End > len(lines) {
				return HLApplyResult{}, fmt.Errorf("line %d: range %d-%d is outside the file (%d lines)", edit.Line, edit.Start, edit.End, len(lines))
			}
			touch(edit.Start)
		}
	}

	out := make([]string, 0, len(lines)+4)
	insert := func(rows []string) {
		for _, row := range rows {
			out = append(out, row+eol)
		}
	}
	for i := 1; i <= len(lines); i++ {
		insert(before[i])
		if !deleted[i] {
			out = append(out, lines[i-1])
		}
		insert(after[i])
	}
	insert(tail)
	// A last line without an ending gets one when a row now follows it.
	for i := 0; i+1 < len(out); i++ {
		if !strings.HasSuffix(out[i], "\n") {
			out[i] += eol
		}
	}

	result := strings.Join(out, "")
	switch {
	case result == "":
	case trailingNewline && !strings.HasSuffix(result, "\n"):
		result += eol
	case !trailingNewline && strings.HasSuffix(result, "\r\n"):
		result = strings.TrimSuffix(result, "\r\n")
	case !trailingNewline:
		result = strings.TrimSuffix(result, "\n")
	}
	applied := HLApplyResult{Text: result}
	if first > 0 {
		value := first
		applied.FirstChangedLine = &value
	}
	return applied, nil
}

// splitAddressableLines splits text into lines, each with its ending, without
// treating a trailing newline as an empty addressable line.
func splitAddressableLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.SplitAfter(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// lineEnding is the ending most of the text's lines use.
func lineEnding(text string) string {
	crlf := strings.Count(text, "\r\n")
	if crlf > strings.Count(text, "\n")-crlf {
		return "\r\n"
	}
	return "\n"
}
