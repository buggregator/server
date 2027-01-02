// Package mcpdebug is the debugger of MCP servers: it stands between an agent
// and a server at /mcp/{name}, passes their talk on as it is and keeps every
// call with its arguments, answer, time and state.
package mcpdebug

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/retention"
	"github.com/buggregator/server/v2/internal/secrets"
	"github.com/buggregator/server/v2/internal/storage"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Config is the section mcp_debug of buggregator.yaml.
type Config struct {
	Forward string // any, public or off: where servers may be
	Names   bool   // keep names, sizes and times only, no contents
	SlowMs  int
	// Kept at most, the oldest go first. 0: no limit.
	MaxCalls, MaxSizeMB int
	SignIn              bool // people sign in: no key of one is used for another
	NoTrace             bool // no trace id for a call whose agent sent none
	NoRepeat            bool // persons cannot call a tool
	Servers             []ServerConfig
}

// ServerConfig is an MCP server behind /mcp/{Name}.
type ServerConfig struct {
	Name, URL, Project string
	Names              bool // as Config.Names, for this server
}

// Module keeps the talks of agents with MCP servers. A call is no event of the
// feed, a failure has a card there: see feed.go.
type Module struct {
	module.BaseModule
	cfg         Config
	servers     map[string]*server // by name, under rec.mu
	edit        sync.Mutex         // one change of the servers at a time
	cap         retention.Cap      // used by the writer only
	client      *http.Client       // nil: forwarding is off
	instance    string             // stands in the header that finds loops
	db          *sql.DB
	rec         *recorder
	live        *live
	taps        taps
	oldSSE      oldSessions
	own         ownCalls
	ends        ends
	rules       ruleSet
	signs       signIns
	ownPort     func(int) bool // Buggregator listens there, nil: not told
	broadcaster module.Broadcaster
	models      bool               // module genai is on, see WatchModels
	events      module.EventStorer // of the feed, nil: no cards
	feed        event.Store
	stopped     context.Context // done: open exchanges end
}

var (
	_ module.Broadcasting             = (*Module)(nil)
	_ module.EventServiceAware        = (*Module)(nil)
	_ module.EventTyper               = (*Module)(nil)
	_ module.AgePruner                = (*Module)(nil)
	_ module.ContextUser              = (*Module)(nil)
	_ module.ProtectedRoutesRegistrar = (*Module)(nil)
)

var serverName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// New creates the module. A server that cannot be used is left out with a
// warning: the rest works.
func New(cfg Config) *Module {
	m := &Module{cfg: cfg, servers: map[string]*server{}, client: newClient(cfg.Forward), instance: newID(), stopped: context.Background()}
	m.taps = taps{starts: map[string]*tap{}, servers: map[string]*server{}}
	m.rec = &recorder{now: time.Now, cardDelay: cardDelay, sessions: map[string]session{}, open: map[*call]bool{}}
	m.live = &live{to: func() module.Broadcaster { return m.broadcaster }}
	for _, c := range cfg.Servers {
		s, err := newServer(c, cfg.Names)
		if err == nil && m.servers[c.Name] != nil {
			err = fmt.Errorf("the name is taken")
		}
		if err != nil {
			slog.Warn("mcp_debug.servers: skipping a server", "name", c.Name, "err", err)
			continue
		}
		m.servers[c.Name] = s
	}
	return m
}

func newServer(c ServerConfig, names bool) (*server, error) {
	if !serverName.MatchString(c.Name) || c.Name == "mock" {
		return nil, fmt.Errorf("name: small letters, digits and -, up to 40, and not «mock»")
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("url: the http or https address of the server")
	}
	u.Fragment = ""
	if c.Project == "" {
		c.Project = "default"
	}
	return &server{url: u, keep: !names && !c.Names,
		row: serverRow{Project: c.Project, Name: c.Name, Transport: "http", Source: "config", Target: secrets.URL(c.URL), face: face{State: serverNeverCalled}}}, nil
}

func (m *Module) Name() string { return "MCP debugger" }
func (m *Module) Type() string { return "mcp-debug" }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("mcpdebug", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	m.cap = retention.Cap{DB: db, Table: "mcp_calls", Time: "started_at", Size: "stored", Where: oldCalls,
		MaxRows: m.cfg.MaxCalls, MaxBytes: int64(m.cfg.MaxSizeMB) << 20,
		Delete: func(ctx context.Context, ids []string) error {
			projects, err := m.deleteCalls(ctx, ids)
			m.live.changed(projects...)
			return err
		}}
	m.rec.queue = batch.New(2000, 64<<20, 200, 100*time.Millisecond, m.store)
	if err := m.restore(context.Background()); err != nil {
		return fmt.Errorf("mcp-debug: %w", err)
	}
	if err := m.loadRules(context.Background()); err != nil {
		return fmt.Errorf("mcp-debug: %w", err)
	}
	m.rec.queue.Put(write{}, 0, true) // the limits may be lower than before
	return nil
}

// SetBroadcaster implements module.Broadcasting.
func (m *Module) SetBroadcaster(b module.Broadcaster) { m.broadcaster = b }

// UntilContext implements module.ContextUser: an open subscription must not
// hold up the stop of the server.
func (m *Module) UntilContext(ctx context.Context) { m.stopped = ctx }

// Close writes what is still to be written.
func (m *Module) Close() {
	m.own.close()
	m.taps.close()
	if m.rec.queue != nil {
		m.rec.queue.Close()
	}
}

// RegisterRoutes has no routes to add: it keeps the store of the feed.
func (m *Module) RegisterRoutes(_ *http.ServeMux, store event.Store) { m.feed = store }

func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	// Not «/mcp/»: the router would send /mcp there when our own MCP is off.
	mux.HandleFunc("POST "+mcpwire.Path, m.takeFrames)
	mux.HandleFunc("GET "+mcpwire.RulesPath, m.tapRules)
	m.registerSignIn(mux)
	mux.HandleFunc("/mcp/{name}", m.forward)
	mux.HandleFunc("/mcp/{name}/{rest...}", m.forward)
	m.registerAPI(mux, protect)
}
