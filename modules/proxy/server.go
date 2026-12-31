package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// proxyServer implements tcp.Starter.
type proxyServer struct {
	addr         string
	eventService EventStorer
	observer     Observer // nil: nobody looks at the exchanges
	caStore      *caStore
	ca           *tls.Certificate
	rules        Interceptor // nil: every request goes upstream
	certCache    certCache
	listener     net.Listener
	// transport is shared by all proxied requests so upstream connections
	// are reused and bounded instead of leaking one pool per request.
	transport *http.Transport
}

func newProxyServer(addr string, es EventStorer) *proxyServer {
	return &proxyServer{addr: addr, eventService: es, caStore: &caStore{}, transport: newUpstreamTransport()}
}

// newUpstreamTransport is the client side of the proxy: no proxy of its
// own (it would loop back), HTTP/1.1, bounded idle pool.
func newUpstreamTransport() *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       &tls.Config{},
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func (s *proxyServer) Start(ctx context.Context) error {
	ca, err := s.caStore.get()
	if err != nil {
		return fmt.Errorf("proxy: CA: %w", err)
	}
	s.ca = ca

	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("proxy: listen %s: %w", s.addr, err)
	}
	s.listener = ln

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-ctx.Done():
					return
				default:
					slog.Error("proxy: accept error", "err", err)
					continue
				}
			}
			go s.handleConn(ctx, conn)
		}
	}()

	go func() {
		<-ctx.Done()
		ln.Close()
	}()

	return nil
}

func (s *proxyServer) Stop() error {
	s.transport.CloseIdleConnections()
	if s.listener != nil {
		return s.listener.Close()
	}
	return nil
}

func (s *proxyServer) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}

	if req.Method == http.MethodConnect {
		s.handleConnect(ctx, conn, req)
	} else {
		s.handleHTTP(ctx, &clientConn{Writer: conn, raw: conn, reader: br}, req)
	}
}

// tlsHandshake is the first byte of a TLS connection.
const tlsHandshake = 0x16

// peekedConn is a connection whose first bytes were read into r.
type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// handleConnect handles CONNECT tunneling: HTTPS with MITM, and plain HTTP,
// which some clients (Node's fetch) tunnel too.
func (s *proxyServer) handleConnect(ctx context.Context, conn net.Conn, connectReq *http.Request) {
	host := connectReq.Host
	if !strings.Contains(host, ":") {
		host += ":443"
	}
	hostname, _, _ := net.SplitHostPort(host)

	// Respond 200 to establish the tunnel.
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}

	tunnel := bufio.NewReader(conn)
	head, err := tunnel.Peek(1)
	if err != nil {
		return
	}
	if head[0] != tlsHandshake {
		s.serveTunnel(ctx, &clientConn{Writer: conn, raw: conn, reader: tunnel}, host, "http")
		return
	}

	// Get or create a TLS certificate for this host.
	cert, err := s.certForHost(hostname)
	if err != nil {
		slog.Error("proxy: cert generation failed", "host", hostname, "err", err)
		return
	}

	// TLS handshake with the client.
	tlsConn := tls.Server(peekedConn{conn, tunnel}, &tls.Config{
		Certificates: []tls.Certificate{*cert},
	})
	if err := tlsConn.Handshake(); err != nil {
		slog.Debug("proxy: client TLS handshake failed", "host", hostname, "err", err)
		return
	}
	defer tlsConn.Close()

	clientReader := bufio.NewReader(tlsConn)
	s.serveTunnel(ctx, &clientConn{Writer: tlsConn, raw: conn, reader: clientReader}, host, "https")
}

// serveTunnel handles the requests of a tunnel to host, one after another
// (HTTP/1.1 keep-alive).
func (s *proxyServer) serveTunnel(ctx context.Context, client *clientConn, host, scheme string) {
	for {
		req, err := http.ReadRequest(client.reader)
		if err != nil {
			return
		}

		req.URL.Scheme = scheme
		req.URL.Host = host
		req.RequestURI = ""

		if !s.proxyAndRecord(ctx, client, req, scheme) {
			return
		}
	}
}

