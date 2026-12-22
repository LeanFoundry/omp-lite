// Package secrets keeps credential-shaped strings out of provider requests.
// Matches are swapped for reversible `$$[NAME_]BASE12[:H]$$` placeholders
// before a request leaves the process; tool arguments are restored to the real
// value before a tool runs. It ports omp's secret obfuscator
// (packages/coding-agent/src/secrets) with a smaller surface.
package secrets

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

const (
	hashChars        = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	hashLen          = 12
	maxFriendlyLen   = 32
	replacementChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

// entry is one configured secret source: a literal value or a regex.
type entry struct {
	literal        string
	rx             *matcher // nil = literal
	replace        bool
	replacement    string
	hasReplacement bool
	friendly       string
	late           bool // a project replace rule: applied after every other rule
}

type literal struct {
	value       string
	replacement string // replace mode only
	friendly    string
}

type rxEntry struct {
	m           *matcher
	replace     bool
	replacement string
	friendly    string
}

type fwdKey struct{ value, friendly string }

// Obfuscator swaps secrets for placeholders and back. A nil *Obfuscator is
// the identity. It is safe for concurrent use: the mutex guards only the maps
// and the literal lists, never a scan.
type Obfuscator struct {
	loadKey func() string
	keyOnce sync.Once
	key     string

	mu         sync.Mutex
	replace    []literal       // replace-mode literals, longest first; replaced, never mutated
	obf        []literal       // obfuscate-mode literals, longest first; replaced, never mutated
	learned    []literal       // values regexes found, longest first; replaced wherever they appear, never mutated
	learnedSet map[string]bool // the values of learned; replaced, never mutated
	pending    []string        // replace-mode literals still waiting for the key-derived marker
	matchers   []rxEntry
	late       []entry // the project's replace rules, longest literals first; never mutated
	known      map[string]bool
	forward    map[fwdKey]string
	restore    map[string]string
	base       map[string]string // value -> placeholder base
	owner      map[string]string // placeholder base -> value
	nextName   int
}

// newObfuscator builds an obfuscator from entries in order. loadKey supplies
// the placeholder key on first use.
func newObfuscator(entries []entry, loadKey func() string) *Obfuscator {
	o := &Obfuscator{
		loadKey: loadKey,
		known:   map[string]bool{},
		forward: map[fwdKey]string{},
		restore: map[string]string{},
		base:    map[string]string{},
		owner:   map[string]string{},
	}
	for _, e := range entries {
		switch {
		case e.late:
			o.late = append(o.late, e)
		case e.rx != nil:
			o.matchers = append(o.matchers, rxEntry{m: e.rx, replace: e.replace, replacement: e.replacement, friendly: e.friendly})
		case e.literal == "" || o.known[e.literal]:
		case e.replace && !e.hasReplacement:
			o.known[e.literal] = true
			o.pending = append(o.pending, e.literal)
		case e.replace:
			o.known[e.literal] = true
			o.replace = append(o.replace, literal{value: e.literal, replacement: e.replacement})
		case utf8.RuneCountInString(e.literal) < minSecretLen:
		default:
			o.known[e.literal] = true
			o.obf = append(o.obf, literal{value: e.literal, friendly: e.friendly})
		}
	}
	sortLongest(o.replace)
	sortLongest(o.obf)
	slices.SortStableFunc(o.late, func(a, b entry) int { return len(b.literal) - len(a.literal) })
	return o
}

func sortLongest(lits []literal) {
	slices.SortStableFunc(lits, func(a, b literal) int { return len(b.value) - len(a.value) })
}

// ensureKey loads the placeholder key once, derives the markers of replace-mode
// literals that had no explicit replacement, and registers the key itself as a
// replace-mode secret so it never reaches a provider.
func (o *Obfuscator) ensureKey() string {
	o.keyOnce.Do(func() {
		key := o.loadKey()
		o.mu.Lock()
		defer o.mu.Unlock()
		o.key = key
		repl := slices.Clone(o.replace)
		for _, value := range append(o.pending, key) {
			o.known[value] = true
			repl = append(repl, literal{value: value, replacement: replacementMarker(key, value)})
		}
		o.pending = nil
		sortLongest(repl)
		o.replace = repl
		// Mint every configured literal now, so a placeholder from an earlier
		// process (a resumed session) restores without its value being seen.
		for _, l := range o.obf {
			o.mintLocked(key, l.value, l.friendly)
		}
	})
	return o.key
}

// ScanPrompt registers the secrets found in a pasted or typed prompt so every
// later Obfuscate call replaces them. Nil is a no-op.
func (o *Obfuscator) ScanPrompt(text string) {
	if o == nil {
		return
	}
	for _, span := range detectPastedSecrets(text) {
		o.registerPrompt(span.Value)
	}
}

func (o *Obfuscator) registerPrompt(value string) {
	if utf8.RuneCountInString(value) < minSecretLen || strings.Contains(value, "$$") {
		return
	}
	key := o.ensureKey()
	o.mu.Lock()
	defer o.mu.Unlock()
	if value == key || o.known[value] {
		return
	}
	o.known[value] = true
	o.nextName++
	obf := slices.Clone(o.obf)
	obf = append(obf, literal{value: value, friendly: "SECRET" + strconv.Itoa(o.nextName)})
	sortLongest(obf)
	o.obf = obf
}

// Obfuscate replaces every secret in text with a placeholder. Existing
// placeholders are left alone, so a second pass changes nothing.
//
// Replace-mode entries run first: they hold the placeholder key and the user's
// own markers. Everything else is found on the same text, so no match can erase
// the context another needs: configured obfuscate-mode values, pattern matches,
// and the credential-shaped values earlier patterns found (their bare copies
// are hidden wherever they appear). Overlapping finds merge into one span that
// gets one placeholder, and the text is rewritten once.
// PartialSecretLen is the length of the longest suffix of text that begins a
// known secret value without completing it. Streamed output can stop partway
// into a secret, where Obfuscate cannot match it yet; the caller holds that
// suffix back until the rest arrives.
func (o *Obfuscator) PartialSecretLen(text string) int {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	lists := [][]literal{o.replace, o.obf, o.learned}
	o.mu.Unlock()
	for _, e := range o.late {
		lists = append(lists, []literal{{value: e.literal}})
	}
	best := 0
	for _, lits := range lists {
		for _, l := range lits {
			v := l.value
			if v == "" {
				continue
			}
			// only a suffix shorter than v can be a proper prefix of it
			from := max(len(text)-len(v)+1, 0)
			for i := from; i < len(text)-best; i++ {
				if text[i] == v[0] && strings.HasPrefix(v, text[i:]) {
					best = len(text) - i
					break
				}
			}
		}
	}
	return best
}

func (o *Obfuscator) Obfuscate(text string) string {
	if o == nil {
		return text
	}
	return o.replaceLate(o.hide(text))
}

// replaceLate runs the project's replace rules on what is still in clear. They
// run last so that none can reshape a secret before another rule sees it.
func (o *Obfuscator) replaceLate(text string) string {
	if len(o.late) == 0 {
		return text
	}
	key := o.ensureKey()
	segs := o.splitPlaceholders(text)
	var lc lowerCache
	changed := false
	for _, e := range o.late {
		spans := literalSpans(e.literal)
		if e.rx != nil {
			spans = func(s string) [][2]int { return e.rx.spans(s, &lc) }
		}
		repl := e.replacement
		if !e.hasReplacement {
			repl = replacementMarker(key, e.literal)
		}
		var did bool
		segs, did = rewrite(segs, spans, func(string) (string, bool) { return repl, true })
		changed = changed || did
	}
	if !changed {
		return text
	}
	var b strings.Builder
	for _, s := range segs {
		b.WriteString(s.s)
	}
	return b.String()
}

// hide applies every rule but the project's replace rules.
func (o *Obfuscator) hide(text string) string {
	o.mu.Lock()
	replace, obf, matchers, learned, learnedSet := o.replace, o.obf, o.matchers, o.learned, o.learnedSet
	o.mu.Unlock()
	if len(text) < minSecretLen && !replaceCanMatch(replace, matchers, len(text)) {
		return text
	}

	segs := o.splitPlaceholders(text)
	changed := false
	apply := func(spansOf func(string) [][2]int, sub func(string) (string, bool)) {
		var did bool
		segs, did = rewrite(segs, spansOf, sub)
		changed = changed || did
	}
	var lc lowerCache
	for _, l := range replace {
		apply(literalSpans(l.value), func(string) (string, bool) { return l.replacement, true })
	}
	for _, e := range matchers {
		if e.replace {
			apply(func(s string) [][2]int { return e.m.spans(s, &lc) }, func(string) (string, bool) { return e.replacement, true })
		}
	}

	// Pattern matches of every gap, and the values they teach.
	found := make([][]find, len(segs))
	var fresh []literal // values this call found that its snapshot of learned lacks
	freshSet := map[string]bool{}
	for i, sg := range segs {
		if sg.keep {
			continue
		}
		for _, e := range matchers {
			if e.replace {
				continue
			}
			for _, sp := range e.m.spans(sg.s, &lc) {
				v := sg.s[sp[0]:sp[1]]
				if utf8.RuneCountInString(v) < minSecretLen {
					continue
				}
				found[i] = append(found[i], find{start: sp[0], end: sp[1], friendly: e.friendly})
				if looksLikeCredential(v) && !learnedSet[v] && !freshSet[v] {
					o.learn(v, e.friendly)
					freshSet[v] = true
					fresh = append(fresh, literal{value: v, friendly: e.friendly})
				}
			}
		}
	}

	var out []seg
	for i, sg := range segs {
		if sg.keep {
			out = append(out, sg)
			continue
		}
		finds := found[i]
		for _, lits := range [][]literal{obf, learned, fresh} {
			for _, l := range lits {
				for _, sp := range literalSpans(l.value)(sg.s) {
					finds = append(finds, find{start: sp[0], end: sp[1], friendly: l.friendly, lit: true})
				}
			}
		}
		if len(finds) == 0 {
			out = append(out, sg)
			continue
		}
		changed = true
		out = append(out, o.resolve(sg.s, finds)...)
	}
	if changed {
		out = o.unglue(out)
	}
	if !changed {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for _, s := range out {
		b.WriteString(s.s)
	}
	return b.String()
}

// replaceCanMatch reports whether replace mode can change a text of n bytes.
// Replace mode has no minimum length, unlike the obfuscate-mode patterns.
func replaceCanMatch(replace []literal, matchers []rxEntry, n int) bool {
	for _, l := range replace {
		if len(l.value) <= n {
			return true
		}
	}
	for _, e := range matchers {
		if e.replace {
			return true
		}
	}
	return false
}

// find is a span of one gap that a literal or a pattern wants replaced.
type find struct {
	start, end int
	friendly   string
	lit        bool // a configured or remembered value rather than a pattern match
}

// resolve merges overlapping finds of text into one span each, left to right,
// and returns the gap with a placeholder in place of every span. A merged span
// takes the name of the find that covers all of it, preferring a configured
// value over a pattern; otherwise it takes the name of the longest find that
// starts it.
func (o *Obfuscator) resolve(text string, finds []find) []seg {
	slices.SortStableFunc(finds, func(a, b find) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})
	var out []seg
	last := 0
	for i := 0; i < len(finds); {
		start, end := finds[i].start, finds[i].end
		j := i + 1
		for ; j < len(finds) && finds[j].start < end; j++ {
			end = max(end, finds[j].end)
		}
		pick := finds[i] // the longest find; a tie goes to a configured value
		covers := false
		for _, f := range finds[i:j] {
			whole := f.start == start && f.end == end
			if whole && (!covers || f.lit && !pick.lit) {
				pick, covers = f, true
			}
		}
		if start > last {
			out = append(out, seg{s: text[last:start]})
		}
		out = append(out, seg{s: o.placeholder(text[start:end], pick.friendly), keep: true})
		last = end
		i = j
	}
	if last < len(text) {
		out = append(out, seg{s: text[last:]})
	}
	return out
}

// unglue rescans the text glued to a placeholder: the run of non-space bytes
// that touches it. A pattern rejects a match whose neighbour is a word byte, so
// a secret glued to a configured or remembered value is found only once that
// value is a placeholder.
func (o *Obfuscator) unglue(segs []seg) []seg {
	for i, sg := range segs {
		if sg.keep {
			continue
		}
		head, tail := 0, len(sg.s)
		if i > 0 && segs[i-1].keep {
			if head = strings.IndexFunc(sg.s, unicode.IsSpace); head < 0 {
				head = len(sg.s)
			}
		}
		if i+1 < len(segs) && segs[i+1].keep && head < len(sg.s) {
			tail = strings.LastIndexFunc(sg.s, unicode.IsSpace) + 1
		}
		if head == len(sg.s) {
			segs[i].s = o.hide(sg.s)
			continue
		}
		segs[i].s = o.hide(sg.s[:head]) + sg.s[head:tail] + o.hide(sg.s[tail:])
	}
	return segs
}

// looksLikeCredential reports whether a value found by a regex is worth
// remembering: it holds a letter and a digit. A plain word such as `postgres`
// or `undefined` is hidden where it matched but not everywhere it appears.
func looksLikeCredential(v string) bool {
	letter, digit := false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		letter = letter || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		digit = digit || c >= '0' && c <= '9'
	}
	return letter && digit
}

