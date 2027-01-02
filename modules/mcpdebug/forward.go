package mcpdebug

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/netguard"
	"github.com/buggregator/server/v2/internal/secrets"
	"github.com/buggregator/server/v2/modules/proxy"
)

const (
	maxRequest   = 32 << 20
	dialTimeout  = 10 * time.Second
	maxRedirects = 5
	// loopHeader names the Buggregators a request went through.
	loopHeader = "X-Buggregator-Mcp-Via"
	// serverError is the JSON-RPC code of our own answers.
	serverError = -32000
)

// addressPolicy says where a server may be in a mode of mcp_debug.forward.
func addressPolicy(mode string) netguard.Policy {
	switch mode {
	case "any", "", "off": // off: nothing is dialled
		return netguard.AnyAddress
	}
	return netguard.PublicOnly
}

// newClient is the client for a mode of mcp_debug.forward, nil when off. Only
// dialling has a time limit: a slow tool is what one wants to see.
func newClient(mode string) *http.Client {
	if mode == "off" {
		return nil
	}
	dialer := &net.Dialer{Timeout: dialTimeout, Control: addressPolicy(mode).Control}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil, // the check must see the real target
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: dialTimeout,
			DisableCompression:  true, // the agent gets the bytes of the server
			ForceAttemptHTTP2:   true,
			MaxIdleConnsPerHost: 20,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// forward passes one exchange between an agent and the server name on: bytes
// first, the record after. The record can fail, the talk goes on.
func (m *Module) forward(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			refuse(w, http.StatusRequestEntityTooLarge, nil, "Buggregator passes on requests of up to 32 MB")
		} else {
			refuse(w, http.StatusBadRequest, nil, "the request cannot be read")
		}
		return
	}
	name := r.PathValue("name")
	rest := r.PathValue("rest")
	if mock, ok := mockName(name, rest); ok {
		name, rest = mock, ""
	}
	srv, address, shown := m.find(name)
	session, toSession := strings.CutPrefix(rest, oldSSEPath)
	var old *oldSession
	if toSession && srv != nil {
		old = m.oldSSE.find(srv, session)
	}
	switch {
	case srv == nil && strings.HasPrefix(name, mockPath):
		refuse(w, http.StatusNotFound, body, fmt.Sprintf("Buggregator has no mock at %s: make one of a server it knows, POST /api/mcp/mocks {\"from_server\": \"shop\"} is /mcp/mock/shop", r.URL.Path))
		return
	case srv == nil || rest != "" && !toSession:
		refuse(w, http.StatusNotFound, body, fmt.Sprintf("Buggregator knows no MCP server at %s: add it on the page /mcp-servers, or to mcp_debug.servers in buggregator.yaml, {name: shop, url: \"http://127.0.0.1:3000/mcp\"} is /mcp/shop", r.URL.Path))
		return
	case m.client == nil && address.Scheme != mockTransport:
		refuse(w, http.StatusForbidden, body, "passing on to MCP servers is off in Buggregator (mcp_debug.forward)")
		return
	case strings.Contains(strings.Join(r.Header.Values(loopHeader), ","), m.instance):
		refuse(w, http.StatusLoopDetected, body, fmt.Sprintf("the address of the MCP server «%s» leads back to Buggregator", name))
		return
	case toSession && old == nil:
		refuse(w, http.StatusNotFound, body, fmt.Sprintf("the session with the MCP server «%s» is over: connect to /mcp/%s again", name, name))
		return
	case toSession && r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		refuse(w, http.StatusMethodNotAllowed, body, "only POST: this is the address for messages of a session")
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(m.stopped, cancel)()

	l := m.rec.link(srv, r.Header)
	l.know(keysIn(address, r.Header))
	query := r.URL.RawQuery
	if old != nil {
		l = m.rec.onSession(old, r.Header, l.keys.Load())
		address, query = old.endpoint, "" // the address has it
	}
	l.target = shown
	safely(func() { l.follow(body, !m.cfg.NoTrace) })
	var spoils *spoil
	if old == nil {
		safely(func() { spoils = m.spoilOf(l, body) })
	}
	// Beside the talk: hiding the secrets of a long request takes its time.
	recorded := make(chan struct{})
	go func() {
		defer close(recorded)
		safely(func() { l.fromAgent(body, len(body)) })
	}()
	by, why := byServer, ""
	defer func() { safely(func() { l.end(by, why) }) }()
	// whoEnded: a broken exchange with the server is often the agent leaving.
	whoEnded := func() ending {
		switch {
		case r.Context().Err() != nil:
			return byAgent
		case m.stopped.Err() != nil:
			return byStop
		}
		return byServer
	}

	trace, began := l.trace, time.Now()
	if old != nil || l.replies {
		<-recorded // the answer of the call comes elsewhere, maybe before this exchange ends
	}
	if trace.resumed { // the record knows the call this goes on with
		<-recorded
		safely(func() { trace = l.resumedTrace() })
	}
	resp, err := spoils.send(ctx, func() (*http.Response, error) { return m.send(ctx, r, address, query, body, trace) })
	<-recorded
	if errors.Is(err, errDropped) {
		why = err.Error()
		panic(http.ErrAbortHandler)
	}
	if err != nil {
		by = whoEnded()
		why = reason(err)
		if by != byAgent {
			refuse(w, http.StatusBadGateway, body, fmt.Sprintf("Buggregator got no answer from the MCP server «%s» at %s: %s", name, shown, why))
		}
		return
	}
	defer resp.Body.Close()
	safely(func() { l.head(resp.StatusCode, resp.Header) })
	if resp.StatusCode < 300 && old == nil && !l.unasked {
		m.remember(srv, address, r.Header)
	}

	dropHopHeaders(resp.Header)
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && address.Scheme != mockTransport {
		m.ownHint(w.Header(), address, baseURL(r)+name)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		m.signs.ask(l.srv.row.ID, hintAddress.MatchString(strings.Join(resp.Header["Www-Authenticate"], ", ")))
	}
	safely(func() { m.signInCall(srv, r.Header, began, resp) })
	w.WriteHeader(resp.StatusCode)
	out := http.NewResponseController(w)
	_ = out.Flush() // an open stream may say nothing for long

	left := false // the agent closed the exchange: of what comes then only a failure counts
	record := func(data kept) {
		if !left || slices.ContainsFunc(readMessages(data.body), (*message).failed) {
			safely(func() { l.fromServer(data) })
		}
	}
	events := &sseReader{event: record}
	isStream := strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	gate := &endpointGate{open: !isStream || r.Method != http.MethodGet}
	gate.rewrite = func(named string) (string, error) {
		id, mapped, err := m.openOldSession(name, srv, l, resp.Request.URL, named)
		if err == nil {
			context.AfterFunc(ctx, func() { m.oldSSE.drop(id) })
		}
		return mapped, err
	}
	var whole kept
	// wholeRead records an answer that is no stream.
	wholeRead := func() {
		if !isStream && whole.size > 0 {
			whole = unpacked(whole, resp.Header.Get("Content-Encoding"))
			record(whole)
		}
	}
	// refusal is what an error over HTTP says, as far as it came.
	refusal := func() string {
		if resp.StatusCode < 400 {
			return ""
		}
		return cmp.Or(strings.TrimSpace(string(whole.body[:min(len(whole.body), maxBody)])), resp.Status)
	}
	buf := make([]byte, 32<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk, refused := gate.pass(buf[:n])
			if refused != nil {
				// The head is out: the reason goes as a comment, and to the log.
				slog.Warn("mcp-debug: a stream is closed", "server", name, "reason", refused)
				safely(func() { m.rec.refused(srv) })
				_, _ = fmt.Fprintf(w, "%s: Buggregator closed the stream of the MCP server «%s»: %s\n\n", chunk, name, refused)
				_ = out.Flush()
				return
			}
			_, err := w.Write(chunk)
			if err == nil {
				_ = out.Flush()
			}
			left = err != nil
			if isStream {
				events.write(buf[:n])
			} else {
				whole.add(buf[:n])
			}
			if left {
				wholeRead()
				by, why = byAgent, refusal()
				return
			}
		}
		if readErr == nil {
			continue
		}
		_, _ = w.Write(gate.held)
		by = whoEnded()
		wholeRead()
		if readErr != io.EOF {
			why = reason(readErr)
			if by == byAgent {
				why = cmp.Or(refusal(), why)
			}
			if by == byServer || by == byStop && !isStream { // half a JSON is no answer
				safely(func() { l.end(by, why) })
				panic(http.ErrAbortHandler) // the agent sees it broken, too
			}
			return
		}
		why = refusal()
		return
	}
}