// handleHTTP handles plain HTTP proxy requests.
func (s *proxyServer) handleHTTP(ctx context.Context, client *clientConn, req *http.Request) {
	req.RequestURI = ""
	if req.URL.Scheme == "" {
		req.URL.Scheme = "http"
	}
	client.once = true // handleConn closes the connection after this answer
	s.proxyAndRecord(ctx, client, req, "http")
}

// proxyAndRecord forwards the request, records the exchange, and writes the
// response back. It reports whether the client connection may carry the next
// request.
func (s *proxyServer) proxyAndRecord(ctx context.Context, w io.Writer, req *http.Request, scheme string) (keepAlive bool) {
	start := time.Now()
	clientClose := closesAfter(w, req)

	exchange := s.observe(req)
	eventUUID := event.GenerateUUID()

	// Capture up to maxBodySize+1 bytes of the request body for the dump;
	// the upstream still gets all of it.
	var reqBody []byte
	if req.Body != nil {
		reqBody, _ = io.ReadAll(io.LimitReader(req.Body, maxBodySize+1))
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(reqBody), req.Body), req.Body}
	}

	upload := &errReader{r: http.NoBody}
	if req.Body != nil {
		upload.r = req.Body
		req.Body = struct {
			io.Reader
			io.Closer
		}{upload, req.Body}
	}

	// Remove hop-by-hop headers.
	removeHopHeaders(req.Header)

	captured := &capturedRequest{
		Method:  req.Method,
		URL:     requestURL(req.URL),
		URI:     req.URL.Path,
		Host:    req.URL.Host,
		Scheme:  scheme,
		Headers: req.Header,
		Query:   req.URL.Query(),
		Body:    reqBody,
	}

	if s.rules != nil {
		if d := s.rules.Intercept(req, reqBody); d != nil {
			captured.Rule = d.Info
			wait := sleep
			if c, ok := w.(*clientConn); ok {
				wait = c.wait
			}
			if !wait(ctx, d.Delay) {
				if ctx.Err() == nil {
					finish(exchange, captured, eventUUID, ClientLeft)
					s.storeEvent(ctx, eventUUID, captured, nil, float64(time.Since(start).Milliseconds()),
						ClientLeft)
				}
				return false
			}
			switch d.Action {
			case ActionRespond:
				return s.respond(ctx, w, req, captured, exchange, eventUUID, d, start)
			case ActionReset, ActionTimeout:
				s.fault(ctx, w, req, captured, exchange, eventUUID, d, start)
				return false
			}
		}
	}

	// Forward the request to the real server.
	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		durationMs := float64(time.Since(start).Milliseconds())
		// Send 502 back to the client.
		bye := ""
		if clientClose {
			bye = "Connection: close\r\n"
		}
		fmt.Fprintf(w, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n%s\r\n", bye)
		finish(exchange, captured, eventUUID, err.Error())
		s.storeEvent(ctx, eventUUID, captured, nil, durationMs, err.Error())
		return !clientClose
	}
	defer resp.Body.Close()

	// Stream the whole response to the client; keep the first
	// maxBodySize+1 bytes for the dump.
	capture := &cappedBuffer{limit: maxBodySize + 1}
	var copies io.Writer = capture
	if exchange != nil {
		copies = io.MultiWriter(capture, exchange.ResponseBody(resp.StatusCode, resp.Header))
	}
	upstream := &errReader{r: resp.Body}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(upstream, copies), resp.Body}
	upstreamHeaders := resp.Header
	if clientClose {
		// Said to the client, or it sends its next request into a closed connection.
		resp.Close = true
		resp.Header = resp.Header.Clone()
		resp.Header.Del("Connection")
	}
	writeErr := writeResponse(w, resp, req.ProtoAtLeast(1, 1))
	// Only now is the answer over: a streamed one goes on long after its headers.
	durationMs := float64(time.Since(start).Milliseconds())
	var cut *Cut
	if writeErr != nil {
		cut = cutOf(writeErr, upstream, upload) // before abort: it fails the upload too
		if cut == nil && resp.ContentLength == 0 {
			// An empty body is read before the headers are written: they are what failed.
			cut = &Cut{By: CutByClient, Error: writeErr.Error()}
		}
		slog.Debug("proxy: the response did not reach the client whole", "err", writeErr)
		if c, ok := w.(*clientConn); ok {
			// Before the exchange is stored: the client must not wait for it.
			c.abort(resp.ContentLength < 0 && len(resp.TransferEncoding) == 0)
		}
	}

	capturedResp := &capturedResponse{
		StatusCode: resp.StatusCode,
		Headers:    upstreamHeaders,
		Body:       capture.Bytes(),
		Cut:        cut,
	}

	finish(exchange, captured, eventUUID, "")
	s.storeEvent(ctx, eventUUID, captured, capturedResp, durationMs, "")
	return writeErr == nil && !clientClose && !resp.Close
}

