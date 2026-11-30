package storage

import (
	"context"
	"database/sql"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
)

// DeleteAttachmentRows removes the rows of an attachments table (columns
// event_uuid, …) that belong to the given events. Modules call it from
// OnEventsDeleted; the files themselves are removed by AttachmentStore.
func DeleteAttachmentRows(ctx context.Context, db *sql.DB, table string, eventUUIDs []string) error {
	const chunk = 500
	for len(eventUUIDs) > 0 {
		n := min(chunk, len(eventUUIDs))
		part := eventUUIDs[:n]
		eventUUIDs = eventUUIDs[n:]

		args := make([]any, len(part))
		for i, u := range part {
			args[i] = u
		}
		q := `DELETE FROM ` + table + ` WHERE event_uuid IN (?` + strings.Repeat(",?", len(part)-1) + `)`
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}

// FindReplacedEvent returns the uuid of the stored event of project,
// eventType and key, or "" when there is none (or no key). Modules that
// keep rows or files under the event uuid call it before writing them, so
// the new data lands under the uuid the replace keeps. An empty project is
// the default one, as EventService stores it.
func FindReplacedEvent(ctx context.Context, db *sql.DB, project, eventType, key string) string {
	key = event.NormalizeReplaceKey(key) // as EventService stores it
	if db == nil || key == "" {
		return ""
	}
	if project == "" {
		project = "default"
	}
	var uuid string
	if db.QueryRowContext(ctx,
		`SELECT uuid FROM events WHERE project = ? AND type = ? AND replace_key = ? LIMIT 1`,
		project, eventType, key).Scan(&uuid) != nil {
		return ""
	}
	return uuid
}

// ReuseReplacedEvent prepares an event of a module that keeps attachments
// for a replace key: when a stored event of project, eventType and key
// exists, its attachment rows and files are removed and its uuid is
// returned, so the module stores the new attachments under it and the
// event is replaced in place. "" when there is none (or no key).
//
// It runs in the handler, before EventService takes mergeMu: two messages
// with one key at once both write under the same uuid, and when storing
// the new event then fails, the kept event names removed attachments.
// Accepted for a debugging tool: a later message with the key repairs it.
func ReuseReplacedEvent(ctx context.Context, db *sql.DB, files *AttachmentStore, table, project, eventType, key string) string {
	uuid := FindReplacedEvent(ctx, db, project, eventType, key)
	if uuid == "" {
		return ""
	}
	if err := DeleteAttachmentRows(ctx, db, table, []string{uuid}); err != nil {
		return ""
	}
	if files != nil {
		files.DeleteByEvent(uuid)
	}
	return uuid
}
