package openaicompat

import (
	"bytes"
	"encoding/json"
)

// NormalizeJSON re-encodes raw as compact JSON: member order kept (a repeated key keeps its
// first position and takes its last value), strings unescaped to raw UTF-8
// and written as Marshal writes them, numbers and literals as written.
//
// It makes one pass and writes into one buffer, so the work is linear in
// len(raw) however deeply the value nests. An object or array nested maxDepth
// levels deep is copied as written instead of normalized, which bounds the
// cost of a repeated key's rewrite. Malformed input is returned trimmed.
func NormalizeJSON(raw []byte, maxDepth int) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return raw
	}
	n := normalizer{in: raw, out: make([]byte, 0, len(raw)), maxDepth: maxDepth}
	end, ok := n.value(0, 0)
	if !ok || skipSpace(raw, end) != len(raw) {
		return raw
	}
	return n.out
}

type normalizer struct {
	in       []byte
	out      []byte
	maxDepth int
}

// slot is one distinct key of an object being written: its quoted key and
// its latest value as spans of out.
type slot struct {
	key          string
	kstart, kend int
	vstart, vend int
}

// value writes the value that starts at in[i] and returns the index after it.
func (n *normalizer) value(i, depth int) (int, bool) {
	b := n.in
	i = skipSpace(b, i)
	if i >= len(b) {
		return 0, false
	}
	switch c := b[i]; {
	case c == '"':
		end, _, ok := scanString(b, i)
		if !ok {
			return 0, false
		}
		s, ok := String(b[i:end])
		if !ok {
			return 0, false
		}
		n.out = appendQuoted(n.out, s)
		return end, true
	case c == '{' || c == '[':
		if depth >= n.maxDepth {
			end, ok := skipComposite(b, i)
			if !ok {
				return 0, false
			}
			n.out = append(n.out, b[i:end]...)
			return end, true
		}
		if c == '{' {
			return n.object(i, depth)
		}
		return n.array(i, depth)
	case c == 't' || c == 'f' || c == 'n':
		lit := "null"
		if c == 't' {
			lit = "true"
		} else if c == 'f' {
			lit = "false"
		}
		end, ok := scanLiteral(b, i, lit)
		return n.verbatim(i, end, ok)
	case c == '-' || c >= '0' && c <= '9':
		end, ok := scanNumber(b, i)
		return n.verbatim(i, end, ok)
	}
	return 0, false
}

func (n *normalizer) verbatim(i, end int, ok bool) (int, bool) {
	if !ok {
		return 0, false
	}
	n.out = append(n.out, n.in[i:end]...)
	return end, true
}

func (n *normalizer) array(i, depth int) (int, bool) {
	b := n.in
	n.out = append(n.out, '[')
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == ']' {
		n.out = append(n.out, ']')
		return i + 1, true
	}
	for {
		var ok bool
		if i, ok = n.value(i, depth+1); !ok {
			return 0, false
		}
		i = skipSpace(b, i)
		if i >= len(b) {
			return 0, false
		}
		switch b[i] {
		case ',':
			n.out = append(n.out, ',')
			i++
		case ']':
			n.out = append(n.out, ']')
			return i + 1, true
		default:
			return 0, false
		}
	}
}

func (n *normalizer) object(i, depth int) (int, bool) {
	b := n.in
	start := len(n.out)
	n.out = append(n.out, '{')
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		n.out = append(n.out, '}')
		return i + 1, true
	}
	var (
		slots []slot
		index map[string]int
		dup   bool
	)
	for {
		if i >= len(b) || b[i] != '"' {
			return 0, false
		}
		kend, _, ok := scanString(b, i)
		if !ok {
			return 0, false
		}
		key, ok := String(b[i:kend])
		if !ok {
			return 0, false
		}
		i = skipSpace(b, kend)
		if i >= len(b) || b[i] != ':' {
			return 0, false
		}
		if len(slots) > 0 {
			n.out = append(n.out, ',')
		}
		ks := len(n.out)
		n.out = appendQuoted(n.out, key)
		ke := len(n.out)
		n.out = append(n.out, ':')
		vs := len(n.out)
		if i, ok = n.value(i+1, depth+1); !ok {
			return 0, false
		}
		ve := len(n.out)

		found := -1
		if index != nil {
			if s, has := index[key]; has {
				found = s
			}
		} else {
			for s := range slots {
				if slots[s].key == key {
					found = s
					break
				}
			}
		}
		if found >= 0 {
			slots[found].vstart, slots[found].vend = vs, ve
			dup = true
		} else {
			if index != nil {
				index[key] = len(slots)
			}
			slots = append(slots, slot{key: key, kstart: ks, kend: ke, vstart: vs, vend: ve})
			if index == nil && len(slots) == 32 {
				index = make(map[string]int, 64)
				for s := range slots {
					index[slots[s].key] = s
				}
			}
		}

		i = skipSpace(b, i)
		if i >= len(b) {
			return 0, false
		}
		if b[i] == ',' {
			i = skipSpace(b, i+1)
			continue
		}
		if b[i] != '}' {
			return 0, false
		}
		i++
		break
	}
	if !dup {
		n.out = append(n.out, '}')
		return i, true
	}
	// A repeated key was written once per occurrence: rebuild the object
	// with each key once, at its first position, holding its last value.
	rebuilt := make([]byte, 0, len(n.out)-start)
	rebuilt = append(rebuilt, '{')
	for s, sl := range slots {
		if s > 0 {
			rebuilt = append(rebuilt, ',')
		}
		rebuilt = append(rebuilt, n.out[sl.kstart:sl.kend]...)
		rebuilt = append(rebuilt, ':')
		rebuilt = append(rebuilt, n.out[sl.vstart:sl.vend]...)
	}
	rebuilt = append(rebuilt, '}')
	n.out = append(n.out[:start], rebuilt...)
	return i, true
}

// skipComposite returns the index after the object or array that starts at
// b[i], without checking its structure or its nesting depth.
func skipComposite(b []byte, i int) (int, bool) {
	depth := 0
	for ; i < len(b); i++ {
		switch b[i] {
		case '"':
			end, _, ok := scanString(b, i)
			if !ok {
				return 0, false
			}
			i = end - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1, true
			}
		}
	}
	return 0, false
}
