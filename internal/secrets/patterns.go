package secrets

import (
	"regexp"
	"slices"
	"strings"
)

// secretEnvName matches environment variable names whose values are secrets
// (omp SECRET_ENV_PATTERNS).
var secretEnvName = regexp.MustCompile(`(?i)(?:KEY|SECRET|TOKEN|PASSWORD|PASS|AUTH|CREDENTIAL|PRIVATE|OAUTH)(?:_|$)`)

// connectionURLPassword extracts the password of a `scheme://user:password@host`
// value (omp CONNECTION_URL_PASSWORD_RE).
var connectionURLPassword = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*://[^/:@?#\s]*:([^/?#\s]+)@`)

// minSecretLen is omp's MIN_OBFUSCATE_SECRET_LEN: shorter values and matches
// are never placed behind a placeholder.
const minSecretLen = 8

// matcher is one compiled regex pattern. Go's RE2 has no lookaround, so the
// boundary assertions omp expresses as `(?<![A-Za-z0-9_-])` and
// `(?![A-Za-z0-9_-])` are checked by hand against the bytes around a match.
//
// A matcher with gates never scans a whole text: it finds the gate literals
// with strings.Index and runs the regex anchored at each hit, which keeps a
// pass over megabytes of history cheap. Gates are literals that every match
// starts with (or, for check matchers, contains at a fixed place); they must be
// exhaustive, since a text without one is skipped. A matcher without gates
// (a secrets.yml regex) scans the whole text.
type matcher struct {
	name  string
	re    *regexp.Regexp // whole-text scan, for matchers without gates
	group int            // submatch that is the secret; 0 = the whole match
	// alts is how many submatch groups after group stand in when group did not
	// match (one per alternative of the value).
	alts int
	// bare, when set, narrows the value of the last alternative: it returns how
	// much of the value is secret, 0 for none.
	bare func(value string) int
	// left and right are the bytes that may not touch the match; nil = no check.
	left, right *[256]bool
	// bearer applies omp's `\bBearer ` left check. Its token class lacks `_`, a
	// boundary byte, so a run can end against `_`. omp then retries a shorter
	// run; omp-lite keeps the run and hides more.
	bearer bool
	gates  []string
	fold   bool                           // gates are lowercase and match ASCII-case-insensitively
	anchor *regexp.Regexp                 // re anchored at a gate hit
	check  func(text string, at int) bool // optional test of a gate hit before the regex runs
	// tail, when set, is a marker every match must be followed by. It is
	// located once per text, so a hit with no marker after it never runs the
	// regex (a lazy `.*?` would scan to the end of the text each time).
	tail *regexp.Regexp
	// lite marks the omp-lite extra patterns (not in omp).
	lite bool
}

// newMatcher compiles src for whole-text and gate-anchored use. src must not
// start with inline flags; fold adds (?i).
func newMatcher(m matcher, src string, fold bool) *matcher {
	flags := ""
	if fold {
		flags = "(?i)"
	}
	m.re = regexp.MustCompile(flags + src)
	m.anchor = regexp.MustCompile(flags + "^(?:" + src + ")")
	m.fold = fold
	return &m
}

func byteSet(chars string) *[256]bool {
	var set [256]bool
	for i := 0; i < len(chars); i++ {
		set[chars[i]] = true
	}
	return &set
}

const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

