package httpdumps

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/proxy"
)

type Module struct {
	module.BaseModule
	attachments *storage.AttachmentStore
	db          *sql.DB
	mocks       *mockStore
	events      EventStorer
	// mcpMockWrite exposes the MCP write tools (mcp.mock_write, default on).
	mcpMockWrite bool
	proxyRules   *proxyRuleStore
	// replayClient sends replayed requests (http_replay); nil when off.
	replayClient *http.Client
}

func New(attachments *storage.AttachmentStore, db *sql.DB) *Module {
	return &Module{attachments: attachments, db: db, mocks: newMockStore(db), mcpMockWrite: true,
		proxyRules: newProxyRuleStore(db), replayClient: newMockProxyClient(MockProxyAny)}
}

// SetOpenAPIFetch sets where OpenAPI specs may be downloaded from by URL:
// OpenAPIFetchAny (default), OpenAPIFetchPublic or OpenAPIFetchOff.
func (m *Module) SetOpenAPIFetch(mode string) { m.mocks.fetch = newOpenAPIFetcher(mode) }

// SetEventService gives the mock server the service that stores captured requests.
func (m *Module) SetEventService(es EventStorer) { m.events = es }

// SetMockProxyTo sets where proxy_to rules may forward to: MockProxyAny
// (default), MockProxyPublic or MockProxyOff. Call it before SetMockRules.
func (m *Module) SetMockProxyTo(mode string) { m.mocks.proxy = newMockProxyClient(mode) }

// SetMockRules sets the read-only mock rules from buggregator.yaml. Invalid
// rules are logged and skipped, and so are proxy_to rules when forwarding is
// off.
func (m *Module) SetMockRules(rules []MockRule) {
	valid := make([]MockRule, 0, len(rules))
	for i, r := range rules {
		r.Enabled = true
		if err := r.Normalize(); err != nil {
			slog.Warn("mock: skipping config rule", "index", i, "path", r.Path, "err", err)
			continue
		}
		if r.ProxyTo != "" && m.mocks.proxyClient() == nil {
			slog.Warn("mock: skipping proxy_to rule, forwarding is off (mocks_proxy_to: off)", "index", i, "path", r.Path)
			continue
		}
		valid = append(valid, r)
	}
	m.mocks.setConfig(valid)
}

// SetProxyRules sets the read-only HTTP proxy rules from buggregator.yaml.
// Invalid rules are logged and skipped.
func (m *Module) SetProxyRules(rules []ProxyRule) { m.proxyRules.setConfig(rules) }

// ProxyInterceptor is what the HTTP proxy asks before it sends a request on.
func (m *Module) ProxyInterceptor() proxy.Interceptor { return m.proxyRules }

// OnEventsDeleted removes the attachment rows of deleted events.
func (m *Module) OnEventsDeleted(uuids []string) {
	if m.db == nil {
		return
	}
	if err := storage.DeleteAttachmentRows(context.Background(), m.db, "http_dump_attachments", uuids); err != nil {
		slog.Warn("http-dump: failed to delete attachment rows", "err", err)
	}
}

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("http-dump", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	if err := m.mocks.reload(); err != nil {
		return err
	}
	return m.proxyRules.reload()
}

// RegisterRoutes mounts the mock server under /mock/. It is public: the mocked
// API's clients call it. The route is more specific than the ingestion
// pipeline at "/", so no rule can shadow SDK ingestion, /api or the UI.
func (m *Module) RegisterRoutes(mux *http.ServeMux, _ event.Store) {
	srv := &mockServer{rules: m.mocks, capture: &handler{attachments: m.attachments, db: m.db}, events: m}
	mux.Handle(MockPrefix+"/", srv)
}

// HandleIncoming forwards to the event service set later by main (routes are
// registered before it exists).
func (m *Module) HandleIncoming(ctx context.Context, inc *event.Incoming) error {
	if m.events == nil {
		return nil
	}
	return m.events.HandleIncoming(ctx, inc)
}

// RegisterProtectedRoutes adds the mock and proxy rule APIs, replay and export behind the API auth.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	registerMockAPI(mux, m.mocks, m.db, protect)
	registerProxyRuleAPI(mux, m.proxyRules, protect)
	m.registerReplayAPI(mux, protect)
}

func (m *Module) Name() string { return "HTTP Dumps" }
func (m *Module) Type() string { return "http-dump" }

func (m *Module) HTTPHandler() module.HTTPIngestionHandler {
	return &handler{attachments: m.attachments, db: m.db}
}

func (m *Module) PreviewMapper() event.PreviewMapper {
	return &previewMapper{}
}

var _ module.EventDeleteListener = (*Module)(nil)
