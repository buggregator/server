package mqtt

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/buggregator/server/v2/internal/localca"
)

// tlsPort is what the API says of the port for TLS. Under the lock of the front.
type tlsPort struct {
	port   int
	whyNot string
}

// overTLS is the second port of a front, for apps that connect over TLS. It
// implements tcp.Starter.
type overTLS struct {
	f     *front
	addr  string
	hosts *localca.Hosts
}

func (o overTLS) Start(ctx context.Context) error {
	refuse := func(why string, err error) error {
		o.f.mu.Lock()
		o.f.tls.whyNot = why
		o.f.mu.Unlock()
		return fmt.Errorf("mqtt over TLS: %w", err)
	}
	o.f.mu.Lock()
	runs := o.f.port != 0
	o.f.mu.Unlock()
	if !runs {
		return refuse("no_mqtt_port", errors.New("the port without TLS (mqtt.addr) is not open"))
	}
	// Now, so that a CA that cannot be made is known before an app comes.
	if _, err := o.hosts.Cert("localhost"); err != nil {
		return refuse("no_certificate", err)
	}
	ln, err := net.Listen("tcp", o.addr)
	if errors.Is(err, os.ErrPermission) {
		return refuse("not_allowed", err)
	}
	if err != nil {
		return refuse("port_taken", fmt.Errorf("%w; set MQTT_TLS_ADDR to another one", err))
	}
	at := ln.Addr().(*net.TCPAddr)
	if up := o.f.upstream; up != nil && isSelf(ctx, up.Host, at) {
		ln.Close()
		return refuse("upstream_is_buggregator", errors.New("the upstream is Buggregator itself"))
	}
	o.f.mu.Lock()
	defer o.f.mu.Unlock()
	if o.f.ctx.Err() != nil { // Stop waits for the links there are
		ln.Close()
		return o.f.ctx.Err()
	}
	o.f.tls.port = at.Port
	context.AfterFunc(o.f.ctx, func() { ln.Close() })
	o.f.links.Go(func() { o.f.accept(ln, o.serve) })
	return nil
}

// Stop has nothing to do: the front ends with both its ports.
func (o overTLS) Stop() error { return nil }

func (o overTLS) serve(conn net.Conn, l *link) {
	stop := context.AfterFunc(o.f.ctx, func() { conn.Close() })
	defer stop()
	c := tlsConn{tls.Server(conn, &tls.Config{GetCertificate: o.certificate})}
	ctx, cancel := context.WithTimeout(o.f.ctx, dialTimeout)
	defer cancel()
	if err := c.HandshakeContext(ctx); err != nil {
		conn.Close()
		// A check of the port says nothing.
		if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) && o.f.ctx.Err() == nil {
			noTLS(l.addr, err)
		}
		return
	}
	l.tls = true
	o.f.serve(c, l)
}

// certificate is made for the name the app asks for. Who connects to an IP
// address gives no name: then it is for the address the link came to, and for
// this machine, since in Docker that address is not the one the app knows.
func (o overTLS) certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello.ServerName != "" {
		return o.hosts.Cert(hello.ServerName)
	}
	host, _, err := net.SplitHostPort(hello.Conn.LocalAddr().String())
	if err != nil {
		return nil, err
	}
	return o.hosts.Cert(host, "127.0.0.1", "::1", "localhost")
}

var toldNoTLS atomic.Int64

// noTLS tells in the log why an app is not there: it never got to say its name.
func noTLS(addr string, err error) {
	now, last := time.Now().Unix(), toldNoTLS.Load()
	if now-last >= 10 && toldNoTLS.CompareAndSwap(last, now) {
		slog.Warn("mqtt: an app did not get through TLS; it must trust the certificate at /api/proxy/ca.crt", "addr", addr, "err", err)
	}
}
