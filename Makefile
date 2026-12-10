# KPI Pulse developer tasks. Run `make help` to list them.
BIN      := bin/kpipulse
PKG      := ./cmd/kpipulse
EVENTS   := events.ndjson
IMAGE    := kpipulse:latest
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -s -w -X main.version=$(VERSION)
FUZZTIME ?= 20s

.PHONY: help build test race cover bench fuzz lint fmt demo generate replay report eval docker compose clean

help: ## list targets
	@grep -E '^[a-z]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*## "}{printf "  %-9s %s\n",$$1,$$2}'

build: ## compile bin/kpipulse with the version stamped in
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN) $(PKG)

test: ## unit and integration tests
	go test ./...

race: ## tests with the race detector
	go test -race -count=1 ./...

cover: ## race tests with a coverage summary (coverage.out)
	go test -race -count=1 -coverprofile=coverage.out -covermode=atomic ./...
	@go tool cover -func=coverage.out | tail -1

bench: ## micro and pipeline benchmarks
	go test -run '^$$' -bench . -benchmem ./internal/...

fuzz: ## fuzz the KPI formula parser for FUZZTIME (default 20s)
	go test -run '^$$' -fuzz FuzzParse -fuzztime $(FUZZTIME) ./internal/expr

lint: ## gofmt, go vet and staticcheck (if installed)
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...
	@if command -v staticcheck >/dev/null; then staticcheck ./...; else echo "staticcheck not installed; skipped"; fi

fmt: ## format all Go files
	gofmt -w .

demo: build ## live dashboard with simulated traffic on http://localhost:8080
	$(BIN) serve -simulate -speed 100ms -data ./data

generate: build ## write 10 hours of simulated events to events.ndjson
	$(BIN) generate -out $(EVENTS) -minutes 600 -seed 42

replay: generate ## analyse events.ndjson and print the incident table
	$(BIN) replay -file $(EVENTS)

report: generate ## write report.md and a self-contained report.html
	$(BIN) replay -file $(EVENTS) -format markdown > report.md
	$(BIN) replay -file $(EVENTS) -format html > report.html
	@echo "wrote report.md and report.html"

eval: build ## throughput and precision/recall/F1 against ground truth
	$(BIN) bench -seeds 10 -minutes 600

docker: ## build the container image
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

compose: ## run the demo with docker compose
	docker compose up --build

clean: ## remove build outputs (keeps ./data)
	rm -f $(BIN) $(EVENTS) report.md report.html coverage.out
