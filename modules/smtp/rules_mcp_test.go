package smtp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A condition without op means equals over MCP too, as in YAML and REST; a
// wrong op is still refused.
func TestSMTPRules_MCPConditionOpDefault(t *testing.T) {
	db := openRulesDB(t)
	mod := New("127.0.0.1:0", nil, db)
	if err := mod.OnInit(db); err != nil {
		t.Fatal(err)
	}
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	registerRuleTools(server, mod.rules, true)
	ct, st := sdkmcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "c", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &sdkmcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res.Content[0].(*sdkmcp.TextContent).Text, res.IsError
	}

	args := map[string]any{"reply": map[string]any{"code": 550, "enhanced": "", "message": "no"}}
	for _, tool := range []string{"smtp_rule_create", "smtp_rule_update"} {
		args["conditions"] = []map[string]any{{"field": "from", "value": "a@b.test"}}
		text, isErr := call(tool, args)
		if isErr {
			t.Fatalf("%s without op: %s", tool, text)
		}
		var r Rule
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			t.Fatal(err)
		}
		if len(r.Conditions) != 1 || r.Conditions[0].Op != OpEquals {
			t.Errorf("%s without op: conditions = %+v", tool, r.Conditions)
		}
		args["conditions"] = []map[string]any{{"field": "from", "op": "regex", "value": "a"}}
		if text, isErr := call(tool, args); !isErr || !strings.Contains(text, "op must be") {
			t.Errorf("%s with a wrong op: %v %s", tool, isErr, text)
		}
		args["id"] = r.ID // for the update
	}
}
