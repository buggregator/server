package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestWireEventService_TCPAndHTTPEventsCountInStoreMetrics: a Monolog event
// over TCP and an event of the HTTP pipeline's service both reach the
// instrumented store.
func TestWireEventService_TCPAndHTTPEventsCountInStoreMetrics(t *testing.T) {
	// NewCollector registers in the default registry: use a fresh one.
	oldReg := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	t.Cleanup(func() { prometheus.DefaultRegisterer = oldReg })
	collector := metrics.NewCollector()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	registry := module.NewRegistry()
	registry.Register(monolog.New("127.0.0.1:0"))
	a := New(Config{}, db, registry, ws.NewHub(), storage.NewSQLiteStore(db), nil, collector)

	// The start-up order of App.Run.
	store, es := a.wireEventService()
	if err := registry.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}

	servers := registry.TCPServers()
	if len(servers) != 1 {
		t.Fatalf("TCP servers = %d, want 1 (monolog)", len(servers))
	}
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		servers[0].Handler.HandleConnection(server)
	}()
	client.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(client, `{"message":"hi","level_name":"INFO","channel":"app"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	client.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("monolog handler did not finish")
	}

	if err := es.HandleIncoming(context.Background(), &event.Incoming{UUID: "http-1", Type: "sentry", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}

	for _, typ := range []string{"monolog", "sentry"} {
		if v := testutil.ToFloat64(collector.EventsStoredTotal.WithLabelValues(typ)); v != 1 {
			t.Errorf("events_stored_total{%s} = %v, want 1", typ, v)
		}
	}
}
