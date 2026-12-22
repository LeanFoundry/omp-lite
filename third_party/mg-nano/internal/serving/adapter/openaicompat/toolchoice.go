package openaicompat

// FlattenFunctionToolChoice rewrites a Chat Completions tool_choice that
// forces one function, {"type":"function","function":{"name":N}}, into the
// Responses form, {"type":"function","name":N}. The Responses API refuses the
// nested form with "Missing required parameter: 'tool_choice.name'". Any
// other value stays as it is: the strings, an object that is already flat, a
// nested object without a name, and every other type.
func FlattenFunctionToolChoice(body *Object) {
	raw, ok := body.Get("tool_choice")
	if !ok {
		return
	}
	choice, ok := Members(raw)
	if !ok || choice.GetString("type") != "function" {
		return
	}
	fnRaw, ok := choice.Get("function")
	if !ok {
		return
	}
	fn, ok := Members(fnRaw)
	if !ok || fn.GetString("name") == "" {
		return
	}
	name, _ := fn.Get("name")
	body.Set("tool_choice", Object{F("type", "function"), FRaw("name", name)})
}
