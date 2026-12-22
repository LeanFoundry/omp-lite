package accounting

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/LeanFoundry/mg-nano/internal/serving/metrics"
)

// Errors Reserve and Handoff return.
var (
	// ErrFull means the pending outcome count or byte budget is used up.
	ErrFull = errors.New("accounting: writer capacity full")
	// ErrClosed means Drain has started (Reserve) or has returned (Handoff)
	// and no outcome is accepted.
	ErrClosed = errors.New("accounting: writer closed")
	// ErrReservation means the reservation is nil, released or already used.
	ErrReservation = errors.New("accounting: invalid reservation")
)

// DeliveryState is the state of the call log of one outcome.
type DeliveryState string

// Delivery states.
const (
	// DeliveryPending: queued, not yet acknowledged by reporting.
	DeliveryPending DeliveryState = "pending"
	// DeliverySkipped: the outcome has no call log.
	DeliverySkipped DeliveryState = "skipped"
	// DeliveryWritten: reporting acknowledged the record.
	DeliveryWritten DeliveryState = "written"
	// DeliveryLost: the record was dropped because no retry can fix it (it
	// cannot be encoded or reporting rejects it). The failure is logged.
	// Transient failures never settle: the record stays queued.
	DeliveryLost DeliveryState = "lost"
)

// Delivery is the delivery record of one outcome, reported through
// Config.OnDelivery once it is settled.
type Delivery struct {
	RequestID string
	Status    Status
	// Cost is the cost recorded in the call log.
	Cost float64
	// Log is the state of the call log.
	Log DeliveryState
	// Reason explains a skip or a call log without usage: "no_api_key" or
	// "unknown_usage".
	Reason string
	// Err is the last write error, nil when nothing failed.
	Err error
}

// Stats are cumulative Writer counters.
type Stats struct {
	// Pending and PendingBytes are reserved or unsettled outcomes.
	Pending      int
	PendingBytes int64
	Accepted     int64
	Full         int64
	// UnknownUsage counts accepted successes without provider usage. They
	// keep their call log but add no tokens or cost.
	UnknownUsage int64
	LogsWritten  int64
	LogsLost     int64
	// FlushErrors counts failed sink writes.
	FlushErrors int64
}

// Reservation is a capacity slot taken before paid work. Pass it to
// Handoff, or Release it when no outcome will be handed off.
type Reservation struct {
	w     *Writer
	bytes int64
	// state: 0 reserved, 1 handed off, 2 released.
	state int
}

// Release returns an unused reservation. It is safe to call more than once
// and does nothing after a successful Handoff.
func (r *Reservation) Release() {
	if r == nil {
		return
	}
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	if r.state != 0 {
		return
	}
	r.state = 2
	r.w.pending--
	r.w.pendingBytes -= r.bytes
}

// delivery tracks one outcome until its call log settles.
type delivery struct {
	rec Delivery
	res *Reservation
	// log is the call log.
	log *CallLog
}

// logPassBytes bounds the charged bytes of the records one flush takes off the
// queue (at least one record).
const logPassBytes = 32 << 20

// A full queue (QueueFull) reopens when the pending count and bytes are both
// below queueResumeNumer/queueResumeDenom (90%) of their limits, so readiness
// does not flap at the limit.
const (
	queueResumeNumer = 9
	queueResumeDenom = 10
)

// maxFlushBackoff bounds the wait between flushes while the sink fails.
const maxFlushBackoff = 30 * time.Second

// Writer queues call logs and delivers them to reporting.
type Writer struct {
	cfg Config
	log *slog.Logger

	mu sync.Mutex
	// draining refuses new reservations; closed, set when Drain returns,
	// refuses handoffs. Between the two, handlers that already reserved
	// can still hand off.
	draining     bool
	closed       bool
	pending      int
	pendingBytes int64
	// unsettled counts handed-off outcomes whose call log is not settled.
	unsettled int
	stats     Stats
	queue     []*delivery
	// noted records the deployments whose missing price was logged, per
	// settings generation.
	noted map[string]struct{}

	// flushSem (capacity 1) serializes flushes so Run and Drain never write
	// the same queue concurrently. A channel, not a mutex, so a waiter can
	// give up at its deadline: see lockFlush.
	flushSem chan struct{}
	// kick wakes the flush when Config.FlushRecords records are queued.
	kick chan struct{}
	// full is set when Reserve refuses for the pending count or byte limit and
	// cleared by QueueFull once both fall below queueResumeNumer/Denom of their
	// limits.
	full bool
}

