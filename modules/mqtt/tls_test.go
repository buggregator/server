package mqtt

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/localca"
	"github.com/buggregator/server/v2/internal/mqttwire"
	"github.com/buggregator/server/v2/internal/testport"
)

// startTLS opens the second port of the stand, as the manager of ports does.
func (s *stand) startTLS() (addr string, err error) {
	servers := s.m.TCPServers()
	if len(servers) != 2 {
		s.t.Fatalf("%d servers", len(servers))
	}
	err = servers[1].Starter.Start(s.t.Context())
	s.m.front.mu.Lock()
	defer s.m.front.mu.Unlock()
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.m.front.tls.port)), err
}

func trusting(t *testing.T, ca *localca.Store) *x509.CertPool {
	t.Helper()
	w := httptest.NewRecorder()
	ca.ServeHTTP(w, httptest.NewRequest("GET", "/api/proxy/ca.crt", nil))
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(w.Body.Bytes()) || strings.Contains(w.Body.String(), "PRIVATE") {
		t.Fatalf("the certificate is %q", w.Body)
	}
	return pool
}

func TestTLS_App(t *testing.T) {
	ca := localca.New(t.TempDir())
	m := New(Config{Addr: "127.0.0.1:0", TLSAddr: "127.0.0.1:0", CA: ca})
	s := runStand(t, openDB(t), nil, m)
	addr, err := s.startTLS()
	if err != nil {
		t.Fatal(err)
	}
	pool := trusting(t, ca)
	// By a name, and by the address, which a client does not say. In Docker the
	// address the app knows is not that of the container.
	for name, client := range map[string]string{"broker.test": "named", "127.0.0.1": "numbered", "localhost": "local"} {
		c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, ServerName: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		link := &mqttwire.Link{}
		hello := connectBytes(5, client, options{})
		_, _ = link.Reader(mqttwire.Up, bytes.NewReader(hello)).Next()
		a := &app{t: t, c: c, v: 5, r: link.Reader(mqttwire.Down, c)}
		a.send(hello)
		a.want(mqttwire.Connack)
		a.subscribe("t")
		a.publish("t", strings.Repeat("x", 100_000), 0)
		a.want(mqttwire.Publish)
		a.bye()
	}
	s.app(4, "plain", options{}).bye()
	s.until([]string{"local 1 1 app 0", "named 1 1 app 0", "numbered 1 1 app 0", "plain 0 0 app 0"},
		`SELECT c.name, c.tls, l.tls, l.ended_by, c.breaks FROM mqtt_clients c JOIN mqtt_links l ON l.client_id = c.id ORDER BY c.name`)

	// Who does not trust us gets nowhere and leaves no trace, like a check of the port.
	if _, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "broker.test", RootCAs: x509.NewCertPool()}); err == nil {
		t.Error("a certificate nobody trusts was taken")
	}
	s.until([]string{"4"}, `SELECT COUNT(*) FROM mqtt_links`)

	v := s.api("GET", "status", 200)
	_, port, _ := net.SplitHostPort(addr)
	is(t, v, port, "address", "tls_port")
	is(t, v, "null", "address", "tls_why_not")
	is(t, v, "false", "open_to_network")
	is(t, at(s.api("GET", "clients/"+s.id("named"), 200), "client"), "true", "tls")
	s.stop()
	if c := s.restored().clients["named"]; c == nil || !c.tls {
		t.Errorf("after a restart it is %+v", c)
	}
}

func TestTLS_Stop(t *testing.T) {
	m := New(Config{Addr: "127.0.0.1:0", TLSAddr: "127.0.0.1:0"})
	s := runStand(t, openDB(t), nil, m)
	addr, err := s.startTLS()
	if err != nil {
		t.Fatal(err)
	}
	half, err := net.Dial("tcp", addr) // says nothing, not even hello
	if err != nil {
		t.Fatal(err)
	}
	defer half.Close()
	c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: trusting(t, m.cfg.CA)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	stopped := make(chan struct{})
	go func() { _ = s.m.front.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(8 * time.Second):
		t.Fatal("open connections hold up the stop")
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		c.Close()
		t.Error("the port is still open")
	}
}

