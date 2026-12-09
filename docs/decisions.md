# Design decisions

Decisions behind the current design, with the reasons, and the concerns I would raise about it.
The fixed premises (Rex only, no agent-sandbox, plain Pods and PVCs only, no web UI, Tailscale as a
sidecar, kubebuilder, credentials from Secrets, no coding agent singled out) are taken as given,
except where one deserves a second look (see "Concerns").

## Architecture

### D1. One always-on rex-server, one suspendable worker per session

The first version ran a Rex server inside every session's Pod. Suspending that Pod removed the
server the client was connected to: the Rex app showed "can't connect", resuming needed the
Kubernetes API (impossible from iPhone) plus a new port-forward, and every session was a separate
host in the app.

Now one Rex server runs all the time (the rex-server) and only the place where programs run (the
worker) sleeps. Sessions and panes stay on the rex-server, so the client never loses its host; a
suspended pane says so and Enter resumes it. Only the rex-server is on the tailnet.

Rejected: a proxy that speaks the Rex protocol in front of per-session servers. Making a new
session in the app create a RexSession would mean intercepting `session.create`, merging
`session.list` across servers and routing block IDs and data connections. The protocol is not
documented, so this would be fragile. Also rejected: running the rex-server inside the operator's
Pod. The shell host would sit next to the operator's privileges, and every operator upgrade would
cut every pane.

### D2. Panes reach the worker through `pods/exec` and dtach

Each pane's login shell is `rexsession-shell`, which execs `dtach -A /tmp/rex/<pane-id> bash -l`
in the worker. Verified on kind:

- When the exec stream breaks, the worker's processes survive even without dtach, but nothing can
  reattach to them. With dtach, Enter attaches to the same shell, jobs included.
- When the rex-server restarts, Rex restores the panes with the same block IDs; the restored pane runs
  `rexsession-shell` again and attaches to the same dtach socket.
- OSC 7501 passes through dtach and exec. Claude Code in a worker reported `working` and `done`, and
  the rex-server saw both. It needs `TERM_PROGRAM=rex`, which the shell passes on.
- Resizing a pane reaches the worker's TTY. One million lines (about 7 MB) reached the rex-server's
  terminal in 0.4 s on kind; a real cluster adds the API server's latency.
- OSC 7577 (the command to restart a program) is not recorded on the rex-server, so the rex-server
  will not try to run an agent's resume command locally.

tmux would also persist the shell, but it does not pass unknown OSC sequences through, and dtach is
transparent. The dtach socket is named after the whole block ID: the head of a UUIDv7 is a
timestamp, so a prefix collides.

When the worker goes away, the shell resets the pane's terminal before it waits for Enter: a
full-screen program never got to switch off mouse reporting, the alternate screen, bracketed paste
or the kitty keyboard protocol, and the pane would otherwise echo mouse reports and send Enter as
`CSI 13 u`. It also clears the dead program's OSC 7501 record. The wait reads keys without echo and
accepts both encodings of Enter.

When the shell is stopped (SIGHUP or SIGTERM), it asks the local Rex server whether the pane still
exists. A closed pane is gone while the server still answers; then the shell ends the worker's dtach
with `pkill`. A stopping server does not answer, and the worker's shell is kept for the restored pane.

### D3. The shell is a thin part; policy is in the operator

The shell cannot live outside the rex-server Pod: it is the process Rex starts in the pane's PTY.
It does only what has to happen at that moment: find or create the RexSession, set
`spec.suspend: false`, wait for `Ready`, exec. It is a Go binary in this repository (client-go exec,
no kubectl), installed in the rex-server image.

What a worker looks like is the operator's decision. A RexSession created by a pane has an empty
spec; the operator fills each empty field from the namespace's `rex-session-defaults` ConfigMap, then
from its flags, at every reconcile. A change to the defaults therefore reaches existing sessions at
their next resume, which is what you want for upgrading the agent CLIs in the worker image. The price
is that a RexSession's spec does not show the values in use; the worker Pod does.

The CRD has no `default` markers for these fields: the API server would fill them first and the
namespace defaults would never apply.

Rejected: letting the operator create RexSessions when it notices a new Rex session. It notices
through the 30 s poll, so a new pane would wait up to 30 s.

### D4. A RexSession is bound by the Rex session ID, not its label

