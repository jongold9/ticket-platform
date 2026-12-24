#!/usr/bin/env bash
# Checks the running cluster from outside: a purchase, what the network policies block, what a node drain
# may do, and scaling with a forecast, without one and without Prometheus.
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=load/lib.sh
source load/lib.sh
URL=${URL:-http://localhost:8080}

INSIDE=http://ticket-platform-control-plane:30080
K6_BROWSER=grafana/k6:2.4.0-with-browser@sha256:61192a56b64554ed96ef4c657cd936af5847a9335457299cf6d2d04122bb493a
log=$(mktemp)

ok() { echo "ok    $*"; }
fail() { echo "FAIL  $*" >&2; exit 1; }
eventually() { # eventually SECONDS COMMAND...
  local end=$((SECONDS + $1))
  shift
  until "$@"; do
    ((SECONDS < end)) || return 1
    sleep 2
  done
}

cleanup() {
  rm -f "$log"
  $KUBECTL delete namespace ticket-platform-probe --ignore-not-found --wait=false >/dev/null 2>&1 || true
  $KUBECTL -n ticket-platform delete pod probe --ignore-not-found --wait=false >/dev/null 2>&1 || true
  $KUBECTL -n monitoring scale deploy/prometheus --replicas 1 >/dev/null
  $KUBECTL -n forecast scale deploy/ticket-forecast --replicas 1 >/dev/null
}
trap cleanup EXIT

echo "== a purchase"
empty_shop
event=$(new_sale 10 0)
token=$(shop token e2e-buyer)
order=$(uuidgen | tr '[:upper:]' '[:lower:]')
request() { curl -s -m 10 --retry 5 --retry-all-errors -H "Authorization: Bearer $token" "$@"; }
request -X PUT "$URL/events/$event/queue" >/dev/null
hold() {
  answer=$(request -X PUT -d "{\"event_id\":$event,\"quantity\":2}" "$URL/orders/$order") && [[ $answer == *'"seats":[1,2]'* ]]
}
eventually 20 hold || fail "no seats: $answer"
[[ $(request -X POST "$URL/orders/$order/pay") == *'"paid":true'* ]] || fail "not paid"
ok "queue, hold and payment"
sees() { [[ $(curl -s -m 10 "$URL/events") == *'"free_seats":8,"seats":10'* ]]; }
eventually 10 sees || fail "the list does not show 8 of 10 free seats"
ok "the list shows the remaining seats"
[[ $(curl -s -o /dev/null -w '%{http_code}' "$URL/metrics") == 404 ]] || fail "metrics are public"
ok "metrics are not public"

empty_shop
new_sale 100 20 >/dev/null
docker run --rm --shm-size 512m --network ticket-platform -v "$PWD/load:/load:ro" -e BASE="$INSIDE" -e TOKEN="$(shop token e2e-page)" \
  -e K6_BROWSER_ARGS="no-sandbox,unsafely-treat-insecure-origin-as-secure=$INSIDE" -e K6_NO_USAGE_REPORT=true "$K6_BROWSER" run -q /load/page.js >"$log" 2>&1 ||
  { cat "$log" >&2; fail "the web page"; }
ok "a browser goes through waiting room, hold, cancellation and payment"

echo "== isolation"
if $KUBECTL -n ticket-platform run root --image=busybox:1.37 --dry-run=server -- true >/dev/null 2>&1; then
  fail "a pod that may run as root was accepted"
fi
ok "a pod that may run as root is refused"

# The same probe twice: as a stranger in another namespace, and with the labels of the shop. What the shop
# may reach and the stranger may not proves that a policy blocks it, and not a wrong name or address.
probe() { # probe NAMESPACE LABELS
  $KUBECTL apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata: {name: probe, namespace: $1, labels: {$2}}
spec:
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 0
  securityContext: {runAsNonRoot: true, runAsUser: 65534, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: probe
      image: busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
      command: [sleep, "600"]
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      readinessProbe: {exec: {command: ["false"]}} # never gets visitors of the shop
EOF
  $KUBECTL -n "$1" wait pod/probe --for=jsonpath='{.status.phase}'=Running --timeout=2m >/dev/null
}
$KUBECTL create namespace ticket-platform-probe >/dev/null
probe ticket-platform-probe "app: stranger"
probe ticket-platform "app: shop"
reach() { $KUBECTL -n "$1" exec probe -- nc -z -w 3 "$2" "$3" >/dev/null 2>&1; }
reach ticket-platform-probe shop.ticket-platform.svc.cluster.local 80 || fail "a stranger cannot reach the public port"
ok "a stranger reaches the public port of the shop"
eventually 20 reach ticket-platform postgres.ticket-platform.svc.cluster.local 5432 || fail "the shop cannot reach PostgreSQL"
ok "the shop reaches PostgreSQL"
for target in "postgres.ticket-platform 5432" "shop-metrics.ticket-platform 9090" "prometheus.monitoring 9090" "ticket-forecast.forecast 8000"; do
  read -r host port <<<"$target"
  if reach ticket-platform-probe "$host.svc.cluster.local" "$port"; then fail "a stranger reaches $host:$port"; fi
  ok "a stranger does not reach $host:$port"
done
api=$($KUBECTL get service kubernetes -o jsonpath='{.spec.clusterIP}')
reach ticket-platform-probe "$api" 443 || fail "a stranger cannot reach the Kubernetes API, so the next check would prove nothing"
if reach ticket-platform "$api" 443; then fail "the shop reaches the Kubernetes API"; fi
ok "the shop does not reach the Kubernetes API, a stranger does"
$KUBECTL -n ticket-platform delete pod probe --wait=true >/dev/null

echo "== disruption"
evict() {
  $KUBECTL create --raw "/api/v1/namespaces/ticket-platform/pods/$1/eviction" -f - >/dev/null 2>&1 \
    <<<"{\"apiVersion\":\"policy/v1\",\"kind\":\"Eviction\",\"metadata\":{\"name\":\"$1\",\"namespace\":\"ticket-platform\"}}"
}
read -r one two _ <<<"$($KUBECTL -n ticket-platform get pods -l app=shop --field-selector status.phase=Running -o jsonpath='{.items[*].metadata.name}')"
evict "$one" || fail "no replica can be evicted, a node could never be drained"
if evict "$two"; then fail "two replicas were evicted at once"; fi
ok "a node drain takes one replica at a time"

echo "== scaling"
at_least() { [[ $(replicas) -ge $1 ]]; }
forecast_is() { [[ $(prom ticket:forecast_requests_per_second) == "$1" ]]; }
minimum=$($KUBECTL -n ticket-platform get scaledobject shop -o jsonpath='{.spec.minReplicaCount}')
maximum=$($KUBECTL -n ticket-platform get scaledobject shop -o jsonpath='{.spec.maxReplicaCount}')

$KUBECTL -n forecast scale deploy/ticket-forecast --replicas 0 >/dev/null
eventually 60 forecast_is "" || fail "the forecast is still there"
empty_shop
wait_for_replicas "$minimum" 600
ok "no forecast, no visitors: $minimum replicas"

# 200,000 seats, on sale in 8 minutes. The forecast looks 10 minutes ahead.
new_sale 200000 480 >/dev/null
sleep 45
[[ $(replicas) == "$minimum" ]] || fail "scaled without load and without forecast"
$KUBECTL -n forecast scale deploy/ticket-forecast --replicas 1 >/dev/null
eventually 150 at_least "$maximum" || fail "the forecast did not start replicas"
load=$(prom ticket:load_requests_per_second)
awk -v l="$load" 'BEGIN {exit !(l < 20)}' || fail "there was load, so this proves nothing: $load"
ok "a forecast of $(prom ticket:forecast_requests_per_second) requests/s started $(replicas) replicas while the load was $load"

$KUBECTL -n forecast scale deploy/ticket-forecast --replicas 0 >/dev/null
empty_shop
eventually 60 forecast_is "" || fail "the forecast is still there"
wait_for_replicas "$minimum" 600
EVENT=$(new_sale 10 0)
export EVENT
crowd state 100 50 >/dev/null &
eventually 90 at_least $((minimum + 2)) || fail "the load alone did not start replicas"
[[ -z $(prom ticket:forecast_requests_per_second) ]] || fail "there was a forecast"
ok "without a forecast the load alone started $(replicas) replicas"

$KUBECTL -n monitoring scale deploy/prometheus --replicas 0 >/dev/null
wait
before=$(replicas)
fallback() { [[ $($KUBECTL -n ticket-platform get scaledobject shop -o jsonpath='{.status.conditions[?(@.type=="Fallback")].status}') == True ]]; }
eventually 180 fallback || fail "KEDA did not notice that Prometheus is gone"
sleep 60
[[ $(replicas) -ge 2 && $(replicas) -ge $((before < 4 ? before : 4)) ]] || fail "$(replicas) replicas are left of $before"
ok "without Prometheus $(replicas) replicas stay, although nobody visits the shop"
echo "all checks passed"
