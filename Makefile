# KPI Pulse developer tasks. `make help` lists them.
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -s -w -X main.version=$(VERSION)
IMAGE    ?= kpipulse:latest
COMPOSE  := docker compose -f deploy/docker-compose.yml
ADDR     ?= :8080
DATA     ?= ./data
RATE     ?= 200000
FUZZTIME ?= 20s

.PHONY: help build run test cover bench fuzz lint demo demo-local loadtest docker clean eval eval-update-baseline eval-data eval-nab

help: ## list targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*## "}{printf "  %-11s %s\n",$$1,$$2}'

build: ## compile bin/kpipulse, bin/kpigen and bin/kpieval
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/kpipulse ./cmd/kpipulse
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/kpigen ./cmd/kpigen
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/kpieval ./cmd/kpieval

run: build ## run kpipulse on ADDR with state in DATA
	bin/kpipulse -addr $(ADDR) -data-dir $(DATA)

test: ## gofmt check, vet, and race tests with coverage (coverage.out)
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...
	go test -race -count=1 -coverprofile=coverage.out -covermode=atomic ./...
	@go tool cover -func=coverage.out | tail -1

bench: ## benchmarks for detectors, ring buffer, windows, ingest, WAL, metrics
	go test -run '^$$' -bench . -benchmem ./internal/...

fuzz: ## fuzz the NDJSON parsers for FUZZTIME each
	go test -run '^$$' -fuzz '^FuzzDecodeNDJSON$$' -fuzztime $(FUZZTIME) ./internal/ingest
	go test -run '^$$' -fuzz '^FuzzFastParse$$' -fuzztime $(FUZZTIME) ./internal/ingest

lint: ## gofmt, vet and staticcheck (if installed)
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...
	@if command -v staticcheck >/dev/null; then staticcheck ./...; else echo "staticcheck not installed; skipped"; fi

demo: ## the payment-outage demo in Docker: kpipulse + kpigen on http://localhost:8080
	$(COMPOSE) up --build

demo-local: build ## built-in demo mode without Docker: open http://localhost:8080/settings and trigger an incident
	bin/kpipulse -addr $(ADDR) -demo

loadtest: build ## push RATE points/s for 20 s and print throughput and detection latency
	@bin/kpipulse -config deploy/loadtest.json -addr 127.0.0.1:18080 -log-level warn & pid=$$!; \
	trap "kill $$pid" EXIT INT TERM; sleep 1; \
	bin/kpigen -mode load -target http://127.0.0.1:18080 -rate $(RATE) -duration 20s -workers 16 -batch 2000

docker: ## build the container image
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

eval: ## replay the labelled datasets, write docs/eval, fail if F1 or root-cause top-1 fell >0.02 below the baseline
	go run ./cmd/kpieval -tune -out docs/eval -check

eval-update-baseline: ## accept the current accuracy as docs/eval/baseline.json (review the diff first)
	go run ./cmd/kpieval -tune -out docs/eval -update-baseline

eval-data: ## generate the labelled evaluation datasets into testdata/eval (24 seeds)
	go run ./cmd/kpigen -mode=eval -seed=1 -seeds=24 -out=testdata/eval

eval-nab: ## download the Numenta Anomaly Benchmark (MIT, not committed) into testdata/nab
	@test -d testdata/nab/.git || git clone --depth 1 https://github.com/numenta/NAB.git testdata/nab

clean: ## remove build outputs (keeps DATA)
	rm -rf bin coverage.out $(DATA)-demo
