---
name: multica-lark-documents
description: "Use when a Feishu-backed Multica conversation asks to search, read, create, or safely update Feishu documents, or when the current sender must authorize docs/drive access. Uses the task-scoped multica lark broker; credentials never enter the Agent environment."
user-invocable: false
allowed-tools: Bash(multica lark *)
---

# Feishu documents from a Multica Agent task

Use `multica lark`, not a directly installed `lark-cli`. Multica resolves the
current message sender and installation from the task token, then runs lark-cli
on the API host. App Secret, access tokens, refresh tokens, profiles, and token
files are never available in this workspace.

This capability exists only for a directly initiated Feishu conversation. Do
not copy channel identity variables into commands and do not ask the user for an
App Secret.

## Authorization

Check current authorization:

```bash
multica lark auth status --verify
```

If user authorization is missing, start a non-blocking device flow:

```bash
multica lark auth login --domain docs,drive --no-wait
```

Return the verification URL to the user and stop the current attempt. After the
user says authorization is complete, finish with the device code from the first
response:

```bash
multica lark auth login --device-code <device-code>
```

Then re-run `auth status --verify` before operating on documents. Authorization
is per Multica user and per Feishu Bot installation; never reuse another
sender's device code.

## Read the version-matched instructions

Before choosing document flags:

```bash
multica lark skills read lark-doc
multica lark skills read lark-doc references/lark-doc-fetch.md
```

For creation or updates, also read the matching reference:

```bash
multica lark skills read lark-doc references/lark-doc-create.md
multica lark skills read lark-doc references/lark-doc-update.md
```

## Supported operations

```bash
multica lark docs +search --query "quarterly review"
multica lark docs +fetch --doc "<URL-or-token>" --doc-format markdown
multica lark drive +search --query "quarterly review"
multica lark drive +inspect --url "<URL-or-token>"
```

Create and update bodies must travel through stdin with `--content -`; do not
place document content in process arguments:

```bash
printf '%s' '<title>Weekly report</title><text>...</text>' |
  multica lark docs +create --title "Weekly report" --content -

printf '%s' '<text>New section</text>' |
  multica lark docs +update --doc "<URL-or-token>" \
    --command append --content -
```

Safe update operations are `append`, non-empty `str_replace`,
`block_insert_after`, and `block_replace`. Whole-document overwrite, delete,
move, history revert, raw API, profile/config access, `--yes`, local file paths,
mail, calendar, contacts, and arbitrary IM operations are intentionally blocked.

If the broker rejects a command, do not work around it with curl, a directly
installed lark-cli, token files, environment inspection, or raw OpenAPI calls.
Explain the unsupported operation and ask for a product capability extension.
