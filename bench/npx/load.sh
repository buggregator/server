#!/bin/bash
# 20 events into Buggregator: 5 Sentry, 5 HTTP dumps, 5 Monolog lines, 5 emails.
H=127.0.0.1
for i in 1 2 3 4 5; do
  id=$(printf '%032x' $i)
  curl -fsS -o /dev/null -X POST "http://$H:8000/api/1/store/" -H 'Content-Type: application/json' \
    -H 'X-Sentry-Auth: Sentry sentry_version=7, sentry_client=bench/1, sentry_key=sentry' \
    -d "{\"event_id\":\"$id\",\"platform\":\"php\",\"level\":\"error\",\"message\":\"bench $i\",\"exception\":{\"values\":[{\"type\":\"RuntimeException\",\"value\":\"bench $i\",\"stacktrace\":{\"frames\":[{\"filename\":\"a.php\",\"lineno\":$i,\"function\":\"f\"}]}}]}}" || echo "sentry $i failed"
  curl -fsS -o /dev/null -X POST "http://http-dump@$H:8000/webhook/$i" -H 'Content-Type: application/json' -d "{\"order\":$i}" || echo "dump $i failed"
  printf '{"message":"bench %s","context":{"n":%s},"level":200,"level_name":"INFO","channel":"bench","datetime":"2027-01-01T10:00:00+00:00","extra":{}}\n' $i $i > /dev/tcp/$H/9913 || echo "monolog $i failed"
  printf 'From: a@example.com\r\nTo: b@example.com\r\nSubject: bench %s\r\n\r\nHello %s\r\n' $i $i |
    curl -fsS "smtp://$H:1025" --mail-from a@example.com --mail-rcpt b@example.com -T - || echo "smtp $i failed"
done
sleep 1
curl -fsS "http://$H:8000/api/events/preview" | grep -o '"uuid"' | wc -l
