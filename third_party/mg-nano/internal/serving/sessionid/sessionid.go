// Package sessionid extracts explicit conversation markers without changing provider payloads.
package sessionid

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxIDBytes   = 1024
	maxJSONBytes = 16 * 1024
)

// Extract returns the first valid marker, preserving its exact spelling.
// Precedence is: explicit client session/task headers; Claude user_id session;
// gateway metadata.session_id; identified OMP's real conversation/session markers
// (including flat/serialized client metadata); concrete Codex thread IDs;
// remaining conversation/session markers; gateway trace; positively identified
// OMP request ID; finally prompt_cache_key. OMP's provider session precedes its
// generated compatibility thread, unlike official Codex's concrete thread.
// No arbitrary user/account, turn, parent, window, installation, or network
// identity is used. Header underscores and hyphens remain distinct.
func Extract(headers http.Header, body map[string]any) string {
	for _, name := range [...]string{
		"X-Mg-Session-Id", "X-Claude-Code-Session-Id", "X-Session-Affinity",
		"X-Session-Id", "X-Kilocode-Taskid", "X-Opencode-Session",
	} {
		if id := headerID(headers, name); id != "" {
			return id
		}
	}

	metadata, _ := body["metadata"].(map[string]any)
	if userID, ok := metadata["user_id"].(string); ok {
		if id := claudeSession(userID); id != "" {
			return id
		}
	}
	if id := stringID(metadata["session_id"]); id != "" {
		return id
	}

	clientMetadata, _ := body["client_metadata"].(map[string]any)
	bodyTurnRaw, _ := clientMetadata["x-codex-turn-metadata"].(string)
	var headerTurn, bodyTurn ids
	omp := isOMP(headers)
	if omp {
		for _, name := range [...]string{"Conversation_id", "Session_id", "Session-Id"} {
			if id := headerID(headers, name); id != "" {
				return id
			}
		}
		if id := stringID(body["session_id"]); id != "" {
			return id
		}
		if id := stringID(clientMetadata["session_id"]); id != "" {
			return id
		}
		headerTurn = headerJSONIDs(headers, "X-Codex-Turn-Metadata")
		if headerTurn.session != "" {
			return headerTurn.session
		}
		bodyTurn = jsonIDs(bodyTurnRaw)
		if bodyTurn.session != "" {
			return bodyTurn.session
		}
	}

	if id := headerID(headers, "Thread-Id"); id != "" {
		return id
	}
	if id := stringID(clientMetadata["thread_id"]); id != "" {
		return id
	}
	if !omp {
		headerTurn = headerJSONIDs(headers, "X-Codex-Turn-Metadata")
	}
	if headerTurn.thread != "" {
		return headerTurn.thread
	}
	if !omp {
		bodyTurn = jsonIDs(bodyTurnRaw)
	}
	if bodyTurn.thread != "" {
		return bodyTurn.thread
	}

	for _, name := range [...]string{"Conversation_id", "Session_id", "Session-Id"} {
		if id := headerID(headers, name); id != "" {
			return id
		}
	}
	if id := stringID(clientMetadata["session_id"]); id != "" {
		return id
	}
	if headerTurn.session != "" {
		return headerTurn.session
	}
	if bodyTurn.session != "" {
		return bodyTurn.session
	}
	if id := stringID(body["session_id"]); id != "" {
		return id
	}
	if id := headerID(headers, "X-Mg-Trace-Id"); id != "" {
		return id
	}
	// Installed OMP emits User-Agent omp/<version> and originator omp, and
	// sets x-client-request-id to its session. Unknown clients' request IDs
	// are not sessions. No unverified Codex/Pi fingerprint is guessed here.
	if omp {
		if id := headerID(headers, "X-Client-Request-Id"); id != "" {
			return id
		}
	}
	return stringID(body["prompt_cache_key"])
}

func stringID(value any) string {
	id, _ := value.(string)
	return validID(id)
}

func validID(id string) string {
	if len(id) == 0 || len(id) > maxIDBytes || !utf8.ValidString(id) || strings.TrimSpace(id) == "" {
		return ""
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return ""
		}
	}
	return id
}

