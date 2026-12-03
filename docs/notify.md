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
`GH_TOKEN`, `GITHUB_TOKEN`, or GitHub App and enterprise token settings. Other environment variables
are inherited. The command is trusted, not sandboxed: it runs with the service account's access,
including any credentials that account can load from disk. Configure only commands you trust.
