package mcpdebug

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/buggregator/server/v2/internal/secrets"
)

// A mock is an MCP server that Buggregator plays itself at /mcp/mock/{name},
// with the tools and answers caught of a real one, or written by hand. Here are
// its making and its API, what it says is in mockserver.go.

const (
	// mockPath begins the name of its server: no real one can have it.
	mockPath      = "mock/"
	mockTransport = "mock"

	maxMocks       = 50
	maxMockBytes   = 8 << 20 // of the tools with their answers, as JSON
	maxCaughtBytes = 4 << 20 // of the answers taken over
	caughtAnswers  = 20      // with different arguments, of one tool
	lookedAnswers  = 200     // the newest calls of a tool they are looked for in
)

type mock struct {
	Title        string      `json:"title"`
	Version      string      `json:"version"`
	Instructions string      `json:"instructions"`
	Project      string      `json:"project"`
	Tools        []*mockTool `json:"tools"`

	name, madeFrom   string
	created, updated time.Time
}

type mockTool struct {
	Name         string                     `json:"name"`
	Title        *string                    `json:"title"`
	Description  *string                    `json:"description"`
	InputSchema  json.RawMessage            `json:"input_schema"`
	OutputSchema json.RawMessage            `json:"output_schema"`
	Annotations  json.RawMessage            `json:"annotations"`
	More         map[string]json.RawMessage `json:"more"` // what else the server says of it, by its own names
	Answers      []*mockAnswer              `json:"answers"`
}

// mockAnswer is given for the arguments in When: those named there must be equal,
// others do not matter. The first answer that fits is taken.
type mockAnswer struct {
	When       map[string]json.RawMessage `json:"when"` // nil: any arguments, empty: none at all
	Text       string                     `json:"text"`
	Content    []json.RawMessage          `json:"content"` // in place of Text, when the answer is more than one text
	Structured json.RawMessage            `json:"structured"`
	IsError    bool                       `json:"is_error"`
	DelayMs    int                        `json:"delay_ms"`
}

// isNone: no JSON, or null.
func isNone(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

func isObject(raw json.RawMessage) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}

// check says what is wrong with a mock a person wrote.
func (k *mock) check() error {
	if k.Tools == nil {
		return inputError("tools: the list of the tools, each with a name and its answers")
	}
	names := map[string]bool{}
	for i, t := range k.Tools {
		at := fmt.Sprintf("tools[%d]", i)
		switch {
		case t == nil || t.Name == "":
			return inputError(at + ".name: needed")
		case utf8.RuneCountInString(t.Name) > startLen:
			return inputError(fmt.Sprintf("%s.name: up to %d characters", at, startLen))
		case names[t.Name]:
			return inputError(fmt.Sprintf("%s.name: there are two tools «%s»", at, t.Name))
		}
		names[t.Name] = true
		if t.Answers == nil {
			t.Answers = []*mockAnswer{}
		}
		for field, v := range map[string]json.RawMessage{"input_schema": t.InputSchema, "output_schema": t.OutputSchema, "annotations": t.Annotations} {
			if !isNone(v) && !isObject(v) {
				return inputError(fmt.Sprintf("%s.%s must be an object", at, field))
			}
		}
		for j, a := range t.Answers {
			at := fmt.Sprintf("%s.answers[%d]", at, j)
			switch {
			case a == nil:
				return inputError(at + " must be an object")
			case a.DelayMs < 0 || a.DelayMs > maxRuleDelay:
				return inputError(fmt.Sprintf("%s.delay_ms must be from 0 to %d", at, maxRuleDelay))
			case a.Content != nil && a.Text != "":
				return inputError(at + ": give text or content, not both")
			}
			for _, block := range a.Content {
				var b struct{ Type string }
				if json.Unmarshal(block, &b) != nil || b.Type == "" {
					return inputError(at + `.content: each block is an object with a type, {"type": "text", "text": "…"}`)
				}
			}
		}
	}
	if len(marshal(k.Tools)) > maxMockBytes {
		return inputError(fmt.Sprintf("tools: up to %d MB with their answers", maxMockBytes>>20))
	}
	return nil
}

// newMock is the server of a mock.
func (m *Module) newMock(k *mock) *server {
	return &server{url: &url.URL{Scheme: mockTransport, Host: k.name}, keep: !m.cfg.Names, mock: k,
		row: serverRow{ID: newID(), Project: k.Project, Name: mockPath + k.name, Transport: mockTransport, Source: mockTransport, face: face{State: serverNeverCalled}}}
}

