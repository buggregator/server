package proxy

import (
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/localca"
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
	ca           *localca.Store
	rules        Interceptor
}

type EventStorer = module.EventStorer

var _ module.EventServiceAware = (*Module)(nil)

func New(addr string) *Module {
	return &Module{addr: addr, ca: localca.New("")}
}

// SetCA sets the CA that clients of the proxy trust. Without it there is a new
// one on every start.
func (m *Module) SetCA(ca *localca.Store) { m.ca = ca }

// SetInterceptor sets the rules asked before a request goes upstream.
func (m *Module) SetInterceptor(i Interceptor) { m.rules = i }

func (m *Module) SetEventService(es EventStorer) {
	m.eventService = es
}

func (m *Module) Name() string { return "HTTP Proxy" }
func (m *Module) Type() string { return "http-dump" }

// RegisterRoutes serves the CA certificate.
func (m *Module) RegisterRoutes(mux *http.ServeMux, _ event.Store) {
	mux.Handle("GET /api/proxy/ca.crt", m.ca)
}

func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.eventService == nil {
		return nil
	}
	srv := newProxyServer(m.addr, m.eventService)
	srv.observer = m.observer
	srv.ca, srv.hosts = m.ca, localca.NewHosts(m.ca)
	srv.rules = m.rules
	return []tcp.ServerConfig{
		{
			Name:    "http-proxy",
			Address: m.addr,
			Starter: srv,
		},
	}
}
