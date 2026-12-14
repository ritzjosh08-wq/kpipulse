# syntax=docker/dockerfile:1
# KPI Pulse: one static binary on distroless, non-root.
#
#   docker build --build-arg VERSION=$(git describe --tags --always) -t kpipulse .
#   docker run -p 8080:8080 kpipulse                 # demo shop on, data in memory
#   docker run -p 8080:8080 -e KPIPULSE_DEMO=false kpipulse   # bring your own data
#
# Render and Fly.io build this file as is (render.yaml, fly.toml). Render
# passes service environment variables as build args, which is how
# RENDER_GIT_COMMIT stamps the version there. Never declare a secret such as
# ANTHROPIC_API_KEY as an ARG: it would be baked into the image.

FROM golang:1.22 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=""
ARG RENDER_GIT_COMMIT=""
RUN v="${VERSION:-${RENDER_GIT_COMMIT:-dev}}" \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${v}" -o /out/kpipulse ./cmd/kpipulse \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kpigen ./cmd/kpigen \
 && mkdir -p /out/data

# distroless/static has CA certificates (for the Claude API and webhooks)
# and tzdata, no shell, and runs as uid 65532 with the :nonroot tag.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kpipulse /out/kpigen /usr/local/bin/
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
# The demo shop streams by default so a fresh container shows something.
# PORT (set by Render, Fly.io and others) overrides the listen port.
ENV KPIPULSE_DEMO=true \
    PORT=8080
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s CMD ["/usr/local/bin/kpipulse", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/kpipulse"]
