package httpdumps

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/modules/proxy"
)

// A stored dump read back as a request that can be sent or written out again.

var errDumpNotFound = errors.New("HTTP dump not found")

const truncatedMark = "\n[truncated]" // put by the proxy after a cut body

type dumpRequest struct {
	UUID    string
	Project string
	At      time.Time
	Method  string
	URL     string
	// Direct: the request was sent to Buggregator itself (an HTTP dump or a
	// mock), so URL names Buggregator and not a real API.
	Direct  bool
	Headers http.Header // as captured
	Body    string
	// BodyLost says why Body is not what was sent; "" = it is.
	BodyLost   string
	ModelCall  bool // as the proxy saw it
	URLMasked  bool // see proxy.MaskedKey
	DurationMs float64
	Error      string
	Response   *dumpResponse
}

type dumpResponse struct {
	Status  int
	Headers http.Header
	Body    string
	Cut     *proxy.Cut // set when the answer broke off
}

type dumpPayload struct {
	Host       string  `json:"host"`
	Scheme     string  `json:"scheme"`
	URL        string  `json:"url"`
	Proxy      bool    `json:"proxy"`
	ModelCall  bool    `json:"model_call"`
	URLMasked  bool    `json:"url_masked"`
	DurationMs float64 `json:"duration_ms"`
	Error      string  `json:"error"`
	Request    struct {
		Method  string              `json:"method"`
		URI     string              `json:"uri"`
		Headers map[string][]string `json:"headers"`
		Body    string              `json:"body"`
		Query   map[string]any      `json:"query"`
		// Trap's payload format has this flag; nothing in this server sets it.
		BodyTruncated bool `json:"body_truncated"`
		BodyMasked    bool `json:"body_masked"`
	} `json:"request"`
	Response *struct {
		StatusCode int                 `json:"status_code"`
		Headers    map[string][]string `json:"headers"`
		Body       string              `json:"body"`
		Cut        *proxy.Cut          `json:"cut"`
	} `json:"response"`
	Mock *struct {
		Status    int               `json:"status"`
		Headers   map[string]string `json:"headers"`
		Body      string            `json:"body"`
		DelayMs   float64           `json:"delay_ms"`
		Forwarded *struct {
			URL string `json:"url"`
		} `json:"forwarded"`
	} `json:"mock"`
}

// loadDump reads one stored HTTP dump.
func loadDump(ctx context.Context, db *sql.DB, uuid string) (*dumpRequest, error) {
	var payload, ts string
	var project sql.NullString
	err := db.QueryRowContext(ctx, `SELECT payload, timestamp, project FROM events WHERE uuid = ? AND type = 'http-dump'`, uuid).
		Scan(&payload, &ts, &project)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", errDumpNotFound, uuid)
	}
	if err != nil {
		return nil, err
	}
	d, err := parseDump([]byte(payload))
	if err != nil {
		return nil, fmt.Errorf("HTTP dump %s: %w", uuid, err)
	}
	sec, _ := strconv.ParseFloat(ts, 64)
	d.UUID, d.Project, d.At = uuid, project.String, time.UnixMicro(int64(sec*1e6)).UTC()
	return d, nil
}

