package script

import (
	"context"
	"time"
)

// clock is one script's timeout. It stops while the host waits for the user.
// A script makes one host call at a time, so pauses neither nest nor race.
type clock struct {
	timer   *time.Timer
	left    time.Duration // what remained when the timer last started
	started time.Time
}

type clockKey struct{}

// withTimeout is context.WithTimeout for a script: PauseTimeout can stop the
// countdown. An expiry shows as context.Cause context.DeadlineExceeded.
func withTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	c := &clock{left: timeout, started: time.Now()}
	c.timer = time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) })
	return context.WithValue(ctx, clockKey{}, c), func() {
		c.timer.Stop()
		cancel(nil)
	}
}

// PauseTimeout stops the timeout of the script ctx belongs to until resume is
// called. Canceling the call still ends ctx.
func PauseTimeout(ctx context.Context) (resume func()) {
	c, ok := ctx.Value(clockKey{}).(*clock)
	if !ok || !c.timer.Stop() {
		return func() {}
	}
	c.left -= time.Since(c.started)
	return func() {
		c.started = time.Now()
		c.timer.Reset(c.left)
	}
}

// timeLeft is how much of the script's timeout remains.
func timeLeft(ctx context.Context) (time.Duration, bool) {
	c, ok := ctx.Value(clockKey{}).(*clock)
	if !ok {
		return 0, false
	}
	return c.left - time.Since(c.started), true
}
