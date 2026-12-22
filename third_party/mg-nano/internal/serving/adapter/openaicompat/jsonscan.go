package openaicompat

import (
	"encoding/json"
	"math"
	"strconv"
	"unsafe"
)

// The helpers in this file are fast paths for the JSON readers in object.go.
// Provider SSE events arrive thousands of times per second, and a
// json.Decoder per event (Token walks, a refill buffer, a RawMessage copy per
// member) dominated serving's CPU and allocations under load.
//
// A fast path only ever accepts input that encoding/json accepts and then
// returns exactly what the encoding/json based code returns. It reports ok ==
// false for anything it is not sure about (invalid JSON, nesting deeper than
// maxFastDepth, escapes in keys it cannot take verbatim, ...), and the caller
// then runs the encoding/json implementation, which stays the source of truth
// for results and error text.

// maxFastDepth bounds the recursion of scanValue. Deeper documents take the
// encoding/json path, whose own limit is 10000.
const maxFastDepth = 200

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// skipSpace returns the index of the first non-JSON-whitespace byte at or
// after i.
func skipSpace(b []byte, i int) int {
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	return i
}

// scanString scans the string literal that starts at b[i] == '"'. It returns
// the index after the closing quote. plain is true when the literal holds only
// printable ASCII and no escape, so the bytes between the quotes are exactly
// the decoded string. ok is false for an unterminated string, a control
// character or a malformed escape.
func scanString(b []byte, i int) (end int, plain, ok bool) {
	plain = true
	for i++; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '"':
			return i + 1, plain, true
		case c < 0x20:
			return 0, false, false
		case c == '\\':
			plain = false
			i++
			if i >= len(b) {
				return 0, false, false
			}
			switch b[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if i+4 >= len(b) {
					return 0, false, false
				}
				for _, h := range b[i+1 : i+5] {
					if !isHex(h) {
						return 0, false, false
					}
				}
				i += 4
			default:
				return 0, false, false
			}
		case c >= 0x80:
			plain = false
		}
	}
	return 0, false, false
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// scanNumber returns the index after the JSON number that starts at b[i].
func scanNumber(b []byte, i int) (int, bool) {
	if i < len(b) && b[i] == '-' {
		i++
	}
	if i >= len(b) {
		return 0, false
	}
	switch {
	case b[i] == '0':
		i++
	case b[i] >= '1' && b[i] <= '9':
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
	default:
		return 0, false
	}
	if i < len(b) && b[i] == '.' {
		i++
		start := i
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i == start {
			return 0, false
		}
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		i++
		if i < len(b) && (b[i] == '+' || b[i] == '-') {
			i++
		}
		start := i
		for i < len(b) && b[i] >= '0' && b[i] <= '9' {
			i++
		}
		if i == start {
			return 0, false
		}
	}
	return i, true
}

func scanLiteral(b []byte, i int, lit string) (int, bool) {
	if len(b)-i < len(lit) || string(b[i:i+len(lit)]) != lit {
		return 0, false
	}
	return i + len(lit), true
}

// scanValue validates the JSON value that starts at b[i] (no leading
// whitespace) and returns the index after it.
func scanValue(b []byte, i, depth int) (int, bool) {
	if i >= len(b) || depth > maxFastDepth {
		return 0, false
	}
	switch c := b[i]; {
	case c == '"':
		end, _, ok := scanString(b, i)
		return end, ok
	case c == '{':
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == '}' {
			return i + 1, true
		}
		for {
			if i >= len(b) || b[i] != '"' {
				return 0, false
			}
			end, _, ok := scanString(b, i)
			if !ok {
				return 0, false
			}
			i = skipSpace(b, end)
			if i >= len(b) || b[i] != ':' {
				return 0, false
			}
			i = skipSpace(b, i+1)
			if i, ok = scanValue(b, i, depth+1); !ok {
				return 0, false
			}
			i = skipSpace(b, i)
			if i >= len(b) {
				return 0, false
			}
			switch b[i] {
			case '}':
				return i + 1, true
			case ',':
				i = skipSpace(b, i+1)
			default:
				return 0, false
			}
		}
	case c == '[':
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == ']' {
			return i + 1, true
		}
		for {
			var ok bool
			if i, ok = scanValue(b, i, depth+1); !ok {
				return 0, false
			}
			i = skipSpace(b, i)
			if i >= len(b) {
				return 0, false
			}
			switch b[i] {
			case ']':
				return i + 1, true
			case ',':
				i = skipSpace(b, i+1)
			default:
				return 0, false
			}
		}
	case c == 't':
		return scanLiteral(b, i, "true")
	case c == 'f':
		return scanLiteral(b, i, "false")
	case c == 'n':
		return scanLiteral(b, i, "null")
	case c == '-' || c >= '0' && c <= '9':
		return scanNumber(b, i)
	}
	return 0, false
}

// parseObjectFast is ParseObject without encoding/json. It copies raw once;
// the member values are sub-slices of that private copy (capacity clamped, so
// an append cannot reach the next member) and plain keys are views into it, so
// the whole object costs two allocations however many members it has.
func parseObjectFast(raw []byte) (Object, bool) { return scanObject(raw, true) }

