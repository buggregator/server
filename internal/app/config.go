package app

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/auth"
	"github.com/buggregator/server/v2/internal/frontend"
	"github.com/buggregator/server/v2/internal/mqttwire"
	"gopkg.in/yaml.v3"
)

// AuthConfig controls authentication via OAuth2/OIDC providers.
type AuthConfig struct {
	Enabled      bool   `yaml:"enabled"`       // Enable authentication (default: false).
	Provider     string `yaml:"provider"`      // Provider type: "auth0", "google", "github", "keycloak", "gitlab", "oidc" (default: "oidc").
	ProviderURL  string `yaml:"provider_url"`  // OIDC issuer URL (e.g., https://xxx.us.auth0.com). Used for OIDC discovery.
	ClientID     string `yaml:"client_id"`     // OAuth2 client ID.
	ClientSecret string `yaml:"client_secret"` // OAuth2 client secret.
	CallbackURL  string `yaml:"callback_url"`  // OAuth2 callback URL (e.g., http://localhost:8000/auth/sso/callback).
	Scopes       string `yaml:"scopes"`        // Comma-separated scopes (default: "openid,email,profile"; github: "read:user,user:email").
	JWTSecret    string `yaml:"jwt_secret"`    // Secret for signing internal JWT tokens. Required when auth is enabled.
	// AllowedEmails and AllowedDomains limit who may sign in (verified email
	// required). Both empty = everyone the provider lets in.
	AllowedEmails  []string `yaml:"allowed_emails"`  // e.g. ["me@gmail.com"]; env AUTH_ALLOWED_EMAILS (comma list)
	AllowedDomains []string `yaml:"allowed_domains"` // e.g. ["mycompany.com"]; google: Workspace (hd) domain; env AUTH_ALLOWED_DOMAINS
	// AdminEmails may read the audit log (GET /api/audit). Empty = every
	// signed-in user.
	AdminEmails []string `yaml:"admin_emails"` // env AUTH_ADMIN_EMAILS (comma list)
}

// UIConfig bounds the event lists served to the UI.
//
// /api/events and /api/events/preview used to return everything stored for a
// project. By default they still do: the current UI loads the list once and
// does not page, so a cap would hide older events. default_limit and
// default_window opt in to smaller responses.
//
// The limits are pointers so an explicit 0 (no limit) differs from "not set".
type UIConfig struct {
	DefaultLimit  *int   `yaml:"default_limit"`  // events returned without a limit param; unset or 0 = unlimited
	MaxLimit      *int   `yaml:"max_limit"`      // ceiling for an explicit limit (default 5000); 0 = no ceiling
	DefaultWindow string `yaml:"default_window"` // time window without from/to: "24h", "7d"; empty or "all" = no window
}

// Config holds application configuration.
type Config struct {
	Server   ServerConfig          `yaml:"server"`
	Database DatabaseConfig        `yaml:"database"`
	Storage  StorageConfig         `yaml:"storage"`
	TCP      TCPConfig             `yaml:"tcp"`
	Metrics  MetricsConfig         `yaml:"metrics"`
	MCP      MCPConfig             `yaml:"mcp"`
	Xdebug   XdebugConfig          `yaml:"xdebug"`
	Auth     AuthConfig            `yaml:"auth"`
	UI       UIConfig              `yaml:"ui"`
	Editor   frontend.EditorConfig `yaml:"editor"`
	Sentry   SentryConfig          `yaml:"sentry"`
	OTLP     OTLPConfig            `yaml:"otlp"`
	Modules  ModulesConfig         `yaml:"modules"`
	Webhooks []WebhookDef          `yaml:"webhooks"`
	Projects []ProjectDef          `yaml:"projects"`
	Mocks    []MockDef             `yaml:"mocks"`
	// SMTPMocks are read-only SMTP mock rules (#531): errors, pauses and
	// dropped connections at the steps of an SMTP session.
	SMTPMocks []SMTPMockDef `yaml:"smtp_mocks"`
	// MocksOpenAPI are OpenAPI specs turned into read-only mock rules at start.
	MocksOpenAPI []MockOpenAPIDef `yaml:"mocks_openapi"`
	// MocksOpenAPIFetch: where an OpenAPI spec may be imported from by URL
	// (UI, API, MCP): "any" (default) local and public hosts, "public"
	// public hosts only, "off" never. Cloud metadata and link-local
	// addresses are refused in every mode.
	MocksOpenAPIFetch string `yaml:"mocks_openapi_fetch"`
	// MocksProxyTo: where mock rules with proxy_to may forward to: "any"
	// (default) local and public hosts, "public" public hosts only, "off"
	// no forwarding. Cloud metadata and link-local addresses are refused in
	// every mode.
	MocksProxyTo string `yaml:"mocks_proxy_to"`
	// ProxyRules are read-only rules of the HTTP proxy: answers, pauses and
	// broken connections for requests that go through it.
	ProxyRules []ProxyRuleDef `yaml:"proxy_rules"`
	// ProxyCADir keeps the HTTP proxy's CA between runs. Empty: next to the
	// database file, else in the user's config directory; "memory": a new CA
	// on every start.
	ProxyCADir string `yaml:"proxy_ca_dir"`
	// HTTPReplay: where a captured request may be sent again to: "any"
	// (default), "public" or "off", as for MocksProxyTo.
	HTTPReplay string `yaml:"http_replay"`
	// UpdateCheck asks GitHub for the latest release so the UI can say a new
	// version is out.
	UpdateCheck UpdateCheckConfig `yaml:"update_check"`
	// Update controls installing a new release from the UI.
	Update UpdateConfig `yaml:"update"`
	// XdebugTrace bounds uploaded Xdebug function traces (module xdebug-trace).
	XdebugTrace XdebugTraceConfig `yaml:"xdebug_trace"`
	// Retention deletes old events in the background; unset keeps everything.
	Retention RetentionConfig `yaml:"retention"`
	// SMTPRelay is the outgoing SMTP server a caught email can be released
	// to from the UI; off while host is empty.
	SMTPRelay SMTPRelayConfig `yaml:"smtp_relay"`
	// Broadcast is the Pusher-compatible events catcher (Laravel Reverb,
	// Pusher, soketi): an optional upstream to forward to, app secrets.
	Broadcast BroadcastConfig `yaml:"broadcast"`
	// Explain sends a Sentry error to a harnsy project's agents over h2a
	// and shows their answers; off unless url and token are set.
	Explain ExplainConfig `yaml:"explain"`
	// Plugins are Lua files that turn unknown JSON into event cards.
	Plugins PluginsConfig `yaml:"plugins"`
	// GenAI sets the prices of models the built-in list lacks or has wrong.
	GenAI GenAIConfig `yaml:"genai"`
	// MCPDebug are the MCP servers behind /mcp/{name} and what is kept of the
	// talks with them (module mcp-debug).
	MCPDebug MCPDebugConfig `yaml:"mcp_debug"`
	// MQTT is the port MQTT apps connect to, and the broker behind it if
	// Buggregator is not to be the broker itself (module mqtt).
	MQTT    MQTTConfig `yaml:"mqtt"`
	Version string     `yaml:"-"`

	// Shortcuts.
	HTTPAddr      string `yaml:"-"`
	DatabaseDSN   string `yaml:"-"`
	SMTPAddr      string `yaml:"-"`
	MonologAddr   string `yaml:"-"`
	VarDumperAddr string `yaml:"-"`
	ProxyAddr     string `yaml:"-"`
}

// PluginsConfig configures the Lua plugins.
type PluginsConfig struct {
	Enabled *bool `yaml:"enabled"` // default true
	// Dir holds the *.lua files. Empty: next to the database file, or in the
	// user's configuration directory. LoadConfig leaves it empty when
	// plugins are off.
	Dir string `yaml:"dir"`
}

