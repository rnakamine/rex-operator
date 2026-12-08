# Activity agent sidecar. It drives the rex CLI, so it ships the rex binary.
# Build from the repository root: docker build -f images/agent/Dockerfile .
ARG BASE_IMAGE=golang:1.27
FROM ${BASE_IMAGE} AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY internal/ internal/
COPY cmd/agent/ cmd/agent/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -o agent ./cmd/agent

FROM debian:trixie-slim
ARG REX_CHANNEL=stable
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel "${REX_CHANNEL}" \
 && apt-get purge -y curl && apt-get autoremove -y \
 && rm -rf /var/lib/apt/lists/*
COPY --from=builder /workspace/agent /usr/local/bin/agent
ENV REX_AUTOSTART=0
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/agent"]