The shell labels the RexSession with `rex.rnakamine.github.io/session-id`, the Rex session ID without
its prefix. The ID survives renames in the app and rex-server restarts, so renaming a session keeps
its worker. The RexSession's name comes from the label: kept when it is already a valid name,
otherwise cleaned up and suffixed with the tail of the ID, so "My Work" and "my_work" do not collide.

When a pane opens a session whose name matches an existing RexSession that is unbound (created with
kubectl, without the label) or closed, the shell binds it instead of creating a new one. That gives
pre-provisioned workers and "reopen within the retention period" for free.

### D5. A closed session is suspended at once and deleted after a retention period

The operator compares the bound session ID with the rex-server's session list. Missing for longer
than `--close-grace` (2 minutes), it records `status.closedAt` and suspends the worker
(`suspendReason: Closed`). The grace period keeps a rex-server restart from looking like a close.

After `spec.retention` (default 720h) the operator deletes the RexSession, and the PVC with it through
the owner reference. Only closed sessions expire: an idle session that is still open is never
deleted, because its pane would bring back an empty RexSession and the work would be silently gone.
`retention: 0` keeps a closed session forever.

A long-forgotten open session keeps its PVC forever. A second, opt-in expiry for sessions idle for
months may be worth adding.

## Activity

### D6. Read through the Rex API by an agent sidecar on the rex-server

OSC 7501 records cannot be read back by programs, but the Rex control API exposes them per pane
(`block.method` → `program_status`), together with `client.list` and the terminal contents
(`format`, `blob_read`). The agent calls the API by running `rex api call` over the Unix socket,
because the wire protocol is not documented.

The operator pulls `/status` from the `rex-server` Service, cached for 5 s per namespace. The
rex-server never writes activity to the API server itself. The Rex API is never exposed on the
network: Rex trusts callers by transport, so anyone who could call it could run commands.

### D7. What counts as activity, per session

- Output: the agent hashes the last 4 KiB of every pane each poll (10 s).
- A program reporting `working`, and any OSC 7501 report.
- A client attaching to the session, and a new pane.

An attached client is not activity by itself: the Rex app stays attached to every session it shows,
so counting it would mean nothing suspends while the laptop is open. Reading the screen for longer
than `idle.timeout` without any output therefore suspends the session; typing produces echo, so it
counts.

### D8. Two clocks

`idle.timeout` runs from the last activity. `idle.waitingTimeout` applies only when programs report
status, none of them is `working`, and no client is attached; it runs from the latest of the last
report, the moment the last client left, and the last output of panes that do not report status.
The last term keeps a session alive while an agent waits in one pane and a build prints in another.
A separate clock is needed because a TUI can redraw its idle prompt and keep resetting the first one.

### D9. The operator suspends by writing `spec.suspend`

One switch for every party: the operator sets it, the shell clears it. The reason travels in an
annotation set in the same patch, because the next reconcile may still read the old status from the
cache.

Concern: an operator that writes its own spec fights GitOps. Manage RexSessions imperatively, or
exclude `spec.suspend` from sync.

## Worker

### D10. A bare Pod, named after the RexSession

The operator needs exact control over when the Pod exists; a bare Pod has no second controller in
between. Nothing else recreates it after eviction, so the operator replaces Pods that end `Failed`.
The worker runs `sleep infinity` under tini when the image has it; panes are separate exec sessions.

### D11. One PVC, the whole home directory on it

`/home/rex` and `/workspace` are subPaths of one ReadWriteOnce PVC (`<name>-data`). Every agent keeps
its settings and logins somewhere under `$HOME` (`~/.claude` and `~/.claude.json`, `~/.codex`,
`~/.config`, `~/.local/share`), so persisting all of it covers every agent without a list.
Consequence: logins are per session; share credentials through Secrets instead. Sharing one home
across sessions would need ReadWriteMany, which not every cluster has.

### D12. Spec changes never restart a running worker

Restarting kills the agents in it. The worker carries a hash of its effective spec; a mismatch sets
`PodOutdated=True` and the change applies at the next resume.

### D13. Clone and setup run once, in an init container

The clone runs when `/workspace/<dir>` is missing (into a temporary directory, then renamed). The
setup script runs once; a marker in `~/.local/state/rex-operator/setup.done` records it.

