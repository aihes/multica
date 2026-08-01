# Per-user Feishu authorization

## Identity boundary

Every command is bound to all of the following server-attested values:

1. the Feishu Bot installation connected to this Agent;
2. the Multica member or installation-scoped channel guest attributed as the
   direct human initiator of this task;
3. the installation-scoped Feishu open_id bound to that Multica user.

The Agent cannot supply or override any of these values. Multica stores the real
lark-cli state on the API host under a private directory selected by the Bot
installation and a one-way digest of the current sender's open_id. The Agent
sees only the task-scoped `lark-cli` shim.

Consequences:

- The same sender and same Bot reuse their authorization.
- A different sender using the same Bot receives a different authorization
  directory.
- The same sender using a different Bot receives a different authorization
  directory.
- A group conversation does not create group-wide authorization. Each message
  still resolves its own sender.
- A workspace owner, Bot creator, Agent owner, or previously authorized member
  does not authorize anyone else.
- A channel guest does not need a Multica login or member row. Their shadow user
  exists only for durable attribution and per-sender authorization isolation.

## Required check

Run this in the current Feishu-backed task:

```bash
lark-cli auth status --verify
```

Only a successful result from this command proves that the current sender is
authorized. Do not rely on prior assistant text, conversation summaries, or a
successful command performed for another user.

## Missing authorization

Start a sender-specific non-blocking flow:

```bash
lark-cli auth login --domain all --no-wait
```

Return the generated OAuth URL to the current sender. Keep the returned device
code in this conversation and stop. Never copy a URL or device code from
another sender.

After the same sender confirms completion:

```bash
lark-cli auth login --device-code <device-code>
lark-cli auth status --verify
```

Multica compares the authorized account's open_id with the current sender. If
someone else completed the link, the private state is revoked and the current
sender must start a new flow.

## Operational boundary

Never attempt to locate, read, copy, export, or modify the authorization
directory. Never request an App Secret, access token, refresh token, profile
file, or token file from the user. Never invoke another lark-cli binary, raw
OpenAPI, curl, or environment inspection to bypass the task-scoped broker.
