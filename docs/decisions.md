# Design decisions

Decisions made while building the first version, with the reasons, and the concerns I would raise
about the design. The fixed premises (Rex only, no agent-sandbox, plain Pod + PVC, no web UI,
Tailscale sidecar, kubebuilder, credentials from Secrets, no coding agent singled out) are taken as
given and are not repeated here, except where I think one of them deserves a second look
(see "Concerns").

## Model

### D0. One RexSession is one Rex session, in its own Pod

A client (a Rex plugin) creates a RexSession when it starts a session and attaches to the Rex session
with the same name. So the Pod holds exactly one Rex session:

- The agent sidecar creates the session `<metadata.name>` whenever the server has none: on first start,
  and after the user closed it. After a resume, Rex restores the saved session and nothing is created.
- The server runs with `--max-sessions 1`, so a client cannot add a second session to the Pod by mistake.
- The first shell starts in the clone of `spec.repo`, or in `/workspace`.
- `status.session` tells clients the session exists and can be attached to.

Consequence: every session has its own PVC, so its own `$HOME`. Agent logins and settings are per
session. Sharing one home across sessions would need a ReadWriteMany volume, which not every cluster
has; credentials from Secrets (`envFrom`) are the way to share them.

## Activity detection

### D1. Activity is read through the Rex API by an agent sidecar

OSC 7501 records cannot be read back by programs, but the Rex control API exposes them per terminal
(`block.method` → `com.superlogical.terminal.program_status`), along with `client.list` and the
terminal contents (`format`, `blob_read`). Agents that emit OSC 7501 need no hook or wrapper in the
session; Claude Code does today (`app=claude-code`). Agents that do not are still covered by the
idle timer, which works from terminal output alone.

The agent calls the API by running `rex api call` against the Unix socket, because the wire protocol
is not documented. That is why the agent image ships the `rex` binary. The agent is a separate image
so that a custom session image does not need to contain it.

### D2. The operator pulls `/status` from the Pod; the Pod does not write to the API server

Pods get no ServiceAccount token (`automountServiceAccountToken: false`). A session runs arbitrary
code as its user, so giving it write access to its own RexSession would let it keep itself alive or
tamper with status. The cost:

- The operator must reach Pod IPs on port 7298. NetworkPolicies must allow that, and an operator run
  outside the cluster cannot see activity (see README).
- `/status` is unauthenticated inside the cluster network and contains OSC 7501 messages, which can
  describe what the agent is doing. Messages are truncated to 256 characters.

### D3. What counts as activity

- Terminal output: the agent hashes the last 4 KiB of every terminal each poll (10s). The head of a
  full scrollback stops changing, so hashing the tail is what detects output.
- A program reporting `working`, and any OSC 7501 report (its `updated_at`).
- A client connecting, and a new terminal appearing.

An attached client is **not** activity by itself. The Rex app stays attached to every session of
every host it knows, so counting it would mean a session never suspends while the laptop is open.
The consequence: reading the screen for longer than `idle.timeout` without any output gets the
session suspended under you. Typing produces echo, so it counts.

### D4. Two clocks: idle timeout and waiting timeout

- `idle.timeout` (30m) runs from the last activity.
- `idle.waitingTimeout` (10m) applies only when programs report status, none of them is `working`,
  and no client is attached. It runs from `waitingSince`, the latest of: the last OSC 7501 report,
  the moment the last client left, and the last output of terminals that do not report status.

The last term keeps a session alive while an agent waits in one pane and a build prints in another.
`waitingSince` is a separate clock because an agent's TUI can redraw its idle prompt, and that redraw
would otherwise keep resetting the deadline. `done` and `error` count as waiting: both need the user.

A `working` state that is never cleared (a crashed agent that left a record) would hold the session
forever. Rex drops `working` records when the owning process exits, so this needs a hung process.

### D5. Idle suspend writes `spec.suspend: true`

There is one switch: clients resume by setting `spec.suspend: false`, whatever suspended the session.
The reason (`Idle` or `Manual`) is carried in an annotation set in the same patch, because the next
reconcile can still read the old status from the cache; it moves to `status.suspendReason`.

Concern: an operator that writes its own spec fights GitOps. If Argo CD or Flux manages RexSessions
with `suspend: false`, they will resume every idle-suspended session. Either exclude `spec.suspend`
from sync or manage RexSessions imperatively.

## Pod and storage

### D6. A bare Pod named after the RexSession, not a StatefulSet

