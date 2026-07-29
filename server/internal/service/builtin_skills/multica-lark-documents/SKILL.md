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

Authorization is isolated by Agent installation and Multica user. After a
successful device flow, the backend saves the private profile in persistent
storage. Later Feishu tasks for the same Agent and sender reuse it
automatically; another Agent or sender must authorize independently.

## Authorization

Check current authorization:

```bash
lark-cli auth status --verify
```

If user authorization is missing, start a non-blocking device flow:

```bash
lark-cli auth login --domain all --no-wait
```

Return the verification URL to the user and stop the current attempt. This is a
Feishu/Lark OAuth link and does not require a separate KnowFlow login. After the
user says authorization is complete, finish with the device code from the first
response:

```bash
lark-cli auth login --device-code <device-code>
```

Then re-run `auth status --verify` before operating on documents. Authorization
is per Multica user and per Feishu Bot installation; never reuse another
sender's device code.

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
