#!/bin/bash
# bench.sh npx|ours <round> [host port]: one measured run in a fresh container; appends key=value lines to results/<side>-<round>.txt
set -u
cd "$(dirname "$0")"; side=$1; round=$2; port=${3:-}; mkdir -p results
C=bench-npx-$side-$round; out=results/$side-$round.txt; : > "$out"
SETTLE=${SETTLE:-5}; TOKEN=bench0000000000000000000000000000000000
say() { echo "$1=$2" | tee -a "$out"; }
root() { docker exec --privileged "$C" /bench/in.sh "$@"; } # privileged: to read the memory of another user's processes
dev() { docker exec -u dev -w /home/dev -e HOME=/home/dev "$C" bash -c "$1"; }
bg() { docker exec -d -u dev -w /home/dev -e HOME=/home/dev -e MCP_AUTO_OPEN_ENABLED=false -e MCP_INSPECTOR_API_TOKEN=$TOKEN "$C" bash -c "$1"; }
now() { docker exec "$C" date +%s%N; }
secs() { awk -v a="$1" -v b="$2" 'BEGIN{printf "%.2f\n",(b-a)/1e9}'; }
drv=""
cleanup() { [ -n "$drv" ] && { exec 7>&-; wait $drv 2>/dev/null; }; docker rm -f "$C" "$C-fwd" >/dev/null 2>&1; rm -f "fifo-$side-$round"; }
trap cleanup EXIT

inner=8000; [ "$side" = npx ] && { inner=6274; port=${port:-6274}; }; port=${port:-18000}
# a helper container shares the network of the measured one, not its processes or memory: it forwards the published
# port, so both programs keep their default addresses, and runs the MCP server the Inspector connects to
docker run -d --name "$C" --cpus 4 --memory 4g -p 127.0.0.1:$port:19999 bench-npx-base >/dev/null || exit 1
docker run -d --name "$C-fwd" --network container:"$C" bench-npx-mcp \
  sh -c "socat TCP-LISTEN:19999,fork,reuseaddr TCP:127.0.0.1:$inner & exec mcp-server-everything streamableHttp" >/dev/null || exit 1
say load "$(cut -d' ' -f1-3 /proc/loadavg)"; say at "$(date +%H:%M:%S)"

if [ "$side" = npx ]; then
  N='. ~/.nvm/nvm.sh >/dev/null;'
  rx0=$(root rx); t=$(now)
  dev 'curl -fsSo- https://raw.githubusercontent.com/nvm-sh/nvm/v0.42.0/install.sh | bash && . ~/.nvm/nvm.sh && nvm install 26' > "results/node-$round.log" 2>&1 || say error node
  say install_s "$(secs "$t" "$(now)")"; rx1=$(root rx); say install_rx $((rx1-rx0))
  say version "$(dev "$N node -v; npm -v" | tr '\n' ' ')"
  say node_du "$(root du /home/dev/.nvm/versions)"; say npm_du "$(root du /home/dev/.nvm/versions/node/v26.15.1/lib/node_modules/npm)"
  say nvm_total_du "$(root du /home/dev/.nvm)"
  url=http://127.0.0.1:6274/; cmd="$N exec npx -y @modelcontextprotocol/inspector > ~/out.log 2>&1"
else
  rx0=$(root rx); t=$(now)
  dev 'curl -fsSL https://raw.githubusercontent.com/buggregator/server/master/scripts/install.sh | sh' > "results/install-$round.log" 2>&1 || say error install
  say install_s "$(secs "$t" "$(now)")"; rx1=$(root rx); say install_rx $((rx1-rx0))
  say version "$(dev '~/.local/bin/buggregator --version' 2>&1 | head -1)"
  say binary_du "$(root du /home/dev/.local/bin/buggregator)"
  url=http://127.0.0.1:8000/; cmd='exec ~/.local/bin/buggregator > ~/out.log 2>&1'
fi

t=$(now); bg "$cmd"; say first_start_s "$(root wait $url "$t")"
say first_start_rx $(( $(root rx)-rx1 ))
if [ "$side" = npx ]; then
  say npm_cache_du "$(root du /home/dev/.npm/_cacache)"; say npx_packages_du "$(root du /home/dev/.npm/_npx)"; say npm_dir_du "$(root du /home/dev/.npm)"
  say inspector "$(dev 'cat ~/.npm/_npx/*/node_modules/@modelcontextprotocol/inspector/package.json' | grep -m1 '"version"' | tr -d ' ,')"
  say packages "$(dev 'grep -c "^    \"node_modules/" ~/.npm/_npx/*/node_modules/.package-lock.json')"
fi
# stop it, start again: everything is on the disk now
docker exec "$C" pkill -u dev; sleep 2; docker exec "$C" pgrep -u dev >/dev/null && { docker exec "$C" pkill -9 -u dev; sleep 1; }
rx2=$(root rx); t=$(now); bg "$cmd"; say warm_start_s "$(root wait $url "$t")"; say warm_rx $(( $(root rx)-rx2 ))
sleep "$SETTLE"; say mem_rest "$(root mem)"

mkfifo "fifo-$side-$round"
k=inspector; [ "$side" = ours ] && k=buggregator
node drive.mjs $k "$port" $TOKEN < "fifo-$side-$round" > "results/drive-$side-$round.log" 2>&1 & drv=$!
exec 7> "fifo-$side-$round"
waitfor() { for _ in $(seq 1 300); do grep -qE "$1" "results/drive-$side-$round.log" && return; sleep 0.1; done; say error "no $1"; }
waitfor '^open'; sleep "$SETTLE"; say mem_page "$(root mem)"
[ "$side" = ours ] && say events "$(docker exec "$C" /bench/load.sh 2>&1 | tr '\n' ' ')"
echo go >&7; waitfor '^(connected|ok|FAILED)'; say browser "$(grep -m1 -E '^(connected|ok|FAILED)' "results/drive-$side-$round.log")"
sleep "$SETTLE"; say mem_work "$(root mem)"
say tmp_du "$(root du /tmp)"; say home_du "$(root du /home/dev)"; say container_written "$(docker ps -s --filter name=^"$C"$ --format '{{.Size}}')"
say load_end "$(cut -d' ' -f1-3 /proc/loadavg)"
