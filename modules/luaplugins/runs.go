package luaplugins

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// A card may name a series and a few numbers (a run of tests: how many, how
// many failed). They are kept apart from the events, so clearing the feed or
// the retention leaves the history; it has caps of its own.

//go:embed migrations/*.sql
var migrations embed.FS

const (
	maxRuns    = 500    // of one series, the newest stay
	maxAllRuns = 10_000 // of all series
	someRuns   = 100    // given when the page does not say how many
	lastRuns   = 30     // of every series in the list
)

// RunStored is sent to the pages once a run is stored. The event itself is
// announced before that.
const RunStored = "plugin.run"

var _ module.Broadcasting = (*Module)(nil)

// run is one card of a series.
type run struct {
	Event  string `json:"event"`
	Stored bool   `json:"stored"` // the event is still there
	At     int64  `json:"at"`     // unix milliseconds
	Title  string `json:"title"`
	// As in the card.
	Labels  json.RawMessage `json:"labels"`
	Numbers json.RawMessage `json:"numbers"`
}

// seriesKey: series of two plugins or projects are two, whatever their name.
type seriesKey struct {
	Project string `json:"project"`
	Plugin  string `json:"plugin"`
	Series  string `json:"series"`
}

type seriesView struct {
	seriesKey
	Runs int   `json:"runs"`
	Last []run `json:"last"` // the newest lastRuns, newest first
}

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("luaplugins", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	return nil
}

func (m *Module) SetBroadcaster(b module.Broadcaster) { m.broadcaster = b }

// OnEventStored keeps the numbers of a card with a series.
func (m *Module) OnEventStored(ev event.Event) {
	if ev.Type != Type || m.db == nil {
		return
	}
	var p payload
	if json.Unmarshal(ev.Payload, &p) != nil || p.Series == "" {
		return
	}
	key := seriesKey{Project: ev.Project, Plugin: p.Plugin, Series: p.Series}
	if err := m.addRun(context.Background(), key, ev, p.Card); err != nil {
		slog.Error("plugins: the numbers of a card were not stored", "plugin", p.Plugin, "series", p.Series, "err", err)
		return
	}
	if m.broadcaster != nil {
		m.broadcaster.Broadcast("events.project."+ev.Project, RunStored, map[string]string{
			"project": key.Project, "plugin": key.Plugin, "series": key.Series, "event": ev.UUID})
	}
}

func (m *Module) addRun(ctx context.Context, key seriesKey, ev event.Event, c Card) error {
	labels, err := json.Marshal(c.Labels)
	if err != nil {
		return err
	}
	numbers, err := json.Marshal(c.Numbers)
	if err != nil {
		return err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO plugin_runs
		(event_uuid, project, plugin, series, at, title, labels, numbers) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.UUID, key.Project, key.Plugin, key.Series, int64(math.Round(ev.Timestamp*1000)), c.Title, string(labels), string(numbers)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_runs WHERE rowid IN (SELECT rowid FROM plugin_runs
		WHERE project = ? AND plugin = ? AND series = ? ORDER BY at DESC, rowid DESC LIMIT -1 OFFSET ?)`,
		key.Project, key.Plugin, key.Series, maxRuns); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_runs WHERE rowid IN (SELECT rowid FROM plugin_runs
		ORDER BY at DESC, rowid DESC LIMIT -1 OFFSET ?)`, maxAllRuns); err != nil {
		return err
	}
	return tx.Commit()
}

const runColumns = `r.event_uuid, EXISTS (SELECT 1 FROM events e WHERE e.uuid = r.event_uuid), r.at, r.title, r.labels, r.numbers`

func (r *run) scan(rows *sql.Rows, first ...any) error {
	var labels, numbers string
	if err := rows.Scan(append(first, &r.Event, &r.Stored, &r.At, &r.Title, &labels, &numbers)...); err != nil {
		return err
	}
	r.Labels, r.Numbers = json.RawMessage(labels), json.RawMessage(numbers)
	return nil
}

