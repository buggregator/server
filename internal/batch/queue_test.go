package batch

import (
	"sync"
	"testing"
	"time"
)

func TestQueue_KeepsOrderAndAll(t *testing.T) {
	var got []int
	q := New(1_000_000, 1<<30, 10, time.Millisecond, func(items []int) {
		if len(items) > 10 {
			t.Errorf("a batch of %d", len(items))
		}
		got = append(got, items...)
	})
	for i := range 1234 {
		q.Put(i, 1, false)
		if i == 500 {
			q.Flush()
		}
	}
	q.Close()
	if len(got) != 1234 {
		t.Fatalf("%d were written", len(got))
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("at %d is %d", i, v)
		}
	}
	if q.Put(1, 1, true) || q.Dropped() != 1 {
		t.Error("a closed queue took an item")
	}
}

func TestQueue_Full(t *testing.T) {
	started, release := make(chan struct{}, 100), make(chan struct{})
	q := New(3, 10, 1, time.Millisecond, func([]int) { started <- struct{}{}; <-release })
	q.Put(0, 0, false)
	<-started // the writer is busy
	if !q.Put(1, 6, false) || q.Put(2, 6, false) || !q.Put(3, 4, false) {
		t.Error("the size is not the limit")
	}
	if !q.Put(4, 0, false) || q.Put(5, 0, false) || !q.Put(6, 0, true) {
		t.Error("the number is not the limit")
	}
	if q.Dropped() != 2 {
		t.Errorf("%d dropped, want 2", q.Dropped())
	}
	close(release)
	q.Close()
}

func TestQueue_FlushFromMany(t *testing.T) {
	q := New(1_000_000, 1<<30, 50, time.Hour, func([]int) {}) // only a flush or a full batch writes
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 20 {
				q.Put(i, 1, false)
				q.Flush()
			}
		})
	}
	wg.Wait()
	q.Close()
}

// TestQueue_Sizes: what is written makes room, and a batch is bounded by size.
func TestQueue_Sizes(t *testing.T) {
	started, release := make(chan int, 100), make(chan struct{}, 100)
	q := New(100, 10, 10, time.Millisecond, func(items []int) { started <- len(items); <-release })
	q.batchSize = 6
	q.Put(0, 0, false)
	<-started // the writer is busy
	if !q.Put(1, 6, false) || !q.Put(2, 4, false) || q.Put(3, 1, false) {
		t.Error("the size is not the limit")
	}
	release <- struct{}{}
	if n := <-started; n != 1 { // 2 waits
		t.Errorf("a batch of %d, over its size", n)
	}
	if !q.Put(4, 6, false) || q.Put(5, 1, false) {
		t.Error("what is written still counts")
	}
	close(release)
	q.Close()
}

// TestQueue_Rest: what came beside a full batch does not wait for the next one.
func TestQueue_Rest(t *testing.T) {
	written := make(chan int, 10)
	q := New(100, 100, 2, time.Millisecond, func(items []int) { written <- len(items) })
	q.mu.Lock() // as if three came before the writer looked
	q.items, q.sizes, q.taken = []int{1, 2, 3}, []int{0, 0, 0}, 3
	q.signal()
	q.mu.Unlock()
	for n := 0; n < 3; {
		select {
		case k := <-written:
			n += k
		case <-time.After(20 * time.Second):
			t.Fatalf("%d of 3 are written", n)
		}
	}
	q.Close()
}
