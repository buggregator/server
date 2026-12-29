package luaplugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"time"

	lua "github.com/wippyai/go-lua"
)

// WorkerArg starts this binary as the helper process that runs the plugins:
// go-lua cannot cap memory, and a Go function it calls cannot be interrupted,
// so a bad plugin may only take a process of its own with it.
const WorkerArg = "lua-plugins-worker"

const (
	maxHeap  = 128 << 20
	exitHeap = 3 // the exit code for "over maxHeap"
	maxFile  = 1 << 20
)

// request is one event for the plugins.
type request struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Project string            `json:"project"`
	Query   map[string]string `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

// frame is one line from the worker: Running names the plugin that starts
// now (so the server knows who hung), Done ends the start or a request.
type frame struct {
	Running string `json:"running,omitempty"`
	Done    bool   `json:"done,omitempty"`
	Plugin  string `json:"plugin,omitempty"` // of Card or Error; "" = no plugin took it
	Card    *Card  `json:"card,omitempty"`
	Error   string `json:"error,omitempty"`
}

type plugin struct {
	name         string
	l            *lua.LState
	match, parse lua.LValue
	err          string // why the file cannot be used
}

// RunWorker serves requests from in until it ends.
func RunWorker(dir string, in io.Reader, out io.Writer) error {
	debug.SetMemoryLimit(maxHeap / 2) // garbage goes early, what is left counts
	enc := json.NewEncoder(out)
	running := func(name string) { _ = enc.Encode(frame{Running: name}) }

	stop := watchHeap()
	plugins := loadPlugins(dir, running)
	stop()
	if err := enc.Encode(frame{Done: true}); err != nil {
		return err
	}

	dec := json.NewDecoder(in)
	for {
		var req request
		if err := dec.Decode(&req); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		stop := watchHeap()
		res := runPlugins(plugins, req, running)
		stop()
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
}

// watchHeap ends the process when its heap passes maxHeap, until stop.
func watchHeap() (stop func()) {
	done := make(chan struct{})
	go func() {
		s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if metrics.Read(s); s[0].Value.Uint64() > maxHeap {
					os.Exit(exitHeap)
				}
			}
		}
	}()
	return func() { close(done) }
}

func loadPlugins(dir string, running func(string)) []*plugin {
	files, _ := filepath.Glob(filepath.Join(dir, "*.lua")) // sorted by name
	out := make([]*plugin, 0, len(files))
	for _, f := range files {
		p := &plugin{name: strings.TrimSuffix(filepath.Base(f), ".lua")}
		running(p.name)
		if err := p.load(f); err != nil {
			p.err = err.Error()
		}
		out = append(out, p)
	}
	return out
}

func (p *plugin) load(file string) error {
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if info.Size() > maxFile {
		return fmt.Errorf("the file is over %d KB", maxFile>>10)
	}
	src, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	p.l = newState()
	fn, err := p.l.Load(strings.NewReader(string(src)), filepath.Base(file))
	if err != nil {
		return luaError(err)
	}
	def, err := p.call(fn)
	if err != nil {
		return err
	}
	t, ok := def.(*lua.LTable)
	if !ok {
		return errors.New("the file must return a table with match and parse")
	}
	if name, ok := t.RawGetString("name").(lua.LString); ok && name != "" {
		p.name = string(name)
	}
	p.match, p.parse = t.RawGetString("match"), t.RawGetString("parse")
	if p.match.Type() != lua.LTFunction || p.parse.Type() != lua.LTFunction {
		return errors.New("match and parse must be functions")
	}
	return nil
}

// newState opens only libraries without a way out: no package, debug, files
// or processes.
func newState() *lua.LState {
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
	j := l.NewTable()
	j.RawSetString("encode", lua.LGoFunc(luaJSONEncode))
	l.SetGlobal("json", j)
	return l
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
		return errors.New(api.Object.String())
	}
	return err
}

// runPlugins asks the plugins in order. The first error counts only when no
// other plugin takes the request.
func runPlugins(plugins []*plugin, req request, running func(string)) frame {
	failed := frame{Done: true}
	fail := func(p *plugin, msg string) {
		if failed.Error == "" {
			failed.Plugin, failed.Error = p.name, msg
		}
	}
	for _, p := range plugins {
		if p.err != "" {
			fail(p, p.err)
			continue
		}
		running(p.name)
		arg, err := req.lua() // each plugin gets a copy of its own
		if err != nil {
			return frame{Done: true}
		}
		ok, err := p.call(p.match, arg)
		if err != nil {
			fail(p, err.Error())
			continue
		}
		if !lua.LVAsBool(ok) {
			continue
		}
		v, err := p.call(p.parse, arg)
		if err != nil {
			return frame{Done: true, Plugin: p.name, Error: err.Error()}
		}
		card, err := readCard(v, p.name)
		if err != nil {
			return frame{Done: true, Plugin: p.name, Error: err.Error()}
		}
		return frame{Done: true, Plugin: p.name, Card: card}
	}
	return failed
}

func (r request) lua() (lua.LValue, error) {
	body, err := decodeJSON(r.Body)
	if err != nil {
		return nil, err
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
