package viamessages

import (
	"encoding/json"

	"github.com/LeanFoundry/mg-nano/internal/serving/adapter/openaicompat"
)

const (
	// webSearchToolType is the Anthropic web search server tool in its basic
	// version. The newer versions add dynamic filtering (it runs through the
	// code execution tool and needs models with programmatic tool calling)
	// and response inclusion control, neither of which web_search_options
	// can ask for; the basic version is also the only one that every
	// deployment kind of this adapter accepts (Claude on Azure AI serves no
	// other). Anthropic lists no beta header for it.
	webSearchToolType = "web_search_20250305"
	// webSearchToolName is the name of the server tool; a client function
	// with the same name would collide with it.
	webSearchToolName = "web_search"
)

// searchContextMaxUses maps search_context_size to the search tool's
// max_uses. Anthropic has no context size; the number of searches the model
// may run is the one control over how much the search adds, and the
// reference gateway maps it this way.
var searchContextMaxUses = map[string]int{"low": 1, "medium": 5, "high": 10}

// locationFields are the members of a web_search_options approximate
// location; Anthropic's user_location carries the same four, flat.
var locationFields = []string{"city", "region", "country", "timezone"}

// addWebSearchTool appends the Anthropic web search server tool built from
// the client's web_search_options to out's tools. A client function tool
// named web_search is a 400: the two cannot share a name.
func addWebSearchTool(out *openaicompat.Object, options json.RawMessage) error {
	tool, err := webSearchTool(options)
	if err != nil {
		return err
	}
	var tools []json.RawMessage
	if prev, has := out.Get("tools"); has {
		tools, _ = openaicompat.Array(prev)
	}
	for _, raw := range tools {
		t, _ := openaicompat.Members(raw)
		if t.GetString("name") == webSearchToolName {
			return unsupported("web_search_options", "web_search_options cannot be combined with a function tool named %s", webSearchToolName)
		}
	}
	data, _ := tool.MarshalJSON()
	out.Set("tools", append(tools, data))
	return nil
}

// webSearchTool builds the server tool: user_location becomes the tool's
// user_location (type approximate and the approximate members, flat) and
// search_context_size becomes max_uses. A member OpenAI does not define is a
// 400.
func webSearchTool(raw json.RawMessage) (openaicompat.Object, error) {
	options, ok := openaicompat.Members(raw)
	if !ok {
		return nil, unsupported("web_search_options", "web_search_options must be an object")
	}
	tool := openaicompat.Object{openaicompat.F("type", webSearchToolType), openaicompat.F("name", webSearchToolName)}
	for _, f := range options {
		if openaicompat.IsNull(f.Value) {
			continue
		}
		switch f.Key {
		case "search_context_size":
			size, _ := openaicompat.String(f.Value)
			uses, known := searchContextMaxUses[size]
			if !known {
				return nil, unsupported("web_search_options", "web_search_options.search_context_size must be low, medium or high")
			}
			tool.Set("max_uses", uses)
		case "user_location":
			loc, err := userLocation(f.Value)
			if err != nil {
				return nil, err
			}
			if loc != nil {
				tool.Set("user_location", loc)
			}
		default:
			return nil, unsupported("web_search_options", "web_search_options.%s is not supported with this model", f.Key)
		}
	}
	return tool, nil
}

// userLocation maps {"type":"approximate","approximate":{city,region,
// country,timezone}} to Anthropic's flat user_location. It returns nil when
// the location names none of the four members, which Anthropic would refuse.
func userLocation(raw json.RawMessage) (openaicompat.Object, error) {
	loc, ok := openaicompat.Members(raw)
	if !ok {
		return nil, unsupported("web_search_options", "web_search_options.user_location must be an object")
	}
	for _, f := range loc {
		if f.Key != "type" && f.Key != "approximate" {
			return nil, unsupported("web_search_options", "web_search_options.user_location.%s is not supported with this model", f.Key)
		}
	}
	if typ, has := loc.Get("type"); has && !openaicompat.IsNull(typ) {
		if s, _ := openaicompat.String(typ); s != "approximate" {
			return nil, unsupported("web_search_options", "web_search_options.user_location.type must be approximate")
		}
	}
	approxRaw, has := loc.Get("approximate")
	if !has || openaicompat.IsNull(approxRaw) {
		return nil, nil
	}
	approx, ok := openaicompat.Members(approxRaw)
	if !ok {
		return nil, unsupported("web_search_options", "web_search_options.user_location.approximate must be an object")
	}
	out := openaicompat.Object{openaicompat.F("type", "approximate")}
	for _, f := range approx {
		known := false
		for _, name := range locationFields {
			known = known || f.Key == name
		}
		if !known {
			return nil, unsupported("web_search_options", "web_search_options.user_location.approximate.%s is not supported with this model", f.Key)
		}
		if openaicompat.IsNull(f.Value) {
			continue
		}
		s, isStr := openaicompat.String(f.Value)
		if !isStr {
			return nil, unsupported("web_search_options", "web_search_options.user_location.approximate.%s must be a string", f.Key)
		}
		if s != "" {
			out.Set(f.Key, s)
		}
	}
	if len(out) == 1 {
		return nil, nil
	}
	return out, nil
}
