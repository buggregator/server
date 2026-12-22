package module

import (
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/server/tcp"
	"github.com/buggregator/server/v2/internal/storage"
)

//go:embed testdata
var testMigrations embed.FS

type fakeHandler struct{ priority int }

func (h fakeHandler) Priority() int                                 { return h.priority }
func (h fakeHandler) Match(*http.Request) bool                      { return false }
func (h fakeHandler) Handle(*http.Request) (*event.Incoming, error) { return nil, nil }

type fakePreview struct{}

func (fakePreview) ToPreview(json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`"short"`), nil
}
func (fakePreview) ToSearchableText(json.RawMessage) string { return "" }

// fullModule implements every method the registry collects from; calls records
// the order the lifecycle hooks ran in, over all modules sharing it.
type fullModule struct {
	name       string
	priority   int
	migrations string // a directory of testdata
	initErr    error
	calls      *[]string
}

func (m *fullModule) call(what string) { *m.calls = append(*m.calls, m.name+"."+what) }

func (m *fullModule) Name() string { return m.name }
func (m *fullModule) Type() string { return m.name }
func (m *fullModule) RegisterRoutes(mux *http.ServeMux, _ event.Store) {
	m.call("routes")
	mux.HandleFunc("GET /"+m.name, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
}
func (m *fullModule) HTTPHandler() HTTPIngestionHandler  { return fakeHandler{m.priority} }
func (m *fullModule) TCPServers() []tcp.ServerConfig     { return []tcp.ServerConfig{{Name: m.name}} }
func (m *fullModule) PreviewMapper() event.PreviewMapper { return fakePreview{} }
func (m *fullModule) OnEventStored(ev event.Event)       { m.call("stored " + ev.UUID) }
func (m *fullModule) RegisterMigrations(mg *storage.Migrator) error {
	return mg.AddFromFS(m.name, testMigrations, "testdata/"+m.migrations)
}

// OnInit needs the module's own table, so it fails unless migrations ran first.
func (m *fullModule) OnInit(db *sql.DB) error {
	m.call("init")
	if m.initErr != nil {
		return m.initErr
	}
	_, err := db.Exec(`INSERT INTO ` + m.name + ` (id) VALUES (1)`)
	return err
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newFull(name string, priority int, calls *[]string) *fullModule {
	return &fullModule{name: name, priority: priority, migrations: name, calls: calls}
}

func TestRegistry_Init(t *testing.T) {
	var calls []string
	r := NewRegistry()
	r.Register(newFull("last", 9999, &calls))
	r.Register(plainModule{})
	r.Register(newFull("first", 10, &calls))
	mux := http.NewServeMux()
	if err := r.Init(testDB(t), mux, nil); err != nil {
		t.Fatal(err)
	}

	var priorities []int
	for _, h := range r.Handlers() {
		priorities = append(priorities, h.Priority())
	}
	if want := []int{10, 9999}; !reflect.DeepEqual(priorities, want) {
		t.Errorf("handler priorities = %v, want %v", priorities, want)
	}
	if s := r.TCPServers(); len(s) != 2 || s[0].Name != "last" || s[1].Name != "first" {
		t.Errorf("TCP servers = %+v", s)
	}
	if len(r.Modules()) != 3 {
		t.Errorf("modules = %d, want 3", len(r.Modules()))
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/first", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("module route answered %d", rec.Code)
	}

	r.NotifyEventStored(event.Event{UUID: "e1"})
	want := []string{"last.init", "last.routes", "first.init", "first.routes", "last.stored e1", "first.stored e1"}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("hooks = %v, want %v", calls, want)
	}
}

func TestRegistry_InitErrors(t *testing.T) {
	boom := errors.New("boom")
	t.Run("OnInit", func(t *testing.T) {
		var calls []string
		m := newFull("first", 1, &calls)
		m.initErr = boom
		r := NewRegistry()
		r.Register(m)
		if err := r.Init(testDB(t), http.NewServeMux(), nil); !errors.Is(err, boom) {
			t.Errorf("err = %v, want %v", err, boom)
		}
	})
	t.Run("migration", func(t *testing.T) {
		var calls []string
		m := newFull("bad", 1, &calls)
		m.migrations = "broken"
		r := NewRegistry()
		r.Register(m)
		if err := r.Init(testDB(t), http.NewServeMux(), nil); err == nil {
			t.Error("a broken migration did not stop Init")
		}
		if len(calls) != 0 {
			t.Errorf("hooks ran after a broken migration: %v", calls)
		}
	})
}