// learn remembers a value found by a regex. A value already known, the key
// itself and placeholder-shaped text are ignored.
func (o *Obfuscator) learn(value, friendly string) {
	key := o.ensureKey()
	o.mu.Lock()
	defer o.mu.Unlock()
	if value == key || o.known[value] || strings.Contains(value, "$$") {
		return
	}
	o.known[value] = true
	learned := append(slices.Clone(o.learned), literal{value: value, friendly: friendly})
	sortLongest(learned)
	o.learned = learned
	set := make(map[string]bool, len(o.learnedSet)+1)
	for v := range o.learnedSet {
		set[v] = true
	}
	set[value] = true
	o.learnedSet = set
}

// seg is a piece of text; keep pieces (placeholders) are never scanned again.
type seg struct {
	s    string
	keep bool
}

func literalSpans(value string) func(string) [][2]int {
	return func(s string) [][2]int {
		var out [][2]int
		for from := 0; ; {
			i := strings.Index(s[from:], value)
			if i < 0 {
				return out
			}
			out = append(out, [2]int{from + i, from + i + len(value)})
			from += i + len(value)
		}
	}
}

// rewrite replaces the spans of every non-keep segment. A replacement is plain
// text, as in omp: it merges with the gaps beside it, so the patterns still see
// the URL or assignment around it. sub returns false to leave a span as it is.
func rewrite(segs []seg, spansOf func(string) [][2]int, sub func(string) (string, bool)) ([]seg, bool) {
	var out []seg
	changed := false
	add := func(sg seg) {
		if n := len(out); n > 0 && !sg.keep && !out[n-1].keep {
			out[n-1].s += sg.s
			return
		}
		out = append(out, sg)
	}
	for i, sg := range segs {
		if sg.keep {
			if out != nil {
				add(sg)
			}
			continue
		}
		last := 0
		var pieces []string
		for _, span := range spansOf(sg.s) {
			repl, ok := sub(sg.s[span[0]:span[1]])
			if !ok {
				continue
			}
			pieces = append(pieces, sg.s[last:span[0]], repl)
			last = span[1]
		}
		if pieces == nil {
			if out != nil {
				add(sg)
			}
			continue
		}
		if out == nil {
			out = append(out, segs[:i]...)
		}
		add(seg{s: strings.Join(pieces, "") + sg.s[last:]})
		changed = true
	}
	if !changed {
		return segs, false
	}
	return out, true
}

