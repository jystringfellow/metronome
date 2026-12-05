# Notify people about waits

To tell a repository's owning team about recorded PRs, see [team notices](team-notify.md).

A workstream can run one operator-configured, supervised [notify command](configuration.md). An open
ask addressed to a person has key `ask:<flagID>`. A slice waiting for review has key
`review:<sliceID>@<event-seq>`, where the sequence identifies the entry into `in_review`. Review waits
go to the distinct named approvers, or, if there are none, to the item's approver or owner. A head-only
update during review does not start a new round. Moving an open ask to a different person gives the
new addressee a separate wait/person pair. There are no reminders.

## Command input and report

`METRONOME_WORKSTREAM` names the workstream. `METRONOME_WAITS` names a JSON file with mode `0600` in
a private temporary directory, removed when the command finishes. For example:

```json
{
  "workstream": "example",
  "waits": [
    {
      "id": "n-<sha256 hex>",
      "wait": "ask:F3",
      "kind": "ask",
      "person": "pat",
      "since": "2026-12-02T16:00:00Z",
      "item_id": "I1",
      "ref": "ACME-1",
      "flag_id": "F3",
      "ask": "answer"
    }
  ]
}
```

`ref` is optional. `slice_id` is present for review waits and slice asks; `flag_id` and `ask` apply to
asks. There are no message bodies or delivery targets in the input; the adapter decides what to send
and where. The stable `id` is `n-` followed by the SHA-256 hex digest of the wait key, one NUL byte and
the person, in that order.

Deliver idempotently by `id`. If you have already delivered an ID, do not send it again: include it
in the report as delivered. On success, exit zero and write one UTF-8 JSON object to stdout:

```json
{"delivered":["n-<sha256 hex>"]}
```

The array must contain every issued ID exactly once, in any order. No extra fields, repeated fields,
or trailing data are accepted. The entire stdout report, including whitespace, is capped at 1 MiB;
overflow terminates the command's process group. A nonzero exit, invalid or incomplete report, or
record failure leaves the entire batch unacknowledged. Use durable adapter-side deduplication: even
after a successful send, Metronome may fail before its delivery record is written.

## Batching and privacy

The loop starts no command for an empty batch. Otherwise it issues at most the configured count (100
by default) and stops at a record byte budget. Unrecordable identities and individual pairs too large
for that budget are not issued. Pending pairs from a failed round come first in their original order;
stale pairs are dropped. Fresh pairs follow by oldest wait, then wait key, then person. Restarting
forgets retry order, not recorded deliveries. A successful round records the exact pairs it issued,
even if the underlying waits change during delivery. The forward-only event contains only wait keys
and persons in its payload; the event envelope dates the record.

