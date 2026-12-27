package http_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/modules/inspector"
)

// The async transport of the SDK gives a request 5 seconds. A part that waited
// longer for the merges before it was received in full: it must not be lost.
func TestInspector_PartOfAGoneClientIsKept(t *testing.T) {
	es, store, _ := newReplaceService(t)
	p := serverhttp.NewIngestionPipeline([]module.HTTPIngestionHandler{inspector.New().HTTPHandler()}, es,
		fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	post := func(ctx context.Context, body string) {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("X-Inspector-Key", "k")
		p.ServeHTTP(httptest.NewRecorder(), r)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	post(context.Background(), `[{"model":"transaction","hash":"r","timestamp":1}]`)
	post(gone, `[{"model":"segment","hash":"s","timestamp":2,"transaction":{"hash":"r"}}]`)

	evs := allEvents(t, store)
	var items []json.RawMessage
	if len(evs) != 1 || json.Unmarshal(evs[0].Payload, &items) != nil || len(items) != 2 {
		t.Fatalf("%d events, %d items, want 1 event of 2 items", len(evs), len(items))
	}
}
