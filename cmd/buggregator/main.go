package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"time"

	"github.com/buggregator/server/v2/internal/app"
	"github.com/buggregator/server/v2/internal/localca"
	mcpserver "github.com/buggregator/server/v2/internal/mcp"
	"github.com/buggregator/server/v2/internal/mcpcli"
	"github.com/buggregator/server/v2/internal/mcptap"
	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/runas"
	"github.com/buggregator/server/v2/internal/selfupdate"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/broadcast"
	"github.com/buggregator/server/v2/modules/csp"
	"github.com/buggregator/server/v2/modules/explain"
	"github.com/buggregator/server/v2/modules/genai"
	"github.com/buggregator/server/v2/modules/html"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/inspector"
	"github.com/buggregator/server/v2/modules/luaplugins"
	"github.com/buggregator/server/v2/modules/mcpdebug"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/mqtt"
	"github.com/buggregator/server/v2/modules/profiler"
	"github.com/buggregator/server/v2/modules/proxy"
	"github.com/buggregator/server/v2/modules/ray"
	"github.com/buggregator/server/v2/modules/sentry"
	"github.com/buggregator/server/v2/modules/sms"
	smtpmod "github.com/buggregator/server/v2/modules/smtp"
	"github.com/buggregator/server/v2/modules/vardumper"
	"github.com/buggregator/server/v2/modules/webhooks"
	"github.com/buggregator/server/v2/modules/xdebug"
	"github.com/buggregator/server/v2/modules/xdebugtrace"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	// --version prints the version and exits; self-update probes a new
	// binary with it.
	if len(os.Args) == 2 && (os.Args[1] == "--version" || os.Args[1] == "-version" || os.Args[1] == "version") {
		fmt.Println(version)
		return
	}

	// "buggregator mcp attach", "detach", "repeat"; any other word is an error.
	if len(os.Args) > 2 && os.Args[1] == "mcp" {
		os.Exit(mcpcli.Command(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, version))
	}

	// MCP proxy subcommand: "buggregator mcp" bridges stdio to the running instance.
	if len(os.Args) == 2 && os.Args[1] == "mcp" {
		socketPath := os.Getenv("MCP_SOCKET_PATH")
		if socketPath == "" {
			socketPath = "/tmp/buggregator-mcp.sock"
		}
		if err := mcpserver.RunProxy(socketPath); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// "buggregator mcp-tap -- <command>": an MCP server that is a program, with
	// its talk shown in a running Buggregator.
	if len(os.Args) > 1 && os.Args[1] == "mcp-tap" {
		os.Exit(mcptap.Command(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, version))
	}

	// "buggregator proxy trust": save the running server's proxy CA and say
	// how to trust it.
	if len(os.Args) > 1 && os.Args[1] == "proxy" {
		os.Exit(proxyCommand(os.Args[2:], os.Stdout, os.Stderr))
	}

	// "buggregator healthcheck": is the running server able to store events?
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthCommand(os.Args[2:], os.Stdout, os.Stderr))
	}

	// A helper process that runs Lua plugins.
	if len(os.Args) == 2 && os.Args[1] == luaplugins.WorkerArg {
		if err := luaplugins.RunWorker(os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}

	// The helper process of runas.Drop.
	if runas.Probe(os.Args, os.Stdin, os.Stdout) {
		return
	}

	// After a self-update, Boot keeps the start-up log and Exit rolls back.
	logOut := selfupdate.Boot(version)
	slog.SetDefault(slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: slog.LevelInfo})))

	// Exit only here, after run's defers: os.Exit skips them.
	if !run() {
		selfupdate.Exit(1)
	}

	// A self-update swapped the binary: everything above is closed, run the
	// new one in place of this process.
	if selfupdate.Restarting() {
		selfupdate.Reexec()
	}
}