Metronome parses stdout only as the report and never forwards it. It discards all stderr. Health and
service logs expose counts or fixed failure text, not child arguments, environment, or output.
The child does not inherit `METRONOME_TOKEN`, `METRONOME_CREDENTIALS`, `METRONOME_RUN_TOKEN`,
`METRONOME_SLACK_BOT_TOKEN`, `METRONOME_SLACK_APP_TOKEN`, `GH_TOKEN`, `GITHUB_TOKEN`, or GitHub App and
enterprise token settings.
It also does not inherit the captured `--db-env` URL or any configured HTTP or Notion bearer from
`serve`. Other environment variables are inherited. The command is trusted, not sandboxed: it runs with the service account's access,
including any credentials that account can load from disk. Configure only commands you trust.
See [startup secret handling](operations.md#startup-secret-handling) for same-UID and container PID 1 limits.

[Slack notices](slack.md) are separate from notification commands. The authenticated board is always
available for proposal decisions; with Socket Mode enabled, eligible new proposal DMs also allow the
named recipient to confirm or decline. The native sender sends a buttonless DM with a question preview
to the verified owner of an open ask flag by default. Verified people can use `settings slack off`,
`settings slack each`, or `settings slack digest --every 1h|4h|24h`. Digest mode replaces individual
posts with an oldest-first summary of open, unexpired asks across workstreams: up to 20 ask lines and
3,500 escaped UTF-8 bytes, including any overflow count and a board link. Entering or re-entering digest
mode or changing the interval starts a full wait; empty inboxes send nothing. See [Slack receipt
handling](slack.md#ask-dms) for retries and why a late receipt does not reset a newer schedule.
The sender still edits previously sent individual DMs on moves and closes, without answer text, but does
not edit digests or send separate reminders. Digest asks do not count as skips. These personal settings
are an exception to F129(7) for native Slack asks only.
They change neither proposal notices nor this command's protocol, schedules, or receipts. Operators still
configure the instance and control the notify command.

## Personal rules

With [verified sign-in](authentication.md), anyone can manage their own rules and browse or copy
live shared rules in the same workstream. Rules start private. Only the rule's owner can share,
unshare or remove it, not a workstream owner or operator acting on someone else's behalf.
An actor header or a run token is not a sign-in.

`metronome mcp --write` also needs verified sign-in for `list_rules` (read-only, with `shared: true`
for live shared rules) and the form-confirmed `add_rule`, `remove_rule`, `share_rule`, `unshare_rule`
and `copy_rule`. Confirming in your own client only permits sending the request and grants no new
permission. The tracker still decides who may change or copy the rule. MCP re-reads visible settings
before sending the write and asks for a new confirmation if they changed.

```sh
metronome login
metronome rule add --workstream example --trigger pr_ready_for_review --approver-only
metronome rule list --workstream example
metronome rule share N1 --workstream example
metronome rule list --shared --workstream example
metronome rule copy N2 --workstream example
metronome rule unshare N1 --workstream example
metronome rule remove --workstream example N1
```

`list` prints ID, trigger, `approver_only`, dropped count, pending count, shared status and copy
count for your live rules. `--shared` prints ID, trigger, `approver_only`, owner and copy count
for live shared rules, regardless of owner. Copy count measures reuse, not delivery: each new
copy increments the source's count once, and unsharing or removing a copy does not decrement it.

A copy takes the source rule's trigger and `approver_only` setting, not its owner, shared status
or matches. It belongs to the caller, starts private and matches only events after its own add.
Unsharing or removing the source prevents new copies but does not affect existing ones. Copying
an unshared, removed or other-workstream rule returns 404. If you already have a live rule with
the same trigger and `approver_only` setting, copying returns 409.

Use `POST /v1/workstreams/{name}/rules` to add a rule with `{"trigger":"item_done","approver_only":true}`.
Use `GET /v1/workstreams/{name}/rules` to list your rules, or add `?shared=1` to browse shared rules.
The `POST /v1/workstreams/{name}/rules/{id}/share`, `/unshare`, `/copy` and `/remove` actions accept
an empty body. `rule add --copy` and `copied_from` on the add route are no longer supported; use `copy`.
Use `--shared` instead of `--all`; the old `?all=1` query returns 400.

Rules contain no user-authored text, delivery targets, URLs or code. The trigger set is closed:

| Trigger | Stored events | Subject |
| --- | --- | --- |
| `item_done` | `item_done`, `release_done` | Item |
| `pr_ready_for_review` | `pr_ready_for_review`, `rework_fixed` | Slice |
| `pr_changes_requested` | `pr_changes_requested` (not `review_rework_requested`) | Slice |
| `flag_raised` | `flag_raised` | Item or slice the flag is on |

`--approver-only` matches the signed-in actor against the slice's named approvers when there are any,
otherwise the item's approver, or its owner if there is no item approver. Item subjects start with the
item approver. Matching uses state as it was at the event's stored sequence, not the current board.

### Delivering rule matches

Set `"rules": true` inside a workstream's `notify` config to start a separate `notify-rules <ws>`
loop. It uses the same configured command, actor, interval and batch limit as waits, with independent
scheduling and health. With `rules` absent or false no rules loop runs; waits behave as before. Only
the operator's instance file controls delivery. The adapter must handle `kind: "rule"` **first**,
before looking for wait-specific fields. The rules loop sets `METRONOME_NOTIFY_PHASE=rules` and
uses the same `METRONOME_WORKSTREAM`, `METRONOME_WAITS`, and `{"delivered":[...]}` report contract:

```json
{
  "workstream": "example",
  "waits": [
    {
      "id": "r-<sha256 hex>",
      "match": "rule:N1@42",
      "kind": "rule",
      "person": "pat",
      "since": "2026-12-03T09:00:00Z",
      "item_id": "I1",
      "ref": "ACME-1",
      "slice_id": "I1.1",
      "trigger": "pr_ready_for_review",
      "event": "rework_fixed"
    }
  ]
}
```

`id` is `r-` followed by SHA-256 hex of `match`, one NUL byte, and `person`. `person` is the rule
owner and `since` is the event timestamp. `ref`, `slice_id` and `flag_id` are optional; `flag_id`
identifies a `flag_raised` event. `trigger` is the rule's trigger; `event` is the actual stored event
type. Those values are captured at match time and survive plan changes that remove a slice.

A rule child cannot start during an active wait round, but a wait round can start while a rule
child is already running. There is no overall waits-before-rules ordering guarantee. The adapter
must tolerate concurrent invocations and deduplicate by ID. The wait loop does not wait for rule
requests or for rule delivery to finish. Both still use the same tracker and durable event store.
Rule batch, gate and child have a deadline of the greater of `every` and one minute. At the deadline
the command's process group is killed if still running. Recording has a separate five-second
deadline. Failures are reported on the rules loop only; it retries on its own schedule.

### Lifecycle and rollback

An event matches only after the rule's add sequence and before its removal sequence. A workstream
can hold at most 500 live rules, with no duplicate trigger and `approver_only` combination for the
same actor. A batch has at most 1000 pairs and a 768 KiB record budget. Outstanding matches are
capped at 100 per rule; the oldest are dropped first and counted. Removal releases any outstanding
matches: they leave the batch queue, but acknowledgements from an issued batch can still be recorded.
The latest 20 removed rules per actor within a workstream and at most 200 per workstream are retained,
along with their released keys. Pruned or already recorded keys are skipped, never requeued.

Request IDs for rule writes are scoped to the verified issuer/subject, mapped actor, workstream and
operation (including the source ID for copy or target ID for share, unshare or remove). A rule
command cannot reuse an ID bound to another command, and ordinary commands, workstream management
and tick refuse IDs bound to rule commands. A fresh `Idempotency-Key` on `POST /v1/tick` also binds
the ID, even if there is no housekeeping to do. The audit log records `tick_request_bound`, but the
tick response contains only housekeeping events. A repeat tick does not bind the same ID again;
it still checks for housekeeping. A no-op removal, share or unshare does not bind an ID.
An exact copy retry returns the original event without
incrementing the count, even if the source is now unshared or removed.

Design decision (2026-12-03): `rule_added`, `rule_removed` and `rule_matches_notified` are
forward-only events. The record payload contains only match keys and people. Disabling delivery
does not remove these events or pause matching. To roll back to a binary that predates them,
restore a backup from before the first rule event.

Sharing decision (2026-12-03): `rule_shared` and `rule_unshared` record the workstream and rule ID.
Only the owner can change sharing and it never crosses workstreams. A copy's `rule_added` records
`copied_from: {"rule_id":"N1","owner":"pat","seq":42}` for its immediate source, using the source's
`rule_added` sequence. Plain adds omit `copied_from`. Replay of older string-valued `copied_from`
events derives the owner and sequence from the recorded source rule. Sharing events, the new
provenance object and `tick_request_bound` are forward-only: to roll back to a binary that predates
this slice, restore a backup from before the first of those records.
