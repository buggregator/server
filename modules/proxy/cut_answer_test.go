package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/testport"
)

// When the upstream cuts its answer in the middle, the client's connection is
// closed too: the client gets an error and does not wait for the rest. The call
// is recorded with what had arrived. A whole answer keeps a tunnel open.
func TestProxy_UpstreamCutsAnswer(t *testing.T) {
	const part = "data: first\n\n"
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/whole":
			_, _ = io.WriteString(w, "ok")
			return
		case "/length":
			w.Header().Set("Content-Length", "1000")
		}
		_, _ = io.WriteString(w, part)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler) // drops the connection
	})
	plain := httptest.NewServer(upstream)
	defer plain.Close()
	secure := httptest.NewTLSServer(upstream)
	defer secure.Close()

	for _, tc := range []struct {
		name, path, proto string
		tunnel, tls       bool
	}{
		{name: "plain HTTP, chunked", path: "/chunked", proto: "HTTP/1.1"},
		{name: "plain HTTP, Content-Length", path: "/length", proto: "HTTP/1.1"},
		{name: "plain HTTP, ends with the connection", path: "/chunked", proto: "HTTP/1.0"},
		{name: "HTTP tunnel, chunked", path: "/chunked", proto: "HTTP/1.1", tunnel: true},
		{name: "HTTP tunnel, Content-Length", path: "/length", proto: "HTTP/1.1", tunnel: true},
		{name: "HTTPS tunnel, chunked", path: "/chunked", proto: "HTTP/1.1", tunnel: true, tls: true},
		{name: "HTTPS tunnel, Content-Length", path: "/length", proto: "HTTP/1.1", tunnel: true, tls: true},
		{name: "HTTPS tunnel, ends with the connection", path: "/chunked", proto: "HTTP/1.0", tunnel: true, tls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &spyStorer{}
			s := newProxyServer("127.0.0.1:0", spy)
			upstreamCAs := x509.NewCertPool()
			upstreamCAs.AddCert(secure.Certificate())
			s.transport.TLSClientConfig = &tls.Config{RootCAs: upstreamCAs}
			ctx, cancel := context.WithCancel(context.Background())
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			defer cancel()

			var conn net.Conn
			conn, err := net.Dial("tcp", s.listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

			up := plain
			if tc.tls {
				up = secure
			}
			host := up.Listener.Addr().String()
			br := bufio.NewReader(conn)
			target := up.URL
			if tc.tunnel {
				target = ""
				fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
				if resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"}); err != nil || resp.StatusCode != 200 {
					t.Fatalf("CONNECT: %v %v", resp, err)
				}
				if tc.tls {
					proxyCA := x509.NewCertPool()
					proxyCA.AddCert(caLeaf(t, s))
					conn = tls.Client(conn, &tls.Config{RootCAs: proxyCA, ServerName: "127.0.0.1"})
					br = bufio.NewReader(conn)
				}
				// The tunnel carries on after a whole answer.
				for range 2 {
					fmt.Fprintf(conn, "GET /whole HTTP/1.1\r\nHost: %s\r\n\r\n", host)
					resp, err := http.ReadResponse(br, nil)
					if err != nil {
						t.Fatal(err)
					}
					if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "ok" {
						t.Fatalf("whole answer: %q %v", body, err)
					}
				}
			}

			fmt.Fprintf(conn, "GET %s%s %s\r\nHost: %s\r\n\r\n", target, tc.path, tc.proto, host)
			// A reset may drop what the client had not read yet, the header too.
			resp, err := http.ReadResponse(br, nil)
			if err == nil {
				_, err = io.ReadAll(resp.Body)
			}
			if err == nil {
				t.Error("the cut answer looks whole to the client")
			} else if nerr, ok := err.(net.Error); ok && nerr.Timeout() {
				t.Error("the client still waits for the rest of the answer")
			}

			uri := `"uri":"` + tc.path + `"`
			var stored []byte
			for i := 0; i < 500 && stored == nil; i++ {
				spy.mu.Lock()
				for _, inc := range spy.got {
					if strings.Contains(string(inc.Payload), uri) {
						stored = inc.Payload
					}
				}
				spy.mu.Unlock()
				time.Sleep(10 * time.Millisecond)
			}
			if stored == nil {
				t.Fatal("the cut call is not recorded")
			}
			if got := storedBody(t, stored, "response"); got != part {
				t.Errorf("recorded body %q, want %q", got, part)
			}
			if cut := storedCut(t, stored); cut == nil || cut.By != CutByServer || cut.Error == "" {
				t.Errorf("recorded cut %+v, want one by the server", cut)
			}
			spy.mu.Lock()
			defer spy.mu.Unlock()
			for _, inc := range spy.got {
				if strings.Contains(string(inc.Payload), `"uri":"/whole"`) && storedCut(t, inc.Payload) != nil {
					t.Error("a whole answer is recorded as cut")
				}
			}
		})
	}
}

