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
	"token", "password", "passwd", "pwd", "passphrase", "secret", "apikey", "accesskey", "subscriptionkey",
	"accesskeyid", "secretkey", "secretkeybase", "privatekey", "authorization", "cookie", "credential", "credentials",
	"passwords", "secrets", "apikeys", "accesskeys", "subscriptionkeys", "privatekeys", "cookies",
}

// plainEndings end names that only look like one: a place in a list or the
// number of a progress report.
var plainEndings = []string{"progresstoken", "nexttoken", "pagetoken", "continuationtoken", "cursortoken", "synctoken"}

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

// secretName is a name Field may know, as it stands in a text.
const secretName = `[\w.-]*(?:token|passwords?|passwd|pwd|passphrase|secrets?|(?:api|access|private|subscription)[_.-]?keys?|access[_.-]?key[_.-]?id|secret[_.-]?key(?:[_.-]?base)?|authorization|cookies?|credentials?)`

var (
	pemKey = regexp.MustCompile(`(?s)-----BEGIN ([A-Z ]*PRIVATE KEY)-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	scheme = regexp.MustCompile(`(?i)\b(bearer|basic|digest)(\s+)([A-Za-z0-9._~+/=-]{8,})`)
	// name=, name: , "name": , \"name\": , 'name' =>, name := , and PHP's
	// [name] => and ["name"]=> string(7)
	named = regexp.MustCompile(`(?i)(` + secretName + `)(\\*["']?\]?[ \t]*(?:=>|:=|[=:])[ \t]*(?:\s*string\(\d+\)[ \t]*)?)`)
	// --name value
	flag = regexp.MustCompile(`(?i)(?:^|[\s"'])--?` + secretName + `[ \t]+`)
	// Beginnings of known keys that tokenShape lacks.
	moreShapes = regexp.MustCompile(`\b(?:github_pat_[A-Za-z0-9_]{20,}|[sr]k_(?:live|test)_[A-Za-z0-9]{10,}|glpat-[A-Za-z0-9_-]{16,}|AIza[A-Za-z0-9_-]{30,}|ASIA[0-9A-Z]{16}|npm_[A-Za-z0-9]{30,}|hf_[A-Za-z0-9]{30,}|whsec_[A-Za-z0-9+/=]{20,})`)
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
	return hideShapes(s)
}

// hideShapes hides keys with a known beginning.
func hideShapes(s string) string {
	if hasAny(s, "sk-", "gh", "xox", "AKIA", "h2a_", "eyJ") {
		s = tokenShape.ReplaceAllString(s, Mark)
	}
	if hasAny(s, "github_pat_", "k_live_", "k_test_", "glpat-", "AIza", "ASIA", "npm_", "hf_", "whsec_") {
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
	lineEnd := -1 // of the line last looked at: one long line is not read again for each header
	s = hideAfter(named, s, func(m []string, before, rest string) int {
		if !Field(m[1]) {
			return 0
		}
		if isHeader(m[1], m[2], rest) {
			at := len(s) - len(rest)
			if at > lineEnd {
				lineEnd = len(s)
				if n := strings.IndexAny(rest, "\r\n"); n >= 0 {
					lineEnd = at + n
				}
			}
			return headerLen(before, rest, lineEnd-at)
		}
		return valueLen(rest)
	})
	return hideAfter(flag, s, func(m []string, _, rest string) int {
		n := valueLen(rest)
		if strings.HasPrefix(rest, "-") || proseWords[strings.ToLower(rest[:n])] || !Field(strings.Trim(m[0], " \t\r\n\"'-")) {
			return 0
		}
		return n
	})
}

// isHeader reports whether rest is the value of a header, which goes on after a
// space or a quote: a scheme before the key, many cookies.
func isHeader(name, sep, rest string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), "s")
	if !strings.HasSuffix(name, "authorization") && !strings.HasSuffix(name, "cookie") || rest == "" {
		return false
	}
	switch {
	case rest[0] == '[' || rest[0] == '{':
		return false
	case openingQuote(rest) != "": // "Cookie": "a=b" is a string, Cookie: "a"; b=c is not
		return !strings.ContainsAny(sep, `"'`)
	}
	if valueLen(rest) > 0 || strings.IndexByte(",;&<>", rest[0]) >= 0 {
		return true
	}
	// «undefined a1b2c3» is a scheme that got lost, «null» alone is no value.
	// Those words are short: the rest of a long line is not read for them.
	n := strings.IndexAny(rest[:min(len(rest), 16)], " \t\r\n;")
	if n < 1 || rest[n-1] == ',' { // "Authorization": null, "page": 2
		return false
	}
	more := strings.TrimLeft(rest[n:], " \t;")
	return more != "" && more[0] != '\r' && more[0] != '\n'
}

// headerLen is the length of a header's value: to the end of the line, or to
// the quote that closes the one right before the header's name. Its own quotes
// do not end it. In doubt it is too long: a key must not stay. line is where
// the line of rest ends.
func headerLen(before, rest string, line int) int {
	if before == "" || !isQuote(before[len(before)-1]) {
		return line
	}
	slashes := len(before) - 1 - len(strings.TrimRight(before[:len(before)-1], `\`))
	q := before[len(before)-1-slashes:]
	for from := 0; from < line; {
		end := closingQuote(rest[from:line], q)
		if end < 0 {
			break
		}
		end += from
		// "… username="bob", …": a quote with more behind it is the header's.
		if after := end + len(q); after == line || rest[after] == ' ' || rest[after] == '\t' {
			return end
		}
		from = end + len(q)
	}
	return line
}

func isQuote(c byte) bool { return c == '"' || c == '\'' }

// proseWords follow a flag in a sentence: «use --token or --password to log in».
var proseWords = map[string]bool{"or": true, "and": true, "to": true, "is": true, "for": true, "in": true, "with": true, "must": true, "was": true, "flag": true, "option": true}

// hideAfter puts Mark in place of what follows each match of re; length tells
// how much of rest that is, 0 to leave it. Quotes around it stay, and a list or
// an object in JSON becomes a string, so that JSON stays JSON.
func hideAfter(re *regexp.Regexp, s string, length func(m []string, before, rest string) int) string {
	var b strings.Builder
	copied := 0
	for _, at := range re.FindAllStringSubmatchIndex(s, -1) {
		if at[0] < copied {
			continue // inside a value hidden before
		}
		var m []string
		for i := 0; i < len(at); i += 2 {
			m = append(m, s[at[i]:at[i+1]])
		}
		n := length(m, s[:at[0]], s[at[1]:])
		if n == 0 {
			continue
		}
		quote := openingQuote(s[at[1] : at[1]+n])
		if quote == "" && len(m) > 2 {
			quote = openingQuote(m[2])
		}
		b.WriteString(s[copied:at[1]] + quote + Mark + quote)
		copied = at[1] + n
	}
	if copied == 0 {
		return s
	}
	return b.String() + s[copied:]
}

// openingQuote is the quote s starts with, with the backslashes before it: seven
// are JSON in JSON in JSON.
func openingQuote(s string) string {
	i := 0
	for i < len(s) && i < 7 && s[i] == '\\' {
		i++
	}
	if i < len(s) && isQuote(s[i]) {
		return s[:i+1]
	}
	return ""
}

// valueLen is the length of the value at the start of s: a string in quotes, a
// list, an object, or a word; 0 when there is none to hide. A value that is cut
// goes to the end.
func valueLen(s string) int {
	if s == "" {
		return 0
	}
	if q := openingQuote(s); q != "" {
		return stringLen(s, q)
	}
	switch s[0] {
	case '[', '{':
		depth := 0
		for i := 0; i < len(s); {
			if q := openingQuote(s[i:]); q != "" {
				i += stringLen(s[i:], q)
				continue
			}
			switch s[i] {
			case '[', '{':
				depth++
			case ']', '}':
				depth--
			}
			i++
			if depth == 0 {
				return i
			}
		}
		return len(s)
	case ':', '=', '}', ']', ')', '<', '>', ',', ';', '&': // Class::method, token == null, «Unexpected token: }»
		return 0
	}
	n := strings.IndexAny(s, " \t\r\n&,;\"'<>")
	if n < 0 {
		n = len(s)
	}
	switch strings.ToLower(strings.TrimRight(s[:n], "}])")) {
	case "null", "none", "nil", "undefined", "true", "false":
		return 0
	}
	// {token: abc}
	return len(strings.TrimRight(s[:n], "}])"))
}

// stringLen is the length of the string at the start of s, in quotes of q.
func stringLen(s, q string) int {
	if end := closingQuote(s[len(q):], q); end >= 0 {
		return len(q) + end + len(q)
	}
	return len(s)
}

// closingQuote is where the quote q closes what stands in s, -1 when it does
// not. q has 0, 1, 3 or 7 backslashes, by how often the text was put into JSON;
// with more of them before it the quote is a part of the string, or it closes
// one that ends with a backslash.
func closingQuote(s, q string) int {
	slashes := 0
	for i := range len(s) {
		if s[i] == '\\' {
			slashes++
			continue
		}
		if own := len(q) - 1; s[i] == q[own] && slashes >= own && (slashes-own)%(2*len(q)) == 0 {
			return i - own
		}
		slashes = 0
	}
	return -1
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
	raw, fragment, hasFragment := strings.Cut(raw, "#")
	if base, query, ok := strings.Cut(raw, "?"); ok {
		raw = base + "?" + hideParams(query)
	}
	if hasFragment {
		raw += "#" + hideParams(fragment)
	}
	return hideShapes(raw)
}

func hideParams(query string) string {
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
	return strings.Join(params, "&")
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
	schema bool   // a secret field's schema, not its value
	under  bool   // it stands under a secret field, be it in its schema
	below  int    // how deep under the outermost secret field
}

const (
	// schemaDepth bounds the search for a schema under a secret field: each
	// level is read again.
	schemaDepth = 8
	maxPath     = 64 // levels
	maxHidden   = 100
)

// schemaWords say what a field is, not what is in it.
var schemaWords = map[string]bool{"type": true, "title": true, "description": true, "format": true, "$ref": true, "$schema": true,
	"minLength": true, "maxLength": true, "minimum": true, "maximum": true, "pattern": true, "required": true, "nullable": true}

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
		path, secret, under, below := "", false, false, 0
		if top != nil {
			path, secret, under, below = top.path, top.secret, top.under, top.below+1
			if top.array {
				if len(stack) <= maxPath {
					path += "[" + strconv.Itoa(top.index) + "]"
				}
				top.index++
			} else {
				if len(stack) <= maxPath {
					path = strings.TrimPrefix(path+"."+top.name, ".")
				}
				if !secret && Field(top.name) {
					secret = true
					if !under {
						under, below = true, 0
					}
				} else if top.schema && schemaWords[top.name] {
					secret = false
				}
				top.isName = true
			}
		}
		put := func(value string) {
			buf.Write(raw[copied:start])
			buf.WriteString(value)
			copied = end
		}
		hide := func() {
			put(`"` + Mark + `"`)
			if len(hidden) < maxHidden {
				hidden = append(hidden, path)
			}
		}
		switch v := tok.(type) {
		case json.Delim:
			// {"password": {"type": "string"}} says what the field is.
			schema := secret && v == '{' && below < schemaDepth && isSchema(raw[start:])
			stack = append(stack, level{array: v == '[', isName: v == '{', path: path, secret: secret, schema: schema, under: under, below: below})
		case json.Number:
			if secret {
				hide()
			}
		case string:
			if secret {
				if v != "" {
					hide()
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
