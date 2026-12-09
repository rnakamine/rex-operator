# Bringing agents back after suspend (not implemented)

Status: idea, parked. Nobody needs it yet; this records what was found so it can be picked up later.

## Problem

Suspend deletes the worker Pod, so the coding agent running in a pane is killed. After Enter resumes
the worker, the pane is a fresh `bash` and the user has to start the agent again by hand
(for example `claude --resume`).

## What cannot work within the premises

Keeping the same process needs a memory checkpoint and restore (CRIU, Kubernetes ContainerCheckpoint).
Kubernetes only standardizes taking a checkpoint, not restoring one, and it depends on the runtime.
That breaks "standard APIs and PVCs only, any cluster".

## What could work: restart the agent with its own resume command

The conversation history is under `$HOME` on the PVC, so restarting the agent with its resume command
looks to the user like the agent came back.

- Rex defines OSC 7577: a program tells the terminal how to start it again after a restart. Claude
  Code already emits it; a Rex pane on a Mac recorded `claude --resume <session-id>` with its cwd
  (`com.superlogical.terminal.program_resume_records`).
- On the rex-server these records are not kept for worker programs, because Rex trusts a record only
  from the pane's foreground process, which is `rexsession-shell`, not the agent.
- `rexsession-shell` relays every byte the worker writes to the pane, so it can read OSC 7577 itself
  and keep the latest command per pane on the rex-server's PVC.
- On reattach after a suspend, if the agent was running when the worker went away, start the dtach
  shell with the resume command first, then fall back to `bash -l` when it exits.

## Open questions to check first

1. Does Claude Code clear its OSC 7577 or OSC 7501 record when it exits normally? Without that, an
   agent the user had already quit would be restarted. Fallback: a `preStop` hook in the worker that
   writes each pane's foreground process to the PVC just before the Pod is deleted.
2. Do Codex, OpenCode and Pi emit OSC 7577? If not, they need resume commands configured per agent
   (for example in `rex-session-defaults`).
3. What is lost anyway: the turn in progress at the moment of a manual suspend (idle suspend never
   happens while an agent reports `working`), and processes the agent started, such as dev servers.
