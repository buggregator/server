package luaplugins

import (
	"context"
	_ "embed"

	"github.com/buggregator/server/v2/internal/mcptool"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// format tells an agent how to write a plugin.
//
//go:embed format.md
var format string

type getInput struct {
	Name    string `json:"name" jsonschema:"The plugin's name: its file name without .lua"`
	Version string `json:"version,omitempty" jsonschema:"id from versions: give the source of that earlier text instead"`
}

type switchInput struct {
	Name string `json:"name" jsonschema:"The plugin's name"`
	On   bool   `json:"on" jsonschema:"true: on (also ends a pause or a stop); false: off, the file stays"`
}

// RegisterMCPTools adds the plugin tools, unless plugins are switched off.
// Those that change plugins need mcp.plugin_write (the default), and a
// read-only server drops them.
func (m *Module) RegisterMCPTools(server *sdkmcp.Server) {
	if m.folder == nil {
		return
	}
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "plugins_list",
		Description: "Lua plugins of this server: files that turn JSON or XML no built-in module knows, or what comes over a TCP port of their own, into event cards (events of type plugin). " +
			"Each has its state (ok, error, paused, stopped after failures in a row, off) with the reason, what it takes, how many requests it made into cards (taken) or failed on, and its last error with the event that shows it.",
	}, func(context.Context, *sdkmcp.CallToolRequest, struct{}) (*sdkmcp.CallToolResult, any, error) {
		return mcptool.JSON(m.list()), nil, nil
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "plugin_get",
		Description: "One Lua plugin with its source, state and earlier versions. To go back to a version, save its source.",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in getInput) (*sdkmcp.CallToolResult, any, error) {
		return answer(m.get(in.Name, in.Version))
	})
	saving := "This server does not let agents save plugins: give the person the text to save as <name>.lua in " + m.folder.dir + "."
	if m.mcpWrite {
		saving = "When the card is right, save it with plugin_save. Where that tool is missing the server is read-only: give the person the text."
	}
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "plugin_try",
		Description: "Runs a Lua plugin on the request of a stored event (http-dump or plugin) and returns the card, or why it was not taken, or the error with its line. Nothing is stored. " +
			"A plugin with listen gets instead what a client would send over one connection (text, hex or bytes, or the event of an earlier message): the answer lists the messages with their cards and replies. No port is opened. " +
			"A ready one may do: plugin_examples. To write a plugin: find the event (http_list), read its body (http_get), write the file, try it, fix it. " + saving + "\n\n" + format,
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in tryInput) (*sdkmcp.CallToolResult, any, error) {
		out, err := m.try(ctx, in)
		if err == nil {
			out.readable()
		}
		return answer(out, err)
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name: "plugin_examples",
		Description: "Ready Lua plugins inside this server: reports of tests (PHPUnit and others), linters, security scanners, coverage, k6, background jobs and AI agents, webhooks of known services, protocols over TCP. about says how to send to each; added: a plugin of that name is there already. " +
			"To add one: plugin_save with example.",
	}, func(context.Context, *sdkmcp.CallToolRequest, struct{}) (*sdkmcp.CallToolResult, any, error) {
		list := m.examples()
		for i := range list {
			list[i].Source = ""
		}
		return mcptool.JSON(map[string]any{"examples": list}), nil, nil
	})
	if !m.mcpWrite {
		return
	}
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "plugin_save",
		Description: "Saves a Lua plugin: your text (source) or a ready one (example). It works from the next request (its port opens at once: see listen in the answer), for everybody who uses this server. A file that does not load is refused, and the old one goes on working. Try it with plugin_try first. Pass a note in the answer on to the person.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in saveInput) (*sdkmcp.CallToolResult, any, error) {
		return answer(m.save(ctx, in))
	})
	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "plugin_switch",
		Description: "Turns a Lua plugin on or off. Off: its requests are ordinary HTTP dumps again, its port is closed.",
	}, func(_ context.Context, _ *sdkmcp.CallToolRequest, in switchInput) (*sdkmcp.CallToolResult, any, error) {
		return answer(m.turn(in.Name, in.On))
	})
}

func answer[T any](v T, err error) (*sdkmcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return mcptool.JSON(v), nil, nil
}