// run starts the server and returns on shutdown; its defers close the
// database and helpers before a self-update re-exec or an exit. False: the
// server could not start, the reason is logged.
func run() bool {

	cfg := app.LoadConfig()
	cfg.Version = version

	if limit, source := app.ApplyMemoryLimit(); limit > 0 {
		slog.Info("go memory limit", "mib", limit>>20, "source", source)
	}

	// Before anything is opened or created, so new files belong to that user.
	runas.Drop(serverFiles(cfg))

	db, err := storage.OpenPooled(cfg.DatabaseDSN, cfg.Database.MaxOpenConns)
	if err != nil {
		slog.Error("failed to open database", "err", err)
		return false
	}
	defer db.Close()
	checkCtx, cancelCheck := context.WithTimeout(context.Background(), 5*time.Second)
	if err := storage.CheckWritable(checkCtx, db); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		slog.Error("EVENTS ARE NOT STORED", "err", err, "db", cfg.DatabaseDSN)
	}
	cancelCheck()

	// Create metrics collector if enabled.
	var collector *metrics.Collector
	if cfg.Metrics.Enabled {
		collector = metrics.NewCollector()
		slog.Info("prometheus metrics enabled")
	}

	store := storage.NewSQLiteStore(db)
	attachments := storage.NewAttachmentStore(cfg.Storage.Mode, cfg.Storage.Path)
	hub := ws.NewHub()
	registry := module.NewRegistry()
	enabled := cfg.Modules

	// TCP modules.
	monologMod := monolog.New(cfg.MonologAddr)
	smtpMod := smtpmod.New(cfg.SMTPAddr, attachments, db)
	smtpMod.SetRules(smtpMockRules(cfg.SMTPMocks))
	smtpMod.SetMCPRuleWrite(cfg.MCP.MockWriteOn())
	smtpMod.SetRelay(smtpmod.RelayConfig{
		Host:               cfg.SMTPRelay.Host,
		Port:               cfg.SMTPRelay.Port,
		TLS:                cfg.SMTPRelay.TLS,
		Username:           cfg.SMTPRelay.Username,
		Password:           cfg.SMTPRelay.Password,
		From:               cfg.SMTPRelay.From,
		AllowedRecipients:  cfg.SMTPRelay.AllowedRecipients,
		InsecureSkipVerify: cfg.SMTPRelay.InsecureSkipVerify,
		AuthOn:             cfg.Auth.Enabled,
	})
	vardumperMod := vardumper.New(cfg.VarDumperAddr)
	proxyMod := proxy.New(cfg.ProxyAddr)
	ca := localca.New(cfg.ProxyCADir) // of the proxy and of MQTT over TLS
	proxyMod.SetCA(ca)

	// Start VarDumper PHP parser (only if enabled).
	//
	// VarDumper bundles a standalone PHP runtime via static-php's micro.sfx,
	// which has no Windows build. The embedded binary on Windows is a
	// placeholder stub, so the parser would crash immediately — skip start-up
	// entirely there and let the rest of the server run. TCPServers() returns
	// nil when the parser isn't running, so the :9912 listener is also skipped.
	if enabled.IsEnabled("var-dump") {
		if runtime.GOOS == "windows" {
			slog.Warn("VarDumper module is not supported on Windows; module disabled")
		} else {
			if err := vardumperMod.StartPHP(); err != nil {
				slog.Error("failed to start VarDumper PHP parser", "err", err)
				return false
			}
			defer vardumperMod.StopPHP()
		}
	}

	// Register enabled modules.
	// LLM inspector: model calls that pass the HTTP proxy or arrive as gen_ai
	// spans.
	var genaiMod *genai.Module
	if enabled.IsEnabled("genai") {
		genaiMod = genai.New(genaiPrices(cfg.GenAI.Prices))
		genaiMod.WatchProxy(proxyMod)
		registry.Register(genaiMod)
	}
	if enabled.IsEnabled("sentry") {
		sentryMod := sentry.New()
		if genaiMod != nil {
			genaiMod.WatchSpans(sentryMod)
		}
		sentryMod.SetSourceFetch(cfg.Sentry.SourceFetch)
		sentryMod.SetProfiles(enabled.IsEnabled("profiler"))
		sentryMod.SetOTLPGRPC(cfg.OTLP.GRPCAddr)
		registry.Register(sentryMod)
		store.OnChange(sentryMod.EventChanged, "sentry", "monolog")
	}
	if enabled.IsEnabled("ray") {
		registry.Register(ray.New())
	}
	if enabled.IsEnabled("inspector") {
		registry.Register(inspector.New())
	}
	if enabled.IsEnabled("profiler") {
		registry.Register(profiler.New())
	}
	if enabled.IsEnabled("xdebug-trace") {
		// Trace files live on disk either way: under storage.path in
		// filesystem mode, in a temp dir removed at exit in memory mode.
		// The module is optional: without a dir it stays off, the rest runs.
		traceDir := filepath.Join(cfg.Storage.Path, "xdebug-traces")
		if cfg.Storage.Mode != "filesystem" {
			tmp, err := xdebugtrace.TempDir("")
			if err != nil {
				slog.Error("xdebug-trace: cannot create temp dir; module disabled", "err", err)
				traceDir = ""
				cfg.Modules.Disable("xdebug-trace") // keep it out of the UI menu
			} else {
				defer os.RemoveAll(tmp)
				traceDir = tmp
			}
		}
		if traceDir != "" {
			registry.Register(xdebugtrace.New(traceDir, xdebugtrace.Limits{
				MaxUpload: cfg.XdebugTrace.MaxUploadBytes,
				MaxSize:   cfg.XdebugTrace.MaxSizeBytes,
				Keep:      cfg.XdebugTrace.Keep,
			}))
		}
	}
	if enabled.IsEnabled("monolog") {
		registry.Register(monologMod)
	}
	if enabled.IsEnabled("smtp") {
		registry.Register(smtpMod)
	}
	if enabled.IsEnabled("var-dump") {
		registry.Register(vardumperMod)
	}
	if enabled.IsEnabled("sms") {
		registry.Register(sms.New())
	}
	if enabled.IsEnabled("csp") {
		registry.Register(csp.New())
	}
	if enabled.IsEnabled("html") {
		registry.Register(html.New())
	}
	if enabled.IsEnabled("broadcast") {
		registry.Register(broadcast.New(broadcast.Config{Upstream: cfg.Broadcast.Upstream, Secrets: cfg.Broadcast.Secrets()}))
	}
	// Xdebug proxy — off by default; forwards DBGp to the IDE, adds read-only
	// MCP tools and the /api/xdebug routes + "xdebug" WebSocket channel for the UI.
	if cfg.Xdebug.Enabled {
		xdebugMod := xdebug.New(xdebug.Config{
			Addr:      cfg.Xdebug.Addr,
			IDEAddr:   cfg.Xdebug.IDEAddr,
			AllowEval: cfg.Xdebug.AllowEval,

			AllowControl: cfg.Xdebug.AllowControlOn(),

			Mode:             cfg.Xdebug.Mode,
			PauseOnFirstLine: cfg.Xdebug.PauseOnFirstLine,
			IdleTimeout:      cfg.Xdebug.IdleTimeoutDur,
		})
		xdebugMod.SetBroadcaster(hub)
		hub.AddServerChannel(xdebug.Channel)
		registry.Register(xdebugMod)
	}
	// MCP debugger: agents reach their MCP servers through /mcp/{name}.
	var mcpDebugMod *mcpdebug.Module
	if enabled.IsEnabled("mcp-debug") {
		mcpDebugMod = mcpdebug.New(mcpDebugConfig(cfg.MCPDebug, cfg.Auth.Enabled))
		defer mcpDebugMod.Close()
		if genaiMod != nil {
			mcpDebugMod.WatchModels(genaiMod)
		}
		registry.Register(mcpDebugMod)
	}
	// MQTT: apps reach their broker through us, or we are the broker.
	if enabled.IsEnabled("mqtt") {
		mqttMod := mqtt.New(mqtt.Config{Addr: cfg.MQTT.Addr, Upstream: cfg.MQTT.Upstream, Username: cfg.MQTT.Username, Password: cfg.MQTT.Password, Publish: *cfg.MQTT.Publish,
			Project: cfg.MQTT.Project, MaxMessages: cfg.MQTT.MaxMessages, MaxSizeMB: *cfg.MQTT.MaxSizeMB,
			TLSAddr: cfg.MQTT.TLSAddr, CA: ca, ServeCA: !enabled.IsEnabled("proxy"), UpstreamCA: cfg.MQTT.UpstreamCA, UpstreamInsecure: cfg.MQTT.UpstreamInsecure})
		defer mqttMod.Close()
		registry.Register(mqttMod)
	}
	// Explain this error: a Sentry error to a harnsy project's agents over
	// h2a, their answers on the event's channel. Off without url + token.
	if cfg.Explain.On() {
		explainMod := explain.New(explain.Config{
			URL: cfg.Explain.URL, Token: cfg.Explain.Token, To: cfg.Explain.To,
			MCP: explain.MCP{On: cfg.MCP.Listens(), ReadOnly: cfg.MCP.ReadOnly, Transport: cfg.MCP.Transport},
		})
		hub.AddServerChannel(explain.StatusChannel)
		registry.Register(explainMod)
		slog.Info("explain: h2a enabled", "to", cfg.Explain.To)
	}
	// HTTP proxy — stores events as http-dump with response data.
	if enabled.IsEnabled("proxy") {
		registry.Register(proxyMod)
	}

	// Register webhooks module if any webhooks are configured.
	if len(cfg.Webhooks) > 0 {
		whConfigs := make([]webhooks.WebhookConfig, len(cfg.Webhooks))
		for i, w := range cfg.Webhooks {
			retry := true
			if w.Retry != nil {
				retry = *w.Retry
			}
			verifySSL := false
			if w.VerifySSL != nil {
				verifySSL = *w.VerifySSL
			}
			whConfigs[i] = webhooks.WebhookConfig{
				Event:     w.Event,
				URL:       w.URL,
				Headers:   w.Headers,
				VerifySSL: verifySSL,
				Retry:     retry,
			}
		}
		webhooksMod := webhooks.New(whConfigs, collector)
		defer webhooksMod.Stop()
		registry.Register(webhooksMod)
		slog.Info("webhooks registered", "count", len(whConfigs))
	}

	var httpDumpMod *httpdumps.Module
	if enabled.IsEnabled("http-dump") {
		httpDumpMod = httpdumps.New(attachments, db)
		httpDumpMod.SetMockProxyTo(cfg.MocksProxyTo)
		httpDumpMod.SetMockRules(append(mockRules(cfg.Mocks), openAPIMockRules(cfg.MocksOpenAPI)...))
		httpDumpMod.SetMCPMockWrite(cfg.MCP.MockWriteOn())
		httpDumpMod.SetOpenAPIFetch(cfg.MocksOpenAPIFetch)
		httpDumpMod.SetReplayTo(cfg.HTTPReplay)
		httpDumpMod.SetProxyRules(proxyRules(cfg.ProxyRules))
		proxyMod.SetInterceptor(httpDumpMod.ProxyInterceptor())
	}
	// Lua plugins: cards from JSON no built-in module took, before the
	// catch-all, which keeps what they fail on.
	var dump module.HTTPIngestionHandler
	if httpDumpMod != nil {
		dump = httpDumpMod.HTTPHandler()
	}
	pluginsMod := luaplugins.New(cfg.Plugins.Dir, dump)
	pluginsMod.SetMCPWrite(cfg.MCP.PluginWriteOn())
	pluginsMod.SetAddress(cfg.HTTPAddr, cfg.ListenPorts())
	pluginsMod.SetContainer(selfupdate.InContainer())
	defer pluginsMod.Close()
	if mcpDebugMod != nil {
		own := slices.Collect(maps.Values(cfg.ListenPorts()))
		mcpDebugMod.SetOwnPort(func(port int) bool { return slices.Contains(own, port) || pluginsMod.Listens(port) })
	}
	registry.Register(pluginsMod)
	if httpDumpMod != nil {
		registry.Register(httpDumpMod) // catch-all, must be last
	}

	// Modules that send notices of their own (module.Broadcasting) get the hub.
	registry.WireBroadcaster(hub)

	// Events removed by delete or clear-all take their files and module data
	// with them.
	// Index each event's filterable values (machine, environment, tags…)
	// with it, for feed filters.
	store.SetFacetFunc(registry.Previews().Facets)
	// Index the text full-text search finds events by (Monolog lines, mails, SMS…).
	store.SetSearchFunc(registry.Previews().SearchText)

	store.OnDelete(func(uuids []string) {
		for _, u := range uuids {
			attachments.DeleteByEvent(u)
		}
		registry.NotifyEventsDeleted(uuids)
	})

	application := app.New(cfg, db, registry, hub, store, attachments, collector)
	return application.Run()
}

