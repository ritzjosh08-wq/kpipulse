# ADR 0010: CLI, packaging and CI

- Status: accepted
- Step: 10

## Context

The engine has to be easy to try (one command), easy to evaluate (numbers a
reviewer can reproduce), and easy to deploy (one small, hardened artifact).
Every claim in the README must come from a command anyone can run.

## Decision

- **One binary, five subcommands.**
  - `serve` runs the engine, API and dashboard, with optional `-data`
    (WAL + snapshots), `-alerts` (rules + webhooks), `-api-key`, `-rate`,
    `-cors`, `-simulate` and `-debug` (debug logs + pprof).
    The config file is hot-reloaded. Defaults can come from `KPIPULSE_*`
    environment variables so containers need no flags.
  - `replay` analyses an NDJSON file offline into text, markdown, JSON or a
    **self-contained HTML report**: inline SVG, no scripts or external
    assets, light/dark aware, print friendly.
  - `generate` writes simulated events with scripted incidents.
  - `bench` runs `internal/eval` over N seeds and prints throughput and
    point P/R/F1, detection, cause and drill-down accuracy, and false
    incidents, so the README's accuracy table is reproducible with one
    command.
  - `version` prints the version, which is stamped with
    `-ldflags -X main.version` from `git describe`.
- **Makefile** as the developer entry point: build, test, race, cover,
  bench, fuzz, lint, demo, replay, report, eval, docker, compose. `clean`
  never deletes `./data`.
- **Container**: multi-stage build into `distroless/static:nonroot` (~10 MB,
  no shell, non-root, read-only root filesystem in compose). State lives in a
  `/data` volume; the example config is mounted read-only so edits hot-reload.
- **CI** (GitHub Actions):
  - lint: gofmt, vet, staticcheck;
  - test matrix on Go 1.22 and stable: race + coverage, plus a 15 s fuzz
    smoke test of the formula parser;
  - build: version-stamped binary, end-to-end replay asserting all three
    scripted causes, HTML report artifact, bench;
  - docker: image build plus a container smoke test against `/readyz` and
    `/api/kpis`.
  - Runs on the same ref cancel each other.

## Consequences

- A reviewer can go from clone to a live dashboard with `make demo`, or to
  the accuracy numbers with `make eval`, without installing anything but Go.
- staticcheck is fetched in CI with `go run …@latest`. That keeps go.mod
  dependency-free, but it means CI lint results can change when staticcheck
  releases.
- The HTML report embeds every point of every KPI. Fine for days of
  minute buckets; months would need downsampling.
