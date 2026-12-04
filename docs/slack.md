# Slack proposal notices

Metronome can DM the named recipient of a pending proposal a link to review it on the board, with optional
Confirm and Decline buttons. Slack gets generic status and the link, not the proposal's contents. With no
Slack block, neither the sender nor the Socket Mode receiver runs.
With authentication disabled, Metronome rejects a Slack block and sends no Slack notices.

## Test setup

Install a Slack app with a bot token in a test workspace. To enable buttons, enable Interactivity and
Socket Mode and create an app-level token with `connections:write`. No public request URL is needed.
Check the app's granted scopes before running the test:

| Method | Access to check |
| --- | --- |
| [`auth.test`](https://docs.slack.dev/reference/methods/auth.test/) | Bot token for the workspace |
| [`users.lookupByEmail`](https://docs.slack.dev/reference/methods/users.lookupByEmail/), [`users.info`](https://docs.slack.dev/reference/methods/users.info/) | [`users:read.email`](https://docs.slack.dev/reference/scopes/users.read.email/) together with `users:read` |
| [`conversations.open`](https://docs.slack.dev/reference/methods/conversations.open/) | `im:write` for a one-person DM |
| [`chat.postMessage`](https://docs.slack.dev/reference/methods/chat.postMessage/), [`chat.update`](https://docs.slack.dev/reference/methods/chat.update/), [`chat.postEphemeral`](https://docs.slack.dev/reference/methods/chat.postEphemeral/) | `chat:write` |
| [`apps.connections.open`](https://docs.slack.dev/reference/methods/apps.connections.open/) | App-level token with `connections:write` |

Put the bot token in `METRONOME_SLACK_BOT_TOKEN` and the app token in `METRONOME_SLACK_APP_TOKEN` through
the operator's secret store, not in JSON or the command line. `slack check` captures and unsets both;
`serve` captures both and removes them from its initial environment through the
[startup handoff](operations.md#startup-secret-handling). Logging and health redaction retain the exact
secrets. The runner, manager, intake, publisher,
notify, browser, `az`, and `gh` launchers strip both independently. With only the bot token, `serve`
continues to send link-only notices. Slack does not support `--secret-file` delivery for its tokens;
`--secret-files-only` rejects either direct token, so do not use that mode with a Slack block.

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
access to sign in to that board. The full diagnostic requires both tokens. It opens a Socket Mode
connection, waits for `hello`, checks the recipient using both identity methods, and posts and edits
a generic test DM without reading proposals:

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
confirmation flag or another required field is missing, the identity gate fails closed. For rollout,
the maintainer records sanitized `slack check` output and a real test-workspace DM, decision and update
in the PR description, not raw Slack responses.

## Delivery and Retry

The sender gets the lookup address from the proposal's named recipient. The mapped actor must already be lowercase;
when `actor_domain` is set the bare actor is combined with that domain, and otherwise the actor must
already be a full address. A case difference is not normalized into a match. The supervised loop reports
aggregate counts by skip reason, without identifying recipients.

Run one active sender per event store. Delivery is at least once: a crash or timeout after Slack accepts
the post but before Metronome records its receipt can lead to another DM. After the receipt is recorded,
even after a restart, Metronome edits the same message in the recorded workspace and retries failed edits
on a later scheduled pass. The event log holds the workspace, recipient, channel, timestamp, whether
buttons were posted, and the last rendered revision, not the message body, lookup address or token.
The public event feed does not expose the receipt.

The DM follows recorded confirmation and its linked result, decline, withdrawal, or expiry. Confirmation
and its successful effect are recorded together today; if no result is recorded, the notice stops at the
decision. An update removes the buttons. The sender never confirms a proposal or retries its effect.

## Decisions in Slack

Only newly posted pending notices can get buttons, and only after the first Socket Mode `hello`.
Metronome takes the maximum of the item's predicted and confirmed tiers and any pinned proposal tier.
An explicitly predicted zero or a recorded confirmation of zero counts; a defaulted tier without
recorded confirmation or an unresolved tier does not. Tier 3 and unknown tiers are link-only. The board
link remains the fallback, and old messages never gain buttons.

Metronome matches the workspace, clicking user, channel and original message timestamp to the durable
button receipt. It verifies the clicker with fresh `users.info` against the action's named addressee and
the same email and workspace rule used for posting. A callback's display name, email, text or response
URL is not evidence. Both decisions recheck the current tier and proposal rules under the engine lock.
Authorized history records the proposer, the person who acted and `via: slack` with the Slack team and
user IDs. A confirmation commits its linked effect and decision together; a decline only closes the proposal.

Metronome ACKs envelopes before checking identity or committing. An ACK is not proof of a decision. After
a crash or busy reply, click again if the proposal is still pending, or use the board. Slack redelivery cannot
apply the same decision twice; Metronome only reports an earlier result for the same verified Slack decision.
Other refused clicks get a generic best-effort reply. Health reports `busy` and `ephemeral_failed` counts.