// mcpDebugConfig converts the mcp_debug section of buggregator.yaml.
func mcpDebugConfig(c app.MCPDebugConfig, signIn bool) mcpdebug.Config {
	out := mcpdebug.Config{Forward: c.Forward, Names: c.Content == "names", SlowMs: c.SlowMs, MaxCalls: *c.MaxCalls, MaxSizeMB: *c.MaxSizeMB, NoTrace: !*c.Trace, NoRepeat: !*c.Repeat, SignIn: signIn}
	for _, s := range c.Servers {
		out.Servers = append(out.Servers, mcpdebug.ServerConfig{Name: s.Name, URL: s.URL, Project: s.Project, Names: s.Content == "names"})
	}
	return out
}

// genaiPrices converts the genai.prices section of buggregator.yaml.
func genaiPrices(defs []app.GenAIPriceDef) []genai.Price {
	prices := make([]genai.Price, 0, len(defs))
	for _, d := range defs {
		if d.Model == "" {
			slog.Warn("genai.prices: skipping an entry without a model")
			continue
		}
		prices = append(prices, genai.Price{
			Model: d.Model, Provider: d.Provider, Input: d.Input, Output: d.Output,
			CacheRead: d.CacheRead, CacheWrite: d.CacheWrite,
		})
	}
	return prices
}

