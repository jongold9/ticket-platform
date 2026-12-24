# shellcheck shell=bash
# Shared by the scripts here. The calling script sets -euo pipefail.
KUBECTL=${KUBECTL:-kubectl --context kind-ticket-platform}

shop() { $KUBECTL -n ticket-platform exec deploy/shop -- /shop "$@"; }
# A new sale. Every replica reads the list of sales once a second. Until then it may still show a sale that
# empty_shop has removed, and it does not know the new one.
new_sale() { shop demo "$@" && sleep 2; }
sql() { $KUBECTL -n ticket-platform exec -i postgres-0 -- psql -U postgres -d shop -At -v ON_ERROR_STOP=1 -c "$1"; }
prom() { # one number, or nothing
  $KUBECTL -n monitoring exec deploy/prometheus -- promtool query instant http://localhost:9090 "$1" | sed -E 's/.*=> ([^ ]+) @.*/\1/'
}
replicas() { $KUBECTL -n ticket-platform get deploy shop -o jsonpath='{.status.readyReplicas}'; }

# A laptop that sleeps in the middle makes every number wrong. The clock then jumps, and the script stops.
stop_if_the_clock_jumps() {
  local script=$$
  (
    last=$(date +%s)
    while sleep 2 && kill -0 "$script" 2>/dev/null; do
      now=$(date +%s)
      if ((now - last > 15 || now < last)); then
        echo "INVALID: the clock jumped by $((now - last)) s, this machine was asleep or stopped" >&2
        kill "$script"
        exit
      fi
      last=$now
    done
  ) &
}

# The tables of earlier runs would make later ones slower.
empty_shop() { sql "TRUNCATE events, queue, orders, seats" >/dev/null; }

wait_for_replicas() { # wait_for_replicas NUMBER SECONDS
  local end=$((SECONDS + $2))
  until [[ $(replicas) == "$1" ]]; do
    ((SECONDS < end)) || { echo "still $(replicas) replicas, expected $1" >&2; return 1; }
    sleep 2
  done
}

# The generator in load/crowd. It reads EVENT and the assumptions of sale.go from the environment.
crowd() {
  TOKEN_KEY=$($KUBECTL -n ticket-platform get secret shop -o jsonpath='{.data.TOKEN_KEY}' | base64 -d) \
    docker run --rm --network ticket-platform -e TOKEN_KEY -e EVENT -e SHARED_BASE \
    -e NO_SHOW -e GIVE_UP -e CANCELS -e CHOOSE_SECONDS -e PAY_SECONDS -e UNEVEN -e LOOKUPS_PER_SECOND -e MAX_SECONDS \
    -e BASE=http://ticket-platform-control-plane:30080 ticket-platform/crowd:local "$@"
}

database_cpu() { # seconds of CPU time used so far
  # shellcheck disable=SC2016
  $KUBECTL -n ticket-platform exec postgres-0 -- awk '/^usage_usec/ {print $2 / 1e6}' /sys/fs/cgroup/cpu.stat
}
