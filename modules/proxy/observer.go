package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
)

// Observer looks at proxied exchanges beside the HTTP dump: the LLM inspector
// (modules/genai) reads model calls this way. It never changes what the client
// or the server gets.
type Observer interface {
	// Observe is asked before a request goes upstream; nil means the
	// exchange is of no interest.
	Observe(r *http.Request) Exchange
}

// Exchange receives a copy of one proxied exchange. Its writers must not fail
// or block: they run on the way of the client's bytes.
type Exchange interface {
	// RequestBody receives the request body as it is read. The transport may
	// still write to it after the answer began.
	RequestBody() io.Writer
	// ResponseBody is called once the answer's headers are in, and receives
	// the body as it arrives, still encoded.
	ResponseBody(status int, h http.Header) io.Writer
	// Done ends the exchange, before its dump is stored under eventUUID.
	// proxyErr is set when there was no answer. It reports whether the
	// request carried an API key of a model provider, to be masked in the dump.
	Done(eventUUID, proxyErr string) (maskKeys bool)
}

// SetObserver sets who looks at the proxied exchanges.
func (m *Module) SetObserver(o Observer) { m.observer = o }

// observe starts watching a request; nil when nobody is interested.
func (s *proxyServer) observe(req *http.Request) Exchange {
	if s.observer == nil {
		return nil
	}
	ex := s.observer.Observe(req)
	if ex != nil && req.Body != nil {
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(req.Body, ex.RequestBody()), req.Body}
	}
	return ex
}

// finish ends a watched exchange and masks the provider's key in the captured
// request. A failing observer never costs the dump.
func finish(ex Exchange, req *capturedRequest, eventUUID, proxyErr string) {
	if ex == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("proxy: observer failed", "err", r)
			maskKeys(req) // it was watched, so the key may be a provider's
		}
	}()
	if ex.Done(eventUUID, proxyErr) {
		maskKeys(req)
	}
}

// keyHeaders carry the API key of a model provider: OpenAI and compatible
// servers, Anthropic, Azure, Gemini.
var keyHeaders = []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key"}

// MaskKeysLike masks the keys of req when those of the request it repeats, with
// these headers and this URL, are masked: a replayed model call.
func MaskKeysLike(req *CapturedRequest, headers http.Header, rawURL string) {
	masked := strings.Contains(rawURL, "key="+maskMark)
	for _, name := range keyHeaders {
		for _, v := range headers[name] {
			masked = masked || strings.Contains(v, maskMark)
		}
	}
	if masked {
		maskKeys(req)
	}
}

// MaskedKey says where a request holds a key as maskKeys left it, "" when nowhere:
// such a key is of no use to the API.
func MaskedKey(h http.Header, u *url.URL) string {
	for _, name := range keyHeaders {
		for _, v := range h[name] {
			if strings.Contains(v, maskMark) {
				return "header " + name
			}
		}
	}
	for _, v := range u.Query()["key"] {
		if strings.HasPrefix(v, maskMark) {
			return "key in the URL"
		}
	}
	return ""
}

// maskKeys replaces the provider's key in a captured request. The headers are
// copied first: the transport may still hold the originals.
func maskKeys(req *capturedRequest) {
	h := req.Headers.Clone()
	for _, name := range keyHeaders {
		for i, v := range h[name] {
			h[name][i] = maskSecret(v)
		}
	}
	req.Headers = h
	// Gemini also takes the key in the URL: ?key=…
	req.URL = maskURLKey(req.URL)
	if vs := req.Query["key"]; len(vs) > 0 {
		q := url.Values(req.Query)
		masked := make([]string, len(vs))
		for i, v := range vs {
			masked[i] = maskSecret(v)
		}
		q["key"] = masked
	}
}

// maskURLKey masks the values of the query parameter "key"; the rest of the URL
// stays as it was sent.
func maskURLKey(raw string) string {
	base, query, ok := strings.Cut(raw, "?")
	if !ok {
		return raw
	}
	parts := strings.Split(query, "&")
	for i, part := range parts {
		name, value, _ := strings.Cut(part, "=")
		if n, err := url.QueryUnescape(name); err != nil || n != "key" {
			continue
		}
		if v, err := url.QueryUnescape(value); err == nil {
			value = v
		}
		parts[i] = name + "=" + maskMark + url.QueryEscape(strings.TrimPrefix(maskSecret(value), maskMark))
	}
	return base + "?" + strings.Join(parts, "&")
}

// maskMark stands for the hidden part of a key.
const maskMark = "***"

// maskSecret keeps the scheme ("Bearer") and the last four characters of a
// long secret, enough to tell two keys apart.
func maskSecret(v string) string {
	scheme, secret, ok := strings.Cut(v, " ")
	if !ok {
		scheme, secret = "", v
	} else {
		scheme += " "
	}
	if len(secret) >= 20 {
		return scheme + maskMark + secret[len(secret)-4:]
	}
	return scheme + maskMark
}
