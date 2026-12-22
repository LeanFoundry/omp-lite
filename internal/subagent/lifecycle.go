package subagent

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"omp-lite/internal/tools"
)

// childRun is the shared state of one child goroutine. The executing
// goroutine mutates it through the set methods; the waiting parent may read a
// snapshot when cancellation bounds the wait. Every method takes the mutex, so
// a late-finishing child never races a bounded return.
type childRun struct {
	mu       sync.Mutex
	result   tools.TaskReport // Text is kept in text and joined by report
	text     strings.Builder
	fresh    bool // a request began and has streamed no text yet
	worktree string
	notes    []string
	done     chan struct{} // the report is final
	exited   chan struct{} // the goroutine ended, which can be after done
	finished bool
	// delivered is set once RunTask took the report for the parent; only then
	// may release drop its payload.
	delivered bool
	cancel    context.CancelFunc
	started   time.Time
	ended     time.Time
}

func newChildRun(description string, cancel context.CancelFunc) *childRun {
	return &childRun{
		result:  tools.TaskReport{Description: description},
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		cancel:  cancel,
		started: time.Now(),
	}
}

func (c *childRun) setModel(model string) {
	c.mu.Lock()
	c.result.Model = model
	c.mu.Unlock()
}

func (c *childRun) setSession(path string) {
	c.mu.Lock()
	c.result.Session = path
	c.mu.Unlock()
}

func (c *childRun) setWorktree(path string) {
	c.mu.Lock()
	c.worktree = path
	c.mu.Unlock()
}

func (c *childRun) setNote(note string) {
	c.mu.Lock()
	c.notes = append(c.notes, note)
	c.mu.Unlock()
}

func (c *childRun) notesSnapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.notes...)
}

func (c *childRun) setArtifacts(paths []string) {
	c.mu.Lock()
	c.result.Artifacts = append([]string(nil), paths...)
	c.mu.Unlock()
}

// beginRequest marks the start of a provider request. The first text it
// streams replaces the text of the request before, so the report holds the
// final reply only, not a failed attempt's fragment or text written before a
// tool call.
func (c *childRun) beginRequest() {
	c.mu.Lock()
	c.fresh = true
	c.mu.Unlock()
}

// streamText adds one streamed delta of the current request.
func (c *childRun) streamText(delta string) {
	if delta == "" {
		return
	}
	c.mu.Lock()
	if c.fresh {
		c.text.Reset()
		c.fresh = false
	}
	c.text.WriteString(delta)
	c.mu.Unlock()
}

func (c *childRun) appendText(delta string) {
	if delta == "" {
		return
	}
	c.mu.Lock()
	c.text.WriteString(delta)
	c.mu.Unlock()
}

// capText keeps the first and last limit/2 bytes of the report text when it
// is longer than limit, with a marker between them. It returns the full text
// and true when it cut, so the caller can save it.
func (c *childRun) capText(limit int) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	text := c.text.String()
	if len(text) <= limit {
		return "", false
	}
	head, tail := limit/2, limit/2
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail > 0 && !utf8.RuneStart(text[len(text)-tail]) {
		tail--
	}
	omitted := len(text) - head - tail
	c.text.Reset()
	fmt.Fprintf(&c.text, "%s\n\n[... %d bytes omitted ...]\n\n%s", text[:head], omitted, text[len(text)-tail:])
	return text, true
}

func (c *childRun) setError(message string) {
	c.mu.Lock()
	c.result.Error = message
	c.mu.Unlock()
}

func (c *childRun) setCanceled(canceled bool) {
	c.mu.Lock()
	c.result.Canceled = canceled
	c.mu.Unlock()
}

// complete marks the child finished and releases waiters. It is idempotent: a
// bounded parent return may complete first and a late goroutine must not close
// done twice.
func (c *childRun) complete() {
	c.mu.Lock()
	if c.finished {
		c.mu.Unlock()
		return
	}
	c.finished = true
	c.ended = time.Now()
	c.mu.Unlock()
	close(c.done)
}

// report copies the result with its text and artifacts; the caller holds mu.
func (c *childRun) report() tools.TaskReport {
	report := c.result
	report.Text = c.text.String()
	report.Artifacts = append([]string(nil), c.result.Artifacts...)
	return report
}

func (c *childRun) snapshot() tools.TaskReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.report()
}

// takeReport is snapshot for the report RunTask hands to the parent: it marks
// the child delivered, so the table cannot release its text before then.
func (c *childRun) takeReport() tools.TaskReport {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.delivered = true
	return c.report()
}

func (c *childRun) worktreePath() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.worktree
}

// keepFinishedReports is how many of the newest finished children keep their
// report text, notes and artifact list; older delivered ones keep only their
// identity and status, so a long session does not hold every report in memory.
const keepFinishedReports = 32

// release drops the heavy parts of a finished child's report.
func (c *childRun) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.text.Reset()
	c.notes = nil
	c.result.Artifacts = nil
}

