package luaplugins

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"

	lua "github.com/wippyai/go-lua"
)

// maxElements of one document: a list of empty ones would fill the memory.
const maxElements = 100_000

// element is one XML element as plugins see it. Names go without their
// namespace prefix; Text is all text directly inside, CDATA too.
type element struct {
	Name       string            `json:"name"`
	Attributes map[string]string `json:"attributes"`
	Text       string            `json:"text"`
	Children   []*element        `json:"children"`

	text []byte
}

var bom = []byte("\xEF\xBB\xBF")

// decodeXML reads one whole document. It loads nothing from outside, and only
// the five entities of XML itself are known.
func decodeXML(data []byte) (*element, error) {
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, bom)))
	d.CharsetReader = func(name string, in io.Reader) (io.Reader, error) {
		if strings.EqualFold(name, "us-ascii") {
			return in, nil
		}
		return nil, errors.New("only UTF-8 is read")
	}
	var root *element
	var open []*element
	count := 0
	for {
		tok, err := d.Token()
		if err == io.EOF {
			if root == nil {
				return nil, errors.New("xml: no element")
			}
			return root, nil
		}
		if err != nil {
			return nil, errors.New("xml: " + strings.TrimPrefix(err.Error(), "xml: "))
		}
		switch tok := tok.(type) {
		case xml.StartElement:
			if count++; count > maxElements {
				return nil, fmt.Errorf("xml: over %d elements", maxElements)
			}
			if len(open) >= maxDepth {
				return nil, errors.New("xml: nested too deep")
			}
			e := &element{Name: tok.Name.Local, Attributes: map[string]string{}, Children: []*element{}}
			for _, a := range tok.Attr {
				if a.Name.Space != "xmlns" && a.Name.Local != "xmlns" {
					e.Attributes[a.Name.Local] = a.Value
				}
			}
			switch {
			case len(open) > 0:
				parent := open[len(open)-1]
				parent.Children = append(parent.Children, e)
			case root != nil:
				return nil, errors.New("xml: a second element after the end of the first")
			default:
				root = e
			}
			open = append(open, e)
		case xml.EndElement:
			e := open[len(open)-1]
			e.Text, e.text = string(e.text), nil
			open = open[:len(open)-1]
		case xml.CharData:
			if len(open) > 0 {
				e := open[len(open)-1]
				e.text = append(e.text, tok...)
			} else if len(bytes.TrimSpace(tok)) > 0 {
				return nil, errors.New("xml: text outside the element")
			}
		}
	}
}

// lua is the element as a table; its lists are written by json.encode as
// lists, like those of json.decode.
func (e *element) lua(j luaJSON) lua.LValue {
	attributes := &lua.LTable{Metatable: lua.LNil}
	for k, v := range e.Attributes {
		attributes.RawSetString(k, lua.LString(v))
	}
	children := &lua.LTable{Metatable: j.list}
	for i, c := range e.Children {
		children.RawSetInt(i+1, c.lua(j))
	}
	t := &lua.LTable{Metatable: lua.LNil}
	t.RawSetString("name", lua.LString(e.Name))
	t.RawSetString("attributes", attributes)
	t.RawSetString("text", lua.LString(e.Text))
	t.RawSetString("children", children)
	return t
}

// luaDecodeXML is xml.decode(text): the element, or nil and a message.
func (j luaJSON) luaDecodeXML(l *lua.LState) int {
	e, err := decodeXML([]byte(l.CheckString(1)))
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.LString("xml.decode: " + err.Error()))
		return 2
	}
	l.Push(e.lua(j))
	return 1
}