// openAPIMockRules reads the specs of the mocks_openapi section. A spec that
// cannot be read is logged and skipped, so a bad file never stops the server.
func openAPIMockRules(defs []app.MockOpenAPIDef) []httpdumps.MockRule {
	var rules []httpdumps.MockRule
	for _, d := range defs {
		res, err := httpdumps.OpenAPIRulesFromFile(d.File, httpdumps.OpenAPIImport{Project: d.Project, Group: d.Group, BasePath: d.BasePath, Operations: d.Operations})
		if err != nil {
			slog.Warn("mock: skipping OpenAPI spec", "file", d.File, "err", err)
			continue
		}
		for _, sk := range res.Skipped {
			slog.Warn("mock: OpenAPI operation skipped", "file", d.File, "method", sk.Method, "path", sk.Path, "reason", sk.Reason)
		}
		slog.Info("mock: OpenAPI spec loaded", "file", d.File, "group", res.Group, "rules", len(res.Rules))
		rules = append(rules, res.Rules...)
	}
	return rules
}

// mockRules converts the mocks section of buggregator.yaml. A delay that is
// not a duration is logged and dropped; the rest is validated by the module.
// smtpMockRules turns the smtp_mocks section into SMTP mock rules. The
// short match form becomes conditions: from, to and subject equals (with *),
// header name → value (equals) or → {op: value}.
func smtpMockRules(defs []app.SMTPMockDef) []smtpmod.Rule {
	rules := make([]smtpmod.Rule, 0, len(defs))
	for _, d := range defs {
		r := smtpmod.Rule{
			Name: d.Name, Project: d.Project, Stage: d.Stage, Action: d.Action,
			Reply:   smtpmod.RuleReply{Code: d.Reply.Code, Enhanced: d.Reply.Enhanced, Message: d.Reply.Message},
			DelayMs: d.DelayMs, Probability: d.Probability,
		}
		for field, v := range map[string]string{smtpmod.FieldFrom: d.Match.From, smtpmod.FieldTo: d.Match.To, smtpmod.FieldSubject: d.Match.Subject} {
			if v != "" {
				r.Conditions = append(r.Conditions, smtpmod.RuleCondition{Field: field, Op: smtpmod.OpEquals, Value: v})
			}
		}
		for name, node := range d.Match.Header {
			var value string
			if node.Decode(&value) == nil {
				r.Conditions = append(r.Conditions, smtpmod.RuleCondition{Field: smtpmod.FieldHeader, Name: name, Op: smtpmod.OpEquals, Value: value})
				continue
			}
			var ops map[string]string
			if err := node.Decode(&ops); err != nil {
				slog.Warn("smtp_mocks: header condition is neither a value nor {op: value}, ignored", "rule", d.Name, "header", name)
				continue
			}
			for op, v := range ops {
				r.Conditions = append(r.Conditions, smtpmod.RuleCondition{Field: smtpmod.FieldHeader, Name: name, Op: op, Value: v})
			}
		}
		// Map order is random: keep the conditions in a stable order.
		sort.SliceStable(r.Conditions, func(i, j int) bool { return r.Conditions[i].String() < r.Conditions[j].String() })
		for _, c := range d.Conditions {
			r.Conditions = append(r.Conditions, smtpmod.RuleCondition{Field: c.Field, Name: c.Name, Op: c.Op, Value: c.Value})
		}
		if d.Delay != "" {
			if delay, err := time.ParseDuration(d.Delay); err == nil {
				r.DelayMs = int(delay / time.Millisecond)
			} else {
				slog.Warn("smtp_mocks: delay is not a duration, ignored", "rule", d.Name, "delay", d.Delay)
			}
		}
		rules = append(rules, r)
	}
	return rules
}