// mockOf is a mock and its server, nil when there is none of this name.
func (m *Module) mockOf(name string) (*mock, *serverRow) {
	m.rec.mu.Lock()
	defer m.rec.mu.Unlock()
	s := m.servers[mockPath+name]
	if s == nil {
		return nil, nil
	}
	row := s.row
	return s.mock, &row
}

// restoreMocks puts the mocks back behind their addresses.
func (m *Module) restoreMocks(ctx context.Context) error {
	rows, err := m.db.QueryContext(ctx, `SELECT name, project, made_from, title, version, instructions, tools, created_at, updated_at FROM mcp_mocks ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var list []*mock
	for rows.Next() {
		k := &mock{}
		var tools string
		var created, updated int64
		if err := rows.Scan(&k.name, &k.Project, &k.madeFrom, &k.Title, &k.Version, &k.Instructions, &tools, &created, &updated); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(tools), &k.Tools); err != nil {
			slog.Warn("mcp-debug: a mock is left out", "name", k.name, "err", err)
			continue
		}
		k.created, k.updated = time.UnixMilli(created), time.UnixMilli(updated)
		list = append(list, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close() // the database may have one connection
	for _, k := range list {
		s := m.newMock(k)
		if _, err := m.loadServer(ctx, &s.row); err != nil {
			return err
		}
		s.told = s.row.face
		m.servers[s.row.Name] = s
	}
	return nil
}

func (m *Module) mockJSON(r *http.Request, k *mock, row *serverRow) map[string]any {
	answers := 0
	for _, t := range k.Tools {
		answers += len(t.Answers)
	}
	return map[string]any{"name": k.name, "address": baseURL(r) + row.Name, "server": row.ID, "project": k.Project, "made_from": orNull(k.madeFrom),
		"title": k.Title, "version": k.Version, "instructions": k.Instructions, "tools_count": len(k.Tools), "answers_count": answers,
		"created_at": stamp(k.created), "updated_at": stamp(k.updated)}
}

// wholeMock is a mock with its tools: what PUT takes back.
func (m *Module) wholeMock(r *http.Request, name string) (any, error) {
	k, row := m.mockOf(name)
	if k == nil {
		return nil, notFoundError("no such mock")
	}
	out := m.mockJSON(r, k, row)
	out["tools"] = k.Tools
	return out, nil
}

func (m *Module) listMocks(r *http.Request) (any, error) {
	data := []any{}
	m.rec.mu.Lock()
	names := sortedKeys(m.servers)
	m.rec.mu.Unlock()
	for _, name := range names {
		if name, ok := strings.CutPrefix(name, mockPath); ok {
			if k, row := m.mockOf(name); k != nil {
				data = append(data, m.mockJSON(r, k, row))
			}
		}
	}
	return map[string]any{"data": data}, nil
}

func (m *Module) getMock(r *http.Request) (any, error) { return m.wholeMock(r, r.PathValue("name")) }

// addMock makes a mock of what was caught of a server.
func (m *Module) addMock(r *http.Request) (any, error) {
	var in struct {
		From string `json:"from_server"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&in); err != nil {
		return nil, inputError(`the body must be JSON: {"from_server": "<id>", "name": "shop"}`)
	}
	if in.From = strings.TrimSpace(in.From); in.From == "" {
		return nil, inputError("from_server: the id or the name of the server to make it of")
	}
	m.edit.Lock()
	defer m.edit.Unlock()
	m.rec.queue.Flush()
	id, err := m.serverID(r.Context(), in.From, "")
	if err != nil {
		return nil, err
	}
	from, err := m.oneServer(r.Context(), id)
	if err != nil {
		return nil, err
	}
	k, err := m.caught(r.Context(), from)
	if err != nil {
		return nil, err
	}
	k.name = cmp.Or(strings.TrimSpace(in.Name), strings.TrimPrefix(from.Name, mockPath))
	if old, _ := m.mockOf(k.name); old != nil {
		return nil, conflictError(fmt.Sprintf("there is a mock «%s» already: take another name, or delete it first", k.name))
	}
	return m.saveMock(r, k)
}

