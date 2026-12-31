// Package mqtt shows what apps and an MQTT broker say to each other. Apps
// connect to Buggregator, which passes their bytes on to the broker as they are
// and keeps clients, links, packets, topics and messages.
package mqtt

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/storage"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Config is the section mqtt of buggregator.yaml.
type Config struct {
	Addr        string // where apps connect, "": nowhere
	Upstream    string // the broker: host, host:port or mqtt://host:port
	Project     string
	MaxMessages int // kept of one topic
}

// Module keeps the talks of apps with an MQTT broker. A message is no event of
// the feed.
type Module struct {
	module.BaseModule
	cfg   Config
	front *front // nil: the port stays closed
	why   string // it does, for the API; "": there is no upstream
	db    *sql.DB
	rec   *recorder
	queue *batch.Queue[frame]

	upstream    *upstream // nil: none
	live        *live
	broadcaster module.Broadcaster
}

var (
	_ module.Broadcasting             = (*Module)(nil)
	_ module.ProtectedRoutesRegistrar = (*Module)(nil)
)

// New creates the module. Without a broker to pass the talk on to, the port
// stays closed.
func New(cfg Config) *Module {
	if cfg.Project == "" {
		cfg.Project = "default"
	}
	if cfg.MaxMessages <= 0 {
		cfg.MaxMessages = 1000
	}
	m := &Module{cfg: cfg}
	m.live = &live{m: m}
	if strings.TrimSpace(cfg.Upstream) == "" {
		if cfg.Addr == "" {
			m.why = "off"
		}
		return m
	}
	addr, err := parseUpstream(cfg.Upstream)
	if err != nil { // without the address: a login may stand in it
		slog.Warn("mqtt.upstream cannot be used, the MQTT port stays closed", "err", err)
		m.why = "bad_upstream"
		return m
	}
	m.upstream = &upstream{addr: addr, changed: m.live.status}
	if cfg.Addr == "" {
		m.why = "off"
		return m
	}
	m.front = &front{addr: cfg.Addr, upstream: addr, record: m.record, reached: m.upstream.set}
	return m
}

// parseUpstream returns host and port of the broker. A login in the address is
// left out: each app signs in for itself.
func parseUpstream(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !strings.Contains(v, "://") {
		v = "mqtt://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("it must be host:port or mqtt://host:port")
	}
	if u.Scheme != "mqtt" && u.Scheme != "tcp" {
		return "", fmt.Errorf("%s:// is not supported, only mqtt://", u.Scheme)
	}
	port := u.Port()
	if port == "" {
		port = "1883"
	}
	return net.JoinHostPort(u.Hostname(), port), nil
}

func (m *Module) Name() string { return "MQTT" }
func (m *Module) Type() string { return "mqtt" }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("mqtt", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	m.rec = newRecorder(m.cfg.Project, m.cfg.MaxMessages)
	if err := m.rec.restore(context.Background(), db); err != nil {
		return fmt.Errorf("mqtt: %w", err)
	}
	m.queue = batch.New(10_000, 32<<20, 1000, 100*time.Millisecond, m.store)
	return nil
}

// TCPServers implements module.Module. A broker on the same machine may have
// the port already: Buggregator starts all the same.
func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.front == nil {
		return nil
	}
	return []tcp.ServerConfig{{Name: "mqtt", Address: m.cfg.Addr, Starter: m.front, Optional: true}}
}

// SetBroadcaster implements module.Broadcasting.
func (m *Module) SetBroadcaster(b module.Broadcaster) { m.broadcaster = b }

// Close writes what is still to be written.
func (m *Module) Close() {
	m.live.close()
	if m.queue != nil {
		m.queue.Close()
	}
}

// record never waits: a full queue drops the record of a message. The other
// packets are few and small, and what comes later needs them.
func (m *Module) record(f frame) {
	size, must := 256, true
	if p := f.packet; p != nil {
		size += int(min(p.Size, mqttwire.MaxHeld))
		must = p.Type != mqttwire.Publish && size < 64<<10
	}
	m.queue.Put(f, size, must)
}
