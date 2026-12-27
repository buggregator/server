package retention

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

const mb = 1 << 20

// setupSize opens a database like the server does, with the search index on.
func setupSize(t *testing.T, dsn string, policy Policy, pruners ...Pruner) (*Cleaner, *storage.SQLiteStore, *sql.DB) {
	t.Helper()
	db, err := storage.OpenPooled(dsn, 4)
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
	if err := storage.InitSearch(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	store.SetSearchFunc(func(_ string, p json.RawMessage) string { return string(p[:min(len(p), 6000)]) })
	c := New(db, store, policy, nil, pruners...)
	c.now = func() time.Time { return now }
	return c, store, db
}

// fill stores n events of about 20 KB, e0000 the oldest, a minute apart.
func fill(t *testing.T, s *storage.SQLiteStore, n int) {
	t.Helper()
	rnd := rand.New(rand.NewPCG(1, 2))
	for i := range n {
		var b strings.Builder
		for b.Len() < 20_000 {
			fmt.Fprintf(&b, "%x ", rnd.Uint64())
		}
		body, _ := json.Marshal(b.String())
		if err := s.Store(context.Background(), event.Event{UUID: fmt.Sprintf("e%04d", i), Type: "monolog",
			Payload: body, Timestamp: float64(now.Add(time.Duration(i-n) * time.Minute).Unix()), Project: "default"}); err != nil {
			t.Fatal(err)
		}
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

// Over the limit the oldest events go, the newest and the pinned stay, and
// the database file shrinks: the first time by a rebuild, then in place.
func TestMaxSizeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	const limit = 4 * mb
	c, s, db := setupSize(t, "file:"+path+"?_pragma=journal_mode(WAL)", Policy{MaxBytes: limit})
	ctx := context.Background()

	for round := range 2 {
		if _, err := db.Exec(`DELETE FROM events`); err != nil {
			t.Fatal(err)
		}
		fill(t, s, 100)
		if _, err := db.Exec(`UPDATE events SET is_pinned = 1 WHERE uuid = 'e0000'`); err != nil {
			t.Fatal(err)
		}
		if size, _ := c.size(ctx); size <= limit {
			t.Fatalf("round %d: size before = %d, not over the limit", round, size)
		}
		n, err := c.RunOnce(ctx)
		if err != nil || n == 0 {
			t.Fatalf("round %d: RunOnce = %d, %v", round, n, err)
		}
		size, err := c.size(ctx)
		if err != nil || size > limit || size < limit/2 {
			t.Errorf("round %d: size after = %d, %v; want at most %d and not far below", round, size, err, limit)
		}
		got := left(t, s)
		if got[0] != "e0000" || got[len(got)-1] != "e0099" || got[1] != fmt.Sprintf("e%04d", 100-len(got)+1) {
			t.Errorf("round %d: left %d events, %s %s … %s; want the pinned one and the newest", round, len(got), got[0], got[1], got[len(got)-1])
		}

		if err := c.reclaim(ctx); err != nil {
			t.Fatal(err)
		}
		if f := fileSize(t, path); f > limit {
			t.Errorf("round %d: file = %d after reclaim, want at most %d", round, f, limit)
		}
		var mode int
		if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != 2 {
			t.Errorf("round %d: auto_vacuum = %d, %v; want 2", round, mode, err)
		}
	}
	// Under the limit nothing is deleted.
	if n, err := c.RunOnce(ctx); err != nil || n != 0 {
		t.Errorf("second RunOnce = %d, %v; want 0", n, err)
	}
}

func TestMaxSizeMemory(t *testing.T) {
	c, s, _ := setupSize(t, ":memory:", Policy{MaxBytes: 2 * mb})
	fill(t, s, 80)
	if _, err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if size, err := c.size(context.Background()); err != nil || size > 2*mb {
		t.Errorf("size = %d, %v", size, err)
	}
	if err := c.reclaim(context.Background()); err != nil {
		t.Error(err)
	}
	if n := len(left(t, s)); n == 0 || n == 80 {
		t.Errorf("left %d events", n)
	}
}

// Attachments count: small events with big files are over the limit too.
func TestMaxSizeAttachments(t *testing.T) {
	c, s, db := setupSize(t, ":memory:", Policy{MaxBytes: 10 * mb})
	s.OnDelete(func(uuids []string) {
		if err := storage.DeleteAttachmentRows(context.Background(), db, "smtp_attachments", uuids); err != nil {
			t.Error(err)
		}
	})
	for i := range 20 {
		id := fmt.Sprintf("e%02d", i)
		put(t, s, id, time.Duration(20-i)*time.Minute, false)
		if _, err := db.Exec(`INSERT INTO smtp_attachments (uuid, event_uuid, name, path, size) VALUES (?, ?, 'f', 'f', ?)`, id, id, mb); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := left(t, s)
	if len(got) < 7 || len(got) > 9 || got[len(got)-1] != "e19" {
		t.Errorf("left = %v, want the newest 8 or so", got)
	}
}

// rowsPruner keeps one row a minute in a table of its own, like Sentry logs.
type rowsPruner struct{ db *sql.DB }

func (p rowsPruner) PruneBefore(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := p.db.ExecContext(ctx, `DELETE FROM logs WHERE at < ?`, cutoff.Unix())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (p rowsPruner) OldestShare(ctx context.Context, share float64) (time.Time, error) {
	var n, at int64
	if err := p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM logs`).Scan(&n); err != nil || n == 0 {
		return time.Time{}, err
	}
	err := p.db.QueryRowContext(ctx, `SELECT at FROM logs ORDER BY at LIMIT 1 OFFSET ?`, int(float64(n-1)*share)).Scan(&at)
	return time.Unix(at, 0), err
}

// Rows with no card are what is big: they go by age, and events newer than
// the deleted rows stay.
func TestMaxSizePruners(t *testing.T) {
	c, s, db := setupSize(t, ":memory:", Policy{MaxBytes: 4 * mb})
	if _, err := db.Exec(`CREATE TABLE logs (at INTEGER, body BLOB)`); err != nil {
		t.Fatal(err)
	}
	c.pruners = []Pruner{rowsPruner{db}}
	for i := range 400 {
		if _, err := db.Exec(`INSERT INTO logs VALUES (?, zeroblob(20000))`, now.Add(time.Duration(i-400)*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	put(t, s, "old", 399*time.Minute, false)
	put(t, s, "new", time.Minute, false)

	if _, err := c.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(left(t, s)); got != "[new]" {
		t.Errorf("left = %s, want [new]", got)
	}
	var logs int
	if err := db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&logs); err != nil || logs < 100 || logs > 200 {
		t.Errorf("logs left = %d, %v", logs, err)
	}
}

// Pinned events alone over the limit: they stay, and the run ends.
func TestMaxSizeOnlyPinned(t *testing.T) {
	c, s, db := setupSize(t, ":memory:", Policy{MaxBytes: mb})
	fill(t, s, 30)
	if _, err := db.Exec(`UPDATE events SET is_pinned = 1`); err != nil {
		t.Fatal(err)
	}
	if n, err := c.RunOnce(context.Background()); err != nil || n != 0 {
		t.Errorf("RunOnce = %d, %v; want 0", n, err)
	}
	if n := len(left(t, s)); n != 30 {
		t.Errorf("left %d, want 30", n)
	}
}

// The backfills keep their place by rowid, which VACUUM may renumber.
func TestReclaimWaitsForBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	c, s, db := setupSize(t, "file:"+path+"?_pragma=journal_mode(WAL)", Policy{MaxBytes: 2 * mb})
	fill(t, s, 80)
	if _, err := db.Exec(`UPDATE event_search_backfill SET cursor = 1, cutoff = 60`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	mode := func() (m int) {
		if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if err := c.reclaim(ctx); err != nil || mode() != 0 {
		t.Fatalf("reclaim during the backfill: %v, auto_vacuum = %d; want 0", err, mode())
	}
	if _, err := db.Exec(`UPDATE event_search_backfill SET cursor = cutoff`); err != nil {
		t.Fatal(err)
	}
	if err := c.reclaim(ctx); err != nil || mode() != 2 {
		t.Fatalf("reclaim after the backfill: %v, auto_vacuum = %d; want 2", err, mode())
	}
}

// A cleanup reads events by time from an index, not all unpinned ones.
func TestQueriesUseTimeIndex(t *testing.T) {
	_, _, db := setupSize(t, ":memory:", Policy{})
	for query, args := range map[string][]any{
		olderThan: {1.5, 1}, upTo: {1.5, 1}, beyondNewest: {1, 1}, nthOldest: {1},
	} {
		rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan string
		for rows.Next() {
			var id, parent, unused int
			var step string
			if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
				t.Fatal(err)
			}
			plan += step + "; "
		}
		rows.Close()
		// "<expr>" is the time as a bound of the index; the other two go by its order.
		window := strings.Contains(query, "AS REAL) <")
		if !strings.Contains(plan, "events_idx_feed") || strings.Contains(plan, "TEMP B-TREE") || window && !strings.Contains(plan, "<expr>") {
			t.Errorf("%s in %s", plan, query)
		}
	}
}
