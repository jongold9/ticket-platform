# traffic-forecast

Forecasts web traffic so that replicas are ready before the visitors arrive. It learns the daily and weekly rhythm from real Wikipedia page views, adds planned ticket sale openings, and publishes the expected request rate to Prometheus for an autoscaler.

It is a part of [ticket-platform](../README.md) and also runs alone, with a small stand-in shop. All commands here are for this directory.

```
page views ► features ► evaluate ► gate ► models/<site>/<version>/ ──┐
(snapshot)                          └─► rejected: never served      ▼
shop GET /events ► sale openings (rule fitted on SIMULATED data) ► forecast service ► Prometheus ► autoscaler
```

| Path | What it does |
|---|---|
| `trafficforecast/collect.py` | Downloads hourly page views; continues where it stopped |
| `trafficforecast/features.py`, `fit.py`, `model.py`, `trees.py` | Features, training, forecasting without scikit-learn |
| `trafficforecast/evaluate.py` | Walk-forward test, simple forecasts to beat, gate |
| `trafficforecast/registry.py` | Stores, promotes and loads model versions |
| `trafficforecast/openings.py` | Simulated sale openings and the rule for them |
| `trafficforecast/shop.py` | The forecast service for a ticket shop |
| `trafficforecast/exporter.py` | Watches four Wikipedias: forecast, actual, error, alerts |
| `monitoring/` | Prometheus rules with unit tests, Grafana dashboard |
| `data/` | Snapshot of real page views, July 2024 to December 22, 2026 |

## Quick start

Needs Docker with Compose, and make.

```bash
make up      # train, then run everything; about 2 minutes with cached images
make e2e     # the same, then check it from outside, with a release and a rollback
make down
```

Open the dashboard at http://localhost:3000. It works offline: December 2026, which the model has not seen, is replayed at one hour every 5 seconds. A stand-in shop opens a sale 6 minutes after the start, and its forecast rises before that.

## What the autoscaler gets

| Metric | Meaning |
|---|---|
| `ticket_forecast_requests_per_second{quantile="0.5"\|"0.9"}` | Highest rate expected within the next `LEAD_MINUTES` |
| `ticket_forecast_generated_timestamp_seconds` | When the forecast was made |
| `ticket_forecast_ready` | 1 while the forecast is published |
| `ticket_forecast_replay` | 1 if ordinary traffic comes from the stored snapshot, 0 if it is live |

**When the forecast cannot be trusted, the first two metrics disappear.** This happens when there is no approved model, the model's data is older than 45 days, traffic data no longer covers the lead time, the shop's events cannot be read for 5 minutes, or the service hangs. Scaling then follows the measured load. The service never publishes a guess.

From forecast to replicas:

```
replicas = max(minimum, ceil(p90 requests per second / (requests per second per replica x 0.7)))
```

The 0.7 leaves room for peaks within a minute and for a lost replica. For example, with 50 requests per second per replica, a p90 of 160 gives ceil(160 / 35) = 5 replicas.

| Setting | Default | Meaning |
|---|---|---|
| `EVENTS_URL` | `http://localhost:8080/events` | The shop's list of events |
| `SITE` | `uk.wikipedia.org` | Which rhythm the shop's visitors follow |
| `REQUESTS_PER_VIEW` | `1` | Shop requests per page view of that site |
| `OPENING_SCALE` | `1` | Part of the simulated opening requests that reaches the shop, see below |
| `LEAD_MINUTES` | `10` | How far ahead to look |
| `MAX_AGE_SECONDS` | `300` | Oldest events and forecast that are still used |

Set `REQUESTS_PER_VIEW` to your shop's daily peak in requests per second, divided by the site's peak page views per second. The rhythm comes from real data; the size is yours to set.

## Results on real traffic

Four Wikipedias, June to November 2026. The model was trained again before each month and forecast the next 24 hours from every hour, about 105,000 forecasts per site. The settings were chosen on December 2025 to May 2026, before the test months were looked at.

Average error (MAPE):

