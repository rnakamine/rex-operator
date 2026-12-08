# Default RexSession image: Debian + Rex server + coding agent CLIs.
# Custom images must provide: rex and git on PATH, /bin/sh, and a user with uid 1000.
ARG NODE_IMAGE=node:24-trixie-slim
FROM ${NODE_IMAGE} AS node

FROM debian:trixie-slim

ARG REX_CHANNEL=stable
# npm packages of the coding agents to install; override to pick versions or a subset.
ARG AGENT_PACKAGES="@anthropic-ai/claude-code @openai/codex opencode-ai @mariozechner/pi-coding-agent"

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git openssh-client tini \
      bash zsh less vim-tiny procps locales jq ripgrep unzip \
 && sed -i 's/^# *\(en_US.UTF-8\)/\1/' /etc/locale.gen && locale-gen \
 && rm -rf /var/lib/apt/lists/*

# Debian's nodejs is older than some agents require.
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
 && node --version

RUN curl -fsSL https://pkgs.superlogical.com/rex/install.sh | sh -s -- --tarball --channel "${REX_CHANNEL}" \
 && rex version

RUN if [ -n "${AGENT_PACKAGES}" ]; then npm install -g ${AGENT_PACKAGES} && npm cache clean --force; fi

RUN groupadd -g 1000 rex \
 && useradd -m -u 1000 -g 1000 -s /bin/bash rex \
 && mkdir -p /workspace /run/rex \
 && chown rex:rex /workspace /run/rex \
 && cp -a /home/rex /etc/rex-home-skel

# Agents installed in the image cannot update themselves as uid 1000, so turn off
# self-updaters that have a switch; rebuild the image to update.
ENV LANG=en_US.UTF-8 \
    SHELL=/bin/bash \
    REX_RUNTIME_DIR=/run/rex \
    REX_AUTOSTART=0 \
    DISABLE_AUTOUPDATER=1

USER 1000:1000
WORKDIR /workspace
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["rex", "server", "run", "--listen", "unix:///run/rex/server.sock"]
