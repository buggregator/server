package http

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/waitapi"
)

const (
	maxPayloadBytes   = 1 << 20 // of the JSON of /payload; a larger one is left out
	defaultTextLength = 50_000  // characters
	minTextLength     = 100

	eventNotFound = "event not found: it may have been deleted, GET /api/events lists the current ones"
)

// assetTables are the tables of the files of events, by event type.
var assetTables = map[string]string{"smtp": "smtp_attachments", "http-dump": "http_dump_attachments"}

// asset is a file of an event: an attachment of a mail, an upload of a request.
type asset struct {
	URI      string `json:"uri"`
	Name     string `json:"name"`
	MimeType string `json:"mime_type"`
	Size     int    `json:"size"`

	id string
}

func eventAssets(ctx context.Context, db *sql.DB, ev *event.Event) ([]asset, error) {
	table, ok := assetTables[ev.Type]
	if !ok || db == nil {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, "SELECT uuid, name, mime, size FROM "+table+" WHERE event_uuid = ? ORDER BY rowid", ev.UUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []asset
	for rows.Next() {
		var a asset
		if err := rows.Scan(&a.id, &a.Name, &a.MimeType, &a.Size); err != nil {
			return nil, err
		}
		a.URI = "/api/event/" + url.PathEscape(ev.UUID) + "/assets/" + url.PathEscape(a.id)
		assets = append(assets, a)
	}
	return assets, rows.Err()
}

// attachmentLink is a link of a payload to one of its files.
var attachmentLink = regexp.MustCompile(`(?:https?://[^/"\s\\]+)?/api/[a-z-]+/attachments/[A-Za-z0-9-]+/(?:preview/)?([A-Za-z0-9-]+)`)

// linkAssets points the links of a payload to its files at their uri.
func linkAssets(payload []byte, assets []asset) []byte {
	if len(assets) == 0 {
		return payload
	}
	uris := map[string]string{}
	for _, a := range assets {
		uris[a.id] = a.URI
	}
	return attachmentLink.ReplaceAllFunc(payload, func(link []byte) []byte {
		if uri, ok := uris[string(attachmentLink.FindSubmatch(link)[1])]; ok {
			return []byte(uri)
		}
		return link
	})
}

// registerEventViews adds the reads of one event for a test or an agent: as
// text and as an object for code.
func registerEventViews(protect func(string, http.HandlerFunc), db *sql.DB, previews *event.PreviewRegistry, es *EventService) {
	find := func(w http.ResponseWriter, r *http.Request) *event.Event {
		ev, err := es.Find(r.Context(), r.PathValue("uuid"))
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
		} else if ev == nil {
			writeError(w, eventNotFound, http.StatusNotFound)
		}
		return ev
	}

	protect("GET /api/event/{uuid}/text", func(w http.ResponseWriter, r *http.Request) {
		maxLength, err := MaxLengthParam(r.URL.Query())
		if err != nil {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ev := find(w, r); ev != nil {
			WriteText(w, CutText(eventText(previews, *ev), maxLength))
		}
	})

	protect("GET /api/event/{uuid}/payload", func(w http.ResponseWriter, r *http.Request) {
		ev := find(w, r)
		if ev == nil {
			return
		}
		assets, err := eventAssets(r.Context(), db, ev)
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		described := previews.Described(*ev)
		res := map[string]any{
			"uuid": ev.UUID, "type": ev.Type, "project": eventProject(*ev), "timestamp": ev.Timestamp,
			"is_pinned": ev.IsPinned, "summary": described.Summary,
		}
		if event.PayloadIsSticky(ev.Payload) {
			res["is_sticky"] = true
		}
		if ev.ReplaceKey != "" {
			res["replace_key"] = ev.ReplaceKey
		}
		if len(described.Fields) > 0 {
			res["fields"] = described.Fields
		}
		if payload := linkAssets(ev.Payload, assets); len(payload) > maxPayloadBytes {
			res["payload_omitted"] = map[string]any{"reason": "too_large", "size": len(payload), "limit": maxPayloadBytes}
		} else {
			res["payload"] = json.RawMessage(payload)
		}
		if len(assets) > 0 {
			res["assets"] = assets
		}
		writeJSON(w, res)
	})
}

func eventProject(ev event.Event) string {
	if ev.Project == "" {
		return defaultProject
	}
	return ev.Project
}

// eventText is the text view of an event under a line that says which it is.
func eventText(previews *event.PreviewRegistry, ev event.Event) string {
	state := ""
	if ev.ReplaceKey != "" {
		key := strings.Join(strings.FieldsFunc(ev.ReplaceKey, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '`' }), " ")
		state += ", updated in place by replace key `" + key + "`"
	}
	if event.PayloadIsSticky(ev.Payload) {
		state += ", sticky"
	}
	if ev.IsPinned {
		state += ", pinned"
	}
	summary, _ := previews.Describe(ev)
	at := time.UnixMicro(int64(math.Round(ev.Timestamp * 1e6))).UTC().Format("2006-01-02T15:04:05.000-07:00")
	return fmt.Sprintf("%s event %s at %s, project %s%s\n%s\n\n%s", ev.Type, ev.UUID, at, eventProject(ev), state, summary, previews.Text(ev))
}

