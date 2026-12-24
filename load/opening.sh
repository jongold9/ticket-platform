#!/usr/bin/env bash
# The same sale opening three ways, in turn: replicas follow the load only, the load and the forecast, or
# the load and a minimum planned for this sale.
#   load/opening.sh [ROUNDS] [VISITORS_PER_SECOND]
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=load/lib.sh
source ./lib.sh
stop_if_the_clock_jumps
rounds=${1:-3} peak=${2:-1200}
early=2 # minutes before the opening, for the forecast and for the plan

utc() { date -u -r "$1" "+$2" 2>/dev/null || date -u -d "@$1" "+$2"; }
deploy() { # deploy [PLAN]
  helm --kube-context kind-ticket-platform upgrade shop ../chart --namespace ticket-platform --reset-then-reuse-values \
    -f opening.yaml --set-json "autoscaling.planned=[${1:-}]" --wait >/dev/null
}
trap 'deploy; $KUBECTL -n forecast set env deploy/ticket-forecast LEAD_MINUTES=10 >/dev/null
  $KUBECTL -n forecast scale deploy/ticket-forecast --replicas 1 >/dev/null' EXIT

$KUBECTL -n forecast set env deploy/ticket-forecast LEAD_MINUTES=$early INTERVAL_SECONDS=5 >/dev/null
maximum=$($KUBECTL -n ticket-platform get scaledobject shop -o jsonpath='{.spec.maxReplicaCount}')
for round in $(seq "$rounds"); do
  for way in load forecast planned; do
    empty_shop
    deploy
    forecasters=0
    if [[ $way == forecast ]]; then forecasters=1; fi
    $KUBECTL -n forecast scale deploy/ticket-forecast --replicas $forecasters >/dev/null
    minimum=$($KUBECTL -n ticket-platform get scaledobject shop -o jsonpath='{.spec.minReplicaCount}')
    wait_for_replicas "$minimum" 600
    sleep 30 # the last pods and their connections are gone
    opens=$((($(date +%s) + 260) / 60 * 60)) # cron knows only full minutes
    if [[ $way == planned ]]; then
      deploy "{\"start\":\"$(utc $((opens - early * 60)) '%-M %-H %-d %-m *')\",\"end\":\"$(utc $((opens + 300)) '%-M %-H %-d %-m *')\",\"replicas\":$maximum}"
    fi
    EVENT=$(new_sale 200000 $((opens - $(date +%s))))
    export EVENT
    echo "== round $round, $way, opens $(utc $opens '%T') UTC, load of the host:$(uptime | sed 's/.*averages*://')"
    before=$(database_cpu)
    crowd opening "$peak"
    after=$(database_cpu)
    sleep $((opens + 300 > $(date +%s) ? opens + 300 - $(date +%s) : 0))
    ready() { prom "sum(up{job=\"shop\"} @ $((opens + $1)))"; }
    echo "replicas at the opening $(ready 0), after 15 s $(ready 15), 30 s $(ready 30), 60 s $(ready 60), 120 s $(ready 120)"
    echo "restarts $($KUBECTL -n ticket-platform get pods -l app=shop -o jsonpath='{.items[*].status.containerStatuses[0].restartCount}')"
    echo "replica-minutes from 150 s before to 300 s after: $(prom "sum_over_time(count(up{job=\"shop\"} == 1)[450s:5s] @ $((opens + 300))) * 5 / 60")"
    awk -v a="$before" -v b="$after" 'BEGIN {printf "database: %.1f CPUs on average\n", (b - a) / 270}'
  done
done
