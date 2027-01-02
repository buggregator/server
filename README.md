# Buggregator

[![Release](https://img.shields.io/github/v/release/buggregator/server)](https://github.com/buggregator/server/releases/latest)
[![CI](https://github.com/buggregator/server/actions/workflows/ci.yml/badge.svg)](https://github.com/buggregator/server/actions/workflows/ci.yml)
[![Docker pulls](https://img.shields.io/docker/pulls/butschster/buggregator.svg)](https://hub.docker.com/r/butschster/buggregator)
<a href="https://discord.gg/vDsCD3EKUB"><img src="https://img.shields.io/badge/discord-chat-magenta.svg" alt="Discord"></a>
[![Follow on X](https://img.shields.io/badge/follow-%40buggregator-black?logo=x)](https://x.com/buggregator)

**One binary. One command. Start debugging.**

```bash
curl -fsSL https://raw.githubusercontent.com/buggregator/server/master/scripts/install.sh | sh
```

Run `buggregator`, open http://127.0.0.1:8000, and see the errors, mail, HTTP calls, logs, dumps and LLM calls your app sends. No npm, no Node.js, no Docker, no account, nothing to configure. [Windows and Docker](#run-it-in-30-seconds)

**Your AI agent can install it.** Paste this to Claude Code, Cursor or Codex:

```
Use Buggregator to debug this: https://docs.buggregator.dev/agent-setup.md
```

It installs the binary, without `sudo`, and reads your app's mail or request in about a minute. No Docker, no PHP, no Node.js needed.

| | Buggregator | MCP Inspector with the Node.js it needs |
|---|---:|---:|
| What you install | one file | nvm, Node.js with npm, 121 npm packages |
| On disk | 60 MB | 563 MB |
| Memory at rest | 96 MB | 186 MB |

<sub>Buggregator 2.24.0, MCP Inspector 2.21.0, Node.js 26.15.1, Debian 13, x86-64, median of five runs, 1 January 2027. [How we measured](bench/npx/README.md)</sub>

## What you see

- **Errors and traces** from your Sentry SDK — exceptions, transactions, logs, metrics
- **Dumps** from Symfony VarDumper and Spatie Ray
- **Emails** from a fake SMTP server, with an API to wait for a message and pull links or codes in E2E tests
- **Logs** from Monolog
- **Profiles** from XHProf — call graph, flame chart, top functions
- **HTTP**: catch any request, proxy outgoing calls (with rules that fake answers, delays and broken connections, HTTPS included), send a captured request again, or answer with a **mock server** (rules or an OpenAPI spec)
- **Xdebug in the browser**: pause, step, read variables — with or without an IDE
- **LLM calls** to OpenAI, Anthropic, Gemini and Ollama: prompts, answers, tool calls, tokens, estimated cost
- **AI agents** read all of it over MCP

Mail, HTTP dumps, the proxy, mocks and MCP work with any language. Sentry errors, traces and logs are tested with the official SDKs for PHP, JavaScript (browser and Node.js), Python and Go.

## See it

![Buggregator in 30 seconds: events arrive, then an exception, an email, dumps and a profile are opened](.github/assets/demo.gif)

| Sentry | SMTP |
|---|---|
| ![A Sentry exception with its stack trace](.github/assets/sentry.webp) | ![An order confirmation email in the HTML preview](.github/assets/smtp.webp) |
| **VarDumper** | **Profiler** |
| ![VarDumper dumps: a boolean, a number, a string and an SQL query](.github/assets/dumps.webp) | ![A profiler call graph, slow functions in red](.github/assets/profiler.webp) |

<sub>Buggregator v2.10.0 with the demo data of [`scripts/demo`](scripts/demo/README.md).</sub>

## Run it in 30 seconds

**Binary** (Linux, macOS, Windows; x86-64 and ARM):

```bash
curl -fsSL https://raw.githubusercontent.com/buggregator/server/master/scripts/install.sh | sh
buggregator
```

Windows (PowerShell):

```powershell
irm https://raw.githubusercontent.com/buggregator/server/master/scripts/install.ps1 | iex
```

The script picks the file for your system, checks its checksum and installs it without `sudo`. On Linux and macOS it installs into `~/.local/bin`; if that folder is not on your `PATH`, the script says so — then run `~/.local/bin/buggregator`. On Windows it installs into `%LOCALAPPDATA%\Programs\buggregator` and prints the command to start it. By default the binary listens on all network interfaces; to keep it on your machine only, see [Listen only on this machine](https://docs.buggregator.dev/install.html).

**Docker:**

```bash
docker run --pull always \
  -p 127.0.0.1:8000:8000 \
  -p 127.0.0.1:1025:1025 \
  -p 127.0.0.1:9912:9912 \
  -p 127.0.0.1:9913:9913 \
  -p 127.0.0.1:4317:4317 \
  -p 127.0.0.1:4318:4318 \
  ghcr.io/buggregator/server:latest
```

Open http://127.0.0.1:8000. The UI stays empty until your app sends something.

Events live in memory and are gone after a restart. To keep them: `buggregator -db ./buggregator.db`.

The container serves as a non-root user (uid 10001). Volumes written by older images keep working: at the start it gives that user access to Buggregator's own files. Keep the database on a volume, `-v buggregator-data:/data -e DATABASE_DSN=/data/data.db`: with a database in the container's `/` (`DATABASE_DSN=data.db`) the server stays root, as before. To never have root in the container, add `--user 10001` (`runAsNonRoot` in Kubernetes) and make the volume writable for that user.

## Run it in Kubernetes

```bash
helm install buggregator oci://ghcr.io/buggregator/helm-chart/buggregator
```

One replica, with its SQLite database on a persistent volume that survives upgrades and `helm uninstall`. The pod runs as non-root with a read-only root filesystem and has startup, liveness and readiness probes. SSO for the UI, Ingress, Prometheus metrics with a ServiceMonitor and event retention are values. [Helm chart docs](https://docs.buggregator.dev/config/helm-chart.html)

## Point your app at it

Change addresses, not code. Laravel / Symfony `.env`:

```env
SENTRY_LARAVEL_DSN=http://sentry@127.0.0.1:8000/1
MAIL_HOST=127.0.0.1
MAIL_PORT=1025
VAR_DUMPER_SERVER=127.0.0.1:9912
LOG_SOCKET_URL=127.0.0.1:9913
RAY_HOST=ray@127.0.0.1
RAY_PORT=8000
PROFILER_ENDPOINT=http://profiler@127.0.0.1:8000
INSPECTOR_URL=http://inspector@127.0.0.1:8000
INSPECTOR_API_KEY=test
HTTP_DUMP_ENDPOINT=http://http-dump@127.0.0.1:8000
```

Inspector in Laravel needs one more step: without the `WebRequestMonitoring` middleware it sends commands and queue jobs, but no web requests. [How to add it](https://github.com/inspector-apm/inspector-laravel#attach-the-middleware)

Any other stack: send mail to SMTP `127.0.0.1:1025`, send a POST or PUT to `http://127.0.0.1:8000`, or any method to `http://http-dump@127.0.0.1:8000`, to see it as a dump, and put mock rules under `http://127.0.0.1:8000/mock/`.

Sentry from other languages — same DSN:

```js
// JavaScript, browser or Node.js
Sentry.init({ dsn: "http://sentry@127.0.0.1:8000/1", tracesSampleRate: 1.0, enableLogs: true });
// Browser page-load traces: also pass integrations: [Sentry.browserTracingIntegration()]
```

```python
# Python, sentry-sdk 3.x
import sentry_sdk
from sentry_sdk.integrations.logging import LoggingIntegration
sentry_sdk.init(dsn="http://sentry@127.0.0.1:8000/1", traces_sample_rate=1.0, integrations=[LoggingIntegration()])
# sentry-sdk 2.x (2.35 or newer): enable_logs=True instead of integrations=[...]
```

```go
// Go
sentry.Init(sentry.ClientOptions{Dsn: "http://sentry@127.0.0.1:8000/1", EnableTracing: true, TracesSampleRate: 1.0})
defer sentry.Flush(2 * time.Second) // short programs: send events before exit
```

More setups (Spiral, WordPress, Magento, Docker Compose, Kubernetes): [Getting started](https://docs.buggregator.dev/getting-started.html).

| Port | What listens |
|------|--------------|
| `8000` | Web UI, HTTP events (Sentry, Ray, Inspector, XHProf, HTTP dumps, SMS, Xdebug traces), mock server |
| `1025` | SMTP |
| `9912` | VarDumper (not on Windows) |
| `9913` | Monolog |
| `8080` | HTTP proxy |
| `1883` | MQTT (from the next release, not in 2.24.0): Buggregator is the broker, or passes everything on to yours with `MQTT_UPSTREAM`. Each client has a card in the feed, messages are no events |
| `4317` | OpenTelemetry (OTLP/gRPC) |
| `4318` | OpenTelemetry (OTLP/HTTP; port `8000` takes it too) |

## What it catches

| | Send from | Docs |
|---|---|---|
| Sentry: exceptions, traces, logs, metrics | Sentry SDK (DSN) | [Sentry](https://docs.buggregator.dev/config/sentry.html) |
| OpenTelemetry: traces, logs, metrics | OTel SDK or Collector (OTLP) | [OpenTelemetry](https://docs.buggregator.dev/config/opentelemetry.html) |
| Emails | any SMTP client | [SMTP](https://docs.buggregator.dev/config/smtp.html) |
| Dumps | Symfony VarDumper, Spatie Ray | [VarDumper](https://docs.buggregator.dev/config/var-dumper.html), [Ray](https://docs.buggregator.dev/config/ray.html) |
| Logs | Monolog (JSON over TCP) | [Monolog](https://docs.buggregator.dev/config/monolog.html) |
| Profiles | XHProf | [XHProf](https://docs.buggregator.dev/config/xhprof.html) |
| APM transactions | Inspector | [Inspector](https://docs.buggregator.dev/config/inspector.html) |
| Any HTTP request | curl, webhooks, your app | [HTTP dumps](https://docs.buggregator.dev/config/http-dumps.html) |
| Outgoing HTTP calls | HTTP proxy on `:8080` | [HTTP proxy](https://docs.buggregator.dev/config/http-proxy.html) |
| SMS | requests in the format of 42 SMS providers (Twilio, Vonage, Infobip…) | [SMS](https://docs.buggregator.dev/config/sms.html) |
| Xdebug function traces | `curl` upload of a trace file | [Xdebug traces](https://docs.buggregator.dev/config/xdebug-trace.html) |

And around it:

- **Mock server.** Requests to `/mock/...` get the response of the first matching rule: method + path → status, headers, body, delay. Rules from the UI, the API, `buggregator.yaml`, Go templates for dynamic bodies, or one rule per operation from an OpenAPI 3.x spec: the whole of it or the operations you pick. Stripe, OpenAI, PayPal, Twilio and other popular APIs are imported by name, from the spec the service publishes. [Docs](https://docs.buggregator.dev/config/mock-server.html)
- **LLM inspector.** Point your app at the HTTP proxy, or send `gen_ai` spans from a Sentry or OpenTelemetry SDK. Calls that continue each other are one chat: read the whole conversation once, with every call in its place. Each model call is kept with its messages, tool calls, tokens, time to first token and an estimated price. Nothing leaves your machine, and the API keys are masked in the stored requests of these calls and in every other request to a model provider's host.
- **MCP debugger (from the next release, not in 2.24.0).** Add your MCP server with `PUT /api/mcp/servers/<name>` `{"url": "…"}` or under `mcp_debug.servers` in `buggregator.yaml`, and give the agent `http://127.0.0.1:8000/mcp/<name>` instead of its address. Every call is kept with its arguments, answer, time, progress and error, and the talk itself is passed on byte for byte. A server of the old transport HTTP+SSE works the same: give its `/sse` address; only the address for messages it names is changed, so that they come through Buggregator too, and one at another origin is refused. A server that wants a sign-in through the browser works too: sign in from the agent as usual, once more for the new address. Buggregator answers as the sign-in server at `/mcp/<name>/_auth`, passes each step on to the real one and brings the browser back to the agent; codes, tokens and client secrets go through its memory only and are never stored or logged. In Docker publish the ports of Buggregator under their own numbers (`8080:8080`): it refuses to send a code to a port of its own, and cannot know one that has another number outside. It needs a server that lets agents register themselves; where it does not (GitHub), or with a client id of your own, give the agent a token as a header. Each sign-in is at `/api/mcp/servers/<name>/signins`, step by step, with the reason at the step that failed. For a server that is a program, put `buggregator mcp-tap --` before its command in the agent's settings, on the agent's machine: the talk goes on unchanged even with Buggregator off, and a program that did not start is shown with its stderr (`/api/mcp/servers/<name>/starts`). A run with a failed call and a program that did not start also have a card in the feed (event type `mcp`), one each, updated in place. A call you make yourself has none. With Claude Code one command does all of this for the servers of a folder: `buggregator mcp attach claude` in a terminal shows what it will change and asks first, `.mcp.json` stays as it is, and `buggregator mcp detach` puts your settings back. `buggregator mcp attach codex` does the same for Codex, in your `~/.codex/config.toml` and so for all folders: only the command or address of each server changes there, comments and order stay, and `detach` gives back the same file. `buggregator mcp attach cursor` is the same for Cursor and its `~/.cursor/mcp.json`, `attach vscode` for VS Code and the `mcp.json` of your default profile, `attach copilot` for GitHub Copilot and its `~/.copilot/mcp-config.json`, which VS Code reads too. `buggregator mcp attach` alone says which of these programs are on your machine. Read the calls over `/api/mcp/calls`, or let your agent do it with the tools `mcp_problems`, `mcp_calls`, `mcp_call`, `mcp_servers` and `mcp_wait`. What is wrong, from a program that did not start to an argument the model gets wrong, is listed at `/api/mcp/problems`, each with the calls or the start that prove it and with `sure: false` when it is a guess; hide one with `POST /api/mcp/problems/mute` `{"key": "…", "muted": true}`. `mcp_problems` gives an agent the same and says what is hidden. A test waits for the end of a call with `GET /api/mcp/wait?server=shop&tool=pay_order&state=failed`. What the server sent to Buggregator during a call (errors, requests, logs) is at `/api/mcp/calls/{id}/inside`: over HTTP each call carries a trace id for that in the headers `traceparent` and `sentry-trace` (`mcp_debug.trace: false` switches ours off). When the requests of Claude Code to its model go through the HTTP proxy too, its calls are grouped by your question, and `/api/mcp/runs/{id}/timeline` shows which answer of the model asked for each call; a tie that is not certain is marked as a guess. To see what a server offers without an agent, `POST /api/mcp/refresh` `{"server": "<id>"}`: Buggregator asks the server itself, and `/api/mcp/servers/<id>/tools` (`/resources`, `/prompts`) has each entry with its schema, size and use. To call a tool without an agent, `POST /api/mcp/call` `{"server": "<id>", "tool": "…", "arguments": {…}}`; to make a caught call again, as it was or with other arguments, `POST /api/mcp/repeat` `{"call_id": "<id>"}`. In a terminal it is `buggregator mcp repeat <server> <tool>`, also for a server that is a program: it is started there, with the command from your settings of Claude Code. A tool that may destroy something, or does not say, needs `"confirm": true`; a call is sent once, can be stopped, and a question of the server to a person can be answered (`/api/mcp/repeat/stop`, `/reply`). Such calls are marked and never counted as the agent's; `mcp_debug.repeat: off` (`MCP_DEBUG_REPEAT=off`) closes both. To see what your agent does when a server fails, spoil its answers with a rule: `POST /api/mcp/rules` `{"server": "shop", "tool": "export_orders", "action": "cut"}`. `delay` holds the call back (`delay_ms`), `error` answers with your `text`, `cut` leaves the first half of the answer, `drop` breaks the connection, `hide` makes the tool disappear; without `tool` a rule is for every call to the server. `PUT /api/mcp/rules/<id>` `{"enabled": false}` switches it off. A call a rule touched says so in `changed` and is no problem of the server. Rules work for servers over HTTP and for programs behind `mcp-tap`, where a change acts at once, without a restart; `drop` stops the program, as if it had fallen over. They do not work over the old HTTP+SSE. To work on an agent while its server is off, make a mock of it: `POST /api/mcp/mocks` `{"from_server": "shop"}` takes the tools Buggregator has seen and the answers it has caught, by their arguments, and the agent gets `http://127.0.0.1:8000/mcp/mock/shop` as the address. What is `***` in a stored call is `***` in the mock too; the descriptions and schemas of the tools are as the server sent them, only without the keys your agent signs in with. Change tools, answers, errors and delays with `PUT /api/mcp/mocks/shop`, or write a mock by hand there; it is still there after a restart if your database is a file. Arguments nobody has an answer for get an error that says so. A call to a mock has `changed.what: mock` and the server `mock/shop`, so nobody takes it for a real one. What changed in a server's tools since the last time they were different, field by field, is at `/api/mcp/servers/<id>/compare`, the versions seen, up to 20, at `/versions`. The newest 20,000 calls are kept, up to 256 MB (`max_calls`, `max_size_mb`). An MCP server without a key of its own can be reached by whoever reaches Buggregator.
- **MQTT (from the next release, not in 2.24.0).** Point your app at port `1883` of Buggregator: it is an MQTT broker itself, you need no other. To keep your own broker, start Buggregator with `MQTT_UPSTREAM=mosquitto:1883`: every packet is passed on to it as it came, the app's own login too. Either way you see who connected, subscribed and published what, what was refused, and why a connection broke. Passwords are not stored. Read the talks over `/api/mqtt/clients`, the messages by topic over `/api/mqtt/topics`; `/api/mqtt/status` says which way it is and whether your broker answers. Kept are 1,000 messages of each topic, and 128 MB of all messages and packets together (`mqtt.max_messages`, `mqtt.max_size_mb`); the oldest go first. MQTT 3.1, 3.1.1 and 5.0.
  - Over TLS: `MQTT_TLS_ADDR=:8883` opens a second port for apps. They must trust the CA certificate of Buggregator, the same as for the HTTP proxy: `curl http://127.0.0.1:8000/api/proxy/ca.crt`. The certificate fits any name the app asks for; an app that connects to an IP address must use `127.0.0.1` or the address the server itself has (in Docker, use a name). Your own broker behind TLS is `MQTT_UPSTREAM=mqtts://broker:8883`, trusted as your system does; for a home-made certificate set `MQTT_UPSTREAM_CA=/path/ca.crt`, or `MQTT_UPSTREAM_INSECURE=true` to take any. Signing in with a client certificate does not work through Buggregator.
  - A page in a browser connects over WebSocket to `ws://127.0.0.1:8000/mqtt`, on the main port. A page on this machine (`http://localhost:3000`) may; for any other add its origin to `CORS_ORIGINS`, a foreign page is refused. It signs in to the broker, not to Buggregator: behind `AUTH_ENABLED` the path stays open, as port `1883` does. A broker that speaks WebSocket itself is reached with `MQTT_UPSTREAM=ws://broker:9001/mqtt` or `wss://`.
  - Send a message yourself with `POST /api/mqtt/publish` and `{"topic": "shop/orders", "text": "{}", "qos": 1, "retain": false}`: the answer says what the broker said and who got it. `POST /api/mqtt/publish/clear` with `{"topic": "shop/orders"}` clears the retained message of a topic. Such messages are kept like all others and marked as sent by Buggregator (`source: "page"`). To a broker behind Buggregator it signs in with `MQTT_USERNAME` and `MQTT_PASSWORD`. `MQTT_PUBLISH=false` turns sending off.
  - Pin numbers from messages to a board of charts with `POST /api/mqtt/charts` and `{"topic": "greenhouse/+/climate", "field": "temperature"}`: a line for each topic, `on` and `off` as steps. Messages a second and the delay of the broker are there from the start. `GET /api/mqtt/charts/data?range=5m` gives the points, up to an hour back; they are kept apart from the messages, and the board comes back after a restart when the database is a file.
  - What is wrong is listed at `GET /api/mqtt/problems`: refusals, an app that connects and breaks again and again, two clients with one name, an app that vanished, messages nobody had subscribed to (often a typo in the topic), no acknowledgement within 5 seconds. Each has the message or the connection that proves it. Hide one, or a whole kind, with `POST /api/mqtt/problems/mute` `{"key": "nobody", "muted": true}`. `GET /api/mqtt/topics/<id>` says who listens to a topic, `GET /api/mqtt/topics?order=loud` which are the loudest. Only clients connected through Buggregator are seen.
  - A test waits for a message with `GET /api/mqtt/wait?topic=shop/orders/created&contains=1042&timeout=5s` and gets it with its JSON parsed, or 408. Send first, then ask: messages of the last 5 seconds count, older ones only with `since`. In a URL write `%2B` for `+` and `%23` for `#`. Your agent has the tools `mqtt_problems`, `mqtt_messages`, `mqtt_topics`, `mqtt_connections` and `mqtt_wait`.
  - The port is open to your network like the others, and the built-in broker asks for no login. Set `MQTT_USERNAME` and `MQTT_PASSWORD` to ask for one, `MQTT_ADDR=127.0.0.1:1883` for this machine only, `MQTT_ADDR=off` for no port. Both hold for WebSocket too, and with no port `1883` there is none for TLS.
  - **Lost at a restart of Buggregator:** the built-in broker keeps its state in memory. Retained messages, subscriptions and sessions of apps, messages waiting for an app that is away, and unfinished QoS 1 and 2 deliveries are gone; apps connect and subscribe again. What was recorded stays, if your database is a file.
  - It is a broker for development, with limits: a packet of 1 MB, 10,000 retained messages (64 MB), a session kept for a day, 8 MB of QoS 1 and 2 messages waiting for one app. Wills with a delay wait in 16 MB, 256 KB for one app; one there is no room for is sent at once. An app that reads too slowly misses messages, and the log says so.
- **Email testing API.** `GET /api/smtp/messages/wait` holds the request until the email your test expects arrives; `/links` and `/codes` pull the confirmation link or the one-time code out of it. [Docs](https://docs.buggregator.dev/config/smtp.html)
- **Testing API for every event.** `GET /api/events/wait` holds the request until the SMS, webhook or log line your test expects arrives; `GET /api/assert/no-errors` tells whether the app reported errors meanwhile. Clients: [TypeScript](sdk/js) for Playwright (`npm i -D @buggregator/testing`), [PHP](sdk/php) for PHPUnit and Pest, [Go](testing/bgtest).
- **Xdebug without an IDE (off by default).** Buggregator sits between Xdebug and your IDE. With no IDE attached, a script pauses at `xdebug_break()` or a saved breakpoint, and you continue or step from the browser. [Docs](https://docs.buggregator.dev/config/xdebug.html)
- **Projects.** One instance for several apps: each event goes to the project named in its DSN, header or SMTP username. [Docs](https://docs.buggregator.dev/config/projects.html)
- **Webhooks, SSO, Prometheus metrics** for shared or CI setups. [Webhooks](https://docs.buggregator.dev/config/webhooks.html) · [SSO](https://docs.buggregator.dev/config/sso.html) · [Metrics](https://docs.buggregator.dev/config/metrics.html)

## For AI agents (MCP)

Buggregator has a built-in MCP server. Claude Code, Cursor or any MCP client can list events, read a Sentry error with its stack trace, read dumps and profiles, wait for a mail and take its link or code, see everything that happened around one failed request, find the slow calls in an Xdebug trace, tell why an MQTT message did not arrive or a call to another MCP server failed (both from the next release, not in 2.24.0), see what an LLM agent sent and what it cost, create mock and proxy rules, and send a captured HTTP request again. With the Xdebug proxy on, the agent can also set breakpoints and step through PHP code.

It is on from the start, at the address of the web UI:

```bash
claude mcp add --transport http buggregator http://localhost:8000/mcp
```

Claude Code loads the tools with its next session.

72 tools by default; 84 with the Xdebug proxy, 85 with `allow_eval`. `MCP_READ_ONLY=true` lets agents only read, `MCP_ENABLED=false` turns MCP off. Setup for other clients: [MCP](https://docs.buggregator.dev/config/mcp.html). To have an agent install it, paste: `Use Buggregator to debug this: https://docs.buggregator.dev/agent-setup.md`. No Docker, no PHP, no Node.js needed.

## Configuration

Nothing to configure to start. Every setting is a flag, an environment variable or a line in `buggregator.yaml` (flags win over variables, variables over the file). Annotated example: [`buggregator.yaml.example`](buggregator.yaml.example). All options: [Server configuration](https://docs.buggregator.dev/config/server.html).

Configure the UI's Code editor and Custom file path mapping with:

```bash
EDITOR_NAME=phpstorm
EDITOR_HOST=/var/www/html
EDITOR_LOCAL=/Users/me/projects/app
```

Use an editor key such as `phpstorm`, `vscode`, `cursor`, or `subl`.
Both paths are required to enable mapping: the host (server/container) prefix is
replaced with the local prefix. Configured values are applied to browser
preferences on each page load; unset values leave browser preferences unchanged.
While mapping is configured, it replaces the entire browser mapping list on every
page load. Changes made in Settings are lost on reload.
These settings also work in YAML under `editor` (`name`, `host`, `local`);
environment variables take precedence.

## Build from source

Needs Go 1.26+, PHP 8.1+ with Composer (for the VarDumper parser) and Make.

```bash
make build    # downloads the UI, builds the PHP parser, compiles the binary
make run
make build-cross GOOS=darwin GOARCH=arm64
```

## Like it?

**If Buggregator replaced a tool or two on your machine, [give it a star](https://github.com/buggregator/server/stargazers) — that is how other developers find it.**

- Website: [buggregator.dev](https://buggregator.dev)
- Docs: [docs.buggregator.dev](https://docs.buggregator.dev)
- Chat: [Discord](https://discord.gg/vDsCD3EKUB)
- Support the author: [Patreon](https://patreon.com/butschster)
- No binary or Docker? [Buggregator Trap](https://docs.buggregator.dev/trap/what-is-trap.html) is a small PHP CLI alternative.
- Buggregator 1.x (PHP) lives on the [1.x branch](https://github.com/buggregator/server/tree/1.x); new work happens here.

## Contributing

Found a bug or have an idea? Open an issue or a pull request. How to set up the project: [Contributing](https://docs.buggregator.dev/contributing.html).

## License

MIT — see [LICENSE](LICENSE).