// writeResponse writes resp to the client with its own framing: its
// Content-Length, or chunked when the length is unknown, so the client
// connection stays usable for the next request. An HTTP/1.0 client cannot
// read chunked (RFC 9112 §7.1): an answer of unknown length goes to it
// close-delimited, and resp.Close tells the caller to end the connection.
// After an error (the upstream cut its answer, or the client left) the client
// has a part of the answer: the connection must be closed, or it waits for the rest.
func writeResponse(w io.Writer, resp *http.Response, clientHTTP11 bool) error {
	if resp.ContentLength < 0 {
		switch {
		case !clientHTTP11:
			resp.TransferEncoding = nil
			resp.Close = true
		case len(resp.TransferEncoding) == 0:
			resp.TransferEncoding = []string{"chunked"}
		}
	}
	return resp.Write(w)
}

// cutOf says who cut an answer that writeErr ended; nil when all of its body
// had been written and only its end mark was not. An app that leaves during its
// upload makes the transport drop the upstream too: the upload is asked first.
func cutOf(writeErr error, upstream, upload *errReader) *Cut {
	if err := upload.err.Load(); err != nil {
		return &Cut{By: CutByClient, Error: (*err).Error()}
	}
	if err := upstream.err.Load(); err != nil {
		return &Cut{By: CutByServer, Error: (*err).Error()}
	}
	if upstream.whole.Load() {
		return nil
	}
	return &Cut{By: CutByClient, Error: writeErr.Error()}
}

// errReader remembers how reading r ended. Atomic: the transport reads the
// request body in a goroutine of its own.
type errReader struct {
	r     io.Reader
	err   atomic.Pointer[error]
	whole atomic.Bool // read to its end
}

func (e *errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	switch {
	case err == io.EOF:
		// n > 0: these bytes are not written to the client yet; the end is
		// told by the next read, after they are.
		if n > 0 {
			return n, nil
		}
		e.whole.Store(true)
	case err != nil:
		e.err.Store(&err)
	}
	return n, err
}

// CappedBuffer keeps the first bytes written (up to its limit) to it and drops the rest,
// never failing a write: a copy of a streamed body for the dump.
type CappedBuffer = cappedBuffer

// NewCappedBuffer returns a CappedBuffer keeping limit bytes.
func NewCappedBuffer(limit int) *CappedBuffer { return &cappedBuffer{limit: limit} }

// cappedBuffer keeps the first limit bytes written to it and drops the rest,
// never failing a write.
type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

func (s *proxyServer) storeEvent(ctx context.Context, uuid string, req *capturedRequest, resp *capturedResponse, durationMs float64, proxyErr string) {
	inc := buildHTTPDumpEvent(req, resp, durationMs, proxyErr)
	inc.UUID = uuid
	if err := s.eventService.HandleIncoming(ctx, inc); err != nil {
		slog.Error("proxy: failed to store event", "err", err)
	}
}

func (s *proxyServer) certForHost(host string) (*tls.Certificate, error) {
	if cert := s.certCache.get(host); cert != nil {
		return cert, nil
	}
	cert, err := generateHostCert(s.ca, host)
	if err != nil {
		return nil, err
	}
	s.certCache.put(host, cert)
	return cert, nil
}

var hopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade",
}

// RemoveHopHeaders drops the hop-by-hop headers a proxy must not pass on.
func RemoveHopHeaders(h http.Header) { removeHopHeaders(h) }

func removeHopHeaders(h http.Header) {
	for _, hdr := range hopHeaders {
		h.Del(hdr)
	}
}
