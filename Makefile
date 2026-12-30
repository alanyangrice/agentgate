# Everyday commands. "make check" is what CI runs.

.PHONY: build test test-redis redis redis-down lint verify verify-redis load scale scale-learn scale-real soak model check run k8s-up k8s-verify k8s-down dashboards dashboards-demo dashboards-test dashboards-verify dashboards-down

build: ## Build both programs into bin/
	go build -o bin/ ./cmd/...

test: ## Unit and end-to-end tests, with the race detector
	go test -race -count=1 ./...

redis: ## Start a local Redis in Docker
	docker compose up -d --wait redis

redis-down: ## Stop the local Redis
	docker compose down

test-redis: ## All tests, including the ones that need Redis (run "make redis" first)
	REDIS_URL=redis://localhost:6379/0 go test -race -count=1 ./...

lint: ## Formatting, vet and golangci-lint
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed on:"; gofmt -l .; exit 1; }
	go vet ./...
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run

verify: ## Run the real programs and check the request path from outside
	scripts/local.sh verify

verify-redis: ## The same, through the Redis-backed waiting line (run "make redis" first)
	REDIS_URL=redis://localhost:6379/0 scripts/local.sh verify

load: ## Run the real programs under a k6 load test
	scripts/local.sh load

scale: ## Compare the scaling rules on simulated load (docs/autoscaling.md)
	go run ./cmd/scalesim

scale-learn: ## Train a model to say which quiet agents count, and compare it with the clock (docs/autoscaling-ml.md, three minutes)
	go run ./cmd/scalelearn -chart docs/autoscaling-ml.svg

scale-real: ## Play the same load against the simulator and the real programs, and compare (six minutes)
	SCALE_REAL=1 go test -count=1 -timeout 15m -v ./test/scale

soak: ## Kill the autoscaler, the gateway and servers at random under load, and count the servers left behind (SOAK=8m by default)
	SOAK=$${SOAK:-8m} go test -count=1 -timeout 0 -v -run TestNoServerIsLeftBehind ./test/scale

model: ## Check the model of two gateways sharing slots, in every order of steps (needs Java)
	scripts/model.sh

check: lint test verify load ## Everything CI runs, except the Redis tests and the model

k8s-up: ## Run everything on a local Kubernetes cluster (docs/kubernetes.md)
	scripts/k8s.sh up

k8s-verify: ## The same, then check it from outside, including replacing the gateway under load
	scripts/k8s.sh verify

k8s-down: ## Delete the local cluster
	scripts/k8s.sh down

dashboards: ## Start Prometheus and Grafana beside "make run" (docs/monitoring.md; needs Docker)
	scripts/monitoring.sh up

dashboards-demo: ## Run everything with an autoscaler and load until Ctrl-C, so that every panel moves
	scripts/monitoring.sh demo

dashboards-test: ## Check the Prometheus config and hold each alert to its limit
	scripts/monitoring.sh test

dashboards-verify: ## Run everything for three minutes and check every panel and alert from outside
	scripts/monitoring.sh verify

dashboards-down: ## Stop Prometheus and Grafana
	scripts/monitoring.sh down

run: ## Run the gateway and two fake model servers until Ctrl-C
	scripts/local.sh run