// MQTTConfig configures the module mqtt.
type MQTTConfig struct {
	// Addr: where apps connect, default ":1883"; "off" for nowhere (then empty
	// after LoadConfig).
	Addr string `yaml:"addr"`
	// Upstream: the broker everything is passed on to, host:port or
	// mqtt:// or mqtts://host:port, ws:// or wss://host:port/path. Without it Buggregator is the
	// broker.
	Upstream string `yaml:"upstream"`
	// TLSAddr: where apps connect over TLS besides Addr, like ":8883"; default
	// "off" (then empty after LoadConfig). The certificate is signed by the CA
	// of the HTTP proxy.
	TLSAddr string `yaml:"tls_addr"`
	// UpstreamCA: a PEM file, the only CA whose certificate an upstream at
	// mqtts:// or wss:// may have. Empty: those the system trusts.
	UpstreamCA string `yaml:"upstream_ca"`
	// UpstreamInsecure: any certificate will do.
	UpstreamInsecure bool `yaml:"upstream_insecure"`
	// Username and Password: what apps must give to Buggregator as the broker;
	// without them it asks nobody. To another broker Buggregator signs in with
	// them for the messages it sends itself.
	Username    string `yaml:"username"`
	Password    string `yaml:"password"`
	Project     string `yaml:"project"`      // default: "default"
	Publish     *bool  `yaml:"publish"`      // messages may be sent over the API, default true
	MaxMessages int    `yaml:"max_messages"` // kept of one topic, default 1000
	// MaxSizeMB: messages and packets together take this much at most, the
	// oldest go first; default 128, 0 = no limit.
	MaxSizeMB *int `yaml:"max_size_mb"`
}

// On reports whether the port is listened on: an upstream that cannot be used
// leaves it closed.
func (c MQTTConfig) On() bool {
	if c.Addr == "" || c.Upstream == "" {
		return c.Addr != ""
	}
	_, err := mqttwire.Upstream(c.Upstream)
	return err == nil
}

// MCPDebugConfig configures the debugger of MCP servers.
type MCPDebugConfig struct {
	// Forward: where the servers may be: "any" (default) local and public
	// hosts, "public" public hosts only, "off" nothing is passed on.
	Forward string `yaml:"forward"`
	// Content: "keep" (default), or "names" for names, sizes and times only.
	Content string `yaml:"content"`
	// SlowMs: a call that took longer is slow; default 5000.
	SlowMs int `yaml:"slow_ms"`
	// MaxCalls and MaxSizeMB: what is kept at most, the oldest calls go first;
	// default 20000 and 256, 0 = no limit.
	MaxCalls  *int `yaml:"max_calls"`
	MaxSizeMB *int `yaml:"max_size_mb"`
	// Trace: a call whose agent sent no trace id gets one, in headers for the
	// server only; default true.
	Trace *bool `yaml:"trace"`
	// Repeat: persons may call the tools of a server, from a form or as a repeat
	// of a call; default true.
	Repeat  *bool               `yaml:"repeat"`
	Servers []MCPDebugServerDef `yaml:"servers"`
}

// MCPDebugServerDef is an MCP server: agents reach it at /mcp/{name}.
type MCPDebugServerDef struct {
	Name    string `yaml:"name"`
	URL     string `yaml:"url"`
	Project string `yaml:"project"` // default: "default"
	Content string `yaml:"content"` // default: that of mcp_debug
}

// GenAIConfig configures the LLM inspector (module genai).
type GenAIConfig struct {
	Prices []GenAIPriceDef `yaml:"prices"`
}

// GenAIPriceDef is what a model's tokens cost, in USD per million tokens. It
// goes before the built-in price list.
type GenAIPriceDef struct {
	Model      string   `yaml:"model"`    // exact name, or with * for any text
	Provider   string   `yaml:"provider"` // optional: only calls to this provider
	Input      float64  `yaml:"input"`
	Output     float64  `yaml:"output"`
	CacheRead  *float64 `yaml:"cache_read"`  // default: input
	CacheWrite *float64 `yaml:"cache_write"` // default: input
}

// ExplainConfig is the h2a connection of «Explain this error» (a concept).
type ExplainConfig struct {
	URL   string `yaml:"url"`   // wss://<harnsy gateway>/h2a/v1
	Token string `yaml:"token"` // the pass's token (h2a_…); a secret
	To    string `yaml:"to"`    // address the explanations go to; default: lead
}

// On reports whether the explain module runs.
func (c ExplainConfig) On() bool { return c.URL != "" && c.Token != "" }

// MCPConfig controls the MCP (Model Context Protocol) server.
type MCPConfig struct {
	// Enabled: not set = MCP on the main port only (/mcp); true = also the
	// listener of Transport; false = no MCP at all.
	Enabled    *bool  `yaml:"enabled"`
	Transport  string `yaml:"transport"`   // "socket" (Unix socket, default) or "http" (HTTP SSE for remote access).
	SocketPath string `yaml:"socket_path"` // Unix socket path (for transport=socket). Default: /tmp/buggregator-mcp.sock
	Addr       string `yaml:"addr"`        // HTTP listen address (for transport=http). Default: :8001
	AuthToken  string `yaml:"auth_token"`  // Bearer token for HTTP transport auth. Empty = no auth.
	// ReadOnly drops every tool that changes data or drives a debug session
	// (event_delete, mock writes, xdebug control and eval): for agents that
	// should only look (default: false).
	ReadOnly bool `yaml:"read_only"`
	// MockWrite exposes the MCP tools that create, change and delete mock
	// rules (default: true; false leaves the read and preview tools).
	MockWrite *bool `yaml:"mock_write"`
	// PluginWrite exposes the MCP tools that save and switch Lua plugins
	// (default true).
	PluginWrite *bool `yaml:"plugin_write"`
}

// On reports whether MCP is served at all: on /mcp of the main port.
func (c MCPConfig) On() bool { return c.Enabled == nil || *c.Enabled }

// Listens reports whether the listener of its own (socket or HTTP address,
// see Transport) is on: only when asked for.
func (c MCPConfig) Listens() bool { return c.Enabled != nil && *c.Enabled }

// MockWriteOn reports whether the MCP mock write tools are on (default true).
func (c MCPConfig) MockWriteOn() bool { return c.MockWrite == nil || *c.MockWrite }

// PluginWriteOn reports whether the MCP tools that change plugins are on.
func (c MCPConfig) PluginWriteOn() bool { return c.PluginWrite == nil || *c.PluginWrite }

// XdebugConfig controls the Xdebug (DBGp) proxy: Xdebug → Buggregator → IDE,
// or Buggregator drives the session itself when there is no IDE.
type XdebugConfig struct {
	Enabled          bool   `yaml:"enabled"`             // Enable the proxy (default: false).
	Addr             string `yaml:"addr"`                // Where Xdebug connects. Default: 127.0.0.1:9003
	IDEAddr          string `yaml:"ide_addr"`            // Where the IDE listens. Default: 127.0.0.1:9004
	AllowEval        bool   `yaml:"allow_eval"`          // Expose the xdebug_eval MCP tool (default: false).
	AllowControl     *bool  `yaml:"allow_control"`       // Expose the MCP control tools: step, continue, stop, wait (default: true).
	Mode             string `yaml:"mode"`                // proxy, auto or standalone. Default: auto
	PauseOnFirstLine bool   `yaml:"pause_on_first_line"` // A session driven here stops at the first line (default: false).
	IdleTimeout      string `yaml:"idle_timeout"`        // Release a session paused here after this long without a command. Default: 10m; 0 = never

	IdleTimeoutDur time.Duration `yaml:"-"` // parsed IdleTimeout: 0 = default, <0 = never
}

// WebhookDef defines a webhook from config.
// MockDef is a read-only mock rule from the config file (see #332): requests
// to /mock<path> get this response.
// MockOpenAPIDef is one OpenAPI spec file of the mocks_openapi section.
type MockOpenAPIDef struct {
	File     string  `yaml:"file"`      // path to the spec, YAML or JSON
	Project  string  `yaml:"project"`   // empty = every project
	Group    string  `yaml:"group"`     // default openapi:<info.title>, openapi:<project>:<info.title> with a project
	BasePath *string `yaml:"base_path"` // default the path of servers[0].url; "" = none
	// Operations to take, "POST /v1/customers"; empty = all.
	Operations []string `yaml:"operations"`
}

type MockDef struct {
	Name    string            `yaml:"name"`
	Method  string            `yaml:"method"` // GET, POST, … or ANY (default)
	Path    string            `yaml:"path"`   // /users/me, /users/{id}, /files/*
	Status  int               `yaml:"status"` // default 200
	Headers map[string]string `yaml:"headers"`
	Body    string            `yaml:"body"`
	Delay   string            `yaml:"delay"`   // e.g. "150ms", at most 30s
	Project string            `yaml:"project"` // empty = every project
	// Template makes body and header values Go templates (request values, fake data).
	Template bool  `yaml:"template"`
	Seed     int64 `yaml:"seed"` // not 0: the same fake data on every request
	// Conditions on request headers, JSON body fields and form fields; all must hold.
	Conditions []MockConditionDef `yaml:"conditions"`
	// ProxyTo forwards the request to this API instead of answering (#530).
	ProxyTo string `yaml:"proxy_to"`
}

