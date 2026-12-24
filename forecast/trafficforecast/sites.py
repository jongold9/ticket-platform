"""The sites to forecast."""

from typing import NamedTuple


class Site(NamedTuple):
    timezone: str  # where most readers live
    # Page views per hour one replica can serve, normally the result of a load test.
    # These are invented, chosen to give fleets of about 5 to 30 replicas.
    replica_capacity: int


SITES = {
    "de.wikipedia.org": Site("Europe/Berlin", 150_000),
    "en.wikipedia.org": Site("UTC", 500_000),  # read worldwide
    "ja.wikipedia.org": Site("Asia/Tokyo", 150_000),
    "uk.wikipedia.org": Site("Europe/Kyiv", 10_000),
}
