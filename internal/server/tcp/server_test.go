package tcp

import (
	"context"
	"errors"
	"testing"
)

type fakeStarter struct {
	err     error
	stopped bool
}

func (f *fakeStarter) Start(context.Context) error { return f.err }
func (f *fakeStarter) Stop() error                 { f.stopped = true; return nil }

// A busy port of an optional server leaves it off; any other one stops the
// start-up.
func TestManager_OptionalStarter(t *testing.T) {
	busy := errors.New("address already in use")
	failed, next := &fakeStarter{err: busy}, &fakeStarter{}

	m := NewManager([]ServerConfig{{Name: "a", Starter: failed, Optional: true}, {Name: "b", Starter: next}}, nil)
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("optional server stopped the start: %v", err)
	}
	m.Wait()
	if failed.stopped || !next.stopped {
		t.Errorf("stopped: failed=%v next=%v, want only next", failed.stopped, next.stopped)
	}

	m = NewManager([]ServerConfig{{Name: "a", Starter: failed}}, nil)
	if err := m.Start(context.Background()); !errors.Is(err, busy) {
		t.Errorf("err = %v, want %v", err, busy)
	}
}