// childTable keeps every child run addressable after it finishes, so the
// parent can retrieve a completed result and Close can cancel whatever is
// still active. Entries are never removed, because the shell numbers children
// by position; old finished ones only lose their report payload.
type childTable struct {
	mu     sync.Mutex
	byID   map[uint64]*childRun
	order  []uint64
	nextID uint64
}

func newChildTable() *childTable {
	return &childTable{byID: make(map[uint64]*childRun)}
}

func (t *childTable) add(c *childRun) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextID++
	id := t.nextID
	t.byID[id] = c
	t.order = append(t.order, id)
	kept := 0
	for i := len(t.order) - 1; i >= 0; i-- {
		old := t.byID[t.order[i]]
		old.mu.Lock()
		finished, delivered := old.finished, old.delivered
		old.mu.Unlock()
		if !finished {
			continue
		}
		if kept++; kept > keepFinishedReports && delivered {
			old.release()
		}
	}
	return id
}

func (t *childTable) all() []*childRun {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*childRun, 0, len(t.order))
	for _, id := range t.order {
		out = append(out, t.byID[id])
	}
	return out
}

func (t *childTable) active() []*childRun {
	var out []*childRun
	for _, c := range t.all() {
		c.mu.Lock()
		finished := c.finished
		c.mu.Unlock()
		if !finished {
			out = append(out, c)
		}
	}
	return out
}

// running lists the children whose goroutine has not ended. A canceled one can
// be reported already and still be about to save its work.
func (t *childTable) running() []*childRun {
	return slices.DeleteFunc(t.all(), func(c *childRun) bool {
		select {
		case <-c.exited:
			return true
		default:
			return false
		}
	})
}

// lookup finds a completed (or in-flight) child by transcript path.
func (t *childTable) lookup(sessionPath string) (tools.TaskReport, bool) {
	for _, c := range t.all() {
		report := c.snapshot()
		if report.Session == sessionPath {
			return report, true
		}
	}
	return tools.TaskReport{}, false
}

// Results returns a snapshot of every child this runner has started, in start
// order. Completed children stay here after their goroutine ends.
func (r *Runner) Results() []tools.TaskReport {
	r.init()
	runs := r.children.all()
	out := make([]tools.TaskReport, 0, len(runs))
	for _, c := range runs {
		out = append(out, c.snapshot())
	}
	return out
}

// Lookup returns one child result by its transcript path.
func (r *Runner) Lookup(sessionPath string) (tools.TaskReport, bool) {
	r.init()
	return r.children.lookup(sessionPath)
}

// Active returns the transcript paths of children that have not finished.
// A child that has not created its session yet appears as an empty string.
func (r *Runner) Active() []string {
	r.init()
	var out []string
	for _, c := range r.children.active() {
		out = append(out, c.snapshot().Session)
	}
	sort.Strings(out)
	return out
}

// Status is one child's live state for the shell's agents view. Report is the
// same value Results returns; Running and Elapsed describe the goroutine.
type Status struct {
	Report  tools.TaskReport
	Running bool
	Started time.Time
	Elapsed time.Duration
}

// Statuses returns every child this runner has started, in start order,
// including children that are still running. It is the monitoring snapshot
// behind the double-left-arrow agents view.
func (r *Runner) Statuses() []Status {
	r.init()
	runs := r.children.all()
	now := time.Now()
	out := make([]Status, 0, len(runs))
	for _, c := range runs {
		c.mu.Lock()
		end := c.ended
		running := !c.finished
		if running {
			end = now
		}
		st := Status{
			Report:  c.report(),
			Running: running,
			Started: c.started,
			Elapsed: end.Sub(c.started),
		}
		c.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// Close cancels every active child, waits up to CancelGrace for them to stop,
// and removes worktrees they left behind. A child that is saving its changes,
// canceled or not, is waited for, so the process does not exit in between. It
// returns an error when children were still running or saving afterwards. It is
// safe to call more than once.
func (r *Runner) Close() error {
	r.init()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	r.mu.Unlock()

	running := r.children.running()
	for _, c := range running {
		if c.cancel != nil {
			c.cancel()
		}
	}
	grace := r.cancelGrace()
	timer := time.NewTimer(grace)
	defer timer.Stop()
wait:
	for _, c := range running {
		select {
		case <-c.exited:
		case <-timer.C:
			break wait
		}
	}
	saving := r.worktrees.closeAll()
	// Twice saveTimeout: reading the changes, then removing the tree.
	deadline := time.After(2 * saveTimeout)
	for i, w := range saving {
		select {
		case <-w.removed:
		case <-deadline:
			return fmt.Errorf("subagent: %d child(ren) still saving changes %s after cancellation", len(saving)-i, 2*saveTimeout)
		}
	}
	if stuck := r.children.running(); len(stuck) > 0 {
		return fmt.Errorf("subagent: %d child(ren) still running %s after cancellation; their worktrees were removed", len(stuck), grace)
	}
	return nil
}

func (r *Runner) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}
