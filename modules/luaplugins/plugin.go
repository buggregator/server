package luaplugins

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/buggregator/server/v2/modules/httpdumps"
	lua "github.com/wippyai/go-lua"
)

// apiVersion is the plugin format this server knows. Within it nothing may
// change that breaks a file (contract on #14282, docs: Lua plugins).
const apiVersion = 1

// plugin is a loaded file, in the worker.
type plugin struct {
	info
	l            *lua.LState
	json         luaJSON
	match, parse lua.LValue // match may be nil
	cut          lua.LValue // listen.message as a function, or nil
}

// info is what the server keeps of a loaded file.
type info struct {
	Takes    *takes   `json:"takes"`
	HasMatch bool     `json:"has_match"`
	Listen   *listen  `json:"listen,omitempty"`
	Warnings []string `json:"warnings"`
}

// takes is what a request must have; the server checks it without Lua.
// A value is true (is there) or the exact one.
type takes struct {
	Format  string         `json:"format,omitempty"` // of the body; empty: JSON
	Method  string         `json:"method,omitempty"`
	Path    string         `json:"path,omitempty"`
	Headers map[string]any `json:"headers,omitempty"`
	Body    map[string]any `json:"body,omitempty"`
}

func load(name, source string) (*plugin, error) {
	p := &plugin{}
	p.l, p.json = newState()
	fn, err := p.l.Load(strings.NewReader(source), name+".lua")
	if err != nil {
		return nil, luaError(err)
	}
	def, err := p.call(fn)
	if err != nil {
		return nil, err
	}
	t, ok := def.(*lua.LTable)
	if !ok {
		return nil, errors.New("the file must return a table with api, takes, match or listen, and parse")
	}
	v := t.RawGetString("api")
	api, ok := luaInt(v)
	switch {
	case v == lua.LNil:
		return nil, fmt.Errorf("api is missing, write api = %d", apiVersion)
	case !ok || api < 1:
		return nil, fmt.Errorf("api must be %d", apiVersion)
	case api > apiVersion:
		return nil, fmt.Errorf("needs a newer Buggregator: the file has api = %d, this one knows %d", api, apiVersion)
	}
	if p.Takes, err = readTakes(t.RawGetString("takes")); err != nil {
		return nil, err
	}
	if m := t.RawGetString("match"); m != lua.LNil {
		if m.Type() != lua.LTFunction {
			return nil, errors.New("match must be a function")
		}
		p.match, p.HasMatch = m, true
	}
	if p.Listen, p.cut, err = readListen(t.RawGetString("listen")); err != nil {
		return nil, err
	}
	switch {
	case p.Listen != nil && p.match != nil:
		return nil, errors.New("listen goes without match: say in takes which HTTP requests the plugin reads too")
	case p.Listen == nil && p.Takes == nil && p.match == nil:
		return nil, errors.New("say what the plugin takes: takes with at least one key, match, or listen")
	}
	if p.parse = t.RawGetString("parse"); p.parse.Type() != lua.LTFunction {
		return nil, errors.New("parse must be a function")
	}
	p.Warnings = unknownKeys(t, "", "api", "takes", "match", "listen", "parse")
	return p, nil
}

func luaInt(v lua.LValue) (int64, bool) {
	switch v := v.(type) {
	case lua.LInteger:
		return int64(v), true
	case lua.LNumber:
		return int64(v), float64(v) == math.Trunc(float64(v)) && math.Abs(float64(v)) < 1<<53
	}
	return 0, false
}

// unknownKeys lists the keys of t this version does not know, sorted.
func unknownKeys(t *lua.LTable, at string, known ...string) []string {
	out := []string{}
	t.ForEach(func(k, _ lua.LValue) {
		if !slices.Contains(known, k.String()) && len(out) < 20 {
			out = append(out, at+strings.ToValidUTF8(k.String(), "\uFFFD")+" is not known and does nothing")
		}
	})
	slices.Sort(out)
	return out
}