// ProxyRuleDef is one HTTP proxy rule of buggregator.yaml.
type ProxyRuleDef struct {
	Name        string             `yaml:"name"`
	Host        string             `yaml:"host"`   // api.stripe.com, *.stripe.com; empty = every host
	Method      string             `yaml:"method"` // GET, POST, … or ANY (default)
	Path        string             `yaml:"path"`   // default /*
	Conditions  []MockConditionDef `yaml:"conditions"`
	Action      string             `yaml:"action"` // respond (default), pass, reset or timeout
	Status      int                `yaml:"status"` // default 200
	Headers     map[string]string  `yaml:"headers"`
	Body        string             `yaml:"body"`
	Template    bool               `yaml:"template"`
	Seed        int64              `yaml:"seed"`
	Delay       string             `yaml:"delay"`       // e.g. "2s", at most 60s
	Jitter      string             `yaml:"jitter"`      // plus a random wait up to this
	Probability *int               `yaml:"probability"` // percent, default 100
}

// SMTPMockDef is one SMTP mock rule of buggregator.yaml:
//
//   - name: mailbox-full
//     stage: rcpt                      # auth | mail | rcpt | data (default)
//     match: { to: "*@full.example.com" }
//     reply: { code: 452, enhanced: "4.2.2", message: "Mailbox full" }
//     delay: 2s
//     probability: 30                  # % of matching steps (each RCPT, MAIL, message), default 100; else the next rule
//     action: disconnect               # reply (default) | disconnect | accept
//
// match: from, to and subject are equals with * as any text; header maps a
// header name to a value (equals) or to {op: value}. conditions takes the
// full form (field, name, op, value) as in the API.
type SMTPMockDef struct {
	Name    string `yaml:"name"`
	Project string `yaml:"project"`
	Stage   string `yaml:"stage"`
	Action  string `yaml:"action"`
	Match   struct {
		From    string               `yaml:"from"`
		To      string               `yaml:"to"`
		Subject string               `yaml:"subject"`
		Header  map[string]yaml.Node `yaml:"header"`
	} `yaml:"match"`
	Conditions []SMTPMockConditionDef `yaml:"conditions"`
	Reply      struct {
		Code     int    `yaml:"code"`
		Enhanced string `yaml:"enhanced"`
		Message  string `yaml:"message"`
	} `yaml:"reply"`
	Delay       string `yaml:"delay"`
	DelayMs     int    `yaml:"delay_ms"`
	Probability int    `yaml:"probability"`
}

// SMTPMockConditionDef is one condition of an SMTP mock rule.
type SMTPMockConditionDef struct {
	Field string `yaml:"field"`
	Name  string `yaml:"name"`
	Op    string `yaml:"op"`
	Value string `yaml:"value"`
}

// MockConditionDef is one condition of a config mock rule: in (header, body
// or form), name (header name, body path a.b, items.0.id, items.*.id, or form
// key metadata[order_id]), op (equals, not_equals, exists, not_exists; default
// equals) and value.
type MockConditionDef struct {
	In    string `yaml:"in"`
	Name  string `yaml:"name"`
	Op    string `yaml:"op"`
	Value string `yaml:"value"`
}

type WebhookDef struct {
	Event     string            `yaml:"event"`      // Event type to match ("sentry", "ray", "*" for all).
	URL       string            `yaml:"url"`        // Target URL.
	Headers   map[string]string `yaml:"headers"`    // Custom HTTP headers.
	VerifySSL *bool             `yaml:"verify_ssl"` // Verify SSL certificates (default: false).
	Retry     *bool             `yaml:"retry"`      // Retry on failure (default: true).
}

// XdebugTraceConfig bounds uploaded Xdebug traces. Sizes take a plain byte
// count or a KB/MB/GB suffix (1024-based).
type XdebugTraceConfig struct {
	MaxUpload string `yaml:"max_upload"` // request body, gzip or not. Default: 100MB
	MaxSize   string `yaml:"max_size"`   // uncompressed bytes read; a longer trace is cut. Default: 256MB
	Keep      int    `yaml:"keep"`       // traces kept, the oldest go first. Default: 20

	MaxUploadBytes int64 `yaml:"-"`
	MaxSizeBytes   int64 `yaml:"-"`
}

// UpdateCheckConfig controls the new-version check (GitHub releases/latest).
type UpdateCheckConfig struct {
	Enabled  *bool  `yaml:"enabled"`  // default true; false = no network call at all
	Interval string `yaml:"interval"` // Go duration between checks, default 12h, at least 1h

	IntervalDur time.Duration `yaml:"-"`
}

// On reports whether the check runs (default true).
func (c UpdateCheckConfig) On() bool { return c.Enabled == nil || *c.Enabled }

// UpdateConfig controls updating from the UI (binary installs only).
type UpdateConfig struct {
	// SelfUpdate: "auto" (default) the UI may update a binary install unless
	// the server listens beyond loopback without auth; "on" also then; "off"
	// never.
	SelfUpdate string `yaml:"self_update"`
	// ReleaseURL replaces the GitHub releases/latest API (a mirror); empty =
	// GitHub. Downloads are still checked against the built-in release key.
	ReleaseURL string `yaml:"release_url"`
}

// SMTPRelayConfig is the outgoing SMTP server for releasing a caught email
// to a real inbox. The password comes from the env or a file, never back out
// through the API.
type SMTPRelayConfig struct {
	Host               string   `yaml:"host"`                 // empty = release off
	Port               int      `yaml:"port"`                 // default 587 (starttls), 465 (tls), 25 (none)
	TLS                string   `yaml:"tls"`                  // starttls (default), tls or none
	Username           string   `yaml:"username"`             // empty = no AUTH
	Password           string   `yaml:"password"`             // prefer SMTP_RELAY_PASSWORD or password_file
	PasswordFile       string   `yaml:"password_file"`        // file holding the password (a Docker/K8s secret)
	From               string   `yaml:"from"`                 // MAIL FROM; empty = the message's From
	AllowedRecipients  []string `yaml:"allowed_recipients"`   // patterns like "*@example.com"; empty = any
	InsecureSkipVerify bool     `yaml:"insecure_skip_verify"` // accept any TLS certificate
}

// BroadcastConfig is the module broadcast. Without an upstream events are
// only captured; with one, the request also goes to the real server.
type BroadcastConfig struct {
	Upstream string               `yaml:"upstream"` // e.g. http://127.0.0.1:8080 (Reverb); empty = capture only
	Apps     []BroadcastAppConfig `yaml:"apps"`     // secrets to check signatures; none = not checked
}

// BroadcastAppConfig is one app's key and secret.
type BroadcastAppConfig struct {
	Key    string `yaml:"key"`
	Secret string `yaml:"secret"`
}

// Secrets maps each app key to its secret.
func (b BroadcastConfig) Secrets() map[string]string {
	m := map[string]string{}
	for _, a := range b.Apps {
		if k := strings.TrimSpace(a.Key); k != "" {
			m[k] = a.Secret
		}
	}
	return m
}

// RetentionConfig is the optional auto-cleanup. Pinned events are never
// deleted and do not count towards max_events; their size counts towards
// max_size_mb.
type RetentionConfig struct {
	MaxAge    string `yaml:"max_age"`     // delete events older than this: "30m", "24h", "7d"; empty or 0 = keep
	MaxEvents int    `yaml:"max_events"`  // keep at most this many events in total, newest first; 0 = no cap
	MaxSizeMB int    `yaml:"max_size_mb"` // over this size (database and attachments) delete the oldest data; 0 = no limit

	MaxAgeDur time.Duration `yaml:"-"` // parsed MaxAge, 0 = off
}

// SentryConfig controls the Sentry module.
type SentryConfig struct {
	// SourceFetch: where the server may fetch the source of JS stack frames
	// (frame filename is a URL): "private" (default) loopback and private
	// hosts only, "any" any host, "off" never.
	SourceFetch string `yaml:"source_fetch"`
}

