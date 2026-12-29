package luaplugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mcptool"
	lua "github.com/wippyai/go-lua"
)

// WorkerArg starts this binary as a helper process that runs plugins:
// go-lua cannot cap memory, and a Go function it calls cannot be interrupted,
// so a bad plugin may only take a process of its own with it.
const WorkerArg = "lua-plugins-worker"

const (
	maxHeap  = 128 << 20
	exitHeap = 3 // the exit code for "over maxHeap"
	exitTime = 4 // the server is gone: it would have killed the process long ago
)

// request is one event for a plugin.
type request struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Project string            `json:"project"`
	Query   map[string]string `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body,omitempty"`
	XML     []byte            `json:"xml,omitempty"` // instead of Body
}

func (r *request) setBody(format string, body []byte) {
	if format == formatXML {
		r.XML = body
	} else {
		r.Body = body
	}
}

func (r *request) format() string {
	if r.XML != nil {
		return formatXML
	}
	return formatJSON
}

// decoded is the body for takes.body; nil when it is broken XML.
func (r *request) decoded() any {
	if r.XML == nil {
		return decodeBody(r.Body)
	}
	e, err := decodeXML(r.XML)
	if err != nil {
		return nil
	}
	b, _ := json.Marshal(e)
	return decodeBody(b)
}

// job is one call of one plugin. Its source comes along: a worker keeps
// nothing between jobs and reads no files.
type job struct {
	Name    string        `json:"name"`
	Source  string        `json:"source"`
	Request *request      `json:"request,omitempty"`
	Message *message      `json:"message,omitempty"` // with neither: only load the file
	Cut     bool          `json:"cut,omitempty"`     // Message is what has arrived: find its end
	Limit   time.Duration `json:"limit"`             // the server's time cap
}

// frame is one line from a worker. Ready is the first; Parsing says that
// match let the request through, so the server knows what hung; Done ends a job.
type frame struct {
	Ready   bool `json:"ready,omitempty"`
	Parsing bool `json:"parsing,omitempty"`
	Done    bool `json:"done,omitempty"`

	Info     *info    `json:"info,omitempty"` // of a load
	Card     *Card    `json:"card,omitempty"` // nil with no Error: match said no
	Warnings []string `json:"warnings,omitempty"`
	Error    string   `json:"error,omitempty"`

	HTTPReply *httpReply `json:"http_reply,omitempty"`
	// Of a message on a port.
	Whole int     `json:"whole,omitempty"` // of a Cut: bytes of the first message, 0: not known yet
	Reply []byte  `json:"reply,omitempty"`
	State *[]byte `json:"state,omitempty"` // nil: as it was; empty: none
	Close bool    `json:"close,omitempty"`
}

