package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultOrigin = "https://api.commandcode.ai"
	whoamiPath    = "/alpha/whoami"
	creditsPath   = "/alpha/billing/credits"
	maxBodyBytes  = 1 << 20
)

// resolveOrigin keeps only the origin of the inference base, since the account
// routes sit at the host root. A blank or unparseable base means the default.
func resolveOrigin(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return defaultOrigin
	}
	return u.Scheme + "://" + u.Host
}

// getJSON returns the unwrapped JSON object. Only a 401 maps to
// ErrUnauthorized; any other failure is a plain error.
func getJSON(ctx context.Context, client *http.Client, target, apiKey string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("usage: %s returned %d", req.URL.Path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBodyBytes {
		return nil, fmt.Errorf("usage: %s body is too large", req.URL.Path)
	}
	var body any
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	obj, ok := body.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("usage: %s returned a non-object body", req.URL.Path)
	}
	if data, ok := obj["data"].(map[string]any); ok {
		return data, nil
	}
	return obj, nil
}

func fetchCommandCode(ctx context.Context, client *http.Client, baseURL, apiKey string) (*Report, error) {
	origin := resolveOrigin(baseURL)
	whoami, err := getJSON(ctx, client, origin+whoamiPath, apiKey)
	if err != nil {
		return nil, err
	}
	user, _ := whoami["user"].(map[string]any)
	if nonEmptyString(user["id"]) == "" {
		return nil, fmt.Errorf("usage: whoami has no user id")
	}
	creditsURL := origin + creditsPath
	if org, _ := whoami["org"].(map[string]any); nonEmptyString(org["id"]) != "" {
		creditsURL += "?orgId=" + url.QueryEscape(nonEmptyString(org["id"]))
	}
	body, err := getJSON(ctx, client, creditsURL, apiKey)
	if err != nil {
		return nil, err
	}
	credits, ok := body["credits"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("usage: no credits in response")
	}
	_, monthly := finiteNumber(credits["monthlyCredits"])
	_, purchased := finiteNumber(credits["purchasedCredits"])
	_, free := finiteNumber(credits["freeCredits"])
	if !monthly && !purchased && !free {
		return nil, fmt.Errorf("usage: no credit balance in response")
	}
	report := &Report{Provider: "commandcode", PlanType: nonEmptyString(credits["planId"])}
	windows, _ := body["windowLimits"].(map[string]any)
	for _, w := range []struct{ key, id string }{{"fiveHour", "5h"}, {"weekly", "7d"}} {
		if limit, ok := windowLimit(w.id, windows[w.key]); ok {
			report.Limits = append(report.Limits, limit)
		}
	}
	return report, nil
}

func windowLimit(id string, raw any) (Limit, bool) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return Limit{}, false
	}
	used, ok := finiteNumber(obj["used"])
	if !ok {
		return Limit{}, false
	}
	limit := Limit{ID: id, WindowID: id}
	if limitCap, ok := finiteNumber(obj["cap"]); ok && limitCap > 0 {
		limit.UsedFraction = used / limitCap
		limit.HasFraction = true
	}
	if ms, ok := positiveTimestampMs(obj["resetAt"]); ok {
		limit.ResetsAt = time.UnixMilli(ms)
	}
	return limit, true
}

func nonEmptyString(v any) string {
	s, _ := v.(string)
	return s
}

func finiteNumber(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// positiveTimestampMs reads a number or numeric string as an epoch time;
// values below 1e12 are seconds.
func positiveTimestampMs(v any) (int64, bool) {
	f, ok := finiteNumber(v)
	if s, isString := v.(string); isString {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		f, ok = parsed, err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0)
	}
	if !ok || f <= 0 {
		return 0, false
	}
	if f < 1e12 {
		f *= 1000
	}
	if f >= math.MaxInt64 {
		return 0, false
	}
	return int64(f), true
}
