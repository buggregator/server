package mqtt

import (
	"crypto/tls"
	"io"
	"net"
	"slices"
	"testing"

	"github.com/buggregator/server/v2/internal/localca"
	"github.com/buggregator/server/v2/internal/testport"
)

// listenTLS answers each connection with serve. conf nil: no TLS.
func listenTLS(t *testing.T, conf *tls.Config, serve func(net.Conn)) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", testport.Hold(t))
	if err != nil {
		t.Fatal(err)
	}
	if conf != nil {
		cert, err := localca.NewHosts(localca.New("")).Cert("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		conf.Certificates = []tls.Certificate{*cert}
		ln = tls.NewListener(ln, conf)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); serve(c) }()
		}
	}()
	return ln.Addr().String()
}

// A broker that wants a certificate of the app never answers through us, and
// in TLS 1.3 it says so only after the handshake.
func TestTLS_BrokerWantsACertificate(t *testing.T) {
	read := func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }
	for _, c := range []struct {
		name  string
		conf  *tls.Config
		state string
	}{
		{"needs it in 1.2", &tls.Config{ClientAuth: tls.RequireAnyClientCert, MaxVersion: tls.VersionTLS12}, "tls_failed"},
		{"needs it in 1.3", &tls.Config{ClientAuth: tls.RequireAnyClientCert}, "tls_failed"},
		{"only asks in 1.3", &tls.Config{ClientAuth: tls.RequestClientCert}, "answers"},
	} {
		s := startUpstream(t, Config{Upstream: "mqtts://" + listenTLS(t, c.conf, read), UpstreamInsecure: true})
		if state, text := s.brokerState(); state != c.state {
			t.Errorf("%s: the broker is %s: %s", c.name, state, text)
		}
	}
}

// A port that ends the connection at the hello of TLS has no TLS, whatever was to
// come over it.
func TestTLS_PortEndsTheHandshake(t *testing.T) {
	addr := listenTLS(t, nil, func(c net.Conn) { _, _ = c.Read(make([]byte, 4096)) })
	for _, scheme := range []string{"mqtts://", "wss://"} {
		s := startUpstream(t, Config{Upstream: scheme + addr})
		if state, text := s.brokerState(); state != "tls_failed" {
			t.Errorf("%s: the broker is %s: %s", scheme, state, text)
		}
	}
}

func startUpstream(t *testing.T, cfg Config) *stand {
	t.Helper()
	cfg.Addr = "127.0.0.1:0"
	return runStand(t, openDB(t), nil, New(cfg))
}

// Some clients (libmosquitto, Mbed TLS) send an address as the name. Who comes
// after them without a name still gets a certificate for all names of this machine.
func TestTLS_AddressAsTheName(t *testing.T) {
	m := New(Config{Addr: "127.0.0.1:0", TLSAddr: "127.0.0.1:0"})
	s := runStand(t, openDB(t), nil, m)
	addr, err := s.startTLS()
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, name := range []string{"127.0.0.1", ""} {
		cert, err := overTLS{f: m.front, hosts: m.hosts}.certificate(&tls.ClientHelloInfo{ServerName: name, Conn: c})
		if err != nil {
			t.Fatal(err)
		}
		if name == "" && !slices.Contains(cert.Leaf.DNSNames, "localhost") {
			t.Errorf("the certificate is for %v %v only", cert.Leaf.DNSNames, cert.Leaf.IPAddresses)
		}
	}
}
