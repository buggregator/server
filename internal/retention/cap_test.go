package retention

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/storage"
)

// TestCap: the oldest rows go, no more than needed, and those that may not go
// stay.
func TestCap(t *testing.T) {
	for _, tt := range []struct {
		name               string
		maxRows            int
		maxBytes           int64
		kept, first, spare int // rows, the oldest of them, rows that may come before the next cleaning
	}{
		{"off", 0, 0, 1201, 0, 0},
		{"under", 1201, 12010, 1201, 0, 0},
		{"rows, two batches", 400, 0, 390, 812, 10},
		{"bytes", 0, 4000, 390, 812, 10},
		{"both, the narrower", 1000, 4000, 390, 812, 10},
		{"nothing but the kept", 1, 0, 1, 1201, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, err := storage.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := t.Context()
			exec := func(q string) {
				t.Helper()
				if _, err := db.ExecContext(ctx, q); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE TABLE things (id TEXT PRIMARY KEY, at INTEGER, size INTEGER, busy INTEGER DEFAULT 0)`)
			exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 1200) INSERT INTO things SELECT printf('%05d', i), i, 10, i = 0 FROM n`)
			steps := 0
			c := Cap{DB: db, Table: "things", Time: "at", Size: "size", Where: "busy = 0", MaxRows: tt.maxRows, MaxBytes: tt.maxBytes,
				Delete: func(ctx context.Context, ids []string) error {
					// As storage.InBatches says: 50 first, then by the time it takes.
					if steps++; len(ids) > batch || steps == 1 && len(ids) > 50 {
						t.Errorf("%d rows at once in step %d", len(ids), steps)
					}
					_, err := db.ExecContext(ctx, `DELETE FROM things WHERE id IN ('`+strings.Join(ids, "','")+`')`)
					return err
				}}
			deleted, err := c.Trim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var kept, first int
			if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(CASE WHEN busy = 0 THEN at END), 1201) FROM things`).Scan(&kept, &first); err != nil {
				t.Fatal(err)
			}
			if tt.name == "off" || tt.name == "under" {
				first-- // 0 is the busy one
			}
			if kept != tt.kept || first != tt.first || deleted != 1201-kept {
				t.Errorf("%d rows from %d on, %d deleted; want %d from %d", kept, first, deleted, tt.kept, tt.first)
			}
			if tt.spare == 0 {
				return
			}
			for i, step := range []struct{ more, deleted int }{{tt.spare, 0}, {1, tt.spare + 1}} {
				exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) INSERT INTO things SELECT printf('9%d%%04d', i), 9000, 10, 0 FROM n`, step.more, i))
				c.Grew(step.more, int64(10*step.more))
				if deleted, err := c.Trim(ctx); err != nil || deleted != step.deleted {
					t.Errorf("after %d more: %d deleted, want %d, %v", step.more, deleted, step.deleted, err)
				}
			}
		})
	}
}

func TestOldestShare(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE things (at INTEGER, busy INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if at, err := OldestShare(t.Context(), db, "things", "at", "busy = 0", 0.5); err != nil || !at.IsZero() {
		t.Errorf("no rows: %v %v", at, err)
	}
	if _, err := db.Exec(`INSERT INTO things VALUES (1, 1), (3000, 0), (1000, 0), (2000, 0)`); err != nil {
		t.Fatal(err)
	}
	for share, want := range map[float64]int64{0: 1000, 0.5: 2000, 1: 3000} {
		if at, err := OldestShare(t.Context(), db, "things", "at", "busy = 0", share); err != nil || !at.Equal(time.UnixMilli(want)) {
			t.Errorf("%v: %v %v, want %d", share, at, err, want)
		}
	}
}
