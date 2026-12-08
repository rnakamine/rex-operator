# Default RexSession image: Debian + Rex server + Claude Code.
# Custom images must provide: rex and git on PATH, /bin/sh, and a user with uid 1000.
FROM debian:trixie-slim

ARG REX_CHANNEL=stable
ARG CLAUDE_CODE_VERSION=latest

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git openssh-client tini \
      bash zsh less vim-tiny procps locales jq ripgrep unzip \
      nodejs npm \
 && sed -i 's/^# *\(en_US.UTF-8\)/\1/' /etc/locale.gen && locale-gen \
 && rm -rf /var/lib/apt/lists/*

RUN curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel "${REX_CHANNEL}" \
 && rex version

RUN npm install -g "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
 && npm cache clean --force \
 && claude --version

RUN groupadd -g 1000 rex \
 && useradd -m -u 1000 -g 1000 -s /bin/bash rex \
 && mkdir -p /workspace /run/rex \
 && chown rex:rex /workspace /run/rex \
 && cp -a /home/rex /etc/rex-home-skel

ENV LANG=en_US.UTF-8 \
    SHELL=/bin/bash \
    REX_RUNTIME_DIR=/run/rex \
    REX_AUTOSTART=0 \
    DISABLE_AUTOUPDATER=1

USER 1000:1000
WORKDIR /workspace
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["rex", "server", "run", "--listen", "unix:///run/rex/server.sock"]
