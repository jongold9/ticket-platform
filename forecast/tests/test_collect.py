import datetime as dt
import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest

from trafficforecast import collect

SITE = "de.wikipedia.org"
START = dt.datetime(2025, 1, 1)
HOUR = dt.timedelta(hours=1)


class FakeApi:
    """Local stand-in with invented views. `failures` are served first."""

    def __init__(self):
        self.failures, self.missing, self.requests, self.agents = [], set(), [], set()
        self.available_until = dt.datetime(2030, 1, 1)
        self.views = 100
        api = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                start, end = (
                    dt.datetime.strptime(part, "%Y%m%d%H") for part in self.path.split("/")[-2:]
                )
                api.requests.append((start, end))
                api.agents.add(self.headers["User-Agent"])
                if api.failures:
                    status, headers = api.failures.pop(0)
                    return self.answer(status, {}, headers)
                items = []
                while start <= min(end, api.available_until):
                    if start not in api.missing:
                        items.append({"timestamp": f"{start:%Y%m%d%H}", "views": api.views})
                    start += HOUR
                self.answer(200 if items else 404, {"items": items})

            def answer(self, status, body, headers=()):
                self.send_response(status)
                for name, value in dict(headers).items():
                    self.send_header(name, value)
                self.end_headers()
                self.wfile.write(json.dumps(body).encode())

            def log_message(self, *args):
                pass

        self.server = HTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()


@pytest.fixture
def api():
    fake = FakeApi()
    yield fake
    fake.server.shutdown()
    fake.server.server_close()


@pytest.fixture
def waits():
    return []


@pytest.fixture
def client(api, waits, monkeypatch):
    monkeypatch.setenv("USER_AGENT", "test/1.0 (ops@example.com)")
    return collect.Client(api.url, delay=1, sleep=waits.append)


def test_downloads_every_finished_hour_in_chunks(api, client, waits, tmp_path):
    path = tmp_path / f"{SITE}.csv"
    now = START + dt.timedelta(days=200, minutes=30)
    rows = collect.update(client, path, START, now)
    assert len(rows) == 200 * 24
    assert max(rows) == START + dt.timedelta(days=200) - HOUR  # the running hour is not asked for
    assert collect.read(path) == rows
    assert len(api.requests) == 2
    assert waits == [1, 1]
    assert api.agents == {"test/1.0 (ops@example.com)"}
    assert path.read_text().splitlines()[:2] == ["hour,views", "2025-01-01T00:00,100"]


def test_first_download_may_start_in_the_middle_of_an_hour(api, client, tmp_path):
    since = START + dt.timedelta(minutes=17, seconds=3)
    rows = collect.update(client, tmp_path / f"{SITE}.csv", since, since + dt.timedelta(days=2))
    assert min(rows) == START
    assert len(rows) == 48


def test_interrupted_download_continues(api, client, tmp_path):
    path = tmp_path / f"{SITE}.csv"
    now = START + dt.timedelta(days=400)
    client.tries = 1
    client.views(SITE, START, START)
    collect.update(client, path, START, START + dt.timedelta(days=180))
    api.failures = [(500, {})]
    with pytest.raises(OSError):
        collect.update(client, path, START, now)
    before = len(api.requests)
    assert len(collect.update(client, path, START, now)) == 400 * 24
    assert api.requests[before][0] == START + dt.timedelta(days=180) - HOUR - collect.REFRESH


def test_late_and_corrected_hours_are_picked_up(api, client, tmp_path):
    path = tmp_path / f"{SITE}.csv"
    now = START + dt.timedelta(days=10)
    late = now - dt.timedelta(hours=30)
    api.missing = {late}
    assert late not in collect.update(client, path, START, now)
    api.missing, api.views = set(), 200
    rows = collect.update(client, path, START, now)
    assert rows[late] == 200
    assert rows[now - HOUR] == 200
    assert rows[START] == 100  # old hours are left alone


def test_nothing_new_is_not_an_error(api, client, tmp_path):
    path = tmp_path / f"{SITE}.csv"
    collect.update(client, path, START, START + dt.timedelta(days=5))
    api.available_until = START
    rows = collect.update(client, path, START, START + dt.timedelta(days=5, hours=3))
    assert len(rows) == 5 * 24


def test_backs_off_and_honours_retry_after(api, client, waits):
    api.failures = [(429, {}), (429, {"Retry-After": "42"}), (503, {})]
    client.views(SITE, START, START)
    assert waits == [1, 5, 42, 20]


def test_gives_up_when_asked_to_wait_too_long(api, client, waits):
    api.failures = [(429, {"Retry-After": "86400"})]
    with pytest.raises(OSError):
        client.views(SITE, START, START)
    assert waits == [1]


@pytest.mark.parametrize("views", [-1, "12", None, 1.5])
def test_unexpected_values_are_refused(api, client, views):
    api.views = views
    with pytest.raises(ValueError, match="unexpected"):
        client.views(SITE, START, START)


@pytest.mark.parametrize("value", [None, "", "  "])
def test_no_live_data_without_contact_information(api, monkeypatch, value):
    monkeypatch.delenv("USER_AGENT", raising=False)
    if value is not None:
        monkeypatch.setenv("USER_AGENT", value)
    with pytest.raises(SystemExit, match="Wikimedia's policy"):
        collect.Client(api.url)
    assert not api.requests
