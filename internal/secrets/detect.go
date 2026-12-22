package secrets

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DetectedSpan is a likely secret found in pasted text. Start and End are byte
// offsets; Kind is pattern, url-password, env-assignment or high-entropy.
type DetectedSpan struct {
	Start, End int
	Value      string
	Kind       string
}

var kindPriority = map[string]int{"pattern": 0, "url-password": 1, "env-assignment": 2, "high-entropy": 3}

var (
	urlPasswordRe = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^/:@?#\s]*:([^/?#\s]+)@`)
	// Go has no backtick escape inside a raw string, so the quote class is spliced in.
	envAssignmentRe = regexp.MustCompile(`(?:^|[\s;,])(?:export\s+)?([A-Z][A-Z0-9_]*)\s*=\s*(?:"([^"\n]{8,})"|'([^'\n]{8,})'|([^\s"'` + "`" + `;#]{8,}))`)
	envReferenceRe  = regexp.MustCompile(`(?i)^\$(?:[a-z_]\w*|\{[a-z_]\w*\})$`)
	// The final omp alternative `(.)\1*` (one repeated character) is checked by allSameRune.
	dummyValueRe     = regexp.MustCompile(`(?i)^(?:change[-_ ]?me|your[-_ ](?:api[-_ ]?key|token|password)|replace[-_ ]?me|<[^>]*>)$`)
	uuidRe           = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	nonSecretTokenRe = regexp.MustCompile(`(?i)^(?:@s:|[a-z][a-z0-9+.-]*://|\.{1,2}/|~/|[a-z]:[\\/]|[a-z_]\w*=[^=])`)
	emailRe          = regexp.MustCompile(`^[^@]+@[^@]+\.[^@]+$`)
	pathSegmentsRe   = regexp.MustCompile(`[^/\\]+[/\\][^/\\]+`)
	hexRe            = regexp.MustCompile(`^[a-fA-F0-9]+$`)
	nameSegmentRe    = regexp.MustCompile(`^(?:(?:[a-z]+|[A-Z]+|[a-zA-Z]{4,})\d*|\d+|\d{3,4}[a-zA-Z])$`)
	nameWordRe       = regexp.MustCompile(`[a-z]{3}`)
	nameSeparatorRe  = regexp.MustCompile(`[-_.]+|::`)
	fileExtensionRe  = regexp.MustCompile(`\.(?:[a-z][a-z0-9]{0,4}|[A-Z][A-Z0-9]{0,4})$`)
)

// detectPastedSecrets finds likely secrets in text without consulting the
// environment (omp secrets/detect.ts detectPastedSecrets).
func detectPastedSecrets(text string) []DetectedSpan {
	var spans []DetectedSpan
	var lc lowerCache
	for _, m := range builtinPatterns {
		for _, sp := range m.spans(text, &lc) {
			spans = append(spans, DetectedSpan{Start: sp[0], End: sp[1], Value: text[sp[0]:sp[1]], Kind: "pattern"})
		}
	}
	for _, loc := range urlPasswordRe.FindAllStringSubmatchIndex(text, -1) {
		if utf8.RuneCountInString(text[loc[2]:loc[3]]) < minSecretLen {
			continue
		}
		spans = append(spans, DetectedSpan{Start: loc[2], End: loc[3], Value: text[loc[2]:loc[3]], Kind: "url-password"})
	}
	for _, loc := range envAssignmentRe.FindAllStringSubmatchIndex(text, -1) {
		if !secretEnvName.MatchString(text[loc[2]:loc[3]]) {
			continue
		}
		group := 2
		for loc[2*group] < 0 {
			group++
		}
		value := text[loc[2*group]:loc[2*group+1]]
		if isPlaceholderText(value) || envReferenceRe.MatchString(value) || dummyValueRe.MatchString(value) || allSameRune(value) {
			continue
		}
		spans = append(spans, DetectedSpan{Start: loc[2*group], End: loc[2*group+1], Value: value, Kind: "env-assignment"})
	}
	if len(spans) > 1 {
		return deduplicateSpans(spans)
	}
	if len(spans) == 0 {
		if token, ok := detectHighEntropyToken(text); ok {
			spans = append(spans, token)
		}
	}
	return spans
}

