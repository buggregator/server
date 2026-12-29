package luaplugins

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	lua "github.com/wippyai/go-lua"
)

const maxDepth = 200

var errDepth = errors.New("json: nested too deep")

// luaJSON turns JSON into Lua values and back. list marks the tables made
// from JSON lists, so json.encode writes an empty one as [] again.
type luaJSON struct{ list *lua.LTable }

// decode reads one JSON value: null is nil, an integer that does not fit 64
// bits stays text.
func (j luaJSON) decode(data []byte) (lua.LValue, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	v, err := j.decodeValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("json: text after the value")
	}
	return v, nil
}

// luaDecode is json.decode(text): the value, or nil and a message.
func (j luaJSON) luaDecode(l *lua.LState) int {
	v, err := j.decode([]byte(l.CheckString(1)))
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.LString("json.decode: " + err.Error()))
		return 2
	}
	l.Push(v)
	return 1
}

func (j luaJSON) decodeValue(d *json.Decoder, depth int) (lua.LValue, error) {
	if depth > maxDepth {
		return nil, errDepth
	}
	tok, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch tok := tok.(type) {
	case string:
		return lua.LString(tok), nil
	case bool:
		return lua.LBool(tok), nil
	case json.Number:
		if n, err := tok.Int64(); err == nil {
			return lua.LInteger(n), nil
		}
		f, err := tok.Float64()
		if err != nil || !strings.ContainsAny(tok.String(), ".eE") {
			return lua.LString(tok.String()), nil
		}
		return lua.LNumber(f), nil
	case json.Delim:
		t := &lua.LTable{Metatable: lua.LNil}
		if tok == '[' {
			t.Metatable = j.list
		}
		for i := 1; d.More(); i++ {
			var key string
			if tok == '{' {
				k, err := d.Token()
				if err != nil {
					return nil, err
				}
				key = k.(string)
			}
			v, err := j.decodeValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			if tok == '{' {
				t.RawSetString(key, v)
			} else {
				t.RawSetInt(i, v)
			}
		}
		_, err := d.Token() // the closing bracket
		return t, err
	}
	return lua.LNil, nil
}

// luaEncode is json.encode(value): indented JSON, keys sorted, since a Lua
// table has no order.
func (j luaJSON) luaEncode(l *lua.LState) int {
	var b bytes.Buffer
	if err := j.encodeValue(&b, l.Get(1), "", 0); err != nil {
		l.RaiseError("%s", err.Error())
	}
	l.Push(lua.LString(b.String()))
	return 1
}

func (j luaJSON) encodeValue(b *bytes.Buffer, v lua.LValue, indent string, depth int) error {
	if depth > maxDepth {
		return errDepth
	}
	if b.Len() > maxCard {
		return errors.New("json.encode: the text is too long")
	}
	switch v := v.(type) {
	case *lua.LNilType:
		b.WriteString("null")
	case lua.LBool, lua.LInteger:
		b.WriteString(v.String())
	case lua.LNumber:
		if f := float64(v); math.IsNaN(f) || math.IsInf(f, 0) {
			b.WriteString("null")
		} else {
			b.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
		}
	case lua.LString:
		encodeString(b, string(v))
	case *lua.LTable:
		inner := indent + "  "
		n := v.MaxN()
		if n > 0 || v.Metatable == lua.LValue(j.list) {
			if n == 0 {
				b.WriteString("[]")
				return nil
			}
			for i := 1; i <= n; i++ {
				b.WriteString(map[bool]string{true: "[\n", false: ",\n"}[i == 1] + inner)
				if err := j.encodeValue(b, v.RawGetInt(i), inner, depth+1); err != nil {
					return err
				}
			}
			b.WriteString("\n" + indent + "]")
			return nil
		}
		fields := map[string]lua.LValue{}
		v.ForEach(func(k, val lua.LValue) { fields[k.String()] = val })
		if len(fields) == 0 {
			b.WriteString("{}")
			return nil
		}
		sep := "{\n"
		for _, k := range slices.Sorted(maps.Keys(fields)) {
			b.WriteString(sep + inner)
			sep = ",\n"
			encodeString(b, k)
			b.WriteString(": ")
			if err := j.encodeValue(b, fields[k], inner, depth+1); err != nil {
				return err
			}
		}
		b.WriteString("\n" + indent + "}")
	default:
		return errors.New("json.encode: cannot write a " + v.Type().String())
	}
	return nil
}

func encodeString(b *bytes.Buffer, s string) {
	e := json.NewEncoder(b)
	e.SetEscapeHTML(false)
	_ = e.Encode(s)
	b.Truncate(b.Len() - 1) // the encoder's line break
}
