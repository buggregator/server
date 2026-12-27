package http_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/modules/inspector"
)

// The SDK cuts a long run into several requests, and its async transport sends
// them at once: they are one event, with the transaction first.
func TestInspector_SplitRunIsOneEvent(t *testing.T) {
	es, store, _ := newReplaceService(t)
	p := serverhttp.NewIngestionPipeline([]module.HTTPIngestionHandler{inspector.New().HTTPHandler()}, es,
		fstest.MapFS{"index.html": {Data: []byte("<html></html>")}})
	post := func(project string, items []string) {
		body := base64.StdEncoding.EncodeToString([]byte("[" + strings.Join(items, ",") + "]"))
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.Header.Set("X-Inspector-Key", "k")
		if project != "" {
			r.SetBasicAuth("inspector", project)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Errorf("status %d: %s", w.Code, w.Body)
		}
	}
	run := func(hash string) []string {
		items := []string{fmt.Sprintf(`{"model":"transaction","name":"many","hash":%q,"timestamp":100,"duration":5}`, hash)}
		for i := 1; i <= 130; i++ {
			items = append(items, fmt.Sprintf(`{"model":"segment","hash":"%s-%d","timestamp":%d,"transaction":{"hash":%q}}`, hash, i, 100+i, hash))
		}
		return items
	}

	a := run("a")
	var wg sync.WaitGroup
	for _, part := range [][]string{a[130:], a[65:130], a[:65]} {
		wg.Add(1)
		go func() { defer wg.Done(); post("", part) }()
	}
	wg.Wait()
	post("", run("b"))     // another run
	post("shop", run("a")) // the same run, another project

	evs := allEvents(t, store)
	if len(evs) != 3 {
		t.Fatalf("%d events, want 3", len(evs))
	}
	for _, ev := range evs {
		var items []struct {
			Model     string
			Timestamp int
		}
		if err := json.Unmarshal(ev.Payload, &items); err != nil {
			t.Fatal(err)
		}
		if len(items) != 131 || items[0].Model != "transaction" {
			t.Fatalf("%s: %d items, first %+v", ev.Project, len(items), items[0])
		}
		for i, it := range items {
			if it.Timestamp != 100+i {
				t.Fatalf("item %d has time %d", i, it.Timestamp)
			}
		}
	}
}