// allSeries lists the series, the one with the newest run first; project ""
// is every project.
func (m *Module) allSeries(ctx context.Context, project string) ([]seriesView, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT r.project, r.plugin, r.series, r.runs, `+runColumns+`
		FROM (SELECT *, rowid AS id, COUNT(*) OVER (PARTITION BY project, plugin, series) AS runs,
				ROW_NUMBER() OVER (PARTITION BY project, plugin, series ORDER BY at DESC, rowid DESC) AS n
			FROM plugin_runs WHERE ? = '' OR project = ?) r
		WHERE r.n <= ? ORDER BY r.at DESC, r.id DESC`, project, project, lastRuns)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []seriesView{}
	at := map[seriesKey]int{}
	for rows.Next() {
		var s seriesView
		var r run
		if err := r.scan(rows, &s.Project, &s.Plugin, &s.Series, &s.Runs); err != nil {
			return nil, err
		}
		i, ok := at[s.seriesKey]
		if !ok {
			i = len(out)
			at[s.seriesKey] = i
			out = append(out, s)
		}
		out[i].Last = append(out[i].Last, r)
	}
	return out, rows.Err()
}

// runs are the newest limit runs of a series, newest first.
func (m *Module) runs(ctx context.Context, key seriesKey, limit int) ([]run, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+runColumns+` FROM plugin_runs r
		WHERE r.project = ? AND r.plugin = ? AND r.series = ? ORDER BY r.at DESC, r.rowid DESC LIMIT ?`,
		key.Project, key.Plugin, key.Series, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []run{}
	for rows.Next() {
		var r run
		if err := r.scan(rows); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *Module) forget(ctx context.Context, key seriesKey) error {
	res, err := m.db.ExecContext(ctx, `DELETE FROM plugin_runs WHERE project = ? AND plugin = ? AND series = ?`,
		key.Project, key.Plugin, key.Series)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return refuse(http.StatusNotFound, "no series %q of the plugin %q in the project %q", key.Series, key.Plugin, key.Project)
	}
	return nil
}

// runQuery reads the query of the routes below. A parameter that is not theirs
// is refused: without it a DELETE would take another series.
func runQuery(r *http.Request, allowed ...string) (url.Values, error) {
	q, err := waitapi.Query(r)
	if err == nil {
		err = waitapi.CheckParams(q, allowed...)
	}
	if err == nil {
		err = waitapi.CheckOnce(q)
	}
	if err != nil {
		return nil, refuse(http.StatusBadRequest, "%v", err)
	}
	return q, nil
}

func readSeriesKey(r *http.Request, more ...string) (seriesKey, url.Values, error) {
	q, err := runQuery(r, append(more, "project", "plugin", "series")...)
	if err != nil {
		return seriesKey{}, nil, err
	}
	key := seriesKey{Project: cmp.Or(q.Get("project"), defaultProject), Plugin: q.Get("plugin"), Series: q.Get("series")}
	if key.Plugin == "" || key.Series == "" {
		return key, nil, refuse(http.StatusBadRequest, "give plugin and series")
	}
	return key, q, nil
}

func (m *Module) registerRunRoutes(h func(pattern string, fn func(r *http.Request) (any, error))) {
	h("GET /api/plugin-series", func(r *http.Request) (any, error) {
		q, err := runQuery(r, "project")
		if err != nil {
			return nil, err
		}
		list, err := m.allSeries(r.Context(), q.Get("project"))
		return map[string]any{"series": list}, err
	})
	h("DELETE /api/plugin-series", func(r *http.Request) (any, error) {
		key, _, err := readSeriesKey(r)
		if err != nil {
			return nil, err
		}
		return nil, m.forget(r.Context(), key)
	})
	h("GET /api/plugin-series/runs", func(r *http.Request) (any, error) {
		key, q, err := readSeriesKey(r, "limit")
		if err != nil {
			return nil, err
		}
		limit := someRuns
		if s := q.Get("limit"); s != "" {
			if limit, err = strconv.Atoi(s); err != nil || limit < 1 {
				return nil, refuse(http.StatusBadRequest, "limit must be a number from 1 to %d", maxRuns)
			}
		}
		list, err := m.runs(r.Context(), key, min(limit, maxRuns))
		return map[string]any{"runs": list}, err
	})
}
