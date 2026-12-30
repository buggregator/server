package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/monolog"
)

func TestEventViews(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	files := storage.NewAttachmentStore("memory", "")
	registry := module.NewRegistry()
	dumps := httpdumps.New(files, db)
	registry.Register(monolog.New(":0"))
	registry.Register(dumps)
	es := serverhttp.NewEventService(store, ws.NewHub(), registry, nil, db)
	mux := http.NewServeMux()
	open := func(h http.Handler) http.Handler { return h }
	if err := registry.Init(db, mux, store); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackChanges(context.Background()); err != nil {
		t.Fatal(err)
	}
	serverhttp.RegisterAPI(mux, store, registry.Previews(), es, "test", db, nil, serverhttp.AuthSettings{}, open, serverhttp.ListLimits{}, nil, nil, serverhttp.MCPSettings{})
	serverhttp.RegisterAttachmentAPI(mux, db, files, open)

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	payload := func(uuid string) map[string]any {
		t.Helper()
		w := get("/api/event/" + uuid + "/payload")
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); w.Code != 200 || err != nil {
			t.Fatalf("payload of %s: %d %v %s", uuid, w.Code, err, w.Body)
		}
		return body
	}
	store1 := func(uuid, payload, key string) {
		t.Helper()
		if err := es.HandleIncoming(context.Background(), &event.Incoming{UUID: uuid, Type: "monolog", Project: "shop", ReplaceKey: key, Payload: json.RawMessage(payload)}); err != nil {
			t.Fatal(err)
		}
	}

	// An upload: its file is an asset, and the payload links it there.
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, _ := mw.CreateFormFile("f", "page.html")
	_, _ = part.Write([]byte("<script>alert(1)</script>"))
	mw.Close()
	r := httptest.NewRequest("POST", "/upload", &form)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	inc, err := dumps.HTTPHandler().Handle(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := es.HandleIncoming(context.Background(), inc); err != nil {
		t.Fatal(err)
	}
	dump := payload(inc.UUID)
	file := dump["assets"].([]any)[0].(map[string]any)
	uri := file["uri"].(string)
	if !strings.HasPrefix(uri, "/api/event/"+inc.UUID+"/assets/") || file["name"] != "page.html" || file["size"] != 25.0 || file["mime_type"] == nil {
		t.Errorf("asset: %v", file)
	}
	if link := dump["payload"].(map[string]any)["request"].(map[string]any)["files"].([]any)[0].(map[string]any)["uri"]; link != uri {
		t.Errorf("the payload links %v, want %s", link, uri)
	}
	w := get(uri)
	if h := w.Header(); w.Code != 200 || w.Body.String() != "<script>alert(1)</script>" || !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") ||
		h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("the bytes: %d %v %s", w.Code, h, w.Body)
	}
	store1("m1", `{"message":"héllo","level_name":"ERROR","channel":"app","is_sticky":true}`, "")
	if w := get(strings.Replace(uri, inc.UUID, "m1", 1)); w.Code != 404 {
		t.Errorf("an asset of another event: %d", w.Code)
	}

	m1 := payload("m1")
	if m1["summary"] != "ERROR app: héllo" || m1["project"] != "shop" || m1["is_sticky"] != true || m1["is_pinned"] != false ||
		m1["fields"].(map[string]any)["level"] != "ERROR" || m1["payload"].(map[string]any)["message"] != "héllo" || m1["assets"] != nil {
		t.Errorf("payload: %v", m1)
	}
	w = get("/api/event/m1/text")
	if text := w.Body.String(); w.Code != 200 || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
		!strings.HasPrefix(text, "monolog event m1 at 20") || !strings.Contains(text, ", project shop, sticky\nERROR app: héllo\n\n") || !strings.Contains(text, "Channel: app") {
		t.Errorf("text: %d %s", w.Code, text)
	}

	// A long one is cut in the text and left out of the payload.
	store1("big", `{"message":"`+strings.Repeat("é", 600_000)+`"}`, "")
	if w := get("/api/event/big/text?max_length=200"); !strings.Contains(w.Body.String(), "[Truncated: 200 of 600") || strings.Count(w.Body.String(), "")-1 > 320 {
		t.Errorf("cut: %.400s", w.Body)
	}
	if big := payload("big"); big["payload"] != nil || big["payload_omitted"].(map[string]any)["limit"] != 1048576.0 {
		t.Errorf("a payload over the limit: %v", big["payload_omitted"])
	}

	// An event that replaced another by its key is read by either uuid.
	store1("r1", `{"message":"one"}`, "k")
	store1("r2", `{"message":"two"}`, "k")
	if r2 := payload("r2"); r2["uuid"] != "r1" || r2["summary"] != "two" || r2["replace_key"] != "k" {
		t.Errorf("by the uuid of the replacement: %v", r2)
	}

	for path, code := range map[string]int{
		"/api/event/none/text": 404, "/api/event/none/payload": 404, "/api/event/m1/assets/none": 404,
		"/api/event/m1/text?max_length=99": 400, "/api/event/m1/text?max_length=x": 400, "/api/event/m1/text?max_length=-100": 400,
		"/api/event/m1/text?max_length=": 400, "/api/event/m1/text?max_length=1000000000000000000": 400, "/api/event/m1/text?max_length=100": 200,
	} {
		w := get(path)
		if w.Code != code || code != 200 && !strings.Contains(w.Body.String(), `"message"`) {
			t.Errorf("%s: %d %s, want %d", path, w.Code, w.Body, code)
		}
	}
}
