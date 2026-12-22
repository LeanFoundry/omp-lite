// Package limits holds the entry limits modelgateway applies before paid
// work: a count of concurrent streams, a shared byte budget and request body
// limits.
//
// Typical use in the handler:
//
//	release, ok := permits.TryAcquire()
//	if !ok { answer 429 }
//	defer release()
//	body, res, err := limits.ReadBody(req, cfg, budget) // *Error: answer the client
//	defer res.Release()                   // or hand res to the writer
//
// Permits and Reservations may be handed to another goroutine (for example
// the accounting writer); their release functions are safe to call more
// than once and from any goroutine.
package limits

import (
	"container/list"
	"context"
	"errors"
	"sync"
)

// Permits is a counting semaphore for concurrent streams.
type Permits struct {
	slots chan struct{}
}

// NewPermits returns a semaphore with n permits. n must be at least 1.
func NewPermits(n int) *Permits {
	return &Permits{slots: make(chan struct{}, max(n, 1))}
}

// TryAcquire takes a permit if one is free.
func (p *Permits) TryAcquire() (func(), bool) {
	select {
	case p.slots <- struct{}{}:
		return p.releaser(), true
	default:
		return nil, false
	}
}

// releaser returns a release function that frees one permit at most once.
func (p *Permits) releaser() func() {
	var once sync.Once
	return func() { once.Do(func() { <-p.slots }) }
}

// ErrTooLarge is returned by Reserve when the request is larger than the
// whole budget, so waiting could never succeed.
var ErrTooLarge = errors.New("limits: reservation larger than the byte budget")

// Budget is a byte budget shared by all requests. Reservations are granted
// in arrival order: a large waiting reservation is not overtaken by later
// small ones, so it cannot starve.
type Budget struct {
	mu      sync.Mutex
	total   int64
	used    int64
	waiters list.List // of *budgetWaiter
}

type budgetWaiter struct {
	n     int64
	ready chan struct{}
}

// NewBudget returns a budget of total bytes. total must be at least 1.
func NewBudget(total int64) *Budget {
	return &Budget{total: max(total, 1)}
}

// Reservation is bytes held from a Budget.
type Reservation struct {
	b    *Budget
	n    int64
	once sync.Once
}

// Bytes returns the reserved size.
func (r *Reservation) Bytes() int64 { return r.n }

// TryGrow holds n more bytes if they are free now and nobody is waiting.
// Only the reservation's owner may call it, before the reservation is
// shared with another goroutine.
func (r *Reservation) TryGrow(n int64) bool {
	n = max(n, 0)
	b := r.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.waiters.Len() > 0 || b.used+n > b.total {
		return false
	}
	b.used += n
	r.n += n
	return true
}

// Shrink gives back every held byte beyond keep. Only the reservation's
// owner may call it, before the reservation is shared with another
// goroutine.
func (r *Reservation) Shrink(keep int64) {
	keep = max(keep, 0)
	if keep >= r.n {
		return
	}
	r.b.release(r.n - keep)
	r.n = keep
}

// Release gives the bytes back. Later calls do nothing.
func (r *Reservation) Release() {
	r.once.Do(func() { r.b.release(r.n) })
}

// Reserve waits until n bytes are free and holds them. It returns
// ErrTooLarge when n exceeds the whole budget and ctx.Err() if ctx ends
// first. A reservation of 0 bytes or less succeeds at once.
func (b *Budget) Reserve(ctx context.Context, n int64) (*Reservation, error) {
	n = max(n, 0)
	if n > b.total {
		return nil, ErrTooLarge
	}
	b.mu.Lock()
	if b.waiters.Len() == 0 && b.used+n <= b.total {
		b.used += n
		b.mu.Unlock()
		return &Reservation{b: b, n: n}, nil
	}
	w := &budgetWaiter{n: n, ready: make(chan struct{})}
	elem := b.waiters.PushBack(w)
	b.mu.Unlock()

	select {
	case <-w.ready:
		return &Reservation{b: b, n: n}, nil
	case <-ctx.Done():
		b.mu.Lock()
		select {
		case <-w.ready:
			// Granted while ctx ended: give the bytes back.
			b.used -= n
		default:
			b.waiters.Remove(elem)
		}
		// Removing the head waiter may let the next ones in.
		b.grant()
		b.mu.Unlock()
		return nil, ctx.Err()
	}
}

// TryReserve holds n bytes if they are free now and nobody is waiting.
func (b *Budget) TryReserve(n int64) (*Reservation, bool) {
	n = max(n, 0)
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.total || b.waiters.Len() > 0 || b.used+n > b.total {
		return nil, false
	}
	b.used += n
	return &Reservation{b: b, n: n}, true
}

func (b *Budget) release(n int64) {
	b.mu.Lock()
	b.used -= n
	b.grant()
	b.mu.Unlock()
}

// grant wakes waiters in order while they fit. The caller holds b.mu.
func (b *Budget) grant() {
	for {
		front := b.waiters.Front()
		if front == nil {
			return
		}
		w := front.Value.(*budgetWaiter)
		if b.used+w.n > b.total {
			return
		}
		b.used += w.n
		b.waiters.Remove(front)
		close(w.ready)
	}
}