The operator needs exact control over when the Pod exists. A StatefulSet scaled to 0 would also work,
but adds a second controller between the spec and the Pod. A bare Pod is not recreated by anything
else after eviction or node loss, so the operator replaces Pods that end up `Failed`, and recreates a
missing Pod while not suspended. The fixed Pod name keeps `kubectl port-forward pod/<name>` stable.

### D7. One PVC, the whole home directory on it

`/home/rex` and `/workspace` are `subPath`s of one RWO PVC (`<name>-data`). The requirement was
`/workspace` and the agent's settings directory; I put all of `$HOME` on the PVC because:

- Rex keeps its saved sessions in `~/.local/state/rex`, so windows and panes come back on resume.
- Each agent keeps settings and logins in its own places under `$HOME` (`~/.claude` and
  `~/.claude.json`, `~/.codex`, `~/.config` and `~/.local/share` for others). Persisting all of `$HOME`
  covers every agent without a list to maintain.
- Shell history and dotfiles survive, which is what a persistent terminal should feel like.

The PVC hides the image's home directory, so the image keeps a copy in `/etc/rex-home-skel` and the
`prepare` init container copies it in without overwriting (`cp -n`).

The PVC is owned by the RexSession: deleting the RexSession deletes the data. That is the usual
Kubernetes expectation, but it is easy to lose work this way. A retain option may be worth adding.

### D8. Spec changes never restart a running session

Restarting a Pod kills the agents running in it. Instead the Pod carries a hash of its spec, and a
mismatch sets `PodOutdated=True`. The change applies at the next resume (suspend + resume to force it).

### D9. Clone and setup run once, in an init container

The clone runs only when `/workspace/<dir>` is missing (it clones to a temporary directory and renames,
so a failed clone is retried). The setup script runs once; a marker in
`~/.local/state/rex-operator/setup.done` records it. Delete the marker to run it again. A failing
script fails the init container and the Pod retries with back-off; the message shows up in the
`Ready` condition.

## Network

### D10. Ports and listeners

- `unix:///run/rex/server.sock`: the agent and the readiness probe.
- `http://127.0.0.1:7296 --allow-anonymous`: for `kubectl port-forward`. kubelet forwards to the Pod's
  loopback, so this listener is not reachable from the Pod network. Anyone allowed to port-forward to
  the Pod gets a shell as the session user, which is the same power as `pods/exec`.
- `tailnet://:7297`: with Tailscale. 7297 is the port Rex tries for a bare host name. The Rex tailnet
  listener itself binds `127.0.0.1:7297`, which is why the port-forward listener is on 7296.

### D11. Tailscale sidecar details

- `tailscale/tailscale` in userspace mode (no NET_ADMIN, no `/dev/net/tun`), as a native sidecar so
  it starts before the Rex server. The Rex container waits for the tailscaled socket before starting.
- Node state is on the PVC (`TS_STATE_DIR`), not in a Kubernetes Secret, so the Pod needs no API
  access. The node keeps its name and identity across suspend, and the auth key is used only once.
- Only the node owner can connect by default; tagged auth keys need `allowTailnetMembers: true`.
- Not verified end to end against a real tailnet yet. The wiring (sidecar starts, Rex binds the
  tailnet listener through the sidecar's socket) was checked on kind with a dummy key.

## Images and auth

### D12. Agent CLIs from npm in the image, self-update off

The default image installs Claude Code, Codex, OpenCode and Pi with npm (the `AGENT_PACKAGES` build
argument picks them). Installers that write to `$HOME` would put the agent on the PVC and pin its
version per session; the image is the single place to update. Self-updaters cannot write to the image
as uid 1000, so they are turned off where there is a switch (`DISABLE_AUTOUPDATER`).
Node.js comes from the official image (24) because Debian trixie ships 20 and Claude Code needs 22+.

### D13. Rex from the stable channel by tarball

There is no official image. The session and agent images run the official install script with
`--tarball --channel stable` (Rex 1.0.1 at the time of writing). The CLI on my Mac
(0.1.0-preview.25, API revision 24) worked against it; the server supports revisions 0 to 31.

### D14. Credentials are plain env; the operator can block variables

The spec has no agent-specific auth field: credentials are `env` (`valueFrom.secretKeyRef`) or
`envFrom` a Secret, whatever the agent reads. A Secret whose keys are the variable names
(`CLAUDE_CODE_OAUTH_TOKEN`, ...) is the simplest form, and `hack/set-secret-key.sh` fills one key without
echoing it.

The original requirement was that `ANTHROPIC_API_KEY` must never be set, because it moves Claude Code
from the subscription to API billing. That is a policy of this installation, not of the API, so it is
an operator flag, `--blocked-env` (default `ANTHROPIC_API_KEY`):

- A RexSession whose `spec.env` sets a blocked variable gets `SpecValid=False` and no Pod.
- The operator appends each blocked variable with an empty value after the user's env. `env` wins over
  `envFrom`, so a blocked key inside a referenced Secret stays empty too.

A user can still export it in a shell inside the session; nothing in Kubernetes can stop that.
Whether to add `OPENAI_API_KEY` and the like is a choice per installation: some setups use API keys
on purpose.

### D15. Rex log level `warn`

At `info` the server logs every API call, including the readiness probe and the agent's polls (several
lines every few seconds).