// OTLPConfig holds the standard OpenTelemetry ports; the HTTP port takes
// OTLP/HTTP as well. Both are optional: a taken port is a warning. "off" turns
// one off (empty after LoadConfig). They need the sentry module.
type OTLPConfig struct {
	GRPCAddr string `yaml:"grpc_addr"` // OTLP/gRPC. Default: :4317
	HTTPAddr string `yaml:"http_addr"` // OTLP/HTTP paths only. Default: :4318
}

// MetricsConfig controls Prometheus metrics.
type MetricsConfig struct {
	Enabled bool   `yaml:"enabled"`
	Addr    string `yaml:"addr"` // Separate metrics server address (e.g., ":9090"). Empty = use main HTTP server.
}

type ServerConfig struct {
	Addr        string   `yaml:"addr"`
	CORSOrigins []string `yaml:"cors_origins"` // Allowed CORS origins. Empty = all ("*"), so browser SDKs (Sentry JS) work from any page. "*" covers ingestion only; the UI/management API also takes listed origins (OriginGuard).
	// AllowedHosts: host names (besides IPs, localhost, host.docker.internal
	// and the hosts of cors_origins) a browser may use to reach the UI and
	// API; it guards against DNS rebinding. "*" turns the check off.
	AllowedHosts []string `yaml:"allowed_hosts"`
}

type StorageConfig struct {
	Mode string `yaml:"mode"` // "memory" (default) or "filesystem"
	Path string `yaml:"path"` // Directory for filesystem mode
}

type DatabaseConfig struct {
	Driver string `yaml:"driver"`
	DSN    string `yaml:"dsn"`

	// MaxOpenConns is the size of the SQLite connection pool (default 4).
	//
	// With a single connection ingestion and UI queries share one queue: a heavy
	// list slows down writes, and writes slow down the list. In WAL mode readers
	// disturb neither each other nor the writer, so a pool is safe; the writer is
	// still serialized by SQLite itself, and busy_timeout in the DSN makes a
	// competing write wait instead of failing.
	MaxOpenConns int `yaml:"max_open_conns"`
}

type TCPConfig struct {
	SMTP      TCPServerConfig `yaml:"smtp"`
	Monolog   TCPServerConfig `yaml:"monolog"`
	VarDumper TCPServerConfig `yaml:"var-dumper"`
	Proxy     TCPServerConfig `yaml:"proxy"`
}

type TCPServerConfig struct {
	Addr string `yaml:"addr"`
}

// ModulesConfig controls which modules are enabled.
// By default all modules are enabled. Set to false to disable.
type ModulesConfig struct {
	Sentry    *bool `yaml:"sentry"`
	Ray       *bool `yaml:"ray"`
	VarDump   *bool `yaml:"var-dump"`
	Inspector *bool `yaml:"inspector"`
	Monolog   *bool `yaml:"monolog"`
	SMTP      *bool `yaml:"smtp"`
	SMS       *bool `yaml:"sms"`
	CSP       *bool `yaml:"csp"`       // browser CSP / Reporting API reports
	HTML      *bool `yaml:"html"`      // events with the sender's own HTML markup
	Broadcast *bool `yaml:"broadcast"` // Pusher HTTP API events (Laravel Reverb, Pusher)
	HttpDump  *bool `yaml:"http-dump"`
	Profiler  *bool `yaml:"profiler"`
	// XdebugTrace is the Xdebug function trace upload (type xdebug-trace).
	XdebugTrace *bool `yaml:"xdebug-trace"`
	// GenAI is the LLM inspector: model calls from the HTTP proxy and gen_ai
	// spans. It is no event type of its own.
	GenAI *bool `yaml:"genai"`
	// MCPDebug is the debugger of MCP servers. Its calls are no events; it is in
	// EnabledTypes for the menu.
	MCPDebug *bool `yaml:"mcp-debug"`
	// MQTT keeps what apps and an MQTT broker say. Its events are a card per
	// client, a message is none.
	MQTT *bool `yaml:"mqtt"`
	// Proxy is the HTTP proxy listener. Its events are http-dump, so it is no
	// type of its own and not in EnabledTypes.
	Proxy *bool `yaml:"proxy"`
}

// field is the setting of a module type; nil for an unknown type.
func (m *ModulesConfig) field(moduleType string) **bool {
	switch moduleType {
	case "sentry":
		return &m.Sentry
	case "ray":
		return &m.Ray
	case "var-dump":
		return &m.VarDump
	case "inspector":
		return &m.Inspector
	case "monolog":
		return &m.Monolog
	case "smtp":
		return &m.SMTP
	case "sms":
		return &m.SMS
	case "csp":
		return &m.CSP
	case "html":
		return &m.HTML
	case "broadcast":
		return &m.Broadcast
	case "http-dump":
		return &m.HttpDump
	case "profiler":
		return &m.Profiler
	case "xdebug-trace":
		return &m.XdebugTrace
	case "genai":
		return &m.GenAI
	case "mcp-debug":
		return &m.MCPDebug
	case "mqtt":
		return &m.MQTT
	case "proxy":
		return &m.Proxy
	}
	return nil
}

// IsEnabled returns true if a module is enabled (default: true).
func (m ModulesConfig) IsEnabled(moduleType string) bool {
	f := m.field(moduleType)
	if f == nil || *f == nil {
		return true // enabled by default
	}
	return **f
}

// Disable turns a module off, e.g. when it cannot start, so EnabledTypes
// (the UI menu) no longer lists it.
func (m *ModulesConfig) Disable(moduleType string) {
	if f := m.field(moduleType); f != nil {
		off := false
		*f = &off
	}
}

// EnabledTypes returns a list of enabled module type strings.
func (m ModulesConfig) EnabledTypes() []string {
	all := []string{"sentry", "ray", "var-dump", "inspector", "monolog", "smtp", "sms", "csp", "html", "broadcast", "http-dump", "profiler", "xdebug-trace", "genai", "mcp-debug", "mqtt"}
	var enabled []string
	for _, t := range all {
		if m.IsEnabled(t) {
			enabled = append(enabled, t)
		}
	}
	return enabled
}

// eventTypes are the event types the UI lists: the enabled modules, and
// "plugin" when a plugins folder is set.
func (c Config) eventTypes() []string {
	types := c.Modules.EnabledTypes()
	if c.Plugins.Dir != "" {
		types = append(types, "plugin")
	}
	return types
}

// ListenPorts gives the port of each listener that is on, for /api/settings:
// the setup help fills real values. A listener that is off, or whose address
// has no fixed port, is left out; the UI then shows its default.
func (c Config) ListenPorts() map[string]int {
	ports := map[string]int{}
	add := func(name, addr string, on bool) {
		if !on {
			return
		}
		_, p, err := net.SplitHostPort(addr)
		if err != nil {
			return
		}
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			ports[name] = n
		}
	}
	add("http", c.Server.Addr, true)
	add("smtp", c.TCP.SMTP.Addr, c.Modules.IsEnabled("smtp"))
	add("monolog", c.TCP.Monolog.Addr, c.Modules.IsEnabled("monolog"))
	// VarDumper has no Windows build: main.go never starts its listener there.
	add("var_dumper", c.TCP.VarDumper.Addr, c.Modules.IsEnabled("var-dump") && runtime.GOOS != "windows")
	add("proxy", c.TCP.Proxy.Addr, c.Modules.IsEnabled("proxy"))
	add("otlp_grpc", c.OTLP.GRPCAddr, c.Modules.IsEnabled("sentry"))
	add("otlp_http", c.OTLP.HTTPAddr, c.Modules.IsEnabled("sentry"))
	add("mqtt", c.MQTT.Addr, c.Modules.IsEnabled("mqtt") && c.MQTT.On())
	add("mqtt_tls", c.MQTT.TLSAddr, c.Modules.IsEnabled("mqtt") && c.MQTT.On())
	add("xdebug", c.Xdebug.Addr, c.Xdebug.Enabled)
	add("mcp", c.MCP.Addr, c.MCP.Listens() && c.MCP.Transport == "http")
	return ports
}

// ProjectDef defines a project from config.
type ProjectDef struct {
	Key  string `yaml:"key"`
	Name string `yaml:"name"`
}