func TestTLS_NoPort(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	s := runStand(t, openDB(t), nil, New(Config{Addr: "127.0.0.1:0", TLSAddr: taken.Addr().String()}))
	if _, err := s.startTLS(); err == nil || !strings.Contains(err.Error(), "MQTT_TLS_ADDR") {
		t.Errorf("a taken port: %v", err)
	}
	v := s.api("GET", "status", 200)
	is(t, v, "null", "address", "tls_port")
	is(t, v, `"port_taken"`, "address", "tls_why_not")
	s.app(4, "a", options{}).publish("t", "1", 1) // the other port goes on

	m := New(Config{Addr: taken.Addr().String(), TLSAddr: "127.0.0.1:0"})
	if err := m.TCPServers()[1].Starter.Start(t.Context()); err == nil || m.front.tls.whyNot != "no_mqtt_port" {
		t.Errorf("without the other port: %v, %q", err, m.front.tls.whyNot)
	}
	m.Close()

	for _, cfg := range []Config{{TLSAddr: ":0"}, {Addr: ":0", TLSAddr: ":0", Upstream: "no address"}} {
		if _, why := New(cfg).listeningTLS(); why != "no_mqtt_port" {
			t.Errorf("%+v: %v", cfg, why)
		}
	}
}

// The proxy serves the certificate; without it this module does.
func TestTLS_CertificateOverAPI(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		code int
	}{
		{Config{Addr: ":1", TLSAddr: ":2", ServeCA: true}, 200},
		{Config{Addr: ":1", TLSAddr: ":2"}, 404},
		{Config{Addr: ":1", ServeCA: true}, 404},
	} {
		mux := http.NewServeMux()
		New(c.cfg).RegisterRoutes(mux, nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/proxy/ca.crt", nil))
		if w.Code != c.code || strings.Contains(w.Body.String(), "PRIVATE") {
			t.Errorf("%+v: %d %s", c.cfg, w.Code, w.Body)
		}
	}
}

// overTLSBroker puts TLS before the broker of the tests. It ends its links
// without a word, as many do.
func overTLSBroker(t *testing.T, b *broker, ca *localca.Store) (addr string) {
	t.Helper()
	cert, err := localca.NewHosts(ca).Cert("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", testport.Hold(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer raw.Close()
				c := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{*cert}})
				if c.Handshake() != nil {
					return
				}
				to, err := net.Dial("tcp", b.ln.Addr().String())
				if err != nil {
					return
				}
				defer to.Close()
				go func() { _, _ = io.Copy(to, c); closeWrite(to) }()
				_, _ = io.Copy(c, to)
			}()
		}
	}()
	return ln.Addr().String()
}

