package openaicompat

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// MergeDeployment returns the request kwargs: the deployment's params under
// the client body, the client winning even with null. "model" is left out;
// adapters use the deployment model. Tools are the deployment's tools followed
// by the client's when the deployment sets any.
//
// The result contains deployment secrets such as api_key; callers forward
// only allow-listed keys (see ConnectionParams).
func MergeDeployment(client Object, params map[string]any) (Object, error) {
	merged := make(Object, 0, len(client)+len(params))
	for _, f := range client {
		if f.Key == "model" {
			continue
		}
		merged = append(merged, f)
	}
	// The deployment's params are a map, so sort them for a body whose key
	// order does not change between requests.
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := params[k]
		if k == "model" || merged.Has(k) {
			continue
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("params.%s: %w", k, err)
		}
		merged = append(merged, Field{Key: k, Value: raw})
	}
	if depTools, ok := params["tools"]; ok && depTools != nil {
		raw, _ := json.Marshal(depTools)
		dep, isList := Array(raw)
		if !isList {
			return nil, errors.New("deployment params.tools is not a list")
		}
		if len(dep) > 0 {
			clientTools, _ := client.Get("tools")
			var req []json.RawMessage
			if !IsNull(clientTools) {
				if req, ok = Array(clientTools); !ok {
					return nil, errors.New("request tools is not a list while the deployment sets tools")
				}
			}
			merged.Set("tools", append(dep, req...))
		}
	}
	return merged, nil
}

// ThinkingEffort maps an Anthropic thinking object to an OpenAI reasoning
// effort: type "enabled" with budget_tokens >= 10000 is "high", >= 5000
// "medium", >= 2000 "low", else "minimal". A missing or non-numeric budget
// counts as 0. ok is false when thinking is not enabled.
func ThinkingEffort(thinking Object) (effort string, ok bool) {
	if thinking.GetString("type") != "enabled" {
		return "", false
	}
	raw, _ := thinking.Get("budget_tokens")
	budget, _ := Number(raw)
	switch {
	case budget >= 10000:
		return "high", true
	case budget >= 5000:
		return "medium", true
	case budget >= 2000:
		return "low", true
	}
	return "minimal", true
}
