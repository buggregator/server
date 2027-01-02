package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/buggregator/server/v2/internal/auth"
	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/frontend"
	"github.com/buggregator/server/v2/internal/kinds"
	mcpserver "github.com/buggregator/server/v2/internal/mcp"
	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/related"
	"github.com/buggregator/server/v2/internal/retention"
	"github.com/buggregator/server/v2/internal/selfupdate"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/updates"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// App orchestrates all servers and modules.
type App struct {
	cfg         Config
	db          *sql.DB
	registry    *module.Registry
	hub         *ws.Hub
	store       event.Store
	attachments *storage.AttachmentStore
	metrics     *metrics.Collector
}

func New(cfg Config, db *sql.DB, registry *module.Registry, hub *ws.Hub, store event.Store, attachments *storage.AttachmentStore, m *metrics.Collector) *App {
	return &App{
		cfg:         cfg,
		db:          db,
		registry:    registry,
		hub:         hub,
		store:       store,
		attachments: attachments,
		metrics:     m,
	}
}

// Run starts all servers and blocks until a shutdown signal or a restart
// asked by a self-update (then selfupdate.Restarting() is true). It returns
// false, with the reason logged, when the server could not start; it never
// exits the process, so the caller's cleanup runs.
func (a *App) Run() bool {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	store, eventService := a.wireEventService()

	mux := http.NewServeMux()
	a.registry.UntilContext(ctx)

	// Initialize modules (migrations, routes, handlers).
	if err := a.registry.Init(a.db, mux, store); err != nil {
		slog.Error("failed to initialize modules", "err", err)
		return false
	}

	// Before anything stores or deletes events: the watcher joins the registry.
	var mcpSrv *sdkmcp.Server
	if a.cfg.MCP.On() {
		mcpSrv = a.newMCPServer(ctx, store, eventService)
	}

	// Feed filters: the facets cleanup trigger, then index the events stored
	// before facets existed, in the background (the feed works meanwhile;
	// old events join the filters as they are indexed).
	if fs, ok := a.store.(*storage.SQLiteStore); ok {
		// Number the changes, for the cursors of the API.
		if err := fs.TrackChanges(ctx); err != nil {
			slog.Error("cursors: create trigger", "err", err)
		}
		if err := storage.InitFacets(ctx, a.db); err != nil {
			slog.Error("facets: create trigger", "err", err)
		} else {
			go func() {
				if err := fs.BackfillFacets(ctx); err != nil && ctx.Err() == nil {
					slog.Error("facets: index stored events", "err", err)
				}
			}()
		}
		// Full-text search (GET /api/events?q=): same cleanup and backfill.
		if err := storage.InitSearch(ctx, a.db); err != nil {
			slog.Error("search: create trigger", "err", err)
		} else {
			go func() {
				if err := fs.BackfillSearch(ctx); err != nil && ctx.Err() == nil {
					slog.Error("search: index stored events", "err", err)
				}
			}()
		}
	}

	// Projects from the config file: after the migrations, which create the
	// projects table (issue #432).
	seedProjects(a.db, a.cfg.Projects)

	// Set up authentication.
	authSettings := httpserver.AuthSettings{Enabled: a.cfg.Auth.Enabled}
	var authMiddleware func(http.Handler) http.Handler

	if a.cfg.Auth.Enabled {
		if a.cfg.Auth.JWTSecret == "" {
			slog.Error("AUTH_JWT_SECRET is required when auth is enabled")
			return false
		}

		tokens := auth.NewTokenStore(a.cfg.Auth.JWTSecret)
		access := auth.NewAccessPolicy(a.cfg.Auth.AllowedEmails, a.cfg.Auth.AllowedDomains)
		tokens.SetAccess(access)
		// Users, server-side sessions (Logout revokes the token), per-user
		// settings and the audit log of changes.
		users := auth.NewUserStore(a.db)
		tokens.SetSessions(users)
		audited := auth.AuditMiddleware(users, auth.Middleware(tokens, true))
		authMiddleware = func(next http.Handler) http.Handler { return audited(httpserver.ReadableQuery(next)) }
		go auth.PruneLoop(users, ctx.Done())
		a.hub.SetTokenValidator(func(token string) (time.Time, bool) {
			exp, err := tokens.ExpiresAt(token)
			return exp, err == nil
		})
		authSettings.LoginURL = auth.LoginURL()

		oauth, err := auth.NewOAuthClient(
			a.cfg.Auth.Provider,
			a.cfg.Auth.ProviderURL,
			a.cfg.Auth.ClientID,
			a.cfg.Auth.ClientSecret,
			a.cfg.Auth.CallbackURL,
			a.cfg.Auth.Scopes,
		)
		if err != nil {
			slog.Error("failed to initialize OAuth client", "err", err)
			return false
		}

		handlers := auth.NewHandlers(oauth, tokens, access)
		handlers.SetStore(users, a.cfg.Auth.AdminEmails)
		handlers.SetOnLogout(a.hub.RecheckTokens)
		handlers.RegisterRoutes(mux)
		handlers.RegisterProtectedRoutes(mux, authMiddleware)

		slog.Info("authentication enabled", "provider", a.cfg.Auth.Provider,
			"allowed_emails", len(a.cfg.Auth.AllowedEmails), "allowed_domains", a.cfg.Auth.AllowedDomains)
		if !access.Restricted() {
			slog.Warn("auth: no allowed_emails/allowed_domains set: every account the provider signs in gets access")
		}
	} else {
		authMiddleware = httpserver.ReadableQuery
	}

	// New-version check: GitHub releases/latest, result in /api/settings.
	// Off = no network call; a dev build never checks.
	var updateStatus func() any
	var checker *updates.Checker
	if a.cfg.UpdateCheck.On() {
		checker = updates.New(a.cfg.Version, a.cfg.UpdateCheck.IntervalDur)
		checker.SetURL(a.cfg.Update.ReleaseURL)
		go checker.Run(ctx)
		updateStatus = func() any { return checker.Status() }
	}

	// Update from the UI: /api/update, progress as update.progress on every
	// project channel; a swap stops Run so main can re-exec.
	updater := selfupdate.New(selfupdate.Config{
		Checker:  checker,
		Setting:  a.cfg.Update.SelfUpdate,
		AuthOn:   a.cfg.Auth.Enabled,
		HTTPAddr: a.cfg.HTTPAddr,
		DSN:      a.cfg.DatabaseDSN,
		DB:       a.db,
		Broadcast: func(st selfupdate.State) {
			for _, key := range a.projectKeys() {
				a.hub.Broadcast("events.project."+key, "update.progress", st)
			}
		},
		Restart: stop,
	}, a.cfg.Version)

	// Optional auto-cleanup; off unless retention is configured.
	policy := retention.Policy{MaxAge: a.cfg.Retention.MaxAgeDur, MaxEvents: a.cfg.Retention.MaxEvents, MaxBytes: int64(a.cfg.Retention.MaxSizeMB) << 20}
	if policy.On() {
		var pruners []retention.Pruner
		for _, p := range a.registry.AgePruners() {
			pruners = append(pruners, p)
		}
		go retention.New(a.db, store, policy, eventService.BroadcastDeleted, pruners...).Run(ctx)
	}

	ports := a.cfg.ListenPorts()

	// Register core API routes (settings endpoint is public, others go through auth middleware).
	httpserver.RegisterAPI(mux, store, a.registry.Previews(), eventService, a.cfg.Version, a.db, a.cfg.eventTypes(), authSettings, authMiddleware, a.listLimits(), updateStatus, ports, a.mcpSettings())

	updater.Register(mux, authMiddleware)
	kinds.Register(mux, a.db, a.cfg.Modules.IsEnabled, authMiddleware)
	related.Register(mux, a.db, authMiddleware)

	// Module API routes that need the same auth as the core API.
	a.registry.RegisterProtectedRoutes(mux, authMiddleware)

	if !a.cfg.Xdebug.Enabled {
		// The Xdebug page asks this first; with the module off it shows how to turn it on.
		mux.Handle("GET /api/xdebug", authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"enabled": false, "addr": a.cfg.Xdebug.Addr, "ide_addr": a.cfg.Xdebug.IDEAddr, "allow_eval": a.cfg.Xdebug.AllowEval,
				"mode": a.cfg.Xdebug.Mode, "allow_control": a.cfg.Xdebug.AllowControlOn(),
				"pause_on_first_line":  a.cfg.Xdebug.PauseOnFirstLine,
				"idle_timeout_seconds": idleSeconds(a.cfg.Xdebug.IdleTimeoutDur),
			})
		})))
	}

	if !a.cfg.Modules.IsEnabled("mcp-debug") {
		// The page asks this first; with the module off it says how to turn it on.
		mux.Handle("GET /api/mcp/status", authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		})))
	}

	if !a.cfg.Modules.IsEnabled("mqtt") {
		mux.Handle("GET /api/mqtt/status", authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		})))
	}

	// Register attachment API endpoints.
	httpserver.RegisterAttachmentAPI(mux, a.db, a.attachments, authMiddleware)

	// Wire RPC handler so Centrifugo RPC calls route to our HTTP handlers.
	a.hub.SetRPCHandler(ws.NewMuxRPCHandler(mux))

	// Provide project list for server-side WebSocket subscriptions.
	a.hub.SetProjectProvider(a.projectKeys)

	// Set metrics on hub.
	if a.metrics != nil {
		a.hub.SetMetrics(a.metrics)
	}

	// Register WebSocket endpoints (Centrifugo-compatible + simple).
	mux.HandleFunc("GET /connection/websocket", a.hub.HandleUpgrade)
	mux.HandleFunc("GET /ws", a.hub.HandleUpgrade)

	// Prepare frontend filesystem.
	// When FRONTEND_DIR is set, serve from disk (for development); otherwise use embedded build.
	var frontendFS fs.FS
	if dir := os.Getenv("FRONTEND_DIR"); dir != "" {
		slog.Info("serving frontend from disk", "dir", dir)
		frontendFS = os.DirFS(dir)
	} else {
		var err error
		frontendFS, err = fs.Sub(frontend.Dist, "dist")
		if err != nil {
			slog.Error("failed to load frontend", "err", err)
			return false
		}
	}

	configuredFrontend, err := frontend.WithEditorConfig(frontendFS, a.cfg.Editor)
	if err != nil {
		slog.Error("failed to configure frontend editor", "err", err)
		return false
	}
	frontendFS = configuredFrontend

	// Register ingestion pipeline + frontend fallback as catch-all.
	pipeline := httpserver.NewIngestionPipeline(a.registry.Handlers(), eventService, frontendFS)
	mux.Handle("/", pipeline)
	mux.Handle("GET /healthz", httpserver.HealthHandler(a.db, pipeline))

	if a.metrics != nil {
		a.registerMetrics(mux, authMiddleware, pipeline)
	}

	// MCP on the main port, and its own listener when asked for.
	a.registerMCP(ctx, mux, mcpSrv)
	if a.cfg.MCP.Listens() {
		switch a.cfg.MCP.Transport {
		case "http":
			go func() {
				if err := mcpserver.StartHTTP(ctx, a.cfg.MCP.Addr, a.cfg.MCP.AuthToken, a.cfg.Server.CORSOrigins, a.cfg.Server.AllowedHosts, mcpSrv); err != nil {
					slog.Error("MCP HTTP server error", "err", err)
				}
			}()
		default: // "socket"
			go func() {
				if err := mcpserver.StartListener(ctx, a.cfg.MCP.SocketPath, mcpSrv); err != nil {
					slog.Error("MCP listener error", "err", err)
				}
			}()
		}
	}

	// Bind the HTTP port before anything else serves: a busy port must stop
	// startup (like the TCP ports), not leave a process with no UI.
	httpLn, err := listenHTTP(a.cfg.HTTPAddr)
	if err != nil {
		slog.Error("failed to start HTTP server", "err", err)
		return false
	}

	// Start TCP servers.
	tcpManager := tcp.NewManager(a.registry.TCPServers(), a.metrics)
	if err := tcpManager.Start(ctx); err != nil {
		slog.Error("failed to start TCP servers", "err", err)
		return false
	}

	// Start WebSocket hub.
	go a.hub.Run(ctx)

	// Start HTTP server (with CORS and optional metrics middleware).
	handler := httpserver.WithAssets(mux, a.db, a.attachments, authMiddleware)
	if len(a.cfg.Server.CORSOrigins) > 0 {
		// "/mock/" is httpdumps.MockPrefix: mock OPTIONS rules answer preflights.
		handler = httpserver.CORSMiddleware(handler, a.cfg.Server.CORSOrigins, "/mock/")
	}
	// Pages of other sites and pages with Origin: null (sandboxed frames,
	// file://) reach ingestion only, never the UI API or the WebSocket.
	handler = httpserver.OriginGuard(handler, mux, a.cfg.Server.CORSOrigins, a.cfg.Server.AllowedHosts)
	if a.metrics != nil {
		handler = metrics.HTTPMiddleware(handler, a.metrics)
	}

	// OTLP/HTTP on its standard port, for SDKs with a default endpoint.
	var otlpSrv *http.Server
	if a.cfg.OTLP.HTTPAddr != "" && a.cfg.Modules.IsEnabled("sentry") {
		otlpSrv = serveOTLPHTTP(a.cfg.OTLP.HTTPAddr, handler)
	}

	// A taken port belongs to another program: the setup help must not offer
	// it. Before the main server starts, nothing reads ports yet.
	if tcpManager.Off("otlp-grpc") {
		delete(ports, "otlp_grpc")
	}
	if tcpManager.Off("mqtt") {
		delete(ports, "mqtt")
	}
	if tcpManager.Off("mqtt-tls") {
		delete(ports, "mqtt_tls")
	}
	if otlpSrv == nil {
		delete(ports, "otlp_http")
	}

	srv := &http.Server{Addr: a.cfg.HTTPAddr, Handler: handler, ReadHeaderTimeout: readHeaderTimeout}
	go func() {
		slog.Info("HTTP server started", "addr", a.cfg.HTTPAddr)
		a.logAddresses(httpLn.Addr(), selfupdate.InContainer())
		if err := srv.Serve(httpLn); err != http.ErrServerClosed {
			slog.Error("HTTP server error", "err", err)
		}
	}()

	// A start after a self-update is good once everything serves.
	selfupdate.Ready()

	<-ctx.Done()
	slog.Info("shutting down...")
	_ = srv.Shutdown(context.Background())
	if otlpSrv != nil {
		_ = otlpSrv.Shutdown(context.Background())
	}
	tcpManager.Wait()
	return true
}

