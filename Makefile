CLUSTER      := ticket-platform
IMAGE        := ghcr.io/jongold9/ticket-platform
KEDA_VERSION := 2.21.2
POSTGRES     := postgres:18-alpine@sha256:8b91ad9fee480dd9c050dd82285299bd6922db2a7cf19afb00fdb936ec561ce5
GO           := golang:1.26-bookworm@sha256:d82c8c8dab5c865232fec0667bc1d1e7796800739ec1cac0c9ba88dd744adeb0
PROMETHEUS   := prom/prometheus:v3.17.0@sha256:a6f2ddb4d32d78318cb4b13444db5bc15121785be19b74599ae1067a9a20761c
HELM_IMAGE   := alpine/helm:4.3.3
KUBECONFORM  := ghcr.io/yannh/kubeconform:v0.8.0
# Its own Docker network, so that clusters of other projects are not affected.
export KIND_EXPERIMENTAL_DOCKER_NETWORK := ticket-platform
# Always target the kind cluster, never whatever context is currently active.
KUBECTL      := kubectl --context kind-$(CLUSTER)
HELM         := helm --kube-context kind-$(CLUSTER)
IN_REPO      := docker run --rm -v "$(CURDIR):/src:ro" -w /src

.PHONY: up cluster images keda platform shop forecast demo grafana e2e opening million capacity down test test-shop test-config

up: cluster images keda platform shop forecast ## Everything, locally, in kind

cluster:
	kind get clusters | grep -qx $(CLUSTER) || kind create cluster --name $(CLUSTER) --config cluster/kind.yaml --wait 2m

images:
	docker build -q -t $(IMAGE):local shop
	docker build -q -t ticket-platform/crowd:local load/crowd

# Trains on the stored snapshot, in a container. Rejected models are not served.
forecast/models: $(wildcard forecast/trafficforecast/*.py) $(wildcard forecast/data/*)
	docker build -q --target train -t traffic-forecast-train:dev forecast
	mkdir -p $@ && chmod 777 $@
	docker run --rm -v "$(CURDIR)/forecast/data:/data:ro" -v "$(CURDIR)/$@:/models" traffic-forecast-train:dev \
		trafficforecast.train --data /data --models /models --until 2026-12-01
	touch $@

keda:
	$(HELM) upgrade --install keda keda --repo https://kedacore.github.io/charts --version $(KEDA_VERSION) \
		--namespace keda --create-namespace --wait --timeout 10m

platform: ## Namespaces, secrets, Prometheus and Grafana
	$(KUBECTL) apply -f cluster/namespaces.yaml
	cluster/secrets.sh | $(KUBECTL) apply -f -
	$(KUBECTL) apply -k monitoring
	$(KUBECTL) -n monitoring rollout status deploy/prometheus --timeout 10m
	$(KUBECTL) -n monitoring rollout status deploy/grafana --timeout 10m

# The tag comes from the content, so the pods restart exactly when the image has changed.
shop:
	tag=$$(docker image inspect -f '{{.Id}}' $(IMAGE):local | cut -c8-19) && \
	docker tag $(IMAGE):local $(IMAGE):$$tag && \
	kind load docker-image $(IMAGE):$$tag --name $(CLUSTER) && \
	$(HELM) upgrade --install shop chart --namespace ticket-platform --set image.tag=$$tag $(ARGS) --wait --timeout 5m

forecast: forecast/models ## The forecast service, with snapshot and models inside its image
	docker build -q --target bundle -t ticket-platform/forecast:local forecast
	kind load docker-image ticket-platform/forecast:local --name $(CLUSTER)
	$(KUBECTL) apply -f cluster/forecast.yaml
	$(KUBECTL) -n forecast rollout restart deploy/ticket-forecast
	$(KUBECTL) -n forecast rollout status deploy/ticket-forecast --timeout 5m

demo: ## A sale that opens in a minute, and a link to buy
	@$(KUBECTL) -n ticket-platform exec deploy/shop -- /shop demo 1000 60 >/dev/null
	@echo "http://localhost:8080/#$$($(KUBECTL) -n ticket-platform exec deploy/shop -- /shop token demo-buyer)"

grafana:
	@echo "http://localhost:3000  user: admin  password: $$($(KUBECTL) -n monitoring get secret grafana -o jsonpath='{.data.GF_SECURITY_ADMIN_PASSWORD}' | base64 -d)"
	$(KUBECTL) -n monitoring port-forward svc/grafana 3000

e2e: ## Checks the running cluster from outside
	KUBECTL="$(KUBECTL)" ./e2e.sh

# The load tests are for an idle machine that does not fall asleep. They stop if the clock jumps.
opening: ## The same sale opening by load, by forecast and with a planned minimum; about 9 minutes per run
	$(MAKE) shop ARGS="-f load/opening.yaml"
	KUBECTL="$(KUBECTL)" load/opening.sh

million: ## A million buyers, 200,000 seats; about 15 minutes
	$(MAKE) shop ARGS="-f load/million.yaml"
	KUBECTL="$(KUBECTL)" load/million.sh

capacity: ## What 1 to 10 replicas can do; about 10 minutes
	$(MAKE) shop ARGS="-f load/million.yaml"
	KUBECTL="$(KUBECTL)" load/capacity.sh

down:
	kind delete cluster --name $(CLUSTER)

test: test-shop test-config ## Needs only Docker

# The database lives in memory and disappears when it is stopped.
test-shop:
	docker network create ticket-platform-test >/dev/null
	docker run --rm -d --name ticket-platform-test-db --network ticket-platform-test --tmpfs /var/lib/postgresql \
		-e POSTGRES_PASSWORD=test $(POSTGRES) -c max_connections=200 >/dev/null
	$(IN_REPO) --network ticket-platform-test -v ticket-platform-go:/go -v ticket-platform-go-build:/root/.cache \
		-e TEST_DATABASE_URL=postgres://postgres:test@ticket-platform-test-db/postgres $(GO) bash /src/shop/test.sh; \
	result=$$?; docker stop ticket-platform-test-db >/dev/null; docker network rm ticket-platform-test >/dev/null; exit $$result

test-config:
	$(IN_REPO)/monitoring --entrypoint promtool $(PROMETHEUS) check config --syntax-only prometheus.yml
	$(IN_REPO)/monitoring --entrypoint promtool $(PROMETHEUS) test rules rules.test.yml
	$(IN_REPO) $(HELM_IMAGE) lint --strict chart --set image.tag=test
	$(IN_REPO) $(HELM_IMAGE) template shop chart --set image.tag=test | \
		docker run --rm -i $(KUBECONFORM) -strict -summary -ignore-missing-schemas
	$(IN_REPO) $(KUBECONFORM) -strict -summary cluster/namespaces.yaml cluster/forecast.yaml \
		monitoring/prometheus.yaml monitoring/grafana.yaml monitoring/network.yaml
	@echo "Settings that would fail only during a sale must be refused:"
	$(IN_REPO) $(HELM_IMAGE) template shop chart --set image.tag=test --set autoscaling.maxReplicas=12 2>&1 | grep "database connections"
	$(IN_REPO) $(HELM_IMAGE) template shop chart --set image.tag=test --set shop.admitPerSecond=400 2>&1 | grep "replicas can serve"
