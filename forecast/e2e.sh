#!/usr/bin/env bash
# Check the running compose stack from outside, including a real release and rollback.
set -euo pipefail
cd "$(dirname "$0")"

site=uk.wikipedia.org

fail() {
  echo "FAILED: $*" >&2
  docker compose logs --tail 30 exporter ticket-forecast prometheus grafana >&2 || true
  exit 1
}
query() { curl -fsSG --data-urlencode "query=$1" http://localhost:9090/api/v1/query; }
# Wait until a query returns at least one result.
wait_for() {
  for _ in $(seq 40); do
    if grep -q '"value"' <<<"$(query "$1" 2>/dev/null)"; then return; fi
    sleep 3
  done
  fail "no result for: $1"
}
# A promoted model must show up in Prometheus, and the old one must be gone.
wait_for_version() {
  wait_for "traffic_model_info{job=\"traffic-forecast\",site=\"$site\",version=\"$1\"} == 1 and on() count(traffic_model_info{job=\"traffic-forecast\",site=\"$site\"}) == 1"
}
current() { docker compose exec -T exporter python -c "print(open('/models/$site/current').read().strip())"; }

echo "1. Metrics of all four sites reach Prometheus"
wait_for 'count(traffic_forecast_views{job="traffic-forecast",quantile="0.5"} > 0) == 4'
wait_for 'count(traffic_recommended_replicas{job="traffic-forecast"} >= 2) == 4'
wait_for 'count(traffic_forecast_error_ratio_7d{job="traffic-forecast",forecast="model"} > 0) == 4'
[ "$(docker compose exec -T exporter python -c 'import os; print(os.getuid())')" = 10001 ] || fail "wrong user"

echo "2. Alert rules are loaded and healthy"
rules=$(curl -fsS http://localhost:9090/api/v1/rules)
[ "$(grep -o '"health":"ok"' <<<"$rules" | wc -l)" -eq 8 ] || fail "expected 8 healthy rules: $rules"

echo "3. Grafana serves the dashboard"
for _ in $(seq 40); do
  dashboard=$(curl -fsS http://localhost:3000/api/dashboards/uid/traffic-forecast 2>/dev/null) && break
  sleep 3
done
grep -q 'Recommended replicas' <<<"${dashboard:-}" || fail "dashboard is missing"

echo "4. Release another model for $site"
old=$(current)
docker compose run --rm -T train trafficforecast.train --data /data --models /models \
  --site "$site" --until 2026-11-01
new=$(current)
[ "$new" != "$old" ] || fail "the new model was not promoted"
wait_for_version "$new"

echo "5. Roll back, without a restart"
started=$(docker inspect -f '{{.State.StartedAt}}' "$(docker compose ps -q exporter)")
docker compose run --rm -T train trafficforecast.train --models /models --site "$site" --promote "$old"
wait_for_version "$old"
[ "$(docker inspect -f '{{.State.StartedAt}}' "$(docker compose ps -q exporter)")" = "$started" ] || fail "exporter restarted"

echo "6. No run failed"
wait_for 'sum(traffic_job_failures_total) == 0'

echo "7. The ticket forecast rises before the sale opens"
opens=$(docker compose exec -T fake-shop python -c '
import datetime as dt, json, urllib.request
event = json.load(urllib.request.urlopen("http://localhost:8080/events"))[0]
print(int(dt.datetime.fromisoformat(event["sale_starts_at"]).timestamp()))')
p90='ticket_forecast_requests_per_second{quantile="0.9"}'
wait_for "$p90 > 1.5 * min_over_time(${p90}[15m])"
wait_for 'time() - ticket_forecast_generated_timestamp_seconds < 30'
ahead=$((opens - $(date +%s)))
[ "$ahead" -gt 0 ] || fail "the sale opened $((-ahead)) seconds before the forecast rose"
echo "   $ahead seconds ahead"

echo "8. While the shop hangs the forecast is withdrawn, then comes back"
docker compose pause fake-shop
wait_for 'absent(ticket_forecast_requests_per_second) and on() ticket_forecast_ready == 0'
docker compose unpause fake-shop
wait_for 'ticket_forecast_requests_per_second{quantile="0.5"} > 0'
[ "$(current)" = "$old" ] || fail "the model changed after the rollback"
echo "e2e passed: $old -> $new -> $old"