// envList reads a comma-separated env list, else the file's list.
func envList(name string, file []string) []string {
	v := os.Getenv(name)
	if v == "" {
		return file
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// LoadConfig reads configuration with priority: flags > env > config file > defaults.
// corsOrigins picks the allowed origins: CORS_ORIGINS (comma-separated),
// else the file's list, else all. Allowing all by default is what lets a
// browser SDK (Sentry JS) on any dev origin send to Buggregator.
func corsOrigins(file []string, env string) []string {
	if env != "" {
		return strings.Split(env, ",")
	}
	if len(file) > 0 {
		return file
	}
	return []string{"*"}
}

func LoadConfig() Config {
	var configFile string
	flag.StringVar(&configFile, "config", "", "Path to config file (buggregator.yaml)")

	cfg := Config{}

	flag.StringVar(&cfg.Server.Addr, "http-addr", "", "HTTP listen address")
	flag.StringVar(&cfg.Database.DSN, "db", "", "SQLite DSN")
	flag.StringVar(&cfg.TCP.SMTP.Addr, "smtp-addr", "", "SMTP listen address")
	flag.StringVar(&cfg.TCP.Monolog.Addr, "monolog-addr", "", "Monolog TCP listen address")
	flag.StringVar(&cfg.TCP.VarDumper.Addr, "vardumper-addr", "", "VarDumper TCP listen address")
	flag.StringVar(&cfg.TCP.Proxy.Addr, "proxy-addr", "", "HTTP proxy listen address")
	var uiDefaultLimit, uiMaxLimit string
	flag.StringVar(&uiDefaultLimit, "ui-default-limit", "", "Events per list without a limit param (0 = unlimited)")
	flag.StringVar(&uiMaxLimit, "ui-max-limit", "", "Ceiling for an explicit list limit (0 = no ceiling)")
	var retentionMaxEvents, retentionMaxSizeMB string
	flag.StringVar(&cfg.Retention.MaxAge, "retention-max-age", "", "Delete events older than this (30m, 24h, 7d); empty = keep")
	flag.StringVar(&retentionMaxEvents, "retention-max-events", "", "Keep at most this many events (0 = no cap)")
	flag.StringVar(&retentionMaxSizeMB, "retention-max-size-mb", "", "Delete the oldest data when the database and attachments take more than this many MB (0 = no limit)")
	flag.StringVar(&cfg.Update.SelfUpdate, "update-self", "", "Update from the UI: auto (default), on, off")
	flag.StringVar(&cfg.Sentry.SourceFetch, "sentry-source-fetch", "", "Fetch JS frame sources from: private (default), any, off")
	flag.StringVar(&cfg.OTLP.GRPCAddr, "otlp-grpc-addr", "", "OpenTelemetry OTLP/gRPC listen address (default :4317), off = none")
	flag.StringVar(&cfg.OTLP.HTTPAddr, "otlp-http-addr", "", "OpenTelemetry OTLP/HTTP listen address (default :4318), off = none")
	flag.StringVar(&cfg.MocksOpenAPIFetch, "mocks-openapi-fetch", "", "Import OpenAPI specs by URL from: any (default), public, off")
	flag.StringVar(&cfg.MocksProxyTo, "mocks-proxy-to", "", "Mock rules with proxy_to may forward to: any (default), public, off")
	flag.StringVar(&cfg.HTTPReplay, "http-replay", "", "Captured HTTP requests may be sent again to: any (default), public, off")
	flag.StringVar(&cfg.ProxyCADir, "proxy-ca-dir", "", "Directory of the HTTP proxy's CA (memory = a new CA on every start)")
	flag.Parse()

	fileCfg := loadConfigFile(configFile)

	// Merge: flag > env > file > default.
	cfg.Server.Addr = coalesce(cfg.Server.Addr, os.Getenv("HTTP_ADDR"), fileCfg.Server.Addr, ":8000")
	cfg.Database.DSN = coalesce(cfg.Database.DSN, os.Getenv("DATABASE_DSN"), fileCfg.Database.DSN, ":memory:")
	cfg.Database.Driver = coalesce(fileCfg.Database.Driver, "sqlite")
	cfg.Database.MaxOpenConns = 4
	if v := fileCfg.Database.MaxOpenConns; v > 0 {
		cfg.Database.MaxOpenConns = v
	}
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DATABASE_MAX_OPEN_CONNS"))); err == nil && v > 0 {
		cfg.Database.MaxOpenConns = v
	}
	cfg.TCP.SMTP.Addr = coalesce(cfg.TCP.SMTP.Addr, os.Getenv("SMTP_ADDR"), fileCfg.TCP.SMTP.Addr, ":1025")
	cfg.TCP.Monolog.Addr = coalesce(cfg.TCP.Monolog.Addr, os.Getenv("MONOLOG_ADDR"), fileCfg.TCP.Monolog.Addr, ":9913")
	cfg.TCP.VarDumper.Addr = coalesce(cfg.TCP.VarDumper.Addr, os.Getenv("VAR_DUMPER_ADDR"), fileCfg.TCP.VarDumper.Addr, ":9912")
	cfg.TCP.Proxy.Addr = coalesce(cfg.TCP.Proxy.Addr, os.Getenv("PROXY_ADDR"), fileCfg.TCP.Proxy.Addr, ":8080")

	// Storage.
	cfg.Storage.Mode = coalesce(os.Getenv("STORAGE_MODE"), fileCfg.Storage.Mode, "memory")
	cfg.Storage.Path = coalesce(os.Getenv("STORAGE_PATH"), fileCfg.Storage.Path, "./storage")

	// Metrics.
	cfg.Metrics.Enabled = fileCfg.Metrics.Enabled || os.Getenv("METRICS_ENABLED") == "true"
	cfg.Metrics.Addr = coalesce(os.Getenv("METRICS_ADDR"), fileCfg.Metrics.Addr)

	// New-version check.
	updateCheck := envBool("UPDATE_CHECK_ENABLED", fileCfg.UpdateCheck.Enabled == nil || *fileCfg.UpdateCheck.Enabled)
	cfg.UpdateCheck.Enabled = &updateCheck
	cfg.UpdateCheck.Interval = coalesce(os.Getenv("UPDATE_CHECK_INTERVAL"), fileCfg.UpdateCheck.Interval, "12h")
	if d, err := time.ParseDuration(strings.TrimSpace(cfg.UpdateCheck.Interval)); err == nil && d > 0 {
		if d < time.Hour {
			slog.Warn("update_check.interval is below 1h, using 1h", "value", cfg.UpdateCheck.Interval)
			d = time.Hour
		}
		cfg.UpdateCheck.IntervalDur = d
	} else {
		slog.Warn("update_check.interval is not a positive duration, using 12h", "value", cfg.UpdateCheck.Interval)
	}

	// Update from the UI.
	cfg.Update.SelfUpdate = strings.ToLower(strings.TrimSpace(coalesce(cfg.Update.SelfUpdate, os.Getenv("UPDATE_SELF"), fileCfg.Update.SelfUpdate, "auto")))
	if v := cfg.Update.SelfUpdate; v != "auto" && v != "on" && v != "off" {
		slog.Warn("update.self_update must be auto, on or off, using auto", "value", v)
		cfg.Update.SelfUpdate = "auto"
	}
	cfg.Update.ReleaseURL = coalesce(os.Getenv("UPDATE_RELEASE_URL"), fileCfg.Update.ReleaseURL)

	// Xdebug traces.
	cfg.XdebugTrace.MaxUpload = coalesce(os.Getenv("XDEBUG_TRACE_MAX_UPLOAD"), fileCfg.XdebugTrace.MaxUpload, "100MB")
	cfg.XdebugTrace.MaxSize = coalesce(os.Getenv("XDEBUG_TRACE_MAX_SIZE"), fileCfg.XdebugTrace.MaxSize, "256MB")
	cfg.XdebugTrace.MaxUploadBytes = sizeOr("xdebug_trace.max_upload", cfg.XdebugTrace.MaxUpload, 100<<20)
	cfg.XdebugTrace.MaxSizeBytes = sizeOr("xdebug_trace.max_size", cfg.XdebugTrace.MaxSize, 256<<20)
	cfg.XdebugTrace.Keep = fileCfg.XdebugTrace.Keep
	if v := strings.TrimSpace(os.Getenv("XDEBUG_TRACE_KEEP")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.XdebugTrace.Keep = n
		}
	}
	if cfg.XdebugTrace.Keep <= 0 {
		cfg.XdebugTrace.Keep = 20
	}

	// MCP.
	cfg.MCP = loadMCPConfig(fileCfg.MCP)

	// Explain this error over h2a.
	cfg.Explain.URL = coalesce(os.Getenv("EXPLAIN_H2A_URL"), fileCfg.Explain.URL)
	cfg.Explain.Token = coalesce(os.Getenv("EXPLAIN_H2A_TOKEN"), fileCfg.Explain.Token)
	cfg.Explain.To = coalesce(os.Getenv("EXPLAIN_H2A_TO"), fileCfg.Explain.To, "lead")

	// Xdebug proxy.
	cfg.Xdebug.Enabled = envBool("XDEBUG_PROXY_ENABLED", fileCfg.Xdebug.Enabled)
	cfg.Xdebug.Addr = coalesce(os.Getenv("XDEBUG_PROXY_ADDR"), fileCfg.Xdebug.Addr, "127.0.0.1:9003")
	cfg.Xdebug.IDEAddr = coalesce(os.Getenv("XDEBUG_PROXY_IDE_ADDR"), fileCfg.Xdebug.IDEAddr, "127.0.0.1:9004")
	cfg.Xdebug.AllowEval = envBool("XDEBUG_PROXY_ALLOW_EVAL", fileCfg.Xdebug.AllowEval)
	allowControl := envBool("XDEBUG_PROXY_ALLOW_CONTROL", fileCfg.Xdebug.AllowControl == nil || *fileCfg.Xdebug.AllowControl)
	cfg.Xdebug.AllowControl = &allowControl
	cfg.Xdebug.Mode = coalesce(os.Getenv("XDEBUG_PROXY_MODE"), fileCfg.Xdebug.Mode, "auto")
	if m := cfg.Xdebug.Mode; m != "proxy" && m != "auto" && m != "standalone" {
		slog.Warn("xdebug.mode must be proxy, auto or standalone, using auto", "value", m)
		cfg.Xdebug.Mode = "auto"
	}
	cfg.Xdebug.PauseOnFirstLine = envBool("XDEBUG_PROXY_PAUSE_ON_FIRST_LINE", fileCfg.Xdebug.PauseOnFirstLine)
	cfg.Xdebug.IdleTimeout = coalesce(os.Getenv("XDEBUG_PROXY_IDLE_TIMEOUT"), fileCfg.Xdebug.IdleTimeout, "10m")
	cfg.Xdebug.IdleTimeoutDur = parseIdleTimeout(cfg.Xdebug.IdleTimeout)

	// Auth.
	cfg.Auth.Enabled = fileCfg.Auth.Enabled || os.Getenv("AUTH_ENABLED") == "true"
	cfg.Auth.Provider = coalesce(os.Getenv("AUTH_PROVIDER"), fileCfg.Auth.Provider, "oidc")
	cfg.Auth.ProviderURL = coalesce(os.Getenv("AUTH_PROVIDER_URL"), fileCfg.Auth.ProviderURL)
	cfg.Auth.ClientID = coalesce(os.Getenv("AUTH_CLIENT_ID"), fileCfg.Auth.ClientID)
	cfg.Auth.ClientSecret = coalesce(os.Getenv("AUTH_CLIENT_SECRET"), fileCfg.Auth.ClientSecret)
	cfg.Auth.CallbackURL = coalesce(os.Getenv("AUTH_CALLBACK_URL"), fileCfg.Auth.CallbackURL)
	cfg.Auth.Scopes = coalesce(os.Getenv("AUTH_SCOPES"), fileCfg.Auth.Scopes, auth.DefaultScopes(cfg.Auth.Provider))
	cfg.Auth.JWTSecret = coalesce(os.Getenv("AUTH_JWT_SECRET"), fileCfg.Auth.JWTSecret)
	cfg.Auth.AllowedEmails = envList("AUTH_ALLOWED_EMAILS", fileCfg.Auth.AllowedEmails)
	cfg.Auth.AllowedDomains = envList("AUTH_ALLOWED_DOMAINS", fileCfg.Auth.AllowedDomains)
	cfg.Auth.AdminEmails = envList("AUTH_ADMIN_EMAILS", fileCfg.Auth.AdminEmails)

	// UI list limits.
	cfg.UI.DefaultLimit = resolveLimit(0, fileCfg.UI.DefaultLimit, uiDefaultLimit, os.Getenv("UI_DEFAULT_LIMIT"))
	cfg.UI.MaxLimit = resolveLimit(5000, fileCfg.UI.MaxLimit, uiMaxLimit, os.Getenv("UI_MAX_LIMIT"))
	cfg.UI.DefaultWindow = coalesce(os.Getenv("UI_DEFAULT_WINDOW"), fileCfg.UI.DefaultWindow)
	cfg.Editor = resolveEditorConfig(fileCfg.Editor)

	cfg.Retention.MaxAge = coalesce(cfg.Retention.MaxAge, os.Getenv("RETENTION_MAX_AGE"), fileCfg.Retention.MaxAge)
	cfg.Retention.MaxAgeDur = parseRetentionAge(cfg.Retention.MaxAge)
	cfg.Retention.MaxEvents = retentionCap("max_events", coalesce(retentionMaxEvents, os.Getenv("RETENTION_MAX_EVENTS")), fileCfg.Retention.MaxEvents)
	cfg.Retention.MaxSizeMB = retentionCap("max_size_mb", coalesce(retentionMaxSizeMB, os.Getenv("RETENTION_MAX_SIZE_MB")), fileCfg.Retention.MaxSizeMB)
	cfg.SMTPRelay = smtpRelayConfig(fileCfg.SMTPRelay)
	cfg.Broadcast = broadcastConfig(fileCfg.Broadcast)
	cfg.Sentry.SourceFetch = sourceFetchMode(coalesce(cfg.Sentry.SourceFetch, os.Getenv("SENTRY_SOURCE_FETCH"), fileCfg.Sentry.SourceFetch, "private"))

	cfg.OTLP.GRPCAddr = addrOrOff(coalesce(cfg.OTLP.GRPCAddr, os.Getenv("OTLP_GRPC_ADDR"), fileCfg.OTLP.GRPCAddr, ":4317"))
	cfg.OTLP.HTTPAddr = addrOrOff(coalesce(cfg.OTLP.HTTPAddr, os.Getenv("OTLP_HTTP_ADDR"), fileCfg.OTLP.HTTPAddr, ":4318"))

	// CORS origins.
	cfg.Server.CORSOrigins = corsOrigins(fileCfg.Server.CORSOrigins, os.Getenv("CORS_ORIGINS"))
	cfg.Server.AllowedHosts = fileCfg.Server.AllowedHosts
	if env := os.Getenv("ALLOWED_HOSTS"); env != "" {
		cfg.Server.AllowedHosts = strings.Split(env, ",")
	}

	// Modules: merge from file config, env override.
	cfg.Modules = fileCfg.Modules
	if env := os.Getenv("CLIENT_SUPPORTED_EVENTS"); env != "" {
		cfg.Modules = modulesFromCSV(env, fileCfg.Modules.Proxy)
	}

	// Webhooks from config file.
	cfg.Webhooks = fileCfg.Webhooks

	// Projects from config file.
	cfg.Projects = fileCfg.Projects

	// Mock rules from config file (read-only in the UI).
	cfg.Mocks = fileCfg.Mocks
	cfg.SMTPMocks = fileCfg.SMTPMocks
	cfg.MocksOpenAPI = fileCfg.MocksOpenAPI
	cfg.MocksOpenAPIFetch = netMode("mocks_openapi_fetch", coalesce(cfg.MocksOpenAPIFetch, os.Getenv("MOCKS_OPENAPI_FETCH"), fileCfg.MocksOpenAPIFetch, "any"))
	cfg.MocksProxyTo = netMode("mocks_proxy_to", coalesce(cfg.MocksProxyTo, os.Getenv("MOCKS_PROXY_TO"), fileCfg.MocksProxyTo, "any"))
	cfg.ProxyRules = fileCfg.ProxyRules
	cfg.HTTPReplay = netMode("http_replay", coalesce(cfg.HTTPReplay, os.Getenv("HTTP_REPLAY"), fileCfg.HTTPReplay, "any"))
	if envBool("PLUGINS_ENABLED", fileCfg.Plugins.Enabled == nil || *fileCfg.Plugins.Enabled) {
		cfg.Plugins.Dir = coalesce(os.Getenv("PLUGINS_DIR"), fileCfg.Plugins.Dir, dataDir("plugins", cfg.Database.DSN))
	}
	cfg.ProxyCADir = proxyCADir(coalesce(cfg.ProxyCADir, os.Getenv("PROXY_CA_DIR"), fileCfg.ProxyCADir), cfg.Database.DSN)

	// Model prices from config file.
	cfg.GenAI = fileCfg.GenAI

	cfg.MCPDebug = mcpDebugConfig(fileCfg.MCPDebug)

	cfg.MQTT = fileCfg.MQTT
	cfg.MQTT.Addr = addrOrOff(coalesce(os.Getenv("MQTT_ADDR"), fileCfg.MQTT.Addr, ":1883"))
	cfg.MQTT.Upstream = strings.TrimSpace(coalesce(os.Getenv("MQTT_UPSTREAM"), fileCfg.MQTT.Upstream))
	cfg.MQTT.TLSAddr = addrOrOff(coalesce(os.Getenv("MQTT_TLS_ADDR"), fileCfg.MQTT.TLSAddr, "off"))
	cfg.MQTT.UpstreamCA = coalesce(os.Getenv("MQTT_UPSTREAM_CA"), fileCfg.MQTT.UpstreamCA)
	cfg.MQTT.UpstreamInsecure = envBool("MQTT_UPSTREAM_INSECURE", fileCfg.MQTT.UpstreamInsecure)
	cfg.MQTT.Username = coalesce(os.Getenv("MQTT_USERNAME"), fileCfg.MQTT.Username)
	cfg.MQTT.Password = coalesce(os.Getenv("MQTT_PASSWORD"), fileCfg.MQTT.Password)
	cfg.MQTT.Project = coalesce(cfg.MQTT.Project, "default")
	cfg.MQTT.Publish = new(envBool("MQTT_PUBLISH", fileCfg.MQTT.Publish == nil || *fileCfg.MQTT.Publish))
	if cfg.MQTT.MaxMessages <= 0 {
		cfg.MQTT.MaxMessages = 1000
	}
	if cfg.MQTT.MaxSizeMB == nil {
		cfg.MQTT.MaxSizeMB = new(128)
	}

	// Set shortcuts.
	cfg.HTTPAddr = cfg.Server.Addr
	cfg.DatabaseDSN = cfg.Database.DSN
	cfg.SMTPAddr = cfg.TCP.SMTP.Addr
	cfg.MonologAddr = cfg.TCP.Monolog.Addr
	cfg.VarDumperAddr = cfg.TCP.VarDumper.Addr
	cfg.ProxyAddr = cfg.TCP.Proxy.Addr

	return cfg
}

