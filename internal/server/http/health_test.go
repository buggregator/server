package http_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/storage"
)

func TestHealth(t *testing.T) {
	file := filepath.Join(t.TempDir(), "events.db")
	db, err := storage.OpenPooled(file, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE a (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	ro, err := storage.OpenPooled("file:"+file+"?mode=ro", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	ingestion := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	ask := func(h http.Handler, header, value string) (int, string) {
		r := httptest.NewRequest("GET", "/healthz", nil)
		if header != "" {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	healthy := serverhttp.HealthHandler(db, ingestion)
	if code, body := ask(healthy, "", ""); code != 200 || !strings.Contains(body, `"ok"`) {
		t.Errorf("writable database: %d %s", code, body)
	}
	if code, body := ask(serverhttp.HealthHandler(ro, ingestion), "", ""); code != 503 || !strings.Contains(body, "read-only") {
		t.Errorf("read-only database: %d %s", code, body)
	}
	// An application's own request to a captured host is an event.
	if code, _ := ask(healthy, "X-Buggregator-Event", "http-dump"); code != http.StatusTeapot {
		t.Errorf("captured request: %d", code)
	}

	// A long write is no reason to restart the server.
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if code, body := ask(healthy, "", ""); code != 200 {
		t.Errorf("busy database: %d %s", code, body)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}
