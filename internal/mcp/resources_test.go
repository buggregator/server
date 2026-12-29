package mcp_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	mcpserver "github.com/buggregator/server/v2/internal/mcp"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A subscribed client hears of a new event once and reads it.
func TestMCP_Resources(t *testing.T) {
	db, store, _ := setupDB(t)
	server := mcpserver.NewServer(db, store, store)
	watcher := mcpserver.NewWatcher(server)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watcher.Run(ctx)

	ct, st := sdkmcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	updated := make(chan string, 10)
	cs, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, &sdkmcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, req *sdkmcp.ResourceUpdatedNotificationRequest) { updated <- req.Params.URI },
	}).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	if caps := cs.InitializeResult().Capabilities; caps.Resources == nil || !caps.Resources.Subscribe {
		t.Fatalf("resource subscriptions are not declared: %+v", caps.Resources)
	}
	if err := cs.Subscribe(ctx, &sdkmcp.SubscribeParams{URI: mcpserver.RecentEventsURI}); err != nil {
		t.Fatal(err)
	}
	if err := cs.Subscribe(ctx, &sdkmcp.SubscribeParams{URI: "buggregator://nope"}); err == nil {
		t.Error("subscribed to an unknown resource")
	}

	ev := event.Event{UUID: "ev-1", Type: "ray", Project: "default", Timestamp: 1000, Payload: []byte(`{}`)}
	if err := store.Store(ctx, ev); err != nil {
		t.Fatal(err)
	}
	watcher.OnEventStored(ev)
	select {
	case uri := <-updated:
		if uri != mcpserver.RecentEventsURI {
			t.Errorf("notice for %s, want only the subscribed resource", uri)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no update notice")
	}

	for uri, want := range map[string]string{
		mcpserver.RecentEventsURI: `"uuid": "ev-1"`,
		mcpserver.ProjectsURI:     `"ray": 1`,
	} {
		res, err := cs.ReadResource(ctx, &sdkmcp.ReadResourceParams{URI: uri})
		if err != nil {
			t.Fatal(err)
		}
		if text := res.Contents[0].Text; !strings.Contains(text, want) {
			t.Errorf("%s: no %s in %s", uri, want, text)
		}
	}
}
