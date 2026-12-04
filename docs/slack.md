# Slack ask and proposal notices

Metronome can DM the named recipient of a pending proposal a link to review it on the board. Slack
gets generic status and the link, not the proposal's contents. The same app can DM the current
owner of an open ask. With no Slack block, no sender runs.
With authentication disabled, Metronome rejects a Slack block and sends no Slack notices.

## Test setup

Install a Slack app with a bot token in a test workspace. Check the app's granted bot scopes against
the Slack method references before running the test:

| Method | Access to check |
| --- | --- |
| [`auth.test`](https://docs.slack.dev/reference/methods/auth.test/) | Bot token for the workspace |
| [`users.lookupByEmail`](https://docs.slack.dev/reference/methods/users.lookupByEmail/) | [`users:read.email`](https://docs.slack.dev/reference/scopes/users.read.email/) together with `users:read` |
| [`conversations.open`](https://docs.slack.dev/reference/methods/conversations.open/) | `im:write` for a one-person DM |
| [`chat.postMessage`](https://docs.slack.dev/reference/methods/chat.postMessage/), [`chat.update`](https://docs.slack.dev/reference/methods/chat.update/) | `chat:write` |

Put the bot token in `METRONOME_SLACK_BOT_TOKEN` through the operator's secret store, not in JSON or
the command line. The `slack check` process and `serve` capture and unset it; logging and health
redaction retain the exact secret after it leaves the environment. The runner, manager, intake,
publisher, notify, browser, `az`, and `gh` launchers also strip this variable independently.

Configure the instance:

```json
{
  "version": 1,
  "board_url": "https://board.example.com/",
  "auth": {
    "issuer": "https://issuer.example.com",
    "audience": "metronome",
    "client_id": "example-board",
    "actor_claim": "email",
    "actor_domain": "example.com",
    "require_email_verified": true,
    "board_origin": "https://board.example.com"
  },
  "slack": {"email_domains": ["example.com"], "every": "1m"}
}
```

Set `board_url` to the URL that serves the board, including its path if applicable. Set `auth.board_origin`
to the origin without a path for [board sessions](authentication.md#board-sign-in). Recipients need
access to sign in to that board. To test the same identity gate and post and edit a generic test DM
without reading any proposals, run:

```sh
metronome slack check --config instance.json --email pat@example.com
```

The check reports received, missing, or denied fields without printing email addresses, workspace and
user IDs, or the token. A recipient must have the same `team_id` as `auth.test` and the same exact,
already lowercase `profile.email` as the input, with an address domain in `email_domains`. Slack must
return `is_email_confirmed: true` and explicit false values for `deleted`, `is_bot`, `is_restricted` and
`is_ultra_restricted` in its [user object](https://docs.slack.dev/reference/objects/user-object/).
A true value for any of `is_external`, `is_stranger`, `is_workflow_bot` or `is_app_user` also denies
delivery. These supplemental flags can be absent; their absence does not establish workspace membership.
A scope grant, successful lookup, or the OIDC claim is not proof of Slack email confirmation. If the
confirmation flag or another required field is missing, neither the diagnostic nor the sender opens a DM. For rollout,
the maintainer records the sanitized `slack check` output from a real test workspace in the PR
description, not the raw Slack response.

## Delivery and Retry

The sender gets the lookup address from the proposal's named recipient. The mapped actor must already be lowercase;
when `actor_domain` is set the bare actor is combined with that domain, and otherwise the actor must
already be a full address. A case difference is not normalized into a match. The supervised loop reports
aggregate counts by skip reason, without identifying recipients.

Run one active sender per event store. Delivery is at least once: a crash or timeout after Slack accepts
the post but before Metronome records its receipt can lead to another DM. After the receipt is recorded,
even after a restart, Metronome edits the same message in the recorded workspace and retries failed edits
on a later scheduled pass. The event log holds the workspace, channel, timestamp and last rendered revision,
not the message body, lookup address or token. The public event feed does not expose the receipt.

The DM follows recorded confirmation and its linked result, decline, withdrawal, or expiry. Confirmation
and its successful effect are recorded together today; if no result is recorded, the notice stops at the
decision. The sender never confirms a proposal or retries its effect. All notices are link-only regardless
of tier; there are no Slack buttons, callbacks, or new action kinds. The link shows the pinned proposal,
with Confirm and Decline only for the signed-in addressee while it remains pending.

## Ask DMs

A decide, answer, approve, verify, merge, or review ask flag gets one DM per ownership span. The message
contains the item ref and title, slice or item-level label, ask type, up to 240 characters of the
normalized question, a next-step hint, and an item link. Unlike proposal notices, these messages disclose
a question preview to Slack; do not put secrets in questions. Merge and review hints point to GitHub.
Generic PR review waits are not ask flags and are neither sent nor counted as skips. There are no reminders.

When the ask moves, the old DM is edited to name the next owner (or say it is no longer assigned).
The new owner gets a new DM if the ask is still open, even when it returns to a previous owner. A later
close does not overwrite earlier move edits. A close edits the most recent DM with the recorded resolution
and resolver, if any, but never the answer text. There is nothing to edit for an unsent span. Edits use
the original workspace and continue even after the recipient opts out.

`metronome settings show` shows your effective preference. `metronome settings slack off` stops new
ask posts to you; `metronome settings slack each` (the default) enables posts for open spans without
receipts. There is no digest. The corresponding API is `GET /v1/me/settings` and
`POST /v1/me/settings/notify-slack` with `{"mode":"off"}` or `{"mode":"each"}`. Only the verified signed-in
person can read or change their own setting. This is the personal native Slack **ask** exception to
F129(7): operators still configure the instance and notify command, and this preference changes neither
proposal DMs nor the notify-command protocol.

In `/healthz`, `slack_asks.skipped` gives last-observed counts of open asks whose current owner has not
received a DM. Posts with a receipt pending are reported separately, not counted as skips. An empty
owner counts as `no_owner`; otherwise invalid actor, denied domain, missing Slack user, or denied Slack
identity takes precedence over `off`. A missing key is zero. Verification rotates through large backlogs,
so mapping results can reflect an earlier pass; a mapping that has not been checked does not count as
`off`. A failed Slack workspace or user lookup invalidates the affected observations; transport errors
are not identity skips. Ask work has its own budget after proposal work. The budget stops new writes
from starting; a write already started keeps the Slack client's normal request timeout and a separate
receipt-recording window, subject to service cancellation. Slack's `Retry-After` cools down only the
affected API method.

The event log stores the ownership span, operation, workspace, channel and timestamp, not the question,
answer, or token. The public event feed redacts receipts. If Slack confirms a write but the tracker
cannot confirm the receipt, the sender keeps it in a bounded in-memory queue and retries only recording.
A full queue prevents further writes. A lost Slack response, a crash before a durable receipt, or a fenced
ambiguous commit that did not land can still cause a duplicate. A committed receipt survives restart.
