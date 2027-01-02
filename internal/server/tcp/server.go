package tcp

import (
	"context"
	"log/slog"
	"net"
	"sync"

	"github.com/buggregator/server/v2/internal/metrics"
)

// ConnectionHandler handles a single TCP connection.
type ConnectionHandler interface {
	HandleConnection(conn net.Conn)
}

// Starter is an alternative to ConnectionHandler for servers that
// manage their own listener (e.g., go-smtp).
type Starter interface {
	Start(ctx context.Context) error
	Stop() error
}

// ServerConfig describes a TCP server a module needs.
// Provide either Handler (for generic TCP) or Starter (for self-managed servers).
type ServerConfig struct {
	Name    string
	Address string
	Handler ConnectionHandler // For generic TCP accept loop.
	Starter Starter           // For self-managed servers (SMTP, etc.).
	// Optional: a Starter that cannot start (its port is taken) is logged and
	// left off instead of stopping the whole server.
	Optional bool
}

// Manager starts and stops TCP servers.
type Manager struct {
	servers  []ServerConfig
	starters []Starter
	off      map[string]bool // optional servers that could not start, by name
	wg       sync.WaitGroup
	metrics  *metrics.Collector
}

func NewManager(servers []ServerConfig, m *metrics.Collector) *Manager {
	return &Manager{servers: servers, metrics: m}
}

// Start begins listening on all configured TCP servers.
func (m *Manager) Start(ctx context.Context) error {
	for _, sc := range m.servers {
		if sc.Starter != nil {
			if err := sc.Starter.Start(ctx); err != nil {
				if sc.Optional {
					slog.Warn("optional server is off: it could not start", "name", sc.Name, "addr", sc.Address, "err", err)
					if m.off == nil {
						m.off = map[string]bool{}
					}
					m.off[sc.Name] = true
					continue
				}
				return err
			}
			m.starters = append(m.starters, sc.Starter)
			slog.Info("server started", "name", sc.Name, "addr", sc.Address)
			continue
		}

		ln, err := net.Listen("tcp", sc.Address)
		if err != nil {
			return err
		}
		slog.Info("TCP server started", "name", sc.Name, "addr", sc.Address)

		m.wg.Add(1)
		go m.acceptLoop(ctx, ln, sc)
	}
	return nil
}

func (m *Manager) acceptLoop(ctx context.Context, ln net.Listener, sc ServerConfig) {
	defer m.wg.Done()

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		<-ctx.Done()
		ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				// Accept fails before the port is free: Wait waits for that too.
				<-closed
				return
			default:
				slog.Error("TCP accept error", "name", sc.Name, "err", err)
				continue
			}
		}
		if m.metrics != nil {
			m.metrics.TCPConnectionsActive.WithLabelValues(sc.Name).Inc()
		}
		go func(c net.Conn) {
			defer func() {
				if m.metrics != nil {
					m.metrics.TCPConnectionsActive.WithLabelValues(sc.Name).Dec()
				}
			}()
			sc.Handler.HandleConnection(c)
		}(conn)
	}
}

// Off reports whether an optional server could not start. Call it after Start.
func (m *Manager) Off(name string) bool { return m.off[name] }

// Wait blocks until all accept loops exit and stops starters.
func (m *Manager) Wait() {
	for _, s := range m.starters {
		_ = s.Stop()
	}
	m.wg.Wait()
}
