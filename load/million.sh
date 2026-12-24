#!/usr/bin/env bash
# One sale with a million buyers over HTTP: they join, the places are drawn, they ask for them, and those
# whose turn it is buy 200,000 seats. Needs the shop with load/million.yaml, see the Makefile.
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=load/lib.sh
source ./lib.sh
stop_if_the_clock_jumps
buyers=${BUYERS:-1000000} seats=${SEATS:-200000}

echo "== $(date '+%F %T') $buyers buyers, $seats seats, $(replicas) replicas, load of the host:$(uptime | sed 's/.*averages*://')"
restarts() { $KUBECTL -n ticket-platform get pod postgres-0 -o jsonpath='{.status.containerStatuses[0].restartCount}'; }
restarted=$(restarts)
empty_shop
EVENT=$(new_sale "$seats" 86400)
export EVENT
crowd join "$buyers" 200
sql "SELECT 'queue table ' || pg_size_pretty(pg_table_size('queue')) || ', indexes ' || pg_size_pretty(pg_indexes_size('queue'))"

# The places are drawn now, and the sale opens when everybody has had the time to ask.
lead=$((buyers / 5000 + 60))
sql "UPDATE events SET draw_at = clock_timestamp(), sale_starts_at = clock_timestamp() + interval '$lead seconds'" >/dev/null
start=$(date +%s)
# Latecomers during the draw: does it block them?
EVENT=$EVENT crowd late "$((buyers + 1))" "$((buyers + 2000))" 20
until [[ $(sql "SELECT last_rank >= $buyers FROM events") == t ]]; do sleep 0.5; done
echo "places drawn after $(($(date +%s) - start)) s"

before=$(database_cpu) from=$SECONDS
crowd sale "$buyers"
awk -v a="$before" -v b="$(database_cpu)" -v s=$((SECONDS - from)) 'BEGIN {printf "database: %.1f CPUs on average since the draw\n", (b - a) / s}'

# Every number here must be 0, except the first.
sql "SELECT 'sold ' || count(*) FILTER (WHERE sold) || ', seats of unpaid orders sold ' || count(*) FILTER (WHERE sold AND paid_at IS NULL)
  FROM seats LEFT JOIN orders ON orders.id = order_id"
sql "SELECT 'paid orders with a wrong number of seats ' || count(*) FROM (SELECT o.id FROM orders o LEFT JOIN seats s ON s.order_id = o.id AND s.sold
  WHERE o.paid_at IS NOT NULL GROUP BY o.id HAVING count(s.number) <> o.quantity) wrong"
sql "SELECT 'buyers with more than 6 seats ' || count(*) FROM (SELECT buyer FROM orders WHERE paid_at IS NOT NULL GROUP BY buyer HAVING sum(quantity) > 6) greedy"
sql "SELECT 'orders of buyers who were not let in ' || count(*) FROM orders JOIN queue USING (event_id, buyer) JOIN events e ON e.id = event_id WHERE rank > admitted_through"
[[ $(restarts) == "$restarted" ]] || { echo "INVALID: PostgreSQL was restarted" >&2; exit 1; }