// placeholder returns the placeholder for value under a friendly name,
// minting it on first use.
func (o *Obfuscator) placeholder(value, friendly string) string {
	key := o.ensureKey()
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.mintLocked(key, value, friendly)
}

// mintLocked is placeholder with o.mu held and the key loaded.
func (o *Obfuscator) mintLocked(key, value, friendly string) string {
	fk := fwdKey{value, friendly}
	if ph, ok := o.forward[fk]; ok {
		return ph
	}
	base, ok := o.base[value]
	if !ok {
		for attempt := 0; ; attempt++ {
			input := value
			if attempt > 0 {
				input = value + "\x00" + strconv.Itoa(attempt)
			}
			candidate := hashBase(key, input)
			if owner, taken := o.owner[candidate]; taken && owner != value {
				continue
			}
			o.owner[candidate], o.base[value] = value, candidate
			base = candidate
			break
		}
	}
	hint := caseHint(value)
	ph := buildPlaceholder(hint, base, sanitizeFriendly(friendly))
	o.forward[fk] = ph
	o.restore[ph] = value
	o.restore[buildPlaceholder(hint, base, "")] = value
	return ph
}

// Restore replaces every known placeholder in text with its secret. A
// placeholder with an unknown friendly name restores through its bare form.
func (o *Obfuscator) Restore(text string) string {
	if o == nil || !strings.Contains(text, "$$") {
		return text
	}
	var b strings.Builder
	last := 0
	for i := 0; ; {
		j := strings.Index(text[i:], "$$")
		if j < 0 {
			break
		}
		start := i + j
		end := placeholderEnd(text, start)
		if end < 0 {
			i = start + 1
			continue
		}
		if value, ok := o.lookup(text[start:end]); ok {
			b.WriteString(text[last:start])
			b.WriteString(value)
			last = end
		}
		i = end
	}
	if last == 0 {
		return text
	}
	b.WriteString(text[last:])
	return b.String()
}

