package httpdumps

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/netguard"
	"github.com/buggregator/server/v2/modules/proxy"
)

// Forwarding rules (#530): a rule with proxy_to sends the request on to a
// real API and passes its answer back, so a few calls can be mocked and the
// rest reach the API (a catch-all "ANY /payments/*" rule after the specific
// ones). The exchange is captured like any mock request, with the answer
// under "response" as in HTTP proxy dumps. Only buggregator.yaml sets it.

// Where forwarding rules may connect to, config mocks_proxy_to. Cloud
// metadata, link-local and special addresses are refused in every mode (see
// netguard.Forbidden), checked at dial time on the resolved address.
const (
	// MockProxyAny allows loopback, private and public hosts: an API on the
	// dev machine or a docker service is the usual case. The default.
	MockProxyAny = "any"
	// MockProxyPublic allows public hosts only.
	MockProxyPublic = "public"
	// MockProxyOff turns forwarding off: rules with proxy_to are skipped.
	MockProxyOff = "off"
)

const (
	// MaxMockProxyBody caps a request body forwarded upstream (it is read
	// whole: the capture keeps it too).
	MaxMockProxyBody = 10 << 20
	mockProxyDial    = 10 * time.Second
	mockProxyHeaders = 30 * time.Second
	// mockForwardedHeader marks a forwarded request, so a proxy_to that
	// points back at this mock server does not loop.
	mockForwardedHeader = "X-Buggregator-Mock-Forwarded"
)

var errProxyToConfigOnly = ValidationError{"proxy_to": "forwarding rules are set in buggregator.yaml only (mocks section)"}

// validateProxyTo accepts an absolute http(s) URL without credentials,
// query or fragment.
func validateProxyTo(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an http or https URL, like https://api.example.com/")
	}
	if u.User != nil {
		return fmt.Errorf("must not hold credentials: the client's own Authorization header is passed on")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must not have a query or fragment")
	}
	return nil
}

// proxyTarget is the upstream URL: proxy_to's path, then the request path
// after /mock as the client escaped it, then the request's query. The
// escapes stay: /mock/files/a%2Fb reaches the API as /files/a%2Fb, not
// /files/a/b.
func proxyTarget(proxyTo, escapedPath, rawQuery string) string {
	u, _ := url.Parse(proxyTo)
	raw := strings.TrimSuffix(u.EscapedPath(), "/") + "/" + strings.TrimPrefix(escapedPath, "/")
	if p, err := url.PathUnescape(raw); err == nil {
		u.Path, u.RawPath = p, raw
	} else {
		u.Path, u.RawPath = raw, ""
	}
	u.RawQuery = rawQuery
	return u.String()
}

// mockEscapedPath is the request path after /mock as the client sent it;
// path (decoded) escaped again when the raw form does not start with /mock.
func mockEscapedPath(r *http.Request, path string) string {
	if p, ok := strings.CutPrefix(r.URL.EscapedPath(), MockPrefix); ok {
		return p
	}
	return (&url.URL{Path: path}).EscapedPath()
}

// newMockProxyClient is the upstream client for a mode; nil when off. An
// unknown mode is public, as in the config.
func newMockProxyClient(mode string) *http.Client {
	var p netguard.Policy
	switch mode {
	case MockProxyOff:
		return nil
	case MockProxyAny, "":
		p = netguard.AnyAddress
	default:
		p = netguard.PublicOnly
	}
	dialer := &net.Dialer{Timeout: mockProxyDial, Control: p.Control}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil, // the check must see the real target
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   mockProxyDial,
			ResponseHeaderTimeout: mockProxyHeaders,
			MaxIdleConnsPerHost:   10,
			IdleConnTimeout:       90 * time.Second,
		},
		// Redirects go back to the client, as the API sent them.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// forwardHeaders is what goes upstream: the client's headers without the
// hop-by-hop ones and without Buggregator's own (the project header, the
// "mock:<project>" Basic Auth), plus X-Forwarded-*.
func forwardHeaders(r *http.Request) http.Header {
	h := r.Header.Clone()
	proxy.RemoveHopHeaders(h)
	for k := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(k), "X-Buggregator-") {
			h.Del(k)
		}
	}
	if user, _, ok := r.BasicAuth(); ok && (user == "mock" || user == "http-dump") {
		h.Del("Authorization")
	}
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		h.Set("X-Forwarded-For", ip)
	}
	h.Set("X-Forwarded-Host", r.Host)
	proto := "http"
	if r.TLS != nil {
		proto = "https"
	}
	h.Set("X-Forwarded-Proto", proto)
	h.Set(mockForwardedHeader, "1")
	return h
}

