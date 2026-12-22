package router

import (
	"context"
	"sync"

	"github.com/LeanFoundry/mg-nano/internal/serving/settings"
)

// slotKey identifies one deployment semaphore. The size is part of the key
// so a settings change that resizes the limit gets a fresh semaphore.
type slotKey struct {
	id   string
	size int
}

// maxParallel is the concurrent requests a deployment accepts: its
// max_parallel_requests param, else its rpm limit, else tpm/1000*6 (at
// least 1), else the router's default_max_parallel. 0 means no limit.
func (c *config) maxParallel(dep *settings.Deployment) int {
	if raw, ok := dep.Params["max_parallel_requests"]; ok && raw != nil {
		n, _ := number(raw)
		return max(int(n), 0)
	}
	if dep.Limits.RPM != nil {
		return int(max(*dep.Limits.RPM, 0))
	}
	if dep.Limits.TPM != nil {
		return max(int(*dep.Limits.TPM/1000*6), 1)
	}
	return max(c.v.Router.DefaultMaxParallel, 0)
}

// Slot waits for a free slot of dep's max_parallel_requests semaphore and
// returns the function that frees it; the handler holds the slot until
// the provider's response headers arrive. Without a limit it returns at
// once. The release function may be called more than once. There is one
// semaphore per deployment and size.
func (r *Router) Slot(ctx context.Context, v *settings.Version, dep *settings.Deployment) (func(), error) {
	size := r.config(v).maxParallel(dep)
	if size <= 0 {
		return func() {}, nil
	}
	key := slotKey{id: dep.ID, size: size}
	r.mu.Lock()
	sem, ok := r.slots[key]
	if !ok {
		sem = make(chan struct{}, size)
		r.slots[key] = sem
	}
	r.mu.Unlock()

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() { once.Do(func() { <-sem }) }, nil
}
