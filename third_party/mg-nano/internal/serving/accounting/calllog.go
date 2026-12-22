package accounting

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode/utf8"
)

// CallLog is the record of one call, one JSON object per line.
type CallLog struct {
	RequestID      string             `json:"request_id,omitempty"`
	StartedAt      time.Time          `json:"started_at"`
	EndedAt        time.Time          `json:"ended_at"`
	FirstTokenTime *time.Time         `json:"first_token_time,omitempty"` // unset when no output arrived
	CallType       string             `json:"call_type,omitempty"`
	Endpoint       string             `json:"endpoint,omitempty"`
	APIKey         string             `json:"api_key,omitempty"` // SHA-256 hex
	KeyName        string             `json:"key_name,omitempty"`
	UserID         string             `json:"user_id,omitempty"`
	TeamID         string             `json:"team_id,omitempty"`
	OrganizationID string             `json:"organization_id,omitempty"`
	EndUser        string             `json:"end_user,omitempty"`
	SessionID      string             `json:"session_id,omitempty"`
	Model          string             `json:"model,omitempty"`
	DeploymentID   string             `json:"deployment_id,omitempty"`
	ModelGroup     string             `json:"model_group,omitempty"`
	Provider       string             `json:"provider,omitempty"`
	UpstreamBase   string             `json:"upstream_base,omitempty"`
	MCPTool        string             `json:"mcp_tool,omitempty"`
	Status         string             `json:"status,omitempty"`
	ErrorCode      string             `json:"error_code,omitempty"`
	ErrorMessage   string             `json:"error_message,omitempty"`
	Usage          *Usage             `json:"usage,omitempty"`
	UsageKnown     bool               `json:"usage_known,omitempty"`
	Cost           float64            `json:"cost,omitempty"`
	CostBreakdown  map[string]float64 `json:"cost_breakdown,omitempty"` // component (token class or unit) to cost
	PriceRef       string             `json:"price_ref,omitempty"`      // price document id and version used
	PriceTier      string             `json:"price_tier,omitempty"`     // matched rate set name, empty for the base set
	DurationMs     *int64             `json:"duration_ms,omitempty,string"`
	ClientIP       string             `json:"client_ip,omitempty"`
	Tags           []string           `json:"tags,omitempty"`
	AttrsJSON      []byte             `json:"attrs_json,omitempty"`
	CountDaily     bool               `json:"count_daily,omitempty"`
	TraceID        string             `json:"trace_id,omitempty"`
	CacheHit       bool               `json:"cache_hit,omitempty"`
	Units          map[string]float64 `json:"units,omitempty"` // non-token units by rate key (request, image, audio_input, audio_output, character, query, web_search)
	RequestedModel *string            `json:"requested_model,omitempty"`
	StoreLogRow    bool               `json:"store_log_row,omitempty"`
	ProjectID      string             `json:"project_id,omitempty"`
}

// Usage is the token usage of a call; the classes are disjoint.
type Usage struct {
	InputTokens        int64 `json:"input_tokens,omitempty,string"`
	OutputTokens       int64 `json:"output_tokens,omitempty,string"`
	ReasoningTokens    int64 `json:"reasoning_tokens,omitempty,string"`
	CacheReadTokens    int64 `json:"cache_read_tokens,omitempty,string"`
	CacheWrite5mTokens int64 `json:"cache_write_5m_tokens,omitempty,string"`
	CacheWrite1hTokens int64 `json:"cache_write_1h_tokens,omitempty,string"`
}

