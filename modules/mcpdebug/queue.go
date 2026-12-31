package mcpdebug

import (
	"sync"
	"time"
)

// queue hands items to one writer in batches: SQLite has one writer, so a
// transaction per item would hold up everything else that is stored.
//
// put never waits. With the queue full the item is dropped and counted, unless
// it must stay: small items that end what others began.
type queue[T any] struct {
	maxItems, maxSize int // of those that may be dropped
	batch             int
	every             time.Duration
	write             func([]T)

	mu      sync.Mutex
	items   []T
	size    int
	taken   uint64 // ever put
	written uint64
	dropped int
	closed  bool
	hurry   bool // someone waits in flush
	wake    chan struct{}
	done    chan struct{}
	settled *sync.Cond
}

// mustFactor bounds the items that must stay as well.
const mustFactor = 10

func newQueue[T any](maxItems, maxSize, batch int, every time.Duration, write func([]T)) *queue[T] {
	q := &queue[T]{maxItems: maxItems, maxSize: maxSize, batch: batch, every: every, write: write,
		wake: make(chan struct{}, 1), done: make(chan struct{})}
	q.settled = sync.NewCond(&q.mu)
	go q.run()
	return q
}

func (q *queue[T]) put(item T, size int, must bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	full := len(q.items) >= q.maxItems || q.size+size > q.maxSize && q.size > 0
	if q.closed || full && (!must || len(q.items) >= mustFactor*q.maxItems) {
		q.dropped++
		return false
	}
	q.items, q.size = append(q.items, item), q.size+size
	q.taken++
	if len(q.items) == 1 || len(q.items) == q.batch {
		q.signal()
	}
	return true
}

func (q *queue[T]) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *queue[T]) lost(n int) {
	q.mu.Lock()
	q.dropped += n
	q.mu.Unlock()
}

func (q *queue[T]) droppedCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

func (q *queue[T]) run() {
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
func (q *queue[T]) writeBatch() bool {
	q.mu.Lock()
	n := min(len(q.items), q.batch)
	items := q.items[:n:n]
	if n == len(q.items) {
		q.items, q.size = nil, 0
	} else {
		q.items = q.items[n:]
	}
	q.mu.Unlock()
	if n > 0 {
		q.write(items)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.written += uint64(n)
	left := len(q.items)
	if left == 0 {
		q.hurry = false
	}
	q.settled.Broadcast()
	return left >= q.batch || left > 0 && (q.hurry || q.closed)
}

// flush returns when all that was put before it is written.
func (q *queue[T]) flush() {
	q.mu.Lock()
	defer q.mu.Unlock()
	target := q.taken
	for q.written < target {
		q.hurry = true
		q.signal()
		q.settled.Wait()
	}
}

// close writes what is left and ends the writer.
func (q *queue[T]) close() {
	q.mu.Lock()
	q.closed = true
	q.signal()
	q.mu.Unlock()
	<-q.done
}
