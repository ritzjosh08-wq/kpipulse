# syntax=docker/dockerfile:1
# Build from the repository root:  docker build -f deploy/Dockerfile -t kpipulse .

FROM golang:1.22 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/kpipulse ./cmd/kpipulse \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kpigen ./cmd/kpigen \
 && mkdir -p /out/data

# distroless/static has CA certificates and tzdata, no shell, and runs as
# uid 65532 with the :nonroot tag.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kpipulse /out/kpigen /usr/local/bin/
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/kpipulse"]
CMD ["-addr", ":8080", "-data-dir", "/data"]
