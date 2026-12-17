# Initial prompt: `agt new --detach --prompt-file`

Status: implemented (`initial-prompt`).

## Problem

Starting an agent on a task used to take two commands and a wait:

```sh
agt new -d fix-tests          # (did not exist: new always attached)
sleep 10                      # hope the agent is up
agt send-input --compose fix-tests -- "$(cat TASK.md)"
```

Sent too early, the prompt reaches the PTY before the program has drawn its input field or turned
on bracketed paste. `compose` encodes for the terminal's modes as they stand when it runs, so the
text arrives unbracketed (its newlines become Enters) or is dropped by a program that clears its
input as it starts. Sent too late, it wastes time. Remotely, the sender has to stay connected
through the whole wait.

## Decision

```sh
agt new --detach --prompt-file TASK.md fix-tests
agt -H devbox new -d -w mono -p "bump the dependencies" deps
```

- **CLI.** `--prompt TEXT` or `--prompt-file FILE` (`-` reads stdin). The CLI reads the file on
  the client's machine, so it works with `--host`, drops trailing whitespace, and refuses an
  empty prompt, one that is not UTF-8, or one over 256 KiB (`protocol.MaxInitialPrompt`). It
  requires `initial-prompt` from the daemon, so an older daemon fails clearly instead of silently
  dropping the prompt. `--detach`/`-d` prints the session's address (`HOST/NAME` when remote)
  instead of attaching.
- **Protocol.** `CreateSession.Prompt`, appended after `Clone` under the `initial-prompt`
  capability. Without the capability the frame is unchanged.
- **Daemon to worker.** A 0600 file in the private sessions directory, named by `--prompt-file`.
  The worker reads and removes it at start, before marking the session running. Argv was ruled
  out: it shows the prompt in `ps` and caps its size.
- **Worker.** Holds the prompt until the program is ready, then submits it once through
  `compose` (`internal/worker/prompt.go`). See "The initial prompt" in ARCHITECTURE.md for the
  exact rules. In short:
  1. The program's own word (OSC 7501 idle or done) wins, and working or blocked means wait.
  2. Otherwise, wait for the input field. Agents known to report status (Claude Code, Codex) get
     15 s to report before the field counts.
  3. For agents with no field profile, fall back to "printed something, then quiet" after 5 s.
  4. Confirm: 1 s after the Enter, if the prompt's opening words are still in the field, press
     Enter again (3 Enters at most).
- **Observability.** The worker records a `prompt_delivered` info event saying which signal fired.

The daemon, not the client, owns the prompt, which follows from "sessions belong to agtd": `agt
new -d` from a laptop that sleeps a second later still gets its prompt submitted.

## Measured on real agents

These come from runs of `agt new -d --prompt-file`, from a scratch runtime root, against Claude
Code, Codex 0.177 and pi:

- **Claude Code** draws its input box about 1 s after start, before it handles Enter. A prompt
  sent at the field (output quiet for 500 ms) was pasted, but its Enter was dropped. Claude
  reports `idle` a moment later, and a prompt sent then went in at once (3 of 3 runs).
- **Codex** opens with "Trust this folder?" in a new directory, and "Update available … › 1.
  Update now (runs `brew upgrade`)" when a release is out. The field rules take the `› 1.` row
  for a prompt. Codex reports both dialogs as `blocked` and reports `idle` at its composer, so
  waiting for its word is both safe and prompt.
- **pi** reports no status. Its field appears almost at once, and it drops an Enter at varying
  points in its first seconds: a composed prompt sent by hand at 2 s failed, while ones at 1 s
  and 4 s went. Pressing Enter again while the text is still in the field submitted it in every
  run (3 of 3, each needing a second Enter).

## Alternatives considered

- **Client-side wait, then `SendInput{Compose}`.** No protocol change, but the client must stay
  connected and has to poll for readiness it cannot see as well as the worker can.
- **The agent's own argument** (`claude "…"`, `codex "…"`, configured per agent as
  `prompt_arg`). Reliable for those two, but it needs configuration for each agent, fails for
  agents without such an argument (pi, shells), puts the prompt in `ps` and is capped by argv's
  size. Readiness signals already exist in the worker for every agent that reports status or
  draws a known field.

## Not done

- No timeout that forces a known agent's prompt in while it reports `blocked`. A session stuck on
  a dialog keeps the prompt, and shows as `blocked`, until someone answers.
- A worker crash before submission loses the prompt. It is not persisted in `state.db`.
- The inbox's and overlay's "new session" do not take a prompt.
