package httpdumps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Export writes captured requests in formats other tools read: a curl
// command, an .http file (JetBrains IDEs, VS Code REST Client) or HAR 1.2
// (browser dev tools, Postman, Insomnia).

const (
	ExportCurl = "curl"
	ExportHTTP = "http"
	ExportHAR  = "har"

	maxExportDumps = 100
)

var errExportInput = errors.New("invalid export")

// export writes the dumps in the given order and returns the text and its
// content type.
func (m *Module) export(ctx context.Context, format string, uuids []string) ([]byte, string, error) {
	switch format {
	case ExportCurl, ExportHTTP, ExportHAR:
	default:
		return nil, "", fmt.Errorf("%w: format must be curl, http or har", errExportInput)
	}
	if len(uuids) == 0 {
		return nil, "", fmt.Errorf("%w: give uuids", errExportInput)
	}
	if len(uuids) > maxExportDumps {
		return nil, "", fmt.Errorf("%w: at most %d requests at once", errExportInput, maxExportDumps)
	}
	dumps := make([]*dumpRequest, 0, len(uuids))
	for _, id := range uuids {
		d, err := loadDump(ctx, m.db, id)
		if err != nil {
			return nil, "", err
		}
		dumps = append(dumps, d)
	}
	if format == ExportHAR {
		out, err := json.MarshalIndent(harOf(dumps), "", "  ")
		return append(out, '\n'), "application/json", err
	}
	write, sep := curlCommand, "\n"
	if format == ExportHTTP {
		write, sep = httpFileRequest, "\n###\n\n"
	}
	parts := make([]string, len(dumps))
	for i, d := range dumps {
		parts[i] = write(d)
	}
	return []byte(strings.Join(parts, sep)), "text/plain; charset=utf-8", nil
}

