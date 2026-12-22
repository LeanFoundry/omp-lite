package subagent

import (
	"context"
	"fmt"
	"math"
	"sync"
)

// softRequestBudget mirrors omp's per-agent ceilings: the default key applies
// to agents without an entry, and task.softRequestBudget can only lower them.
var softRequestBudget = map[string]int{
	"scout":   100,
	"sonic":   100,
	"default": 200,
}

// budgetStopGraceRequests is how many requests the forced final report may use
// after a budget stop before the child is aborted.
const budgetStopGraceRequests = 5

// budgetStopPrompt is omp's forced wrap-up reminder for an unstructured child.
const budgetStopPrompt = `<system-reminder>
Request budget crossed; in-flight turn stopped → forced wrap-up. Tools disabled. Reply NOW with best final report from completed work; this message is your result.

- Consolidate all gathered value; mark remaining gaps incomplete, do not investigate further.
</system-reminder>`

// resolveSoftRequestBudget returns the effective budget for an agent; 0 means
// the guard is off.
func resolveSoftRequestBudget(agentName string, configured int) int {
	if configured <= 0 {
		return 0
	}
	ceiling, ok := softRequestBudget[agentName]
	if !ok {
		ceiling = softRequestBudget["default"]
	}
	return min(configured, ceiling)
}

func budgetNotice(requests, budget int) string {
	return fmt.Sprintf("[budget notice] You have used %d requests in this run (soft budget: %d). Wrap up now: finish the current step and deliver your final report. At %d requests the run is force-stopped and you will be asked to report whatever you have.",
		requests, budget, budgetStopThreshold(budget))
}

func budgetStopThreshold(budget int) int {
	return int(math.Ceil(float64(budget) * 1.5))
}

// budgetGuard counts one child's provider requests. At the budget it steers
// the child to wrap up; at 1.5x it stops the free-running turn so the runner
// can ask for a forced final report; budgetStopGraceRequests later it aborts.
type budgetGuard struct {
	budget int
	notice bool
	steer  func(string)

	mu       sync.Mutex
	requests int
	noticed  bool
	stopped  bool
	aborted  bool
	cancel   context.CancelFunc // cancels the current turn
}

// startTurn derives the context for one turn; the guard cancels it to stop.
func (g *budgetGuard) startTurn(ctx context.Context) context.Context {
	turnCtx, cancel := context.WithCancel(ctx)
	g.mu.Lock()
	g.cancel = cancel
	g.mu.Unlock()
	return turnCtx
}

// after counts a finished request and applies the budget.
func (g *budgetGuard) after() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests++
	stop := budgetStopThreshold(g.budget)
	switch {
	case g.stopped:
		if g.requests >= stop+budgetStopGraceRequests {
			g.aborted = true
			g.cancel()
		}
	case g.requests >= stop:
		g.stopped = true
		g.cancel()
	case g.notice && !g.noticed && g.requests >= g.budget:
		g.noticed = true
		g.steer(budgetNotice(g.requests, g.budget))
	}
}

func (g *budgetGuard) state() (stopped, aborted bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stopped, g.aborted
}