func (o *Obfuscator) lookup(ph string) (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.lookupLocked(ph)
}

func (o *Obfuscator) lookupLocked(ph string) (string, bool) {
	if v, ok := o.restore[ph]; ok {
		return v, true
	}
	if bare, ok := withoutFriendly(ph); ok {
		v, ok := o.restore[bare]
		return v, ok
	}
	return "", false
}

// ObfuscateJSON obfuscates the string values of a JSON document; keys stay as
// they are. Input that is not one JSON value is obfuscated as plain text.
func (o *Obfuscator) ObfuscateJSON(raw string) string {
	if o == nil {
		return raw
	}
	return mapJSONStrings(raw, o.Obfuscate)
}

// RestoreJSON restores the string values of a JSON document.
func (o *Obfuscator) RestoreJSON(raw string) string {
	if o == nil {
		return raw
	}
	return mapJSONStrings(raw, o.Restore)
}

// Unrestorable reports whether a string value of a JSON document holds a
// placeholder of the shape this obfuscator mints that Restore cannot turn back:
// the value behind it was known to an earlier process only.
func (o *Obfuscator) Unrestorable(raw string) bool {
	if o == nil {
		return false
	}
	found := false
	mapJSONStrings(raw, func(text string) string {
		for i := 0; !found; {
			j := strings.Index(text[i:], "$$")
			if j < 0 {
				break
			}
			start := i + j
			end := placeholderEnd(text, start)
			if end < 0 {
				i = start + 1
				continue
			}
			if _, ok := o.lookup(text[start:end]); !ok {
				found = mintedShape(text[start:end])
			}
			i = end
		}
		return text
	})
	return found
}