func isPlaceholderText(v string) bool {
	return len(v) >= 4 && strings.HasPrefix(v, "$$") && strings.HasSuffix(v, "$$")
}

// allSameRune reports whether value is one character repeated, ignoring case.
func allSameRune(value string) bool {
	first, _ := utf8.DecodeRuneInString(value)
	for _, r := range value {
		if !strings.EqualFold(string(r), string(first)) {
			return false
		}
	}
	return value != ""
}

func detectHighEntropyToken(text string) (DetectedSpan, bool) {
	value := strings.TrimSpace(text)
	length := utf8.RuneCountInString(value)
	if length < 20 || length > 512 || strings.ContainsFunc(value, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return DetectedSpan{}, false
	}
	if isPlaceholderText(value) || nonSecretTokenRe.MatchString(value) || emailRe.MatchString(value) ||
		pathSegmentsRe.MatchString(value) || uuidRe.MatchString(value) || isHexDigest(value) ||
		// An `@` file mention is as readable as the name it mentions.
		isReadableName(strings.TrimPrefix(value, "@")) {
		return DetectedSpan{}, false
	}
	var lower, upper, digit, symbol bool
	counts := map[rune]int{}
	for _, r := range value {
		counts[r]++
		switch {
		case r >= 'a' && r <= 'z':
			lower = true
		case r >= 'A' && r <= 'Z':
			upper = true
		case r >= '0' && r <= '9':
			digit = true
		default:
			symbol = true
		}
	}
	classes := 0
	for _, present := range []bool{lower, upper, digit, symbol} {
		if present {
			classes++
		}
	}
	if classes < 3 && !(length >= 32 && digit && (lower || upper)) {
		return DetectedSpan{}, false
	}
	entropy := 0.0
	for _, count := range counts {
		p := float64(count) / float64(length)
		entropy -= p * math.Log2(p)
	}
	if entropy < 3.6 {
		return DetectedSpan{}, false
	}
	start := len(text) - len(strings.TrimLeftFunc(text, unicode.IsSpace))
	return DetectedSpan{Start: start, End: start + len(value), Value: value, Kind: "high-entropy"}, true
}

func isHexDigest(value string) bool {
	n := len(value)
	return (n == 32 || n == 40 || n == 64) && hexRe.MatchString(value)
}

// isReadableName reports an identifier, slug or file name: every part of its
// stem is a word, number or tag and one part has lowercase words.
func isReadableName(value string) bool {
	stem := value
	if loc := fileExtensionRe.FindStringIndex(value); loc != nil {
		stem = value[:loc[0]]
		if isHexDigest(stem) {
			return true
		}
	}
	worded := false
	for _, segment := range nameSeparatorRe.Split(stem, -1) {
		if segment == "" {
			continue
		}
		if !nameSegmentRe.MatchString(segment) {
			return false
		}
		worded = worded || nameWordRe.MatchString(segment)
	}
	return worded
}

// deduplicateSpans resolves overlaps: higher-priority kind first, then longer.
func deduplicateSpans(spans []DetectedSpan) []DetectedSpan {
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].Start < spans[j].Start })
	var result []DetectedSpan
	for i := 0; i < len(spans); {
		end := spans[i].End
		next := i + 1
		for next < len(spans) && spans[next].Start < end {
			end = max(end, spans[next].End)
			next++
		}
		if next == i+1 {
			result = append(result, spans[i])
			i = next
			continue
		}
		group := append([]DetectedSpan(nil), spans[i:next]...)
		sort.SliceStable(group, func(a, b int) bool {
			if pa, pb := kindPriority[group[a].Kind], kindPriority[group[b].Kind]; pa != pb {
				return pa < pb
			}
			return group[a].End-group[a].Start > group[b].End-group[b].Start
		})
		var accepted []DetectedSpan
		for _, span := range group {
			overlaps := false
			for _, other := range accepted {
				if span.Start < other.End && span.End > other.Start {
					overlaps = true
					break
				}
			}
			if !overlaps {
				accepted = append(accepted, span)
			}
		}
		sort.SliceStable(accepted, func(a, b int) bool { return accepted[a].Start < accepted[b].Start })
		result = append(result, accepted...)
		i = next
	}
	return result
}
