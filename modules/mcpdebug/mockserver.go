package mcpdebug

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// What a mock says, in both versions of the protocol. It stands where the real
// server would, behind Module.send: so its calls are recorded, and called by
// persons, like all others.

// legacyVersions are the versions with initialize a mock speaks.
var legacyVersions = []string{legacy, "2025-06-18", "2025-03-26", "2024-11-05"}

// didMock is the mark of a call that a mock answered: no real server did.
const didMock = "mock"

func (k *mock) mark() *mcpwire.Change {
	return &mcpwire.Change{Name: k.name, What: didMock, Text: "answered by a mock"}
}

// answerMock is one HTTP exchange with the mock name.
func (m *Module) answerMock(ctx context.Context, name string, r *http.Request, body []byte) (*http.Response, error) {
	k, _ := m.mockOf(name)
	if k == nil {
		return nil, errors.New("the mock was deleted")
	}
	h := http.Header{"Content-Type": {"application/json"}}
	respond := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: h, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete: // the end of a session
		return respond(http.StatusOK, nil)
	default: // it has no stream of its own
		h.Set("Allow", "POST, DELETE")
		return respond(http.StatusMethodNotAllowed, mockError(nil, serverError, "only POST", nil))
	}
	if !json.Valid(body) {
		return respond(http.StatusBadRequest, mockError(nil, -32700, "Parse error", nil))
	}
	var answers []json.RawMessage
	status := http.StatusOK
	for _, one := range readMessages(body) {
		if !one.isRequest() {
			continue
		}
		code, answer, err := k.answer(ctx, one, r.Header.Get("Mcp-Protocol-Version"))
		if err != nil {
			return nil, err
		}
		if one.Method == "initialize" {
			h.Set("Mcp-Session-Id", newID()) // tells two agents apart in the record
		}
		answers, status = append(answers, answer), code
	}
	switch {
	case len(answers) == 0:
		h.Del("Content-Type")
		return respond(http.StatusAccepted, nil)
	case bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")):
		return respond(http.StatusOK, marshal(answers))
	}
	return respond(status, answers[0])
}

func mockError(id json.RawMessage, code int, text string, data any) []byte {
	if id == nil {
		id = json.RawMessage("null")
	}
	e := map[string]any{"code": code, "message": text}
	if data != nil {
		e["data"] = data
	}
	return marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
}

// answer is that to one request, with the status over HTTP. version is that of
// the headers.
func (k *mock) answer(ctx context.Context, req *message, version string) (status int, answer []byte, err error) {
	var p params
	_ = json.Unmarshal(req.Params, &p)
	if p.Meta.Version != "" {
		version = p.Meta.Version
	}
	isModern := version >= modern && req.Method != "initialize"
	info := map[string]any{"name": k.name, "version": k.Version}
	if k.Title != "" {
		info["title"] = k.Title
	}
	result := func(v map[string]any) (int, []byte, error) {
		if isModern {
			v["resultType"], v["_meta"] = "complete", map[string]any{"io.modelcontextprotocol/serverInfo": info}
			if !isCall(req.Method) { // a person may change it at any time
				v["ttlMs"], v["cacheScope"] = 0, "private"
			}
		}
		return http.StatusOK, marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": v}), nil
	}
	about := func(v map[string]any) (int, []byte, error) {
		if v["capabilities"] = map[string]any{"tools": struct{}{}}; k.Instructions != "" {
			v["instructions"] = k.Instructions
		}
		return result(v)
	}
	versions := append([]string{modern}, legacyVersions...)
	if isModern && version != modern {
		return http.StatusBadRequest, mockError(req.ID, -32022, "Unsupported protocol version", map[string]any{"supported": versions, "requested": version}), nil
	}
	switch {
	case req.Method == "initialize":
		speaks := p.ProtocolVer
		if !slices.Contains(legacyVersions, speaks) {
			speaks = legacy
		}
		return about(map[string]any{"protocolVersion": speaks, "serverInfo": info})
	case req.Method == "server/discover" && isModern:
		return about(map[string]any{"supportedVersions": versions})
	case req.Method == "ping":
		return result(map[string]any{})
	case req.Method == "tools/list":
		list := make([]map[string]any, len(k.Tools))
		for i, t := range k.Tools {
			list[i] = t.definition()
		}
		return result(map[string]any{"tools": list})
	case req.Method == "tools/call":
		i := slices.IndexFunc(k.Tools, func(t *mockTool) bool { return t.Name == p.Name })
		if i < 0 {
			return http.StatusOK, mockError(req.ID, -32602, "Unknown tool: "+p.Name, nil), nil
		}
		a := k.Tools[i].answerFor(p.Arguments)
		if a == nil {
			a = &mockAnswer{IsError: true, Text: fmt.Sprintf("«%s» is a mock in Buggregator and has no answer of %s for these arguments. Add one there.", k.name, p.Name)}
		}
		select {
		case <-time.After(time.Duration(a.DelayMs) * time.Millisecond):
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		}
		return result(a.result())
	}
	if status = http.StatusOK; isModern {
		status = http.StatusNotFound
	}
	return status, mockError(req.ID, -32601, "Method not found: "+req.Method, nil), nil
}

// definition is the tool as a server describes it.
func (t *mockTool) definition() map[string]any {
	v := map[string]any{}
	for name, one := range t.More {
		v[name] = one
	}
	v["name"], v["inputSchema"] = t.Name, json.RawMessage(`{"type":"object"}`)
	if t.Title != nil {
		v["title"] = *t.Title
	}
	if t.Description != nil {
		v["description"] = *t.Description
	}
	for name, one := range map[string]json.RawMessage{"inputSchema": t.InputSchema, "outputSchema": t.OutputSchema, "annotations": t.Annotations} {
		if !isNone(one) {
			v[name] = one
		}
	}
	return v
}

// answerFor is the first answer that fits the arguments, nil when none does.
func (t *mockTool) answerFor(arguments json.RawMessage) *mockAnswer {
	var given map[string]json.RawMessage
	_ = json.Unmarshal(arguments, &given)
	for _, a := range t.Answers {
		if a.fits(given) {
			return a
		}
	}
	return nil
}

func (a *mockAnswer) fits(given map[string]json.RawMessage) bool {
	if a.When != nil && len(a.When) == 0 {
		return len(given) == 0
	}
	for name, want := range a.When {
		if got, ok := given[name]; !ok || idKey(got) != idKey(want) {
			return false
		}
	}
	return true
}

func (a *mockAnswer) result() map[string]any {
	v := map[string]any{"content": a.Content}
	if a.Content == nil {
		v["content"] = []any{map[string]string{"type": "text", "text": a.Text}}
	}
	if !isNone(a.Structured) {
		v["structuredContent"] = a.Structured
	}
	if a.IsError {
		v["isError"] = true
	}
	return v
}

// mockName is the name of a mock in the rest of a path after /mcp/mock/.
func mockName(name, rest string) (string, bool) {
	return name + "/" + rest, name+"/" == mockPath && rest != "" && !strings.Contains(rest, "/")
}
