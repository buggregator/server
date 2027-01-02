package proxy

import (
	"bytes"
	"maps"
	"net"
	"net/http"
	"net/url"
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

// keysOf are the keys req was sent with.
func keysOf(req *capturedRequest) (keys []string) {
	add := func(v string) {
		if len(v) >= minKey {
			keys = append(keys, v)
		}
	}
	for name, values := range req.Headers {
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
	for name, values := range req.Query {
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
	known := keysOf(req)
	h := &hider{keys: secrets.NewKeys(known), known: known, fields: toProvider && !modelCall}
	req.hide, req.modelCall = h, modelCall
	req.Headers = h.headers(req.Headers)
	req.URL = maskURLKey(req.URL)
	// A key the request was sent with may stand in the address too, under any name.
	clean := h.address(req.URL)
	req.urlMasked = clean != req.URL
	req.URL, req.URI = clean, h.keys.Text(req.URI)
	query := maps.Clone(req.Query)
	for name, values := range query {
		values = slices.Clone(values)
		for i, v := range values {
			if isKeyParam(name) {
				values[i] = maskSecret(v)
			} else {
				values[i] = h.keys.Text(v)
			}
		}
		query[name] = values
	}
	req.Query = query
}

// address hides the keys in a URL, however they are escaped. The parts without
// one stay as they were sent.
func (h *hider) address(raw string) string {
	var b strings.Builder
	raw = h.keys.Text(raw)
	inQuery := false
	for raw != "" {
		end := strings.IndexAny(raw, "/?&=")
		part, sep := raw, ""
		if end >= 0 {
			part, sep = raw[:end], raw[end:end+1]
		}
		raw = raw[len(part)+len(sep):]
		decode, encode := url.PathUnescape, url.PathEscape
		if inQuery {
			decode, encode = url.QueryUnescape, url.QueryEscape
		}
		if plain, err := decode(part); err == nil {
			if clean := h.keys.Text(plain); clean != plain {
				part = strings.ReplaceAll(encode(clean), url.QueryEscape(secrets.Mark), secrets.Mark)
			}
		}
		b.WriteString(part + sep)
		inQuery = inQuery || sep == "?"
	}
	return b.String()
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
		for _, v := range query[name] {
			if isKeyParam(name) && strings.HasPrefix(v, secrets.Mark) || urlMasked && strings.Contains(v, secrets.Mark) {
				return name + " in the URL"
			}
		}
	}
	if urlMasked && strings.Contains(u.Path, secrets.Mark) {
		return "path of the URL"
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
