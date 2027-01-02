package proxy

import (
	"bytes"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/secrets"
)

// The keys a person or an agent signs in to a model provider with are masked
// in the dumps: in every request to a provider's own host, whatever its path,
// and in a model call to any other host. Other requests are stored as sent.

// providerHosts name the provider behind a host; suffixes match subdomains.
var providerHosts = []struct{ suffix, provider string }{
	{"openai.azure.com", "azure"},
	{"cognitiveservices.azure.com", "azure"},
	{"services.ai.azure.com", "azure"},
	{"openai.com", "openai"},
	{"anthropic.com", "anthropic"},
	{"generativelanguage.googleapis.com", "gemini"},
	{"aiplatform.googleapis.com", "vertex"},
	{"openrouter.ai", "openrouter"},
	{"groq.com", "groq"},
	{"mistral.ai", "mistral"},
	{"deepseek.com", "deepseek"},
	{"x.ai", "xai"},
	{"ollama.com", "ollama"},
}

// signInHosts are where agents (Claude Code, Codex) sign in and send the same
// key to, beside the API of their provider.
var signInHosts = []string{"claude.ai", "claude.com", "chatgpt.com"}

// Provider is the model provider whose own API host this is, "" for any other.
func Provider(host string) string {
	for _, h := range providerHosts {
		if isHost(host, h.suffix) {
			return h.provider
		}
	}
	return ""
}

