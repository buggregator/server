#!/bin/sh
# Sends the three example requests, taken from the public docs of the services:
#   ./send.sh [http://localhost:8000]
url="${1:-http://localhost:8000}"
dir="$(dirname "$0")/requests"
post() { curl -sS -X POST "$url$1" -H 'Content-Type: application/json' -H "$2" --data-binary "@$dir/$3"; echo; }
post /webhooks/stripe  'User-Agent: Stripe/1.0 (+https://stripe.com/docs/webhooks)' stripe.json
post /webhooks/grafana 'User-Agent: Grafana' grafana.json
post /webhooks/github  'X-GitHub-Event: workflow_run' github-actions.json
