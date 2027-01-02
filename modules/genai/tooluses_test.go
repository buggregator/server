package genai

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

const longID = "toolu_01BmjNmUjSs34o5mk7"

func rowsIn(t *testing.T, m *Module, table string) (n int) {
	t.Helper()
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestToolUses_Question: an answer that asks for a tool is told with the
// question it works on, and the calls of a question are found.
func TestToolUses_Question(t *testing.T) {
	m, db := newModule(t)
	var told []*Answer
	m.SetAnswerObserver(func(a *Answer) { told = append(told, a) })
	first := longID + "a"
	second := longID + "b"
	ids := map[string]string{}
	for _, c := range []*Call{
		failed(turnCall("refused", 0, "", "s be good", "u pay order 77 with sk-abcdefghijklmnopqrstuvwxyz123456")),
		turnCall("asks", 2, "c "+first+" mcp__shop__pay", "s be good", "u pay order 77 with sk-abcdefghijklmnopqrstuvwxyz123456"),
		turnCall("again", 4, "c "+second+" mcp__shop__find", "s be good", "u pay order 77 with sk-abcdefghijklmnopqrstuvwxyz123456", "c "+first+" mcp__shop__pay", "r "+first+" no",
			"u <system-reminder>be brief</system-reminder>"),
		turnCall("says", 6, "a it is paid now, have a nice day", "s be good", "u pay order 77 with sk-abcdefghijklmnopqrstuvwxyz123456", "c "+first+" mcp__shop__pay", "r "+first+" no",
			"u <system-reminder>be brief</system-reminder>", "c "+second+" mcp__shop__find", "r "+second+" yes"),
		turnCall("thanks", 8, "c "+longID+"c mcp__shop__find", "s be good", "u pay order 77 with sk-abcdefghijklmnopqrstuvwxyz123456", "c "+first+" mcp__shop__pay", "r "+first+" no",
			"u <system-reminder>be brief</system-reminder>", "c "+second+" mcp__shop__find", "r "+second+" yes", "a it is paid now, have a nice day", "u and order 78?"),
	} {
		name := c.SpanID
		c.TraceID = "talk" // a retry is known within one trace only
		if err := m.record(c); err != nil {
			t.Fatal(err)
		}
		ids[name] = c.ID
	}
	if len(told) != 3 {
		t.Fatalf("told of %d answers, want 3", len(told))
	}
	for i, want := range []struct{ call, question, text string }{
		{"asks", "asks", "pay order 77 with "}, {"again", "asks", "pay order 77 with "}, {"thanks", "thanks", "and order 78?"},
	} {
		a := told[i]
		if a.CallID != ids[want.call] || a.Question.CallID != ids[want.question] || !strings.HasPrefix(a.Question.Text, want.text) || strings.Contains(a.Question.Text, "sk-abc") || len(a.ToolUseIDs) != 1 {
			t.Errorf("told %+v, want %+v", a, want)
		}
	}
	calls, err := TurnCalls(context.Background(), db, ids["asks"], nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range calls {
		got = append(got, c.SpanID)
	}
	if want := "refused asks again says"; strings.Join(got, " ") != want {
		t.Errorf("the calls of the question are %v, want %s", got, want)
	}

	// What links them goes with them.
	if rowsIn(t, m, "genai_tool_uses") != 3 || rowsIn(t, m, "genai_questions") != 3 {
		t.Errorf("%d uses, %d questions", rowsIn(t, m, "genai_tool_uses"), rowsIn(t, m, "genai_questions"))
	}
	if _, err := m.PruneBefore(context.Background(), start.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
	if rowsIn(t, m, "genai_calls") != 1 || rowsIn(t, m, "genai_tool_uses") != 1 || rowsIn(t, m, "genai_questions") != 1 {
		t.Error("the links of deleted calls stay")
	}
}

// TestToolUses_LateParent: a call stored before the one it continues brings no
// question of its own.
func TestToolUses_LateParent(t *testing.T) {
	m, db := newModule(t)
	id := longID
	later := turnCall("later", 2, "a done and dusted", "u pay order 77", "c "+id+" pay", "r "+id+" yes")
	for _, c := range []*Call{later, turnCall("sooner", 0, "c "+id+" pay", "u pay order 77")} {
		if err := m.record(c); err != nil {
			t.Fatal(err)
		}
	}
	var text string
	if err := db.QueryRow(`SELECT group_concat(c.span_id) FROM genai_questions q JOIN genai_calls c ON c.id = q.call_id`).Scan(&text); err != nil || text != "sooner" {
		t.Errorf("questions of %q, want sooner (%v)", text, err)
	}
}

// TestToolUses_Thread: a request with only what is new works on the question of
// the answer it names, and what Claude Code says itself is no question.
func TestToolUses_Thread(t *testing.T) {
	m, db := newModule(t)
	ids := map[string]string{}
	for i, body := range []string{
		`{"model":"claude","messages":[{"role":"user","content":"pay order 77"}],"thread":{"type":"create"}}`,
		`{"model":"claude","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_m0","content":"x"},{"type":"text","text":"Tool loaded."},{"type":"text","text":"Base directory for this skill: /x\n\nLook it up."}]}],"thread":{"type":"continue","previous_message_id":"m0"}}`,
		`{"model":"claude","messages":[{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"},{"type":"text","text":"and order 78?"}]}],"thread":{"type":"continue","previous_message_id":"m1"}}`,
	} {
		v, _ := decodeJSON([]byte(body))
		id := fmt.Sprint("m", i)
		c := &Call{Source: SourceProxy, EventUUID: id, ResponseID: id, StartedAt: start.Add(time.Duration(i) * time.Minute), DurationMs: 500}
		(&anthropicMessages{}).request(c, obj(v))
		c.Detail.Output = said("c toolu_" + id + " find")
		if err := m.record(c); err != nil {
			t.Fatal(err)
		}
		ids[id] = c.ID
	}
	var got string
	if err := db.QueryRow(`SELECT group_concat(c.response_id || ' ' || text, '; ') FROM genai_questions q JOIN genai_calls c ON c.id = q.call_id ORDER BY c.started_at`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "m0 pay order 77") || !strings.Contains(got, "m2 and order 78?") || strings.Contains(got, "m1") {
		t.Errorf("questions %q", got)
	}
	if calls, err := TurnCalls(context.Background(), db, ids["m0"], nil, 100); err != nil || len(calls) != 2 || calls[1].ID != ids["m1"] {
		t.Errorf("%d calls of the question, want 2 (%v)", len(calls), err)
	}
}

func TestToolUses_Certain(t *testing.T) {
	for _, tt := range []struct {
		name string
		id   string
		res  [2]string
		want bool
	}{
		{"two answers", longID, [2]string{"r1", "r2"}, false},
		{"two answers without an id", longID, [2]string{"", ""}, false},
		{"one answer seen twice", longID, [2]string{"r1", "r1"}, true},
		{"a long counter", "functions.search:12", [2]string{"r1", "r1"}, false},
		{"the name of the tool in it", "call-pay-0000000000001", [2]string{"r1", "r1"}, false},
		{"a UUID", "0b7e1a52-6a1f-4c55-9a53-446655440000", [2]string{"r1", "r1"}, true},
		{"a counter", "call_0", [2]string{"r1", "r1"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			for i, res := range tt.res {
				c := turnCall(fmt.Sprint("s", i), i*3600, "c "+tt.id+" pay", fmt.Sprint("u question ", i))
				c.ResponseID = res
				if err := m.record(c); err != nil {
					t.Fatal(err)
				}
			}
			uses, err := ToolUses(context.Background(), db, tt.id, time.Time{})
			if err != nil || len(uses) != 2 {
				t.Fatalf("%d uses, %v", len(uses), err)
			}
			if got := IsCertain(uses); got != tt.want {
				t.Errorf("certain: %v, want %v", got, tt.want)
			}
		})
	}
}