// MaxLengthParam reads ?max_length= of a text, the only parameter it takes.
func MaxLengthParam(q url.Values) (int, error) {
	values, ok := q["max_length"]
	if !ok {
		return defaultTextLength, nil
	}
	n, err := strconv.ParseUint(values[0], 10, 63)
	if len(values) > 1 || len(values[0]) > 18 || err != nil || n < minTextLength {
		return 0, fmt.Errorf("max_length: a whole number from %d", minTextLength)
	}
	return int(n), nil
}

// CutText cuts a text to maxLength characters and says so.
func CutText(text string, maxLength int) string {
	if len(text) <= maxLength {
		return text
	}
	total := utf8.RuneCountInString(text)
	if total <= maxLength {
		return text
	}
	end, n := len(text), 0
	for i := range text {
		if n == maxLength {
			end = i
			break
		}
		n++
	}
	return fmt.Sprintf("%s\n\n[Truncated: %d of %d characters shown. Call again with a larger `max_length` for more.]", text[:end], maxLength, total)
}

// WriteText answers a text to read.
func WriteText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(text))
}

// WithAssets adds GET /api/event/{uuid}/assets/{asset} in front of the router
// next. The router itself cannot have it: Sentry's cron check-ins take
// /api/{project}/cron/{slug}/{key}, both match /api/event/cron/assets/x, and
// http.ServeMux refuses two such patterns.
func WithAssets(next http.Handler, db *sql.DB, files *storage.AttachmentStore, protect func(http.Handler) http.Handler) http.Handler {
	assets := http.NewServeMux()
	assets.Handle("GET /api/event/{uuid}/assets/{asset}", protect(downloadAsset(db, files)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isAssetRequest(r) {
			assets.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isAssetRequest reports a request WithAssets answers.
func isAssetRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	parts := strings.Split(r.URL.Path, "/") // "", api, event, uuid, assets, asset
	return len(parts) == 6 && parts[1] == "api" && parts[2] == "event" && parts[4] == "assets" &&
		parts[3] != "" && parts[3] != "cron" && parts[5] != ""
}

// downloadAsset is GET /api/event/{uuid}/assets/{asset}: a file of any event
// type, always as a download, so nothing in it runs in the origin of the UI.
func downloadAsset(db *sql.DB, files *storage.AttachmentStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		eventUUID, id := r.PathValue("uuid"), r.PathValue("asset")
		kept, ok := replacedUUIDs.get(eventUUID)
		if !ok {
			kept = eventUUID
		}
		for _, table := range assetTables {
			var name, path string
			err := db.QueryRowContext(r.Context(), "SELECT name, path FROM "+table+" WHERE uuid = ? AND event_uuid IN (?, ?)", id, eventUUID, kept).Scan(&name, &path)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				waitapi.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			data, err := files.Get(path)
			if err != nil {
				break
			}
			setAttachmentSafetyHeaders(w, "same-origin")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", contentDisposition("attachment", name))
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		waitapi.Error(w, "the event has no such asset: GET /api/event/{uuid}/payload lists them", http.StatusNotFound)
	}
}
