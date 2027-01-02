package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/app"
	"github.com/buggregator/server/v2/internal/runas"
	"github.com/buggregator/server/v2/internal/selfupdate"
)

const healthUsage = `Usage: buggregator healthcheck [--url http://127.0.0.1:8000]

Asks the running Buggregator whether it can store events: exit code 0 or 1.
Without --url the address comes from the server's own settings.
`

// healthCommand runs "buggregator healthcheck" and returns the exit code: the
// Docker image's HEALTHCHECK.
func healthCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, healthUsage) }
	server := fs.String("url", "", "Buggregator's address")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *server == "" {
		*server = "http://" + localAddr(serverConfig().HTTPAddr)
	}
	// No proxy: HTTP_PROXY of the environment is not for the server's own address.
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{}}
	resp, err := client.Get(strings.TrimSuffix(*server, "/") + "/healthz")
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	fmt.Fprintln(stdout, strings.TrimSpace(string(body)))
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// serverConfig reads the running server's settings: the same environment and
// config file, and in a container the flags it was started with.
func serverConfig() app.Config {
	raw, _ := os.ReadFile("/proc/1/cmdline")
	os.Args = append(os.Args[:1:1], serverArgs(string(raw))...)
	slog.SetDefault(slog.New(slog.DiscardHandler)) // the server logged its warnings
	return app.LoadConfig()
}

// serverArgs takes the server's flags from the command line of a container's
// first process, as is or behind an init ("docker-init -- buggregator …").
func serverArgs(cmdline string) []string {
	args := strings.Split(strings.TrimSuffix(cmdline, "\x00"), "\x00")
	for i, a := range args {
		if filepath.Base(a) == "buggregator" {
			return args[i+1:]
		}
	}
	return nil
}

// localAddr is where to reach a server that listens on addr from its own host.
func localAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// serverFiles lists what the server uses on disk, for runas.Drop.
func serverFiles(cfg app.Config) runas.Files {
	f := runas.Files{DB: selfupdate.DBFile(cfg.DatabaseDSN), Write: []string{os.TempDir()}}
	if cfg.Storage.Mode == "filesystem" {
		f.Attachments = cfg.Storage.Path
	}
	mqttOn := cfg.Modules.IsEnabled("mqtt")
	if mqttOn && cfg.MQTT.UpstreamCA != "" {
		f.Read = append(f.Read, cfg.MQTT.UpstreamCA)
	}
	if cfg.Modules.IsEnabled("proxy") || mqttOn && cfg.MQTT.TLSAddr != "" {
		f.ProxyCA = cfg.ProxyCADir
	}
	if cfg.MCP.Listens() && cfg.MCP.Transport != "http" {
		f.Socket = cfg.MCP.SocketPath
	}
	if dir := os.Getenv("FRONTEND_DIR"); dir != "" {
		f.Read = append(f.Read, dir)
	}
	for _, d := range cfg.MocksOpenAPI {
		f.Read = append(f.Read, d.File)
	}
	f.Plugins = cfg.Plugins.Dir
	for _, p := range cfg.ListenPorts() {
		f.Ports = append(f.Ports, p)
	}
	if _, p, err := net.SplitHostPort(cfg.Metrics.Addr); err == nil && cfg.Metrics.Enabled {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			f.Ports = append(f.Ports, n)
		}
	}
	return f
}