// scanObject is parseObjectFast with a choice: own copies raw first, as
// described there; without it the members are views into raw itself, which
// the caller must leave unchanged while it uses them.
func scanObject(raw []byte, own bool) (Object, bool) {
	buf := raw
	if own {
		buf = make([]byte, len(raw))
		copy(buf, raw)
	}
	i := skipSpace(buf, 0)
	if i >= len(buf) || buf[i] != '{' {
		return nil, false
	}
	var stack [16]Field
	obj := stack[:0]
	// index maps a key to its slot once the object is wide, so a wide object
	// parses in O(n); narrow ones compare keys linearly.
	var index map[string]int
	find := func(key string) int {
		if index != nil {
			if slot, ok := index[key]; ok {
				return slot
			}
			return -1
		}
		for slot := range obj {
			if obj[slot].Key == key {
				return slot
			}
		}
		return -1
	}
	i = skipSpace(buf, i+1)
	if i < len(buf) && buf[i] == '}' {
		i++
	} else {
		for {
			if i >= len(buf) || buf[i] != '"' {
				return nil, false
			}
			end, plain, ok := scanString(buf, i)
			if !ok {
				return nil, false
			}
			var key string
			if plain {
				key = unsafe.String(&buf[i+1], end-i-2)
			} else if err := json.Unmarshal(buf[i:end], &key); err != nil {
				return nil, false
			}
			i = skipSpace(buf, end)
			if i >= len(buf) || buf[i] != ':' {
				return nil, false
			}
			i = skipSpace(buf, i+1)
			vend, ok := scanValue(buf, i, 1)
			if !ok {
				return nil, false
			}
			value := json.RawMessage(buf[i:vend:vend])
			if slot := find(key); slot >= 0 {
				obj[slot].Value = value
			} else {
				if index != nil {
					index[key] = len(obj)
				}
				obj = append(obj, Field{Key: key, Value: value})
				if index == nil && len(obj) == 32 {
					index = make(map[string]int, 64)
					for slot := range obj {
						index[obj[slot].Key] = slot
					}
				}
			}
			i = skipSpace(buf, vend)
			if i >= len(buf) {
				return nil, false
			}
			if buf[i] == ',' {
				i = skipSpace(buf, i+1)
				continue
			}
			if buf[i] != '}' {
				return nil, false
			}
			i++
			break
		}
	}
	if skipSpace(buf, i) != len(buf) {
		return nil, false
	}
	if len(obj) == 0 {
		return nil, true
	}
	return append(Object(nil), obj...), true
}

// arrayFast splits a JSON array into its raw elements without encoding/json.
// Like parseObjectFast it returns sub-slices of one private copy of raw.
func arrayFast(raw []byte) ([]json.RawMessage, bool) {
	buf := make([]byte, len(raw))
	copy(buf, raw)
	i := skipSpace(buf, 0)
	if i >= len(buf) || buf[i] != '[' {
		return nil, false
	}
	items := []json.RawMessage{}
	i = skipSpace(buf, i+1)
	if i < len(buf) && buf[i] == ']' {
		i++
	} else {
		for {
			vend, ok := scanValue(buf, i, 1)
			if !ok {
				return nil, false
			}
			items = append(items, json.RawMessage(buf[i:vend:vend]))
			i = skipSpace(buf, vend)
			if i >= len(buf) {
				return nil, false
			}
			if buf[i] == ',' {
				i = skipSpace(buf, i+1)
				continue
			}
			if buf[i] != ']' {
				return nil, false
			}
			i++
			break
		}
	}
	if skipSpace(buf, i) != len(buf) {
		return nil, false
	}
	return items, true
}

// arrayLenFast counts the elements of a JSON array without encoding/json and
// without allocating.
func arrayLenFast(raw []byte) (int, bool) {
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '[' {
		return 0, false
	}
	n := 0
	i = skipSpace(raw, i+1)
	if i < len(raw) && raw[i] == ']' {
		i++
	} else {
		for {
			vend, ok := scanValue(raw, i, 1)
			if !ok {
				return 0, false
			}
			n++
			i = skipSpace(raw, vend)
			if i >= len(raw) {
				return 0, false
			}
			if raw[i] == ',' {
				i = skipSpace(raw, i+1)
				continue
			}
			if raw[i] != ']' {
				return 0, false
			}
			i++
			break
		}
	}
	if skipSpace(raw, i) != len(raw) {
		return 0, false
	}
	return n, true
}

// stringFast decodes a JSON string literal that holds only printable ASCII and
// no escape, the common case for ids, roles and finish reasons.
func stringFast(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' {
		return "", false
	}
	end, plain, ok := scanString(raw, 0)
	if !ok || !plain || end != len(raw) {
		return "", false
	}
	return string(raw[1 : len(raw)-1]), true
}

// numberFast decodes a JSON number the way encoding/json decodes a float64:
// plain integers of up to 15 digits directly, everything else through
// strconv.ParseFloat. ok is false when raw is not exactly one valid number.
func numberFast(raw []byte) (float64, bool) {
	end, ok := scanNumber(raw, 0)
	if !ok || end != len(raw) {
		return 0, false
	}
	digits := raw
	neg := false
	if digits[0] == '-' {
		neg, digits = true, digits[1:]
	}
	if len(digits) <= 15 {
		var n int64
		whole := true
		for _, c := range digits {
			if c < '0' || c > '9' {
				whole = false
				break
			}
			n = n*10 + int64(c-'0')
		}
		if whole {
			if neg {
				if n == 0 {
					// encoding/json yields -0 for "-0".
					return math.Copysign(0, -1), true
				}
				n = -n
			}
			return float64(n), true
		}
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	return f, err == nil
}

// plainString reports whether s needs no JSON escaping under encoding/json's
// rules with HTML escaping off: printable ASCII except the quote and the
// backslash.
func plainString(s string) bool {
	for i := range len(s) {
		if c := s[i]; c < 0x20 || c >= 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

// appendQuoted appends s as a JSON string literal, exactly as Marshal writes
// it.
func appendQuoted(dst []byte, s string) []byte {
	if plainString(s) {
		dst = append(dst, '"')
		dst = append(dst, s...)
		return append(dst, '"')
	}
	return append(dst, Marshal(s)...)
}
