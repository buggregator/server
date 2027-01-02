// Package mqtt shows what apps and an MQTT broker say to each other. Apps
// connect to Buggregator, which passes their bytes on as they are, to the
// person's broker or to its own, and keeps clients, links, packets, topics and messages.
package mqtt

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/localca"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/storage"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Config is the section mqtt of buggregator.yaml.
type Config struct {
	Addr     string // where apps connect, "": nowhere
	Upstream string // the broker: host, host:port, mqtt://, ws:// or wss://; "": Buggregator is
	// UpstreamCA is a file with the only CA to trust at mqtts:// and wss://, "":
	// those of the system. UpstreamInsecure: trust any certificate.
	UpstreamCA       string
	UpstreamInsecure bool
	TLSAddr          string         // where apps connect over TLS while Addr is open, "": nowhere
	CA               *localca.Store // that signs the certificate for them
	ServeCA          bool           // over the API: the HTTP proxy does not

	Username    string // what apps must give to Buggregator as the broker, "": any name; it signs in with it itself
	Password    string
	Publish     bool // messages may be sent over the API
	Project     string
	MaxMessages int // kept of one topic
	MaxSizeMB   int // of messages and packets together, 0: any size
}

// Module keeps the talks of apps with an MQTT broker. A message is no event of
// the feed, a client has a card there: see feed.go.
type Module struct {
	module.BaseModule
	cfg    Config
	front  *front // nil: the port stays closed
	why    string // it does, for the API
	hosts  *localca.Hosts
	db     *sql.DB
	rec    *recorder
	queue  *batch.Queue[frame]
	goesOn atomic.Bool // the next slice to delete is on its way
	looks  atomic.Bool // a look for messages without an answer is

	arrivals arrivals
	mark     string          // of the database, for a cursor
	stopped  context.Context // done: who waits is to go

	upstream    *upstream // nil: Buggregator is the broker, or there is none
	live        *live
	feed        *feed
	sender      *sender
	filling     sync.Mutex // a new chart from the kept messages
	broadcaster module.Broadcaster
}

var (
	_ module.AgePruner                = (*Module)(nil)
	_ module.Broadcasting             = (*Module)(nil)
	_ module.ContextUser              = (*Module)(nil)
	_ module.EventServiceAware        = (*Module)(nil)
	_ module.ProtectedRoutesRegistrar = (*Module)(nil)
)

// New creates the module. Without an upstream Buggregator is the broker. With
// one that cannot be used the port stays closed: an app must not end up at
// another broker than the one meant.
func New(cfg Config) *Module {
	if cfg.Project == "" {
		cfg.Project = "default"
	}
	if cfg.MaxMessages <= 0 {
		cfg.MaxMessages = 1000
	}
	if cfg.CA == nil {
		cfg.CA = localca.New("")
	}
	m := &Module{cfg: cfg, hosts: localca.NewHosts(cfg.CA), stopped: context.Background()}
	m.live = &live{m: m}
	m.sender = newSender(m)
	m.feed = &feed{m: m, quiet: cardQuiet, waiting: map[string]waitingCard{}, told: map[string]toldCard{}}
	if strings.TrimSpace(cfg.Upstream) == "" {
		if cfg.Addr == "" {
			m.why = "off"
			return m
		}
		m.front = &front{addr: cfg.Addr, username: cfg.Username, password: cfg.Password, record: m.record}
		return m
	}
	addr, err := mqttwire.Upstream(cfg.Upstream)
	if err != nil { // without the address: a login may stand in it
		slog.Warn("mqtt.upstream cannot be used, the MQTT port stays closed", "err", err)
		m.why = "bad_upstream"
		return m
	}
	to := &remote{Address: addr}
	if addr.TLS {
		to.tls, err = trust(cfg.UpstreamCA, cfg.UpstreamInsecure)
	} else if cfg.UpstreamCA != "" {
		slog.Warn("mqtt.upstream_ca has no effect: the link to the broker is without TLS; use mqtts:// or wss:// in mqtt.upstream")
	}
	m.upstream = &upstream{to: *to, changed: m.live.status}
	if cfg.Addr == "" {
		m.why = "off"
		return m
	}
	m.front = &front{addr: cfg.Addr, upstream: to, broken: err, record: m.record, reached: m.upstream.set}
	return m
}

func (m *Module) Name() string { return "MQTT" }
func (m *Module) Type() string { return "mqtt" }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("mqtt", migrations, "migrations")
}

func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	m.rec = newRecorder(m.cfg.Project, m.cfg.MaxMessages)
	m.rec.caps.bytes = int64(m.cfg.MaxSizeMB) << 20
	m.rec.broker, m.rec.settled = m.upstream == nil, time.Now().Add(settleTime)
	if err := m.rec.restore(context.Background(), db); err != nil {
		return fmt.Errorf("mqtt: %w", err)
	}
	if err := db.QueryRow(`SELECT mark FROM mqtt_total`).Scan(&m.mark); err != nil {
		return fmt.Errorf("mqtt: %w", err)
	}
	for _, c := range m.rec.clients {
		if c.source == sourcePage { // one name for all runs, not a new client each time
			m.sender.name = c.name
		}
	}
	m.arrivals.id = m.rec.lastMessage
	m.queue = batch.New(10_000, 32<<20, 1000, 100*time.Millisecond, m.store)
	m.goOn()
	return nil
}

// TCPServers implements module.Module. A broker on the same machine may have
// the port already: Buggregator starts all the same.
func (m *Module) TCPServers() []tcp.ServerConfig {
	if m.front == nil {
		if m.cfg.TLSAddr != "" {
			slog.Warn("mqtt over TLS: the port stays closed, as the one without TLS (mqtt.addr) is not open", "why", m.why)
		}
		return nil
	}
	list := []tcp.ServerConfig{{Name: "mqtt", Address: m.cfg.Addr, Starter: m.front, Optional: true}}
	if m.cfg.TLSAddr != "" {
		list = append(list, tcp.ServerConfig{Name: "mqtt-tls", Address: m.cfg.TLSAddr, Starter: overTLS{m.front, m.cfg.TLSAddr, m.hosts}, Optional: true})
	}
	return list
}

// UntilContext implements module.ContextUser.
func (m *Module) UntilContext(ctx context.Context) { m.stopped = ctx }

// SetBroadcaster implements module.Broadcasting.
func (m *Module) SetBroadcaster(b module.Broadcaster) { m.broadcaster = b }

// Close writes what is still to be written.
func (m *Module) Close() {
	m.live.close()
	m.feed.close()
	if m.queue != nil {
		m.queue.Close()
	}
}

// record never waits: a full queue drops the record of a message. The other
// packets are few and small, and what comes later needs them.
func (m *Module) record(f frame) bool {
	size, must := 256, true
	if p := f.packet; p != nil {
		size += int(min(p.Size, mqttwire.MaxHeld))
		must = p.Type != mqttwire.Publish && size < 64<<10 || f.sending != nil
	}
	return m.queue.Put(f, size, must)
}
