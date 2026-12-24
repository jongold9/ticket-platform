"""Stand-in for the shop's GET /events: a sale opens 6 minutes after the start, then every 20."""

import datetime as dt
import json
import time
from http.server import BaseHTTPRequestHandler, HTTPServer

STARTED = time.time()
FIRST = 360


def stamp(seconds):
    return dt.datetime.fromtimestamp(seconds, dt.UTC).isoformat()


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        opened = max(0, int((time.time() - STARTED - FIRST) // 1200))
        events = [
            {
                "id": number + 1,
                "name": f"Concert {number + 1}",
                "price_cents": 4500,
                "sale_starts_at": stamp(STARTED + FIRST + 1200 * number),
                "starts_at": stamp(STARTED + 60 * 86400),
                "seats": 2000,
                "free_seats": 2000,
            }
            for number in range(opened + 2)
        ]
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(events).encode())


if __name__ == "__main__":
    HTTPServer(("", 8080), Handler).serve_forever()
