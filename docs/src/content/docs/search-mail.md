---
title: "Search mail"
description: "Search synchronized mail locally, use filters, search conversations, or check iCloud directly when freshness matters."
order: 12
category: Mail
summary: "Search locally by default, add useful filters, and opt into remote search only when you need a fresh provider check."
---

## Search your synchronized mail

```bash
icloud mail search invoice
```

Local search is the default. It can match subjects, senders, participants, readable message text, attachment metadata, and message IDs from the mail you have synchronized.

Local search only knows what has been synchronized. The summary shows when the searched folders last synced (`synced=`) and adds a `warning=` naming any folder that is more than 10 minutes out of date or has never synced. To sync first and then search in one step:

```bash
icloud mail search --from billing@example.com --sync
```

Useful filters include:

```bash
icloud mail search --from billing@example.com --unread
icloud mail search --participant teammate@example.com --subject launch
icloud mail search --attachment-type application/pdf
icloud mail search --after 2026-08-01 --before 2026-09-01
icloud mail search --flagged
```

Filters combine, so you can be specific:

```bash
icloud mail search invoice \
  --from billing@example.com \
  --unread \
  --after 2026-08-01
```

## Search conversations instead of messages

```bash
icloud mail search launch --result threads
```

This returns matching conversations rather than every matching message.

## Search a single folder

```bash
icloud mail search invoice --folder inbox
icloud mail search invoice --folder sent
icloud mail search invoice --folder Receipts
```

## Check iCloud directly

Use `--remote` when you want a fresh provider-side check without first doing a normal sync:

```bash
icloud mail search invoice --remote
icloud mail search invoice --remote --folder inbox
```

Remote search is useful for discovery. A remote hit has a temporary `rem_…` reference until you choose to cache it locally.

Read a remote hit directly. The message is cached on first read and then shown like any local message, with its `msg_…` ID and every link in full:

```bash
icloud mail message show rem_…
icloud mail message show rem_… --full
```

`--remote --cache` is the explicit form of the same thing:

```bash
icloud mail message show rem_… --remote --cache --full
```

To look at the provider summary without caching anything:

```bash
icloud mail message show rem_… --remote
```

Or cache selected hits without changing the normal sync position:

```bash
icloud mail sync --hydrate rem_…
icloud mail sync --hydrate rem_…,rem_…
```

Once cached, the result has normal stable local IDs such as `msg_…`; `--hydrate` prints it as `message_id=`.

## Search every remote folder

```bash
icloud mail search invoice --remote --all-folders
```

Folders are searched in parallel within the command's time budget. The summary shows how many were covered (`folders_searched=13/13`). If the search stops early, it says so in a `note=` and reports `more=true` with a `next_cursor`. Continue with that cursor:

```bash
icloud mail search invoice \
  --remote \
  --all-folders \
  --cursor rcur_…
```

`count=0` is only a final answer when there is no `next_cursor`.

## Get a sign-in code or verification link

When you are waiting for a sign-in code, magic link, or "verify your email" message:

```bash
icloud mail code --from example.com --wait 2m
```

This searches Inbox **and Junk** directly on iCloud, with no sync needed, and prints only the code or link plus the sender, subject, and time. With `--wait`, it keeps checking until a matching message arrives. Without `--from`, it considers any message from the last 15 minutes; change the window with `--since`:

```bash
icloud mail code --since 5m
icloud mail code --from github.com --json
```

If nothing matches, the command exits with a `not_found` error.

## Local pagination

```bash
icloud mail search invoice --limit 50
icloud mail search invoice --limit 50 --cursor cur_…
```

Local `cur_…` cursors and remote `rcur_…` cursors are different. Always reuse the cursor with the same search that produced it.

## VIP and blocked sender filters

If you use local sender preferences:

```bash
icloud mail search --vip
icloud mail search --blocked
```

See [Mailing lists and sender preferences](/docs/mailing-lists-and-sender-preferences).

## Repair local search

If search reports that some synchronized content still needs indexing:

```bash
icloud mail search repair
```

This works from already synchronized mail. It does not perform a normal mailbox sync.

For exact flags, see [`icloud mail search`](/docs/command-reference#icloud-mail-search).
