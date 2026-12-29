package storage

import (
	"context"
	"sync"
	"time"
)

// A long delete goes in batches, each a short write transaction with a pause
// after it: SQLite has one writer, and an event that waits for the lock longer
// than busy_timeout is lost. The size follows the time a batch takes, as a
// profile takes far longer to delete than a log line. Small batches cost: on
// 2 GB, 100 events a commit took three times as long per event as 1000.
const (
	batchTime  = 250 * time.Millisecond // the longest a batch should take
	batchStart = 500
	batchMin   = 10
	batchMax   = 10000
)

// BatchPause follows every batch. A waiting writer looks at the lock every
// 100 ms at most, so it meets the pause after the batch it waits for. A
// variable for tests, which have no writers to wait for.
var BatchPause = 100 * time.Millisecond

// batchMu lets one batch run at a time, its pause included. The page clears the
// events and the Sentry tables at once: without it each filled the other's
// pauses, and a new event waited for both.
var batchMu sync.Mutex

// InBatches calls step with the number of rows to work on until it reports
// that nothing is left, fails, or ctx ends. step must hold no transaction or
// open rows when it returns, and must not call InBatches itself. What earlier
// steps did stays done.
func InBatches(ctx context.Context, step func(size int) (more bool, err error)) error {
	for size, more := batchStart, true; more; {
		var err error
		if size, more, err = oneBatch(ctx, size, step); err != nil {
			return err
		}
	}
	return nil
}

// oneBatch runs step, and the pause when there is more to do; it returns the
// size of the next batch.
func oneBatch(ctx context.Context, size int, step func(size int) (bool, error)) (int, bool, error) {
	batchMu.Lock()
	defer batchMu.Unlock()
	if err := ctx.Err(); err != nil {
		return size, false, err
	}
	started := time.Now()
	more, err := step(size)
	if err != nil || !more {
		return size, false, err
	}
	switch took := time.Since(started); {
	case took > batchTime:
		size = max(size/2, batchMin)
	case took < batchTime/2:
		size = min(size*2, batchMax)
	}
	select {
	case <-ctx.Done():
		return size, false, ctx.Err()
	case <-time.After(BatchPause):
	}
	return size, true, nil
}