func storedCut(t *testing.T, payload []byte) *Cut {
	t.Helper()
	var p struct {
		Response struct {
			Cut *Cut `json:"cut"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.Response.Cut
}

// failingWriter is a client that leaves after the first bytes.
type failingWriter struct{ left int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.left -= len(p); w.left < 0 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

// A client that leaves in the middle is not the server's failure.
func TestProxyAndRecord_ClientLeavesMidAnswer(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
	}))
	defer up.Close()
	spy := &spyStorer{}
	s := newProxyServer("127.0.0.1:0", spy)
	defer s.transport.CloseIdleConnections()
	req, err := http.NewRequest("GET", up.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.proxyAndRecord(context.Background(), &failingWriter{left: 64 << 10}, req, "http") {
		t.Error("the connection is kept")
	}
	if len(spy.got) != 1 {
		t.Fatalf("%d calls recorded", len(spy.got))
	}
	if cut := storedCut(t, spy.got[0].Payload); cut == nil || cut.By != CutByClient {
		t.Errorf("recorded cut %+v, want one by the client", cut)
	}
}

// Who is blamed for the end of an exchange over real connections.
func TestProxy_WhoCutTheAnswer(t *testing.T) {
	const upload = 4 << 20
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		_, _ = io.WriteString(w, "started\n")
		w.(http.Flusher).Flush()
		switch r.URL.Path {
		case "/ends":
			time.Sleep(5 * time.Millisecond) // the app has left by now
		case "/reads":
			_, _ = io.Copy(io.Discard, r.Body)
			time.Sleep(200 * time.Millisecond)
			_, _ = io.WriteString(w, "finished\n")
		case "/breaks":
			time.Sleep(50 * time.Millisecond)
			panic(http.ErrAbortHandler)
		}
	}))
	defer up.Close()

	for _, tc := range []struct {
		name, request string
		sent          int
		leaves        bool
		want          string // "" = not cut
	}{
		{"the app has the whole stream and leaves before its end mark", "GET /ends", 0, true, ""},
		{"the app leaves during its upload", "POST /reads", 1 << 20, true, CutByClient},
		{"the API breaks off during the upload", "POST /breaks", 1 << 20, false, CutByServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &spyStorer{}
			s := newProxyServer("127.0.0.1:0", spy)
			ctx, cancel := context.WithCancel(context.Background())
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			defer cancel()
			conn, err := net.Dial("tcp", s.listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

			method, path, _ := strings.Cut(tc.request, " ")
			length := 0
			if tc.sent > 0 {
				length = upload
			}
			fmt.Fprintf(conn, "%s %s%s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", method, up.URL, path, length)
			_, _ = conn.Write(make([]byte, tc.sent))
			for br := bufio.NewReader(conn); ; {
				line, err := br.ReadString('\n')
				if err != nil {
					t.Fatal(err)
				}
				if line == "started\n" {
					break
				}
			}
			if tc.leaves {
				conn.Close()
			}

			var stored []byte
			for i := 0; i < 500 && stored == nil; i++ {
				time.Sleep(10 * time.Millisecond)
				spy.mu.Lock()
				if len(spy.got) > 0 {
					stored = spy.got[0].Payload
				}
				spy.mu.Unlock()
			}
			if stored == nil {
				t.Fatal("the call is not recorded")
			}
			got := ""
			if cut := storedCut(t, stored); cut != nil {
				got = cut.By
			}
			if got != tc.want {
				t.Errorf("cut by %q, want %q", got, tc.want)
			}
		})
	}
}

// cutBy starts a proxy. The function it returns sends GET url through it, lets
// leave decide when the app is gone, and returns who cut the stored answer
// ("" = nobody).
func cutBy(t *testing.T) func(url string, leave func(net.Conn)) string {
	t.Helper()
	spy := &spyStorer{}
	s := newProxyServer("127.0.0.1:0", spy)
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = s.Stop() })
	calls := 0
	return func(url string, leave func(net.Conn)) string {
		t.Helper()
		conn, err := net.Dial("tcp", s.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", url)
		leave(conn)
		conn.Close()
		calls++
		for range 800 {
			time.Sleep(10 * time.Millisecond)
			spy.mu.Lock()
			var stored []byte
			if len(spy.got) == calls {
				stored = spy.got[calls-1].Payload
			}
			spy.mu.Unlock()
			if stored != nil {
				if cut := storedCut(t, stored); cut != nil {
					return cut.By
				}
				return ""
			}
		}
		t.Fatal("the call is not recorded")
		return ""
	}
}

// The app gives up (its timeout) before the API answers with an empty body.
func TestProxy_AppGoneBeforeEmptyAnswer(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		if r.URL.Path == "/204" {
			w.WriteHeader(204)
		}
	}))
	defer up.Close()
	call := cutBy(t)
	for _, path := range []string{"/200", "/204"} {
		got := call(up.URL+path, func(net.Conn) { time.Sleep(50 * time.Millisecond) })
		if got != CutByClient {
			t.Errorf("%s: cut by %q, want %q", path, got, CutByClient)
		}
	}
}

// The API sends the last event and the end of the stream together; the app
// closes as soon as it has the event.
func TestProxy_LastEventWithTheEnd(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "started\n")
		w.(http.Flusher).Flush()
	}))
	defer up.Close()
	call := cutBy(t)
	cut := 0
	for i := 0; i < 100; i++ {
		if call(up.URL+"/", func(c net.Conn) {
			br := bufio.NewReader(c)
			for {
				if l, err := br.ReadString('\n'); err != nil || l == "started\n" {
					return
				}
			}
		}) != "" {
			cut++
		}
	}
	if cut > 0 {
		t.Errorf("%d of 100 whole answers stored as cut", cut)
	}
}

// On plain HTTP the proxy ends the connection after each answer and says so:
// else a keep-alive client sends its next request into a closed connection.
func TestProxy_PlainHTTPSaysClose(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "keep-alive")
		_, _ = io.WriteString(w, "ok")
	}))
	defer up.Close()

	s := newProxyServer("127.0.0.1:0", &spyStorer{})
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	defer cancel()

	for _, tc := range []struct {
		name, url string
		status    int
		rules     Interceptor
	}{
		{"answer", up.URL, 200, nil},
		{"no upstream", "http://" + testport.Nobody, 502, nil},
		{"rule", up.URL, 418, sayRule{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.rules = tc.rules
			conn, err := net.Dial("tcp", s.listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			fmt.Fprintf(conn, "GET %s/ HTTP/1.1\r\nHost: x\r\n\r\n", tc.url)
			// Raw: http.ReadResponse takes "Connection: close" out of the header.
			raw, err := io.ReadAll(conn)
			if err != nil {
				t.Fatal(err)
			}
			answer := string(raw)
			if !strings.HasPrefix(answer, fmt.Sprintf("HTTP/1.1 %d ", tc.status)) ||
				strings.Count(answer, "Connection:") != 1 || !strings.Contains(answer, "\r\nConnection: close\r\n") {
				t.Errorf("want %d and only Connection: close, got:\n%s", tc.status, answer)
			}
		})
	}
}

// sayRule answers every request itself.
type sayRule struct{}

func (sayRule) Intercept(*http.Request, []byte) *Decision {
	return &Decision{Action: ActionRespond, Status: 418}
}
