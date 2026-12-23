package sms

import (
	"context"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// The SMS page lists the messages of one phone with ?q=<number>.
func TestSearch_FindsSMSByNumber(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(":memory:")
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
	previews := event.NewPreviewRegistry()
	previews.Register("sms", New().PreviewMapper())
	store := storage.NewSQLiteStore(db)
	store.SetSearchFunc(previews.SearchText)

	for uuid, payload := range map[string]string{
		"one":  `{"from":"Shop","to":"+15551234567","message":"Code 4821"}`,
		"many": `{"from":"Shop","to":"+15550000000, +15551234567","message":"Hi"}`,
		"else": `{"from":"Shop","to":"+15550000000","message":"Hi"}`,
	} {
		if err := store.Store(ctx, event.Event{UUID: uuid, Type: "sms", Payload: []byte(payload), Project: "default", Timestamp: 1}); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]int{"+15551234567": 2, "+15550000000": 2, "4821": 1, "+19990000000": 0} {
		evs, err := store.FindAll(ctx, event.FindOptions{Type: "sms", Search: q})
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != want {
			t.Errorf("q=%s: %d events, want %d", q, len(evs), want)
		}
	}
}
