package mqtt

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/buggregator/server/v2/internal/apierror"
)

// wsPath is on the main port. The page of the UI has the same path.
const wsPath = "/mqtt"

// subprotocols are the names MQTT has over WebSocket, now and for 3.1.
var subprotocols = []string{"mqtt", "mqttv3.1"}

// asksWebSocket tells an app from who wants the page.
func asksWebSocket(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, list := range r.Header.Values("Sec-WebSocket-Protocol") {
		for name := range strings.SplitSeq(list, ",") {
			for _, ours := range subprotocols {
				if strings.EqualFold(strings.TrimSpace(name), ours) {
					return true
				}
			}
		}
	}
	return false
}

// webSocket takes the connections of apps that speak MQTT over WebSocket, above
// all pages in a browser. Like on the port, it is the broker that asks for a
// login; pages of other sites are kept out by OriginGuard.
func (m *Module) webSocket(mux *http.ServeMux) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !asksWebSocket(r) { // what would answer without this route
			next, _ := mux.Handler(&http.Request{Method: r.Method, Host: r.Host, URL: &url.URL{Path: "/"}})
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get(loopHeader) == loopMark {
			apierror.Write(w, "mqtt.upstream is Buggregator itself", http.StatusLoopDetected)
			return
		}
		// Who keeps the port to this machine means all ways in.
		if m.thisMachineOnly() && (!loopback(r.RemoteAddr) || forwarded(r)) {
			apierror.Write(w, "MQTT is open to this machine only (mqtt.addr)", http.StatusForbidden)
			return
		}
		var done func()
		if m.front != nil {
			done = m.front.enter()
		}
		if done == nil {
			apierror.Write(w, "MQTT is not open, or has too many connections: see /api/mqtt/status", http.StatusServiceUnavailable)
			return
		}
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: subprotocols, InsecureSkipVerify: true}) // the origin is checked
		if err != nil {
			done()
			slog.Debug("mqtt: no WebSocket", "err", err)
			return
		}
		go func() {
			defer done()
			m.front.serve(overWebSocket(ws), &link{addr: r.RemoteAddr, at: time.Now(), source: sourceApp, ws: true})
		}()
	}
}

func (m *Module) thisMachineOnly() bool { return loopback(m.cfg.Addr) }

// forwarded: a reverse proxy on this machine asks for somebody else.
func forwarded(r *http.Request) bool {
	return r.Header.Get("X-Forwarded-For")+r.Header.Get("Forwarded")+r.Header.Get("X-Real-Ip") != ""
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// wsConn is a WebSocket as a connection: its messages are pieces of one stream.
type wsConn struct {
	net.Conn
	ws *websocket.Conn
}

func overWebSocket(ws *websocket.Conn) net.Conn {
	return wsConn{websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws}
}

func (c wsConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if websocket.CloseStatus(err) == websocket.StatusNoStatusRcvd { // close() of a page, without a code
		err = io.EOF
	}
	return n, err
}

// CloseWrite says goodbye. What the other side says until it has answered is
// still read by who reads, for a few seconds.
func (c wsConn) CloseWrite() error { return c.ws.Close(websocket.StatusNormalClosure, "") }

func (c wsConn) Close() error {
	_ = c.ws.CloseNow()
	return c.Conn.Close()
}
