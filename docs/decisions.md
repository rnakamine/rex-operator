# Design decisions

Decisions made while building the first version, with the reasons, and the concerns I would raise
about the design. The fixed premises (Rex only, no agent-sandbox, plain Pod + PVC, no web UI,
Tailscale sidecar, kubebuilder, subscription auth) are taken as given and are not repeated here,
except where I think one of them deserves a second look (see "Concerns").

## Activity detection

### D1. Activity is read through the Rex API by an agent sidecar

OSC 7501 records cannot be read back by programs, but the Rex control API exposes them per terminal
(`block.method` → `com.superlogical.terminal.program_status`), along with `client.list` and the
terminal contents (`format`, `blob_read`). Claude Code already emits OSC 7501 (`app=claude-code`),
so no hook or wrapper is needed in the session.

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

The last term keeps a session alive while Claude Code waits in one pane and a build prints in another.
`waitingSince` is a separate clock because Claude Code redraws its idle prompt, and that redraw would
otherwise keep resetting the deadline. `done` and `error` count as waiting: both need the user.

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
`/workspace` and `~/.claude`; I put all of `$HOME` on the PVC because:

- Rex keeps its saved sessions in `~/.local/state/rex`, so windows and panes come back on resume.
- Claude Code keeps `~/.claude.json` (onboarding, settings) next to `~/.claude`, not inside it.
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

### D12. Claude Code from npm, auto-update off

The native installer puts Claude Code in `~/.local`, which is on the PVC and would pin the version
per session. npm puts it in the image. `DISABLE_AUTOUPDATER=1` because the image is read-only for the
user; rebuild the image to update.

### D13. Rex from the stable channel by tarball

There is no official image. The session and agent images run the official install script with
`--tarball --channel stable` (Rex 1.0.1 at the time of writing). The CLI on my Mac
(0.1.0-preview.25, API revision 24) worked against it; the server supports revisions 0 to 31.

### D14. ANTHROPIC_API_KEY cannot be set

- A CEL rule on `spec.env` rejects it.
- The operator appends `ANTHROPIC_API_KEY=""` after the user's env. `env` wins over `envFrom`, so a
  key inside a referenced Secret cannot reach Claude Code either.

A user can still export it in a shell inside the session; nothing in Kubernetes can stop that.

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
- Claude Code with the subscription token: `claude -p` answered from inside the Pod with
  `ANTHROPIC_API_KEY` empty, and an interactive run in a Rex pane showed up in the RexSession as
  `agentState: Working` and then `Waiting` (`claude-code: done`).
- The first interactive `claude` in a new session still asks for a theme, shows the security notes and
  asks to trust the folder (the default answer is "No"). Login is skipped thanks to the token. The
  answers are kept in `~/.claude.json` on the PVC, so this happens once per RexSession, not per resume.
  A setup script could pre-seed them, but the trust prompt is a safety check I did not want to bypass.
- The kubebuilder e2e suite under `test/e2e` is the scaffold and has not been adapted.

## Concerns

1. **Resuming from a client needs Kubernetes credentials.** While suspended there is no Rex server to
   talk to, so the Rex client has to patch the RexSession itself. That works from a Mac with a
   kubeconfig, but not from iPhone. A small resume endpoint on the tailnet (for example the operator
   joining the tailnet and accepting "resume <name>" from tailnet identities) would close this gap.
   I did not build it because it changes the security model and is outside this scope.
2. **Suspend kills running processes.** Rex restores windows and panes, each with a new shell; the
   programs are gone. Claude Code conversations survive on the PVC (`claude --resume`), but anything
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
