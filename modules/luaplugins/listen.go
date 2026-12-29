package luaplugins

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	lua "github.com/wippyai/go-lua"
)

// Caps of what goes over a plugin's port.
const (
	maxMessage = 1 << 20
	maxReply   = 1 << 20
	maxState   = 64 << 10
)

// How the stream of a connection is cut into messages.
const (
	byLine     = "line"
	byClose    = "close"
	byLength   = "length"
	byFunction = "function"
)

// listen is the port a plugin asks the server to open for it.
type listen struct {
	Port    int    `json:"port"`
	Message string `json:"message"`
	// Of byLength: Length bytes after Skip bytes hold a number; with Add it
	// says how many bytes follow.
	Length int  `json:"length,omitempty"`
	Skip   int  `json:"skip,omitempty"`
	Add    int  `json:"add,omitempty"`
	Little bool `json:"little,omitempty"`
}

// readListen reads listen; cut is the plugin's own function for byFunction.
// An unknown key is an error, as in takes: without it messages would be cut
// in the wrong places.
func readListen(v lua.LValue) (out *listen, cut lua.LValue, err error) {
	if v == lua.LNil {
		return nil, nil, nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return nil, nil, errors.New("listen must be a table")
	}
	if unknown := unknownKeys(t, "listen.", "port", "message"); len(unknown) > 0 {
		return nil, nil, errors.New(unknown[0])
	}
	out = &listen{}
	port, ok := luaInt(t.RawGetString("port"))
	if !ok || port < 1 || port > 65535 {
		return nil, nil, errors.New("listen.port must be a number from 1 to 65535")
	}
	out.Port = int(port)

	const want = `listen.message must be "line", "close", a table like { length = 4 }, or a function`
	switch m := t.RawGetString("message").(type) {
	case lua.LString:
		if out.Message = string(m); out.Message != byLine && out.Message != byClose {
			return nil, nil, errors.New(want)
		}
	case *lua.LFunction:
		out.Message, cut = byFunction, m
	case *lua.LTable:
		out.Message = byLength
		if err := out.readLength(m); err != nil {
			return nil, nil, err
		}
	default:
		return nil, nil, errors.New(want)
	}
	return out, cut, nil
}

func (l *listen) readLength(t *lua.LTable) error {
	if unknown := unknownKeys(t, "listen.message.", "length", "skip", "add", "little"); len(unknown) > 0 {
		return errors.New(unknown[0])
	}
	number := func(name string, low, high int64) (int, error) {
		v := t.RawGetString(name)
		if v == lua.LNil && name != "length" {
			return 0, nil
		}
		n, ok := luaInt(v)
		if !ok || n < low || n > high {
			return 0, fmt.Errorf("listen.message.%s must be a whole number from %d to %d", name, low, high)
		}
		return int(n), nil
	}
	var errs [3]error
	l.Length, errs[0] = number("length", 1, 8)
	l.Skip, errs[1] = number("skip", 0, maxMessage)
	l.Add, errs[2] = number("add", -maxMessage, maxMessage)
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	if l.Length&(l.Length-1) != 0 {
		return errors.New("listen.message.length must be 1, 2, 4 or 8")
	}
	switch v := t.RawGetString("little").(type) {
	case *lua.LNilType:
	case lua.LBool:
		l.Little = bool(v)
	default:
		return errors.New("listen.message.little must be true or false")
	}
	return nil
}

// size is how many bytes the first message of b has by its length field; 0:
// the field has not arrived yet.
func (l *listen) size(b []byte) (int, error) {
	head := l.Skip + l.Length
	if len(b) < head {
		return 0, nil
	}
	var field [8]byte
	var n uint64
	if l.Little {
		copy(field[:], b[l.Skip:head])
		n = binary.LittleEndian.Uint64(field[:])
	} else {
		copy(field[8-l.Length:], b[l.Skip:head])
		n = binary.BigEndian.Uint64(field[:])
	}
	if n > 4*maxMessage { // no sum below can overflow
		return 0, errTooLong
	}
	rest := int(n) + l.Add
	if rest < 0 {
		return 0, fmt.Errorf("the length field says %d, with add = %d less than nothing", n, l.Add)
	}
	return head + rest, nil
}

var errTooLong = fmt.Errorf("the message is over %d KB", maxMessage>>10)

