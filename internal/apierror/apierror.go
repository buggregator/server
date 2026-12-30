// Package apierror is the body of an API error: {"message", "code", "kind"}.
// A client branches on the kind, never on the message. The kinds are those of
// the HTTP API of Buggregator Trap.
package apierror

import (
	"encoding/json"
	"net/http"
)

const (
	InvalidArgument = "invalid_argument"
	LimitExceeded   = "limit_exceeded" // a regular expression that took too long
	NotFound        = "not_found"
	Timeout         = "timeout" // a wait that ran out
	Internal        = "internal"
)

// Kind is the kind of an error by its status. A client reads a kind it does not
// know as Internal, so that is what the statuses without one of their own have.
func Kind(code int) string {
	switch code {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusUnsupportedMediaType, http.StatusRequestEntityTooLarge:
		return InvalidArgument
	case http.StatusNotFound:
		return NotFound
	case http.StatusRequestTimeout:
		return Timeout
	}
	return Internal
}

// Body is the body of an error.
func Body(msg string, code int) map[string]any {
	return map[string]any{"message": msg, "code": code, "kind": Kind(code)}
}

// With is Body with one more field.
func With(msg string, code int, name string, value any) map[string]any {
	body := Body(msg, code)
	body[name] = value
	return body
}

// Write answers an error.
func Write(w http.ResponseWriter, msg string, code int) { WriteKind(w, msg, code, Kind(code)) }

// WriteKind answers an error whose kind its status does not tell.
func WriteKind(w http.ResponseWriter, msg string, code int, kind string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(With(msg, code, "kind", kind))
}