### D14. Agent CLIs from npm in the image, self-update off

The default worker image installs Claude Code, Codex, OpenCode and Pi with npm (`AGENT_PACKAGES`).
The image is the one place to update them. Node.js comes from the official image (24): Debian trixie
ships 20 and Claude Code needs 22+.

### D15. Blocked environment variables

`ANTHROPIC_API_KEY` moves Claude Code from the subscription to API billing. That is a policy of the
installation, so it is the flag `--blocked-env` (default `ANTHROPIC_API_KEY`): a RexSession whose
effective `env` sets one gets `SpecValid=False` and no worker, and every blocked variable is set to
an empty value after the user's env, which wins over `envFrom`. A user can still export it inside a
shell.

## Network and security

### D16. Listeners

The rex-server listens on its Unix socket (agent, readiness probe, `rexsession-shell`), on
`http://127.0.0.1:7296` with `--allow-anonymous` for `kubectl port-forward` (only the Pod's loopback),
and, with the Tailscale component, on `tailnet://:7297`. Rex's tailnet listener binds
`127.0.0.1:7297` itself, which is why the loopback listener uses 7296.

### D17. The namespace is the security boundary

Whoever can reach the rex-server can run commands on it (`rex run`), with its ServiceAccount: create
and patch RexSessions and exec into Pods of the namespace. A RexSession can load any Secret of its
namespace through `envFrom`. Hence a namespace of its own (`rex`), holding only the rex-server, its
RexSessions and the Secrets they need. Workers get no ServiceAccount token.

### D18. Tailscale sidecar

Userspace tailscaled as a native sidecar of the rex-server, node state on the rex-server's PVC,
`TS_AUTH_ONCE`. Not verified against a real tailnet yet; the wiring was checked on kind with a dummy
key in the first version.

## Verified on kind

- The rex-server, the operator and the worker image build and deploy with `make kind-deploy`.
- A new Rex session creates its RexSession, the worker starts, and the pane attaches
  (`rex@<name>:/workspace$`). Claude Code in the worker answers with a subscription token from
  `envFrom`.
- Idle suspend deletes the worker and keeps the PVC; the pane shows "suspended, press Enter to
  resume"; Enter resumes on the same PVC.
- The rex-server restart restores the sessions and the panes reattach.
- Closing a session suspends it after the grace period (`suspendReason: Closed`) and deletes the
  RexSession and its PVC when the retention ends. Opening a session with the same name before then
  binds it again with its data. A RexSession created with kubectl is bound by name.
- OSC 7501 from a worker reaches `status.programs` and `agentState`.
- Not verified: the Rex app's own "new session" action (only `rex new` from the CLI), a real tailnet,
  exec latency on a real cluster.

The Mac used for verification had no Docker daemon, so colima (VM with 6 CPU, 12 GiB) and
docker-buildx were installed with Homebrew. The kind cluster is `kind-rex`.

## Concerns

1. **Suspend still kills programs.** Panes come back, but in a new shell. Agents that save their
   conversations under `$HOME` can be resumed with their own command; restarting them automatically
   is parked in [notes/resume-agents-across-suspend.md](notes/resume-agents-across-suspend.md).
   Long silent jobs (no output, no OSC 7501) need a longer `idle.timeout`.
2. **Every keystroke goes through the API server.** `pods/exec` is fine on kind; on a managed cluster
   with a distant control plane, typing latency may be noticeable. An alternative is a small
   attach server in the worker reached directly over the Pod network, at the cost of its own
   authentication.
3. **Resume latency.** Scheduling plus image pull plus init. The worker image is large; pre-pulling it
   (a DaemonSet) or a slimmer image would help.
4. **RWO PVCs pin a session to a zone.** A resume can fail when that zone has no capacity.
5. **Tailscale sidecar vs Rex's built-in tsnet.** `rex server run --tailscale` embeds a tailnet node.
   It would remove a container and the socket wait; the sidecar keeps Tailscale independent of Rex.
6. **The rex-server is a single Pod.** While it restarts, every client is disconnected (the workers
   keep running). Rex has no clustering, so there is no way around this inside the premises.
7. **Single user.** One rex-server serves one person; multi-user would need Rex's login server and a
   rex-server per account.