// send asks the server. It follows a redirect within the same origin: passed
// back, the agent would leave Buggregator without a word.
func (m *Module) send(ctx context.Context, r *http.Request, address *url.URL, query string, body []byte, trace traceContext) (*http.Response, error) {
	if address.Scheme == mockTransport {
		return m.answerMock(ctx, address.Host, r, body)
	}
	target := *address
	if query != "" {
		if target.RawQuery != "" {
			target.RawQuery += "&"
		}
		target.RawQuery += query
	}
	headers := r.Header.Clone()
	dropHopHeaders(headers)
	via := headers.Values(loopHeader)
	for k := range headers {
		if strings.HasPrefix(k, "X-Buggregator-") {
			delete(headers, k)
		}
	}
	headers.Set(loopHeader, strings.Join(append(via, m.instance), ", "))
	trace.addTo(headers)
	headers.Set("Accept-Encoding", "identity") // or the answer comes packed
	if len(headers["User-Agent"]) == 0 {
		headers["User-Agent"] = []string{""} // else Go puts its own
	}
	for range maxRedirects {
		req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header = headers
		if headers["Idempotency-Key"] != nil || headers["X-Idempotency-Key"] != nil {
			req.GetBody = nil // else Go may send it again by itself
		}
		resp, err := m.client.Do(req)
		if err != nil {
			return nil, err
		}
		location := resp.Header.Get("Location")
		switch resp.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			return resp, nil
		}
		if location == "" {
			return resp, nil
		}
		resp.Body.Close()
		next, err := target.Parse(location)
		if err != nil || resp.StatusCode == http.StatusSeeOther && r.Method != http.MethodGet ||
			next.Scheme != target.Scheme || !strings.EqualFold(next.Host, target.Host) {
			return nil, fmt.Errorf("it redirects to %s: give Buggregator the address the server is really at", secrets.URL(location))
		}
		next.User = target.User
		target = *next
	}
	return nil, errors.New("it redirects in a circle")
}