var (
	boundStd  = byteSet(alnum + "_-")
	boundCred = byteSet(alnum + "_*-") // SENSITIVE_TOKEN_RE also treats `*` as token text
)

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// builtinPatterns are omp's 12 CREDENTIAL_PATTERNS (patterns.ts), in order. The
// Credential pattern is SENSITIVE_TOKEN_RE from pi-ai's transform-messages.ts.
var builtinPatterns = []*matcher{
	newMatcher(matcher{name: "Credential", group: 1, left: boundCred, right: boundCred,
		gates: []string{"gho_", "ghp_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-", "sk-"}},
		`(gh[opusr]_[a-zA-Z0-9_*]{36,}|github_pat_[a-zA-Z0-9_*]{36,}|glpat-[a-zA-Z0-9_*-]{20,}|sk-proj-[a-zA-Z0-9_*-]{36,}|sk-ant-[a-zA-Z0-9_*-]{36,}|sk-[a-zA-Z0-9_*-]{48,})`, true),
	newMatcher(matcher{name: "AWSAccessKey", left: boundStd, right: boundStd, gates: []string{"AKIA", "ASIA"}},
		`(?:AKIA|ASIA)[A-Z0-9]{16}`, false),
	newMatcher(matcher{name: "GoogleAPIKey", left: boundStd, right: boundStd, gates: []string{"AIza"}},
		`AIza[A-Za-z0-9_-]{30,}`, false),
	newMatcher(matcher{name: "SlackToken", left: boundStd, right: boundStd, gates: []string{"xoxa-", "xoxb-", "xoxp-", "xoxr-", "xoxs-"}},
		`xox[abprs]-[A-Za-z0-9-]{10,}`, false),
	newMatcher(matcher{name: "NpmToken", left: boundStd, right: boundStd, gates: []string{"npm_"}},
		`npm_[A-Za-z0-9]{30,}`, false),
	newMatcher(matcher{name: "StripeKey", left: boundStd, right: boundStd, gates: []string{"sk_live_", "sk_test_", "rk_live_", "rk_test_"}},
		`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{20,}`, false),
	newMatcher(matcher{name: "StripeWebhookSecret", left: boundStd, right: boundStd, gates: []string{"whsec_"}},
		`whsec_[A-Za-z0-9]{20,}`, false),
	newMatcher(matcher{name: "HuggingFaceToken", left: boundStd, right: boundStd, gates: []string{"hf_"}},
		`hf_[A-Za-z0-9]{30,}`, false),
	newMatcher(matcher{name: "SendGridKey", left: boundStd, right: boundStd, gates: []string{"SG."}},
		`SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`, false),
	newMatcher(matcher{name: "JWT", left: boundStd, right: boundStd, gates: []string{"eyJ"}},
		`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`, false),
	newMatcher(matcher{name: "BearerToken", group: 1, bearer: true, gates: []string{"bearer "}},
		`Bearer ([A-Za-z0-9._~+/=-]{20,})`, true),
	newMatcher(matcher{name: "PrivateKey", gates: []string{"-----BEGIN "},
		tail: regexp.MustCompile(`-----END [A-Z ]*PRIVATE KEY-----`)},
		`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`, false),
}

// litePatterns are omp-lite extras that omp lacks. They exist so credential
// shaped strings that omp's vendor-prefix patterns miss (short sk- keys,
// `api_key = value` lines, connection-URL passwords in text) are not sent.
var litePatterns = []*matcher{
	// The key name before the keyword does not change the value, so the match is
	// anchored at the keyword.
	// A quoted value runs to its closing quote and a bare one to the next space
	// or quote, so both may hold punctuation; bareSecretLen tells a bare value
	// from code.
	newMatcher(matcher{name: "KeyAssignment", lite: true, group: 1, alts: 2, bare: bareSecretLen,
		gates: []string{"api_key", "api-key", "apikey", "secret", "token", "password", "passwd", "_pass"}},
		`(?:api[_-]?key|apikey|secret(?:(?:[_-]access)?[_-]key)?|token|password|passwd|_pass)\b["']?\s*[:=]\s*(?:"([^"\n]{8,})"|'([^'\n]{8,})'|["']?([^\s"'\x60\\]{8,}))`, true),
	// Anchored at `://`; a scheme (a letter among the scheme bytes) must precede it.
	newMatcher(matcher{name: "URLPassword", lite: true, group: 1, gates: []string{"://"}, check: hasScheme},
		`://[^/:@?#\s]*:([^/?#\s]+)@`, true),
	newMatcher(matcher{name: "ShortAPIKey", lite: true, left: boundStd, right: boundStd, gates: []string{"sk-"}},
		`sk-[A-Za-z0-9_-]{8,}`, false),
}

var (
	// nextParameterRe finds where a bare value runs into the next name=value.
	nextParameterRe = regexp.MustCompile(`[&;,][A-Za-z_][\w.-]*=`)
	// codeValueRe matches what an assignment in source code puts where a
	// secret would be: an operator or bracket, a shell expansion, a URL, a
	// call, index or generic type, a member access of plain words, a reference.
	codeValueRe = regexp.MustCompile(`^(?:[=>\[{(<:]|\$[({]|(?i:[a-z][a-z0-9+.-]*)://|` +
		`[&*?!]*[A-Za-z_]\w*(?:(?:\.|->|::|\?\.)[A-Za-z_]\w*)*(?:\(|\[|<[A-Za-z_]|::<))|` +
		`^(?:[&*?!]*[A-Za-z_]+(?:(?:\.|->|::|\?\.)[A-Za-z_]+)+[?!]*|[&*]+[A-Za-z_][\w.]*)$`)
	// openedNameRe is an undotted name of 8 or more characters before a bracket.
	openedNameRe = regexp.MustCompile(`^[A-Za-z_]\w{7,}(?:\(|\[|<)`)
)