## Environment used for verification

- Docker Desktop was not installed and no Docker daemon was running, so I installed colima
  (`brew install colima`, VM with 6 CPU / 12 GiB) and `docker-buildx` (the legacy builder mishandles
  the `**` patterns in the kubebuilder `.dockerignore`). The kind cluster is `kind-rex`.
- Verified on kind: image build, Pod + PVC creation, repo clone and setup-once, connection from the
  Mac CLI through port-forward, suspend (Pod deleted, PVC kept), resume (new Pod, same PVC, files in
  `~/.claude` and `/workspace` kept, Rex session restored), idle auto-suspend, and the shorter
  waiting timeout driven by an OSC 7501 `blocked` report.
- An agent with credentials from a Secret: Claude Code with a subscription token from
  `envFrom` answered from inside the Pod with `ANTHROPIC_API_KEY` empty, and an interactive run in a
  Rex pane showed up in the RexSession as `agentState: Working` and then `Waiting`.
- The session image runs `claude`, `codex`, `opencode` and `pi` (versions print). Only Claude Code was
  exercised end to end.
- One Rex session per Pod: the agent created session `dev` in `/workspace/Hello-World`, a second
  `rex new` was refused by the server, a killed session was created again within one poll, and after
  suspend and resume the same session came back without a new one being created.
- An agent's first interactive run in a new session may ask setup questions (Claude Code asks for a
  theme and to trust the folder, and the default answer is "No"). The answers live under `$HOME` on the
  PVC, so this happens once per RexSession, not per resume. A setup script could pre-seed them, but trust
  prompts are safety checks I did not want to bypass.
- The kubebuilder e2e suite under `test/e2e` is the scaffold and has not been adapted.

## Concerns

1. **Resuming from a client needs Kubernetes credentials.** While suspended there is no Rex server to
   talk to, so the Rex client has to patch the RexSession itself. That works from a Mac with a
   kubeconfig, but not from iPhone. A small resume endpoint on the tailnet (for example the operator
   joining the tailnet and accepting "resume <name>" from tailnet identities) would close this gap.
   I did not build it because it changes the security model and is outside this scope.
2. **Suspend kills running processes.** Rex restores windows and panes, each with a new shell; the
   programs are gone. Agent conversations that are saved under `$HOME` survive on the PVC and can be
   resumed with the agent's own command, but anything
   that runs silently (no output, no OSC 7501) for longer than `idle.timeout` gets killed. Long silent
   jobs need a longer timeout or should report `working` with OSC 7501.
3. **Resume latency.** Resume is scheduling plus image pull plus init. The session image is about
   2 GB; on a node that has not pulled it, the first resume takes a while. Pre-pulling (a DaemonSet)
   or a slimmer image would help.
4. **RWO PVCs pin a session to a zone.** On a cloud cluster a resume can fail when that zone has no
   capacity. Nothing to do about this within "PVC only", but it is worth knowing.
5. **Tailscale sidecar vs Rex's built-in tsnet.** `rex server run --tailscale` embeds a tailnet node
   in the server. That would remove a container, the userspace tailscaled and the socket wait.
   The sidecar was a given, and it does keep Tailscale independent of the Rex version, but the
   built-in mode is worth reconsidering.
6. **Each session is a tailnet device.** Deleting a RexSession leaves the device in the tailnet admin
   console unless the auth key is ephemeral. Ephemeral keys, however, drop the node while suspended,
   which loses the stable name. I left the choice to the key.
7. **Single user per session.** The namespace RBAC is the only boundary: whoever can create Pods,
   exec, port-forward, or read the token Secret in the namespace can act as the session user.
