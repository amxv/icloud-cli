---
title: "Changelog"
description: "User-visible release notes for icloud."
order: 99
category: Reference
summary: "What changed for people and agents using the CLI."
---

## 0.3.1 — 2026-12-11

- Help and reference examples for `mail code` and `mail search --sync` now use a neutral `example.com` sender.

## 0.3.0 — 2026-12-11

- `mail sync` no longer fails and saves nothing when a mailbox has fallen behind. It fetches message bodies over several connections at once, commits each page as it finishes, catches up newest mail first, and keeps going until folders are current or the `--timeout` budget is nearly used. A run that stops early reports `more=true` and `stop_reason=deadline` instead of an error, and the next run continues from there.
- Body downloads no longer have a fixed 10-second limit for a whole page; they time out only when the connection stops making progress.
- Added `icloud mail code`, which prints the newest sign-in code or verification link from Inbox and Junk straight from iCloud, optionally waiting for it with `--wait`.
- `mail search --remote --all-folders` now searches folders in parallel within the command's time budget, reports `folders_searched=`, explains an early stop in a `note=`, and never reports `more=false` alongside a `next_cursor`. One-folder remote search follows the same `more` rule.
- Remote search previews now decode single-part quoted-printable and base64 messages, so links and codes in previews are readable.
- Local search shows when the searched folders last synced and warns when that is more than 10 minutes ago or a folder has never synced. Add `--sync` to sync before searching.
- `mail message show` accepts a `rem_…` reference directly, caching it on first read, and lists the message's links in full. `mail sync --hydrate` prints the cached `message_id=`.

## 0.2.0 — 2026-08-11

- Expanded iCloud Mail into a comprehensive command family covering account setup and health checks, local state, folder discovery, sync and history, local and remote search, conversations, attachments, drafts, send/reply/forward, sender identities and signatures, folder management, message organization, imports/exports, mailing-list unsubscribe, S/MIME, and recovery tools.
- Added reviewed bulk selections and paged permanent-deletion workflows so agents and scripts can freeze the exact mail they intend to change before applying an action.
- Added local VIP, blocked-sender, and conversation-mute preferences for lightweight triage.
- Added a safe-retry Outbox for the send failures the CLI can prove are safe to replay, plus reconciliation tools for uncertain outbound results.
- Added compact text by default, explicit JSON/JSONL, strict JSON request schemas, request IDs, stable exit classes, shell completion, and generated man pages for automation.

## 0.1.0 — 2026-08-05

- Published the initial `icloud` package, native CLI wrapper, release workflow, and documentation site.
