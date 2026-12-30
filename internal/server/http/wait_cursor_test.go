package http

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

func cursorStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
	db, err := storage.OpenPooled(filepath.Join(t.TempDir(), "c.db")+"?_pragma=journal_mode(WAL)", 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	s := storage.NewSQLiteStore(db)
	if err := s.TrackChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// The time runs out while a wait looks at a change: its cursor must still go on from since.
func TestWaitChanges_CursorOnTimeout(t *testing.T) {
	s := cursorStore(t)
	c, _ := s.Cursor(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	at, end, err := s.Walk(ctx, event.FindOptions{Since: &c}, time.Time{}, func(string, *event.Event) bool { return true })
	if at.String() != c.String() || end || err == nil {
		t.Errorf("a walk without time: at=%s end=%v err=%v, want %s", at, end, err, c)
	}

	es := &EventService{store: s}
	bad, waits := 0, 60
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			ev := event.NewEvent(&event.Incoming{Type: "ray", Payload: json.RawMessage(`{}`), Project: "default"})
			if s.Store(context.Background(), ev) == nil {
				es.waits.publish(ev)
			}
		}
	}()
	for range waits {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		page, err := es.WaitChanges(ctx, event.FindOptions{Since: &c}, 1, func(event.Event) (bool, error) { return false, nil })
		cancel()
		if page.Cursor.Store == "" {
			bad++
			if bad == 1 {
				t.Logf("bad cursor %s has_more=%v err=%v", page.Cursor, page.HasMore, err)
			}
		}
	}
	close(stop)
	<-done
	if bad > 0 {
		t.Errorf("%d of %d waits that ran out gave a cursor of 1970", bad, waits)
	}
}
