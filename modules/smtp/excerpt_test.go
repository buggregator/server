package smtp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"golang.org/x/text/encoding/charmap"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func previewOf(t testing.TB, m event.PreviewMapper, ev event.Event) map[string]any {
	t.Helper()
	r := event.NewPreviewRegistry()
	r.Register("smtp", m)
	var out map[string]any
	if err := json.Unmarshal(r.BuildPreview(ev).Payload, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPreview_Excerpt(t *testing.T) {
	head := "From: a@b.c\r\nTo: d@e.f\r\nSubject: hi\r\nMIME-Version: 1.0\r\n"
	koi8, _ := charmap.KOI8R.NewEncoder().String("<p>Привет, Анна!</p><p>Код 4821</p>")
	cases := []struct {
		name, raw, want string
		html            bool
	}{
		{"text", head + "\r\nHi  Anna,\r\n\r\n\r\n\r\nline one\r\nline two\r\n\r\n", "Hi Anna,\n\nline one\nline two", false},
		{"html", fixture(t, "preheader-html.eml"),
			"Good news, Anna & Tom!\n\nYour order NW-20418 left the warehouse.\nIt weighs < 2 kg.\n\nCafé crème: 4.50 €\n\nShoes 84.50", true},
		{"both: the text wins", fixture(t, "watch.eml"), "Your order shipped.", true},
		{"blank text, html", head + "Content-Type: multipart/alternative; boundary=B\r\n\r\n--B\r\nContent-Type: text/plain\r\n\r\n \r\n\r\n--B\r\nContent-Type: text/html\r\n\r\n<p>Real</p>\r\n--B--\r\n", "Real", true},
		{"koi8-r in base64", head + "Content-Type: text/html; charset=koi8-r\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			base64.StdEncoding.EncodeToString([]byte(koi8)), "Привет, Анна!\n\nКод 4821", true},
		{"latin1 quoted-printable", head + "Content-Type: text/plain; charset=ISO-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nGr=FC=DFe", "Grüße", false},
		{"empty", head + "\r\n", "", false},
		{"pictures only", head + "Content-Type: text/html\r\n\r\n<img src=\"a.png\">", "", true},
		{"invitation with a text", fixture(t, "google-invite.eml"), "You have been invited to Release sync.", true},
		{"invitation alone", head + "Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nSUMMARY:Sync\r\nDESCRIPTION:Agenda\\nDocs\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", "Agenda\nDocs", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, _, err := parseEmail([]byte(tc.raw), nil)
			if err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(p)
			got := previewOf(t, &previewMapper{}, event.Event{Type: "smtp", Payload: payload})
			if text, _ := got["excerpt"].(string); text != tc.want {
				t.Errorf("excerpt\n%q, want\n%q", text, tc.want)
			}
			if _, there := got["excerpt"]; there != (tc.want != "") {
				t.Errorf("excerpt there: %v", there)
			}
			if got["has_html"] != tc.html {
				t.Errorf("has_html %v", got["has_html"])
			}
		})
	}
}

func TestHTMLText(t *testing.T) {
	for in, want := range map[string]string{
		`a <b>b</b>c`:                            "a bc",
		`1 < 2 and 3 > 2`:                        "1 < 2 and 3 > 2",
		`x<div hidden>no</div>y`:                 "xy",
		`<div data-hidden="1">yes</div>`:         "yes",
		`<p style="opacity:0.8">yes</p>`:         "yes",
		`<p style="opacity:0">no</p>yes`:         "yes",
		`<p style='max-height:0'>no</p>yes`:      "yes",
		`<a href="x?a>b">link</a>`:               "link",
		`<ul><li>one<li>two</ul>end`:             "one\ntwo\n\nend",
		`Hi,<br><br />one<br>two`:                "Hi,\n\none\ntwo",
		`<address>a</address>b`:                  "a\nb",
		`<style>a</styles>b</STYLE >c`:           "c",
		`<style>p{}</style>a<STYLE>b`:            "a",
		`<div style="display:none">never closed`: "",
		"می\u200cخواهم \u200c":                   "می\u200cخواهم",
	} {
		if got := htmlText(in, 1000); got != want {
			t.Errorf("%s\n%q, want %q", in, got, want)
		}
	}
}

func TestExcerpt_Cut(t *testing.T) {
	payload, _ := json.Marshal(ParsedEmail{Text: strings.Repeat("Привет ", 5000)})
	text := previewOf(t, &previewMapper{}, event.Event{Type: "smtp", Payload: payload})["excerpt"].(string)
	if n := utf8.RuneCountInString(text); n < 560 || n > excerptLen+1 || !strings.HasSuffix(text, "Привет…") {
		t.Errorf("%d characters: …%q", n, text[len(text)-40:])
	}
	// Text that starts after more than one window of styles.
	payload, _ = json.Marshal(ParsedEmail{HTML: "<style>" + strings.Repeat("a{}", 100_000) + "</style><p>Hello</p>"})
	if got := previewOf(t, &previewMapper{}, event.Event{Type: "smtp", Payload: payload})["excerpt"]; got != "Hello" {
		t.Errorf("after a long stylesheet: %v", got)
	}
}

// The payload is split without decoding it, the same as encoding/json does.
func TestPayloadFields(t *testing.T) {
	for _, in := range []string{
		`{}`, ` { "a" : 1 , "b":null,"c":[{"x":"]}"},"y"],"d":"q\\\"}","e":{"f":{}},"g":-1.5}`, `{"a":true}`, `{"a":"\\"}`,
	} {
		got, ok := scanFields([]byte(in))
		var want map[string]json.RawMessage
		if err := json.Unmarshal([]byte(in), &want); err != nil {
			t.Fatal(err)
		}
		if !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %s, want %s", in, ok, got, want)
		}
	}
	for _, in := range []string{``, `[]`, `{`, `{"a"`, `{"a":`, `{"a":}`, `{"a":"x`, `{"a":1`, `{"a":1,`, `null`} {
		if f, ok := scanFields([]byte(in)); ok {
			t.Errorf("%s: read as %s", in, f)
		}
	}
	// A cut never splits a character or an escape.
	v, _ := json.Marshal(strings.Repeat(`é"<\`, 50))
	for n := 0; n < len(v)+2; n++ {
		s, whole := stringStart(v, n)
		if !strings.HasPrefix(strings.Repeat(`é"<\`, 50), s) || whole != (len(s) == 250) {
			t.Fatalf("n=%d: %q whole=%v", n, s, whole)
		}
	}
}

func mailStore(t testing.TB, dsn string) (*storage.SQLiteStore, *backend, *Module) {
	t.Helper()
	db, err := storage.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	files := storage.NewAttachmentStore("memory", "")
	mod := New("", files, db)
	previews := event.NewPreviewRegistry()
	previews.Register("smtp", mod.PreviewMapper())
	store := storage.NewSQLiteStore(db)
	store.SetSearchFunc(previews.SearchText)
	es := serverhttp.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	return store, &backend{eventService: es, attachments: files, db: db}, mod
}

func TestPreview_Attachments(t *testing.T) {
	store, b, mod := mailStore(t, ":memory:")
	raw := "From: a@b.c\r\nTo: d@e.f\r\nSubject: hi\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n" +
		"--B\r\nContent-Type: text/html\r\n\r\n<p>Hello</p><img src=\"cid:logo\">\r\n" +
		"--B\r\nContent-Type: image/png\r\nContent-ID: <logo>\r\nContent-Disposition: inline; filename=logo.png\r\n\r\nPNG\r\n"
	for _, name := range []string{"=?utf-8?B?0YHRh9GR0YIucGRm?=", "2.pdf", "3.pdf", "4.pdf", "5.pdf", "6.pdf"} {
		raw += "--B\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"" + name + "\"\r\n\r\nPDF\r\n"
	}
	if err := (&session{backend: b}).Data(strings.NewReader(raw + "--B--\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := (&session{backend: b}).Data(strings.NewReader("Subject: none\r\n\r\ntext")); err != nil {
		t.Fatal(err)
	}
	evs, err := store.FindAll(context.Background(), event.FindOptions{Type: "smtp"})
	if err != nil || len(evs) != 2 {
		t.Fatalf("%d mails, %v", len(evs), err)
	}
	for _, ev := range evs {
		p := previewOf(t, mod.PreviewMapper(), ev)
		if p["subject"] == "none" {
			if a, there := p["attachments"]; there {
				t.Errorf("no files, attachments %v", a)
			}
			continue
		}
		want := map[string]any{"count": 6.0, "names": []any{"счёт.pdf", "2.pdf", "3.pdf", "4.pdf", "5.pdf"}}
		if !reflect.DeepEqual(p["attachments"], want) {
			t.Errorf("attachments %v, want %v", p["attachments"], want)
		}
	}
}

// GET /api/events?q= and the search field of the feed find a mail by its text.
func TestSearch_FindsMailByText(t *testing.T) {
	store, b, mod := mailStore(t, ":memory:")
	to := make([]string, 400)
	for i := range to {
		to[i] = fmt.Sprintf("person%d@example.com", i)
	}
	for _, raw := range []string{
		fixture(t, "preheader-html.eml"),
		"To: " + strings.Join(to, ", ") + "\r\nSubject: newsletter\r\n\r\nWinter boots are\r\nhalf price\r\n",
	} {
		if err := (&session{backend: b}).Data(strings.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for q, want := range map[string]int{"NW-20418 warehouse": 1, "CAFÉ": 1, "half price": 1, "boots newsletter": 1, "teaser": 0, "DOCTYPE": 0} {
		evs, err := store.FindAll(context.Background(), event.FindOptions{Type: "smtp", Search: q})
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != want {
			t.Errorf("q=%s: %d mails, want %d", q, len(evs), want)
		}
	}
	evs, _ := store.FindAll(context.Background(), event.FindOptions{Type: "smtp", Search: "newsletter"})
	text := mod.PreviewMapper().ToSearchableText(evs[0].Payload)
	if !strings.Contains(text, "boots are half price") || !strings.Contains(text, "person399@example.com") {
		t.Errorf("searchable text …%q", text[max(0, len(text)-80):])
	}
	payload, _ := json.Marshal(ParsedEmail{Subject: "big", Text: strings.Repeat("слово ", 100_000)})
	if n := len(mod.PreviewMapper().ToSearchableText(payload)); n > event.MaxSearchTextLen {
		t.Errorf("searchable text of a big mail: %d bytes", n)
	}
}

// A broken mail must not stall the list: reading it takes time in proportion
// to its size. Quadratic, one of these takes minutes.
func TestHTMLText_BrokenIsFast(t *testing.T) {
	const size = 2 << 20
	for _, tc := range []struct{ open, unit string }{
		{"<style>", "</a "}, {"<style>", "</stylex "}, {"<script>", "</"}, {"", "<"}, {"", "</ "}, {"", "<!--"}, {"", "<a "},
		{"<div hidden>", "<div>"}, {"", `<p style="`}, {"", "&"}, {"<i ", ` style="`},
	} {
		start := time.Now()
		htmlText(tc.open+strings.Repeat(tc.unit, size/len(tc.unit)), 4000)
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s%s…: %s", tc.open, tc.unit, d)
		}
	}
}
