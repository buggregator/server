package retention_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/retention"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/profiler"
)

// Old profiles are what is big: they go with their rows, and the newer small
// events stay. A profile left behind would make the limit delete everything.
func TestMaxSizeProfiles(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p := profiler.New()
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := p.RegisterMigrations(m); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	if err := p.OnInit(db); err != nil {
		t.Fatal(err)
	}
	s := storage.NewSQLiteStore(db)
	ctx, now := context.Background(), time.Now()

	const profiles, edges, logs = 20, 500, 50
	put := func(uuid, typ string, payload any, age time.Duration) event.Event {
		b, _ := json.Marshal(payload)
		ev := event.Event{UUID: uuid, Type: typ, Payload: b, Project: "default", Timestamp: float64(now.Add(-age).Unix())}
		if err := s.Store(ctx, ev); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	for i := range profiles {
		e := map[string]any{}
		for j := range edges {
			e[fmt.Sprintf("e%d", j)] = map[string]any{"caller": fmt.Sprintf("App\\Foo%d::handle", j),
				"callee": fmt.Sprintf("App\\Bar%d::find", j), "cost": map[string]any{"cpu": j, "wt": j, "ct": 1}}
		}
		p.OnEventStored(put(fmt.Sprintf("ev%02d", i), "profiler",
			map[string]any{"profile_uuid": fmt.Sprintf("p%02d", i), "app_name": "x", "edges": e}, time.Duration(1000-i)*time.Minute))
	}
	for i := range logs {
		put(fmt.Sprintf("m%02d", i), "monolog", map[string]any{"message": "hello"}, time.Duration(logs-i)*time.Minute)
	}

	n, err := retention.New(db, s, retention.Policy{MaxBytes: 2 << 20}, nil).RunOnce(ctx)
	if err != nil || n == 0 {
		t.Fatalf("RunOnce = %d, %v", n, err)
	}
	count := func(q string) (n int) {
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count(`SELECT COUNT(*) FROM events WHERE type = 'monolog'`); got != logs {
		t.Errorf("logs left = %d, want all %d", got, logs)
	}
	left := count(`SELECT COUNT(*) FROM events WHERE type = 'profiler'`)
	if left == 0 || left == profiles {
		t.Errorf("profiler events left = %d of %d, want some", left, profiles)
	}
	if got := count(`SELECT COUNT(*) FROM profiles`); got != left {
		t.Errorf("profiles left = %d, want %d", got, left)
	}
	if got := count(`SELECT COUNT(DISTINCT profile_uuid) FROM profile_edges`); got != left {
		t.Errorf("profiles with edges left = %d, want %d", got, left)
	}
}