// addrOrOff is a listen address, empty for "off".
func addrOrOff(v string) string {
	if v = strings.TrimSpace(v); strings.EqualFold(v, "off") {
		return ""
	}
	return v
}

// retentionCap reads retention.max_events and max_size_mb: v (flag or env)
// over the config file's value. Zero, a negative or a bad value is no cap (a
// bad one with a warning).
func retentionCap(name, v string, file int) int {
	if v == "" {
		return max(file, 0)
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		slog.Warn("retention."+name+" is not a whole number, no cap", "value", v)
		return 0
	}
	return n
}

// parseRetentionAge reads retention.max_age: a Go duration or whole days
// ("7d"). Empty, "0" or a bad value keep everything (a bad one with a warning).
func parseRetentionAge(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" || v == "0" {
		return 0
	}
	var d time.Duration
	var err error
	if days, ok := strings.CutSuffix(v, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(n) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(v)
	}
	if err != nil || d <= 0 {
		slog.Warn("retention.max_age is not a duration like 24h or 7d; keeping all events", "value", v)
		return 0
	}
	return d
}

// sourceFetchMode checks sentry.source_fetch; an unknown value is the safe
// default, private.
func sourceFetchMode(v string) string {
	switch m := strings.ToLower(strings.TrimSpace(v)); m {
	case "private", "any", "off":
		return m
	default:
		slog.Warn("sentry.source_fetch must be private, any or off; using private", "value", v)
		return "private"
	}
}