// putMock changes a mock as a whole, or makes one by hand.
func (m *Module) putMock(r *http.Request) (any, error) {
	k := &mock{}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxMockBytes+1<<20)).Decode(k); err != nil {
		var long *http.MaxBytesError
		if errors.As(err, &long) {
			return nil, inputError(fmt.Sprintf("tools: up to %d MB with their answers", maxMockBytes>>20))
		}
		return nil, inputError(`the body must be JSON: {"tools": [{"name": "get_order", "answers": [{"when": {"id": 1004}, "text": "…"}]}]}: ` + err.Error())
	}
	if err := k.check(); err != nil {
		return nil, err
	}
	k.name, k.Project = r.PathValue("name"), strings.TrimSpace(k.Project)
	m.edit.Lock()
	defer m.edit.Unlock()
	if old, _ := m.mockOf(k.name); old != nil {
		if k.Project != "" && k.Project != old.Project {
			return nil, conflictError(fmt.Sprintf("the mock «%s» is in the project %s: delete it there first", k.name, old.Project))
		}
		k.Project, k.madeFrom, k.created = old.Project, old.madeFrom, old.created
	}
	return m.saveMock(r, k)
}

// saveMock stores a mock and puts it behind its address. m.edit is held.
func (m *Module) saveMock(r *http.Request, k *mock) (any, error) {
	ctx := context.WithoutCancel(r.Context()) // who asked may leave: what is stored comes into force
	if !serverName.MatchString(k.name) {
		return nil, inputError("name: small letters, digits and -, up to 40")
	}
	k.Project = cmp.Or(k.Project, "default")
	k.updated = time.Now()
	if k.created.IsZero() {
		k.created = k.updated
	}
	m.rec.mu.Lock()
	s, mocks := m.servers[mockPath+k.name], 0
	for _, one := range m.servers {
		if one.mock != nil {
			mocks++
		}
	}
	isNew := s == nil
	if isNew {
		s = m.newMock(k)
	}
	row := s.row
	m.rec.mu.Unlock()
	if isNew && mocks >= maxMocks {
		return nil, conflictError(fmt.Sprintf("there are %d mocks already: delete one first", mocks))
	}
	err := m.inTx(ctx, func(tx *sql.Tx) error {
		if isNew {
			if err := saveServer(ctx, tx, &row); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO mcp_mocks (server_id, name, project, made_from, title, version, instructions, tools, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (server_id) DO UPDATE SET title = excluded.title, version = excluded.version, instructions = excluded.instructions,
				tools = excluded.tools, updated_at = excluded.updated_at`,
			row.ID, k.name, k.Project, k.madeFrom, k.Title, k.Version, k.Instructions, string(marshal(k.Tools)), k.created.UnixMilli(), k.updated.UnixMilli())
		return err
	})
	if err != nil {
		return nil, err
	}
	m.rec.mu.Lock()
	s.mock = k
	m.servers[row.Name] = s
	m.rec.mu.Unlock()
	m.live.changed(k.Project)
	return m.wholeMock(r, k.name)
}

// deleteMock deletes a mock with its calls.
func (m *Module) deleteMock(r *http.Request) (any, error) {
	k, row := m.mockOf(r.PathValue("name"))
	if k == nil {
		return nil, notFoundError("no such mock")
	}
	r.SetPathValue("id", row.ID)
	return m.deleteServer(r)
}

// caught is a mock of a server: the tools of its newest list, and for each the
// answers it gave, by their arguments. It is made of what is stored: a secret that
// is hidden there is hidden here. A call a rule or a mock answered is none of the
// server.
func (m *Module) caught(ctx context.Context, from *serverRow) (*mock, error) {
	var items []listItem
	var stored string
	var content bool
	err := m.db.QueryRowContext(ctx, `SELECT items, content FROM mcp_lists WHERE server_id = ? AND kind = ? AND target = ? ORDER BY last_seen DESC, rowid DESC LIMIT 1`,
		from.ID, tools.name, from.listTarget()).Scan(&stored, &content)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, conflictError(fmt.Sprintf("the tools of «%s» were not seen yet: let an agent connect to it through Buggregator, or ask the server with POST /api/mcp/refresh", from.Name))
	case err != nil:
		return nil, err
	case !content:
		return nil, conflictError(fmt.Sprintf("of «%s» only names are kept (content: names), so there is nothing to answer with", from.Name))
	}
	if err := json.Unmarshal([]byte(stored), &items); err != nil {
		return nil, err
	}
	k := &mock{Project: from.Project, Title: from.Title, Version: from.Version, Instructions: from.Instructions, madeFrom: from.Name, Tools: []*mockTool{}}
	room, known := maxCaughtBytes, map[string]bool{}
	for _, it := range items {
		t := readTool(it.Item)
		if t == nil || known[t.Name] {
			continue
		}
		known[t.Name] = true
		if t.Answers, err = m.caughtOf(ctx, from.ID, t.Name, &room); err != nil {
			return nil, err
		}
		k.Tools = append(k.Tools, t)
	}
	return k, nil
}

// readTool reads a tool as a server describes it, nil when it has no name.
func readTool(raw json.RawMessage) *mockTool {
	t := &mockTool{}
	if json.Unmarshal(raw, &t.More) != nil {
		return nil
	}
	take := func(name string) json.RawMessage {
		v := t.More[name]
		delete(t.More, name)
		if isNone(v) {
			return nil
		}
		return v
	}
	_ = json.Unmarshal(take("name"), &t.Name)
	_ = json.Unmarshal(take("title"), &t.Title)
	_ = json.Unmarshal(take("description"), &t.Description)
	// An empty object of PHP comes as []: PUT would not take that back.
	object := func(name string) json.RawMessage {
		if v := take(name); isObject(v) {
			return v
		}
		return nil
	}
	t.InputSchema, t.OutputSchema, t.Annotations = object("inputSchema"), object("outputSchema"), object("annotations")
	if len(t.More) == 0 {
		t.More = nil
	}
	if t.Name == "" {
		return nil
	}
	return t
}

// caughtOf are the newest answers of a tool, one for each arguments, those with
// the most arguments first: the first that fits is taken. room is what is left
// for the answers of all tools.
func (m *Module) caughtOf(ctx context.Context, server, tool string, room *int) ([]*mockAnswer, error) {
	list, seen := []*mockAnswer{}, map[string]bool{}
	rows, err := m.db.QueryContext(ctx, `SELECT c.state, q.body, a.body FROM (SELECT id, state, started_at FROM mcp_calls
			WHERE server_id = ? AND name = ? AND service = 0 AND method = 'tools/call' AND state IN ('ok', 'tool_error') AND content = 1 AND changed = ''
			ORDER BY started_at DESC, id DESC LIMIT ?) c
		JOIN mcp_parts q ON q.call_id = c.id AND q.seq = 0 AND q.truncated = 0
		JOIN mcp_parts a ON a.call_id = c.id AND a.seq = (SELECT MAX(seq) FROM mcp_parts WHERE call_id = c.id AND kind = 'answer') AND a.truncated = 0
		ORDER BY c.started_at DESC, c.id DESC`, server, tool, lookedAnswers)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for len(list) < caughtAnswers && rows.Next() {
		var state, arguments, answer string
		if err := rows.Scan(&state, &arguments, &answer); err != nil {
			return nil, err
		}
		a := readAnswer(answer)
		if a == nil {
			continue
		}
		a.When, a.IsError = conditionsOf(arguments), state == stateTool
		key := "any"
		if a.When != nil {
			key = string(canonical(marshal(a.When)))
		}
		if size := len(marshal(a)); seen[key] || size > *room {
			continue
		} else {
			*room -= size
		}
		seen[key] = true
		list = append(list, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	strict := func(a *mockAnswer) int {
		if a.When == nil {
			return -1
		}
		return len(a.When)
	}
	slices.SortStableFunc(list, func(a, b *mockAnswer) int { return cmp.Compare(strict(b), strict(a)) })
	return list, nil
}

// conditionsOf makes a condition of stored arguments. One with a hidden secret
// in it is left out: the agent sends the real value.
func conditionsOf(arguments string) map[string]json.RawMessage {
	when := map[string]json.RawMessage{}
	if arguments != "null" && json.Unmarshal([]byte(arguments), &when) != nil || when == nil {
		return nil
	}
	hidden := false
	for name, v := range when {
		if strings.Contains(string(v), secrets.Mark) {
			delete(when, name)
			hidden = true
		}
	}
	if hidden && len(when) == 0 {
		return nil
	}
	return when
}

// readAnswer reads a stored result of a tool, nil when it is none.
func readAnswer(raw string) *mockAnswer {
	var res struct {
		Content    []json.RawMessage `json:"content"`
		Structured json.RawMessage   `json:"structuredContent"`
	}
	if json.Unmarshal([]byte(raw), &res) != nil {
		return nil
	}
	a := &mockAnswer{Content: res.Content}
	if !isNone(res.Structured) {
		a.Structured = res.Structured
	}
	if len(res.Content) == 1 {
		var block map[string]json.RawMessage
		if json.Unmarshal(res.Content[0], &block) == nil && len(block) == 2 && string(block["type"]) == `"text"` && json.Unmarshal(block["text"], &a.Text) == nil && a.Text != "" {
			a.Content = nil
		}
	}
	if a.Content == nil && a.Text == "" {
		a.Content = []json.RawMessage{} // no text, not an empty one
	}
	return a
}
