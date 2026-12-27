package smtp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// BenchmarkMailPreview: what one mail of GET /api/events/preview costs after
// it is read from the database: a 60 KB newsletter and a file of the size.
func BenchmarkMailPreview(b *testing.B) {
	body := "<html><head><style>" + strings.Repeat(".a{color:#fff}\n", 1000) + "</style></head><body>" +
		strings.Repeat(`<table><tr><td style="padding:0 12px" class="cell">Trail running shoes, 84.50 EUR</td></tr></table>`+"\n", 450) + "</body></html>"
	for _, size := range []int{0, 200 << 10, 2 << 20} {
		raw := "From: a@b.c\r\nSubject: hi\r\nX-Trace-Id: 0123456789abcdef0123456789abcdef\r\n\r\n" + body +
			strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2\r\n", size/68)
		payload, _ := json.Marshal(ParsedEmail{Subject: "hi", From: []EmailAddress{{Email: "a@b.c"}}, HTML: body, Raw: raw})
		previews := event.NewPreviewRegistry()
		previews.Register("smtp", &previewMapper{})
		b.Run(fmt.Sprintf("file=%dKB", size>>10), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				previews.BuildPreview(event.Event{UUID: "u", Type: "smtp", Payload: payload})
			}
		})
	}
}

// BenchmarkMailAPI: the testing API over 1000 stored mails with a 200 KB file.
func BenchmarkMailAPI(b *testing.B) {
	db, err := storage.OpenPooled(filepath.Join(b.TempDir(), "bench.db")+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", 4)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		b.Fatal(err)
	}
	if err := m.Run(); err != nil {
		b.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	raw := strings.Repeat("QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVphYmNkZWZnaGlqa2xtbm9wcXJzdHV2\r\n", 200<<10/68)
	for i := range 1000 {
		payload, _ := json.Marshal(ParsedEmail{Subject: fmt.Sprintf("Order %d", i), To: []EmailAddress{{Email: "a@b.c"}}, Text: "hi", Raw: raw})
		if err := store.Store(b.Context(), event.Event{UUID: fmt.Sprintf("m%d", i), Type: "smtp", Payload: payload, Timestamp: float64(1700000000 + i), Project: "default"}); err != nil {
			b.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	mod := New("", nil, db)
	mod.RegisterRoutes(mux, store)
	mod.RegisterProtectedRoutes(mux, func(next http.Handler) http.Handler { return next })

	for _, path := range []string{"stats", "messages?limit=20", "messages?limit=20&subject_regex=^Order", "messages/wait?subject=Order+999"} {
		b.Run(path, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/smtp/"+path, nil))
				if w.Code != 200 {
					b.Fatal(w.Code, w.Body)
				}
			}
		})
	}
}
