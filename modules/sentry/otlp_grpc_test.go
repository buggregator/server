package sentry

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const (
	grpcTraces  = "/opentelemetry.proto.collector.trace.v1.TraceService/Export"
	grpcLogs    = "/opentelemetry.proto.collector.logs.v1.LogsService/Export"
	grpcMetrics = "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export"
)

func grpcFrame(flag byte, msg []byte) []byte {
	out := make([]byte, 5, 5+len(msg))
	out[0] = flag
	binary.BigEndian.PutUint32(out[1:], uint32(len(msg)))
	return append(out, msg...)
}

func gzipped(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// startOTLPGRPC runs the real listener and returns its URL and an h2c client.
func startOTLPGRPC(t *testing.T, h *handler) (string, *http.Client) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	srv := newOTLPGRPCServer(addr, h)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	tr := &http.Transport{Protocols: protocols}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = srv.Stop()
	})
	return "http://" + addr, &http.Client{Transport: tr}
}

// callGRPC posts a body and returns the response message, the status and its
// text from the trailers.
func callGRPC(t *testing.T, c *http.Client, url string, body []byte, header map[string]string) (msg []byte, status, text string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	msg, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || resp.Header.Get("Content-Type") != "application/grpc" {
		t.Errorf("answer %s %s %q", resp.Proto, resp.Status, resp.Header.Get("Content-Type"))
	}
	return msg, resp.Trailer.Get("Grpc-Status"), resp.Trailer.Get("Grpc-Message")
}

func TestOTLPGRPC_AllSignals(t *testing.T) {
	db := setupProjectsDB(t, "billing")
	url, client := startOTLPGRPC(t, &handler{db: db})

	traces, err := os.ReadFile("testdata/otlp/otelgo_traces.pb.gz") // a gzip body as the SDK sends it
	if err != nil {
		t.Fatal(err)
	}
	logs, err := os.ReadFile("testdata/otlp/otelgo_logs.pb")
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := proto.Marshal(otlpTestMetrics())
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		path, table string
		body        []byte
		encoding    string
	}{
		{grpcTraces, "sentry_spans", grpcFrame(1, traces), "gzip"},
		{grpcLogs, "sentry_logs", grpcFrame(0, logs), ""},
		{grpcMetrics, "sentry_metrics", grpcFrame(1, gzipped(t, metrics)), "gzip"},
	} {
		msg, status, text := callGRPC(t, client, url+tt.path, tt.body, map[string]string{
			"Grpc-Encoding": tt.encoding, "X-Buggregator-Project": "billing",
		})
		if status != "0" || !bytes.Equal(msg, grpcFrame(0, nil)) {
			t.Fatalf("%s: status %s %q, message % x", tt.path, status, text, msg)
		}
		var n, other int
		if err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(project_id != 'billing' OR source != 'otel'), 0) FROM `+tt.table).Scan(&n, &other); err != nil {
			t.Fatal(err)
		}
		if n == 0 || other != 0 {
			t.Errorf("%s: %d rows, %d outside project billing or source otel", tt.table, n, other)
		}
	}
}

func TestOTLPGRPC_Errors(t *testing.T) {
	db := setupProjectsDB(t, "billing")
	url, client := startOTLPGRPC(t, &handler{db: db})

	for _, tt := range []struct {
		name, path string
		body       []byte
		encoding   string
		status     string
	}{
		{"empty body", grpcTraces, nil, "", "3"},
		{"short prefix", grpcTraces, []byte{0, 0, 0}, "", "3"},
		{"length past the body", grpcTraces, []byte{0, 0, 0, 0, 9, 1}, "", "3"},
		{"bytes after the message", grpcTraces, append(grpcFrame(0, nil), 1), "", "3"},
		{"unknown flag", grpcTraces, grpcFrame(2, nil), "", "3"},
		{"not gzip", grpcTraces, grpcFrame(1, []byte("plain")), "gzip", "3"},
		{"not protobuf", grpcMetrics, grpcFrame(0, []byte("\xff\xff 100% not otlp")), "", "3"},
		{"gzip bomb", grpcTraces, grpcFrame(1, gzipped(t, make([]byte, maxPayloadSize+1))), "gzip", "8"},
		{"unknown encoding", grpcTraces, grpcFrame(1, []byte("x")), "snappy", "12"},
		{"compressed without encoding", grpcTraces, grpcFrame(1, []byte("x")), "", "13"},
		{"unknown method", "/grpc.health.v1.Health/Check", grpcFrame(0, nil), "", "12"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg, status, text := callGRPC(t, client, url+tt.path, tt.body, map[string]string{"Grpc-Encoding": tt.encoding})
			if status != tt.status || text == "" || len(msg) != 0 {
				t.Errorf("status %s %q, message % x; want status %s", status, text, msg, tt.status)
			}
		})
	}

	// The server still answers after the bad calls.
	if _, status, text := callGRPC(t, client, url+grpcTraces, grpcFrame(0, nil), nil); status != "0" {
		t.Errorf("empty export: status %s %q", status, text)
	}
}

// A failed store answers UNAVAILABLE, the status exporters retry on.
func TestOTLPGRPC_StoreErrorIsRetryable(t *testing.T) {
	db := setupProjectsDB(t, "billing")
	url, client := startOTLPGRPC(t, &handler{db: db})
	metrics, _ := proto.Marshal(otlpTestMetrics())
	db.Close()
	if _, status, text := callGRPC(t, client, url+grpcMetrics, grpcFrame(0, metrics), nil); status != "14" {
		t.Errorf("status %s %q, want 14", status, text)
	}
}

// OTLP/HTTP sent to the gRPC port gets told so; HTTP/1.1 stores nothing even
// when it claims to be gRPC.
func TestOTLPGRPC_HTTP1Refused(t *testing.T) {
	db := setupTestDB(t)
	url, _ := startOTLPGRPC(t, &handler{db: db})
	metrics, _ := proto.Marshal(otlpTestMetrics())
	for path, ct := range map[string]string{"/v1/metrics": "application/x-protobuf", grpcMetrics: "application/grpc"} {
		resp, err := http.Post(url+path, ct, bytes.NewReader(grpcFrame(0, metrics)))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnsupportedMediaType || !strings.Contains(string(body), "4318") {
			t.Errorf("%s: %d %q", path, resp.StatusCode, body)
		}
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM sentry_metrics`).Scan(&n)
	if n != 0 {
		t.Errorf("%d metrics stored over HTTP/1.1", n)
	}
}

