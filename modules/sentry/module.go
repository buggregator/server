package sentry

import (
	"database/sql"
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/storage"
)

type Module struct {
	module.BaseModule
	db          *sql.DB
	broadcaster module.Broadcaster
	fetchSource sourceFetcher
	crons       *cronChecker
	profiles    bool
	grpcAddr    string

	observeSpans func([]ObservedSpan)
}

// SetOTLPGRPC sets the listen address of the OTLP/gRPC receiver; empty = off.
func (m *Module) SetOTLPGRPC(addr string) { m.grpcAddr = addr }

// SetSourceFetch sets where source code of JS frames may be fetched from:
// SourceFetchPrivate (default), SourceFetchAny or SourceFetchOff.
func (m *Module) SetSourceFetch(mode string) { m.fetchSource = newSourceFetcher(mode) }

// SetProfiles turns Sentry profiles (the "profile" envelope item) into
// profiler events; on only when the profiler module is enabled.
func (m *Module) SetProfiles(on bool) { m.profiles = on }

// StoredEvent is the WebSocket notice that structured rows were stored: logs,
// metrics or traces, which create no feed card and so no "event.received".
// Its payload names the project and the kinds - "log", "metric", "trace" -,
// never the rows, so the Sentry tabs know which list to fetch again.
const StoredEvent = "sentry.stored"

// SetBroadcaster implements module.Broadcasting.
func (m *Module) SetBroadcaster(b module.Broadcaster) { m.broadcaster = b }

// notifyStored sends StoredEvent on the project's channel, the one its event
// cards are broadcast on.
func (m *Module) notifyStored(project string, kinds []string) {
	if m.broadcaster == nil || len(kinds) == 0 {
		return
	}
	project = projectKey(project)
	m.broadcaster.Broadcast("events.project."+project, StoredEvent, map[string]any{
		"project": project,
		"kinds":   kinds,
	})
}

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "Sentry" }
func (m *Module) Type() string { return "sentry" }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("sentry", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	m.crons = &cronChecker{db: db, notify: m.notifyStored}
	go m.crons.run()
	return nil
}

// RegisterRoutes adds the open cron check-in routes: /ping/{slug} and
// Sentry's /api/{project}/cron/{slug}/{key}/. Like SDK ingestion they need
// no API auth.
func (m *Module) RegisterRoutes(mux *http.ServeMux, _ event.Store) {
	if m.db != nil {
		(&cronHTTP{db: m.db, notify: m.notifyStored}).register(mux)
	}
}

// RegisterProtectedRoutes adds the Sentry UI API behind the API auth. SDK
// ingestion (envelope/store) goes through the HTTP handler and stays open.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	if m.db != nil {
		registerAPI(mux, m.db, protect)
		registerCronAPI(mux, m.db, protect, m.notifyStored)
	}
}

func (m *Module) HTTPHandler() module.HTTPIngestionHandler { return m.newHandler() }

// TCPServers is the OTLP/gRPC receiver. It is optional: 4317 is often taken by
// an OpenTelemetry Collector or Jaeger on the same machine, and that must not
// stop Buggregator.
func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.grpcAddr == "" {
		return nil
	}
	return []tcp.ServerConfig{{
		Name:     "otlp-grpc", // app.Run looks it up by this name
		Address:  m.grpcAddr,
		Starter:  newOTLPGRPCServer(m.grpcAddr, m.newHandler()),
		Optional: true,
	}}
}

func (m *Module) newHandler() *handler {
	return &handler{db: m.db, notifyStored: m.notifyStored, fetchSource: m.fetchSource, profiles: m.profiles, observeSpans: m.observeSpans}
}

func (m *Module) PreviewMapper() event.PreviewMapper {
	return &previewMapper{}
}
