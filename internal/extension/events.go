package extension

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// EventQueueDepth bounds one extension's pending events. A slow extension
// drops its oldest queued event rather than blocking the transcript writer.
const EventQueueDepth = 64

// EventDeadline bounds one event delivery. The dispatcher never holds a turn
// longer than this per extension.
const EventDeadline = 2 * time.Second

type eventItem struct {
	name    string
	payload map[string]any
}

type subscriber struct {
	instance *Instance
	queue    chan eventItem
	done     chan struct{}
	// pending counts events queued or being delivered, so Flush also waits
	// for the one run has already taken off the queue.
	pending atomic.Int64
}

// Dispatcher delivers subscribed session, agent, tool, and shutdown events to
// extensions in order. Emit never blocks: a full queue drops the oldest item.
type Dispatcher struct {
	subs    []*subscriber
	timeout time.Duration

	mu      sync.Mutex
	dropped int
	closed  bool
}

// NewDispatcher wires a subscriber per instance that declares at least one
// event and starts each one in the background. timeout bounds startup; zero
// uses the default.
func NewDispatcher(loader *Loader, timeout time.Duration) *Dispatcher {
	if timeout <= 0 {
		timeout = DefaultStartupTimeout
	}
	d := &Dispatcher{timeout: timeout}
	if loader == nil {
		return d
	}
	for _, inst := range loader.Instances {
		if len(inst.Manifest.Events) == 0 {
			continue
		}
		sub := &subscriber{
			instance: inst,
			queue:    make(chan eventItem, EventQueueDepth),
			done:     make(chan struct{}),
		}
		d.subs = append(d.subs, sub)
		go d.run(sub)
	}
	return d
}

// Emit queues one event for every subscriber of that name, in order.
func (d *Dispatcher) Emit(name string, payload map[string]any) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	item := eventItem{name: name, payload: payload}
	for _, sub := range d.subs {
		if !sub.instance.Manifest.Subscribed(name) {
			continue
		}
		sub.pending.Add(1)
		select {
		case sub.queue <- item:
		default:
			// Drop the oldest queued event so the newest is preserved; count
			// the loss for diagnostics instead of blocking the turn.
			select {
			case <-sub.queue:
				sub.pending.Add(-1)
				d.mu.Lock()
				d.dropped++
				d.mu.Unlock()
			default:
			}
			select {
			case sub.queue <- item:
			default:
				sub.pending.Add(-1)
			}
		}
	}
}

func (d *Dispatcher) run(sub *subscriber) {
	// Start the extension before the first event arrives, so the handshake does
	// not wait behind it and a session_shutdown-only subscriber is already up
	// when Flush starts counting. A failure is recorded by Ensure and returned
	// by every delivery. The handshake has its own timeout: a deadline here
	// would pass for a caller that gave up, and nothing would be recorded.
	_ = sub.instance.Ensure(context.Background())
	for {
		select {
		case <-sub.done:
			return
		case item := <-sub.queue:
			ctx, cancel := context.WithTimeout(context.Background(), d.timeout+EventDeadline)
			_ = sub.instance.Notify(ctx, item.name, item.payload)
			cancel()
			sub.pending.Add(-1)
		}
	}
}

// Flush waits until every subscriber has delivered what it was sent or the
// deadline passes.
// It is used before shutdown so session_shutdown is not dropped.
func (d *Dispatcher) Flush(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		empty := true
		for _, sub := range d.subs {
			if sub.pending.Load() > 0 {
				empty = false
				break
			}
		}
		if empty {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Dropped counts events discarded because an extension could not keep up.
func (d *Dispatcher) Dropped() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dropped
}

// Close stops every delivery goroutine. Extension processes are closed by the
// loader, not here.
func (d *Dispatcher) Close() {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.closed = true
	d.mu.Unlock()
	for _, sub := range d.subs {
		close(sub.done)
	}
}
