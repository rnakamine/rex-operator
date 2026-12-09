# Default rex-worker image: Debian + coding agent CLIs + dtach, the persistent shell
# that rex-server panes attach to.
# Custom images must provide: dtach, bash, git and /bin/sh, work as uid 1000, and
# have pkill (procps) so a closed pane's shell can be ended.
ARG NODE_IMAGE=node:24-trixie-slim
FROM ${NODE_IMAGE} AS node

FROM debian:trixie-slim

# npm packages of the coding agents to install; override to pick versions or a subset.
ARG AGENT_PACKAGES="@anthropic-ai/claude-code @openai/codex opencode-ai @mariozechner/pi-coding-agent"

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git openssh-client tini dtach \
      bash zsh less vim-tiny procps locales jq ripgrep unzip \
 && sed -i 's/^# *\(en_US.UTF-8\)/\1/' /etc/locale.gen && locale-gen \
 && rm -rf /var/lib/apt/lists/*

# Debian's nodejs is older than some agents require.
COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
 && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
 && node --version

RUN if [ -n "${AGENT_PACKAGES}" ]; then npm install -g ${AGENT_PACKAGES} && npm cache clean --force; fi

RUN groupadd -g 1000 rex \
 && useradd -m -u 1000 -g 1000 -s /bin/bash rex \
 && mkdir -p /workspace \
 && chown rex:rex /workspace \
 && cp -a /home/rex /etc/rex-home-skel

# Agents installed in the image cannot update themselves as uid 1000, so turn off
# self-updaters that have a switch; rebuild the image to update.
ENV LANG=en_US.UTF-8 \
    SHELL=/bin/bash \
    DISABLE_AUTOUPDATER=1

USER 1000:1000
WORKDIR /workspace
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["sleep", "infinity"]
