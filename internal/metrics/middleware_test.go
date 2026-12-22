package metrics_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/server/ws"
	"nhooyr.io/websocket"
)

// The WebSocket upgrade hijacks the connection, so the metrics middleware must
// let it reach the real ResponseWriter.
func TestHTTPMiddleware_WebSocketOpens(t *testing.T) {
	hub := ws.NewHub()
	srv := httptest.NewServer(metrics.HTTPMiddleware(http.HandlerFunc(hub.HandleUpgrade), metrics.NewCollector()))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial with metrics on: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"id":1,"connect":{}}`)); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(msg), `"connect"`) {
		t.Fatalf("connect reply = %s", msg)
	}
}
