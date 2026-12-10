# KPI Pulse developer tasks. Run `make help` to list them.
BIN      := bin/kpipulse
PKG      := ./cmd/kpipulse
EVENTS   := events.ndjson
IMAGE    := kpipulse:latest

.PHONY: help build test race vet fmt bench demo generate replay report docker clean

help: ## list targets
	@grep -E '^[a-z]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*## "}{printf "  %-10s %s\n",$$1,$$2}'

build: ## compile the binary into bin/
	go build -trimpath -ldflags="-s -w" -o $(BIN) $(PKG)

test: ## run unit tests
	go test ./...

race: ## run tests with the race detector
	go test -race ./...

vet: ## static checks: gofmt + go vet
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go vet ./...

fmt: ## format all Go files
	gofmt -w .

bench: ## pipeline and detector benchmarks
	go test -run '^$$' -bench . -benchmem ./internal/engine/ ./internal/detect/ ./internal/expr/

demo: build ## live dashboard with simulated traffic on http://localhost:8080
	$(BIN) serve -simulate -speed 250ms

generate: build ## write 10 hours of simulated events to events.ndjson
	$(BIN) generate -out $(EVENTS) -minutes 600 -seed 42

replay: generate ## analyse events.ndjson and print the incident table
	$(BIN) replay -file $(EVENTS)

report: generate ## write a markdown stakeholder report to report.md
	$(BIN) replay -file $(EVENTS) -format markdown > report.md
	@echo "wrote report.md"

docker: ## build the container image
	docker build -t $(IMAGE) .

clean: ## remove build outputs
	rm -f $(BIN) $(EVENTS) report.md
