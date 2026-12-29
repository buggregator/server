package luaplugins

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
)

// A dump of a failed plugin with a replace key keeps the project's own event.
func TestFailureWithReplaceKey(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS events (uuid TEXT PRIMARY KEY, type TEXT, payload TEXT, timestamp TEXT, project TEXT, is_pinned INT DEFAULT 0, replace_key TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS http_dump_attachments (uuid TEXT, event_uuid TEXT, name TEXT, path TEXT, size INT, mime TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO events (uuid, type, payload, timestamp, project, replace_key) VALUES ('of-default', 'http-dump', '{}', '1', 'default', ?)`, event.NormalizeReplaceKey("K")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writePlugin(t, dir, "p.lua", `return { api = 1, takes = { method = "POST" }, parse = function() error("x") end }`)
	m := New(dir, httpdumps.New(nil, db).HTTPHandler())
	t.Cleanup(m.Close)
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1}`))
	r.Header.Set("X-Buggregator-Project", "shop")
	r.Header.Set("X-Buggregator-Replace-Key", "K")
	inc, err := m.HTTPHandler().Handle(r)
	if err != nil || inc == nil {
		t.Fatal(inc, err)
	}
	if inc.Project != "shop" || inc.UUID == "of-default" {
		t.Errorf("project %s takes the uuid %s of another project's event", inc.Project, inc.UUID)
	}
}