| Site | Model | Same hour yesterday | Same hour last week | Last week, scaled |
|---|---|---|---|---|
| German | **4.6%** | 9.1% | 6.6% | 6.4% |
| English | **2.3%** | 3.7% | 3.8% | 3.3% |
| Japanese | **4.6%** | 7.5% | 7.2% | 6.6% |
| Ukrainian | **8.3%** | 10.8% | 14.7% | 13.8% |

"Last week, scaled" is last week's shape at the level of the last 24 hours. The model won in every month on every site. The smallest gain was Ukrainian in September: 9.0% against 9.8%. A full day ahead its error is slightly higher: 4.8%, 2.5%, 5.0% and 8.7%.

The range from p10 to p90 should hold 80% of the hours. It held 81.8%, 80.2%, 77.8% and 81.0%, but in single months it went down to 69%.

Scaling every hour by the p90 from a day before, compared with a fixed fleet sized for the busiest hour of the previous 28 days:

| Site | Replica hours saved | Overloaded hours | Fixed fleet |
|---|---|---|---|
| German | 55% | 3 of 4,369 | 0 |
| English | 28% | 0 | 0 |
| Japanese | 49% | 11 | 1 |
| Ukrainian | 60% | 31 | 9 |

The capacity per replica in `sites.py` is invented, so the shares matter, not the replica counts. The overloaded hours are why the forecast should only raise the replica count, with normal load-based scaling beside it.

## Results on SIMULATED sale openings

