// Package genai is the LLM inspector: calls to language models, read from the
// HTTP proxy and from gen_ai spans, with their conversation, tokens, time to
// the first token and estimated cost.
package genai

import (
	"context"
	"database/sql"
	"embed"
	"log/slog"
	"net/http"

	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/proxy"
	"github.com/buggregator/server/v2/modules/sentry"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Module stores model calls. They have no feed card of their own: a proxied
// call has its HTTP dump, a span its trace.
type Module struct {
	module.BaseModule
	db          *sql.DB
	broadcaster module.Broadcaster
	prices      *priceList
	answered    func(*Answer) // see SetAnswerObserver
}

var (
	_ proxy.Observer             = (*Module)(nil)
	_ module.AgePruner           = (*Module)(nil)
	_ module.Broadcasting        = (*Module)(nil)
	_ module.EventDeleteListener = (*Module)(nil)
)

// New creates the module; prices go before the built-in price list.
func New(prices []Price) *Module { return &Module{prices: newPriceList(prices)} }

func (m *Module) Name() string { return "GenAI" }
func (m *Module) Type() string { return "genai" }

// WatchProxy makes the proxy hand over the model calls that pass it.
func (m *Module) WatchProxy(p *proxy.Module) { p.SetObserver(m) }

// WatchSpans makes the Sentry module hand over the gen_ai spans it stores.
func (m *Module) WatchSpans(s *sentry.Module) { s.SetSpanObserver(m.observeSpans) }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("genai", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	return nil
}

// SetBroadcaster implements module.Broadcasting.
func (m *Module) SetBroadcaster(b module.Broadcaster) { m.broadcaster = b }

// RegisterProtectedRoutes adds the API behind the API auth.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	if m.db != nil {
		registerAPI(mux, m.db, protect)
	}
}

// StoredEvent is the WebSocket notice that a call was stored, on the
// project's channel. It names the call and its chat, not their data: a page
// fetches what it shows. A stored call may also bring two chats together.
const StoredEvent = "genai.stored"

// record finishes a call and stores it.
func (m *Module) record(c *Call) error {
	if m.db == nil {
		return nil
	}
	c.finalize()
	if c.CostUSD == nil {
		c.CostUSD = m.prices.cost(c)
	}
	c, err := store(context.Background(), m.db, c)
	if err != nil {
		return err
	}
	if c != nil && m.answered != nil {
		a, err := answerWithTools(context.Background(), m.db, c)
		if err != nil {
			slog.Warn("genai: cannot tell who asked for a tool", "err", err)
		} else if a != nil {
			m.answered(a)
		}
	}
	if c != nil && m.broadcaster != nil {
		project := first(c.Project, "default")
		m.broadcaster.Broadcast("events.project."+project, StoredEvent, map[string]any{"project": project, "chat_id": c.ChatID, "call_id": c.ID})
	}
	return nil
}

func logDeleteFailed(err error) {
	slog.Warn("genai: failed to delete the calls of deleted events", "err", err)
}