func TestTLS_Upstream(t *testing.T) {
	dir := t.TempDir()
	b := newBroker(t)
	addr := overTLSBroker(t, b, localca.New(dir))
	plain := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(plain.Close)
	for name, c := range map[string]struct {
		cfg   Config
		state string
	}{
		"its CA":            {Config{Upstream: "mqtts://" + addr, UpstreamCA: filepath.Join(dir, "ca.crt")}, "answers"},
		"any certificate":   {Config{Upstream: "mqtts://" + addr, UpstreamInsecure: true}, "answers"},
		"nobody knows it":   {Config{Upstream: "mqtts://" + addr}, "tls_failed"},
		"another CA":        {Config{Upstream: "mqtts://" + addr, UpstreamCA: otherCA(t)}, "tls_failed"},
		"no TLS there":      {Config{Upstream: "mqtts://" + plain.Listener.Addr().String()}, "tls_failed"},
		"no TLS there, wss": {Config{Upstream: "wss://" + plain.Listener.Addr().String()}, "tls_failed"},
		"nobody there":      {Config{Upstream: "mqtts://" + testport.Nobody}, "refused"},
		"nobody there, wss": {Config{Upstream: "wss://" + testport.Nobody}, "refused"},
	} {
		t.Run(name, func(t *testing.T) {
			c.cfg.Addr = "127.0.0.1:0"
			s := runStand(t, openDB(t), b, New(c.cfg))
			if state, text := s.brokerState(); state != c.state {
				t.Errorf("the broker is %s: %s", state, text)
			}
			v := s.m.upstream.json().(map[string]any)
			if v["tls"] != true || v["insecure"] != c.cfg.UpstreamInsecure {
				t.Errorf("the status is %v", v)
			}
			if c.state != "answers" {
				return
			}
			client := strings.ReplaceAll(name, " ", "-")
			a := s.app(4, client, options{user: "u", password: "hunter2"})
			a.subscribe("x")
			a.publish("x", strings.Repeat("y", 200_000), 1)
			a.bye()
			s.until([]string{"app"}, `SELECT ended_by FROM mqtt_links WHERE ended_at IS NOT NULL`)
			b.mu.Lock()
			got := bytes.Clone(b.got[client].Bytes())
			b.mu.Unlock()
			if !bytes.Equal(got, a.out.Bytes()) {
				t.Errorf("the broker got %d bytes of %d", len(got), a.out.Len())
			}
		})
	}
}

func otherCA(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := localca.New(dir).Get(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "ca.crt")
}

// Over wss:// the same certificates count.
func TestTLS_UpstreamWebSocket(t *testing.T) {
	b := newBroker(t)
	srv := httptest.NewTLSServer(wsBroker(t, b))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	s := runStand(t, openDB(t), b, New(Config{Addr: "127.0.0.1:0", Upstream: strings.Replace(srv.URL, "https", "wss", 1) + "/ws?key=s3cret", UpstreamCA: file}))
	s.app(5, "shop", options{}).publish("x", "1", 1)
	if state, text := s.brokerState(); state != "answers" {
		t.Errorf("the broker is %s: %s", state, text)
	}
}

// With a CA that cannot be read nothing is passed on: not even past it.
func TestTLS_BadCA(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, []byte("no certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{empty, empty + ".not"} {
		m := New(Config{Addr: "127.0.0.1:0", Upstream: "mqtts://127.0.0.1:1", UpstreamCA: file})
		if err := m.OnInit(openDB(t)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		if err := m.front.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "mqtt.upstream_ca") {
			t.Errorf("it started: %v", err)
		}
		v := (&stand{t: t, m: m}).api("GET", "status", 200)
		is(t, v, "false", "listening")
		is(t, v, `"bad_upstream_ca"`, "why_not")
	}
}

// The key of the CA is for no record, answer or log.
func TestTLS_KeyStaysHidden(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	toldNoTLS.Store(0)
	dir := t.TempDir()
	m := New(Config{Addr: "127.0.0.1:0", TLSAddr: "127.0.0.1:0", CA: localca.New(dir), ServeCA: true})
	s := runStand(t, openDB(t), nil, m)
	addr, err := s.startTLS()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tls.Dial("tcp", addr, &tls.Config{}) // refused, and logged
	s.app(4, "a", options{}).publish("t", "1", 1)
	raw, err := os.ReadFile(filepath.Join(dir, "proxy-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest := pem.Decode(raw)
	_, key, _ := strings.Cut(string(rest), "\n")
	key, _, _ = strings.Cut(key, "\n") // its first line
	all := s.everything()
	for _, path := range []string{"status", "clients", "clients/" + s.id("a")} {
		raw, _ := json.Marshal(s.api("GET", path, 200))
		all += string(raw)
	}
	s.stop()
	if len(key) != 64 || strings.Contains(all+log.String(), key) || strings.Contains(all+log.String(), "PRIVATE") {
		t.Errorf("the key (%d characters) is in a record, an answer or the log", len(key))
	}
	if !strings.Contains(log.String(), "did not get through TLS") {
		t.Errorf("the log does not tell of the app that does not trust us: %s", log.String())
	}
}