// New returns a Writer. Call Run to start the background flushes.
func New(cfg Config) (*Writer, error) {
	if cfg.Sink == nil {
		return nil, errors.New("accounting: Config.Sink is nil")
	}
	if cfg.MaxPending <= 0 || cfg.MaxPendingBytes <= 0 {
		return nil, errors.New("accounting: MaxPending and MaxPendingBytes must be positive")
	}
	if cfg.FlushInterval <= 0 {
		return nil, errors.New("accounting: FlushInterval must be positive")
	}
	if cfg.FlushTimeout <= 0 {
		cfg.FlushTimeout = 2 * time.Minute
	}
	w := &Writer{
		cfg:      cfg,
		log:      cfg.Logger,
		flushSem: make(chan struct{}, 1),
		kick:     make(chan struct{}, 1),
		noted:    map[string]struct{}{},
	}
	if w.log == nil {
		w.log = slog.Default()
	}
	return w, nil
}

// Reserve takes one outcome slot and bytes of the byte budget before paid
// work starts, sized from the request body. It returns ErrFull when the
// pending count or byte budget is used up (which also puts the writer in the
// full state QueueFull reports), and ErrClosed once Drain has started.
func (w *Writer) Reserve(bytes int64) (*Reservation, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.draining {
		return nil, ErrClosed
	}
	if w.pending+1 > w.cfg.MaxPending {
		w.stats.Full++
		w.enterFull()
		return nil, fmt.Errorf("%w: %d outcomes pending, limit %d (SERVING_ACCOUNTING_MAX_PENDING)",
			ErrFull, w.pending, w.cfg.MaxPending)
	}
	if w.pendingBytes+bytes > w.cfg.MaxPendingBytes {
		w.stats.Full++
		w.enterFull()
		return nil, fmt.Errorf("%w: %d bytes pending plus %d requested, limit %d (SERVING_ACCOUNTING_MAX_BYTES)",
			ErrFull, w.pendingBytes, bytes, w.cfg.MaxPendingBytes)
	}
	w.pending++
	w.pendingBytes += bytes
	return &Reservation{w: w, bytes: bytes}, nil
}

// enterFull puts the writer in the full state and logs the transition once.
// w.mu must be held.
func (w *Writer) enterFull() {
	if !w.full {
		w.full = true
		w.log.Warn("accounting: the pending queue is full; new requests are refused and /readyz answers 503 until it drains below 90% of its limits",
			"pending", w.pending, "max_pending", w.cfg.MaxPending, "pending_bytes", w.pendingBytes, "max_bytes", w.cfg.MaxPendingBytes)
	}
}

// Handoff accepts one outcome under a reservation. It prices the outcome,
// builds the call log, records the token and cost metrics and queues it in
// memory. On error the reservation stays with the
// caller, who must Release it.
//
// An outcome without an API key has no call log. An outcome without observed
// usage keeps its call log with usage_known false and cost 0.
func (w *Writer) Handoff(r *Reservation, o *Outcome) error {
	if o == nil {
		return errors.New("accounting: nil outcome")
	}
	w.mu.Lock()
	if r == nil || r.w != w || r.state != 0 {
		w.mu.Unlock()
		return ErrReservation
	}
	if w.closed {
		w.mu.Unlock()
		return ErrClosed
	}
	r.state = 1
	w.unsettled++
	w.stats.Accepted++
	w.mu.Unlock()

	d := &delivery{res: r, rec: Delivery{RequestID: o.RequestID, Status: o.Status, Log: DeliverySkipped}}
	if o.APIKey == "" {
		d.rec.Reason = "no_api_key"
		w.finish(d)
		return nil
	}
	rec, priced, err := BuildCallLog(o)
	if err != nil {
		w.log.Error("accounting: build call log failed, outcome dropped", "request_id", o.RequestID, "err", err)
		d.rec.Log, d.rec.Err = DeliveryLost, err
		w.settleLost(1)
		w.finish(d)
		return nil
	}
	d.log = rec
	d.rec.Cost = rec.Cost
	unknown := o.Status == StatusSuccess && !o.Usage.Known
	if unknown {
		d.rec.Reason = "unknown_usage"
	}
	if o.Status == StatusSuccess && o.Usage.Known {
		w.record(o, priced)
	}

	w.mu.Lock()
	if unknown {
		w.stats.UnknownUsage++
	}
	d.rec.Log = DeliveryPending
	w.queue = append(w.queue, d)
	kick := w.cfg.FlushRecords > 0 && len(w.queue) >= w.cfg.FlushRecords
	w.mu.Unlock()
	if kick {
		select {
		case w.kick <- struct{}{}:
		default:
		}
	}
	return nil
}

