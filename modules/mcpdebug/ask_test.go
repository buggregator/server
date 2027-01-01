package mcpdebug

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A server that repeats the key does not get it stored or shown.
func TestRefresh_KeyRepeated(t *testing.T) {
	const key = "zebra-4417/quartz"
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("me:"+key))
	f := newFake()
	says := func(w http.ResponseWriter, status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	for name, tt := range map[string]struct {
		header, value string
		status        int
		h             http.HandlerFunc
	}{
		"a page": {"X-Api-Key", key, 502, func(w http.ResponseWriter, _ *http.Request) { says(w, 403, "the key "+key+" is not allowed here") }},
		"an error": {"Authorization", "Bearer " + key, 502, func(w http.ResponseWriter, _ *http.Request) {
			says(w, 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"no `+strings.ReplaceAll(key, "/", `\/`)+` here"}}`)
		}},
		"the password": {"Authorization", basic, 502, func(w http.ResponseWriter, _ *http.Request) {
			says(w, 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32001,"message":"wrong: `+key+`"}}`)
		}},
		"a short password": {"Authorization", "Basic " + base64.StdEncoding.EncodeToString([]byte("me:zebra7")), 502, func(w http.ResponseWriter, _ *http.Request) {
			says(w, 403, "wrong password zebra7")
		}},
		"a redirect": {"X-Api-Key", key, 502, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.2:1/"+key, http.StatusTemporaryRedirect)
		}},
		"versions": {"X-Api-Key", key, 502, func(w http.ResponseWriter, _ *http.Request) {
			says(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"supportedVersions":["`+key+`"]}}`)
		}},
		// The cursor goes back to the server as it was.
		"a list": {"X-Api-Key", key, 200, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "tools/list") {
				page := `{"tools":[{"name":"one","description":"for ` + key + `"}],"nextCursor":"2 ` + key + `"}`
				if strings.Contains(string(body), `"cursor":"2 `+key+`"`) {
					page = `{"tools":[{"name":"two"}]}`
				}
				var m struct{ ID json.RawMessage }
				_ = json.Unmarshal(body, &m)
				answerJSONBody(w, 200, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, m.ID, page))
				return
			}
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			f.ServeHTTP(w, r)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := shop(t, tt.h)
			got := s.refresh(fmt.Sprintf(`{%q:%q}`, tt.header, tt.value), tt.status)
			if strings.Contains(fmt.Sprint(got), "zebra") {
				t.Errorf("shown: %v", got)
			}
			if tt.status == 200 {
				check(t, got, 2, "lists", "tools", "count")
				check(t, s.list("servers/" + s.id() + "/tools")[0], "for ***", "description")
			}
			s.m.rec.queue.Flush()
			for _, table := range []string{"mcp_parts WHERE body", "mcp_calls WHERE args_start || answer_start || error", "mcp_lists WHERE items", "mcp_servers WHERE url || target || title || version"} {
				if n := s.count(`SELECT COUNT(*) FROM ` + table + ` LIKE '%zebra%'`); n != 0 {
					t.Errorf("stored: %s", table)
				}
			}
		})
	}
}

// Some servers pack an answer though nobody asked for it.
func TestRefresh_Packed(t *testing.T) {
	f := newFake()
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		f.ServeHTTP(rec, r)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(rec.Code)
		zw := gzip.NewWriter(w)
		_, _ = zw.Write(rec.Body.Bytes())
		_ = zw.Close()
	})
	check(t, s.refresh(`{}`, 200), 2, "lists", "tools", "count")
}

// Two protocols are tried: the person reads the error that says more.
func TestRefresh_WhichError(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "server/discover") {
			answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"supportedVersions":["2027-01-01"],"capabilities":{}}}`)
			return
		}
		answerJSONBody(w, 404, `{"jsonrpc":"2.0","id":2,"error":{"code":-32601,"message":"Method not found"}}`)
	})
	if text, _ := s.refresh(`{}`, 502)["message"].(string); !strings.Contains(text, "2027-01-01") {
		t.Errorf("only a newer version: %s", text)
	}

	// Silent first, then it says what is wrong.
	old := tryTime
	tryTime = 100 * time.Millisecond
	defer func() { tryTime = old }()
	s = shop(t, func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "server/discover") {
			<-r.Context().Done()
			return
		}
		answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":2,"error":{"code":-32001,"message":"this project is suspended"}}`)
	})
	check(t, s.refresh(`{}`, 502), "this project is suspended", "message")
	tryTime = old

	f := newFake()
	s = shop(t, f.ServeHTTP)
	s.refresh(`{}`, 200)
	f.mu.Lock()
	f.fails = "server/discover"
	f.mu.Unlock()
	check(t, s.refresh(`{}`, 502), "it broke", "message")
}

// A legacy server may say nothing to a method it does not know.
func TestRefresh_SilentLegacy(t *testing.T) {
	old := tryTime
	tryTime = 100 * time.Millisecond
	defer func() { tryTime = old }()
	f := newFake()
	f.legacy = true
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "server/discover") {
			<-r.Context().Done()
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		f.ServeHTTP(w, r)
	})
	check(t, s.refresh(`{}`, 200), 2, "lists", "tools", "count")
}
