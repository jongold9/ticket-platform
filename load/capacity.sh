#!/usr/bin/env bash
# What 1, 2, 4 and more replicas can do, without pauses: the shared answer, joining, asking for the place,
# and buying (hold and payment). Shows where more replicas stop helping. Load generator, replicas and
# database share one machine.
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=load/lib.sh
source ./lib.sh
stop_if_the_clock_jumps

pause() { $KUBECTL -n ticket-platform annotate --overwrite scaledobject shop "$1" >/dev/null; }
edge=ticket-platform-edge
trap 'pause autoscaling.keda.sh/paused-replicas-; docker stop "$edge" >/dev/null 2>&1 || true' EXIT

for n in ${REPLICAS:-1 2 4 8 10}; do
  pause "autoscaling.keda.sh/paused-replicas=$n"
  wait_for_replicas "$n" 200
  sleep 5 # until the last replica that was removed is gone
  empty_shop
  EVENT=$(new_sale 200000 86400)
  export EVENT
  echo "== $n replicas"
  crowd state 15 100
  before=$(database_cpu) from=$SECONDS
  crowd join 100000 100
  sql "UPDATE events SET draw_at = now(), sale_starts_at = now()" >/dev/null
  until [[ $(sql "SELECT last_rank FROM events") == 100000 ]]; do sleep 1; done
  crowd rank 100000 100
  sql "UPDATE events SET admitted_through = last_rank" >/dev/null # everybody may buy
  crowd buy 1 $((n * 3000)) 100
  awk -v a="$before" -v b="$(database_cpu)" -v s=$((SECONDS - from)) 'BEGIN {printf "database: %.1f CPUs on average\n", (b - a) / s}'
done

echo "== the shared answer through a cache, ${n} replicas behind it"
docker run --rm -d --name "$edge" --network ticket-platform -v "$PWD/edge.conf:/etc/nginx/nginx.conf:ro" --tmpfs /tmp \
  nginx:stable-alpine-slim@sha256:2192246648c6f5e77d39051cc572201eca0eb006a4bad0347eeab4768415b682 >/dev/null
sleep 20 # Prometheus has the last requests of the test before
asked() { prom 'sum(shop_http_request_duration_seconds_count{route="state"})'; }
before=$(asked)
SHARED_BASE=http://$edge:8080 crowd state 30 100
sleep 15
echo "$(asked) - $before requests reached the shop"