// Header maps created directly need not contain canonical keys. Prefer the
// canonical spelling, then the lexically first valid case variant, and the first
// valid value within each spelling. This is deterministic even with duplicates.
func headerID(headers http.Header, name string) string {
	for _, value := range headers[name] {
		if id := validID(value); id != "" {
			return id
		}
	}
	var selectedKey, selected string
	for key, values := range headers {
		if key == name || !strings.EqualFold(key, name) || (selected != "" && key >= selectedKey) {
			continue
		}
		for _, value := range values {
			if id := validID(value); id != "" {
				selectedKey, selected = key, id
				break
			}
		}
	}
	return selected
}

func isOMP(headers http.Header) bool {
	if headerID(headers, "Originator") == "omp" {
		return true
	}
	ua := headerID(headers, "User-Agent")
	for _, prefix := range [...]string{"omp/", "oh-my-pi/"} {
		if strings.HasPrefix(ua, prefix) && numericVersion(ua[len(prefix):]) {
			return true
		}
	}
	return false
}

// OMP's emitted product version is numeric dotted; do not identify a client
// from a substring, a bare name, or an arbitrary product suffix.
func numericVersion(version string) bool {
	if version == "" {
		return false
	}
	previousDigit := false
	for i := range len(version) {
		switch {
		case version[i] >= '0' && version[i] <= '9':
			previousDigit = true
		case version[i] == '.' && previousDigit:
			previousDigit = false
		default:
			return false
		}
	}
	return previousDigit
}

type ids struct {
	thread  string
	session string
}

func jsonIDs(raw string) ids {
	if len(raw) == 0 || len(raw) > maxJSONBytes || !utf8.ValidString(raw) {
		return ids{}
	}
	var fields struct {
		Thread  json.RawMessage `json:"thread_id"`
		Session json.RawMessage `json:"session_id"`
	}
	if json.Unmarshal([]byte(raw), &fields) != nil {
		return ids{}
	}
	return ids{thread: jsonStringID(fields.Thread), session: jsonStringID(fields.Session)}
}

func jsonStringID(raw json.RawMessage) string {
	var value string
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return validID(value)
}

func headerJSONIDs(headers http.Header, name string) ids {
	var result ids
	for _, raw := range headers[name] {
		candidate := jsonIDs(raw)
		if result.thread == "" {
			result.thread = candidate.thread
		}
		if result.session == "" {
			result.session = candidate.session
		}
		if result.thread != "" && result.session != "" {
			return result
		}
	}
	var threadKey, sessionKey string
	canonicalThread, canonicalSession := result.thread != "", result.session != ""
	for key, values := range headers {
		if key == name || !strings.EqualFold(key, name) {
			continue
		}
		for _, raw := range values {
			candidate := jsonIDs(raw)
			if !canonicalThread && candidate.thread != "" && (threadKey == "" || key < threadKey) {
				threadKey, result.thread = key, candidate.thread
			}
			if !canonicalSession && candidate.session != "" && (sessionKey == "" || key < sessionKey) {
				sessionKey, result.session = key, candidate.session
			}
		}
	}
	return result
}

// IsClaudeUserID reports whether a Messages metadata.user_id is a client
// identity string rather than an end user id: a JSON object string
// ({"device_id":...,"session_id":...}) or the legacy
// user_<device>_account_<account>_session_<session> form. It is the shape
// that counts, so a blob without a usable session still matches.
func IsClaudeUserID(userID string) bool {
	s := strings.TrimSpace(userID)
	if strings.HasPrefix(s, "{") {
		return true
	}
	rest, ok := strings.CutPrefix(s, "user_")
	if !ok {
		return false
	}
	_, rest, ok = strings.Cut(rest, "_account_")
	return ok && strings.Contains(rest, "_session_")
}

func claudeSession(userID string) string {
	if len(userID) == 0 || len(userID) > maxJSONBytes {
		return ""
	}
	if strings.HasPrefix(strings.TrimSpace(userID), "{") {
		return jsonIDs(userID).session
	}
	if !strings.HasPrefix(userID, "user_") {
		return ""
	}
	device, rest, ok := strings.Cut(userID[len("user_"):], "_account_")
	if !ok || validID(device) == "" {
		return ""
	}
	account, session, ok := strings.Cut(rest, "_session_")
	if !ok || (account != "" && validID(account) == "") {
		return ""
	}
	return validID(session)
}