// netMode checks an any/public/off option (mocks_openapi_fetch,
// mocks_proxy_to); an unknown value is the safer public.
func netMode(option, v string) string {
	switch m := strings.ToLower(strings.TrimSpace(v)); m {
	case "any", "public", "off":
		return m
	default:
		slog.Warn(option+" must be any, public or off; using public", "value", v)
		return "public"
	}
}

// mcpDebugConfig fills the section from the environment and the defaults.
func mcpDebugConfig(c MCPDebugConfig) MCPDebugConfig {
	c.Forward = netMode("mcp_debug.forward", coalesce(os.Getenv("MCP_DEBUG_FORWARD"), c.Forward, "any"))
	c.Content = contentMode("mcp_debug.content", coalesce(os.Getenv("MCP_DEBUG_CONTENT"), c.Content, "keep"))
	if c.SlowMs <= 0 {
		c.SlowMs = 5000
	}
	if c.MaxCalls == nil {
		c.MaxCalls = new(20_000)
	}
	if c.MaxSizeMB == nil {
		c.MaxSizeMB = new(256)
	}
	if c.Trace == nil {
		c.Trace = new(true)
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("MCP_DEBUG_REPEAT"))); v != "" {
		c.Repeat = new(v == "on" || v == "true" || v == "1" || v == "yes") // in doubt off
	}
	if c.Repeat == nil {
		c.Repeat = new(true)
	}
	c.Servers = slices.Clone(c.Servers)
	for i := range c.Servers {
		s := &c.Servers[i]
		s.Content = contentMode("mcp_debug.servers."+s.Name+".content", coalesce(s.Content, c.Content))
	}
	return c
}

// contentMode reads keep or names; an unknown value is the safer names.
func contentMode(option, v string) string {
	switch m := strings.ToLower(strings.TrimSpace(v)); m {
	case "keep", "names":
		return m
	}
	slog.Warn(option+" must be keep or names; using names", "value", v)
	return "names"
}

// proxyCADir picks where the HTTP proxy keeps its CA; "" = memory only.
func proxyCADir(option, dsn string) string {
	switch {
	case strings.EqualFold(option, "memory"):
		return ""
	case option != "":
		return option
	}
	return dataDir("proxy-ca", dsn)
}

// dataDir is where the server keeps files of its own between runs; "" when
// there is no such place. A database file means the user keeps that directory
// (a Docker volume, say), so they go next to it.
func dataDir(name, dsn string) string {
	file, _, _ := strings.Cut(strings.TrimPrefix(dsn, "file:"), "?")
	if file != "" && !strings.Contains(dsn, ":memory:") && !strings.Contains(dsn, "mode=memory") {
		return filepath.Join(filepath.Dir(file), name)
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "buggregator", name)
}

// parseIdleTimeout reads xdebug.idle_timeout: a Go duration ("10m", "90s");
// "0" switches the guard off. A bad value keeps the default.
func parseIdleTimeout(v string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(v))
	switch {
	case strings.TrimSpace(v) == "0":
		return -1
	case err != nil:
		slog.Warn("xdebug.idle_timeout is not a duration, using 10m", "value", v)
		return 0
	case d <= 0:
		return -1
	}
	return d
}

// AllowControlOn reports whether the MCP control tools are on (default true).
func (c XdebugConfig) AllowControlOn() bool { return c.AllowControl == nil || *c.AllowControl }

