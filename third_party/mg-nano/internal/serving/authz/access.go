package authz

import (
	"sort"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// resolveGroup maps a requested model name to its model group: the team's
// alias first, then the router alias. A name that is neither is its own
// group.
func resolveGroup(v *settings.Version, teamAliases map[string]string, model string) string {
	if g, ok := teamAliases[model]; ok && g != "" {
		return g
	}
	if g, ok := v.Router.Aliases[model]; ok && g != "" {
		return g
	}
	return model
}

// publicModels lists the model names the gateway advertises to a caller of
// the given team: groups with a valid, enabled, visible deployment, router
// aliases of those groups, the team's aliases of them and the team's own
// deployments under their public names.
func publicModels(v *settings.Version, team string, teamAliases map[string]string) []string {
	visible := map[string]bool{}
	for _, d := range v.Deployments {
		if d.Group == "" || strings.Contains(d.Group, "*") || d.Invalid != "" || d.Info.Disabled || d.Info.Hidden {
			continue
		}
		switch d.Info.TeamID {
		case "":
			visible[d.Group] = true
		case team:
			if d.Info.TeamPublicName != "" {
				visible[d.Info.TeamPublicName] = true
			}
		}
	}
	groups := make(map[string]bool, len(visible))
	for g := range visible {
		groups[g] = true
	}
	for alias, target := range v.Router.Aliases {
		if groups[target] {
			visible[alias] = true
		}
	}
	for alias, target := range teamAliases {
		if groups[target] {
			visible[alias] = true
		}
	}
	out := make([]string, 0, len(visible))
	for m := range visible {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}