// registerMetrics adds the metrics endpoints: the JSON for the UI behind auth
// and the Prometheus one, open to scrapers. With metrics.addr set the latter
// has its own server; else it shares /metrics with the UI page (page).
func (a *App) registerMetrics(mux *http.ServeMux, protect func(http.Handler) http.Handler, page http.Handler) {
	mux.Handle("GET /api/metrics", protect(metrics.HandleMetricsJSON()))

	if a.cfg.Metrics.Addr == "" {
		mux.Handle("GET /metrics", metrics.HandlePrometheus(page))
		return
	}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", promhttp.Handler())
	go func() {
		slog.Info("metrics server started", "addr", a.cfg.Metrics.Addr)
		metricsSrv := &http.Server{Addr: a.cfg.Metrics.Addr, Handler: metricsMux, ReadHeaderTimeout: readHeaderTimeout}
		if err := metricsSrv.ListenAndServe(); err != nil {
			slog.Error("metrics server error", "err", err)
		}
	}()
}

// wireEventService builds the app's only event service (ingestion -> store ->
// broadcast) and gives it to the modules that store events themselves. With
// metrics on, the store is instrumented, so HTTP and TCP events count alike.
// Call it before registry.Init, which collects the modules' TCP servers.
func (a *App) wireEventService() (event.Store, *httpserver.EventService) {
	store := a.store
	if a.metrics != nil {
		store = metrics.NewInstrumentedStore(a.store, a.metrics, a.db)
	}
	es := httpserver.NewEventService(store, a.hub, a.registry, a.metrics, a.db)
	a.registry.WireEventService(es)
	return store, es
}