// parseSize reads "123", "64KB", "100MB", "1GB" (1024-based, case does
// not matter, "B" and "iB" accepted).
func parseSize(v string) (int64, error) {
	v = strings.ToUpper(strings.TrimSpace(v))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(v, u.suffix) {
			v, mult = strings.TrimSpace(strings.TrimSuffix(v, u.suffix)), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/mult {
		return 0, fmt.Errorf("not a positive size: %q", v)
	}
	return n * mult, nil
}

// sizeOr parses a size setting, logging and using def when it is invalid.
func sizeOr(name, v string, def int64) int64 {
	n, err := parseSize(v)
	if err != nil {
		slog.Warn(name+" is not a valid size, using the default", "value", v, "default", def)
		return def
	}
	return n
}

// loadMCPConfig applies the MCP_* variables and defaults over the file's section.
func loadMCPConfig(file MCPConfig) MCPConfig {
	var c MCPConfig
	c.Enabled = file.Enabled
	if on := envBool("MCP_ENABLED", true); on == envBool("MCP_ENABLED", false) { // set
		c.Enabled = &on
	}
	c.Transport = coalesce(os.Getenv("MCP_TRANSPORT"), file.Transport, "socket")
	c.SocketPath = coalesce(os.Getenv("MCP_SOCKET_PATH"), file.SocketPath, "/tmp/buggregator-mcp.sock")
	c.Addr = coalesce(os.Getenv("MCP_ADDR"), file.Addr, ":8001")
	c.AuthToken = coalesce(os.Getenv("MCP_AUTH_TOKEN"), file.AuthToken)
	c.ReadOnly = envBool("MCP_READ_ONLY", file.ReadOnly)
	mockWrite := envBool("MCP_MOCK_WRITE", file.MockWriteOn())
	c.MockWrite = &mockWrite
	pluginWrite := envBool("MCP_PLUGIN_WRITE", file.PluginWriteOn())
	c.PluginWrite = &pluginWrite
	return c
}

// envBool returns the env var as a bool when it is set ("true"/"false"),
// otherwise def. Unlike "file || env", the env can also switch a setting off.
func envBool(name string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	}
	return def
}

// modulesFromCSV creates ModulesConfig from a comma-separated list of enabled types.
// Types not in the list are disabled. The proxy has no event type, so lists
// made before it had a switch do not name it: it also stays on with a type it
// feeds (http-dump, genai), unless fileProxy, the file's switch, is false.
func modulesFromCSV(csv string, fileProxy *bool) ModulesConfig {
	enabled := make(map[string]bool)
	for _, t := range strings.Split(csv, ",") {
		enabled[strings.TrimSpace(t)] = true
	}

	proxyOn := enabled["proxy"] ||
		(enabled["http-dump"] || enabled["genai"]) && (fileProxy == nil || *fileProxy)

	t, f := true, false
	return ModulesConfig{
		Sentry:    boolPtr(enabled["sentry"], t, f),
		Ray:       boolPtr(enabled["ray"], t, f),
		VarDump:   boolPtr(enabled["var-dump"], t, f),
		Inspector: boolPtr(enabled["inspector"], t, f),
		Monolog:   boolPtr(enabled["monolog"], t, f),
		SMTP:      boolPtr(enabled["smtp"], t, f),
		SMS:       boolPtr(enabled["sms"], t, f),
		CSP:       boolPtr(enabled["csp"], t, f),
		HTML:      boolPtr(enabled["html"], t, f),
		Broadcast: boolPtr(enabled["broadcast"], t, f),
		HttpDump:  boolPtr(enabled["http-dump"], t, f),
		Profiler:  boolPtr(enabled["profiler"], t, f),

		XdebugTrace: boolPtr(enabled["xdebug-trace"], t, f),
		GenAI:       boolPtr(enabled["genai"], t, f),
		MQTT:        boolPtr(enabled["mqtt"], t, f),
		MCPDebug:    boolPtr(enabled["mcp-debug"], t, f),
		Proxy:       boolPtr(proxyOn, t, f),
	}
}

func boolPtr(cond bool, yes, no bool) *bool {
	if cond {
		return &yes
	}
	return &no
}

// broadcastConfig fills the module from BROADCAST_UPSTREAM and
// BROADCAST_APPS ("key:secret,key2:secret2") over the file.
func broadcastConfig(file BroadcastConfig) BroadcastConfig {
	c := file
	c.Upstream = coalesce(os.Getenv("BROADCAST_UPSTREAM"), file.Upstream)
	if v := os.Getenv("BROADCAST_APPS"); v != "" {
		c.Apps = nil
		for _, kv := range strings.Split(v, ",") {
			k, sec, ok := strings.Cut(strings.TrimSpace(kv), ":")
			if !ok || strings.TrimSpace(k) == "" {
				slog.Warn("BROADCAST_APPS: want key:secret pairs, skipping one")
				continue
			}
			c.Apps = append(c.Apps, BroadcastAppConfig{Key: strings.TrimSpace(k), Secret: sec})
		}
	}
	return c
}

// smtpRelayConfig fills the relay from SMTP_RELAY_* env vars over the file.
// The password: SMTP_RELAY_PASSWORD, else the file named by
// SMTP_RELAY_PASSWORD_FILE or password_file, else the YAML value.
func smtpRelayConfig(file SMTPRelayConfig) SMTPRelayConfig {
	c := file
	c.Host = coalesce(os.Getenv("SMTP_RELAY_HOST"), file.Host)
	if v := strings.TrimSpace(os.Getenv("SMTP_RELAY_PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 65536 {
			c.Port = n
		} else {
			slog.Warn("SMTP_RELAY_PORT is not a port, using the default", "value", v)
		}
	}
	c.TLS = strings.ToLower(coalesce(os.Getenv("SMTP_RELAY_TLS"), file.TLS, "starttls"))
	switch c.TLS {
	case "starttls", "tls", "none":
	default:
		slog.Warn("smtp_relay.tls must be starttls, tls or none; using starttls", "value", c.TLS)
		c.TLS = "starttls"
	}
	c.Username = coalesce(os.Getenv("SMTP_RELAY_USERNAME"), file.Username)
	c.From = coalesce(os.Getenv("SMTP_RELAY_FROM"), file.From)
	if v := os.Getenv("SMTP_RELAY_ALLOWED_RECIPIENTS"); v != "" {
		c.AllowedRecipients = nil
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.AllowedRecipients = append(c.AllowedRecipients, p)
			}
		}
	}
	c.InsecureSkipVerify = envBool("SMTP_RELAY_INSECURE_SKIP_VERIFY", file.InsecureSkipVerify)
	c.PasswordFile = coalesce(os.Getenv("SMTP_RELAY_PASSWORD_FILE"), file.PasswordFile)
	if v := os.Getenv("SMTP_RELAY_PASSWORD"); v != "" {
		c.Password = v
	} else if c.PasswordFile != "" {
		b, err := os.ReadFile(c.PasswordFile)
		if err != nil {
			slog.Warn("smtp_relay: cannot read the password file", "file", c.PasswordFile, "err", err)
		} else {
			c.Password = strings.TrimRight(string(b), "\r\n")
		}
	}
	return c
}

func loadConfigFile(path string) Config {
	var cfg Config
	if path == "" {
		for _, name := range []string{"buggregator.yaml", "buggregator.yml"} {
			if _, err := os.Stat(name); err == nil {
				path = name
				break
			}
		}
	}
	if path == "" {
		return cfg
	}

	data, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("failed to read config file", "path", path, "err", err)
		return cfg
	}

	expanded := expandEnvVars(string(data))
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		slog.Warn("failed to parse config file", "path", path, "err", err)
		return cfg
	}

	slog.Info("loaded config file", "path", path)
	return cfg
}

var envVarPattern = regexp.MustCompile(`\$\{([^}:]+)(?::([^}]*))?\}`)

func expandEnvVars(input string) string {
	return envVarPattern.ReplaceAllStringFunc(input, func(match string) string {
		groups := envVarPattern.FindStringSubmatch(match)
		if len(groups) < 2 {
			return match
		}
		varName := strings.TrimSpace(groups[1])
		defaultVal := ""
		if len(groups) >= 3 {
			defaultVal = groups[2]
		}
		if val := os.Getenv(varName); val != "" {
			return val
		}
		return defaultVal
	})
}

// resolveLimit picks a list limit by priority: the first of values (flag, then
// env) that is a number >= 0, then the config file, then def. 0 is a real
// value (no limit); only an empty or unreadable value counts as "not set".
func resolveLimit(def int, file *int, values ...string) *int {
	for _, s := range values {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n >= 0 {
			return &n
		}
	}
	if file != nil && *file >= 0 {
		n := *file
		return &n
	}
	return &def
}

func coalesce(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c Config) String() string {
	return fmt.Sprintf("http=%s db=%s smtp=%s monolog=%s vardumper=%s proxy=%s modules=%v",
		c.Server.Addr, c.Database.DSN, c.TCP.SMTP.Addr, c.TCP.Monolog.Addr, c.TCP.VarDumper.Addr,
		c.TCP.Proxy.Addr, c.Modules.EnabledTypes())
}
