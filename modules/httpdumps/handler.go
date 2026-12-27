package httpdumps

import (
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

type handler struct {
	attachments *storage.AttachmentStore
	db          *sql.DB
}

func (h *handler) Priority() int { return 9999 }

func (h *handler) Match(r *http.Request) bool {
	// Don't capture requests that belong to a specific module (e.g., sentry@host, inspector@host).
	// HTTP dump is the catch-all for unrecognized traffic only.
	if detected := r.Header.Get("X-Buggregator-Detected-Type"); detected != "" && detected != "http-dump" {
		return false
	}
	return true
}

func (h *handler) Handle(r *http.Request) (*event.Incoming, error) {
	// A request with a replace key that matches a stored dump reuses its
	// uuid: the dump is updated in place and the old attachments go.
	replaceKey := event.NormalizeReplaceKey(r.Header.Get("X-Buggregator-Replace-Key"))
	eventUUID := storage.ReuseReplacedEvent(r.Context(), h.db, h.attachments, "http_dump_attachments",
		r.Header.Get("X-Buggregator-Detected-Project"), "http-dump", replaceKey)
	if eventUUID == "" {
		eventUUID = event.GenerateUUID()
	}

	// Headers as arrays (PSR-7 format). The detected ones are set by the
	// ingestion pipeline: the client never sent them.
	headers := make(map[string][]string)
	for k, v := range r.Header {
		if strings.HasPrefix(k, "X-Buggregator-Detected-") {
			continue
		}
		headers[k] = v
	}

	// Parse query params.
	query := make(map[string]any)
	for k, v := range r.URL.Query() {
		if len(v) == 1 {
			query[k] = v[0]
		} else {
			query[k] = v
		}
	}

	cookies := make(map[string]string)
	for _, c := range r.Cookies() {
		cookies[c.Name] = c.Value
	}

	uri := r.URL.Path
	ct := r.Header.Get("Content-Type")
	post := make(map[string]any)
	var bodyStr string
	var files []map[string]any

	if strings.Contains(ct, "multipart/form-data") {
		// Parse multipart — extract files and form fields.
		if err := r.ParseMultipartForm(10 << 20); err != nil { // 10MB max
			slog.Debug("http-dump: multipart body not parsed", "err", err)
		}
		if r.MultipartForm != nil {
			// Form values → post.
			for k, v := range r.MultipartForm.Value {
				if len(v) == 1 {
					post[k] = v[0]
				} else {
					post[k] = v
				}
			}

			// Files → store and collect metadata.
			for _, fileHeaders := range r.MultipartForm.File {
				for _, fh := range fileHeaders {
					f, err := fh.Open()
					if err != nil {
						continue
					}
					content, err := io.ReadAll(f)
					f.Close()
					if err != nil {
						continue
					}

					// The file is kept under the attachment's own uuid; the
					// sender's name is only metadata.
					attUUID := event.GenerateUUID()
					path := eventUUID + "/" + attUUID
					mime := fh.Header.Get("Content-Type")
					if mime == "" {
						mime = "application/octet-stream"
					}

					if h.attachments != nil {
						if err := h.attachments.Store(path, content); err != nil {
							slog.Error("http-dump: failed to store attachment", "err", err)
						}
					}
					if h.db != nil {
						if _, err := h.db.Exec(
							`INSERT INTO http_dump_attachments (uuid, event_uuid, name, path, size, mime) VALUES (?, ?, ?, ?, ?, ?)`,
							attUUID, eventUUID, fh.Filename, path, len(content), mime,
						); err != nil {
							slog.Error("http-dump: failed to store attachment row", "err", err)
						}
					}

					files = append(files, map[string]any{
						"uuid": attUUID,
						"name": fh.Filename,
						"size": len(content),
						"mime": mime,
						"uri":  "/api/http-dump/attachments/" + eventUUID + "/" + attUUID,
					})
				}
			}
		}
	} else {
		// Non-multipart — read body as string.
		body, _ := io.ReadAll(r.Body)
		defer r.Body.Close()
		bodyStr = string(body)

		if strings.Contains(ct, "application/x-www-form-urlencoded") {
			// The body is already read, so r.ParseForm would see nothing.
			// On a broken pair ParseQuery still returns the valid ones.
			values, _ := url.ParseQuery(bodyStr)
			for k, v := range values {
				if len(v) == 1 {
					post[k] = v[0]
				} else {
					post[k] = v
				}
			}
		} else if strings.Contains(ct, "application/json") && len(body) > 0 {
			var parsed map[string]any
			if json.Unmarshal(body, &parsed) == nil {
				post = parsed
			}
		}
	}

	if files == nil {
		files = []map[string]any{}
	}

	payload := map[string]any{
		"received_at": time.Now().Format("2006-01-02 15:04:05"),
		"host":        r.Host,
		"request": map[string]any{
			"method":  r.Method,
			"uri":     uri,
			"headers": headers,
			"body":    bodyStr,
			"query":   query,
			"post":    post,
			"cookies": cookies,
			"files":   files,
		},
	}

	b, _ := json.Marshal(payload)

	return &event.Incoming{
		UUID:       eventUUID,
		Type:       "http-dump",
		Payload:    json.RawMessage(b),
		ReplaceKey: replaceKey,
	}, nil
}
