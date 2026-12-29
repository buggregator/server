package luaplugins

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	lua "github.com/wippyai/go-lua"
)

const maxDepth = 200

var errDepth = errors.New("json: nested too deep")

// listMeta marks the tables made from JSON lists, so json.encode writes an
// empty one as [] again.
var listMeta = &lua.LTable{}

// decodeJSON reads one JSON value into Lua: null is nil, an integer that does not fit 64 bits stays text.
func decodeJSON(data []byte) (lua.LValue, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return decodeValue(d, 0)
}

func decodeValue(d *json.Decoder, depth int) (lua.LValue, error) {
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
			t.Metatable = listMeta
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
			v, err := decodeValue(d, depth+1)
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

// luaJSONEncode is json.encode(value): indented JSON, keys sorted, since a Lua
// table has no order.
func luaJSONEncode(l *lua.LState) int {
	var b bytes.Buffer
	if err := encodeValue(&b, l.Get(1), "", 0); err != nil {
		l.RaiseError("%s", err.Error())
	}
	l.Push(lua.LString(b.String()))
	return 1
}

func encodeValue(b *bytes.Buffer, v lua.LValue, indent string, depth int) error {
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
		if n > 0 || v.Metatable == lua.LValue(listMeta) {
			if n == 0 {
				b.WriteString("[]")
				return nil
			}
			for i := 1; i <= n; i++ {
				b.WriteString(map[bool]string{true: "[\n", false: ",\n"}[i == 1] + inner)
				if err := encodeValue(b, v.RawGetInt(i), inner, depth+1); err != nil {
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
			if err := encodeValue(b, fields[k], inner, depth+1); err != nil {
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
