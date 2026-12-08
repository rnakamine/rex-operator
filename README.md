# rex-operator

A Kubernetes operator that runs remote [Rex](https://www.superlogical.com/rex/docs) sessions for
coding agents (Claude Code, Codex, OpenCode, Pi, or anything else that runs in a terminal),
and suspends them when idle.

- A `RexSession` is one Rex session, served by its own Rex server in its own Pod, with one PVC for
  `/home/rex` and `/workspace`. A client creates a RexSession when it starts a session, and attaches
  to the Rex session with the same name.
- **Suspend** deletes the Pod and keeps the PVC. **Resume** creates the Pod again on the same PVC.
  Rex saves the session under `~/.local/state/rex`, so its windows and panes come back
  (each pane with a new shell).
- The session suspends itself after an idle timeout. When every program that reports its status
  through OSC 7501 is waiting for you and no client is attached, a shorter timeout applies.
- Clients connect through Tailscale (a sidecar puts the Pod on your tailnet) or `kubectl port-forward`.
- Credentials for the agents come from Secrets through `env`/`envFrom`. The operator can block
  variables, such as API keys that would switch an agent from a subscription to pay-per-use billing.

It uses only core APIs (Pod, PVC) and runs on any conformant cluster with a default StorageClass
and native sidecar containers (Kubernetes 1.29+).

Design decisions, trade-offs and open concerns are in [docs/decisions.md](docs/decisions.md).

## How it works

```
RexSession <name> (spec.suspend=false)
└── Pod <name>
    ├── init: prepare      seeds $HOME, clones spec.repo, runs spec.setupScript once
    ├── sidecar: tailscale (optional) tailscaled in userspace mode, state on the PVC
    ├── sidecar: agent     creates the Rex session <name> when missing,
    │                      polls the Rex API, serves activity at :7298/status
    └── rex                rex server run --max-sessions 1
                             unix:///run/rex/server.sock
                             http://127.0.0.1:7296   (port-forward, loopback only)
                             tailnet://:7297         (with Tailscale)
PVC <name>-data
    home/       -> /home/rex   (agent settings and logins, Rex state, shell history, dotfiles)
    workspace/  -> /workspace
    tailscale/  -> tailscaled state, so the node keeps its identity across suspend
```

The Rex session starts in `/workspace/<repo>` when `spec.repo` is set, otherwise in `/workspace`.
If the user closes it, the agent creates it again.

The operator polls each running session's agent every 30s. The agent counts as activity:
terminal output (it hashes the tail of every terminal), a program reporting `working` with OSC 7501,
and a client connecting. From that the operator computes `status.activity.idleDeadline`:

- `lastActivityTime + spec.idle.timeout` (default 30m), and
- if every OSC 7501 program waits for the user (`idle`, `blocked`, `done`, `error`) and no client is
  attached: `waitingSince + spec.idle.waitingTimeout` (default 10m), whichever is earlier.

Agents that do not report OSC 7501 are covered by the idle timeout only.
Once the deadline passes the operator sets `spec.suspend: true` and records `status.suspendReason: Idle`.

## Quick start on kind

Requires Docker (with buildx), kind, kubectl, jq and Go.

```sh
kind create cluster --name rex
make kind-deploy          # builds the operator, agent and session images, loads them, deploys

# Agent credentials: each key of the Secret becomes an environment variable.
# For example, Claude Code with a subscription (the token comes from `claude setup-token`):
hack/set-secret-key.sh agent-credentials CLAUDE_CODE_OAUTH_TOKEN

kubectl apply -f config/samples/rex_v1alpha1_rexsession.yaml
kubectl wait --for=condition=Ready rexsession/dev --timeout=5m
kubectl get rexsession -o wide
```

Agents that log in interactively keep their credentials under `$HOME`, which is on the PVC,
so logging in once per RexSession is enough.

Connect from your Mac:

```sh
kubectl port-forward pod/dev 7296:7296
rex hosts add kind-dev http://127.0.0.1:7296   # then open session "dev" in the Rex app
rex -S kind-dev ls
```

Suspend and resume:

```sh
kubectl patch rexsession dev --type merge -p '{"spec":{"suspend":true}}'
kubectl patch rexsession dev --type merge -p '{"spec":{"suspend":false}}'
```

## RexSession

```yaml
apiVersion: rex.rnakamine.github.io/v1alpha1
kind: RexSession
metadata:
  name: dev                 # also the Rex session label; at most 58 characters
spec:
  suspend: false
  image: ""                 # defaults to the operator's --session-image
  repo:                     # cloned into /workspace/<dir> when the directory is missing
    url: https://github.com/octocat/Hello-World.git
    ref: master             # optional
    dir: hello              # optional, defaults to the repository name
  setupScript:              # ConfigMap key, run once before the server first starts
    name: dev-setup
    key: setup.sh
  env: []                   # variables in the operator's --blocked-env are refused
  envFrom:
  - secretRef: {name: agent-credentials}
  resources: {}
  storage: {size: 10Gi, storageClassName: null}
  idle:
    timeout: 30m            # 0 disables automatic suspend
    waitingTimeout: 10m     # 0 disables the shorter timeout
  tailscale:
    authKeySecretRef: {name: tailscale, key: authkey}
    hostname: dev           # defaults to the RexSession name
    allowTailnetMembers: false   # true when the auth key is tagged
```

Private repositories: put `GIT_TOKEN` in a Secret referenced from `envFrom`; the clone uses it
as an HTTPS password. The setup script sees the same environment as the Rex server.

Changing the spec of a running session does not restart it. The `PodOutdated` condition turns true
and the change applies at the next resume.

### Status for clients

Clients (such as a Rex plugin) can rely on these fields:

| Field | Meaning |
| --- | --- |
| `status.phase` | `Pending`, `Starting`, `Running`, `Suspending`, `Suspended`, `Failed` |
| `status.conditions[type=Ready]` | true when the Rex server accepts connections |
| `status.session` | the Rex session to attach to (equals `metadata.name`), once it exists |
| `status.endpoints.tailnet` | e.g. `http://dev.example.ts.net:7297`, once Tailscale is up |
| `status.endpoints.portForward` | Pod port for `kubectl port-forward` (7296) |
| `status.activity.agentState` | `Working`, `Waiting` or `None`, from OSC 7501 |
| `status.activity.attachedClients` | Rex clients attached to the session |
| `status.activity.lastActivityTime`, `idleDeadline` | when the session will suspend |
| `status.programs[]` | each OSC 7501 record: `app`, `state`, `kind`, `title`, `message`, `updatedAt` |
| `status.suspendReason` | `Manual` or `Idle` |

To start a session, a client creates a RexSession, waits for `Ready` and `status.session`, and
attaches to that session. To resume, it sets `spec.suspend` to false and waits the same way.

## Images

- `images/session`: Debian trixie, Node.js 24, Rex (stable channel, tarball install), git, bash/zsh,
  and the coding agent CLIs listed in the `AGENT_PACKAGES` build argument (by default Claude Code,
  Codex, OpenCode and Pi from npm). It runs as `rex` (uid 1000) with `HOME=/home/rex`.
- `images/agent`: the activity agent and the `rex` binary it drives.

A custom `spec.image` needs `rex`, `git` and `/bin/sh` on the PATH and must work as uid 1000.
If it has `/etc/rex-home-skel`, its contents seed `$HOME` without overwriting files.

## Tailscale

Create an auth key (reusable is not needed: the node state lives on the PVC) and reference it:

```sh
kubectl create secret generic tailscale --from-literal=authkey=tskey-auth-...
```

Rex listens on `tailnet://:7297` through the sidecar's tailscaled. By default only the node owner can
connect; set `allowTailnetMembers: true` for tagged keys. Connect with `rex -S <hostname>.<tailnet>.ts.net`.

## Development

```sh
make test               # unit tests and envtest
make kind-deploy        # rebuild and redeploy to the kind cluster "rex"
```

Operator flags (also as env in `config/manager/manager.yaml`): `--session-image` (`SESSION_IMAGE`),
`--agent-image` (`AGENT_IMAGE`), `--tailscale-image` (`TAILSCALE_IMAGE`),
`--blocked-env` (`BLOCKED_ENV`, default `ANTHROPIC_API_KEY`), `--poll-interval`.

The operator reads activity from each Pod's IP, so it must run in the cluster. Run from a laptop
(`make run`), it cannot reach Pod IPs: `ActivityKnown` turns false and sessions suspend `idle.timeout`
after the last activity it saw, however busy they are.