// message is one message of a connection, for a plugin with listen.
type message struct {
	Bytes   []byte `json:"bytes"`
	Port    int    `json:"port"`
	Remote  string `json:"remote"`
	Project string `json:"project"`
	Number  int    `json:"number"`
	State   []byte `json:"state,omitempty"` // as encodeState wrote it
}

func (m *message) lua(j luaJSON) (lua.LValue, error) {
	state, err := j.decodeState(m.State)
	if err != nil {
		return nil, err
	}
	t := &lua.LTable{Metatable: lua.LNil}
	t.RawSetString("bytes", lua.LString(m.Bytes))
	t.RawSetString("port", lua.LInteger(m.Port))
	t.RawSetString("remote", lua.LString(m.Remote))
	t.RawSetString("project", lua.LString(m.Project))
	t.RawSetString("number", lua.LInteger(m.Number))
	t.RawSetString("state", state)
	return t, nil
}

// cutMessage asks the plugin's function how long the first message is.
func (p *plugin) cutMessage(b []byte) frame {
	v, err := p.call(p.cut, lua.LString(b))
	if err != nil {
		return frame{Error: err.Error()}
	}
	if v == lua.LNil {
		return frame{}
	}
	n, ok := luaInt(v)
	if !ok || n < 1 {
		return frame{Error: fmt.Sprintf("listen.message must return how many bytes the message has, or nil, got %s", strings.ToValidUTF8(v.String(), "\uFFFD"))}
	}
	return frame{Whole: int(min(n, maxMessage+1))}
}

// parseMessage runs parse on one message of a connection.
func (p *plugin) parseMessage(m *message, name string) frame {
	arg, err := m.lua(p.json)
	if err != nil {
		return frame{Error: err.Error()}
	}
	v, err := p.call(p.parse, arg)
	if err != nil {
		return frame{Error: err.Error()}
	}
	if v == lua.LNil {
		return frame{}
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return frame{Error: fmt.Sprintf("parse must return a table or nil, got %s", v.Type())}
	}
	out := frame{Close: lua.LVAsBool(t.RawGetString("close"))}
	if t.RawGetString("card") != lua.LFalse {
		if out.Card, out.Warnings, err = readCard(t, name, "reply", "state", "close", "card"); err != nil {
			return frame{Error: err.Error()}
		}
	}
	switch r := t.RawGetString("reply").(type) {
	case *lua.LNilType:
	case lua.LString:
		if len(r) > maxReply {
			return frame{Error: fmt.Sprintf("reply is over %d KB", maxReply>>10)}
		}
		out.Reply = []byte(r)
	default:
		return frame{Error: fmt.Sprintf("reply must be text, got %s", r.Type())}
	}
	switch s := t.RawGetString("state"); s {
	case lua.LNil:
	case lua.LFalse:
		out.State = &[]byte{}
	default:
		b, err := p.json.encodeState(nil, s, 0)
		if err != nil {
			return frame{Error: err.Error()}
		}
		out.State = &b
	}
	return out
}

// The state of a connection between two messages: one letter for the type,
// then the value. JSON would lose bytes that are no text, and whether a
// number is a whole one.

var errState = fmt.Errorf("state is over %d KB", maxState>>10)

func (j luaJSON) encodeState(b []byte, v lua.LValue, depth int) ([]byte, error) {
	if depth > maxDepth {
		return nil, errors.New("state is nested too deep")
	}
	switch v := v.(type) {
	case lua.LBool:
		b = append(b, map[bool]byte{true: 't', false: 'f'}[bool(v)])
	case lua.LInteger:
		b = binary.BigEndian.AppendUint64(append(b, 'i'), uint64(v))
	case lua.LNumber:
		b = binary.BigEndian.AppendUint64(append(b, 'n'), math.Float64bits(float64(v)))
	case lua.LString:
		if len(v) > maxState {
			return nil, errState
		}
		b = append(binary.AppendUvarint(append(b, 's'), uint64(len(v))), v...)
	case *lua.LTable:
		kind := byte('{')
		if v.Metatable == lua.LValue(j.list) {
			kind = '['
		}
		b = append(b, kind)
		var err error
		v.ForEach(func(k, val lua.LValue) {
			if err == nil {
				b, err = j.encodeState(b, k, depth+1)
			}
			if err == nil {
				b, err = j.encodeState(b, val, depth+1)
			}
		})
		if err != nil {
			return nil, err
		}
		b = append(b, '}')
	default:
		return nil, fmt.Errorf("state cannot keep a %s", v.Type())
	}
	if len(b) > maxState {
		return nil, errState
	}
	return b, nil
}

