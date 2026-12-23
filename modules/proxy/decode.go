package proxy

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// decodedBody returns the body as stored for the UI: decoded per the
// Content-Encoding header (gzip, deflate, br, zstd; several in the order they were
// applied), so a gzip answer is shown as text. The client still gets the
// original bytes. The output is capped at maxBodySize+1 bytes, and a body cut
// at the capture limit decodes as far as it goes. An unknown encoding or one
// that fails at once leaves the body as it came.
func decodedBody(body []byte, headers http.Header) []byte {
	// Codings may come on one line or on several header lines.
	enc := strings.Join(headers.Values("Content-Encoding"), ",")
	if enc == "" || len(body) == 0 {
		return body
	}
	codings := strings.Split(enc, ",")
	out := body
	for i := len(codings) - 1; i >= 0; i-- {
		d, ok := decode(out, strings.ToLower(strings.TrimSpace(codings[i])))
		if !ok {
			return body
		}
		out = d
	}
	return out
}

func decode(data []byte, coding string) ([]byte, bool) {
	if coding == "identity" || coding == "" {
		return data, true
	}
	r, err := newDecoder(bytes.NewReader(data), coding)
	if err != nil {
		return nil, false
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, maxBodySize+1))
	if len(out) == 0 && err != nil {
		return nil, false
	}
	return out, true
}

// NewDecoder reads body decoded per its Content-Encoding header, as it comes:
// it asks body for no more than the next decoded bytes need.
func NewDecoder(body io.Reader, headers http.Header) (io.ReadCloser, error) {
	codings := strings.Split(strings.Join(headers.Values("Content-Encoding"), ","), ",")
	out := io.NopCloser(body)
	for i := len(codings) - 1; i >= 0; i-- {
		coding := strings.ToLower(strings.TrimSpace(codings[i]))
		if coding == "identity" || coding == "" {
			continue
		}
		d, err := newDecoder(out, coding)
		if err != nil {
			return nil, err
		}
		out = d
	}
	return out, nil
}

func newDecoder(r io.Reader, coding string) (io.ReadCloser, error) {
	switch coding {
	case "gzip", "x-gzip":
		return gzip.NewReader(r)
	case "deflate":
		// RFC 9110 deflate is zlib-wrapped; some servers send raw deflate.
		br := bufio.NewReader(r)
		if head, err := br.Peek(2); err == nil && isZlibHeader(head) {
			return zlib.NewReader(br)
		}
		return flate.NewReader(br), nil
	case "br":
		return io.NopCloser(brotli.NewReader(r)), nil
	case "zstd":
		// The decoder allocates the declared window up front: cap it at the
		// HTTP zstd limit (RFC 9659: 8 MB), else a 10-byte body asks for 512 MB.
		zr, err := zstd.NewReader(r, zstd.WithDecoderMaxWindow(8<<20), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		return zr.IOReadCloser(), nil
	}
	return nil, fmt.Errorf("unknown content encoding %q", coding)
}

// isZlibHeader reports the two-byte header of RFC 1950: method 8 and a
// checksum over both bytes.
func isZlibHeader(b []byte) bool {
	return b[0]&0x0f == 8 && (uint(b[0])<<8|uint(b[1]))%31 == 0
}
