package accounting

import (
	"context"
	"errors"
)

// Sink is where the call logs of finished requests go.
type Sink interface {
	// Write delivers logs in order and returns how many leading records are
	// durably delivered. n < len(logs) comes with an error; the caller keeps
	// the rest queued. Records may be written twice after a crash, so a
	// destination must tolerate duplicates by request_id.
	Write(ctx context.Context, logs []*CallLog) (n int, err error)
}

// DefaultLogBatchRecords is the default of SERVING_LOG_BATCH_RECORDS.
const DefaultLogBatchRecords = 500

// permanentError marks an error no retry can fix, such as a record the
// destination rejects.
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent marks err as one no retry can fix: the writer drops the records
// it concerns instead of keeping them queued. A sink that treats its
// destination as best-effort returns its errors this way.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// isPermanent reports whether resending the same data cannot succeed.
// Everything else, including connection loss, an unavailable reporting and
// cancelled contexts, may clear and is retried.
func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}
