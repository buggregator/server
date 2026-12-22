package sentry

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	httpserver "github.com/buggregator/server/v2/internal/server/http"
)

// OTLP/gRPC receiver, port 4317: what OpenTelemetry SDKs send to when only
// the host is set. gRPC is HTTP/2 without TLS (h2c) here, one length-prefixed
// protobuf message each way, so net/http serves the three unary Export
// methods and google.golang.org/grpc stays out of the binary.

var otlpGRPCMethods = map[string]otlpSignal{
	"/opentelemetry.proto.collector.trace.v1.TraceService/Export":     otlpTraces,
	"/opentelemetry.proto.collector.logs.v1.LogsService/Export":       otlpLogs,
	"/opentelemetry.proto.collector.metrics.v1.MetricsService/Export": otlpMetrics,
}

// gRPC status codes the receiver answers with.
const (
	grpcOK                = 0
	grpcInvalidArgument   = 3
	grpcResourceExhausted = 8
	grpcUnimplemented     = 12
	grpcInternal          = 13
	grpcUnavailable       = 14
)

type grpcError struct {
	code int
	msg  string
}

func (e *grpcError) Error() string { return e.msg }

// otlpGRPCServer is the tcp.Starter of the :4317 listener.
type otlpGRPCServer struct {
	addr string
	srv  *http.Server
}

func newOTLPGRPCServer(addr string, h *handler) *otlpGRPCServer {
	// Data comes over HTTP/2 only. Browsers speak it only over TLS, so no web
	// page can post here and the port needs no CORS or origin checks. HTTP/1.1
	// is read just to say what is wrong: an SDK set to http/protobuf (the Node
	// default) and pointed at 4317 would else see only a dropped connection.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &otlpGRPCServer{addr: addr, srv: &http.Server{
		Handler:           http.HandlerFunc(h.serveOTLPGRPC),
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
	}}
}

func (s *otlpGRPCServer) Start(context.Context) error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	go func() {
		if err := s.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("OTLP gRPC server error", "err", err)
		}
	}()
	return nil
}

// Stop lets running exports finish, then drops the connections clients keep.
func (s *otlpGRPCServer) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.srv.Shutdown(ctx); err != nil {
		return s.srv.Close()
	}
	return nil
}

func (h *handler) serveOTLPGRPC(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")
	if r.ProtoMajor != 2 || r.Method != http.MethodPost || !(ct == "application/grpc" || strings.HasPrefix(ct, "application/grpc+") || strings.HasPrefix(ct, "application/grpc;")) {
		http.Error(w, "this port takes OTLP over gRPC (OTEL_EXPORTER_OTLP_PROTOCOL=grpc); send OTLP over HTTP to port 4318 or 8000", http.StatusUnsupportedMediaType)
		return
	}

	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Accept-Encoding", "gzip, zstd")
	w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")

	reply, err := h.exportOTLPGRPC(r)
	if err != nil {
		code := grpcInternal
		var ge *grpcError
		if errors.As(err, &ge) {
			code = ge.code
		}
		slog.Warn("sentry: otlp grpc request refused", "path", r.URL.Path, "grpc_status", code, "err", err)
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Grpc-Status", strconv.Itoa(code))
		w.Header().Set("Grpc-Message", grpcMessage(err.Error()))
		return
	}

	frame := make([]byte, 5, 5+len(reply))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(reply)))
	_, _ = w.Write(append(frame, reply...))
	w.Header().Set("Grpc-Status", strconv.Itoa(grpcOK))
}

// exportOTLPGRPC stores one Export call and returns its response message.
func (h *handler) exportOTLPGRPC(r *http.Request) ([]byte, error) {
	signal, ok := otlpGRPCMethods[r.URL.Path]
	if !ok {
		return nil, &grpcError{grpcUnimplemented, "unknown method " + r.URL.Path}
	}
	msg, err := readGRPCMessage(r)
	if err != nil {
		return nil, err
	}

	// The detected headers are the ingestion pipeline's own; this port has no
	// detection, so a client must not set them. The project comes from the
	// metadata x-buggregator-project or x-sentry-auth.
	r.Header.Del(httpserver.HeaderDetectedType)
	r.Header.Del(httpserver.HeaderDetectedProject)

	rejected, err := h.storeOTLP(signal, msg, false, h.otlpProject(r))
	if err != nil {
		var bad *otlpDecodeError
		if errors.As(err, &bad) {
			return nil, &grpcError{grpcInvalidArgument, err.Error()}
		}
		// Not stored: exporters send again on UNAVAILABLE, not on INTERNAL.
		return nil, &grpcError{grpcUnavailable, err.Error()}
	}
	return otlpResponseProto(signal, rejected), nil
}

// readGRPCMessage reads the one message of a unary call: a compressed flag,
// a 4-byte big-endian length, the message.
func readGRPCMessage(r *http.Request) ([]byte, error) {
	body, err := readCapped(r.Body)
	if errors.Is(err, errPayloadTooLarge) {
		return nil, &grpcError{grpcResourceExhausted, err.Error()}
	}
	if err != nil {
		return nil, err
	}
	if len(body) < 5 {
		return nil, &grpcError{grpcInvalidArgument, "malformed gRPC frame: no length prefix"}
	}
	flag, size, msg := body[0], binary.BigEndian.Uint32(body[1:5]), body[5:]
	if uint64(size) != uint64(len(msg)) {
		return nil, &grpcError{grpcInvalidArgument, fmt.Sprintf("malformed gRPC frame: length %d, got %d bytes", size, len(msg))}
	}
	switch flag {
	case 0:
		return msg, nil
	case 1:
	default:
		return nil, &grpcError{grpcInvalidArgument, fmt.Sprintf("malformed gRPC frame: compressed flag %d", flag)}
	}

	switch enc := r.Header.Get("Grpc-Encoding"); enc {
	case "gzip":
		msg, err = decompressGzip(msg)
	case "zstd":
		msg, err = decompressZstd(msg)
	case "", "identity":
		return nil, &grpcError{grpcInternal, "compressed message without grpc-encoding"}
	default:
		return nil, &grpcError{grpcUnimplemented, "grpc-encoding " + enc + " is not supported, use gzip or zstd"}
	}
	switch {
	case errors.Is(err, errPayloadTooLarge):
		return nil, &grpcError{grpcResourceExhausted, err.Error()}
	case err != nil:
		return nil, &grpcError{grpcInvalidArgument, "cannot decompress the message: " + err.Error()}
	}
	return msg, nil
}

// grpcMessage percent-encodes a status message: printable ASCII except "%"
// goes as is.
func grpcMessage(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= ' ' && c <= '~' && c != '%' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
