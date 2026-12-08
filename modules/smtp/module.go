package smtp

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"sync"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/storage"
)

// waiter holds a long-poll subscription waiting for a matching SMTP event.
type waiter struct {
	filter MessageFilter
	ch     chan event.Event
}

type Module struct {
	module.BaseModule
	addr         string
	eventService EventStorer
	attachments  *storage.AttachmentStore
	db           *sql.DB
	store        event.Store // set in RegisterRoutes, used by the protected API
	relay        *relay      // outgoing SMTP for releasing a caught message
	rules        *ruleStore  // SMTP mock rules (#531)
	// mcpRuleWrite exposes the MCP rule write tools (mcp.mock_write).
	mcpRuleWrite bool

	mu      sync.Mutex
	waiters []*waiter
}

type EventStorer interface {
	HandleIncoming(ctx context.Context, inc *event.Incoming) error
}

func New(addr string, attachments *storage.AttachmentStore, db *sql.DB) *Module {
	return &Module{addr: addr, attachments: attachments, db: db, rules: newRuleStore(db), mcpRuleWrite: true}
}

// SetRules sets the read-only SMTP mock rules from buggregator.yaml. Invalid
// rules are logged and skipped.
func (m *Module) SetRules(rules []Rule) {
	valid := make([]Rule, 0, len(rules))
	for i, r := range rules {
		r.Enabled = true
		if err := r.Normalize(); err != nil {
			slog.Warn("smtp_mocks: skipping config rule", "index", i, "name", r.Name, "err", err)
			continue
		}
		valid = append(valid, r)
	}
	m.rules.setConfig(valid)
}

// SetMCPRuleWrite turns the MCP rule write tools on or off. Default: on.
func (m *Module) SetMCPRuleWrite(on bool) { m.mcpRuleWrite = on }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("smtp", migrations, "migrations")
}

func (m *Module) OnInit(_ *sql.DB) error {
	return m.rules.reload()
}

// SetRelay sets the outgoing SMTP server caught messages can be released to.
// Without it release is off.
func (m *Module) SetRelay(cfg RelayConfig) {
	m.relay = newRelay(cfg)
	if why := cfg.noAuthBlock(); cfg.Enabled() && why != "" {
		slog.Warn("smtp_relay: release is off: " + why)
	}
}

func (m *Module) SetEventService(es EventStorer) {
	m.eventService = es
}

func (m *Module) Name() string { return "SMTP" }
func (m *Module) Type() string { return "smtp" }

func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.eventService == nil {
		return nil
	}
	return []tcp.ServerConfig{
		{
			Name:    "smtp",
			Address: m.addr,
			Starter: newSMTPServer(m.addr, m.eventService, m.attachments, m.db, m.rules),
		},
	}
}

// RegisterRoutes keeps the store for the SMTP testing API; the routes
// themselves go behind the API auth in RegisterProtectedRoutes.
func (m *Module) RegisterRoutes(_ *http.ServeMux, store event.Store) {
	m.store = store
}

// RegisterProtectedRoutes adds the SMTP testing API behind the API auth.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	registerSMTPAPI(mux, m.store, m, protect)
	registerRuleAPI(mux, m.rules, protect)
}

// OnEventStored notifies any long-poll waiters when a new SMTP event arrives.
func (m *Module) OnEventStored(ev event.Event) {
	if ev.Type != "smtp" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.waiters {
		if matchesFilter(ev, w.filter) {
			select {
			case w.ch <- ev:
			default:
				// Channel already has an event; waiter will pick it up.
			}
		}
	}
}

// subscribe registers a waiter for the wait endpoint and returns a channel and
// an unsubscribe function. The caller must call unsubscribe when done.
func (m *Module) subscribe(f MessageFilter) (<-chan event.Event, func()) {
	ch := make(chan event.Event, 1)
	w := &waiter{filter: f, ch: ch}
	m.mu.Lock()
	m.waiters = append(m.waiters, w)
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		for i, ww := range m.waiters {
			if ww == w {
				m.waiters = append(m.waiters[:i], m.waiters[i+1:]...)
				return
			}
		}
	}
}

// OnEventsDeleted removes the attachment rows of deleted events.
func (m *Module) OnEventsDeleted(uuids []string) {
	if m.db == nil {
		return
	}
	if err := storage.DeleteAttachmentRows(context.Background(), m.db, "smtp_attachments", uuids); err != nil {
		slog.Warn("smtp: failed to delete attachment rows", "err", err)
	}
}

func (m *Module) PreviewMapper() event.PreviewMapper {
	return &previewMapper{}
}
