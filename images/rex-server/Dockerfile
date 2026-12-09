# rex-server: the Rex server that clients connect to, the activity agent, and
# rexsession-shell, the login shell of every pane.
# Build from the repository root: docker build -f images/rex-server/Dockerfile .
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
COPY cmd/rexsession-shell/ cmd/rexsession-shell/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -o bin/ ./cmd/agent ./cmd/rexsession-shell

FROM debian:trixie-slim
ARG REX_CHANNEL=stable
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl bash tini locales \
 && sed -i 's/^# *\(en_US.UTF-8\)/\1/' /etc/locale.gen && locale-gen \
 && curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel "${REX_CHANNEL}" \
 && rex version \
 && rm -rf /var/lib/apt/lists/*
COPY --from=builder /workspace/bin/agent /workspace/bin/rexsession-shell /usr/local/bin/
COPY images/rex-server/rex-server-start /usr/local/bin/rex-server-start
RUN groupadd -g 1000 rex \
 && useradd -m -u 1000 -g 1000 -s /usr/local/bin/rexsession-shell rex \
 && mkdir -p /run/rex && chown rex:rex /run/rex
ENV LANG=en_US.UTF-8 \
    SHELL=/usr/local/bin/rexsession-shell \
    REX_RUNTIME_DIR=/run/rex \
    REX_AUTOSTART=0
USER 1000:1000
WORKDIR /home/rex
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["/usr/local/bin/rex-server-start"]
