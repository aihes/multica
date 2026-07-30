---
name: multica-lark-base
description: "Use when a Feishu-backed Multica conversation asks to create or read a Feishu Base (多维表格), add tables, fields, or new records, or search existing records. Uses the task-scoped lark-cli broker; credentials never enter the Agent environment."
user-invocable: false
allowed-tools: Bash(lark-cli *)
---

# Feishu Base from a Multica Agent task

This is Multica's isolated `lark-cli`, not the server's unrestricted bare
binary. Use only the task-provided command. It is a credential-free
compatibility shim: Multica binds the current Feishu sender and Agent
installation to a server-private profile. App Secret, access tokens, refresh
tokens, profiles, and token files are never available in this workspace.

Authorization is isolated by Feishu Bot installation and the current Feishu
sender. Check it in the current task before Base operations; never infer
"already authorized" from chat history or another sender's successful command:

```bash
lark-cli auth status --verify
```

If authorization is missing, follow the authorization flow in
`multica-lark-documents` and its
`references/per-user-authorization.md`. Do not ask for credentials and do not
use another sender's URL, device code, profile, or token file.

## Read the version-matched instructions

Before choosing flags:

```bash
lark-cli skills read lark-base
```

For schema or record creation, also read:

```bash
lark-cli skills read lark-base references/lark-base-field-json.md
lark-cli skills read lark-base references/lark-base-record-upsert.md
lark-cli skills read lark-base references/lark-base-record-batch-create.md
lark-cli skills read lark-base references/lark-base-cell-value.md
```

## Create a Base

The only Base creation entry point is `base +base-create`. Prefer creating the
initial table and fields in one request:

```bash
lark-cli skills read lark-base
lark-cli base +base-create \
  --name "测试多维表格" \
  --table-name "数据" \
  --fields '[{"name":"名称","type":"text"}]'
```

Report the returned Base URL/token and table ID. Additional additive operations
are supported:

```bash
lark-cli base +table-create --base-token <base_token> --name "联系人" \
  --fields '[{"name":"姓名","type":"text"},{"name":"邮箱","type":"text","style":{"type":"email"}}]'

lark-cli base +field-create --base-token <base_token> --table-id <table_id> \
  --json '{"name":"备注","type":"text"}'
```

Create records only after reading the field definitions:

```bash
lark-cli base +field-list --base-token <base_token> --table-id <table_id>

lark-cli base +record-upsert --base-token <base_token> --table-id <table_id> \
  --json '{"客户":"示例客户","状态":"待联系"}'

lark-cli base +record-batch-create --base-token <base_token> --table-id <table_id> \
  --json '{"create_records":[{"客户":"客户 A","状态":"待联系"},{"客户":"客户 B","状态":"跟进中"}]}'
```

`+record-upsert` is creation-only in this environment: do not pass
`--record-id`. Batch creation accepts at most 200 records and the broker also
applies a bounded command-size limit.

## Read a Base

Resolve a URL or title first; do not guess tokens:

```bash
lark-cli base +url-resolve --url "<Base URL>"
lark-cli base +title-resolve --title "客户跟进"
```

Then inspect structure and read only the fields needed:

```bash
lark-cli base +base-get --base-token <base_token>
lark-cli base +table-list --base-token <base_token>
lark-cli base +field-list --base-token <base_token> --table-id <table_id>
lark-cli base +record-list --base-token <base_token> --table-id <table_id> \
  --field-id "客户" --field-id "状态" --limit 50
lark-cli base +record-search --base-token <base_token> --table-id <table_id> \
  --keyword "客户 A" --search-field "客户" --field-id "客户" --field-id "状态"
```

Also supported for targeted inspection: `+base-block-list`, `+table-get`,
`+field-get`, `+field-search-options`, and `+record-get`.

## Safety boundary

This capability is deliberately additive and read-oriented. Updating or
deleting existing records, fields, tables, views, or Bases is blocked.
Attachments, forms, dashboards, workflows, role/advanced-permission changes,
copy/move operations, raw API, profile/config access, `--yes`, `--as bot`,
local files, and `@file` JSON are blocked.

Never try any of these guessed aliases:

- `base +create`
- `base create`
- `base app create`
- `bitable +create`
- `sheets +create`

Do not use `--help`, `strings`, environment-variable scanning, raw APIs, or
another binary to discover or bypass the broker. If the broker rejects a
command, first re-read this Skill and check the exact command spelling. A
rejected guessed alias does not prove that Base is disabled. Only after the
documented command is rejected should you explain the unsupported operation and
request a reviewed capability extension.
