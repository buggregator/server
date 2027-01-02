package mqtt

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// site is the main port of a stand.
func (s *stand) site() *httptest.Server {
	mux := http.NewServeMux()
	s.m.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the page") })
	srv := httptest.NewServer(mux)
	s.t.Cleanup(srv.Close)
	return srv
}

func dialPage(t *testing.T, url string, subprotocols ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: subprotocols})
	if err == nil {
		t.Cleanup(func() { _ = ws.CloseNow() })
	}
	return ws, resp, err
}

// page is an app that signs in over WebSocket, one byte in a message.
func page(t *testing.T, url string, v int, name string) (*app, *websocket.Conn) {
	t.Helper()
	ws, _, err := dialPage(t, url, "mqtt")
	if err != nil {
		t.Fatal(err)
	}
	if ws.Subprotocol() != "mqtt" {
		t.Errorf("the subprotocol is %q", ws.Subprotocol())
	}
	a := &app{t: t, c: websocket.NetConn(context.Background(), ws, websocket.MessageBinary), v: v}
	link := &mqttwire.Link{}
	hello := connectBytes(v, name, options{})
	_, _ = link.Reader(mqttwire.Up, bytes.NewReader(hello)).Next()
	a.r = link.Reader(mqttwire.Down, io.TeeReader(a.c, &a.in))
	for i := range hello {
		a.send(hello[i : i+1])
	}
	a.want(mqttwire.Connack)
	return a, ws
}

func TestWebSocket_Page(t *testing.T) {
	s := runStand(t, openDB(t), nil, New(Config{Addr: "127.0.0.1:0"}))
	site := s.site()
	shop := s.app(5, "shop", options{})
	shop.subscribe("from/page")

	a, ws := page(t, site.URL+wsPath, 5, "page")
	a.subscribe("big")
	a.publish("from/page", "hello", 2)
	if p := shop.want(mqttwire.Publish); string(p.Content) != "hello" {
		t.Errorf("the other app got %q", p.Content)
	}
	big := strings.Repeat("x", 300_000)
	shop.publish("big", big, 1)
	if p := a.want(mqttwire.Publish); p.Size < 300_000 {
		t.Errorf("the page got %d bytes", p.Size)
	}
	s.until([]string{"page ws page ws 1", "shop tcp shop tcp 1"}, `SELECT c.name, c.transport, c.name, l.transport, c.online FROM mqtt_clients c JOIN mqtt_links l ON l.client_id = c.id ORDER BY c.name`)

	// close() of a page gives no code.
	a.send([]byte{0xe0, 0})
	_ = ws.Close(websocket.StatusNoStatusRcvd, "")
	s.until([]string{"app 0"}, `SELECT l.ended_by, c.breaks FROM mqtt_links l JOIN mqtt_clients c ON c.id = l.client_id WHERE c.name = 'page'`)
	s.stop()
	if c := s.restored().clients["page"]; c == nil || !c.ws {
		t.Errorf("after a restart it is %+v", c)
	}
}

// restored is the recorder of a new start.
func (s *stand) restored() *recorder {
	s.t.Helper()
	r := newRecorder("default", 1000)
	if err := r.restore(s.t.Context(), s.db); err != nil {
		s.t.Fatal(err)
	}
	return r
}

// The broker ends a link: the page gets what was said before, and a goodbye.
func TestWebSocket_Refused(t *testing.T) {
	s := runStand(t, openDB(t), nil, New(Config{Addr: "127.0.0.1:0", Username: "me", Password: "pw"}))
	ws, _, err := dialPage(t, s.site().URL+wsPath, "mqttv3.1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageBinary, connectBytes(4, "page", options{})); err != nil {
		t.Fatal(err)
	}
	if _, got, err := ws.Read(ctx); err != nil || !bytes.Equal(got, []byte{0x20, 2, 0, 4}) && !bytes.Equal(got, []byte{0x20, 2, 0, 5}) {
		t.Errorf("%x, %v", got, err)
	}
	if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Errorf("the end is %v", err)
	}
}

func TestWebSocket_OnlyMQTT(t *testing.T) {
	s := runStand(t, openDB(t), nil, New(Config{Addr: "127.0.0.1:0"}))
	site := s.site()
	resp, err := http.Get(site.URL + wsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); string(body) != "the page" {
		t.Errorf("without an upgrade it is %q", body)
	}
	if _, resp, err := dialPage(t, site.URL+wsPath, "chat"); err == nil || resp.StatusCode != 200 {
		t.Errorf("another subprotocol: %v, %v", resp, err)
	}

	// The port is for this machine only, and so is this way.
	r := httptest.NewRequest("GET", wsPath, nil)
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Protocol", "mqttv3.1, mqtt")
	r.RemoteAddr = "192.0.2.7:5000"
	w := httptest.NewRecorder()
	site.Config.Handler.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("from another machine: %d", w.Code)
	}
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Forwarded-For", "192.0.2.7")
	w = httptest.NewRecorder()
	site.Config.Handler.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Errorf("from another machine through a reverse proxy: %d", w.Code)
	}
	_ = s.m.front.Stop()
	if _, resp, err := dialPage(t, site.URL+wsPath, "mqtt"); err == nil || resp.StatusCode != 503 {
		t.Errorf("after the stop: %v, %v", resp, err)
	}
}

