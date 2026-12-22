package server

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// phaseTimer is the context of one provider attempt. The router's timeout
// applies per phase (connect, response headers, each gap between body
// reads), not to the whole response, so the handler restarts the timer after
// every event it receives.
//
// When the timer fires, the context is canceled and Err reports
// context.DeadlineExceeded, so adapters classify the failure as a timeout
// exactly as they would for a context.WithTimeout deadline.
type phaseTimer struct {
	context.Context
	cancel  context.CancelFunc
	timeout time.Duration

	mu       sync.Mutex
	timer    *time.Timer
	deadline time.Time
	expired  atomic.Bool
}

// newPhaseTimer starts the first phase.
func newPhaseTimer(parent context.Context, timeout time.Duration) *phaseTimer {
	ctx, cancel := context.WithCancel(parent)
	t := &phaseTimer{Context: ctx, cancel: cancel, timeout: timeout}
	t.deadline = time.Now().Add(timeout)
	t.timer = time.AfterFunc(timeout, func() {
		t.expired.Store(true)
		cancel()
	})
	return t
}

// Restart begins a new phase with the full timeout. It does nothing after
// the timer has fired.
func (t *phaseTimer) Restart() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.expired.Load() {
		return
	}
	if t.timer.Stop() {
		t.deadline = time.Now().Add(t.timeout)
		t.timer.Reset(t.timeout)
	}
}

// Stop ends the attempt: the timer no longer fires and the context is
// canceled, which releases the provider connection if it is still open.
func (t *phaseTimer) Stop() {
	t.mu.Lock()
	t.timer.Stop()
	t.mu.Unlock()
	t.cancel()
}

// Expired reports whether a phase ran out of time.
func (t *phaseTimer) Expired() bool { return t.expired.Load() }

// Deadline reports the end of the current phase.
func (t *phaseTimer) Deadline() (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.deadline, true
}

// Err reports context.DeadlineExceeded after the timer fired.
func (t *phaseTimer) Err() error {
	if t.expired.Load() {
		return context.DeadlineExceeded
	}
	return t.Context.Err()
}