func parseDump(raw []byte) (*dumpRequest, error) {
	var p dumpPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	d := &dumpRequest{
		Method: strings.ToUpper(p.Request.Method), Headers: http.Header{},
		Body: p.Request.Body, ModelCall: p.ModelCall, URLMasked: p.URLMasked, DurationMs: p.DurationMs, Error: p.Error,
	}
	if d.Method == "" {
		d.Method = http.MethodGet
	}
	for k, v := range p.Request.Headers {
		d.Headers[http.CanonicalHeaderKey(k)] = v
	}

	switch {
	case p.URL != "":
		d.URL = p.URL
	case p.Mock != nil && p.Mock.Forwarded != nil && p.Mock.Forwarded.URL != "":
		d.URL = p.Mock.Forwarded.URL
	default:
		d.URL = dumpURL(&p)
		d.Direct = !p.Proxy
	}

	switch {
	case d.Body == "" && strings.Contains(strings.ToLower(d.Headers.Get("Content-Type")), "multipart/"):
		d.BodyLost = "a multipart upload is stored as fields and files, not as the body that was sent"
	case p.Request.BodyTruncated:
		d.BodyLost = "only the start of the body was stored"
	case strings.HasSuffix(d.Body, truncatedMark):
		d.BodyLost = fmt.Sprintf("only the first %d KB of the body were stored", proxy.MaxCapturedBody>>10)
	case p.Request.BodyMasked:
		d.BodyLost = "a key in the body is stored masked"
	case strings.ContainsRune(d.Body, '\uFFFD'):
		d.BodyLost = "the body is binary and is not stored byte for byte"
	}

	switch {
	case p.Response != nil:
		h := http.Header{}
		for k, v := range p.Response.Headers {
			h[http.CanonicalHeaderKey(k)] = v
		}
		d.Response = &dumpResponse{Status: p.Response.StatusCode, Headers: h, Body: p.Response.Body, Cut: p.Response.Cut}
	case p.Mock != nil && p.Mock.Status != 0:
		h := http.Header{}
		for k, v := range p.Mock.Headers {
			h.Set(k, v)
		}
		d.Response = &dumpResponse{Status: p.Mock.Status, Headers: h, Body: p.Mock.Body}
		d.DurationMs = p.Mock.DelayMs
	}
	return d, nil
}

// dumpURL rebuilds the URL of a dump stored without one.
func dumpURL(p *dumpPayload) string {
	u := url.URL{Scheme: p.Scheme, Host: p.Host, Path: "/" + strings.TrimPrefix(p.Request.URI, "/")}
	if u.Scheme == "" {
		u.Scheme = "http"
	}
	if u.Scheme == "https" {
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}
	q := url.Values{}
	for k, v := range p.Request.Query {
		switch x := v.(type) {
		case []any:
			for _, item := range x {
				q.Add(k, fmt.Sprint(item))
			}
		default:
			q.Set(k, fmt.Sprint(x))
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// exportHeaders is the captured headers for a copy of the request. A request
// sent to Buggregator itself keeps the ones that name its type and project:
// without them the copy is not stored, or lands in another project. A copy for
// a real API carries none of Buggregator's.
func (d *dumpRequest) exportHeaders() http.Header {
	if !d.Direct {
		return withoutOwnHeaders(d.Headers)
	}
	h := d.Headers.Clone()
	for k := range h {
		if strings.HasPrefix(k, "X-Buggregator-Detected-") {
			h.Del(k) // the pipeline's, in dumps stored before 2.24
		}
	}
	return h
}

// withoutOwnHeaders is h without the headers meant for Buggregator.
func withoutOwnHeaders(h http.Header) http.Header {
	h = h.Clone()
	for k := range h {
		if strings.HasPrefix(k, "X-Buggregator-") {
			h.Del(k)
		}
	}
	if user, _, ok := (&http.Request{Header: h}).BasicAuth(); ok && (user == "mock" || user == "http-dump") {
		h.Del("Authorization") // names the project, as in forwardHeaders
	}
	return h
}

// sendable drops from h, in place, what a client does not set itself to repeat
// a request: the hop-by-hop headers and the ones it works out (Host,
// Content-Length). Content-Encoding goes too: the stored body is decoded.
func sendable(h http.Header) http.Header {
	proxy.RemoveHopHeaders(h)
	h.Del("Host")
	h.Del("Content-Length")
	h.Del("Content-Encoding")
	h.Del("Proxy-Connection")
	return h
}

// headerPairs lists headers in a stable order, one pair per value.
func headerPairs(h http.Header) [][2]string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out [][2]string
	for _, k := range keys {
		for _, v := range h[k] {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}
