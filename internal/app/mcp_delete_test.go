package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"nhooyr.io/websocket"
)

// TestMCPDelete_ReachesOpenPages: an event deleted over MCP is announced to
// the open pages in its own project; an unknown uuid is not announced.
func TestMCPDelete_ReachesOpenPages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	hub := ws.NewHub()
	hub.SetProjectProvider(func() []string { return []string{"default", "shop"} })
	registry := module.NewRegistry()
	a := New(Config{}, db, registry, hub, storage.NewSQLiteStore(db), nil, nil)
	store, es := a.wireEventService()
	if err := registry.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	if err := store.Store(ctx, event.Event{UUID: "e1", Type: "ray", Payload: []byte(`{}`), Project: "shop"}); err != nil {
		t.Fatal(err)
	}

	// An open page.
	srv := httptest.NewServer(http.HandlerFunc(hub.HandleUpgrade))
	defer srv.Close()
	page, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer page.CloseNow()
	if err := page.Write(ctx, websocket.MessageText, []byte(`{"id":1,"connect":{}}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := page.Read(ctx); err != nil { // the connect reply
		t.Fatal(err)
	}

	ct, st := sdkmcp.NewInMemoryTransports()
	ss, err := a.newMCPServer(ctx, store, es).Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	session, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	// The unknown uuid goes first: were it announced, the page would read it
	// before e1.
	for _, uuid := range []string{"unknown", "e1"} {
		res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "event_delete", Arguments: map[string]any{"uuid": uuid}})
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError != (uuid == "unknown") {
			t.Errorf("event_delete %s: IsError = %v", uuid, res.IsError)
		}
	}
	_, data, err := page.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"event.deleted"`, `"uuid":"e1"`, `events.project.shop`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("page got %s, want %s in it", data, want)
		}
	}
}