// record counts the tokens and the cost of one priced outcome in the
// metrics, once per outcome, and notes a missing price.
func (w *Writer) record(o *Outcome, p Priced) {
	u := o.Usage
	metrics.Tokens(o.ModelGroup, metrics.TokenCounts{
		Input: u.Input, Output: u.Output, Reasoning: u.Reasoning,
		CacheRead: u.CacheRead, CacheWrite5m: u.CacheWrite5m, CacheWrite1h: u.CacheWrite1h,
	})
	metrics.Cost(o.ModelGroup, o.TeamID, p.Cost)
	metrics.UpstreamCost(o.ModelGroup, o.TeamID, p.ListCost)
	if p.None {
		key := fmt.Sprintf("%d/%s", o.Generation, o.DeploymentID)
		w.mu.Lock()
		_, seen := w.noted[key]
		w.noted[key] = struct{}{}
		w.mu.Unlock()
		if !seen {
			w.log.Debug("accounting: deployment has no price, its calls cost 0", "deployment", o.DeploymentID, "model_group", o.ModelGroup)
		}
	}
	if p.Err != nil {
		w.log.Warn("accounting: price document cannot price the call, cost 0", "deployment", o.DeploymentID, "price_ref", o.PriceRef, "err", p.Err)
	}
}

// finish reports a delivery that is settled without a queue entry and frees
// its capacity.
func (w *Writer) finish(d *delivery) {
	w.mu.Lock()
	w.release(d)
	w.mu.Unlock()
	if w.cfg.OnDelivery != nil {
		w.cfg.OnDelivery(d.rec)
	}
}

// release frees a settled delivery's capacity. w.mu must be held.
func (w *Writer) release(d *delivery) {
	d.res.state = 2
	w.pending--
	w.pendingBytes -= d.res.bytes
	w.unsettled--
}

// settleLost counts n records dropped before they were queued.
func (w *Writer) settleLost(n int64) {
	w.mu.Lock()
	w.stats.LogsLost += n
	w.mu.Unlock()
}

// settle records the result of the call log of each owner and reports them.
func (w *Writer) settle(owners []*delivery, state DeliveryState, err error) {
	if len(owners) == 0 {
		return
	}
	w.mu.Lock()
	for _, d := range owners {
		d.rec.Log = state
		if err != nil {
			d.rec.Err = err
		}
		w.release(d)
	}
	if state == DeliveryLost {
		w.stats.LogsLost += int64(len(owners))
	} else {
		w.stats.LogsWritten += int64(len(owners))
	}
	w.mu.Unlock()
	if w.cfg.OnDelivery != nil {
		for _, d := range owners {
			w.cfg.OnDelivery(d.rec)
		}
	}
}

// QueueFull reports whether the pending queue is full: Reserve refused for the
// pending count or byte limit, and neither has dropped below 90% of its limit
// since. It takes only w.mu, which is never held during I/O, so a readiness
// probe is cheap.
func (w *Writer) QueueFull() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.full &&
		w.pending*queueResumeDenom < w.cfg.MaxPending*queueResumeNumer &&
		w.pendingBytes*queueResumeDenom < w.cfg.MaxPendingBytes*queueResumeNumer {
		w.full = false
		w.log.Info("accounting: the pending queue drained below 90% of its limits; new requests are accepted",
			"pending", w.pending, "pending_bytes", w.pendingBytes)
	}
	return w.full
}

// Run flushes call logs every Config.FlushInterval, and at once when
// Config.FlushRecords records are queued, until ctx ends. While a flush fails
// the wait doubles up to 30 s, so an unreachable reporting costs one attempt
// per wait, not a log line per second.
//
// Cancelling ctx stops the schedule but not a flush already running: flushes
// use a context without ctx's cancellation, so a shutdown that cancels Run
// mid-write does not drop records that Drain would otherwise write. Each
// flush is bounded by Config.FlushTimeout, so a stalled reporting cannot hold
// the flush lock indefinitely.
func (w *Writer) Run(ctx context.Context) {
	work := context.WithoutCancel(ctx)
	wait := w.cfg.FlushInterval
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-w.kick:
			t.Stop()
		case <-t.C:
		}
		failed := false
		if w.queued() > 0 {
			fctx, cancel := context.WithTimeout(work, w.cfg.FlushTimeout)
			for w.queued() > 0 && fctx.Err() == nil {
				if err := w.flushLogs(fctx); err != nil {
					failed = true
					break
				}
			}
			cancel()
		}
		if failed {
			wait = min(wait*2, maxFlushBackoff)
		} else {
			wait = w.cfg.FlushInterval
		}
	}
}

// queued returns the number of call logs waiting.
func (w *Writer) queued() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.queue)
}

