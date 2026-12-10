# syntax=docker/dockerfile:1

# ---- build stage: static binary, no cgo ----
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kpipulse ./cmd/kpipulse

# ---- runtime stage: distroless, non-root, ~10 MB ----
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/kpipulse /kpipulse
COPY configs/kpis.example.json /etc/kpipulse/kpis.json
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/kpipulse"]
CMD ["serve", "-addr", ":8080", "-config", "/etc/kpipulse/kpis.json", "-simulate"]
