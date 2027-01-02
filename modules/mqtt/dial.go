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

// errNoWebSocket: something answers, but does not take a WebSocket.
var errNoWebSocket = errors.New("no WebSocket there")

// dial connects to the person's broker, all there is before its first MQTT
// packet included.
func dial(ctx context.Context, to mqttwire.Address, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if to.URL != "" {
		return dialWebSocket(ctx, to)
	}
	return new(net.Dialer).DialContext(ctx, "tcp", to.Host)
}

// loopHeader tells our /mqtt that a connection comes from ourselves.
const loopHeader = "Buggregator-Mqtt"

var loopMark = rand.Text()

func dialWebSocket(ctx context.Context, to mqttwire.Address) (net.Conn, error) {
	// Without the proxy of the environment, as over plain MQTT: it may be our own.
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{}},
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
	if errors.Is(err, io.EOF) { // the port of plain MQTT, most likely
		return nil, fmt.Errorf("%w: the connection was ended without an answer", errNoWebSocket)
	}
	return nil, err
}

// dialState says in a word why the broker was not reached.
func dialState(err error) string {
	var dns *net.DNSError
	var timeout net.Error
	switch {
	case errors.As(err, &dns) && !dns.IsTimeout:
		return "unknown_host"
	case errors.As(err, &timeout) && timeout.Timeout(), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	case errors.Is(err, errNoWebSocket):
		return "no_websocket"
	case tlsFailed(err):
		return "tls_failed"
	}
	return "refused"
}

func tlsFailed(err error) bool {
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert *net.OpError // crypto/tls names an alert of the other side so
	var name x509.HostnameError
	return errors.As(err, &cert) || errors.As(err, &record) || errors.As(err, &alert) && alert.Op == "remote error" || errors.Is(err, http.ErrSchemeMismatch) || errors.As(err, &name)
}
