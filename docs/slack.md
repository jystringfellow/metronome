# Slack proposal notices

Metronome can DM the named recipient of a pending proposal a link to review it on the board. Slack
gets generic status and the link, not the proposal's contents. With no Slack block, no sender runs.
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
the command line. `slack check` captures and unsets it; `serve` captures it and removes it from its
initial environment through the [startup handoff](operations.md#startup-secret-handling). Logging and
health redaction retain the exact secret. The runner, manager, intake,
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