// proxyRules converts the proxy_rules section of buggregator.yaml.
func proxyRules(defs []app.ProxyRuleDef) []httpdumps.ProxyRule {
	ms := func(rule, field, v string) int {
		if v == "" {
			return 0
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			slog.Warn("proxy_rules: not a duration, ignored", "rule", rule, "field", field, "value", v)
			return 0
		}
		return int(d / time.Millisecond)
	}
	rules := make([]httpdumps.ProxyRule, 0, len(defs))
	for _, d := range defs {
		r := httpdumps.ProxyRule{
			Name: d.Name, Host: d.Host, Method: d.Method, Path: d.Path, Action: d.Action,
			Status: d.Status, Headers: d.Headers, Body: d.Body, Template: d.Template, Seed: d.Seed,
			DelayMs: ms(d.Name, "delay", d.Delay), JitterMs: ms(d.Name, "jitter", d.Jitter), Probability: 100,
		}
		if d.Probability != nil {
			r.Probability = *d.Probability
		}
		for _, c := range d.Conditions {
			r.Conditions = append(r.Conditions, httpdumps.MockCondition{In: c.In, Name: c.Name, Op: c.Op, Value: c.Value})
		}
		rules = append(rules, r)
	}
	return rules
}

func mockRules(defs []app.MockDef) []httpdumps.MockRule {
	rules := make([]httpdumps.MockRule, 0, len(defs))
	for _, d := range defs {
		r := httpdumps.MockRule{
			Name: d.Name, Method: d.Method, Path: d.Path, Status: d.Status,
			Headers: d.Headers, Body: d.Body, Project: d.Project,
			Template: d.Template, Seed: d.Seed, ProxyTo: d.ProxyTo,
		}
		for _, c := range d.Conditions {
			r.Conditions = append(r.Conditions, httpdumps.MockCondition{In: c.In, Name: c.Name, Op: c.Op, Value: c.Value})
		}
		if d.Delay != "" {
			if delay, err := time.ParseDuration(d.Delay); err == nil {
				r.DelayMs = int(delay / time.Millisecond)
			} else {
				slog.Warn("mock: delay is not a duration, ignored", "path", d.Path, "delay", d.Delay)
			}
		}
		rules = append(rules, r)
	}
	return rules
}
