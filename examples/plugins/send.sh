#!/bin/sh
# Sends example requests from the public docs of the services, and reports of real tools:
#   ./send.sh [http://localhost:8000]
url="${1:-http://localhost:8000}"
dir="$(dirname "$0")/requests"
post() { curl -sS -X POST "$url$1" -H 'Content-Type: application/json' -H "$2" --data-binary "@$dir/$3"; echo; }
post /webhooks/stripe  'User-Agent: Stripe/1.0 (+https://stripe.com/docs/webhooks)' stripe.json
post /webhooks/grafana 'User-Agent: Grafana' grafana.json
post /webhooks/github  'X-GitHub-Event: workflow_run' github-actions.json
post /reports/eslint   'User-Agent: curl' eslint.json
# XML, for reports.lua:
curl -sS --data-binary "@$dir/phpunit.xml" "$url/reports/shop"; echo
curl -sS --data-binary "@$dir/phpstan.xml" "$url/reports/shop"; echo