func (m *Module) serveExport(w http.ResponseWriter, r *http.Request) {
	var uuids []string
	for _, id := range strings.Split(r.URL.Query().Get("uuids"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			uuids = append(uuids, id)
		}
	}
	format := strings.ToLower(r.URL.Query().Get("format"))
	out, contentType, err := m.export(r.Context(), format, uuids)
	if err != nil {
		dumpFail(w, err)
		return
	}
	name := map[string]string{ExportCurl: "request.sh", ExportHTTP: "requests.http", ExportHAR: "requests.har"}[format]
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(out)
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote quotes s for sh, bash and zsh.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// oneLine keeps captured text inside a one-line comment.
func oneLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

func curlCommand(d *dumpRequest) string {
	var b strings.Builder
	if d.BodyLost != "" {
		fmt.Fprintf(&b, "# The body is not included: %s\n", oneLine(d.BodyLost))
	}
	b.WriteString("curl")
	hasBody := d.Body != "" && d.BodyLost == ""
	switch {
	case d.Method == http.MethodHead:
		b.WriteString(" --head")
	case d.Method == http.MethodGet && !hasBody, d.Method == http.MethodPost && hasBody:
		// curl's own choice.
	default:
		b.WriteString(" -X " + shellQuote(d.Method))
	}
	if strings.ContainsAny(d.URL, "[]{}") {
		b.WriteString(" --globoff")
	}
	b.WriteString(" " + shellQuote(d.URL))

	h := sendable(d.exportHeaders())
	if h.Get("Accept-Encoding") != "" {
		h.Del("Accept-Encoding")
		b.WriteString(" \\\n  --compressed")
	}
	for _, kv := range headerPairs(h) {
		line := kv[0] + ": " + kv[1]
		if kv[1] == "" {
			line = kv[0] + ";" // curl's way to send an empty header
		}
		b.WriteString(" \\\n  -H " + shellQuote(line))
	}
	if hasBody {
		if h.Get("Content-Type") == "" {
			b.WriteString(" \\\n  -H 'Content-Type:'") // else curl adds a form type
		}
		b.WriteString(" \\\n  --data-raw " + shellQuote(d.Body))
	}
	b.WriteString("\n")
	return b.String()
}

// httpFileSyntax finds body text an .http file would act on: a request
// separator (###), a local file (< path, <@ path, <> path), a response script
// (> …) or a variable ({{…}}). The format has no escape for them. Editors
// count Unicode spaces as spaces too, so "<" is harmless only when it opens an
// XML or HTML tag.
var httpFileSyntax = regexp.MustCompile(`(?:^|[\r\n])[\s\v\p{Z}\x{FEFF}]*(?:###|<(?:[^A-Za-z/?!]|$)|>)|\{\{`)

func httpFileRequest(d *dumpRequest) string {
	// "#" is valid in a method and in a header name.
	if strings.HasPrefix(d.Method, "#") {
		return "# The request is not included: .http files read its method as a comment or a separator\n"
	}
	var b strings.Builder
	lost := d.BodyLost
	if lost == "" && httpFileSyntax.MatchString(d.Body) {
		lost = "it has text that .http files read as commands or variables, export it as curl"
	}
	if lost != "" {
		fmt.Fprintf(&b, "# The body is not included: %s\n", oneLine(lost))
	}
	var headers strings.Builder
	for _, kv := range headerPairs(sendable(d.exportHeaders())) {
		if strings.HasPrefix(kv[0], "#") || strings.Contains(kv[1], "{{") {
			fmt.Fprintf(&b, "# The header %s is not included: .http files read it as a comment or a variable\n", oneLine(kv[0]))
			continue
		}
		fmt.Fprintf(&headers, "%s: %s\n", kv[0], kv[1])
	}
	fmt.Fprintf(&b, "%s %s\n%s", d.Method, strings.ReplaceAll(d.URL, "{{", "%7B%7B"), headers.String())
	if d.Body != "" && lost == "" {
		b.WriteString("\n" + strings.TrimSuffix(d.Body, "\n") + "\n")
	}
	return b.String()
}

// HAR 1.2, http://www.softwareishard.com/blog/har-12-spec/

type harNameValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type harPostData struct {
	MimeType string         `json:"mimeType"`
	Params   []harNameValue `json:"params"`
	Text     string         `json:"text"`
	Comment  string         `json:"comment,omitempty"`
}

type harRequest struct {
	Method      string         `json:"method"`
	URL         string         `json:"url"`
	HTTPVersion string         `json:"httpVersion"`
	Cookies     []harNameValue `json:"cookies"`
	Headers     []harNameValue `json:"headers"`
	QueryString []harNameValue `json:"queryString"`
	PostData    *harPostData   `json:"postData,omitempty"`
	HeadersSize int            `json:"headersSize"`
	BodySize    int            `json:"bodySize"`
}

type harContent struct {
	Size     int    `json:"size"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
}

type harResponse struct {
	Status      int            `json:"status"`
	StatusText  string         `json:"statusText"`
	HTTPVersion string         `json:"httpVersion"`
	Cookies     []harNameValue `json:"cookies"`
	Headers     []harNameValue `json:"headers"`
	Content     harContent     `json:"content"`
	RedirectURL string         `json:"redirectURL"`
	HeadersSize int            `json:"headersSize"`
	BodySize    int            `json:"bodySize"`
	Comment     string         `json:"comment,omitempty"`
}

type harEntry struct {
	StartedDateTime string             `json:"startedDateTime"`
	Time            float64            `json:"time"`
	Request         harRequest         `json:"request"`
	Response        harResponse        `json:"response"`
	Cache           struct{}           `json:"cache"`
	Timings         map[string]float64 `json:"timings"`
}

func harOf(dumps []*dumpRequest) map[string]any {
	entries := make([]harEntry, len(dumps))
	for i, d := range dumps {
		entries[i] = harEntryOf(d)
	}
	return map[string]any{"log": map[string]any{
		"version": "1.2",
		"creator": map[string]string{"name": "Buggregator", "version": "2"},
		"entries": entries,
	}}
}

func harHeaders(h http.Header) []harNameValue {
	out := []harNameValue{}
	for _, kv := range headerPairs(h) {
		out = append(out, harNameValue{kv[0], kv[1]})
	}
	return out
}

func harCookies(cookies []*http.Cookie) []harNameValue {
	out := []harNameValue{}
	for _, c := range cookies {
		out = append(out, harNameValue{c.Name, c.Value})
	}
	return out
}

func harEntryOf(d *dumpRequest) harEntry {
	req := harRequest{
		Method: d.Method, URL: d.URL, HTTPVersion: "HTTP/1.1",
		Cookies: harCookies((&http.Request{Header: d.Headers}).Cookies()),
		Headers: harHeaders(d.exportHeaders()), QueryString: []harNameValue{},
		HeadersSize: -1, BodySize: len(d.Body),
	}
	if u, err := url.Parse(d.URL); err == nil {
		for _, kv := range headerPairs(http.Header(u.Query())) {
			req.QueryString = append(req.QueryString, harNameValue{kv[0], kv[1]})
		}
	}
	if d.Body != "" || d.BodyLost != "" {
		req.PostData = &harPostData{MimeType: d.Headers.Get("Content-Type"), Params: []harNameValue{}, Text: d.Body}
		if d.BodyLost != "" {
			req.PostData.Text, req.BodySize = "", -1
			req.PostData.Comment = "not included: " + d.BodyLost
		}
	}

	resp := harResponse{
		HTTPVersion: "HTTP/1.1", Cookies: []harNameValue{}, Headers: []harNameValue{},
		HeadersSize: -1, BodySize: -1, Comment: d.Error,
		Content: harContent{MimeType: "x-unknown"},
	}
	if r := d.Response; r != nil {
		resp.Status, resp.StatusText = r.Status, http.StatusText(r.Status)
		resp.Cookies = harCookies((&http.Response{Header: r.Headers}).Cookies())
		resp.Headers, resp.RedirectURL = harHeaders(r.Headers), r.Headers.Get("Location")
		resp.Content = harContent{Size: len(r.Body), MimeType: r.Headers.Get("Content-Type"), Text: r.Body}
		if r.Cut != nil && resp.Comment == "" {
			resp.Comment = fmt.Sprintf("not whole, cut by the %s: %s", r.Cut.By, r.Cut.Error)
		}
	}

	// The dump is stored when the exchange is over.
	started := d.At.Add(-time.Duration(d.DurationMs * float64(time.Millisecond)))
	return harEntry{
		StartedDateTime: started.Format("2006-01-02T15:04:05.000Z07:00"), Time: d.DurationMs,
		Request: req, Response: resp,
		Timings: map[string]float64{"send": 0, "wait": d.DurationMs, "receive": 0},
	}
}