// mcpSettings is what the UI is told about /mcp. With sign-in on, /mcp stays
// closed until a token is set.
func (a *App) mcpSettings() httpserver.MCPSettings {
	s := httpserver.MCPSettings{State: "on", Auth: "none", ReadOnly: a.cfg.MCP.ReadOnly}
	if a.cfg.MCP.AuthToken != "" {
		s.Auth = "token"
	}
	switch {
	case !a.cfg.MCP.On():
		s.State = "off"
	case a.cfg.Auth.Enabled && a.cfg.MCP.AuthToken == "":
		s.State = "token_required"
	}
	return s
}

// registerMCP puts MCP on /mcp of the main port. With MCP off the path is
// not taken: a request to it is an HTTP dump, like any other.
func (a *App) registerMCP(ctx context.Context, mux *http.ServeMux, server *sdkmcp.Server) {
	switch a.mcpSettings().State {
	case "on":
		mux.Handle("/mcp", mcpserver.Handler(ctx, a.cfg.MCP.AuthToken, a.cfg.Server.CORSOrigins, a.cfg.Server.AllowedHosts, server))
	case "token_required":
		mux.Handle("/mcp", mcpserver.ClosedHandler())
	}
}

// newMCPServer builds the MCP server with the modules' tools and starts the
// notices to clients subscribed to its resources.
func (a *App) newMCPServer(ctx context.Context, store event.Store, deleter mcpserver.EventDeleter) *sdkmcp.Server {
	var providers []mcpserver.ToolProvider
	for _, m := range a.registry.Modules() {
		if tp, ok := m.(mcpserver.ToolProvider); ok {
			providers = append(providers, tp)
		}
	}
	server := mcpserver.NewServer(a.db, store, deleter, providers...)
	if a.cfg.MCP.ReadOnly {
		mcpserver.MakeReadOnly(server)
	}
	watcher := mcpserver.NewWatcher(server)
	a.registry.Register(watcher)
	go watcher.Run(ctx)
	return server
}

