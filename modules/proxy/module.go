package proxy

import (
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
}

type EventStorer = module.EventStorer

var _ module.EventServiceAware = (*Module)(nil)

func New(addr string) *Module {
	return &Module{addr: addr}
}

func (m *Module) SetEventService(es EventStorer) {
	m.eventService = es
}

func (m *Module) Name() string { return "HTTP Proxy" }
func (m *Module) Type() string { return "http-dump" }

func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.eventService == nil {
		return nil
	}
	srv := newProxyServer(m.addr, m.eventService)
	srv.observer = m.observer
	return []tcp.ServerConfig{
		{
			Name:    "http-proxy",
			Address: m.addr,
			Starter: srv,
		},
	}
}
