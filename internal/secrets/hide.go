package secrets

import (
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Mark stands where Text, JSON and URL took a secret out.
const Mark = "***"

// Unlike Scrub, which guards what leaves the machine and masks any name with
// a secret word in it, the functions here hide secrets in what a person reads
// later to find a bug: max_tokens, progressToken and page tokens stay.

// secretEndings end the name of a secret, in lower case and without
// separators: stripe_api_key, refreshToken, X-Auth-Token.
var secretEndings = []string{
	"token", "password", "passwd", "pwd", "passphrase", "secret", "apikey", "accesskey",
	"accesskeyid", "secretkey", "privatekey", "authorization", "cookie", "credential", "credentials",
}

// plainEndings end names that only look like one: a place in a list or the
// number of a progress report.
var plainEndings = []string{"progresstoken", "pagetoken", "continuationtoken", "cursortoken", "synctoken"}

var separators = strings.NewReplacer("_", "", "-", "", ".", "", " ", "")

// Field reports whether a field, variable or parameter of this name holds a
// secret, whatever its spelling: apiKey, API_KEY, api-key.
func Field(name string) bool {
	n := strings.ToLower(separators.Replace(name))
	for _, e := range plainEndings {
		if strings.HasSuffix(n, e) {
			return false
		}
	}
	for _, e := range secretEndings {
		if strings.HasSuffix(n, e) {
			return true
		}
	}
	return false
}

// Header reports whether the value of an HTTP header is a secret. A header's
// name says less than a field's, so a secret word anywhere is enough.
func Header(name string) bool {
	n := strings.ToLower(name)
	for _, word := range []string{"authorization", "cookie", "token", "secret", "key", "password"} {
		if strings.Contains(n, word) {
			return true
		}
	}
	return Field(name)
}

var (
	// Headers in a text whose whole line is a secret.
	headerLine = regexp.MustCompile(`(?im)^([ \t]*(?:set-cookie|cookie|(?:proxy-)?authorization)[ \t]*:[ \t]*)[^\s:].*$`)
	pemKey     = regexp.MustCompile(`(?s)-----BEGIN ([A-Z ]*PRIVATE KEY)-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	scheme     = regexp.MustCompile(`(?i)\b(bearer|basic|digest)(\s+)([A-Za-z0-9._~+/=-]{8,})`)
	// "name": "value" or a number, also inside a string of JSON (\"name\": \"value\").
	jsonField = regexp.MustCompile(`(\\*")([\w.-]+)(\\*"\s*:\s*)(?:\\+"(?:[^"\\]|\\[^"])*\\+"|"(?:[^"\\]|\\.)*(?:"|$)|-?\d[\d.eE+-]*)`)
	// name=value, name: value. A value never starts with ":", so Class::method stays.
	textField = regexp.MustCompile(`([\w.-]+)(\s*[=:]\s*)("(?:[^"\\]|\\.)*"|'[^']*'|[^\s&,;"'<>:][^\s&,;"'<>]*)`)
	// --name value
	flag = regexp.MustCompile(`(^|\s)(--?[\w-]+)(\s+)("(?:[^"\\]|\\.)*"|'[^']*'|[^\s"'-]\S*)`)
	// Beginnings of known keys that tokenShape lacks.
	moreShapes = regexp.MustCompile(`\b(?:github_pat_[A-Za-z0-9_]{20,}|[sr]k_(?:live|test)_[A-Za-z0-9]{10,}|glpat-[A-Za-z0-9_-]{16,}|AIza[A-Za-z0-9_-]{30,}|ASIA[0-9A-Z]{16})`)
)

// Text hides the secrets of a plain text: name=value and name: value by the
// name, command line flags, credentials in addresses, Bearer …, keys with a
// known beginning, and fields of JSON in the text.
func Text(s string) string {
	if t := strings.TrimSpace(s); len(t) > 1 && (t[0] == '{' || t[0] == '[') {
		if out, _, ok := hideJSON([]byte(s)); ok {
			return string(out)
		}
	}
	// The expressions are slow and most texts have nothing for them.
	low := strings.ToLower(s)
	if hasAny(low, "://") {
		s = urlCreds.ReplaceAllString(s, "${1}"+Mark+"@")
	}
	if hasAny(low, "bearer", "basic", "digest") {
		s = replace(scheme, s, func(m []string) string {
			if !likeKey(m[3]) {
				return m[0]
			}
			return m[1] + m[2] + Mark
		})
	}
	if hasAny(low, "token", "pass", "pwd", "secret", "key", "auth", "cookie", "credential") {
		s = hideNamed(s)
	}
	if hasAny(s, "sk-", "gh", "xox", "AKIA", "h2a_", "eyJ") {
		s = tokenShape.ReplaceAllString(s, Mark)
	}
	if hasAny(s, "github_pat_", "k_live_", "k_test_", "glpat-", "AIza", "ASIA") {
		s = moreShapes.ReplaceAllString(s, Mark)
	}
	return s
}

func hasAny(s string, words ...string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// hideNamed hides what a name before it gives away.
func hideNamed(s string) string {
	s = pemKey.ReplaceAllString(s, "-----BEGIN ${1}-----"+Mark+"-----END ${1}-----")
	s = headerLine.ReplaceAllString(s, "${1}"+Mark)
	s = replace(jsonField, s, func(m []string) string {
		if !Field(m[2]) {
			return m[0]
		}
		quote := m[1]
		return m[1] + m[2] + m[3] + quote + Mark + quote
	})
	s = replace(textField, s, func(m []string) string {
		if !Field(m[1]) || strings.HasPrefix(m[3], Mark) || strings.Contains(m[2], ":") && isErrorName(m[1]) {
			return m[0]
		}
		return m[1] + m[2] + Mark
	})
	s = replace(flag, s, func(m []string) string {
		if !Field(m[2]) {
			return m[0]
		}
		return m[1] + m[2] + m[3] + Mark
	})
	return s
}

func replace(re *regexp.Regexp, s string, f func(groups []string) string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string { return f(re.FindStringSubmatch(m)) })
}

// likeKey tells «Bearer a1b2c3d4» from «Bearer authentication».
func likeKey(s string) bool {
	return len(s) >= 20 || strings.ContainsAny(s, "0123456789=_+/")
}

// URL hides the credentials of an address and the values of its query
// parameters, by their names. The rest stays as it was written.
func URL(raw string) string {
	raw = urlCreds.ReplaceAllString(raw, "${1}"+Mark+"@")
	base, query, ok := strings.Cut(raw, "?")
	if !ok {
		return raw
	}
	query, fragment, hasFragment := strings.Cut(query, "#")
	params := strings.Split(query, "&")
	for i, p := range params {
		name, value, _ := strings.Cut(p, "=")
		plain, err := url.QueryUnescape(name)
		if err != nil {
			plain = name
		}
		// ?key=… is how Google and many small services take a key.
		if value != "" && (Field(plain) || strings.EqualFold(plain, "key")) {
			params[i] = name + "=" + Mark
		}
	}
	raw = base + "?" + strings.Join(params, "&")
	if hasFragment {
		raw += "#" + fragment
	}
	return raw
}

// JSON hides the secrets of a JSON document: the values of fields by their
// names at any depth, and secrets in the text of all others. Everything else
// stays byte for byte, the order of fields too. hidden names the fields that
// were hidden as a whole («customer.api_key», «keys[0].token»). A document that
// cannot be read is hidden as a text; bytes that are no UTF-8 become \uFFFD.
func JSON(raw []byte) (out []byte, hidden []string) {
	if out, hidden, ok := hideJSON(raw); ok {
		return out, hidden
	}
	return []byte(Text(string(raw))), nil
}

// level is an open object or array of the document.
type level struct {
	array  bool
	index  int
	name   string // the field being read
	isName bool   // the next string is a field's name
	path   string // where the level stands
	secret bool   // it is the value of a secret field
}

// hideJSON copies the document and replaces single values on the way.
func hideJSON(raw []byte) (out []byte, hidden []string, ok bool) {
	if !json.Valid(raw) {
		return nil, nil, false
	}
	raw = bytes.ToValidUTF8(raw, []byte("\uFFFD"))
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var buf bytes.Buffer
	var stack []level
	copied, end := 0, 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, false
		}
		start := end
		end = int(dec.InputOffset())
		for start < end && strings.IndexByte(" \t\r\n,:", raw[start]) >= 0 {
			start++
		}
		var top *level
		if len(stack) > 0 {
			top = &stack[len(stack)-1]
		}
		if d, isDelim := tok.(json.Delim); isDelim && (d == '}' || d == ']') {
			stack = stack[:len(stack)-1]
			continue
		}
		if top != nil && !top.array && top.isName {
			top.name, _ = tok.(string)
			top.isName = false
			continue
		}
		path, secret := "", false
		if top != nil {
			if top.array {
				path, secret = top.path+"["+strconv.Itoa(top.index)+"]", top.secret
				top.index++
			} else {
				path, secret = strings.TrimPrefix(top.path+"."+top.name, "."), top.secret || Field(top.name)
				top.isName = true
			}
		}
		put := func(value string) {
			buf.Write(raw[copied:start])
			buf.WriteString(value)
			copied = end
		}
		switch v := tok.(type) {
		case json.Delim:
			// {"password": {"type": "string"}} is a schema: a field's name, no secret.
			secret = secret && !(v == '{' && isSchema(raw[start:]))
			stack = append(stack, level{array: v == '[', isName: v == '{', path: path, secret: secret})
		case json.Number:
			if secret {
				put(`"` + Mark + `"`)
				hidden = append(hidden, path)
			}
		case string:
			if secret {
				if v != "" {
					put(`"` + Mark + `"`)
					hidden = append(hidden, path)
				}
			} else if clean := Text(v); clean != v {
				put(quote(clean))
			}
		}
	}
	buf.Write(raw[copied:])
	return buf.Bytes(), hidden, true
}

// isSchema reports whether the object at the start of raw is a JSON schema.
func isSchema(raw []byte) bool {
	var s struct {
		Type any    `json:"type"`
		Ref  string `json:"$ref"`
	}
	if json.NewDecoder(bytes.NewReader(raw)).Decode(&s) != nil {
		return false
	}
	kind := s.Type
	if list, ok := kind.([]any); ok && len(list) > 0 {
		kind = list[0]
	}
	switch kind {
	case "string", "number", "integer", "boolean", "object", "array", "null":
		return true
	}
	return s.Ref != ""
}

func quote(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}