func TestWebSocket_Stop(t *testing.T) {
	s := newStand(t)
	a, _ := page(t, s.site().URL+wsPath, 4, "page")
	stopped := make(chan struct{})
	go func() { _ = s.m.front.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("an open WebSocket holds up the stop")
	}
	if _, err := a.r.Next(); err == nil {
		t.Error("the page is still connected")
	}
	s.until([]string{"buggregator"}, `SELECT ended_by FROM mqtt_links`)
}

// wsBroker gives the broker of the tests a WebSocket at /ws?key=s3cret.
func wsBroker(t *testing.T, b *broker) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" || r.URL.RawQuery != "key=s3cret" || r.Header.Get("Authorization") != "" {
			http.NotFound(w, r)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"mqtt"}})
		if err != nil {
			t.Error(err)
			return
		}
		app := overWebSocket(ws)
		defer app.Close()
		to, err := net.Dial("tcp", b.ln.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer to.Close()
		go func() { _, _ = io.Copy(to, app); closeWrite(to) }()
		_, _ = io.Copy(app, to)
		closeWrite(app)
	})
}

func (s *stand) brokerState() (state, text string) {
	s.m.upstream.check(s.t.Context())
	got := s.m.upstream.json().(map[string]any)
	state, _ = got["state"].(string)
	text, _ = got["error"].(string)
	return state, text
}

func TestWebSocket_Upstream(t *testing.T) {
	b := newBroker(t)
	srv := httptest.NewServer(wsBroker(t, b))
	t.Cleanup(srv.Close)
	address := strings.Replace(srv.URL, "http://", "ws://me:pw@", 1)
	s := startStand(t, openDB(t), b, address+"/ws?key=s3cret")
	if state, text := s.brokerState(); state != "answers" {
		t.Errorf("the broker is %s: %s", state, text)
	}
	if got := s.m.upstream.json().(map[string]any); got["address"] != srv.Listener.Addr().String() || got["transport"] != "ws" || got["tls"] != false {
		t.Errorf("the status is %v", got)
	}
	a := s.app(5, "shop", options{user: "u", password: "hunter2"})
	a.subscribe("x")
	a.publish("x", strings.Repeat("y", 200_000), 1)
	a.bye()
	s.until([]string{"app tcp"}, `SELECT ended_by, transport FROM mqtt_links WHERE ended_at IS NOT NULL`)
	b.mu.Lock()
	got := b.got["shop"].Bytes()
	b.mu.Unlock()
	if !bytes.Equal(got, a.out.Bytes()) {
		t.Errorf("the broker got %d bytes of %d", len(got), a.out.Len())
	}

	s = startStand(t, openDB(t), nil, address+"/other?key=s3cret")
	if state, text := s.brokerState(); state != "no_websocket" || !strings.Contains(text, "404") {
		t.Errorf("another path is %s: %s", state, text)
	}
	own := runStand(t, openDB(t), nil, New(Config{Addr: "127.0.0.1:0"}))
	s = startStand(t, openDB(t), nil, "ws://"+own.addr)
	if state, text := s.brokerState(); state != "no_websocket" {
		t.Errorf("the port of plain MQTT is %s: %s", state, text)
	}
	srv.Close()
	s = startStand(t, openDB(t), nil, address+"/ws?key=s3cret")
	if state, text := s.brokerState(); state != "refused" || strings.Contains(text, "s3cret") {
		t.Errorf("without a server it is %s: %s", state, text)
	}
}

func TestWebSocket_UpstreamTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	srv.Config.ErrorLog = nil
	s := startStand(t, openDB(t), nil, strings.Replace(srv.URL, "https", "wss", 1))
	if state, text := s.brokerState(); state != "tls_failed" {
		t.Errorf("a certificate nobody knows is %s: %s", state, text)
	}
}

// An upstream that leads back to our own /mqtt must not go round in circles.
func TestWebSocket_Loop(t *testing.T) {
	var to http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { to.ServeHTTP(w, r) }))
	t.Cleanup(srv.Close)
	s := startStand(t, openDB(t), nil, strings.Replace(srv.URL, "http", "ws", 1))
	to = s.site().Config.Handler
	if state, text := s.brokerState(); state != "no_websocket" || !strings.Contains(text, "Buggregator itself") {
		t.Errorf("it is %s: %s", state, text)
	}
}
