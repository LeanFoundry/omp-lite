package tools

import "fmt"

// Plan mode blocks file mutation and shell execution while the agent is still
// presenting a plan. The documented result is:
//
//	Error: plan mode is active; <tool> is a mutating tool and was blocked.
//	Present the plan and wait for approval before making changes.
//
// Read-only tools, and the todo/ask tools that only affect the checklist and
// the conversation, stay available so the model can describe the plan.
const planModeResult = "Error: plan mode is active; %s is a mutating tool and was blocked. Present the plan and wait for approval before making changes."

var planSafeTools = map[string]bool{
	"todo":  true,
	"ask":   true,
	"read":  true,
	"glob":  true,
	"grep":  true,
	"fetch": true,
}

// planModeBlock reports whether plan mode must refuse the call.
func planModeBlock(tool, tier string) (bool, string) {
	if planSafeTools[tool] {
		return false, ""
	}
	switch normalizeTier(tier) {
	case "write", "shell":
		return true, fmt.Sprintf(planModeResult, tool)
	}
	return false, ""
}