// bareSecretLen is the length of the secret at the start of an unquoted
// assigned value, without the punctuation that closes the statement around it.
func bareSecretLen(value string) int {
	if loc := nextParameterRe.FindStringIndex(value); loc != nil {
		value = value[:loc[0]]
	}
	value = strings.TrimRight(value, ",;)]}.:")
	if looksLikeCredential(openedNameRe.FindString(value)) {
		return len(value) // a password that holds a bracket, not a call or index
	}
	if codeValueRe.MatchString(value) || envReferenceRe.MatchString(value) {
		return 0
	}
	return len(value)
}

// hasScheme reports whether the bytes before at end a URL scheme: a run of
// scheme bytes that holds a letter to start it.
func hasScheme(text string, at int) bool {
	for i := at - 1; i >= 0; i-- {
		c := text[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			return true
		case c >= '0' && c <= '9', c == '+', c == '.', c == '-':
		default:
			return false
		}
	}
	return false
}

// lowerCache holds the ASCII-lowercased form of the text being scanned, so the
// matchers of one call lowercase it once.
type lowerCache struct{ text, lower string }

func (c *lowerCache) get(text string) string {
	if c.text != text || c.lower == "" {
		c.text, c.lower = text, asciiLower(text)
	}
	return c.lower
}

// asciiLower lowercases A-Z only, so byte offsets stay the same as in s.
func asciiLower(s string) string {
	i := 0
	for i < len(s) && !(s[i] >= 'A' && s[i] <= 'Z') {
		i++
	}
	if i == len(s) {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// spans returns the secret value spans of every valid match in text, in order.
func (m *matcher) spans(text string, lc *lowerCache) [][2]int {
	if len(m.gates) == 0 {
		return m.scanAll(text)
	}
	hay := text
	if m.fold {
		hay = lc.get(text)
	}
	var starts []int
	for _, gate := range m.gates {
		for from := 0; ; {
			i := strings.Index(hay[from:], gate)
			if i < 0 {
				break
			}
			starts = append(starts, from+i)
			from += i + 1
		}
	}
	if len(m.gates) > 1 {
		slices.Sort(starts)
	}
	tailAt := len(text)
	if m.tail != nil && len(starts) > 0 {
		tailAt = -1
		if locs := m.tail.FindAllStringIndex(text, -1); len(locs) > 0 {
			tailAt = locs[len(locs)-1][0]
		}
	}
	var out [][2]int
	covered := 0
	for _, at := range starts {
		if at < covered || at >= tailAt || m.check != nil && !m.check(text, at) {
			continue
		}
		loc := m.anchor.FindStringSubmatchIndex(text[at:])
		if loc == nil {
			continue
		}
		if sp, ok := m.accept(text, at, loc); ok {
			out = append(out, sp)
			covered = sp[1]
		}
	}
	return out
}

// scanAll scans the whole text for a matcher without gates.
func (m *matcher) scanAll(text string) [][2]int {
	var out [][2]int
	pos := 0
	for pos < len(text) {
		loc := m.re.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			break
		}
		sp, ok := m.accept(text, pos, loc)
		if !ok {
			pos += loc[0] + 1
			continue
		}
		out = append(out, sp)
		pos = sp[1]
	}
	return out
}

// accept turns a regex match found in text[base:] into a value span, applying
// the group choice, the empty-match rule and the boundary checks.
func (m *matcher) accept(text string, base int, loc []int) ([2]int, bool) {
	ms, me := base+loc[0], base+loc[1]
	vs, ve := ms, me
	if m.group > 0 {
		g := m.group
		for g < m.group+m.alts && loc[2*g] < 0 {
			g++
		}
		if loc[2*g] < 0 {
			return [2]int{}, false
		}
		vs, ve = base+loc[2*g], base+loc[2*g+1]
		if m.bare != nil && g == m.group+m.alts {
			ve = vs + m.bare(text[vs:ve])
		}
	}
	switch {
	case ve == vs,
		m.bearer && ms > 0 && isWordByte(text[ms-1]),
		m.left != nil && ms > 0 && m.left[text[ms-1]],
		m.right != nil && me < len(text) && m.right[text[me]]:
		return [2]int{}, false
	}
	return [2]int{vs, ve}, true
}