I found no open data on ticket sale openings. The [1998 World Cup logs](https://ita.ee.lbl.gov/html/contrib/WorldCup.html) have no sales or seats, and the [Black Friday data](https://data.mendeley.com/datasets/5c7d3ktnm4) has no opening times. So `openings.py` invents openings from documented assumptions. **These numbers describe the simulator, not real buyers.**

Average pinball loss of the highest rate, lower is better, 20 runs each (`python -m trafficforecast.openings`):

| Past openings | Simulated visitors depend on | Fixed peak | Per seat | Regression |
|---|---|---|---|---|
| 20 | seats, price, time | 0.408 | **0.264** | 0.280 |
| 50 | seats, price, time | 0.403 | 0.259 | **0.251** |
| 200 | seats, price, time | 0.396 | 0.253 | **0.236** |
| 1000 | seats, price, time | 0.392 | 0.254 | **0.232** |
| 20 | seats only | 0.470 | **0.244** | 0.280 |
| 50 | seats only | 0.465 | **0.238** | 0.251 |
| 200 | seats only | 0.456 | **0.233** | 0.236 |
| 1000 | seats only | 0.452 | 0.231 | 0.231 |

The service uses the simple rule: seats × requests per second per seat × the average shape over time. A regression is clearly better only with hundreds of past openings, and only if price and time really matter, which here is my own assumption. With real openings, run the comparison again.

The size of an opening comes from `seats` in the shop's `/events`, the total for the event. Without that field the service uses `free_seats`.

### Which requests it counts, and very large sales

The simulator has no CDN and no waiting room: each visitor makes 6 requests and all of them count. The autoscaler needs only the requests that reach the shop's replicas. **If a CDN or a waiting room answers part of them, set `OPENING_SCALE`** to the requests per visitor that still reach the shop, divided by 6.

The rule was fitted on halls of 200 to 20,000 seats. Above that it extends a straight line, and the service logs a warning. For 200,000 seats it gives a peak of about 4,800 requests per second (p50) to 13,600 (p90), with `OPENING_SCALE=1`. Compare that with one million visitors, 6 million requests:

| If they come | Requests per second |
|---|---|
| As in the simulator, mostly within 20 minutes | 10,000 in the busiest minute: below the p90 |
| All within 5 minutes | 20,000 on average: **the p90 is too low** |
| All in the first seconds | Far more. The forecast works in minutes and cannot show it |

So for such a sale the forecast is a reason to scale early, not proof of enough capacity. A waiting room has to limit how many visitors enter per second, and a planned minimum number of replicas has to match that limit.

## Data

Page views come from the [Wikimedia Analytics API](https://doc.wikimedia.org/generated-data-platform/aqs/analytics-api/documentation/access-policy.html): Wikimedia Foundation, [CC0 1.0](https://creativecommons.org/publicdomain/zero/1.0/), hourly, `agent=user`.

- **Snapshot by default.** The demo, the tests and the service image use only the page views stored in `data/` and contact nobody. The service moves them forward by whole weeks to today and says so: `ticket_forecast_replay` is 1. In a replay the age limits for traffic data and model cannot fire, because the data never gets older; the limits for the shop's events and for the forecast itself still do.
- **Live data needs `--live` and `USER_AGENT`.** Wikimedia [asks for](https://foundation.wikimedia.org/wiki/Policy:Wikimedia_Foundation_User-Agent_Policy) contact information in it. Without it, live mode refuses to start.
- **Rate.** The [limit](https://www.mediawiki.org/wiki/Wikimedia_APIs/Rate_limits) is 200 requests per minute with a proper User-Agent. The collector sends one at a time, waits a second between them and obeys `Retry-After`.
- **Late data.** Hours arrived about 3 hours late when I measured it, so every run asks again for the last 3 days.

## Operations

| Task | How |
|---|---|
| Train monthly | `make train`, or the `train` image. Exit code 3 means that a model was rejected |
| Roll back | `make rollback SITE=uk.wikipedia.org VERSION=<directory in models/SITE/>`, no restart needed |
| Ship models inside the image | `make train bundle` |
| Watch live traffic | `USER_AGENT='name/1.0 (contact)' make live`, metrics on http://localhost:8000 |

| Alert | Fires when |
|---|---|
| `TrafficAboveForecast`, `TrafficBelowForecast` | 3 hours in a row are more than 20% outside the range |
| `ForecastModelDrifted` | The 7-day error is over 1.4 times that of the best simple forecast |
| `ForecastModelStale` | The training data is older than 45 days |
| `TrafficDataLate`, `ForecastJobFailing`, `ForecastExporterDown`, `TicketForecastMissing` | The pipeline itself has a problem |

On the test months, the first two would have fired 3, 1, 8 and 13 times in half a year for the four sites, and drift never.

## Design decisions

- **Nothing from the future.** A test rewrites all traffic after the forecast time and checks that no input changes. Each test month is forecast by a model that ends the hour before it.
- **The model corrects a simple forecast** instead of replacing it. If it learned nothing, the result would be last week's shape, not nonsense.
- **Calibrated ranges.** Raw quantile trees held only 72% to 77% on the months used for choosing the settings. The last 28 days before training ends are kept back to widen the range.
- **The gate:** at least 5% better than the best simple forecast, and 70% to 90% of the hours inside the range. A rejected model is stored, never served.
- **Models are plain numbers** in an `.npz` file, read without pickle, so loading one cannot run code. The service needs no scikit-learn: 410 MB unpacked instead of 698 MB, and about 60 MB of memory.
- **p90 values are added up** for ordinary traffic and every opening. That overstates the total, which is the cheaper mistake.
- **Pull, not push.** Metrics are computed values with an age. If the job hangs, the age keeps growing and the forecast expires.

## Tests

- `make test`: ruff, unit tests and `promtool` alert tests. The collector and the shop's API are replaced by local servers. Every way to lose trust in the forecast has a test.
- `make e2e`: the whole stack in containers that are read-only, without capabilities and not root. It releases a second model, rolls back without a restart, checks that the forecast rises before a sale opens, freezes the shop and checks that the forecast disappears and returns.

CI runs both on amd64 and arm64, and scans the service image.

## Known limits

- The size of a sale opening is a guess until it is fitted on real openings. Do not rely on it for a real sale.
- An unknown artist and a star with the same number of seats get the same forecast. The spread between p50 and p90 is all the service knows about popularity.
- If the shop does not send `seats` and the service restarts during a sale, it sees only the seats that are left and forecasts too little.
- Wikipedia readers are not ticket buyers. Replace the data with your own request counts as soon as you have a few months of them.
- Holidays are unknown to the model.
- The metrics endpoint has no authentication. Keep it inside the cluster.