// readHeaderTimeout bounds how long a client may take to send its request
// headers, so slow ones cannot hold connections open.
const readHeaderTimeout = 10 * time.Second

// projectKeys are the project keys for the WebSocket channels.
func (a *App) projectKeys() []string {
	rows, err := a.db.Query(`SELECT key FROM projects`)
	if err != nil {
		return []string{"default"}
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			slog.Error("failed to read a project key", "err", err)
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		keys = []string{"default"}
	}
	return keys
}

// listLimits turns the ui config section into list limits. An unreadable
// default_window must not take the service down: the window is dropped and the
// reason is logged.
func (a *App) listLimits() httpserver.ListLimits {
	lim := httpserver.ListLimits{
		DefaultLimit: derefInt(a.cfg.UI.DefaultLimit),
		MaxLimit:     derefInt(a.cfg.UI.MaxLimit),
	}

	switch w := strings.TrimSpace(a.cfg.UI.DefaultWindow); w {
	case "", "all", "0":
		lim.DefaultWindow = 0
	default:
		d, err := httpserver.ParseWindow(w)
		if err != nil || d <= 0 {
			slog.Warn("ui.default_window is not a duration, no time window applied", "value", w, "err", err)
			d = 0
		}
		lim.DefaultWindow = d
	}

	slog.Info("event list limits", "default_limit", lim.DefaultLimit,
		"max_limit", lim.MaxLimit, "default_window", lim.DefaultWindow)
	return lim
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// listenHTTP binds the HTTP address. The error names the address and how to
// change it, since a busy :8000 is the usual first-run problem.
func listenHTTP(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("http: listen on %s: %w (change it with -http-addr or HTTP_ADDR)", addr, err)
	}
	return ln, nil
}

