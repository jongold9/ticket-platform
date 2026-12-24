PYTHON ?= python3.14
VENV   := .venv
PY     := $(VENV)/bin/python

.PHONY: up e2e down train rollback live bundle test

up: ## Train, then replay December with Prometheus and Grafana
	docker compose up --build --detach

e2e: up ## The same, checked from outside, with a release and a rollback
	./e2e.sh

down:
	docker compose down --volumes

$(VENV)/.done: $(wildcard requirements*.txt)
	$(PYTHON) -m venv $(VENV)
	$(VENV)/bin/pip install -q --disable-pip-version-check -r requirements-dev.txt
	touch $@

train: $(VENV)/.done ## Evaluate and train on the stored snapshot
	$(PY) -m trafficforecast.train --until 2026-12-01

rollback: $(VENV)/.done ## make rollback SITE=uk.wikipedia.org VERSION=<directory in models/SITE/>
	$(PY) -m trafficforecast.train --site "$(SITE)" --promote "$(VERSION)"

live: $(VENV)/.done ## New data from Wikimedia, needs USER_AGENT; metrics on http://localhost:8000
	mkdir -p live && cp -n data/*.csv live/ || true
	$(PY) -m trafficforecast.exporter --live --data live

bundle: ## Service image with the snapshot and the models from models/ inside
	docker build --target bundle -t traffic-forecast:bundle .

test: $(VENV)/.done
	$(VENV)/bin/ruff check .
	$(VENV)/bin/ruff format --check .
	$(VENV)/bin/pytest -q
	docker run --rm -v "$(CURDIR)/monitoring:/m:ro" --entrypoint promtool \
		prom/prometheus:v3.17.0 test rules /m/alerts.test.yml
