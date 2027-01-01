# One binary next to npx and Node.js: how we measured

Buggregator 2.24.0 and MCP Inspector 2.21.0, each installed the way its own site says, on a clean Debian 13, x86-64. Measured on 1 January 2027. Five runs each, every run in a fresh container. The figures are medians, the range in brackets. 1 MB = 1,000,000 bytes.

| | Buggregator | MCP Inspector with the Node.js it needs |
|---|---:|---:|
| What you install | one file | nvm 0.42.0, Node.js 26.15.1 with npm 11.21.3, 121 npm packages |
| Download | 48 MB | 83 MB |
| On disk | 60 MB | 563 MB |
| Memory at rest | 96 MB (95 to 96) | 186 MB (184 to 188) |
| Memory at work | 100 MB (98 to 101) | 205 MB (204 to 209) |
| Next start, command to page | 0.5 s (0.3 to 0.9) | 1.9 s (1.0 to 3.6) |

## What the disk figures hold

- Buggregator: the binary, 46.7 MB, and the VarDumper parser it unpacks at the start, 12.9 MB.
- MCP Inspector: Node.js with npm, 244 MB; nvm with its download cache, 35 MB; the packages, 127 MB, and the npm cache, 157 MB.

## How

- Each container: 4 CPUs, 4 GB, `debian:trixie-slim`, an ordinary user without `sudo`.
- Download: bytes received on the network interface of the container.
- Disk: `du` over the home directory, for Buggregator `/tmp` too.
- Memory: PSS of every process of the tool, added up. Buggregator ran with all its modules on.
- At work: Buggregator had received 20 events (Sentry errors, HTTP dumps, Monolog lines, emails); MCP Inspector had one MCP server connected.
- Next start: the tool is installed and has run once. Time from the command until `curl` gets the page.
- The browser and the MCP server the Inspector connected to ran outside and are not counted.

## Repeat it

```bash
# MCP Inspector
curl -o- https://raw.githubusercontent.com/nvm-sh/nvm/v0.42.0/install.sh | bash
. "$HOME/.nvm/nvm.sh"
nvm install 26
npx -y @modelcontextprotocol/inspector      # http://127.0.0.1:6274
du -sh ~/.nvm ~/.npm

# Buggregator
curl -fsSL https://raw.githubusercontent.com/buggregator/server/master/scripts/install.sh | sh
~/.local/bin/buggregator                    # http://127.0.0.1:8000
du -sh ~/.local/bin/buggregator
```

Both commands take the latest version.

The scripts of the whole measurement are in this folder, the raw lines of the five runs in [`results/`](results). They need Docker, Node.js and the free port 6274, take about 11 minutes and write over `results/`:

```bash
docker build --target base -t bench-npx-base .
docker build --target mcp  -t bench-npx-mcp .
mkdir -p pw && npm i --prefix pw playwright-core && npx --prefix pw playwright-core install chromium
PW=$PWD/pw ./all.sh && python3 summary.py
docker rmi bench-npx-base bench-npx-mcp
```