// forward answers r through rule.ProxyTo and captures the exchange.
func (m *mockServer) forward(w http.ResponseWriter, r *http.Request, path, project string, rule *MockRule) {
	start := time.Now()
	target := proxyTarget(rule.ProxyTo, mockEscapedPath(r, path), r.URL.RawQuery)
	fwd := map[string]any{"url": target}

	fail := func(status int, msg string) {
		fwd["error"] = msg
		fwd["duration_ms"] = time.Since(start).Milliseconds()
		body, _ := json.Marshal(map[string]string{"error": "mock proxy: " + msg})
		body = append(body, '\n')
		h := w.Header()
		h.Set("Content-Type", "application/json")
		SetMockSecurityHeaders(h)
		m.store(r, project, rule, mockSent{Status: status, Headers: h, Body: body}, fwd, nil)
		w.WriteHeader(status)
		if r.Method != http.MethodHead {
			w.Write(body)
		}
	}

	client := m.rules.proxyClient()
	switch {
	case client == nil:
		fail(http.StatusBadGateway, "forwarding is off (mocks_proxy_to: off)")
		return
	case r.Header.Get(mockForwardedHeader) != "":
		fail(http.StatusLoopDetected, "proxy_to points back at this mock server")
		return
	}

	// The body is read whole: it goes upstream and into the capture.
	var reqBody []byte
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, MaxMockProxyBody+1))
		if err != nil {
			fail(http.StatusBadRequest, "reading the request body: "+err.Error())
			return
		}
		if len(b) > MaxMockProxyBody {
			r.Body = io.NopCloser(bytes.NewReader(b[:0]))
			fail(http.StatusRequestEntityTooLarge, fmt.Sprintf("request body over %d MB", MaxMockProxyBody>>20))
			return
		}
		reqBody = b
		r.Body = io.NopCloser(bytes.NewReader(reqBody))
	}

	if rule.DelayMs > 0 {
		select {
		case <-time.After(time.Duration(rule.DelayMs) * time.Millisecond):
		case <-r.Context().Done():
			return
		}
	}

	out, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(reqBody))
	if err != nil {
		fail(http.StatusBadGateway, err.Error())
		return
	}
	out.Header = forwardHeaders(r)
	out.ContentLength = int64(len(reqBody))
	if len(reqBody) == 0 && r.ContentLength <= 0 {
		out.Body = http.NoBody
	}

	resp, err := client.Do(out)
	if err != nil {
		if r.Context().Err() != nil {
			return // the client went away
		}
		fail(http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()

	h := w.Header()
	upstream := resp.Header.Clone()
	proxy.RemoveHopHeaders(upstream)
	for k, vs := range upstream {
		if k == "Set-Cookie" {
			for _, v := range vs {
				if v = scopeMockCookie(v); v != "" {
					h.Add(k, v)
				}
			}
			continue
		}
		h[k] = vs
	}
	// The answer is served from the UI's origin: keep it in an opaque
	// origin, whatever the API sent.
	SetMockSecurityHeaders(h)
	w.WriteHeader(resp.StatusCode)

	// Stream to the client (flushing, for event streams) and keep a copy.
	capture := proxy.NewCappedBuffer(proxy.MaxCapturedBody + 1)
	cut := copyFlushing(r.Context(), w, io.TeeReader(resp.Body, capture))

	fwd["status"] = resp.StatusCode
	fwd["duration_ms"] = time.Since(start).Milliseconds()
	r.Body = io.NopCloser(bytes.NewReader(reqBody))
	response := proxy.ResponsePayload(resp.StatusCode, resp.Header, capture.Bytes())
	if cut != nil {
		response["cut"] = cut
	}
	m.store(r, project, rule,
		mockSent{Status: resp.StatusCode, Headers: h, Body: capture.Bytes(), DelayMs: rule.DelayMs},
		fwd, response)
	if cut != nil {
		// The status goes out even when nothing of the body had come; then the
		// connection is dropped: a return would end the answer as a whole one.
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
}

// copyFlushing copies src to w, flushing after each read so a streamed
// answer (server-sent events) reaches the client as it comes. It says who cut
// the answer, nil when it is whole. ctx is the client's request: when it
// leaves, ctx ends and the read from the API fails with it.
func copyFlushing(ctx context.Context, w http.ResponseWriter, src io.Reader) *proxy.Cut {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_, werr := w.Write(buf[:n])
			if werr == nil {
				if werr = rc.Flush(); errors.Is(werr, http.ErrNotSupported) {
					werr = nil
				}
			}
			if werr != nil {
				return &proxy.Cut{By: proxy.CutByClient, Error: werr.Error()}
			}
		}
		switch {
		case err == io.EOF:
			return nil
		case err != nil && ctx.Err() != nil:
			return &proxy.Cut{By: proxy.CutByClient, Error: err.Error()}
		case err != nil:
			return &proxy.Cut{By: proxy.CutByServer, Error: err.Error()}
		}
	}
}