// A client cannot set the pipeline's own project header; without a known
// project the data goes to default.
func TestOTLPGRPC_DetectedHeaderIgnored(t *testing.T) {
	db := setupProjectsDB(t, "billing")
	url, client := startOTLPGRPC(t, &handler{db: db})
	metrics, _ := proto.Marshal(otlpTestMetrics())
	callGRPC(t, client, url+grpcMetrics, grpcFrame(0, metrics), map[string]string{"X-Buggregator-Detected-Project": "billing"})

	var project string
	if err := db.QueryRow(`SELECT DISTINCT project_id FROM sentry_metrics`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if project != "default" {
		t.Errorf("project %q, want default", project)
	}
}

func TestGRPCMessage(t *testing.T) {
	if got, want := grpcMessage("50% é\n"), "50%25 %C3%A9%0A"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Another program on 4317 is not fatal: the module marks the server optional.
func TestModule_OTLPGRPCOptional(t *testing.T) {
	m := New()
	if got := m.TCPServers(); got != nil {
		t.Errorf("no address: %v, want none", got)
	}
	m.SetOTLPGRPC("127.0.0.1:4317")
	cfgs := m.TCPServers()
	if len(cfgs) != 1 || !cfgs[0].Optional || !strings.HasSuffix(cfgs[0].Address, ":4317") {
		t.Errorf("got %+v", cfgs)
	}
}

// The gRPC port tells the span observer (the LLM inspector) of AI spans, as
// OTLP/HTTP does: both take their handler from newHandler.
func TestOTLPGRPC_ObservesAISpans(t *testing.T) {
	seen := make(chan []ObservedSpan, 1)
	m := New()
	m.db = setupTestDB(t)
	m.SetSpanObserver(func(spans []ObservedSpan) { seen <- spans })
	url, client := startOTLPGRPC(t, m.newHandler())

	str := func(v string) *commonpb.AnyValue {
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}
	}
	body, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId: bytes.Repeat([]byte{1}, 16), SpanId: bytes.Repeat([]byte{2}, 8), Name: "chat gpt-4o",
			StartTimeUnixNano: 1766466000000000000, EndTimeUnixNano: 1766466001000000000,
			Attributes: []*commonpb.KeyValue{{Key: "gen_ai.request.model", Value: str("gpt-4o")}},
		}}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, status, text := callGRPC(t, client, url+grpcTraces, grpcFrame(0, body), nil); status != "0" {
		t.Fatalf("status %s %q", status, text)
	}
	select {
	case spans := <-seen:
		if len(spans) != 1 || spans[0].Attrs["gen_ai.request.model"] != "gpt-4o" {
			t.Errorf("observed %+v", spans)
		}
	default:
		t.Error("the observer was not told")
	}
}
