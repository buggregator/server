package profiler

import (
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
)

type Module struct {
	module.BaseModule
	db *sql.DB
}

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "Profiler" }
func (m *Module) Type() string { return "profiler" }

func (m *Module) RegisterMigrations(migrator *storage.Migrator) error {
	return migrator.AddFromFS("profiler", migrations, "migrations")
}

// OnInit creates the trigger that removes a profile with its event, whatever
// path deletes it. It is not in a migration: the migration splitter cuts at
// ';'. The migration delete_orphan_profiles removes what was left before.
func (m *Module) OnInit(db *sql.DB) error {
	m.db = db
	_, err := db.Exec(`CREATE TRIGGER IF NOT EXISTS events_delete_profile
AFTER DELETE ON events WHEN old.type = 'profiler' AND json_valid(old.payload)
BEGIN
    DELETE FROM profile_edges WHERE profile_uuid = json_extract(old.payload, '$.profile_uuid');
    DELETE FROM profiles WHERE uuid = json_extract(old.payload, '$.profile_uuid');
END`)
	return err
}

func (m *Module) HTTPHandler() module.HTTPIngestionHandler {
	return &handler{}
}

// RegisterProtectedRoutes adds the profiler UI API behind the API auth.
func (m *Module) RegisterProtectedRoutes(mux *http.ServeMux, protect func(http.Handler) http.Handler) {
	registerAPI(mux, m.db, protect)
}

func (m *Module) PreviewMapper() event.PreviewMapper {
	return &previewMapper{}
}

func (m *Module) OnEventStored(ev event.Event) {
	if ev.Type != "profiler" || m.db == nil {
		return
	}

	var payload struct {
		ProfileUUID string          `json:"profile_uuid"`
		AppName     string          `json:"app_name"`
		Peaks       Metrics         `json:"peaks"`
		Edges       map[string]Edge `json:"edges"`
	}
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		slog.Warn("profiler: failed to parse event payload", "err", err)
		return
	}

	if err := storeProfile(m.db, payload.ProfileUUID, payload.AppName, payload.Peaks, payload.Edges); err != nil {
		slog.Warn("profiler: failed to store profile", "err", err)
	}
}

// OnEventReplaced removes the profile of a profiler event replaced by key:
// nothing links to it any more (the event now names the new profile).
func (m *Module) OnEventReplaced(old, replacement event.Event) {
	if old.Type != "profiler" || m.db == nil {
		return
	}
	var prev, next struct {
		ProfileUUID string `json:"profile_uuid"`
	}
	if json.Unmarshal(old.Payload, &prev) != nil || prev.ProfileUUID == "" {
		return
	}
	_ = json.Unmarshal(replacement.Payload, &next)
	if prev.ProfileUUID == next.ProfileUUID {
		return
	}
	if _, err := m.db.Exec(`DELETE FROM profile_edges WHERE profile_uuid = ?`, prev.ProfileUUID); err != nil {
		slog.Warn("profiler: failed to delete replaced profile edges", "err", err)
		return
	}
	if _, err := m.db.Exec(`DELETE FROM profiles WHERE uuid = ?`, prev.ProfileUUID); err != nil {
		slog.Warn("profiler: failed to delete replaced profile", "err", err)
	}
}