func (j luaJSON) decodeState(b []byte) (lua.LValue, error) {
	if len(b) == 0 {
		return lua.LNil, nil
	}
	v, rest, ok := j.decodeStateValue(b)
	if !ok || len(rest) > 0 {
		return nil, errors.New("the state of the connection is not readable")
	}
	return v, nil
}

func (j luaJSON) decodeStateValue(b []byte) (v lua.LValue, rest []byte, ok bool) {
	if len(b) == 0 {
		return nil, nil, false
	}
	kind, b := b[0], b[1:]
	switch kind {
	case 't', 'f':
		return lua.LBool(kind == 't'), b, true
	case 'i', 'n':
		if len(b) < 8 {
			return nil, nil, false
		}
		n := binary.BigEndian.Uint64(b)
		if kind == 'i' {
			return lua.LInteger(n), b[8:], true
		}
		return lua.LNumber(math.Float64frombits(n)), b[8:], true
	case 's':
		n, size := binary.Uvarint(b)
		if size <= 0 || n > uint64(len(b)-size) {
			return nil, nil, false
		}
		b = b[size:]
		return lua.LString(b[:n]), b[n:], true
	case '{', '[':
		t := &lua.LTable{Metatable: lua.LNil}
		if kind == '[' {
			t.Metatable = j.list
		}
		for len(b) > 0 && b[0] != '}' {
			var key, val lua.LValue
			if key, b, ok = j.decodeStateValue(b); !ok {
				return nil, nil, false
			}
			if val, b, ok = j.decodeStateValue(b); !ok {
				return nil, nil, false
			}
			t.RawSet(key, val)
		}
		if len(b) == 0 {
			return nil, nil, false
		}
		return t, b[1:], true
	}
	return nil, nil, false
}

// httpReply is what a plugin answers to a caught HTTP request.
type httpReply struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
}

// The server works these out itself.
var ownHeaders = map[string]bool{"Content-Length": true, "Transfer-Encoding": true, "Connection": true}

func readHTTPReply(v lua.LValue) (*httpReply, error) {
	if v == lua.LNil {
		return nil, nil
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return nil, fmt.Errorf("reply must be a table with status, headers and body, got %s", v.Type())
	}
	if unknown := unknownKeys(t, "reply.", "status", "headers", "body"); len(unknown) > 0 {
		return nil, errors.New(unknown[0])
	}
	out := &httpReply{Status: http.StatusOK, Headers: map[string]string{"Content-Type": "application/json"}}
	if s := t.RawGetString("status"); s != lua.LNil {
		n, ok := luaInt(s)
		if !ok || n < 200 || n > 599 {
			return nil, errors.New("reply.status must be a number from 200 to 599")
		}
		out.Status = int(n)
	}
	switch b := t.RawGetString("body").(type) {
	case *lua.LNilType:
	case lua.LString:
		if len(b) > maxReply {
			return nil, fmt.Errorf("reply.body is over %d KB", maxReply>>10)
		}
		out.Body = []byte(b)
	default:
		return nil, fmt.Errorf("reply.body must be text, got %s; json.encode writes a table as text", b.Type())
	}
	h := t.RawGetString("headers")
	if h == lua.LNil {
		return out, nil
	}
	headers, ok := h.(*lua.LTable)
	if !ok {
		return nil, errors.New("reply.headers must be a table")
	}
	var err error
	headers.ForEach(func(k, v lua.LValue) {
		key, isText := k.(lua.LString)
		name := http.CanonicalHeaderKey(string(key))
		value := v.String()
		switch v.(type) {
		case lua.LString, lua.LInteger, lua.LNumber:
		default:
			isText = false
		}
		switch {
		case err != nil:
		case !isText || !isToken(name) || strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }):
			err = fmt.Errorf("reply.headers: %q is not a header name with a line of text", strings.ToValidUTF8(k.String(), "\uFFFD"))
		case ownHeaders[name]:
			err = fmt.Errorf("reply.headers: %s is set by the server", name)
		case name == "Set-Cookie":
			err = errors.New("reply.headers: Set-Cookie would set a cookie of the Buggregator page")
		default:
			out.Headers[name] = value
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// isToken: letters, digits and the marks a header name may have.
func isToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
	})
}
