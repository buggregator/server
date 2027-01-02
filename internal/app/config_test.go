package app

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestModulesConfig_IsEnabled(t *testing.T) {
	t.Run("nil pointer means enabled by default", func(t *testing.T) {
		cfg := ModulesConfig{}
		for _, typ := range []string{"sentry", "ray", "var-dump", "inspector", "monolog", "smtp", "sms", "http-dump", "profiler"} {
			if !cfg.IsEnabled(typ) {
				t.Errorf("%q should be enabled by default", typ)
			}
		}
	})

	t.Run("unknown type returns true", func(t *testing.T) {
		cfg := ModulesConfig{}
		if !cfg.IsEnabled("unknown-module") {
			t.Error("unknown module should return true")
		}
	})

	t.Run("explicitly disabled", func(t *testing.T) {
		f := false
		cfg := ModulesConfig{Sentry: &f, SMTP: &f}
		if cfg.IsEnabled("sentry") {
			t.Error("sentry should be disabled")
		}
		if cfg.IsEnabled("smtp") {
			t.Error("smtp should be disabled")
		}
		if !cfg.IsEnabled("ray") {
			t.Error("ray should still be enabled")
		}
	})

	t.Run("explicitly enabled", func(t *testing.T) {
		tr := true
		cfg := ModulesConfig{Sentry: &tr}
		if !cfg.IsEnabled("sentry") {
			t.Error("sentry should be enabled")
		}
	})
}

func TestModulesConfig_EnabledTypes(t *testing.T) {
	t.Run("all enabled by default", func(t *testing.T) {
		cfg := ModulesConfig{}
		types := cfg.EnabledTypes()
		if len(types) != 16 {
			t.Errorf("len = %d, want 16", len(types))
		}
	})

	t.Run("some disabled", func(t *testing.T) {
		f := false
		cfg := ModulesConfig{Sentry: &f, SMTP: &f}
		types := cfg.EnabledTypes()
		if len(types) != 14 {
			t.Errorf("len = %d, want 14", len(types))
		}
		for _, typ := range types {
			if typ == "sentry" || typ == "smtp" {
				t.Errorf("disabled type %q should not be in list", typ)
			}
		}
	})
}

func TestModulesFromCSV(t *testing.T) {
	cfg := modulesFromCSV("sentry,ray,profiler", nil)

	if !cfg.IsEnabled("sentry") {
		t.Error("sentry should be enabled")
	}
	if !cfg.IsEnabled("ray") {
		t.Error("ray should be enabled")
	}
	if !cfg.IsEnabled("profiler") {
		t.Error("profiler should be enabled")
	}

	// Types not in CSV should be disabled
	if cfg.IsEnabled("smtp") {
		t.Error("smtp should be disabled")
	}
	if cfg.IsEnabled("sms") {
		t.Error("sms should be disabled")
	}
	if cfg.IsEnabled("monolog") {
		t.Error("monolog should be disabled")
	}
}

func TestModulesFromCSV_Proxy(t *testing.T) {
	on, off := true, false
	for _, tt := range []struct {
		csv  string
		file *bool
		want bool
	}{
		{"sentry,ray", nil, false},
		{"sentry,ray", &on, false},
		{"sentry,proxy", nil, true},
		{"sentry,http-dump", nil, true}, // a list made before the switch
		{"sentry,genai", nil, true},
		{"sentry,http-dump", &off, false},
		{"http-dump,proxy", &off, true}, // named in the env: it wins
	} {
		if got := modulesFromCSV(tt.csv, tt.file).IsEnabled("proxy"); got != tt.want {
			t.Errorf("%q, file %v: proxy = %v, want %v", tt.csv, tt.file != nil && *tt.file, got, tt.want)
		}
	}
}

