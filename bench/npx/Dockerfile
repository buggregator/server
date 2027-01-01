# base: what a plain Linux machine already has. mcp: the helper, never counted.
FROM debian:trixie-slim AS base
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends curl ca-certificates xz-utils procps libatomic1 >/dev/null \
 && rm -rf /var/lib/apt/lists/* && useradd -m -s /bin/bash dev
COPY in.sh load.sh /bench/
CMD ["sleep","infinity"]

FROM node:26-trixie-slim AS mcp
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends socat >/dev/null && npm i -g --silent @modelcontextprotocol/server-everything@2.5.1
CMD ["mcp-server-everything","streamableHttp"]
