import argparse
import json
import os
import shutil
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import numpy as np
import pandas as pd
import pytest
from prometheus_client import CollectorRegistry

from trafficforecast import collect, exporter, openings, registry, shop

NAME = "uk.wikipedia.org"
MINUTE = pd.Timedelta(minutes=1)


@pytest.fixture(scope="session")
def models(trained, tmp_path_factory):
    root = tmp_path_factory.mktemp("shop-models")
    shutil.copytree(trained[0], root / NAME)
    openings.train(root / "openings")
    return root


class Setup:
    def __init__(self, root, series, monkeypatch):
        self.root, self.series = root, series
        self.now = pd.Timestamp("2025-12-12T10:55")
        monkeypatch.setattr(collect, "utc_now", lambda: self.now.to_pydatetime())
        self.job = exporter.SiteJob(NAME, root, exporter.Metrics(), lambda: self.now)
        self.shop = shop.ShopForecast(
            self.job, root / "openings", scale=2.0, opening_scale=1.0, lead=10, max_age=5 * MINUTE
        )
        self.registry = CollectorRegistry()
        self.registry.register(self.shop)
        self.traffic()
        self.shop.set_events({}, self.now)

    def traffic(self):
        exporter.run_once(self.job, lambda: self.series[self.series.index < "2025-12-12T08:00"])

    def rate(self, quantile="0.9"):
        return self.registry.get_sample_value(
            "ticket_forecast_requests_per_second", {"quantile": quantile}
        )

    def update(self):
        self.shop.update(self.now)
        return self.rate()

    def withdrawn(self):
        made = self.registry.get_sample_value("ticket_forecast_generated_timestamp_seconds")
        ready = self.registry.get_sample_value("ticket_forecast_ready")
        return self.rate() is None and self.rate("0.5") is None and made is None and ready == 0


@pytest.fixture
def setup(models, series, tmp_path, monkeypatch):
    shutil.copytree(models, tmp_path / "models")
    return Setup(tmp_path / "models", series, monkeypatch)


def test_ordinary_traffic_is_scaled_and_covers_the_lead_time(setup):
    # At 10:55 a lead of 10 minutes reaches into the hour from 11:00.
    views = setup.job.next_day.loc[["2025-12-12T10:00", "2025-12-12T11:00"], 0.9].max()
    assert setup.update() == pytest.approx(views / 3600 * 2.0)
    assert 0 < setup.rate("0.5") <= setup.rate("0.9")
    made = setup.registry.get_sample_value("ticket_forecast_generated_timestamp_seconds")
    assert made == setup.now.tz_localize("UTC").timestamp()


def test_opening_is_visible_before_it_happens(setup):
    ordinary = setup.update()
    opening = setup.now + 9 * MINUTE
    setup.shop.set_events({1: (opening, 5000)}, setup.now)
    assert setup.update() > ordinary * 5
    setup.shop.set_events({1: (setup.now + 120 * MINUTE, 5000)}, setup.now)
    assert setup.update() == pytest.approx(ordinary)
    setup.shop.set_events({1: (setup.now - 120 * MINUTE, 5000)}, setup.now)
    assert setup.update() == pytest.approx(ordinary)


def test_openings_at_the_same_time_add_up(setup):
    ordinary = setup.update()
    opening = setup.now + 5 * MINUTE
    setup.shop.set_events({1: (opening, 3000)}, setup.now)
    one = setup.update() - ordinary
    setup.shop.set_events({1: (opening, 3000), 2: (opening, 3000)}, setup.now)
    assert setup.update() - ordinary == pytest.approx(2 * one, rel=0.01)


def test_sold_seats_do_not_shrink_the_rush(setup):
    opening = setup.now + MINUTE
    setup.shop.set_events({1: (opening, 5000)}, setup.now)
    before = setup.update()
    setup.shop.set_events({1: (opening, 10)}, setup.now)
    assert setup.update() == before


def remove_model(s):
    (s.root / NAME / "current").unlink()


def reject_model(s):
    """The pointer names a version that did not pass the gate."""
    root = s.root / NAME
    shutil.copytree(root / registry.current(root), root / "weak")
    path = root / "weak" / "metadata.json"
    path.write_text(json.dumps(json.loads(path.read_text()) | {"gate_failures": ["too weak"]}))
    (root / "current").write_text("weak\n")
    s.traffic()


def remove_opening_rule(s):
    (s.root / "openings" / "current").unlink()


def age_model(s):
    s.job.trained_until -= pd.Timedelta(days=60)


def lose_traffic_data(s):
    s.now += pd.Timedelta(hours=30)
    s.shop.set_events({}, s.now)


def lose_events(s):
    s.now += 6 * MINUTE


def break_forecast(s):
    s.job.next_day[:] = np.nan


@pytest.mark.parametrize(
    "failure",
    [
        remove_model,
        reject_model,
        remove_opening_rule,
        age_model,
        lose_traffic_data,
        lose_events,
        break_forecast,
    ],
)
def test_forecast_is_withdrawn_not_guessed(setup, failure):
    assert setup.update() > 0
    failure(setup)
    setup.update()
    assert setup.withdrawn()


def test_no_model_from_the_start(setup, tmp_path):
    job = exporter.SiteJob(NAME, tmp_path / "empty", exporter.Metrics(), lambda: setup.now)
    exporter.run_once(job, lambda: setup.series)
    setup.shop.job = job
    setup.update()
    assert setup.withdrawn()


def test_forecast_comes_back(setup):
    lose_events(setup)
    setup.update()
    assert setup.withdrawn()
    setup.shop.set_events({}, setup.now)
    assert setup.update() > 0


