package http

import (
	"encoding/json"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
)

const (
	// Internal headers set by the ingestion pipeline for handler matching.
	HeaderDetectedType    = "X-Buggregator-Detected-Type"
	HeaderDetectedProject = "X-Buggregator-Detected-Project"
	// HeaderReplaceKey: an event with this key replaces the stored event of
	// the same project and type with the same key (see event.Incoming).
	HeaderReplaceKey = "X-Buggregator-Replace-Key"
)

// IngestionPipeline tries each registered handler in priority order.
// Requests that aren't claimed by any module are served as static frontend files.
type IngestionPipeline struct {
	handlers     []module.HTTPIngestionHandler
	eventService *EventService
	frontend     http.Handler
}

func NewIngestionPipeline(handlers []module.HTTPIngestionHandler, es *EventService, frontendFS fs.FS) *IngestionPipeline {
	fileServer := http.FileServer(http.FS(frontendFS))
	return &IngestionPipeline{
		handlers:     handlers,
		eventService: es,
		frontend:     fileServer,
	}
}

func (p *IngestionPipeline) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The detected headers are the pipeline's own: drop any a client sent, so
	// only detection below sets them (a client names its project with
	// X-Buggregator-Project or the DSN).
	r.Header.Del(HeaderDetectedType)
	r.Header.Del(HeaderDetectedProject)

	// Detect event type from userinfo/headers/basic-auth.
	detected := detectEventType(r)
	if detected != nil {
		r.Header.Set(HeaderDetectedType, detected.Type)
		if detected.Project != "" {
			r.Header.Set(HeaderDetectedProject, detected.Project)
		}
	}

	// Determine if this request should be processed by ingestion handlers.
	// POST/PUT always go through ingestion.
	// Other methods go through only if event type was explicitly detected
	// (e.g., http-dump@host sends GET/PATCH/DELETE that should be captured).
	shouldIngest := r.Method == http.MethodPost || r.Method == http.MethodPut || detected != nil

	if shouldIngest {
		// If the event type was explicitly detected (e.g., sentry@host in DSN),
		// only handlers that match the detected type should process the request.
		// This prevents the catch-all HTTP dump from capturing SDK-specific traffic.
		detectedType := r.Header.Get(HeaderDetectedType)

		for _, h := range p.handlers {
			if !h.Match(r) {
				continue
			}

			incoming, err := h.Handle(r)
			if err != nil {
				slog.Error("ingestion handler error", "err", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if incoming == nil {
				// The handler matched but chose not to produce a canonical event
				// (e.g., Sentry transaction/spans/logs stored in structured tables only).
				// If the event type was explicitly detected, stop the pipeline — don't
				// fall through to lower-priority handlers like HTTP dump.
				if detectedType != "" {
					writeIngestionResponse(w, detectedType, "")
					return
				}
				continue
			}

			if incoming.NoEvent {
				if incoming.Respond != nil {
					incoming.Respond(w)
				} else {
					writeIngestionResponse(w, incoming.Type, "")
				}
				return
			}

			for _, inc := range append([]*event.Incoming{incoming}, incoming.More...) {
				if inc.Project == "" {
					inc.Project = r.Header.Get(HeaderDetectedProject)
				}
				// The header names one event: a batch under one key would
				// keep only its last message.
				if inc.ReplaceKey == "" && len(incoming.More) == 0 {
					inc.ReplaceKey = r.Header.Get(HeaderReplaceKey)
				}
				if err := p.eventService.HandleIncoming(r.Context(), inc); err != nil {
					slog.Error("failed to store event", "err", err)
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
			}

			if incoming.Respond != nil {
				incoming.Respond(w)
				return
			}
			writeIngestionResponse(w, incoming.Type, incoming.UUID)
			return
		}
	}

	// Serve frontend static files.
	path := r.URL.Path
	if path != "/" && !strings.Contains(path, ".") {
		r.URL.Path = "/"
	}
	p.frontend.ServeHTTP(w, r)
}

// writeIngestionResponse writes an ingestion acknowledgement. Sentry SDKs
// inspect the body for {"id":"..."} to confirm successful delivery — returning
// {"status":true} works for most SDKs but trips some validators. Other modules
// stick with the legacy shape.
func writeIngestionResponse(w http.ResponseWriter, eventType, eventID string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if eventType == "sentry" {
		_ = json.NewEncoder(w).Encode(map[string]string{"id": eventID})
		return
	}
	_, _ = w.Write([]byte(`{"status":true}`))
}