// Drain stops accepting new reservations and flushes everything queued.
// Handlers that hold a reservation can still hand off their outcome, so a
// request that outlives the server's shutdown deadline is accounted; Drain
// waits for every open reservation to be handed off or released, and for
// every accepted outcome to settle. It returns nil when none is left, or an
// error wrapping ctx's error when time ran out first, including while a
// background flush still holds the flush lock. Records still unsettled then
// are lost with the process; handoffs after Drain returns get ErrClosed.
func (w *Writer) Drain(ctx context.Context) error {
	w.mu.Lock()
	w.draining = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
	}()
	for {
		for w.queued() > 0 && ctx.Err() == nil {
			if w.flushLogs(ctx) != nil {
				break
			}
		}
		w.mu.Lock()
		pending, unsettled := w.pending, w.unsettled
		w.mu.Unlock()
		if pending == 0 {
			return nil
		}
		if err := sleepCtx(ctx, 50*time.Millisecond); err != nil {
			return fmt.Errorf("accounting: drain left %d outcomes unsettled and %d reservations open: %w",
				unsettled, pending-unsettled, err)
		}
	}
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// lockFlush takes the flush lock, giving up when ctx ends first, so a
// stalled flush cannot hold a deadline-bound caller past its deadline. It
// reports whether the lock is held.
func (w *Writer) lockFlush(ctx context.Context) bool {
	select {
	case w.flushSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (w *Writer) unlockFlush() { <-w.flushSem }

// flushLogs takes up to Config.FlushRecords queued records (and at most
// logPassBytes of charged bytes) off the queue and sends them. It returns the
// sink's error, nil when every record was written or dropped.
//
// Records the sink did not acknowledge go back on the queue and their owners
// stay unsettled. A permanent rejection of a batch is isolated by sending
// the records one by one, so one rejected record is dropped and logged
// instead of blocking every later record.
func (w *Writer) flushLogs(ctx context.Context) error {
	if !w.lockFlush(ctx) {
		return ctx.Err()
	}
	defer w.unlockFlush()
	w.mu.Lock()
	maxRecords := w.cfg.FlushRecords
	if maxRecords <= 0 {
		maxRecords = DefaultLogBatchRecords
	}
	var n int
	var bytes int64
	for n < min(len(w.queue), maxRecords) && (n == 0 || bytes+w.queue[n].res.bytes <= logPassBytes) {
		bytes += w.queue[n].res.bytes
		n++
	}
	batch := append([]*delivery(nil), w.queue[:n]...)
	clear(w.queue[:n])
	if w.queue = w.queue[n:]; len(w.queue) == 0 {
		w.queue = nil
	}
	w.mu.Unlock()
	if n == 0 {
		return nil
	}
	sent, err := w.write(ctx, batch)
	sent = max(0, min(sent, n))
	w.settle(batch[:sent], DeliveryWritten, nil)
	if err == nil && sent == n {
		return nil
	}
	if err == nil {
		err = errors.New("sink delivered fewer records than offered")
	}
	batch = batch[sent:]
	n = len(batch)
	if !isPermanent(err) || n == 1 {
		w.writeFailed(batch, err)
		return err
	}
	w.log.Error("accounting: call log batch has a record the destination rejects; writing one by one",
		"records", n, "err", err)
	for i := range batch {
		sent, rowErr := w.write(ctx, batch[i:i+1])
		switch {
		case rowErr == nil && sent == 1:
			w.settle(batch[i:i+1], DeliveryWritten, nil)
		case rowErr == nil || isPermanent(rowErr):
			if rowErr == nil {
				rowErr = permanentError{errors.New("sink delivered fewer records than offered")}
			}
			w.writeFailed(batch[i:i+1], rowErr)
		default:
			w.writeFailed(batch[i:], rowErr)
			return rowErr
		}
	}
	return nil
}

// write sends the call logs of a batch through the sink.
func (w *Writer) write(ctx context.Context, batch []*delivery) (int, error) {
	logs := make([]*CallLog, len(batch))
	for i, d := range batch {
		logs[i] = d.log
	}
	return w.cfg.Sink.Write(ctx, logs)
}

// writeFailed handles records the sink did not acknowledge: a permanent
// failure drops them, any other puts them back at the head of the queue.
func (w *Writer) writeFailed(batch []*delivery, err error) {
	w.mu.Lock()
	w.stats.FlushErrors++
	w.mu.Unlock()
	if isPermanent(err) {
		w.log.Error("accounting: call log write failed permanently, records dropped", "records", len(batch), "err", err)
		w.settle(batch, DeliveryLost, err)
		return
	}
	w.log.Warn("accounting: call log write failed, records stay queued", "records", len(batch), "err", err)
	w.mu.Lock()
	w.queue = append(batch[:len(batch):len(batch)], w.queue...)
	w.mu.Unlock()
}
