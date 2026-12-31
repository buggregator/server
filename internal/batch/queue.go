// Package batch holds the queue between what arrives fast and the one writer of
// the database.
package batch

import (
	"sync"
	"time"
)

// Queue hands items to one writer in batches: SQLite has one writer, so a
// transaction per item would hold up everything else that is stored.
//
// Put never waits. With the queue full the item is dropped and counted, unless
// it must stay: small items that end what others began.
//
// write is called by one goroutine, one batch at a time; it does not keep the
// slice.
type Queue[T any] struct {
	maxItems, maxSize int // of those that may be dropped
	batch             int
	batchSize         int // about: a long transaction holds up the other writers
	every             time.Duration
	write             func([]T)

	mu      sync.Mutex
	items   []T
	sizes   []int  // of the items
	size    int    // of all
	taken   uint64 // ever put
	written uint64
	dropped int
	closed  bool
	hurry   bool // someone waits in Flush
	wake    chan struct{}
	done    chan struct{}
	settled *sync.Cond
}

// mustFactor bounds the items that must stay as well.
const mustFactor = 10

func New[T any](maxItems, maxSize, batch int, every time.Duration, write func([]T)) *Queue[T] {
	q := &Queue[T]{maxItems: maxItems, maxSize: maxSize, batch: batch, batchSize: 8 << 20, every: every, write: write,
		wake: make(chan struct{}, 1), done: make(chan struct{})}
	q.settled = sync.NewCond(&q.mu)
	go q.run()
	return q
}

func (q *Queue[T]) Put(item T, size int, must bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	full := len(q.items) >= q.maxItems || q.size+size > q.maxSize && q.size > 0
	if q.closed || full && (!must || len(q.items) >= mustFactor*q.maxItems) {
		q.dropped++
		return false
	}
	q.items, q.sizes, q.size = append(q.items, item), append(q.sizes, size), q.size+size
	q.taken++
	if len(q.items) == 1 || len(q.items) == q.batch {
		q.signal()
	}
	return true
}

func (q *Queue[T]) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue[T]) Lost(n int) {
	q.mu.Lock()
	q.dropped += n
	q.mu.Unlock()
}

func (q *Queue[T]) Dropped() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

func (q *Queue[T]) run() {
	defer close(q.done)
	timer := time.NewTimer(0)
	<-timer.C
	for {
		<-q.wake
		timer.Reset(q.every)
		for waiting := true; waiting; {
			q.mu.Lock()
			ready := len(q.items) >= q.batch || q.hurry || q.closed
			q.mu.Unlock()
			if ready {
				timer.Stop()
				break
			}
			select {
			case <-timer.C:
				waiting = false
			case <-q.wake:
			}
		}
		for q.writeBatch() {
		}
		q.mu.Lock()
		over := q.closed && len(q.items) == 0
		q.mu.Unlock()
		if over {
			return
		}
	}
}

// writeBatch writes up to a batch and reports whether another one is due now.
func (q *Queue[T]) writeBatch() bool {
	q.mu.Lock()
	n, size := 0, 0
	for n < min(len(q.items), q.batch) && (n == 0 || size+q.sizes[n] <= q.batchSize) {
		size += q.sizes[n]
		n++
	}
	items := q.items[:n:n]
	q.size -= size
	if n == len(q.items) {
		q.items, q.sizes = nil, nil
	} else {
		q.items, q.sizes = q.items[n:], q.sizes[n:]
	}
	full := len(q.items) > 0 && n < q.batch // by size
	q.mu.Unlock()
	if n > 0 {
		q.write(items)
		clear(items) // the rest of the queue holds the same array
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.written += uint64(n)
	left := len(q.items)
	if left == 0 {
		q.hurry = false
	}
	q.settled.Broadcast()
	if left >= q.batch || left > 0 && (full || q.hurry || q.closed) {
		return true
	}
	if left > 0 {
		q.signal() // Put does so for the first item only
	}
	return false
}

// Flush returns when all that was put before it is written.
func (q *Queue[T]) Flush() {
	q.mu.Lock()
	defer q.mu.Unlock()
	target := q.taken
	for q.written < target {
		q.hurry = true
		q.signal()
		q.settled.Wait()
	}
}

// Close writes what is left and ends the writer.
func (q *Queue[T]) Close() {
	q.mu.Lock()
	q.closed = true
	q.signal()
	q.mu.Unlock()
	<-q.done
}
