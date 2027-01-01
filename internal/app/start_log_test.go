package app

import (
	"bytes"
	"log/slog"
	"net"
	"strings"
	"testing"
)

func TestLogAddresses(t *testing.T) {
	const (
		add  = `command="claude mcp add --transport http buggregator http://127.0.0.1:8000/mcp`
		note = "instead of 8000 use the port you published"
	)
	for _, tt := range []struct {
		name      string
		cfg       Config
		ip        string
		container bool
		want, not []string
	}{
		{name: "defaults", want: []string{"url=http://127.0.0.1:8000\n", add + "\"\n"}, not: []string{"container", "Bearer"}},
		{name: "one address", ip: "192.168.1.5", want: []string{"url=http://192.168.1.5:8000\n", "http://192.168.1.5:8000/mcp"}},
		{name: "IPv6", ip: "::1", want: []string{"http://[::1]:8000/mcp"}},
		{name: "container", container: true, want: []string{add, note}},
		{name: "token", cfg: Config{MCP: MCPConfig{AuthToken: "s3cret"}}, want: []string{add + " --header 'Authorization: Bearer <your MCP_AUTH_TOKEN>'"}, not: []string{"s3cret"}},
		{name: "sign-in, no token", cfg: Config{Auth: AuthConfig{Enabled: true}}, want: []string{"url=http://127.0.0.1:8000\n", "set MCP_AUTH_TOKEN"}, not: []string{"claude mcp add"}},
		{name: "sign-in, token", cfg: Config{Auth: AuthConfig{Enabled: true}, MCP: MCPConfig{AuthToken: "s3cret"}}, want: []string{add, "--header"}, not: []string{"s3cret"}},
		{name: "MCP off", cfg: Config{MCP: MCPConfig{Enabled: new(false)}}, want: []string{"url=http://127.0.0.1:8000\n"}, not: []string{"MCP", "mcp"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			defer slog.SetDefault(old)

			ip := net.IPv6unspecified // what ":8000" listens on
			if tt.ip != "" {
				ip = net.ParseIP(tt.ip)
			}
			(&App{cfg: tt.cfg}).logAddresses(&net.TCPAddr{IP: ip, Port: 8000}, tt.container)

			for _, w := range tt.want {
				if !strings.Contains(buf.String(), w) {
					t.Errorf("no %q in\n%s", w, buf.String())
				}
			}
			for _, n := range tt.not {
				if strings.Contains(buf.String(), n) {
					t.Errorf("%q in\n%s", n, buf.String())
				}
			}
		})
	}
}
