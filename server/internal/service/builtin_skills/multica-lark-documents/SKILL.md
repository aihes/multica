---
name: multica-lark-documents
description: "Use when a Feishu-backed Multica conversation asks to search, read, create, or safely update Feishu documents, or when the current sender must authorize Lark access. Uses the task-scoped lark-cli compatibility shim; credentials never enter the Agent environment."
user-invocable: false
allowed-tools: Bash(lark-cli *)
---

# Feishu documents from a Multica Agent task

Use the task-provided `lark-cli` command with native lark-cli syntax. It is a
credential-free compatibility shim: Multica resolves the current message
sender and this Agent's Feishu installation from the task token, then runs the
real lark-cli on the API host. App Secret, access tokens, refresh tokens,
profiles, and token files are never available in this workspace.

This capability exists only for a directly initiated Feishu conversation. Do
not copy channel identity variables into commands and do not ask the user for an
App Secret.

Authorization is isolated by Feishu Bot installation and the current Feishu
sender. The backend selects a server-private authorization directory using the
installation and a one-way digest of the sender's installation-scoped open_id.
Later Feishu tasks for the same Bot and sender reuse it automatically; another
Bot or sender always gets a different authorization directory and must
authorize independently. Even two people speaking to the same Agent in the
same group never share authorization.

Never infer authorization from chat history or from another person's successful
operation. Before saying "already authorized", execute the check in the current
task. Multica verifies that `whoami` resolves to the same Feishu open_id that
sent this message; a mismatch is revoked instead of reused.

## Authorization

Check current authorization:

```bash
lark-cli auth status --verify
```

Treat a successful command result as evidence only for the current sender. Do
not treat the Bot, Agent, group chat, workspace, or Agent owner as globally
authorized.

If user authorization is missing, start a non-blocking device flow:

```bash
lark-cli auth login --domain all --no-wait
```

Return the verification URL to the current sender and stop the current attempt.
This is a Feishu/Lark OAuth link and does not require a separate KnowFlow login.
The URL and device code belong only to this sender's task-scoped authorization
directory: never forward or reuse another user's URL or device code. After this
same user says authorization is complete, finish with the device code from the
first response:

```bash
lark-cli auth login --device-code <device-code>
```

Then re-run `auth status --verify` before operating on documents. If a different
Feishu account completed the OAuth page, verification fails and Multica clears
that mismatched state so the intended sender can start again.

For the full identity and state rules, read
`references/per-user-authorization.md`.

## Read the version-matched instructions

Before choosing document flags:

```bash
lark-cli skills read lark-doc
lark-cli skills read lark-doc references/lark-doc-fetch.md
```

For creation or updates, also read the matching reference:

```bash
lark-cli skills read lark-doc references/lark-doc-create.md
lark-cli skills read lark-doc references/lark-doc-update.md
```

## Supported operations

```bash
lark-cli docs +search --query "quarterly review"
lark-cli docs +fetch --doc "<URL-or-token>" --doc-format markdown
lark-cli drive +search --query "quarterly review"
lark-cli drive +inspect --url "<URL-or-token>"
```

Create and update bodies must travel through stdin with `--content -`; do not
place document content in process arguments:

```bash
printf '%s' '<title>Weekly report</title><text>...</text>' |
  lark-cli docs +create --title "Weekly report" --content -

printf '%s' '<text>New section</text>' |
  lark-cli docs +update --doc "<URL-or-token>" \
    --command append --content -
```

Safe update operations are `append`, non-empty `str_replace`,
`block_insert_after`, and `block_replace`. Whole-document overwrite, delete,
move, history revert, raw API, profile/config access, `--yes`, local file paths,
mail, calendar, contacts, and arbitrary IM operations are intentionally blocked.

Feishu Base (多维表格) creation and reads are documented separately in the
`multica-lark-base` skill. Use that skill instead of guessing Base commands.

If the broker rejects a command, do not work around it with curl, another
lark-cli binary, token files, environment inspection, or raw OpenAPI calls.
Explain the unsupported operation and ask for a product capability extension.