// serveOTLPHTTP serves next on addr for the three standard OTLP/HTTP paths
// only: the UI and its API stay on the main port. It is optional: a taken port
// (an OpenTelemetry Collector or Jaeger on this machine) is logged, nil comes
// back and the rest runs.
func serveOTLPHTTP(addr string, next http.Handler) *http.Server {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Warn("optional server is off: it could not start", "name", "otlp-http", "addr", addr, "err", err)
		return nil
	}
	only := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// OPTIONS: the CORS preflight of browser SDKs.
		if r.Method == http.MethodPost || r.Method == http.MethodOptions {
			switch r.URL.Path {
			case "/v1/traces", "/v1/logs", "/v1/metrics":
				next.ServeHTTP(w, r)
				return
			}
		}
		http.NotFound(w, r)
	})
	srv := &http.Server{Handler: only, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		slog.Info("server started", "name", "otlp-http", "addr", addr)
		if err := srv.Serve(ln); err != http.ErrServerClosed {
			slog.Error("OTLP HTTP server error", "err", err)
		}
	}()
	return srv
}

// idleSeconds is xdebug idle_timeout_seconds as GET /api/xdebug shows it
// (0 = the guard is off).
func idleSeconds(d time.Duration) int {
	switch {
	case d < 0:
		return 0
	case d == 0:
		return 600
	}
	return int(d / time.Second)
}

// seedProjects registers the projects listed in the config file. It runs after
// the migrations; a failed insert is logged, not fatal.
func seedProjects(db *sql.DB, projects []ProjectDef) {
	for _, p := range projects {
		if _, err := db.Exec(`INSERT OR IGNORE INTO projects (key, name) VALUES (?, ?)`, p.Key, p.Name); err != nil {
			slog.Warn("failed to register project from config", "key", p.Key, "err", err)
		}
	}
}