func TestLoadConfig_ProxyAddr(t *testing.T) {
	args, flags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = args, flags })
	path := t.TempDir() + "/buggregator.yaml"
	os.WriteFile(path, []byte("tcp: {proxy: {addr: \":1\"}}\nmodules: {proxy: false}\n"), 0o600)
	load := func(args ...string) Config {
		os.Args = append([]string{"buggregator", "-config", path}, args...)
		flag.CommandLine = flag.NewFlagSet("buggregator", flag.PanicOnError)
		return LoadConfig()
	}

	t.Setenv("CLIENT_SUPPORTED_EVENTS", "")
	t.Setenv("PROXY_ADDR", "")
	if cfg := load(); cfg.ProxyAddr != ":1" || cfg.Modules.IsEnabled("proxy") {
		t.Errorf("file: addr %q, on %v", cfg.ProxyAddr, cfg.Modules.IsEnabled("proxy"))
	}
	t.Setenv("PROXY_ADDR", ":2")
	if got := load().ProxyAddr; got != ":2" {
		t.Errorf("env over file: %q", got)
	}
	if got := load("--proxy-addr", ":3").ProxyAddr; got != ":3" {
		t.Errorf("flag over env: %q", got)
	}
	t.Setenv("CLIENT_SUPPORTED_EVENTS", "http-dump")
	if load().Modules.IsEnabled("proxy") {
		t.Error("proxy: false of the file is lost with CLIENT_SUPPORTED_EVENTS")
	}
}

