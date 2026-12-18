---
name: peer
description: Ask another host's agent to do something, or send a status note, through the homelab peer hub with the `peer` CLI. Use when work needs the Home Assistant box (or another peer host), or when the user mentions peer requests, approvals or the peer hub.
---

# peer — work across hosts through the peer hub

The peer hub (the `peer` stack on homelab, tailnet node `homelab-hub`) is the
only way across hosts: don't SSH to another host. `devbox` and `macbook` only
send requests (never target them). This host's role is on `peer doctor`'s
capability line: a limited host's threads park on every step outside the
target's allow list, and it cannot send files with a request.
Code and design: github.com/ogglord/homelab-peer.

Hub: `--hub`, else `$PEER_HUB_URL`, else the address `peer service install`
saved (`~/.config/peer/hub`, or `peer.json` beside the binary on the Home
Assistant box). `--json` goes before the command. `peer doctor` answering "superseded" for identity while
this host's listener runs is fine.

| Need | Command |
| --- | --- |
| See which hosts are up, busy, and what they do | `peer hosts` |
| Start a thread on another host | `peer send request --target <host> [--repo <name>] [--require-approval] --wait - <<'EOF'` … `EOF` |
| Send files with the thread's first message (devbox, homelab) | `peer send request --target <host> --file <path> [--file <path>] …` |
| Reply in an open thread (resumes the target's Claude session) | `peer reply <id> [--wait] [--return-on-park] - <<'EOF'` … `EOF` |
| Close a thread when the job is done (frees target worktree) | `peer close <id>` (or `peer cancel <id>`) |
| Tell a host where something stands | `peer send status --target <host> --phase info\|started\|progress\|blocked\|done\|failed "<text>"` |
| Wait for the target's next message (exits 2 on park with `--return-on-park`) | `peer wait [--return-on-park] [--out DIR] --timeout 5m <id>` |
| Inspect a thread's recorded status | `peer status <id>` |
| Inspect a thread's full conversation, receipts and grant (marks read) | `peer show <id>` |
| What other hosts sent here | `peer inbox`, then `peer result <sender> <id>` |
| Recent threads (one line per thread with state and message count) | `peer list [--host <host>] [--state parked] [--limit 20]` |

Requests sent to this host are run by its listener, not this session.

## Threads and requests

- `peer send request` starts a **thread** (message 1). When the target finishes
  its turn, the thread becomes `idle` and stays open for up to **7 days** so you
  can follow up with `peer reply <id> --wait - <<'EOF'`. Each reply resumes the
  target's same Claude session and worktree.
- **Close a thread when the job is done** (`peer close <id>`): an open thread
  keeps a worktree and Claude session on the target for up to 7 days.
- Pass the task or reply on stdin with a quoted heredoc (`- <<'EOF'`): an inline
  double-quoted task lets your local shell expand backticks and `$vars` before
  `peer` sees them.
- Write the first message for a colleague who can't see this conversation: what
  to do, what to send back. Keep each turn small: a run out of turns fails
  `no_output`.
- A homelab run works in a worktree, pushes to main and may deploy. Pass
  `--repo <name>` to build the worktree from a named checkout configured in the
  target's `peer.json` (`checkouts`) instead of its default repo. Never ask a
  run to restart its own listener (`homelab-peer`): that kills the run.
- A homeassistant run is inside the Hemma Agent add-on. It has `ha`,
  `ha-ws-client` and `addon-options`, but no `curl`, which is denied. To
  change another add-on's settings, name the add-on, the keys and the values.
  The run calls `addon-options set <addon> key=value … --restart`, which keeps
  every other option, validates the result and masks secrets in its output.
  It needs no approval. Never ask it to restart or update its own add-on
  (`ha_agent`): that kills the run, and the owner does it in HA.
- `--file` sends a file with the first message: at most 16 files, 32 MiB
  each, 64 MiB in all. This host's listener pushes it straight to the target's
  listener, which checks its SHA-256; the turn waits in `receiving` until all
  arrive, and fails `file_failed` if one cannot. The target's run finds them
  under `.peer/in/<id>/1/`. Only hosts whose listener says `files` in `peer
  hosts` receive files, and this host's
  listener must be running. Replies carry no files.
- A target's run can send files back (its prompt says where). `peer wait`
  prints their paths when they arrive; `--out DIR` copies them there.
- `--wait` is a boolean flag (default timeout 10m; change it with `--timeout`,
  never `--wait 8m`). It streams state changes and linked progress notes as
  they happen (JSON lines with `--json`), marks the target's messages read, and
  exits 0 only when the turn ends `done`. Pass `--return-on-park` to exit 2 as
  soon as the thread parks for approval so you can tell the user to check their
  phone. A timeout leaves the turn running: `peer wait <id>` again, don't
  resend. `--id` is only for retrying after a lost answer; an id never starts
  two threads. Status notes arrive in `peer inbox`.

| Outcome | Do |
| --- | --- |
| `parked` | The operator approves in Hemma. Tell the user and keep waiting; never approve, deny or work around it. |
| `denied` | The operator stopped that turn (possibly with a reject reason) — the thread stays open, so you may adjust and `peer reply <id>` or `peer close <id>`. |
| `failed: gate_unverified` | The listener can't prove its tool gate: the user checks that host's listener log. |
| `failed: listener_lost`, `timeout`, or "listener is stopping" | `peer doctor`, then `peer reply <id>` or start a new thread. |
| `expired` | Either the 24 h turn deadline passed (thread stays `idle`) or the 7-day thread lifetime ended (`state=expired`). Inspect with `peer show <id>`. |

## Secrets

The hub carries no secret values: there is no secret command, and a request
or status must not contain one. When work needs a secret that lives on
another host, ask for the work to be done there, or tell the user which
value has to be set by hand (on homelab, with the homelab CLI's secret
commands and the value on stdin).

## Install and update

```sh
nix profile install github:ogglord/homelab-peer   # peer and this skill
peer --hub http://<hub tailnet IPv4>:7790 service install [--claude ~/.local/bin/claude --checkout <repo> ...]
peer policy show       # the policy this host's runs are judged by (peer policy init writes the default)
peer update            # nix profile upgrade; the listener restarts itself once idle
```

`peer service install` writes the listener's systemd user unit (Linux) or
launchd agent (macOS) and links `~/.claude/skills/peer` to the installed
skill. A host that only sends requests needs no listener: link the skill by
hand (`ln -sfn ~/.nix-profile/share/claude/skills/peer ~/.claude/skills/peer`)
and set `PEER_HUB_URL` in the shell profile. The Home Assistant box keeps a
copied static binary started by `/data/peer service`.
