# rex-operator

Remote [Rex](https://www.superlogical.com/rex/docs) sessions on Kubernetes for coding agents
(Claude Code, Codex, OpenCode, Pi, or anything else that runs in a terminal), whose compute
sleeps when nobody uses it.

- **rex-server** is one always-on Rex server. Clients (the Rex app on Mac or iPhone, the `rex`
  CLI) add it as a host. Its sessions and panes stay visible whatever the workers do.
- **rex-worker** is a Pod per session, where the session's programs run, with a PVC for
  `/home/rex` and `/workspace`. Every pane on the rex-server is attached to a persistent shell in
  its session's worker.
- **rex-operator** reconciles `RexSession`, the resource behind each worker. It suspends a worker
  when its session is idle (deletes the Pod, keeps the PVC), and deletes it with its PVC some time
  after the session was closed.

Opening a new session on the rex-server is all it takes: its first pane creates the RexSession,
waits for the worker and attaches. A suspended pane says so; pressing Enter resumes the worker.

**Status: experimental (v1alpha1).** Verified end to end on kind with the `rex` CLI. Not verified
yet: connecting over a real tailnet, creating sessions from the Rex app, and exec latency on a real
cluster.

## How it works

```
Rex app / rex CLI ──tailnet or port-forward──▶ rex-server (StatefulSet, namespace rex)
                                                 ├─ rex             Rex server; every pane's login shell
                                                 │                  is rexsession-shell
                                                 ├─ agent           reads the Rex API over its Unix socket,
                                                 │                  serves per-session activity at :7298
                                                 ├─ tailscale       optional sidecar
                                                 └─ PVC             saved sessions and panes
rexsession-shell ── create / resume RexSession ──▶ Kubernetes API ◀── watch ── rex-operator
                 ── pods/exec: dtach -A ─────────▶ rex-worker-<name> (one per session, suspendable)
rex-operator ── GET rex-server:7298/status ──▶ agent       PVC rex-worker-<name>: home/, workspace/
```

1. A new Rex session's first pane runs `rexsession-shell`. It finds the RexSession bound to the
   session (label `rex.rnakamine.github.io/session-id`), or creates one named after the session
   label, with an empty spec.
2. The operator fills the empty fields from the namespace's `rex-session-defaults` ConfigMap and its
   own flags, and creates the PVC and the worker.
3. The shell waits for `Ready` and execs `dtach -A /tmp/rex/<pane> bash -l` in the worker. dtach keeps
   the shell alive when the stream breaks, for example when the rex-server restarts; the restored
   pane attaches to the same shell again.
4. The worker's output and its OSC 7501 reports (an agent saying it is working or waiting for you)
   pass through the exec stream to the rex-server's terminal. The agent sidecar reads them from the
   Rex API, per session, and the operator polls it every 30s.
5. When the session is idle the operator sets `spec.suspend: true` and deletes the worker. The pane
   shows "suspended, press Enter to resume"; Enter sets `spec.suspend: false` and attaches again.
6. When the Rex session is closed (and has been gone for 2 minutes), the operator suspends the
   worker and records `status.closedAt`. After `spec.retention` (30 days by default) it deletes the
   RexSession and its PVC. Opening a session with the same name before then binds it again, data
   included.

### Idle suspend

Activity per session is terminal output (the agent hashes the tail of every pane), a program
reporting `working` with OSC 7501, and a client attaching. The deadline is the earlier of:

- `lastActivityTime + idle.timeout` (default 10m), and
- if every OSC 7501 program waits for the user (`idle`, `blocked`, `done`, `error`) and no client is
  attached: `waitingSince + idle.waitingTimeout` (default 10m).

Agents that do not report OSC 7501 are covered by the idle timeout only. Suspend kills the worker's
programs; files under `$HOME` and `/workspace` stay.

## Install

Each release publishes the operator image (`ghcr.io/rnakamine/rex-operator`) and an `install.yaml`.
The rex-server and worker images are not published, because they contain Rex and coding agent CLIs
whose redistribution terms belong to their vendors. Build them and push them to a registry your
cluster can pull from.

1. Build and push the rex-server and worker images for your nodes' architecture:

   ```sh
   make docker-build-rex-server docker-build-worker \
     REX_SERVER_IMG=registry.example.com/rex-server:v0.1.0 \
     WORKER_IMG=registry.example.com/rex-worker:v0.1.0
   docker push registry.example.com/rex-server:v0.1.0
   docker push registry.example.com/rex-worker:v0.1.0
   ```

2. Install the CRD and the operator:

   ```sh
   kubectl apply -f https://github.com/rnakamine/rex-operator/releases/download/v0.1.0/install.yaml
   ```

3. Install the rex-server with your images, from a `kustomization.yaml` of your own:

   ```yaml
   resources:
   - github.com/rnakamine/rex-operator/config/rex-server?ref=v0.1.0
   # Experimental: put the rex-server on your tailnet (see Tailscale below).
   # components:
   # - github.com/rnakamine/rex-operator/config/rex-server/tailscale?ref=v0.1.0
   images:
   - name: rex-server
     newName: registry.example.com/rex-server
     newTag: v0.1.0
   patches:
   - target: {kind: ConfigMap, name: rex-session-defaults}
     patch: |-
       - op: replace
         path: /data/spec
         value: |
           image: registry.example.com/rex-worker:v0.1.0
           envFrom:
           - secretRef: {name: agent-credentials, optional: true}
   ```

   ```sh
   kubectl apply -k .
   ```

4. Add agent credentials and connect, as in the kind quick start below (`hack/set-secret-key.sh`
   and `kubectl -n rex port-forward pod/rex-server-0 7296:7296`).

## Quick start on kind

Requires Docker (with buildx), kind, kubectl, jq and Go.

```sh
kind create cluster --name rex
make kind-deploy          # builds the operator, worker and rex-server images, loads them, deploys

# Agent credentials: each key of the Secret becomes an environment variable in every worker.
# For example, Claude Code with a subscription (the token comes from `claude setup-token`):
hack/set-secret-key.sh agent-credentials CLAUDE_CODE_OAUTH_TOKEN

kubectl -n rex port-forward pod/rex-server-0 7296:7296
rex hosts add kind http://127.0.0.1:7296      # then create a session on "kind" in the Rex app
rex -S kind new work                          # or from the CLI
kubectl -n rex get rexsession -o wide
```

Agents that log in interactively keep their credentials under `$HOME` on the session's PVC.

## Configuration

### Defaults for new sessions

RexSessions created by panes have an empty spec. The operator fills each empty field from the
`spec` key of the `rex-session-defaults` ConfigMap in the same namespace, then from its flags.
A change applies to running workers at their next resume (`PodOutdated=True` until then).

```yaml
apiVersion: v1
kind: ConfigMap
metadata: {name: rex-session-defaults, namespace: rex}
data:
  spec: |
    image: registry.example.com/rex-worker:v0.1.0
    envFrom:
    - secretRef: {name: agent-credentials, optional: true}
    resources: {requests: {cpu: 250m, memory: 512Mi}, limits: {memory: 4Gi}}
    storage: {size: 10Gi}
    idle: {timeout: 10m, waitingTimeout: 10m}
    retention: 720h
```

### RexSession

Every field is optional; set one on a RexSession to override the defaults for that session.
A RexSession created with `kubectl` and no session-id label is bound to the first pane that opens
a session with the same name, so a worker can be prepared in advance (see `config/samples`).

```yaml
apiVersion: rex.rnakamine.github.io/v1alpha1
kind: RexSession
metadata:
  name: work                # the session label, cleaned up; at most 58 characters
  namespace: rex
spec:
  suspend: false
  image: ""                 # worker image: dtach, bash, git, pkill, uid 1000
  repo: {url: https://github.com/octocat/Hello-World.git, ref: master, dir: hello}
  setupScript: {name: setup, key: setup.sh}   # ConfigMap key, run once before the first start
  env: []                   # variables in the operator's --blocked-env are refused
  envFrom: []
  resources: {}
  storage: {size: 10Gi, storageClassName: null}
  idle: {timeout: 10m, waitingTimeout: 10m}    # 0 disables either
  retention: 720h           # 0 keeps a closed session forever
```

Private repositories: put `GIT_TOKEN` in a Secret referenced from `envFrom`; the clone uses it as an
HTTPS password. Panes start in the clone.

### Status

| Field | Meaning |
| --- | --- |
| `status.session` | current label of the bound Rex session |
| `status.phase` | `Pending`, `Starting`, `Running`, `Suspending`, `Suspended`, `Failed` |
| `status.conditions` | `Ready`, `Suspended`, `SessionOpen`, `ActivityKnown`, `PodOutdated`, `SpecValid` |
| `status.activity` | `agentState` (`Working`, `Waiting`, `None`), `attachedClients`, `lastActivityTime`, `idleDeadline` |
| `status.programs[]` | each OSC 7501 record: `app`, `state`, `kind`, `title`, `message`, `updatedAt` |
| `status.suspendReason` | `Manual`, `Idle` or `Closed` |
| `status.closedAt`, `deleteAt` | when the session was found closed, and when it will be deleted |

### Operator flags

`--worker-image` (`WORKER_IMAGE`), `--default-idle-timeout`, `--default-waiting-timeout`,
`--default-retention` (720h), `--blocked-env` (`BLOCKED_ENV`, default `ANTHROPIC_API_KEY`),
`--rex-server-service` (`rex-server`), `--close-grace` (2m), `--poll-interval` (30s).

The operator reads activity from the `rex-server` Service in each RexSession's namespace, port 7298,
so it must run in the cluster and be allowed to reach it.

## Tailscale (experimental, not verified on a real tailnet)

Add the `tailscale` component (`config/rex-server/tailscale`) to the rex-server's kustomization and
create the auth key:

```sh
kubectl -n rex create secret generic tailscale --from-literal=authkey=tskey-auth-...
```

The rex-server then listens on `tailnet://:7297` through the sidecar; connect with
`rex -S rex-server.<tailnet>.ts.net`. Only the node owner can connect unless `REX_TAILNET_MEMBERS`
is `true` (needed for tagged keys). The node state is on the rex-server's PVC, so the key is used once.

## Security

Whoever can reach the rex-server can run commands on it, including `rexsession-shell`, with its
ServiceAccount: create and patch RexSessions, exec into Pods of the namespace. A RexSession can load
any Secret of its namespace with `envFrom`. Keep the rex-server, its RexSessions and the Secrets
they need in a namespace of their own (`rex` by default), and nothing else there.

## Images

- `images/worker`: Debian trixie, Node.js 24, git, dtach, tini, and the coding agent CLIs listed in the
  `AGENT_PACKAGES` build argument (by default Claude Code, Codex, OpenCode and Pi from npm).
- `images/rex-server`: Rex (stable channel), the agent and `rexsession-shell`.

Neither is published; build them as described in Install. The operator image is published on
each release by `.github/workflows/release.yml`.

## License

Apache License 2.0. See [LICENSE](LICENSE).

## Development

```sh
make test               # unit tests and envtest
make kind-deploy        # rebuild and redeploy everything to the kind cluster "rex"
```
