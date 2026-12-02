# syntax=docker/dockerfile:1

# ---- build -----------------------------------------------------------------
FROM golang:1.27-alpine AS build

WORKDIR /src

# Cache module downloads separately from source changes.
COPY go.mod ./
RUN go mod download

COPY . .

ARG VERSION=dev
ENV CGO_ENABLED=0 GOOS=linux
RUN go build \
    -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/gateway ./cmd/gateway

# ---- runtime ---------------------------------------------------------------
# distroless/static ships the CA bundle needed for HTTPS upstreams and runs as
# a non-root user by default.
FROM gcr.io/distroless/static:nonroot

COPY --from=build /out/gateway /gateway

EXPOSE 8000
USER nonroot:nonroot

# distroless has no shell, curl or wget, so the binary probes itself:
# -healthcheck exits 0 only when /healthz answers 200. Compose can override
# this block; the exec form is required because there is no shell to run.
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/gateway", "-healthcheck"]

ENTRYPOINT ["/gateway"]