// mintedShape reports whether a placeholder has the parts buildPlaceholder
// writes; placeholderEnd accepts shorter bases and longer names.
func mintedShape(ph string) bool {
	base, _, _ := strings.Cut(ph[2:len(ph)-2], ":")
	if name, rest, named := strings.Cut(base, "_"); named {
		if len(name) > maxFriendlyLen {
			return false
		}
		base = rest
	}
	return len(base) == hashLen
}

// mapJSONStrings applies f to every string value, returning raw unchanged when
// no value changes. Numbers keep their exact text.
func mapJSONStrings(raw string, f func(string) string) string {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return f(raw)
	}
	changed := false
	v = walkStrings(v, f, &changed)
	if !changed {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return raw
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func walkStrings(v any, f func(string) string, changed *bool) any {
	switch t := v.(type) {
	case string:
		if out := f(t); out != t {
			*changed = true
			return out
		}
	case []any:
		for i := range t {
			t[i] = walkStrings(t[i], f, changed)
		}
	case map[string]any:
		for k := range t {
			t[k] = walkStrings(t[k], f, changed)
		}
	}
	return v
}

// placeholderEnd returns the end of a placeholder starting at text[i:], or -1.
// The grammar is `\$\$(?:[A-Z0-9]+_)?[A-Z0-9]{4,}(?::[ULCM])?\$\$`.
func placeholderEnd(text string, i int) int {
	if !strings.HasPrefix(text[i:], "$$") {
		return -1
	}
	run := func(from int) int {
		for from < len(text) && (text[from] >= 'A' && text[from] <= 'Z' || text[from] >= '0' && text[from] <= '9') {
			from++
		}
		return from
	}
	j := i + 2
	k := run(j)
	if k < len(text) && text[k] == '_' && k > j {
		j = k + 1
		k = run(j)
	}
	if k-j < 4 {
		return -1
	}
	if k+1 < len(text) && text[k] == ':' && strings.IndexByte("ULCM", text[k+1]) >= 0 {
		k += 2
	}
	if !strings.HasPrefix(text[k:], "$$") {
		return -1
	}
	return k + 2
}

// splitPlaceholders cuts text into placeholder (keep) and plain pieces. Only a
// placeholder this obfuscator minted is kept; any other placeholder-shaped text
// is scanned like the rest. The text is scanned without the lock; only the
// lookups of candidates hold it.
func (o *Obfuscator) splitPlaceholders(text string) []seg {
	var spans [][2]int
	for i := 0; ; {
		j := strings.Index(text[i:], "$$")
		if j < 0 {
			break
		}
		start := i + j
		end := placeholderEnd(text, start)
		if end < 0 {
			i = start + 1
			continue
		}
		spans = append(spans, [2]int{start, end})
		i = start + 1 // candidates may overlap; the lookup below keeps the known ones
	}
	if len(spans) == 0 {
		return []seg{{s: text}}
	}
	var out []seg
	last := 0
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, sp := range spans {
		if sp[0] < last {
			continue
		}
		if _, ok := o.lookupLocked(text[sp[0]:sp[1]]); !ok {
			continue
		}
		if sp[0] > last {
			out = append(out, seg{s: text[last:sp[0]]})
		}
		out = append(out, seg{s: text[sp[0]:sp[1]], keep: true})
		last = sp[1]
	}
	if last < len(text) {
		out = append(out, seg{s: text[last:]})
	}
	return out
}

// withoutFriendly drops the friendly-name prefix of a placeholder.
func withoutFriendly(ph string) (string, bool) {
	body := ph[2:]
	i := strings.IndexByte(body, '_')
	if i < 0 {
		return "", false
	}
	return "$$" + body[i+1:], true
}

// hashBase renders 64 bits of HMAC-SHA256(key, value) as 12 base-36 digits,
// least significant first (omp buildHashBase).
func hashBase(key, value string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(value))
	v := binary.BigEndian.Uint64(mac.Sum(nil)[:8])
	tag := make([]byte, hashLen)
	for i := range tag {
		tag[i] = hashChars[v%uint64(len(hashChars))]
		v /= uint64(len(hashChars))
	}
	return string(tag)
}

