# syntax=docker/dockerfile:1

# ---- build: static binary, no cgo, version stamped in ----
FROM golang:1.22-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/kpipulse ./cmd/kpipulse \
 && mkdir -p /out/data

# ---- runtime: distroless static, non-root, ~10 MB ----
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kpipulse /kpipulse
COPY --from=build --chown=nonroot:nonroot /out/data /data
COPY configs/kpis.example.json /etc/kpipulse/kpis.json
USER nonroot:nonroot
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["/kpipulse"]
CMD ["serve", "-addr", ":8080", "-config", "/etc/kpipulse/kpis.json", "-data", "/data"]