// isHost reports whether host, with a port or without, is domain or under it.
func isHost(host, domain string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func takesProviderKey(host string) bool {
	return Provider(host) != "" || slices.ContainsFunc(signInHosts, func(d string) bool { return isHost(host, d) })
}

// hider hides keys in the bodies of an exchange; nil leaves them as they are.
type hider struct {
	keys  *secrets.Keys // those the request was sent with
	known []string      // the same, as they are
	// fields: also what the names of fields give away, as the tokens of a
	// sign-in. Not in a model call: its body is the conversation.
	fields bool
}

func (h *hider) body(b []byte) []byte {
	if h == nil || len(b) == 0 {
		return b
	}
	if h.fields {
		b, _ = secrets.JSON(b)
	}
	return h.keys.JSON(b)
}

// withoutCutKey is the start of a longer body without the beginning of a key at
// its end: cut, the key would not be found.
func (h *hider) withoutCutKey(b []byte) []byte {
	if h == nil {
		return b
	}
	for _, k := range h.known {
		for n := len(k) - 1; n >= 8; n-- {
			if bytes.HasSuffix(b, []byte(k[:n])) {
				return b[:len(b)-n]
			}
		}
	}
	return b
}

// headers are h without its keys, in a copy: the transport may still hold the
// originals.
func (h *hider) headers(from http.Header) http.Header {
	if h == nil {
		return from
	}
	out := from.Clone()
	for name, values := range out {
		for i, v := range values {
			values[i] = h.header(name, v)
		}
	}
	return out
}

func (h *hider) header(name, v string) string {
	switch {
	case isCookie(name):
		return secrets.Mark
	case secrets.Field(name):
		return maskSecret(v)
	case name == "Location" || name == "Referer":
		v = secrets.URL(v)
	}
	return h.keys.Text(v)
}

func isCookie(name string) bool { return name == "Cookie" || name == "Set-Cookie" }

// isKeyParam reports whether a query parameter holds a key. Gemini takes it as
// ?key=…
func isKeyParam(name string) bool { return secrets.Field(name) || strings.EqualFold(name, "key") }

// minKey is the length from which a key is looked for in the bodies: a shorter
// one («ollama», «test») may be a word of the conversation.
const minKey = 16

var lowerHex = regexp.MustCompile(`%[0-9A-F]{2}`)

// KeysOf are the keys a request with these headers and this query is sent with.
func KeysOf(headers http.Header, query url.Values) *secrets.Keys {
	return secrets.NewKeys(keysOf(headers, query))
}

func keysOf(headers http.Header, query url.Values) (keys []string) {
	add := func(v string) {
		if len(v) < minKey {
			return
		}
		keys = append(keys, v)
		if esc := url.QueryEscape(v); esc != v { // as it stands in an address inside a text
			for _, e := range []string{esc, url.PathEscape(v), strings.ReplaceAll(esc, "%2F", "/")} {
				keys = append(keys, e, lowerHex.ReplaceAllStringFunc(e, strings.ToLower))
			}
		}
	}
	for name, values := range headers {
		for _, v := range values {
			switch {
			case isCookie(name):
				for _, c := range (&http.Request{Header: http.Header{"Cookie": {v}}}).Cookies() {
					add(c.Value)
				}
			case secrets.Field(name):
				_, secret := cutScheme(v)
				add(secret)
			}
		}
	}
	for name, values := range query {
		if isKeyParam(name) {
			for _, v := range values {
				add(v)
			}
		}
	}
	return keys
}

// maskKeys hides the keys of a captured request and has DumpPayload hide them
// in the bodies and in the answer. toProvider: it was sent to a provider's own
// host.
func maskKeys(req *capturedRequest, toProvider, modelCall bool) {
	known := keysOf(req.Headers, req.Query)
	h := &hider{keys: secrets.NewKeys(known), known: known, fields: toProvider && !modelCall}
	req.hide, req.modelCall = h, modelCall
	req.Headers = h.headers(req.Headers)
	req.URL = maskURLKey(req.URL)
	// A key the request was sent with may stand in the address too, under any name.
	clean := h.address(req.URL)
	req.urlMasked = clean != req.URL
	req.URL, req.URI = clean, h.path(req.URI)
	query := make(map[string][]string, len(req.Query))
	for name, values := range req.Query {
		values = slices.Clone(values)
		for i, v := range values {
			if isKeyParam(name) {
				values[i] = maskSecret(v)
			} else {
				values[i] = h.param(v)
			}
		}
		name = h.param(name)
		query[name] = append(query[name], values...)
	}
	req.Query = query
}

// address hides the keys in a URL, however they are escaped. The parts without
// one stay as they were sent.
func (h *hider) address(raw string) string {
	raw = h.keys.Text(raw)
	path, query, hasQuery := strings.Cut(raw, "?")
	origin := ""
	if i := strings.Index(path, "://"); i >= 0 {
		if j := strings.IndexByte(path[i+3:], '/'); j >= 0 {
			origin, path = path[:i+3+j], path[i+3+j:]
		} else {
			origin, path = path, ""
		}
	}
	raw = origin + h.path(path)
	if !hasQuery {
		return raw
	}
	params := strings.Split(query, "&")
	for i, p := range params {
		name, value, hasValue := strings.Cut(p, "=")
		params[i] = h.inQuery(name)
		if hasValue {
			params[i] += "=" + h.inQuery(value)
		}
	}
	return raw + "?" + strings.Join(params, "&")
}

// inQuery hides the keys in a name or a value of a raw query. A + there is a
// space, or a + that somebody forgot to escape.
func (h *hider) inQuery(s string) string {
	if clean := h.escaped(s, url.QueryUnescape, url.QueryEscape); clean != s {
		return clean
	}
	return h.escaped(s, url.PathUnescape, url.QueryEscape)
}

// path hides the keys in the path of a URL: in its segments first, so that the
// others stay as they are, then in the whole, for a key with a plain / in it.
func (h *hider) path(raw string) string {
	segments := strings.Split(raw, "/")
	for i, s := range segments {
		segments[i] = h.escaped(s, url.PathUnescape, url.PathEscape)
	}
	return h.escaped(strings.Join(segments, "/"), url.PathUnescape, func(s string) string { return (&url.URL{Path: s}).EscapedPath() })
}

// maxEscaped is how many times a key may be escaped and still be found.
const maxEscaped = 3

// anyPercent finds each % with what it escapes, if anything.
var anyPercent = regexp.MustCompile(`%(?:[0-9A-Fa-f]{2})?`)

// escapeStray escapes each % that escapes nothing: it must not stop the decoding.
func escapeStray(s string) string {
	return anyPercent.ReplaceAllStringFunc(s, func(m string) string {
		if m == "%" {
			return "%25"
		}
		return m
	})
}

// escaped hides the keys in a text that may be escaped, also more than once.
func (h *hider) escaped(s string, decode func(string) (string, error), encode func(string) string) string {
	return h.unwrap(s, decode, encode, maxEscaped)
}

func (h *hider) unwrap(s string, decode func(string) (string, error), encode func(string) string, more int) string {
	if clean := h.keys.Text(s); clean != s || more == 0 {
		return clean
	}
	plain, err := decode(escapeStray(s))
	if err != nil || plain == s {
		return s
	}
	clean := h.unwrap(plain, decode, encode, more-1)
	if clean == plain {
		return s
	}
	return strings.ReplaceAll(encode(clean), url.QueryEscape(secrets.Mark), secrets.Mark)
}

// param hides the keys in a name or a value of a query that was read once: a +
// that was not escaped has become a space.
func (h *hider) param(s string) string {
	if clean := h.escaped(s, url.QueryUnescape, url.QueryEscape); clean != s {
		return clean
	}
	if plus := strings.ReplaceAll(s, " ", "+"); plus != s {
		if clean := h.keys.Text(plus); clean != plus {
			return clean
		}
	}
	return s
}

// maskURLKey masks the keys in the query; the rest of the URL stays as it was
// sent.
func maskURLKey(raw string) string {
	base, query, ok := strings.Cut(raw, "?")
	if !ok {
		return raw
	}
	parts := strings.Split(query, "&")
	for i, part := range parts {
		name, value, _ := strings.Cut(part, "=")
		if n, err := url.QueryUnescape(name); err != nil || !isKeyParam(n) {
			continue
		}
		if v, err := url.QueryUnescape(value); err == nil {
			value = v
		}
		parts[i] = name + "=" + secrets.Mark + url.QueryEscape(strings.TrimPrefix(maskSecret(value), secrets.Mark))
	}
	return base + "?" + strings.Join(parts, "&")
}

// maskSecret keeps the scheme ("Bearer") and the last four characters of a
// long secret, enough to tell two keys apart.
func maskSecret(v string) string {
	scheme, secret := cutScheme(v)
	if len(secret) >= 20 {
		return scheme + secrets.Mark + secret[len(secret)-4:]
	}
	return scheme + secrets.Mark
}

// cutScheme parts "Bearer abc" into "Bearer " and "abc".
func cutScheme(v string) (scheme, secret string) {
	if before, after, ok := strings.Cut(v, " "); ok {
		return before + " ", after
	}
	return "", v
}

// MaskKeysLike masks the keys of req, a dump sent again: when it goes to a
// model provider, and when those of the dump, with these headers and this URL,
// are masked. modelCall: the dump is one of a model call.
func MaskKeysLike(req *CapturedRequest, headers http.Header, rawURL string, modelCall bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		u = &url.URL{}
	}
	toProvider := takesProviderKey(req.Host) || takesProviderKey(u.Host)
	if modelCall || toProvider || MaskedKey(headers, u, false) != "" {
		maskKeys(req, toProvider, modelCall && req.URI == u.Path)
	}
}