// caseHint is omp's inferCaseHint: U, L, C (capitalized) or M, or 0 when the
// value has no ASCII letters.
func caseHint(s string) byte {
	hasCased, hasUpper, hasLower, capitalized, seenFirst := false, false, false, true, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		upper, lower := c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z'
		if !upper && !lower {
			continue
		}
		hasCased = true
		if upper {
			hasUpper = true
			if seenFirst {
				capitalized = false
			}
		} else {
			hasLower = true
			if !seenFirst {
				capitalized = false
			}
		}
		seenFirst = true
	}
	switch {
	case !hasCased:
		return 0
	case hasUpper && !hasLower:
		return 'U'
	case hasLower && !hasUpper:
		return 'L'
	case capitalized:
		return 'C'
	}
	return 'M'
}

func buildPlaceholder(hint byte, base, friendly string) string {
	prefix := ""
	if friendly != "" {
		prefix = friendly + "_"
	}
	if hint == 0 {
		return "$$" + prefix + base + "$$"
	}
	return "$$" + prefix + base + ":" + string(hint) + "$$"
}

// sanitizeFriendly keeps the uppercase alphanumerics of a name, at most 32.
func sanitizeFriendly(name string) string {
	var b strings.Builder
	for i := 0; i < len(name) && b.Len() < maxFriendlyLen; i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b.WriteByte(c)
		}
	}
	return b.String()
}

// replacementMarker is the default replace-mode output: a key-derived run of
// letters and digits as long as the value. omp derives it from Bun.hash; Go has
// no equivalent, so omp-lite keys it with the placeholder key instead.
func replacementMarker(key, value string) string {
	out := make([]byte, 0, len(value))
	for block := 0; len(out) < len(value); block++ {
		mac := hmac.New(sha256.New, []byte(key))
		fmt.Fprintf(mac, "replace\x00%s\x00%d", value, block)
		for _, b := range mac.Sum(nil) {
			if len(out) == len(value) {
				break
			}
			out = append(out, replacementChars[int(b)%len(replacementChars)])
		}
	}
	return string(out)
}
