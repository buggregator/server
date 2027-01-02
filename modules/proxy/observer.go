package proxy

import (
	"io"
	"log/slog"
	"net/http"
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

// finish ends an exchange, watched or not, and masks the keys in the captured
// request when it was for a model provider.
func finish(ex Exchange, req *capturedRequest, eventUUID, proxyErr string) {
	toProvider := takesProviderKey(req.Host)
	if modelCall := done(ex, eventUUID, proxyErr); modelCall || toProvider {
		maskKeys(req, toProvider, modelCall)
	}
}

// done tells the observer that the exchange is over. A failing observer never
// costs the dump.
func done(ex Exchange, eventUUID, proxyErr string) (modelCall bool) {
	if ex == nil {
		return false
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("proxy: observer failed", "err", r)
			modelCall = true // it was watched, so the key may be a provider's
		}
	}()
	return ex.Done(eventUUID, proxyErr)
}