// MaskedKey says where a request holds a key as maskKeys left it, "" when nowhere:
// such a key is of no use to the API. urlMasked: the dump had a key elsewhere in
// its address than in a parameter for one.
func MaskedKey(h http.Header, u *url.URL, urlMasked bool) string {
	for _, name := range slices.Sorted(maps.Keys(h)) {
		if !secrets.Field(name) {
			continue
		}
		for _, v := range h[name] {
			if strings.Contains(v, secrets.Mark) {
				return "header " + name
			}
		}
	}
	query := u.Query()
	for _, name := range slices.Sorted(maps.Keys(query)) {
		if urlMasked && strings.Contains(name, secrets.Mark) {
			return name + " in the URL"
		}
		for _, v := range query[name] {
			if isKeyParam(name) && strings.HasPrefix(v, secrets.Mark) || urlMasked && strings.Contains(v, secrets.Mark) {
				return name + " in the URL"
			}
		}
	}
	if urlMasked && strings.Contains(u.Path, secrets.Mark) {
		return "path of the URL"
	}
	if urlMasked && strings.Contains(u.RawQuery, secrets.Mark) { // in a pair Query cannot read
		return "query of the URL"
	}
	return ""
}

// bodyToStore is a body as a dump keeps it: decoded, without keys, capped.
// masked tells that a key was taken out.
func bodyToStore(body []byte, headers http.Header, h *hider) (stored string, masked bool) {
	body = decodedBody(body, headers)
	rest := ""
	if len(body) > maxBodySize {
		body, rest = h.withoutCutKey(body[:maxBodySize]), truncatedMark
	}
	clean := h.body(body)
	return string(clean) + rest, !bytes.Equal(clean, body)
}