// readTakes: an unknown key is an error, since without it the plugin would
// take too much. No condition at all is nil.
func readTakes(v lua.LValue) (*takes, error) {
	if v == lua.LNil {
		return nil, nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return nil, errors.New("takes must be a table")
	}
	out := &takes{}
	var err error
	t.ForEach(func(k, v lua.LValue) {
		if err != nil {
			return
		}
		text, isText := v.(lua.LString)
		switch k.String() {
		case "format":
			if out.Format = string(text); !slices.Contains([]string{formatJSON, formatXML, formatAny}, out.Format) {
				err = errors.New("takes.format must be \"json\", \"xml\" or \"any\"")
			}
		case "method":
			if out.Method = strings.ToUpper(string(text)); !isText || text == "" {
				err = errors.New("takes.method must be one method, like \"POST\"")
			}
		case "path":
			if out.Path = string(text); !isText {
				err = errors.New("takes.path must be text")
			} else if e := httpdumps.ValidatePath(out.Path); e != nil {
				err = fmt.Errorf("takes.path %w", e)
			}
		case "headers":
			out.Headers, err = readConditions(v, "takes.headers", strings.ToLower, func(v lua.LValue) any {
				if s, ok := v.(lua.LString); ok {
					return string(s)
				}
				return nil
			})
		case "body":
			out.Body, err = readConditions(v, "takes.body", nil, func(v lua.LValue) any {
				switch v := v.(type) {
				case lua.LString:
					return string(v)
				case lua.LBool:
					return bool(v)
				case lua.LInteger:
					return int64(v)
				case lua.LNumber:
					if f := float64(v); !math.IsNaN(f) && !math.IsInf(f, 0) {
						return f
					}
				}
				return nil
			})
		default:
			err = fmt.Errorf("takes.%s is not known to this version", k.String())
		}
	})
	if err != nil {
		return nil, err
	}
	if out.Format == "" && out.Method == "" && out.Path == "" && len(out.Headers)+len(out.Body) == 0 {
		return nil, nil
	}
	if b, err := json.Marshal(out); err != nil || len(b) > maxTakes {
		return nil, fmt.Errorf("takes is over %d KB", maxTakes>>10)
	}
	return out, nil
}

// readConditions reads name → true or a value; value gives nil for a wrong one.
func readConditions(v lua.LValue, at string, name func(string) string, value func(lua.LValue) any) (map[string]any, error) {
	t, ok := v.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("%s must be a table", at)
	}
	out := map[string]any{}
	var err error
	t.ForEach(func(k, v lua.LValue) {
		key, ok := k.(lua.LString)
		if !ok || key == "" || slices.Contains(strings.Split(string(key), "."), "") {
			err = fmt.Errorf("%s: a key must be a name, got %q", at, k.String())
			return
		}
		s := string(key)
		if name != nil {
			s = name(s)
		}
		if v == lua.LTrue {
			out[s] = true
		} else if out[s] = value(v); out[s] == nil {
			err = fmt.Errorf("%s: %q must be true or the exact value", at, s)
		}
	})
	return out, err
}

// Formats of a body, the values of takes.format.
const (
	formatJSON = "json"
	formatXML  = "xml"
	formatAny  = "any"
)

// reads reports whether HTTP requests with such a body are offered to the
// plugin. XML and JSON over maxBody only when it asks for them.
func (i *info) reads(format string, size int) bool {
	if i.Takes != nil && i.Takes.Format == formatAny {
		return true
	}
	if format == formatJSON && size > maxBody {
		return false
	}
	if i.Takes == nil {
		return i.HasMatch && format == formatJSON
	}
	return cmp.Or(i.Takes.Format, formatJSON) == format
}

// miss names the first thing that does not hold, "" when all do. body gives
// the decoded JSON, numbers as json.Number.
func (t *takes) miss(method, path string, headers map[string]string, body func() any) string {
	if t == nil {
		return ""
	}
	if t.Method != "" && !strings.EqualFold(t.Method, method) {
		return "method"
	}
	if t.Path != "" && !httpdumps.MatchPath(t.Path, path) {
		return "path"
	}
	for _, name := range sortedKeys(t.Headers) {
		if got, ok := headers[name]; !ok || t.Headers[name] != any(true) && t.Headers[name] != any(got) {
			return "headers." + name
		}
	}
	for _, path := range sortedKeys(t.Body) {
		got := lookup(body(), path)
		if want := t.Body[path]; got == nil || want != any(true) && !equal(got, want) {
			return "body." + path
		}
	}
	return ""
}

// lookup finds a.b or items.0.id in decoded JSON; nil when it is not there.
func lookup(v any, path string) any {
	for key := range strings.SplitSeq(path, ".") {
		switch node := v.(type) {
		case map[string]any:
			v = node[key]
		case []any:
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			v = node[i]
		default:
			return nil
		}
	}
	return v
}

// equal compares a value of the request with one of takes (which came from
// the worker as JSON too): both text, both boolean or the same number.
func equal(got, want any) bool {
	a, ok := got.(json.Number)
	b, ok2 := want.(json.Number)
	if !ok || !ok2 {
		switch got.(type) {
		case string, bool:
			return got == want
		}
		return false
	}
	x, err1 := a.Int64()
	y, err2 := b.Int64()
	if err1 == nil && err2 == nil {
		return x == y
	}
	f, err1 := a.Float64()
	g, err2 := b.Float64()
	return err1 == nil && err2 == nil && f == g
}

// headerMap is req.headers: small-letter name → first value.
func headerMap(h http.Header) map[string]string {
	out := make(map[string]string, len(h))
	for k, v := range h {
		if len(v) > 0 {
			out[strings.ToLower(k)] = v[0]
		}
	}
	return out
}