// RunWorker serves jobs from in until it ends.
func RunWorker(in io.Reader, out io.Writer) error {
	debug.SetMemoryLimit(maxHeap / 2) // garbage goes early, what is left counts
	enc := json.NewEncoder(out)
	if err := enc.Encode(frame{Ready: true}); err != nil {
		return err
	}
	dec := json.NewDecoder(in)
	for {
		var j job
		if err := dec.Decode(&j); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		stop := watch(j.Limit)
		res := j.run(func() { _ = enc.Encode(frame{Parsing: true}) })
		stop()
		res.Done = true
		res.cut()
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
}

// Caps of what goes to the server besides the card.
const (
	maxError   = 2 << 10
	maxWarning = 200
	maxTakes   = 8 << 10
)

// cut keeps a plugin from filling the server with its error text.
func (f *frame) cut() {
	line := func(s string, n int) string {
		s, was := mcptool.Cut(s, n)
		if was {
			s += "… (cut)"
		}
		return s
	}
	f.Error = line(f.Error, maxError)
	lists := [][]string{f.Warnings}
	if f.Info != nil {
		lists = append(lists, f.Info.Warnings)
	}
	for _, list := range lists {
		for i := range list {
			list[i] = line(list[i], maxWarning)
		}
	}
}

// watch ends the process when its heap passes maxHeap, or when nobody killed
// it long after the time cap, until stop.
func watch(limit time.Duration) (stop func()) {
	done := make(chan struct{})
	go func() {
		s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		orphan := time.After(2*limit + time.Second)
		for {
			select {
			case <-done:
				return
			case <-orphan:
				os.Exit(exitTime)
			case <-tick.C:
				if metrics.Read(s); s[0].Value.Uint64() > maxHeap {
					os.Exit(exitHeap)
				}
			}
		}
	}()
	return func() { close(done) }
}

// run loads the plugin into a fresh Lua state, so no event sees what another
// one left behind, and gives it the request.
func (j job) run(parsing func()) frame {
	p, err := load(j.Name, j.Source)
	if err != nil {
		return frame{Error: err.Error()}
	}
	if j.Message != nil {
		switch {
		case p.Listen == nil || j.Cut && p.cut == nil:
			return frame{Error: "the plugin has no port"}
		case j.Cut:
			return p.cutMessage(j.Message.Bytes)
		}
		return p.parseMessage(j.Message, j.Name)
	}
	if j.Request == nil {
		return frame{Info: &p.info}
	}
	if p.Takes == nil && p.match == nil {
		return frame{Error: "the plugin reads a port, not requests"}
	}
	arg, err := j.Request.lua(p.json)
	if err != nil {
		return frame{Error: err.Error()}
	}
	if p.match != nil {
		ok, err := p.call(p.match, arg)
		if err != nil {
			return frame{Error: err.Error()}
		}
		if !lua.LVAsBool(ok) {
			return frame{}
		}
	}
	parsing()
	v, err := p.call(p.parse, arg)
	if err != nil {
		return frame{Error: err.Error()}
	}
	t, ok := v.(*lua.LTable)
	if !ok {
		return frame{Error: fmt.Sprintf("parse must return a table, got %s", v.Type())}
	}
	card, warnings, err := readCard(t, j.Name, "reply")
	if err != nil {
		return frame{Error: err.Error()}
	}
	reply, err := readHTTPReply(t.RawGetString("reply"))
	if err != nil {
		return frame{Error: err.Error()}
	}
	return frame{Card: card, Warnings: warnings, HTTPReply: reply}
}

// newState opens only libraries without a way out: no package, debug, files
// or processes.
func newState() (*lua.LState, luaJSON) {
	l := lua.NewState(lua.Options{SkipOpenLibs: true, RegistryMaxSize: lua.RegistryMaxSize})
	for name, open := range map[string]lua.LGoFunc{
		lua.TabLibName: lua.OpenTable, lua.StringLibName: lua.OpenString,
		lua.MathLibName: lua.OpenMath, lua.Utf8LibName: lua.OpenUtf8, lua.BaseLibName: lua.OpenBase,
	} {
		l.Push(open)
		l.Push(lua.LString(name))
		l.Call(1, 0)
	}
	l.SetGlobal("print", lua.LNil) // stdout is the worker's channel
	j := luaJSON{list: &lua.LTable{}}
	t := l.NewTable()
	t.RawSetString("encode", lua.LGoFunc(j.luaEncode))
	t.RawSetString("decode", lua.LGoFunc(j.luaDecode))
	l.SetGlobal("json", t)
	t = l.NewTable()
	t.RawSetString("decode", lua.LGoFunc(j.luaDecodeXML))
	l.SetGlobal("xml", t)
	return l, j
}

func (p *plugin) call(fn lua.LValue, args ...lua.LValue) (lua.LValue, error) {
	if err := p.l.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}, args...); err != nil {
		return nil, luaError(err)
	}
	v := p.l.Get(-1)
	p.l.Pop(1)
	return v, nil
}

// luaError drops the stack trace: the message has the file and the line.
func luaError(err error) error {
	var api *lua.ApiError
	if errors.As(err, &api) && api.Object != nil && api.Object != lua.LNil {
		return errors.New(strings.ToValidUTF8(api.Object.String(), "\uFFFD"))
	}
	return err
}

func (r *request) lua(j luaJSON) (lua.LValue, error) {
	var body lua.LValue
	var err error
	if r.XML != nil {
		var e *element
		if e, err = decodeXML(r.XML); err == nil {
			body = e.lua(j)
		}
	} else {
		body, err = j.decode(r.Body)
	}
	if err != nil {
		return nil, fmt.Errorf("the body: %w", err)
	}
	strs := func(m map[string]string) *lua.LTable {
		t := &lua.LTable{Metatable: lua.LNil}
		for k, v := range m {
			t.RawSetString(k, lua.LString(v))
		}
		return t
	}
	t := &lua.LTable{Metatable: lua.LNil}
	t.RawSetString("method", lua.LString(r.Method))
	t.RawSetString("path", lua.LString(r.Path))
	t.RawSetString("project", lua.LString(r.Project))
	t.RawSetString("query", strs(r.Query))
	t.RawSetString("headers", strs(r.Headers))
	t.RawSetString("body", body)
	return t, nil
}
