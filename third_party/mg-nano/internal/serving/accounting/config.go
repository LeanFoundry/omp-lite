package accounting

import (
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// Config configures a Writer.
type Config struct {
	// Sink receives the call logs. Required.
	Sink Sink
	// Logger receives write failures and losses. Nil means slog.Default().
	Logger *slog.Logger

	// FlushInterval is SERVING_LOG_FLUSH_INTERVAL: the period of the
	// call-log flush. FlushRecords flushes at once when this many records
	// are queued (SERVING_LOG_BATCH_RECORDS). FlushTimeout bounds each
	// background flush; a flush that times out requeues its records. Zero
	// means two minutes.
	FlushInterval time.Duration
	FlushRecords  int
	FlushTimeout  time.Duration

	// MaxPending bounds outcomes reserved or not yet settled; MaxPendingBytes
	// bounds their bytes. An outcome is charged its request body size from
	// Reserve. The charge is released when the record settles; handoffs are
	// never refused for capacity, only Reserve is.
	MaxPending      int
	MaxPendingBytes int64

	// OnDelivery, when set, receives each outcome's delivery record once it
	// is settled. It runs on the writer's goroutines and must not block.
	OnDelivery func(Delivery)
}

// NewConfig returns the defaults and the environment settings of the
// accounting writer. getenv reads the process environment (os.Getenv):
// SERVING_ACCOUNTING_MAX_PENDING (default 100000 outcomes),
// SERVING_ACCOUNTING_MAX_BYTES (256 MiB), SERVING_LOG_FLUSH_INTERVAL (1s) and
// SERVING_LOG_BATCH_RECORDS (500).
func NewConfig(getenv func(string) string) Config {
	return Config{
		MaxPending:      envInt(getenv, "SERVING_ACCOUNTING_MAX_PENDING", 100000),
		MaxPendingBytes: int64(envInt(getenv, "SERVING_ACCOUNTING_MAX_BYTES", 256<<20)),
		FlushInterval:   envDuration(getenv, "SERVING_LOG_FLUSH_INTERVAL", time.Second),
		FlushRecords:    envInt(getenv, "SERVING_LOG_BATCH_RECORDS", DefaultLogBatchRecords),
	}
}

// envInt reads an integer environment variable, falling back to def when it
// is unset or not an integer.
func envInt(getenv func(string) string, name string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(getenv(name))); err == nil {
		return n
	}
	return def
}

// envDuration reads a Go duration environment variable ("1s", "250ms", "0"),
// falling back to def when it is unset, invalid or negative.
func envDuration(getenv func(string) string, name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(getenv(name))); err == nil && d >= 0 {
		return d
	}
	return def
}
