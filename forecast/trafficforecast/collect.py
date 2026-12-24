"""Download hourly page views from the Wikimedia Analytics API into <data>/<site>.csv.

The file is also the cache: a run continues after the last stored hour and saves after every
request, so an interrupted download loses nothing.
"""

import argparse
import csv
import datetime as dt
import json
import os
import time
import urllib.error
import urllib.request
from pathlib import Path

from .sites import SITES

API = "https://wikimedia.org/api/rest_v1/metrics/pageviews/aggregate"
HOUR = dt.timedelta(hours=1)
CHUNK = dt.timedelta(days=180)
# Recent hours are asked for again, because they can arrive late or be corrected.
REFRESH = dt.timedelta(days=3)
MAX_WAIT = 300


class Client:
    def __init__(self, api=API, delay=1.0, tries=5, sleep=time.sleep):
        self.user_agent = os.environ.get("USER_AGENT", "").strip()
        if not self.user_agent:
            raise SystemExit(
                "Live data needs USER_AGENT. Wikimedia's policy asks for a name and contact "
                'information, for example "my-shop-forecast/1.0 (ops@example.com)". '
                "Without it, use the stored snapshot."
            )
        self.api, self.delay, self.tries, self.sleep = api, delay, tries, sleep

    def views(self, site, start, end):
        """{hour: views} from start to end, both included. Hours without data are left out."""
        path = f"{site}/all-access/user/hourly/{start:%Y%m%d%H}/{end:%Y%m%d%H}"
        self.sleep(self.delay)
        try:
            items = json.loads(self._get(f"{self.api}/{path}"))["items"]
        except urllib.error.HTTPError as error:
            if error.code == 404:  # The API's answer for "nothing loaded for these hours yet".
                return {}
            raise
        result = {}
        for item in items:
            hour = dt.datetime.strptime(item["timestamp"], "%Y%m%d%H")
            views = item["views"]
            if not start <= hour <= end or type(views) is not int or views < 0:
                raise ValueError(f"unexpected item: {item}")
            result[hour] = views
        return result

    def _get(self, url):
        request = urllib.request.Request(url, headers={"User-Agent": self.user_agent})
        for attempt in range(self.tries):
            try:
                with urllib.request.urlopen(request, timeout=60) as response:
                    return response.read()
            except urllib.error.HTTPError as error:
                if error.code not in (429, 503) or attempt == self.tries - 1:
                    raise
                asked = error.headers.get("Retry-After", "")
                wait = max(5 * 2**attempt, int(asked) if asked.isdigit() else 0)
                if wait > MAX_WAIT:
                    raise  # The server wants a long break: stop, a later run resumes.
                self.sleep(wait)


def read(path):
    with path.open(newline="") as file:
        return {
            dt.datetime.fromisoformat(row["hour"]): int(row["views"])
            for row in csv.DictReader(file)
        }


def write(path, rows):
    path.parent.mkdir(parents=True, exist_ok=True)
    lines = ["hour,views", *(f"{hour:%Y-%m-%dT%H}:00,{rows[hour]}" for hour in sorted(rows))]
    temporary = path.with_suffix(".tmp")
    temporary.write_text("\n".join(lines) + "\n")
    temporary.replace(path)  # Atomic: an interruption cannot leave half a file.


def full_hour(time_):
    return time_.replace(minute=0, second=0, microsecond=0)


def update(client, path, since, now):
    """Bring one site's file up to date. Returns all rows."""
    rows = read(path) if path.exists() else {}
    start = max(rows) - REFRESH if rows else full_hour(since)
    end = full_hour(now) - HOUR  # the last finished hour
    while start <= end:
        stop = min(start + CHUNK, end)
        rows |= client.views(path.stem, start, stop)
        if rows:
            write(path, rows)
        start = stop + HOUR
    return rows


def utc_now():
    return dt.datetime.now(dt.UTC).replace(tzinfo=None)


def main():
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--data", type=Path, default=Path("data"))
    parser.add_argument("--since", type=dt.datetime.fromisoformat, default="2024-07-01")
    args = parser.parse_args()
    client = Client()
    for site in SITES:
        rows = update(client, args.data / f"{site}.csv", args.since, utc_now())
        gaps = (max(rows) - min(rows)) // HOUR + 1 - len(rows)
        print(f"{site}: {len(rows)} hours, {min(rows)} to {max(rows)}, {gaps} missing")


if __name__ == "__main__":
    main()
