package sentry

import (
	"net/url"
	"strings"
)

// classifySpan extracts service graph metadata from raw span attributes.
// Returns peer_type ("db", "http", "cache", "queue", "unknown") and peer_address.
func classifySpan(span RawSpan) (peerType string, peerAddress string) {
	op := span.Op
	attrs := span.Data

	switch {
	case opIn(op, "db"):
		peerType = "db"
		// OpenTelemetry sends db.name and net.peer.name, or in newer versions
		// db.namespace and server.address. An embedded database (SQLite) has
		// none of them: its system names it.
		peerAddress = firstNonEmpty(
			attrs["server.address"],
			attrs["db.server.address"],
			attrs["db.name"],
			attrs["net.peer.name"],
			attrs["db.namespace"],
			attrs["db.system.name"],
			attrs["db.system"],
		)
	case op == "http.client":
		peerType = "http"
		peerAddress = httpPeer(span)
	case opIn(op, "cache"):
		peerType = "cache"
		peerAddress = attrs["server.address"]
	case opIn(op, "queue"):
		peerType = "queue"
		// The name is what sentry-laravel and OpenTelemetry send.
		peerAddress = firstNonEmpty(attrs["messaging.destination.name"], attrs["messaging.destination"])
	default:
		peerType = "unknown"
	}

	return
}

// opIn: the op is the category itself or one of its kinds ("db",
// "db.sql.query"). The Sentry Python SDK and the OTLP receiver send plain "db".
func opIn(op, category string) bool {
	return op == category || strings.HasPrefix(op, category+".")
}

// httpPeer names the host an outgoing HTTP call went to: the URL attribute
// (Sentry http.url, OTel url.full or the older http.url/url), else OTel
// server.address[:server.port], else the URL in a Sentry-style description
// ("POST http://checkout-api/orders").
func httpPeer(span RawSpan) string {
	attrs := span.Data
	for _, key := range []string{"http.url", "url.full", "url"} {
		if host := urlHost(attrs[key]); host != "" {
			return host
		}
	}
	if host := attrs["server.address"]; host != "" {
		if port := attrs["server.port"]; port != "" {
			return host + ":" + port
		}
		return host
	}
	for _, field := range strings.Fields(span.Description) {
		if host := urlHost(field); host != "" {
			return host
		}
	}
	return ""
}

func urlHost(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return ""
	}
	return u.Host
}

// extractServiceName extracts the service name from span attributes or SDK info.
func extractServiceName(span RawSpan, sdk *SDK) string {
	if name := span.Data["service.name"]; name != "" {
		return name
	}
	if sdk != nil && sdk.Name != "" {
		return sdk.Name
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
