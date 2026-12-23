package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

// What a rule does with a proxied request.
const (
	ActionPass    = "pass"    // send it to the real API (after the delay)
	ActionRespond = "respond" // answer from the rule, the API is not called
	ActionReset   = "reset"   // drop the client's connection
	ActionTimeout = "timeout" // never answer
)

// ClientLeft is the stored "error" of a call whose client gave up while a
// rule's delay held it: the real API was not called.
const ClientLeft = "the client left during a proxy rule's delay"

// maxHang is how long a "timeout" rule keeps a client waiting before the
// connection is closed.
const maxHang = 5 * time.Minute

// Interceptor decides what happens to a request before it goes upstream. The
// rules live in the http-dump module, next to the mock server's (it imports
// this package, so the proxy knows them only by this interface).
type Interceptor interface {
	// Intercept returns nil when no rule matches. body holds the first bytes
	// of the request body (up to maxBodySize+1).
	Intercept(req *http.Request, body []byte) *Decision
}

// Decision is what a matched rule asks for.
type Decision struct {
	Action string
	Delay  time.Duration
	// The answer of ActionRespond.
	Status  int
	Headers map[string]string
	Body    []byte
	// Info is stored with the dump as "proxy_rule".
	Info map[string]any
}

// clientConn is the client's side of a proxied request.
type clientConn struct {
	io.Writer               // plain or TLS
	raw       net.Conn      // the TCP connection under it
	reader    *bufio.Reader // what the client sends (decrypted)
	once      bool          // the connection ends after one answer
}

// closesAfter reports whether the client's connection ends after the answer to
// req: the client asked for it, or the proxy does it.
func closesAfter(w io.Writer, req *http.Request) bool {
	c, ok := w.(*clientConn)
	return req.Close || (ok && c.once)
}

// reset closes the TCP connection with RST, without a TLS goodbye: the client
// sees "connection reset by peer".
func (c *clientConn) reset() {
	if tcp, ok := c.raw.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = c.raw.Close()
}

// abort ends the connection in the middle of an answer. A missing last chunk or
// a short Content-Length tells the client that the answer is broken; one that
// ends with the connection (closeDelimited) looks whole unless it is reset.
func (c *clientConn) abort(closeDelimited bool) {
	if closeDelimited {
		c.reset()
		return
	}
	_ = c.raw.Close()
}

// hang waits until the client gives up, ctx ends or limit passes.
func (c *clientConn) hang(ctx context.Context, limit time.Duration) {
	stop := context.AfterFunc(ctx, func() { _ = c.raw.SetReadDeadline(time.Now()) })
	defer stop()
	_ = c.raw.SetReadDeadline(time.Now().Add(limit))
	if ctx.Err() != nil {
		return
	}
	_, _ = c.reader.Peek(1)
}

// wait is sleep that also ends, with false, when the client leaves: a call
// nobody waits for must not reach the API.
func (c *clientConn) wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	end := time.Now().Add(d)
	stop := context.AfterFunc(ctx, func() { _ = c.raw.SetReadDeadline(time.Now()) })
	_ = c.raw.SetReadDeadline(end)
	var err error
	if ctx.Err() == nil {
		_, err = c.reader.Peek(1)
	}
	stop()
	if ctx.Err() != nil {
		return false
	}
	_ = c.raw.SetReadDeadline(time.Time{})
	var nerr net.Error
	if err != nil && (!errors.As(err, &nerr) || !nerr.Timeout()) {
		return false
	}
	// More was sent (the rest of a long body): the client is there.
	return sleep(ctx, time.Until(end))
}

// sleep waits for d; false when ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// fault carries out a reset or timeout rule. The connection is over after it.
func (s *proxyServer) fault(ctx context.Context, w io.Writer, req *http.Request, captured *capturedRequest, exchange Exchange, eventUUID string, d *Decision, start time.Time) {
	reason := "connection reset by a proxy rule"
	if d.Action == ActionTimeout {
		reason = "no answer: held by a proxy rule"
	}
	finish(exchange, captured, eventUUID, reason)
	// Stored first: a held request is in the feed while the client waits.
	s.storeEvent(ctx, eventUUID, captured, nil, float64(time.Since(start).Milliseconds()), reason)

	c, ok := w.(*clientConn)
	if !ok {
		return
	}
	if d.Action == ActionTimeout {
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
		}
		c.hang(ctx, maxHang)
		return
	}
	c.reset()
}

// ruleResponse is the answer of a respond rule as an HTTP response.
func ruleResponse(req *http.Request, d *Decision) *http.Response {
	h := http.Header{}
	for k, v := range d.Headers {
		h.Set(k, v)
	}
	// The proxy frames the answer itself.
	removeHopHeaders(h)
	h.Del("Content-Length")

	body := d.Body
	if d.Status == http.StatusNoContent || d.Status == http.StatusNotModified {
		body = nil
	}
	if len(body) > 0 && h.Get("Content-Type") == "" && h.Get("Content-Encoding") == "" {
		h.Set("Content-Type", http.DetectContentType(body))
	}
	if h.Get("Date") == "" {
		h.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	}
	return &http.Response{
		StatusCode: d.Status, ProtoMajor: 1, ProtoMinor: 1,
		Header: h, Request: req,
		Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)),
	}
}

// respond answers the client from the rule and records the exchange.
func (s *proxyServer) respond(ctx context.Context, w io.Writer, req *http.Request, captured *capturedRequest, exchange Exchange, eventUUID string, d *Decision, start time.Time) (keepAlive bool) {
	clientClose := closesAfter(w, req)
	// The rest of the body must be read before the next request.
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	resp := ruleResponse(req, d)
	defer resp.Body.Close()
	resp.Close = clientClose
	if err := resp.Write(w); err != nil {
		slog.Debug("proxy: writing a rule's response to the client failed", "err", err)
		clientClose = true
	}
	sent := d.Body
	if strings.EqualFold(req.Method, http.MethodHead) || resp.ContentLength == 0 {
		sent = nil
	}
	if exchange != nil {
		_, _ = exchange.ResponseBody(d.Status, resp.Header).Write(sent)
	}
	finish(exchange, captured, eventUUID, "")
	s.storeEvent(ctx, eventUUID, captured, &capturedResponse{StatusCode: d.Status, Headers: resp.Header, Body: sent},
		float64(time.Since(start).Milliseconds()), "")
	return !clientClose
}
