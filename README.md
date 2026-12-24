# ticket-platform

A ticket shop for sales where a million people come at once. A waiting room makes speed useless and keeps the load even, and replicas follow the load, a forecast, or a plan. [Measured](#scaling): for an opening, the forecast helps less than one would hope.

```
                 shared answers, 1 s old at most
 buyers ──► CDN ─────────────┐
   │                         ▼
   └── join, place, hold, pay ──► shop (Go, 2 to 10 replicas) ──► PostgreSQL
                                    │ GET /events     │ metrics      seats, queue, orders
                                    ▼                 ▼
 Wikipedia page views ──► forecast (Python) ──► Prometheus ──► Grafana, alerts
 (stored snapshot)                                 │
                                                   │ the higher of load and forecast
                                                   ▼
                                                 KEDA ──► number of replicas
```

There is no CDN in this repository. The answers are made for one, see [Capacity](#capacity).

| Path | What it does |
|---|---|
| `shop/` | The shop: waiting room, seats, orders, web page. Tests against a real PostgreSQL |
| `forecast/` | The forecast service, with its own [README](forecast/README.md) |
| `chart/` | Helm chart: shop, PostgreSQL for local use, network policies, autoscaling |
| `monitoring/` | Prometheus rules with unit tests, Grafana dashboard |
| `cluster/` | kind, namespaces, secrets, deployment of the forecast |
| `load/` | Load tests and their generator |

## Quick start

Needs Docker with about 5 GB of memory and 4 CPUs, kind, kubectl, Helm, [SOPS](https://github.com/getsops/sops) and [age](https://github.com/FiloSottile/age).

```bash
make up        # cluster, monitoring, shop, trained forecast
make demo      # creates a sale that opens in a minute and prints a link to buy
make grafana   # prints the login, then serves http://localhost:3000
make e2e       # checks the running cluster from outside
make down
```

`make test` needs only Docker.

## How a sale works

1. **Before the draw** everybody can join the queue. It does not matter when.
2. **The draw** gives each of them a random place, some minutes before the opening. Those who join later queue behind them.
3. **After the opening** `ADMIT_PER_SECOND` buyers are let in, but never more than there are free seats.
4. A buyer holds seats for `HOLD_SECONDS` and pays, or gives them back. Expired holds become free by themselves.

| Request | Answer |
|---|---|
| `GET /events` | Upcoming events, the same for everybody |
| `GET /events/{id}/state` | Who may enter, free seats, when to ask again. The same for everybody |
| `PUT`, `GET /events/{id}/queue` | Join, and ask for the own place |
| `PUT /orders/{uuid}` | Hold seats. The client chooses the UUID, so a repeated request is harmless |
| `POST /orders/{uuid}/pay`, `DELETE /orders/{uuid}` | Pay (a stub), or give the seats back |

Buyers show a token signed with a shared key, as an identity service would issue it after checking a phone number. `shop token BUYER` stands in for that service.

## Bots

| Attack | Defence |
|---|---|
| Being faster than people | The draw. Coming first gives nothing |
| Many accounts from one network | More than 20 of one network go to the end of the first group. They are not refused: a university also looks like this |
| Buying or blocking many seats | 6 seats and 5 orders per buyer and event, expired holds included |
| Skipping the queue | The shop checks the place for every hold, whatever the page says |

`bots_test.go` plays a sale in which 20% of the buyers are bots:

| Bots | Share of the seats they got in 12 runs |
|---|---|
| Without protection | 100% |
| From two networks | 4 to 10% |
| Each with an own home address | 30 to 41% |

**The last line is the limit of this protection.** With an address and an account each, bots are simply more buyers, and by asking for more seats than people do they even get more than their share. What helps against that is outside this project: verified phone numbers, names on tickets, and a payment provider that recognises cards. Proof of work in the browser was rejected: by my estimate 10,000 accounts would cost a farm about three hours of CPU time, and it slows down weak phones.

## Capacity

The target: a million people wait, and 200,000 seats are sold within 5 minutes.

**It is met for 99.9% of the seats, not for the last 200.** Six runs over HTTP with a million rows in the queue and 10 replicas (`make million`):

| Seats paid | Run 1 | Run 2 | Run 3 | Run 4 | Run 5 | Run 6 | With worse buyers |
|---|---|---|---|---|---|---|---|
| 95% | 146 s | 147 s | 146 s | 147 s | 147 s | 146 s | 235 s |
| 99% | 205 s | 206 s | 205 s | 204 s | 204 s | 204 s | 334 s |
| 99.9% | 279 s | 279 s | 282 s | 277 s | 277 s | 279 s | 474 s |
| 100% | 392 s | 451 s | 432 s | 494 s | 364 s | 438 s | 747 s |
| Failed requests to hold and pay, repeated by the client | 0 | 0 | 0.02% | 0 | 0.16% | 0 | 0.01% |
| p50 / p95 / p99 of a hold, ms | 0.6 / 1.4 / 19 | 0.4 / 1.5 / 27 | 0.4 / 7.4 / 51 | 0.6 / 1.3 / 2 | 0.7 / 39 / 137 | 0.6 / 1.2 / 2 | 0.4 / 20 / 48 |
| p50 / p95 / p99 of a payment, ms | 0.7 / 1.3 / 2 | 0.7 / 1.3 / 6 | 0.7 / 1.5 / 21 | 0.7 / 1.3 / 3 | 0.7 / 21 / 84 | 0.7 / 1.3 / 3 | 0.7 / 3.2 / 27 |
| CPUs used by PostgreSQL, average | 0.6 | 0.5 | 0.6 | 0.3 | 0.5 | 0.4 | 0.6 |

Only runs 5 and 6 are of the current code. The limit of connections came before run 4, and before runs 5 and 6 came the separate transactions for draw and admission, the background refresh of the shared answer, and the lock that makes a hold wait for a payment under way. The sale with worse buyers, the table of replicas below and the comparison under [Scaling](#scaling) are older and were not repeated, because the times did not change. In run 5 some replicas were full for moments. I did not find the cause, and run 6 did not show it again.

No seat was sold twice, no paid order had a wrong number of seats, and nobody bought before their turn.

**The buyers are invented, and they decide the result**, not the machines. Assumed: 10% do not come when it is their turn, 10% hold seats and do not pay, half of these give them back and the others just leave. People need 5 seconds to choose and 20 to pay (median, 2.3 times as long for the slowest 5%). The worse buyers: 25% do not pay, three of four of these just leave, and paying takes 30 seconds. That run had 500,000 people waiting.

The last seats are slow because each one that somebody leaves behind is blocked for `HOLD_SECONDS`, 90 here, and the next buyer may leave it again.

The rate of admission comes from the target:

```
buyers needed    = seats / (seats per order x share who come x share who pay)
                 = 200,000 / (2 x 0.9 x 0.9)              = 123,000
ADMIT_PER_SECOND = buyers needed / (300 s - 2 x HOLD_SECONDS for seats left behind)
                 = 123,000 / 120                          = 1,030, rounded up to 1,200
```

### What was measured and what was calculated

| | Needed for a million people | Measured |
|---|---|---|
| Joining within 30 / 10 / 2 minutes | 556 / 1,667 / 8,333 per second (1,000,000 / time) | 18,400 to 21,600 per second for a million joins, p99 below 38 ms. In runs 1 and 5, 85 and 32 requests failed and were repeated |
| Table of the queue | | 73 to 78 MB, and 72 to 73 MB of indexes |
| The draw | Before the opening | 6 to 8 seconds. Others could join meanwhile, p99 below 28 ms |
| Everybody asks for the place | 1,000,000 / 5,000 per second = 200 s | 5,000 per second, p99 below 11 ms, in run 5 49 ms |
| Asking who may enter, `/state` | About 33,000 per second, see below | 11,100 per second from one replica. At least 144,000 from one nginx cache, which asked the shop 16 times in 30 seconds |
| Purchases | 100,000 / 300 s = 333 per second | 3,000 per second without pauses, 10 replicas |

The page asks again after a quarter of the expected wait, but after 2 seconds at the earliest and 60 at the latest. With N people waiting and A admitted per second that is `(N - 240A) / 60 + 4A x ln(30) + 4A` requests per second. A CDN should answer them; ten replicas could too, but would have less left for sales.

**Not tested:** a million real connections. One generator sent the requests of all buyers, and instead of a million pages asking for `/state`, one did.

### Replicas

Each has a quarter of a CPU. `make capacity`, requests per second without pauses:

| Replicas | `/state` | Joins | Purchases (hold and pay) | CPUs of PostgreSQL |
|---|---|---|---|---|
| 1 | 11,100 | 2,700 | 570 | 0.6 |
| 2 | 29,300 | 7,100 | 1,390 | 0.9 |
| 4 | 67,000 | 13,600 | 2,460 | 2.2 |
| 8 | 118,000 | 21,400 | 2,600 | 3.4 |
| 10 | 139,000 | 24,100 | 3,000 | 3.4 |

**From 4 replicas on, PostgreSQL limits purchases**, more replicas help only the other requests. The autoscaler aims at 500 requests per second and replica, about half of the 1,140 that one replica handles when all of them are purchases. Every replica has 8 database connections, so 10 replicas are the maximum for the 100 that PostgreSQL accepts.

All measurements: one laptop (Apple Silicon, 12 CPUs, on mains power) that ran the generator, the replicas and PostgreSQL (at most 4 CPUs, `synchronous_commit` on) at the same time.

For production I would start with the following. **These are estimates, nobody has tested them:** a CDN that caches `/state` for a second, 10 replicas in several zones, PostgreSQL with 8 CPUs, 16 GB and a synchronous standby. The standby makes every commit wait for the network, so purchases have to be measured again there.

## Scaling

The number of replicas follows the higher of two numbers: the measured requests per second, and the p90 of the forecast for the next 10 minutes. A minimum for a known sale can be planned as well (`autoscaling.planned` in the chart).

**For a sale opening the forecast helped little, and a planned minimum does the same.** I expected more. The same opening three ways, three runs each, one more for the first line (`make opening`, and `load/opening.sh 3 2400`):

| Opening | Replicas follow | p99 in the first minute, ms | Failed requests in the first minute | Visitors who gave up | Replicas at the opening, after 15 / 30 / 60 s | Replica-minutes |
|---|---|---|---|---|---|---|
| 1,200 visitors/s | load only | 12, 2, 1, 2 | 0 | 0 | 2, 3 / 4 to 6 / 10 | 34 to 35 |
| | load and forecast | 1, 1, 1 | 0 | 0 | 10 | 75 |
| | load and planned minimum | 14, 1, 1 | 0.01%, 0, 0 | 0 | 10 | 68 to 69 |
| 2,400 visitors/s | load only | 831, 392, 755 | 0.46%, 0, 0 | 0 | 3 to 4, 5 to 6 / 8 to 10 / 10 | 37 |
| | load and forecast | 378, 6, 44 | 0.27%, 0, 0 | 0 | 10 | 75 |
| | load and planned minimum | **15,010**, 6, 16 | **5.3%**, 0, 0 | **25,589**, 0, 0 | 10 | 69 to 70 |

- **At 1,200 visitors a second** (10,700 requests), scaling by load was enough. Early replicas cost twice as many replica-minutes and gave nothing that a visitor would notice.
- **At 2,400** (21,300 requests), the slowest 1% waited 0.4 to 0.8 seconds in the first minute with load only. Early replicas usually avoided that. Nobody gave up in either case.
- **One planned run went badly with all 10 replicas ready.** I do not know why. Generator, replicas and database share one laptop, and 2,400 is close to what it can do, so I would not build on the numbers of that row.
- **Load only did well because the crowd announces itself.** In this test, visitors arrive in growing numbers during the last minute, and new replicas are ready within seconds because the image is already on the node. With a new node to start, which takes minutes, the early replicas would matter more. That is not tested.

**So for openings, use a planned minimum:** it is simpler than a forecast, and the date is known. The forecast is a safety net for sales that nobody planned for, and it describes ordinary days, where its error is measured on real traffic. Calculated on real page views, it needs fewer replica hours than a fixed fleet ([results](forecast/README.md#results-on-real-traffic)). That it beats scaling by load on ordinary days is not shown.

The visitors are simulated: 2 minutes of rush, each opens the page, joins, and asks three times for the state, 9 requests in all, without a CDN. Forecast and plan start replicas 2 minutes ahead here instead of 10, to keep the runs short. Replica-minutes count from 150 seconds before the opening until 300 after it.

## The forecast, honestly

- **Ordinary traffic is machine learning on real data**: hourly Wikipedia page views, error 2.3% to 8.3% by site, better than every simple forecast it was compared with ([results](forecast/README.md#results-on-real-traffic)).
- **The peak at an opening is not.** I found no public data on ticket sales, so openings are simulated, and the service uses a rule: seats × requests per seat × average shape. A trained regression was not clearly better. The part that matters most for an opening is therefore a documented guess.
- **Here it runs on a stored snapshot**, moved to the current week, and contacts nobody. The metric `ticket_forecast_replay` says so. Live data needs `--live` and an operator who sets `USER_AGENT` with contact information, as Wikimedia asks; without it, live mode refuses to start.
- **It can only add replicas.** The autoscaler takes the higher of load and forecast. A forecast that is missing or older than 5 minutes is ignored.

## Design decisions

- **Seats are rows in PostgreSQL**, one per seat, so a seat cannot belong to two orders. `FOR UPDATE SKIP LOCKED` gives each buyer the next seat nobody is taking. No Redis or Valkey: no measurement asked for one.
- **Waiting costs the database nothing.** After the draw a buyer asks for the place once. From then on the page compares it with `admitted_through`, one number for everybody.
- **The draw is before the opening.** With a million rows it takes 6 to 8 seconds, and then a million buyers need time to ask for their place.
- **Admission follows free seats.** Letting in more buyers than there are seats would only disappoint them.
- **Go, not Rust.** The limit is PostgreSQL, not the language. The image is 4.5 MB to download and 12.8 MB unpacked (`docker images` may show the sum of both).
- **KEDA with one Prometheus query.** The rule "the higher of the two, ignore old forecasts" is a recording rule, so `promtool` tests it without a cluster. If Prometheus is down, the replicas stay.
- **Readiness does not ask the database.** Otherwise its failure would remove all replicas at once.
- **The chart refuses settings that would fail during a sale**: more replicas than PostgreSQL has connections for, or more buyers per second than the minimum of replicas can serve.
- **Prometheus finds the replicas through DNS** and needs no access to the Kubernetes API.
- **Secrets** are encrypted with SOPS. The key and the file are generated in each clone and protect only the local cluster, so neither is committed. A team would commit the encrypted file and keep the key outside.

Bugs that load tests and reviews found, with a regression test for each except the last:

- `UPDATE ... WHERE number IN (SELECT ... LIMIT n FOR UPDATE SKIP LOCKED)` took more than n seats with some query plans.
- PostgreSQL merges two equal `random()` in one query, so large farms got the best places.
- `CREATE INDEX IF NOT EXISTS` locks the table even if the index exists. Every replica started during a sale would have stopped the sale.
- `held_until IS NULL OR held_until <= now()` is not a range of an index. When the free seats ran out, every buyer searched through all seats on hold, and even payments failed.
- Every open connection costs memory, and nothing limited their number. With 2 replicas and 30,000 visitors at once, both were killed again and again, and the autoscaler saw no load because nobody was left to report it. Now a replica accepts 4,000 connections and stays below 170 MB. In the same test 45 visitors of 119,000 gave up, before it had been 107,000.
- The draw of one big sale stopped the other sales for as long as it took. Every sale now has its own transaction.
- PostgreSQL compiles expensive queries (JIT). A count over a large queue loaded the compiler into one connection after another, 20 MB each that stay, until the database ran out of memory in the middle of a draw. It recovered by itself and no place was lost, but JIT is now off. This one has no regression test, only a load test that fails if PostgreSQL restarts.

## Monitoring

Objectives over 30 days: 99.9% of the requests without a server error, 99% of the answers within 250 ms.

| Alert | Fires when |
|---|---|
| `ShopErrorBudgetBurn`, `ShopLatencyBudgetBurn` | An objective is in danger, checked over two windows |
| `ShopDown`, `QueueStuck` | No replica is visible; a sale has free seats and waiting buyers but has let nobody in for 3 minutes |
| `ShopNeedsMoreThanItMayHave` | More is wanted than the maximum number of replicas can serve |
| `ForecastMissing` | No usable forecast for 10 minutes |
| `SuspiciousOrders` | Over 5% of the requests break rules that the web page never breaks |

## Tests

- `make test`: the shop with the race detector against PostgreSQL, the bot simulation, alert and scaling rules, chart and manifests against the Kubernetes schemas.
- `make e2e`: a purchase through the API and one in a real browser, network policies (each with a counter-check that the same address is reachable for the right pod), a pod that wants root, eviction of two replicas at once, and scaling with a forecast, without one and without Prometheus.
- `make -C forecast test e2e`: the forecast service alone.

CI runs all of them, scans the images, and publishes the shop after a second scan of exactly that image, with a signed origin and a signed list of components:

```bash
gh attestation verify oci://ghcr.io/jongold9/ticket-platform:latest --repo jongold9/ticket-platform
```

## Known limits

- PostgreSQL is a single instance without backups. Production needs a managed one or an operator, with a standby and point-in-time recovery. It has to be version 18 or later.
- The connection to PostgreSQL is not encrypted, only restricted by a network policy. There is no TLS in front of the shop either; `crypto.randomUUID` in the page needs HTTPS or localhost.
- The shop owns its tables and creates them at the start. A changed schema needs a migration tool.
- Alertmanager is missing, so alerts are visible only in Prometheus.
- The payment is a stub. A real provider has rate limits of its own, and 333 payments a second may be more than it accepts.
- The limit per network needs the real address of the client. The service keeps it (`externalTrafficPolicy: Local`), but Docker and kind hide it, so in the local cluster all buyers look like one network. Behind a proxy, set `shop.clientAddressHeader`, and only if the shop cannot be reached except through that proxy. Otherwise a bot writes any address into the header.
- The limit of 4,000 connections is per replica, not per client address. A flood of connections has to be stopped by the CDN or the load balancer.
- Buyers cannot choose their seats. They get the next free ones.