// BuildCallLog converts an outcome to the call-log record and returns the
// pricing it used. Only a successful outcome with observed usage costs
// anything; a failure keeps usage_known false and cost 0.
//
// The record's token classes are disjoint (input_tokens is uncached input
// only), so the record total is the sum of its fields, and cost equals the
// sum of cost_breakdown. With a margin, cost is the customer cost and
// cost_breakdown carries the margin amount as the component "margin"; the
// provider cost is cost minus that component.
func BuildCallLog(o *Outcome) (*CallLog, Priced, error) {
	var priced Priced
	success := o.Status == StatusSuccess
	if success {
		priced = Price(o.Price, o.PriceRef, o.Usage, o.Started, o.Request, o.MarginPercent, o.FeePercent)
	}
	ended := o.Ended
	if ended.IsZero() {
		ended = o.Started
	}
	rec := &CallLog{
		RequestID: clean(o.RequestID), StartedAt: o.Started.UTC(), EndedAt: ended.UTC(),
		CallType: o.CallType, Endpoint: clean(o.Endpoint),
		APIKey: clean(o.APIKey), KeyName: clean(o.KeyName), UserID: clean(o.UserID), TeamID: clean(o.TeamID),
		ProjectID: clean(o.ProjectID), OrganizationID: clean(o.OrganizationID), EndUser: clean(o.EndUser), SessionID: clean(o.SessionID),
		Model: clean(o.Model), DeploymentID: clean(o.DeploymentID), ModelGroup: clean(o.ModelGroup),
		Provider: clean(o.Provider), UpstreamBase: clean(o.UpstreamBase), MCPTool: clean(o.MCPTool),
		Status: string(o.Status), ClientIP: clean(o.ClientIP), TraceID: clean(o.TraceID),
		Tags: tagsOf(o.Tags), CountDaily: true, StoreLogRow: true,
		CacheHit: false,
	}
	if o.RequestedModel != "" {
		requested := clean(o.RequestedModel)
		rec.RequestedModel = &requested
	}
	if !o.FirstToken.IsZero() {
		first := o.FirstToken.UTC()
		rec.FirstTokenTime = &first
	}
	if !o.Started.IsZero() {
		ms := ended.Sub(o.Started).Milliseconds()
		rec.DurationMs = &ms
	}
	if o.Error != nil {
		rec.ErrorCode, rec.ErrorMessage = clean(o.Error.Code), clean(o.Error.Message)
	}
	if success {
		u := o.Usage
		rec.UsageKnown = u.Known
		rec.Usage = &Usage{
			InputTokens: u.Input, OutputTokens: u.Output, ReasoningTokens: u.Reasoning,
			CacheReadTokens: u.CacheRead, CacheWrite5mTokens: u.CacheWrite5m, CacheWrite1hTokens: u.CacheWrite1h,
		}
		rec.Units = unitsOf(u.Units)
		rec.Cost, rec.CostBreakdown = priced.Cost, priced.Breakdown
		rec.PriceRef, rec.PriceTier = clean(priced.PriceRef), clean(priced.Tier)
	} else {
		rec.Usage = &Usage{}
	}
	attrs, err := attrsJSON(o, priced)
	if err != nil {
		return nil, priced, fmt.Errorf("encode attrs: %w", err)
	}
	rec.AttrsJSON = attrs
	return rec, priced, nil
}

// unitsOf copies the unit counts of a call for the record, nil when the call
// has none, so the record never shares the map with the stream state.
func unitsOf(m map[string]float64) map[string]float64 {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

// maxClientUserIDChars caps attrs.client_user_id; Claude Code's value is a
// few hundred characters.
const maxClientUserIDChars = 4096

// attrsJSON is the open-ended part of the record: the retry counters, the
// stream and write-failure markers, the price notes, the client's
// x-mg-metadata and client_user_id, the request's metadata.user_id verbatim
// (Claude Code puts device, account and session ids there; longer than
// maxClientUserIDChars it is cut like a body). Empty members are omitted.
func attrsJSON(o *Outcome, p Priced) ([]byte, error) {
	m := map[string]any{}
	if o.Attempts > 0 {
		m["attempts"] = o.Attempts
	}
	if o.Retries > 0 {
		m["retries"] = o.Retries
	}
	if o.Fallbacks > 0 {
		m["fallbacks"] = o.Fallbacks
	}
	if o.OverheadMS > 0 {
		m["overhead_ms"] = o.OverheadMS
	}
	if o.StreamIncomplete != "" {
		m["stream_incomplete"] = o.StreamIncomplete
	}
	if o.ClientWriteFailed {
		m["client_write_failed"] = true
	}
	if o.Status == StatusSuccess {
		switch {
		case p.None:
			m["price"] = "none"
		case p.Err != nil:
			m["price"] = "error"
		}
		if len(p.Unpriced) > 0 {
			m["unpriced"] = p.Unpriced
		}
		if p.Reported {
			m["cost_source"] = "reported"
		}
		if p.FeePercent > 0 {
			m["provider_fee_percent"] = p.FeePercent
		}
		if p.MarginPercent > 0 {
			m["margin_percent"] = p.MarginPercent
		}
	}
	if len(o.Metadata) > 0 {
		m["metadata"] = o.Metadata
	}
	if md, ok := o.RequestBody["metadata"].(map[string]any); ok {
		if uid, ok := md["user_id"].(string); ok && strings.TrimSpace(uid) != "" {
			m["client_user_id"] = truncate(clean(uid), maxClientUserIDChars)
		}
	}
	return json.Marshal(m)
}

// truncate returns s cut to limit code points, 35% from the start and 65%
// from the end around a marker that counts what was left out.
func truncate(s string, limit int) string {
	// A string never has more code points than bytes.
	if limit <= 0 || len(s) <= limit || utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	head := limit * 35 / 100
	tail := limit - head
	skipped := len(runes) - head - tail
	return string(runes[:head]) + fmt.Sprintf("... [truncated %d chars] ...", skipped) + string(runes[len(runes)-tail:])
}

// clean makes s valid UTF-8, which the JSON record needs; a client
// controls several of these values.
func clean(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

// tagsOf cleans tags and drops empty ones.
func tagsOf(tags []string) []string {
	var out []string
	for _, t := range tags {
		if t = clean(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}
