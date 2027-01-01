package app

import (
	"fmt"
	"log/slog"
	"net"
)

// logAddresses says where the started server is: the address of the UI and how
// an agent connects to MCP. People and agents read the log right after the
// start, and nothing else there names MCP.
func (a *App) logAddresses(addr net.Addr, inContainer bool) {
	base, port := localURL(addr)
	var note []any
	if inContainer {
		// The published port is not known in here.
		note = []any{"note", fmt.Sprintf("in a container: instead of %s use the port you published for it", port)}
	}
	slog.Info("open Buggregator in a browser", append([]any{"url", base}, note...)...)

	s := a.mcpSettings()
	switch s.State {
	case "on":
		command := "claude mcp add --transport http buggregator " + base + "/mcp"
		if s.Auth == "token" {
			// Never the token itself: logs are shared.
			command += " --header 'Authorization: Bearer <your MCP_AUTH_TOKEN>'"
		}
		slog.Info("connect an AI agent over MCP", append([]any{"command", command}, note...)...)
	case "token_required":
		slog.Info("MCP is closed while sign-in is on: set MCP_AUTH_TOKEN to open it to AI agents")
	}
}

// localURL is the address of a listener for a program on this machine, and
// its port.
func localURL(addr net.Addr) (url, port string) {
	host, port, err := net.SplitHostPort(addr.String())
	if err != nil {
		return "http://" + addr.String(), ""
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), port
}