def test_result_of_a_hung_loop_expires(setup):
    assert setup.update() > 0
    setup.now += 6 * MINUTE  # and no further update
    assert setup.withdrawn()


def serve(body):
    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    server = HTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.handle_request, daemon=True).start()
    return f"http://127.0.0.1:{server.server_port}/events"


EVENT = {
    "id": 7,
    "price_cents": 100,
    "sale_starts_at": "2026-01-01T12:00:00+02:00",
    "starts_at": "2026-02-01T18:00:00Z",
    "free_seats": 50,
}


def test_restart_during_a_sale(setup):
    """A new process that has never seen the full hall must forecast the same as the old one."""
    opening = (setup.now + 2 * MINUTE).tz_localize("UTC").isoformat()
    before = EVENT | {"sale_starts_at": opening, "seats": 5000, "free_seats": 5000}
    setup.shop.set_events(shop.fetch_events(serve(json.dumps([before]).encode())), setup.now)
    setup.update()

    setup.now += 4 * MINUTE  # the sale is on and nearly sold out
    during = json.dumps([before | {"free_seats": 40}]).encode()
    setup.shop.set_events(shop.fetch_events(serve(during)), setup.now)
    expected = setup.update()

    restarted = shop.ShopForecast(
        setup.job,
        setup.root / "openings",
        scale=2.0,
        opening_scale=1.0,
        lead=10,
        max_age=5 * MINUTE,
    )
    restarted.set_events(shop.fetch_events(serve(during)), setup.now)
    assert restarted.compute(setup.now)[0.9] == pytest.approx(expected)
    restarted.events = {}
    assert restarted.compute(setup.now)[0.9] < expected / 2  # the opening does matter here


def test_opening_scale_leaves_ordinary_traffic_alone(setup):
    # Opening in 5 minutes, in the same hour, so that both parts are easy to separate.
    setup.now -= 30 * MINUTE
    setup.shop.set_events({}, setup.now)
    ordinary = setup.update()
    setup.shop.set_events({1: (setup.now + 5 * MINUTE, 5000)}, setup.now)
    full = setup.update() - ordinary
    setup.shop.opening_scale = 0.1
    assert setup.update() - ordinary == pytest.approx(0.1 * full)


def test_hall_larger_than_the_simulated_ones_is_logged(setup, caplog):
    setup.shop.set_events({1: (setup.now, 20_000), 2: (setup.now, 200_000)}, setup.now)
    setup.shop.set_events({2: (setup.now, 200_000)}, setup.now)
    assert [r.args[0] for r in caplog.records if "opening rule" in r.message] == [2]


def test_events_are_read_in_utc():
    events = shop.fetch_events(serve(json.dumps([EVENT]).encode()))
    assert events == {7: (pd.Timestamp("2026-01-01T10:00"), 50)}


@pytest.mark.parametrize(
    "change",
    [
        {"free_seats": -1},
        {"free_seats": "9"},
        {"seats": None},
        {"seats": -1},
        {"sale_starts_at": "2026-01-01T12:00:00"},
    ],
)
def test_unexpected_events_are_refused(change):
    with pytest.raises(ValueError, match="number of seats|time zone"):
        shop.fetch_events(serve(json.dumps([EVENT | change]).encode()))


def test_replay_never_runs_out(setup):
    last = pd.Timestamp("2026-12-22T23:00")
    setup.now = pd.Timestamp("2026-12-23T10:20")
    clock = shop.replay_clock(last)
    for days in (0, 7, 14, 100, 2000):  # one service that is never restarted
        setup.now = pd.Timestamp("2026-12-23T10:20") + pd.Timedelta(days=days, hours=5)
        shifted = clock()
        assert last - pd.Timedelta(days=15) < shifted <= last
        assert (setup.now - shifted) % pd.Timedelta(days=7) == pd.Timedelta(0)


def test_replay_makes_a_new_forecast_when_it_jumps_back(setup, tmp_path):
    setup.series.to_csv(tmp_path / f"{NAME}.csv", index_label="hour", header=["views"])
    problems = []
    shift = pd.Timedelta(0)

    class Stop:
        rounds = 0

        def is_set(self):
            return self.rounds == 2

        def wait(self, _):
            nonlocal shift
            problems.append(setup.shop.problem)
            self.rounds, shift = self.rounds + 1, pd.Timedelta(days=7)

    setup.job.clock = lambda: setup.now - shift
    arguments = argparse.Namespace(
        data=tmp_path,
        site=NAME,
        live=False,
        traffic_interval=900,
        interval=0,
        events_url=serve(b"[]"),
    )
    shop.run(setup.shop, arguments, Stop())
    assert problems == [None, None]


@pytest.mark.parametrize("module", ["shop", "exporter", "collect"])
def test_live_mode_refuses_to_start_without_contact_information(module, tmp_path):
    environment = {k: v for k, v in os.environ.items() if k != "USER_AGENT"}
    arguments = ["--data", str(tmp_path)]
    if module != "collect":  # which only downloads
        arguments += ["--live", "--port", "0", "--models", str(tmp_path)]
    result = subprocess.run(
        [sys.executable, "-m", f"trafficforecast.{module}", *arguments],
        check=False,
        env=environment,
        capture_output=True,
        text=True,
        timeout=60,
    )
    assert result.returncode != 0
    assert "Wikimedia's policy" in result.stderr


@pytest.mark.parametrize("replay", [True, False])
def test_a_replay_says_so(setup, replay):
    setup.shop.replay = replay
    assert setup.registry.get_sample_value("ticket_forecast_replay") == float(replay)
