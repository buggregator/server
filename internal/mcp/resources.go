package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcptool"
	"github.com/buggregator/server/v2/internal/module"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP resources: read-only pages a client can read and subscribe to.
const (
	ProjectsURI     = "buggregator://projects"
	RecentEventsURI = "buggregator://events/recent"
)

const recentEvents = 20

// checkSubscription accepts a subscription to a known resource only. The SDK
// keeps the subscribers itself.
func checkSubscription(uri string) error {
	if uri != ProjectsURI && uri != RecentEventsURI {
		return sdkmcp.ResourceNotFoundError(uri)
	}
	return nil
}

func registerResources(server *sdkmcp.Server, db *sql.DB) {
	add := func(uri, name, description string, read func(context.Context, *sql.DB) (any, error)) {
		server.AddResource(&sdkmcp.Resource{URI: uri, Name: name, Description: description, MIMEType: "application/json"},
			func(ctx context.Context, _ *sdkmcp.ReadResourceRequest) (*sdkmcp.ReadResourceResult, error) {
				v, err := read(ctx, db)
				if err != nil {
					return nil, err
				}
				data, err := json.MarshalIndent(v, "", "  ")
				if err != nil {
					return nil, err
				}
				return &sdkmcp.ReadResourceResult{Contents: []*sdkmcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(data)}}}, nil
			})
	}
	add(ProjectsURI, "projects", "Projects with the number of stored events, in total and per type.", readProjects)
	add(RecentEventsURI, "recent events", "The 20 newest events: uuid, type, time, project. Read one with event_get.", readRecentEvents)
}

func readProjects(ctx context.Context, db *sql.DB) (any, error) {
	rows, err := db.QueryContext(ctx, `SELECT p.key, p.name, COALESCE(e.type, ''), COUNT(e.uuid)
		FROM projects p LEFT JOIN events e ON e.project = p.key
		GROUP BY p.key, p.name, e.type ORDER BY p.key, e.type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type project struct {
		Key    string         `json:"key"`
		Name   string         `json:"name"`
		Events int            `json:"events"`
		ByType map[string]int `json:"by_type"`
	}
	out := []*project{}
	for rows.Next() {
		var key, name, typ string
		var n int
		if err := rows.Scan(&key, &name, &typ, &n); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Key != key {
			out = append(out, &project{Key: key, Name: name, ByType: map[string]int{}})
		}
		if p := out[len(out)-1]; n > 0 {
			p.Events += n
			p.ByType[typ] = n
		}
	}
	return map[string]any{"projects": out}, rows.Err()
}

func readRecentEvents(ctx context.Context, db *sql.DB) (any, error) {
	rows, err := db.QueryContext(ctx, `SELECT uuid, type, CAST(timestamp AS REAL), COALESCE(project, '')
		FROM events ORDER BY timestamp DESC LIMIT ?`, recentEvents)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type item struct {
		UUID    string `json:"uuid"`
		Type    string `json:"type"`
		Time    string `json:"time"`
		Project string `json:"project"`
	}
	out := []item{}
	for rows.Next() {
		var it item
		var ts float64
		if err := rows.Scan(&it.UUID, &it.Type, &ts, &it.Project); err != nil {
			return nil, err
		}
		it.Time = mcptool.Time(ts)
		out = append(out, it)
	}
	return map[string]any{"events": out}, rows.Err()
}

// notifyEvery is the shortest time between two update notices of a resource:
// a burst of events is one notice.
const notifyEvery = time.Second

// Watcher tells subscribed MCP clients that the resources changed. Register
// it as a module, so it hears of stored and deleted events, and start Run.
type Watcher struct {
	module.BaseModule
	server  *sdkmcp.Server
	changed chan struct{}
}

var _ module.EventDeleteListener = (*Watcher)(nil)

func NewWatcher(server *sdkmcp.Server) *Watcher {
	return &Watcher{server: server, changed: make(chan struct{}, 1)}
}

func (w *Watcher) Name() string { return "MCP resources" }
func (w *Watcher) Type() string { return "mcp" }

func (w *Watcher) OnEventStored(event.Event) { w.mark() }
func (w *Watcher) OnEventsDeleted([]string)  { w.mark() }

// mark never blocks ingestion: a change already waiting covers this one.
func (w *Watcher) mark() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

// Run sends the notices until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.changed:
		}
		for _, uri := range []string{RecentEventsURI, ProjectsURI} {
			if err := w.server.ResourceUpdated(ctx, &sdkmcp.ResourceUpdatedNotificationParams{URI: uri}); err != nil {
				slog.Debug("MCP resource notice failed", "uri", uri, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(notifyEvery):
		}
	}
}