// dropHopHeaders drops the headers that are about one connection only.
func dropHopHeaders(h http.Header) {
	for _, line := range h["Connection"] {
		for name := range strings.SplitSeq(line, ",") {
			h.Del(textproto.TrimString(name))
		}
	}
	proxy.RemoveHopHeaders(h)
}

// reason is an error without the address, which may hold a key.
func reason(err error) string {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	return err.Error()
}

// unpacked opens an answer that came packed though nobody asked for it.
func unpacked(k kept, encoding string) kept {
	if !strings.EqualFold(encoding, "gzip") || k.cut() {
		return k
	}
	zr, err := gzip.NewReader(bytes.NewReader(k.body))
	if err != nil {
		return k
	}
	plain, err := io.ReadAll(io.LimitReader(zr, maxKept))
	if err != nil {
		return k
	}
	return kept{body: plain, size: len(plain)}
}

// refuse answers in the server's place, as JSON-RPC: that is what an agent
// shows. body is the request, for its id.
func refuse(w http.ResponseWriter, status int, body []byte, text string) {
	id := json.RawMessage("null")
	if list := readMessages(body); len(list) == 1 && list[0].hasID() {
		id = list[0].ID
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": serverError, "message": text}}))
}

// safely keeps a fault of the record away from the talk.
func safely(f func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("mcp-debug: cannot record a message", "panic", p)
		}
	}()
	f()
}
