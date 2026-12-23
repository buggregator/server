package proxy

import (
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/tcp"
)

// Module implements an HTTP forward proxy that captures request/response pairs
// and stores them as "http-dump" events with an additional response and proxy flag.
type Module struct {
	module.BaseModule
	addr         string
	eventService EventStorer
	observer     Observer
	ca           *caStore
	rules        Interceptor
}

type EventStorer = module.EventStorer

var _ module.EventServiceAware = (*Module)(nil)

func New(addr string) *Module {
	return &Module{addr: addr, ca: &caStore{}}
}

// SetCADir keeps the proxy's CA in dir, so clients trust it once. "" (the
// default) makes a new CA on every start.
func (m *Module) SetCADir(dir string) { m.ca = &caStore{dir: dir} }

// SetInterceptor sets the rules asked before a request goes upstream.
func (m *Module) SetInterceptor(i Interceptor) { m.rules = i }

func (m *Module) SetEventService(es EventStorer) {
	m.eventService = es
}

func (m *Module) Name() string { return "HTTP Proxy" }
func (m *Module) Type() string { return "http-dump" }

// RegisterRoutes serves the CA certificate. It is public, like any CA's
// certificate: containers and scripts fetch it with plain curl. The key never
// leaves the server.
func (m *Module) RegisterRoutes(mux *http.ServeMux, _ event.Store) {
	mux.HandleFunc("GET /api/proxy/ca.crt", func(w http.ResponseWriter, _ *http.Request) {
		ca, err := m.ca.get()
		if err != nil {
			http.Error(w, "the proxy has no CA certificate", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="buggregator-proxy-ca.crt"`)
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(certPEM(ca))
	})
}

func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.eventService == nil {
		return nil
	}
	srv := newProxyServer(m.addr, m.eventService)
	srv.observer = m.observer
	srv.caStore = m.ca
	srv.rules = m.rules
	return []tcp.ServerConfig{
		{
			Name:    "http-proxy",
			Address: m.addr,
			Starter: srv,
		},
	}
}
