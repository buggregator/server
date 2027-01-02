package mqtt

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/coder/websocket"

	"github.com/buggregator/server/v2/internal/mqttwire"
)

// certificateWait: a broker far away answers in less.
const certificateWait = 500 * time.Millisecond

var (
	errNoWebSocket = errors.New("no WebSocket there") // but something answers
	errTLS         = errors.New("no TLS connection")
)

// remote is the person's broker.
type remote struct {
	mqttwire.Address
	tls *tls.Config // nil: as the system trusts
}

// trust reads what an upstream over TLS is to be trusted by.
func trust(file string, insecure bool) (*tls.Config, error) {
	c := &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // only when the person has said so
	if file == "" {
		return c, nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("mqtt.upstream_ca: %w", err)
	}
	c.RootCAs = x509.NewCertPool()
	if !c.RootCAs.AppendCertsFromPEM(raw) {
		return nil, fmt.Errorf("mqtt.upstream_ca: no PEM certificate in %s", file)
	}
	return c, nil
}

// dial connects to the person's broker, all there is before its first MQTT
// packet included.
func dial(ctx context.Context, to remote, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if to.URL != "" {
		return dialWebSocket(ctx, to)
	}
	if to.TLS {
		return to.dialTLS(ctx, "tcp", to.Host)
	}
	return new(net.Dialer).DialContext(ctx, "tcp", to.Host)
}

func (to remote) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := new(net.Dialer).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	config := &tls.Config{}
	if to.tls != nil {
		config = to.tls.Clone()
	}
	config.ServerName, _, _ = net.SplitHostPort(addr)
	asked := false // for a certificate of ours, and there is none
	config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		asked = true
		return new(tls.Certificate), nil
	}
	over := tlsConn{Conn: tls.Client(c, config)}
	err = over.HandshakeContext(ctx)
	if err == nil && asked && over.ConnectionState().Version == tls.VersionTLS13 {
		err = over.refused()
	}
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("%w: %w", errTLS, err)
	}
	return over, nil
}

// refused waits a moment for the other side to say that it needs a certificate:
// in TLS 1.3 it does so after the handshake. A broker that only asks for one is
// silent, it speaks after CONNECT.
func (c tlsConn) refused() error {
	_ = c.SetReadDeadline(time.Now().Add(certificateWait))
	_, err := c.Conn.Read(make([]byte, 1))
	_ = c.SetReadDeadline(time.Time{})
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	return err
}

// tlsConn is a TLS connection whose end is an end also when the other side
// has not announced it: many do not, and MQTT has a goodbye of its own.
type tlsConn struct{ *tls.Conn }

func (c tlsConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

// loopHeader tells our /mqtt that a connection comes from ourselves.
const loopHeader = "Buggregator-Mqtt"

var loopMark = rand.Text()

func dialWebSocket(ctx context.Context, to remote) (net.Conn, error) {
	// Without the proxy of the environment, as over plain MQTT: it may be our own.
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, DialTLSContext: to.dialTLS},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ws, resp, err := websocket.Dial(ctx, to.URL, &websocket.DialOptions{ //nolint:bodyclose // Dial closes it itself
		HTTPClient: client, Subprotocols: []string{"mqtt"}, HTTPHeader: http.Header{loopHeader: {loopMark}},
	})
	if err == nil {
		return overWebSocket(ws), nil
	}
	if resp != nil && resp.StatusCode == http.StatusLoopDetected {
		return nil, fmt.Errorf("%w: it is Buggregator itself", errNoWebSocket)
	}
	if resp != nil {
		return nil, fmt.Errorf("%w: HTTP status %d", errNoWebSocket, resp.StatusCode)
	}
	var in *url.Error // it has the address, whose query may hold a secret
	if errors.As(err, &in) {
		err = in.Err
	}
	if errors.Is(err, io.EOF) && !errors.Is(err, errTLS) { // the port of plain MQTT, most likely
		return nil, fmt.Errorf("%w: the connection was ended without an answer", errNoWebSocket)
	}
	return nil, err
}

// dialState says in a word why the broker was not reached.
func dialState(err error) string {
	var dns *net.DNSError
	var timeout net.Error
	var alert *net.OpError // crypto/tls names an alert of the other side so; in 1.3 it may come after the handshake
	switch {
	case errors.As(err, &dns) && !dns.IsTimeout:
		return "unknown_host"
	case errors.As(err, &timeout) && timeout.Timeout(), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, errNoWebSocket):
		return "no_websocket"
	case errors.Is(err, errTLS), errors.As(err, &alert) && alert.Op == "remote error":
		return "tls_failed"
	}
	return "refused"
}
