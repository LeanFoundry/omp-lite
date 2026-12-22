package router

import (
	"maps"
	"strings"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// resolution is the candidate list for one request before the cooldown and
// order filters.
type resolution struct {
	// model is the model group after alias resolution.
	model string
	deps  []*settings.Deployment
}

// visible keeps the deployments a team may use: those that belong to no team
// and those of the team itself.
func visible(deps []*settings.Deployment, team string) []*settings.Deployment {
	out := make([]*settings.Deployment, 0, len(deps))
	for _, d := range deps {
		if owner := d.Info.TeamID; owner == "" || owner == team {
			out = append(out, d)
		}
	}
	return out
}

// resolve is resolveAll narrowed by req.Only. A request whose Only keeps no
// deployment of the group is unknown.
func (c *config) resolve(req Request) (resolution, error) {
	res, err := c.resolveAll(req)
	if err != nil || req.Only == nil {
		return res, err
	}
	deps := make([]*settings.Deployment, 0, len(res.deps))
	for _, d := range res.deps {
		if req.Only(d) {
			deps = append(deps, d)
		}
	}
	if len(deps) == 0 {
		return resolution{}, UnknownModel(req.Model)
	}
	return resolution{model: res.model, deps: deps}, nil
}

// resolveAll finds the deployments that can serve the requested model:
//
//  1. an alias is replaced by its model group;
//  2. a team's own deployments published under that name (Info.TeamPublicName);
//  3. the deployments of the group, minus those that belong to another team;
//  4. when no group has that name, the wildcard groups, then the team's
//     wildcard names, the pattern with the most literal text first.
//
// A model that matches none of them is unknown.
func (c *config) resolveAll(req Request) (resolution, error) {
	model := req.Model
	if target, ok := c.v.Router.Aliases[model]; ok {
		model = target
	}
	team := req.TeamID
	if team != "" {
		var own []*settings.Deployment
		for _, d := range c.v.Deployments {
			if d.Info.TeamID == team && d.Info.TeamPublicName == model {
				own = append(own, d)
			}
		}
		if len(own) > 0 {
			return resolution{model: model, deps: own}, nil
		}
	}
	if all := c.v.DeploymentsFor(model); len(all) > 0 {
		if deps := visible(all, team); len(deps) > 0 {
			return resolution{model: model, deps: deps}, nil
		}
		return resolution{}, UnknownModel(req.Model)
	}
	if deps := visible(routePatterns(c.patterns, model), team); len(deps) > 0 {
		return resolution{model: model, deps: deps}, nil
	}
	if team != "" {
		if deps := routePatterns(c.teamPatterns[team], model); len(deps) > 0 {
			return resolution{model: model, deps: deps}, nil
		}
	}
	return resolution{}, UnknownModel(req.Model)
}

// UnknownModel is the error for a model that no deployment serves.
func UnknownModel(model string) *Error {
	return &Error{
		Status:  404,
		Code:    "model_not_found",
		Message: "The model `" + model + "` does not exist or you do not have access to it.",
		kind:    ErrUnknownModel,
	}
}

// routePatterns returns the deployments of the first pattern that matches the
// model, copied with the wildcard parts filled into the upstream model.
func routePatterns(patterns []*pattern, model string) []*settings.Deployment {
	for _, p := range patterns {
		groups := p.re.FindStringSubmatch(model)
		if groups == nil {
			continue
		}
		out := make([]*settings.Deployment, len(p.deps))
		for i, d := range p.deps {
			out[i] = wildcardCopy(d, model, groups[1:])
		}
		return out
	}
	return nil
}

// wildcardCopy returns a copy of d whose upstream model has each "*"
// replaced, in order, by the matched parts. A deployment whose model has no
// "*" keeps it.
func wildcardCopy(d *settings.Deployment, request string, groups []string) *settings.Deployment {
	cp := *d
	cp.Params = maps.Clone(d.Params)
	if strings.Contains(d.Model, "*") {
		m := d.Model
		if len(groups) > strings.Count(m, "*") {
			m = request
		} else {
			for _, g := range groups {
				m = strings.Replace(m, "*", g, 1)
			}
		}
		cp.Model = m
	}
	return &cp
}