func TestExpandEnvVars(t *testing.T) {
	t.Setenv("TEST_VAR", "hello")

	tests := []struct {
		input string
		want  string
	}{
		{"${TEST_VAR}", "hello"},
		{"${TEST_VAR:fallback}", "hello"},
		{"${UNSET_VAR:default_val}", "default_val"},
		{"${UNSET_VAR}", ""},
		{"addr: ${TEST_VAR}:8000", "addr: hello:8000"},
		{"no vars here", "no vars here"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := expandEnvVars(tt.input)
			if got != tt.want {
				t.Errorf("expandEnvVars(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCoalesce(t *testing.T) {
	tests := []struct {
		values []string
		want   string
	}{
		{[]string{"a", "b"}, "a"},
		{[]string{"", "b"}, "b"},
		{[]string{"", "", "c"}, "c"},
		{[]string{"", ""}, ""},
		{[]string{}, ""},
	}

	for _, tt := range tests {
		got := coalesce(tt.values...)
		if got != tt.want {
			t.Errorf("coalesce(%v) = %q, want %q", tt.values, got, tt.want)
		}
	}
}

func TestConfig_String(t *testing.T) {
	cfg := Config{
		Server:   ServerConfig{Addr: ":8000"},
		Database: DatabaseConfig{DSN: ":memory:"},
		TCP: TCPConfig{
			SMTP:      TCPServerConfig{Addr: ":1025"},
			Monolog:   TCPServerConfig{Addr: ":9913"},
			VarDumper: TCPServerConfig{Addr: ":9912"},
		},
	}
	s := cfg.String()
	if s == "" {
		t.Error("String() should not be empty")
	}
}

func TestConfig_MCPMockWrite(t *testing.T) {
	if !(MCPConfig{}).MockWriteOn() {
		t.Error("mock_write is off by default")
	}
	path := t.TempDir() + "/buggregator.yaml"
	os.WriteFile(path, []byte("mcp:\n  mock_write: false\n"), 0o600)
	if loadConfigFile(path).MCP.MockWriteOn() {
		t.Error("mock_write: false is on")
	}
}

func TestConfig_MocksOpenAPIFromYAML(t *testing.T) {
	path := t.TempDir() + "/buggregator.yaml"
	os.WriteFile(path, []byte("mocks_openapi:\n  - file: ./api.yaml\n    project: shop\n    group: shop-api\n    base_path: \"\"\n  - file: ./b.json\n"), 0o600)
	defs := loadConfigFile(path).MocksOpenAPI
	if len(defs) != 2 || defs[0].File != "./api.yaml" || defs[0].Project != "shop" || defs[0].Group != "shop-api" ||
		defs[0].BasePath == nil || *defs[0].BasePath != "" || defs[1].BasePath != nil {
		t.Errorf("defs = %+v", defs)
	}
}

// LoadConfig copies the file section by section: one it forgets does nothing.
func TestLoadConfig_KeepsEverySectionOfTheFile(t *testing.T) {
	path := t.TempDir() + "/buggregator.yaml"
	os.WriteFile(path, []byte(`
genai: {prices: [{model: my-model*, provider: azure, input: 0.5, output: 1.5, cache_read: 0.05}]}
webhooks: [{event: "*", url: "http://127.0.0.1/hook"}]
projects: [{key: shop, name: Shop}]
mocks: [{path: /users}]
smtp_mocks: [{}]
mocks_openapi: [{file: ./api.yaml}]
proxy_rules: [{host: api.stripe.com, status: 503}]
modules: {sentry: true}
metrics: {enabled: true}
retention: {max_age: 24h}
smtp_relay: {host: 127.0.0.1}
broadcast: {apps: [{key: a, secret: b}], forward: "http://127.0.0.1:6001"}
explain: {url: "wss://127.0.0.1/h2a/v1", token: t}
editor: {name: vscode}
plugins: {dir: ./plugins}
otlp: {grpc_addr: "127.0.0.1:14317", http_addr: "off"}
mcp_debug: {content: odd, repeat: off, max_calls: 0, servers: [{name: shop, url: "http://127.0.0.1:3000/mcp"}, {name: crm, url: "https://crm.example.com/mcp", content: keep}]}
mqtt: {addr: "127.0.0.1:18830", upstream: " mosquitto:1883 ", username: shop, password: pw, publish: false, tls_addr: "127.0.0.1:18883", upstream_ca: /ca.crt, upstream_insecure: true}
`), 0o600)
	args, flags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = args, flags })
	os.Args = []string{"buggregator", "-config", path}
	flag.CommandLine = flag.NewFlagSet("buggregator", flag.PanicOnError)

	cfg := LoadConfig()
	v := reflect.ValueOf(cfg)
	for i := range v.NumField() {
		if name := v.Type().Field(i).Tag.Get("yaml"); name != "-" && v.Field(i).IsZero() {
			t.Errorf("section %q of the file is lost (a new one: add it here and to LoadConfig)", name)
		}
	}
	if types := cfg.eventTypes(); types[len(types)-1] != "plugin" {
		t.Errorf("the UI does not list plugin events: %v", types)
	}
	// Sections with defaults are never zero: compare the values.
	if cfg.OTLP != (OTLPConfig{GRPCAddr: "127.0.0.1:14317"}) {
		t.Errorf("otlp = %+v", cfg.OTLP)
	}
	// An unknown content is the safer one.
	if c := cfg.MCPDebug; c.Forward != "any" || c.Content != "names" || c.SlowMs != 5000 || *c.MaxCalls != 0 || *c.MaxSizeMB != 256 || !*c.Trace || *c.Repeat || len(c.Servers) != 2 || c.Servers[0].Content != "names" || c.Servers[1].Content != "keep" {
		t.Errorf("mcp_debug = %+v", c)
	}
	if c := cfg.MQTT; c.Addr != "127.0.0.1:18830" || c.Upstream != "mosquitto:1883" || c.Username != "shop" || c.Password != "pw" || c.Project != "default" || *c.Publish || c.MaxMessages != 1000 || *c.MaxSizeMB != 128 || cfg.ListenPorts()["mqtt"] != 18830 ||
		c.TLSAddr != "127.0.0.1:18883" || c.UpstreamCA != "/ca.crt" || !c.UpstreamInsecure || cfg.ListenPorts()["mqtt_tls"] != 18883 {
		t.Errorf("mqtt = %+v, ports %v", cfg.MQTT, cfg.ListenPorts())
	}
	// Without an upstream Buggregator is the broker; with one that cannot be used
	// the port is not offered.
	for upstream, on := range map[string]bool{"": true, "mosquitto": true, "mqtt://mosquitto:1883": true, "wss://mosquitto/mqtt": true, "mqtts://mosquitto:8883": true, "http://mosquitto": false} {
		if c := (MQTTConfig{Addr: ":1883", Upstream: upstream}); c.On() != on {
			t.Errorf("mqtt.upstream %q: on is %v", upstream, !on)
		}
	}
	if (MQTTConfig{}).On() {
		t.Error("mqtt is on without an address")
	}
	if p := cfg.GenAI.Prices; len(p) != 1 || p[0].Model != "my-model*" || p[0].Output != 1.5 || p[0].CacheRead == nil || p[0].CacheWrite != nil {
		t.Errorf("genai.prices = %+v", p)
	}
}

func TestConfig_MocksFromYAML(t *testing.T) {
	path := t.TempDir() + "/buggregator.yaml"
	os.WriteFile(path, []byte(`
mocks:
  - method: GET
    path: /users/{id}
    status: 200
    headers: { Content-Type: application/json }
    body: '{"id": 1}'
    delay: 150ms
    project: shop
  - path: /orders/{id}
    template: true
    seed: 42
    body: '[{{ range $i := repeat 2 }}{{ if $i }},{{ end }}{{ fake "name" | json }}{{ end }}]'
`), 0o600)
	cfg := loadConfigFile(path)
	if len(cfg.Mocks) != 2 {
		t.Fatalf("mocks = %+v", cfg.Mocks)
	}
	m := cfg.Mocks[0]
	if m.Method != "GET" || m.Path != "/users/{id}" || m.Status != 200 || m.Headers["Content-Type"] != "application/json" ||
		m.Body != `{"id": 1}` || m.Delay != "150ms" || m.Project != "shop" {
		t.Errorf("mock = %+v", m)
	}
	if m := cfg.Mocks[1]; !m.Template || m.Seed != 42 || !strings.Contains(m.Body, `{{ range $i := repeat 2 }}`) {
		t.Errorf("template mock = %+v", m)
	}
}

// 0 is a real limit value (unlimited) from any source; only empty or
// unreadable values fall through to the next source.
func TestResolveLimit(t *testing.T) {
	zero, ten := 0, 10
	tests := []struct {
		name   string
		file   *int
		values []string
		want   int
	}{
		{"nothing set", nil, []string{"", ""}, 1000},
		{"flag 0", &ten, []string{"0", "5"}, 0},
		{"env 0", &ten, []string{"", "0"}, 0},
		{"file 0", &zero, []string{"", ""}, 0},
		{"env over file", &ten, []string{"", "7"}, 7},
		{"flag over env", nil, []string{"3", "7"}, 3},
		{"unreadable env", &ten, []string{"", "lots"}, 10},
		{"negative env", nil, []string{"", "-1"}, 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := *resolveLimit(1000, tt.file, tt.values...); got != tt.want {
				t.Errorf("resolveLimit = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestEnvBool(t *testing.T) {
	tests := []struct {
		env  string
		def  bool
		want bool
	}{
		{"", true, true},
		{"", false, false},
		{"false", true, false}, // env switches off a yaml true
		{"true", false, true},
		{"0", true, false},
		{"junk", true, true},
	}
	for _, tt := range tests {
		t.Setenv("BUGGREGATOR_TEST_BOOL", tt.env)
		if got := envBool("BUGGREGATOR_TEST_BOOL", tt.def); got != tt.want {
			t.Errorf("env=%q def=%v: got %v", tt.env, tt.def, got)
		}
	}
}

func TestParseIdleTimeout(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"10m": 10 * time.Minute, " 90s ": 90 * time.Second, "0": -1, "0s": -1, "-5m": -1,
		"600": 0, "soon": 0, // not a duration: default
	} {
		if got := parseIdleTimeout(in); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"123": 123, "64KB": 64 << 10, "100MB": 100 << 20, "100mb": 100 << 20, " 1 GB ": 1 << 30,
		"256MiB": 256 << 20, "10M": 10 << 20, "512B": 512,
	} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-1MB", "MB", "1.5GB", "10TB", "99999999999GB"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) accepted", in)
		}
	}
	if got := sizeOr("x", "junk", 7); got != 7 {
		t.Errorf("sizeOr fallback = %d", got)
	}
}

func TestModulesConfig_XdebugTrace(t *testing.T) {
	if !(ModulesConfig{}).IsEnabled("xdebug-trace") {
		t.Error("xdebug-trace is off by default")
	}
	if modulesFromCSV("sentry", nil).IsEnabled("xdebug-trace") {
		t.Error("xdebug-trace on although not listed")
	}
	if !modulesFromCSV("sentry,xdebug-trace", nil).IsEnabled("xdebug-trace") {
		t.Error("xdebug-trace off although listed")
	}
}

func TestBroadcastConfig(t *testing.T) {
	t.Setenv("BROADCAST_UPSTREAM", "http://127.0.0.1:8080")
	t.Setenv("BROADCAST_APPS", "app-key:app-secret, bad ,k2:s:with:colons")
	c := broadcastConfig(BroadcastConfig{Upstream: "http://file", Apps: []BroadcastAppConfig{{Key: "file", Secret: "x"}}})
	if c.Upstream != "http://127.0.0.1:8080" {
		t.Errorf("upstream = %q", c.Upstream)
	}
	sec := c.Secrets()
	if len(sec) != 2 || sec["app-key"] != "app-secret" || sec["k2"] != "s:with:colons" {
		t.Errorf("secrets = %v", sec)
	}
}

func TestModulesConfig_Disable(t *testing.T) {
	cfg := Config{}
	cfg.Modules.Disable("xdebug-trace")
	cfg.Modules.Disable("unknown-module") // no-op
	if cfg.Modules.IsEnabled("xdebug-trace") {
		t.Error("xdebug-trace should be disabled")
	}
	types := cfg.Modules.EnabledTypes()
	if strings.Contains(strings.Join(types, ","), "xdebug-trace") || len(types) != 15 {
		t.Errorf("EnabledTypes = %v", types)
	}
}

func TestCORSOrigins(t *testing.T) {
	for _, tt := range []struct {
		name string
		file []string
		env  string
		want string
	}{
		{"default allows all", nil, "", "*"},
		{"file", []string{"http://localhost:3000"}, "", "http://localhost:3000"},
		{"env wins", []string{"http://a"}, "http://b,http://c", "http://b,http://c"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(corsOrigins(tt.file, tt.env), ","); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseRetentionAge(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": 0, "0": 0, "24h": 24 * time.Hour, "30m": 30 * time.Minute, "7d": 7 * 24 * time.Hour,
		"-1h": 0, "week": 0, "1.5d": 0,
	} {
		if got := parseRetentionAge(in); got != want {
			t.Errorf("parseRetentionAge(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestRetentionCap(t *testing.T) {
	for _, tc := range []struct {
		v          string
		file, want int
	}{
		{"", 0, 0}, {"", 512, 512}, {"", -1, 0}, {"256", 512, 256}, {"0", 512, 0}, {"-5", 512, 0}, {"1GB", 512, 0},
	} {
		if got := retentionCap("max_size_mb", tc.v, tc.file); got != tc.want {
			t.Errorf("retentionCap(%q, %d) = %d, want %d", tc.v, tc.file, got, tc.want)
		}
	}
}

func TestSourceFetchMode(t *testing.T) {
	for in, want := range map[string]string{
		"private": "private", "ANY": "any", " off ": "off", "": "private", "all": "private",
	} {
		if got := sourceFetchMode(in); got != want {
			t.Errorf("sourceFetchMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOpenAPIFetchMode(t *testing.T) {
	for in, want := range map[string]string{
		"any": "any", "PUBLIC": "public", " off ": "off", "private": "public", "all": "public",
	} {
		if got := netMode("mocks_openapi_fetch", in); got != want {
			t.Errorf("netMode(%q) = %q, want %q", in, got, want)
		}
	}
}

// /api/settings gives the setup help the real listen ports: only listeners
// that are on, only addresses with a fixed port.
func TestConfig_ListenPorts(t *testing.T) {
	off := false
	base := func() Config {
		var c Config
		c.Server.Addr = ":8000"
		c.TCP.SMTP.Addr = "0.0.0.0:2525"
		c.TCP.Monolog.Addr = ":9913"
		c.TCP.VarDumper.Addr = "127.0.0.1:9912"
		c.TCP.Proxy.Addr = ":8080"
		c.Xdebug.Addr = "127.0.0.1:9003"
		c.MCP.Addr = ":8001"
		c.OTLP.HTTPAddr = ":4318" // grpc_addr: off
		c.MCP.Transport = "socket"
		return c
	}
	tests := []struct {
		name string
		mod  func(*Config)
		want map[string]int
	}{
		{"defaults: xdebug and mcp off", func(*Config) {},
			map[string]int{"http": 8000, "smtp": 2525, "monolog": 9913, "var_dumper": 9912, "proxy": 8080, "otlp_http": 4318}},
		{"xdebug on, mcp over http", func(c *Config) { c.Xdebug.Enabled = true; c.MCP.Enabled = new(true); c.MCP.Transport = "http" },
			map[string]int{"http": 8000, "smtp": 2525, "monolog": 9913, "var_dumper": 9912, "proxy": 8080, "otlp_http": 4318, "xdebug": 9003, "mcp": 8001}},
		{"mcp over socket has no port", func(c *Config) { c.MCP.Enabled = new(true) },
			map[string]int{"http": 8000, "smtp": 2525, "monolog": 9913, "var_dumper": 9912, "proxy": 8080, "otlp_http": 4318}},
		{"modules off", func(c *Config) { c.Modules.SMTP = &off; c.Modules.Monolog = &off; c.Modules.VarDump = &off },
			map[string]int{"http": 8000, "proxy": 8080, "otlp_http": 4318}},
		{"sentry off takes the OTLP ports with it", func(c *Config) { c.Modules.Sentry = &off; c.OTLP.GRPCAddr = ":4317" },
			map[string]int{"http": 8000, "smtp": 2525, "monolog": 9913, "var_dumper": 9912, "proxy": 8080}},
		{"proxy off", func(c *Config) { c.Modules.Proxy = &off },
			map[string]int{"http": 8000, "smtp": 2525, "monolog": 9913, "var_dumper": 9912, "otlp_http": 4318}},
		{"no fixed port", func(c *Config) { c.Server.Addr = ":0"; c.TCP.SMTP.Addr = "bad"; c.TCP.Proxy.Addr = ":http" },
			map[string]int{"monolog": 9913, "var_dumper": 9912, "otlp_http": 4318}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.mod(&c)
			got := c.ListenPorts()
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s = %d, want %d (all: %v)", k, got[k], v, got)
				}
			}
		})
	}
}

func TestSMTPRelayConfig(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/buggregator.yaml"
	os.WriteFile(path, []byte("smtp_relay:\n  host: smtp.file.test\n  port: 2525\n  tls: none\n  username: file-user\n  password: from-yaml\n  allowed_recipients: [\"*@company.test\"]\n"), 0o600)
	secret := dir + "/relay-password"
	os.WriteFile(secret, []byte("from-file\n"), 0o600)
	file := loadConfigFile(path).SMTPRelay

	for _, tc := range []struct {
		name string
		env  map[string]string
		want SMTPRelayConfig
	}{
		{"file only", nil, SMTPRelayConfig{Host: "smtp.file.test", Port: 2525, TLS: "none", Username: "file-user",
			Password: "from-yaml", AllowedRecipients: []string{"*@company.test"}}},
		{"password file wins over yaml", map[string]string{"SMTP_RELAY_PASSWORD_FILE": secret},
			SMTPRelayConfig{Host: "smtp.file.test", Port: 2525, TLS: "none", Username: "file-user",
				Password: "from-file", PasswordFile: secret, AllowedRecipients: []string{"*@company.test"}}},
		{"env over everything", map[string]string{
			"SMTP_RELAY_HOST": "smtp.env.test", "SMTP_RELAY_PORT": "465", "SMTP_RELAY_TLS": "TLS",
			"SMTP_RELAY_USERNAME": "env-user", "SMTP_RELAY_PASSWORD": "from-env", "SMTP_RELAY_PASSWORD_FILE": secret,
			"SMTP_RELAY_FROM": "qa@company.test", "SMTP_RELAY_ALLOWED_RECIPIENTS": "*@a.test, b@b.test",
			"SMTP_RELAY_INSECURE_SKIP_VERIFY": "true",
		}, SMTPRelayConfig{Host: "smtp.env.test", Port: 465, TLS: "tls", Username: "env-user", Password: "from-env",
			PasswordFile: secret, From: "qa@company.test", AllowedRecipients: []string{"*@a.test", "b@b.test"}, InsecureSkipVerify: true}},
		{"bad port and tls fall back", map[string]string{"SMTP_RELAY_PORT": "99999", "SMTP_RELAY_TLS": "ssl"},
			SMTPRelayConfig{Host: "smtp.file.test", Port: 2525, TLS: "starttls", Username: "file-user",
				Password: "from-yaml", AllowedRecipients: []string{"*@company.test"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			got := smtpRelayConfig(file)
			if strings.Join(got.AllowedRecipients, ",") != strings.Join(tc.want.AllowedRecipients, ",") {
				t.Errorf("allowed = %v, want %v", got.AllowedRecipients, tc.want.AllowedRecipients)
			}
			got.AllowedRecipients, tc.want.AllowedRecipients = nil, nil
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}

	// Off by default; the password never shows in the config summary.
	if c := smtpRelayConfig(SMTPRelayConfig{}); c.Host != "" || c.TLS != "starttls" {
		t.Errorf("default = %+v", c)
	}
	if s := (Config{SMTPRelay: SMTPRelayConfig{Host: "h", Password: "from-env"}}).String(); strings.Contains(s, "from-env") {
		t.Errorf("String() shows the password: %s", s)
	}
}

func TestEnvList(t *testing.T) {
	file := []string{"file.com"}
	if got := envList("BUGGREGATOR_TEST_LIST", file); len(got) != 1 || got[0] != "file.com" {
		t.Fatalf("no env: %v", got)
	}
	t.Setenv("BUGGREGATOR_TEST_LIST", " a@x.com, ,acme.com ")
	if got := envList("BUGGREGATOR_TEST_LIST", file); len(got) != 2 || got[0] != "a@x.com" || got[1] != "acme.com" {
		t.Fatalf("env: %v", got)
	}
}

func TestAddrOrOff(t *testing.T) {
	for in, want := range map[string]string{":4317": ":4317", " 127.0.0.1:4317 ": "127.0.0.1:4317", "off": "", "OFF": ""} {
		if got := addrOrOff(in); got != want {
			t.Errorf("addrOrOff(%q) = %q, want %q", in, got, want)
		}
	}
}

// Plugins are on by default, with a folder that outlives the server.
func TestPluginsConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))
	t.Setenv("AppData", filepath.Join(home, "cfg"))
	user, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	args, flags := os.Args, flag.CommandLine
	t.Cleanup(func() { os.Args, flag.CommandLine = args, flags })
	for _, tt := range []struct {
		name, yaml string
		env        map[string]string
		dir        string
		write      bool
	}{
		{"default", ``, nil, filepath.Join(user, "buggregator", "plugins"), true},
		{"next to the database", ``, map[string]string{"DATABASE_DSN": "/data/b.db"}, filepath.Join("/data", "plugins"), true},
		{"file", `{plugins: {dir: /p}, mcp: {plugin_write: false}}`, nil, "/p", false},
		{"env first", `{plugins: {dir: /p}, mcp: {plugin_write: false}}`, map[string]string{"PLUGINS_DIR": "/q", "MCP_PLUGIN_WRITE": "true"}, "/q", true},
		{"off in the file", `{plugins: {enabled: false, dir: /p}}`, nil, "", true},
		{"off by env", ``, map[string]string{"PLUGINS_ENABLED": "false", "PLUGINS_DIR": "/q"}, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			os.Args, flag.CommandLine = []string{"buggregator", "-config", path}, flag.NewFlagSet("t", flag.ContinueOnError)
			cfg := LoadConfig()
			if cfg.Plugins.Dir != tt.dir || cfg.MCP.PluginWriteOn() != tt.write {
				t.Errorf("dir %q, write %v; want %q, %v", cfg.Plugins.Dir, cfg.MCP.PluginWriteOn(), tt.dir, tt.write)
			}
		})
	}
}

// MCP_ENABLED not set = the main port only, true = also the listener, false
// = off; the variable wins over the file.
func TestConfig_MCPEnabled(t *testing.T) {
	for _, tt := range []struct {
		env, file   string
		on, listens bool
	}{
		{"", "", true, false},
		{"", "true", true, true},
		{"", "false", false, false},
		{"true", "", true, true},
		{"false", "", false, false},
		{"false", "true", false, false},
		{"true", "false", true, true},
		{"", "${MCP_ENABLED:false}", false, false},
	} {
		t.Run("env="+tt.env+" file="+tt.file, func(t *testing.T) {
			t.Setenv("MCP_ENABLED", tt.env)
			path := filepath.Join(t.TempDir(), "buggregator.yaml")
			yaml := ""
			if tt.file != "" {
				yaml = "mcp:\n  enabled: " + tt.file + "\n"
			}
			os.WriteFile(path, []byte(yaml), 0o600)
			mcp := loadMCPConfig(loadConfigFile(path).MCP)
			if mcp.On() != tt.on || mcp.Listens() != tt.listens {
				t.Errorf("on %v listens %v, want %v %v", mcp.On(), mcp.Listens(), tt.on, tt.listens)
			}
		})
	}
}

func TestMCPDebugConfig_Repeat(t *testing.T) {
	for _, tt := range []struct {
		file *bool
		env  string
		want bool
	}{{nil, "", true}, {new(false), "", false}, {nil, "off", false}, {new(false), " ON ", true}, {new(true), "false", false}, {nil, "odd", false}} {
		t.Setenv("MCP_DEBUG_REPEAT", tt.env)
		if got := *mcpDebugConfig(MCPDebugConfig{Repeat: tt.file}).Repeat; got != tt.want {
			t.Errorf("env %q: %v, want %v", tt.env, got, tt.want)
		}
	}
}
