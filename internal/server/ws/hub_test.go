package ws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"nhooyr.io/websocket"
)

func TestHandleConnect_ServerChannels(t *testing.T) {
	h := NewHub()
	h.SetProjectProvider(func() []string { return []string{"default"} })
	h.AddServerChannel("xdebug")
	reply := h.handleConnect(1)
	for _, ch := range []string{"events.project.default", "xdebug"} {
		if _, ok := reply.Connect.Subs[ch]; !ok {
			t.Errorf("missing server-side subscription %q: %v", ch, reply.Connect.Subs)
		}
	}
}

// wsClient is a bare Centrifugo JSON-protocol client over a real socket.
type wsClient struct {
	t    *testing.T
	conn *websocket.Conn
}

func dialHub(t *testing.T, h *Hub) *wsClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(h.HandleUpgrade))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(websocket.StatusNormalClosure, "") })
	return &wsClient{t: t, conn: conn}
}

func (c *wsClient) send(v string) {
	c.t.Helper()
	if err := c.conn.Write(context.Background(), websocket.MessageText, []byte(v)); err != nil {
		c.t.Fatal(err)
	}
}

// next reads one frame within a second; nil when none came.
func (c *wsClient) next() map[string]any {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, data, err := c.conn.Read(ctx)
	if err != nil {
		return nil
	}
	var m map[string]any
	json.Unmarshal(data, &m)
	return m
}

// pushOf is the "push" object of a frame, empty when there is none.
func pushOf(m map[string]any) map[string]any {
	p, _ := m["push"].(map[string]any)
	if p == nil {
		return map[string]any{}
	}
	return p
}

// waitClients waits until the hub has n clients registered.
func waitClients(t *testing.T, h *Hub, n int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		h.mu.RLock()
		got := len(h.clients)
		h.mu.RUnlock()
		if got == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("hub has no %d clients", n)
}

// A page that connected before a project existed gets that project's live
// events: the first publication on a new channel comes after a server-side
// subscribe push for it, once per client.
func TestHub_NewProjectReachesConnectedClient(t *testing.T) {
	h := NewHub()
	h.SetProjectProvider(func() []string { return []string{"default"} })
	c := dialHub(t, h)
	waitClients(t, h, 1)

	c.send(`{"id":1,"connect":{}}`)
	reply := c.next()
	subs, _ := reply["connect"].(map[string]any)["subs"].(map[string]any)
	if _, ok := subs["events.project.default"]; !ok || len(subs) != 1 {
		t.Fatalf("connect subs = %v", subs)
	}

	// A known channel: just the publication.
	h.Broadcast("events.project.default", "event.received", map[string]any{"n": 1})
	if m := c.next(); pushOf(m)["pub"] == nil {
		t.Fatalf("default: %v, want a publication", m)
	}

	// A project created after connect: subscribe push, then the publication.
	h.Broadcast("events.project.shop", "event.received", map[string]any{"n": 2})
	first, second := c.next(), c.next()
	if p := pushOf(first); p["channel"] != "events.project.shop" || p["subscribe"] == nil {
		t.Errorf("first frame = %v, want subscribe push for events.project.shop", first)
	}
	if p := pushOf(second); p["channel"] != "events.project.shop" || p["pub"] == nil {
		t.Errorf("second frame = %v, want the shop publication", second)
	}

	// Once subscribed, no second subscribe push.
	h.Broadcast("events.project.shop", "event.received", map[string]any{"n": 3})
	if m := c.next(); pushOf(m)["subscribe"] != nil {
		t.Errorf("repeated subscribe push: %v", m)
	}
	if m := c.next(); m != nil {
		t.Errorf("extra frame: %v", m)
	}
}

// Before its connect reply a client gets no subscribe push: the connect reply
// will carry the channels.
func TestHub_NoSubscribePushBeforeConnect(t *testing.T) {
	h := NewHub()
	c := dialHub(t, h)
	waitClients(t, h, 1)

	h.Broadcast("events.project.shop", "event.received", nil)
	if m := c.next(); m == nil || pushOf(m)["subscribe"] != nil {
		t.Errorf("frame before connect = %v, want only the publication", m)
	}
}

// stubRPC answers every call with its method and uri, or with an error.
type stubRPC struct{ err error }

func (s stubRPC) HandleRPC(method, uri string, _ json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`"` + method + " " + uri + `"`), s.err
}

func TestHub_Commands(t *testing.T) {
	const rpc = `{"id":7,"rpc":{"method":"get:api/events"}}`
	for _, tc := range []struct {
		name    string
		handler RPCHandler
		send    string
		want    string
	}{
		{"subscribe", nil, `{"id":7,"subscribe":{"channel":"events.project.default"}}`, `{"id":7,"subscribe":{}}`},
		{"rpc", stubRPC{}, rpc, `{"id":7,"rpc":{"data":"GET api/events"}}`},
		{"rpc fails", stubRPC{errors.New("boom")}, rpc, `{"error":{"code":100,"message":"boom"},"id":7}`},
		{"rpc not supported", nil, rpc, `{"error":{"code":100,"message":"RPC not supported"},"id":7}`},
		{"rpc without a method", stubRPC{}, `{"id":7,"rpc":{"method":"events"}}`, `{"error":{"code":102,"message":"invalid RPC method format"},"id":7}`},
		{"a broken line does not lose the next", nil, "{broken\n" + `{"id":7,"subscribe":{"channel":"x"}}`, `{"id":7,"subscribe":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHub()
			if tc.handler != nil {
				h.SetRPCHandler(tc.handler)
			}
			c := dialHub(t, h)
			c.send(tc.send)
			if got := toJSON(c.next()); got != tc.want {
				t.Errorf("reply = %s, want %s", got, tc.want)
			}
		})
	}
}

// A closed page leaves the hub and the gauge; a shutdown closes the rest.
func TestHub_DisconnectAndShutdown(t *testing.T) {
	// Not NewCollector: it registers globally, so only once per process.
	m := &metrics.Collector{
		WSConnectionsActive: prometheus.NewGauge(prometheus.GaugeOpts{Name: "active"}),
		WSMessagesSentTotal: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sent"}, []string{"channel"}),
	}
	h := NewHub()
	h.SetMetrics(m)
	active := func() float64 { return testutil.ToFloat64(m.WSConnectionsActive) }
	gone, stays := dialHub(t, h), dialHub(t, h)
	waitClients(t, h, 2)

	gone.conn.Close(websocket.StatusNormalClosure, "")
	waitClients(t, h, 1)
	h.Broadcast("events.project.default", "event.received", nil)
	if m := stays.next(); pushOf(m)["pub"] == nil {
		t.Fatalf("the open client got %v, want a publication", m)
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { h.Run(ctx); close(stopped) }()
	cancel()
	if code := stays.closedWith(); code != websocket.StatusGoingAway {
		t.Errorf("close on shutdown = %v, want %v", code, websocket.StatusGoingAway)
	}
	<-stopped
	waitClients(t, h, 0)
	for i := 0; i < 100 && active() != 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n := active(); n != 0 {
		t.Errorf("active connections = %v, want 0", n)
	}
}
