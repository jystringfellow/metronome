# Slack ask and proposal notices

Metronome can DM the named recipient of a pending proposal a link to review it on the board, with optional
Confirm and Decline buttons. Slack gets generic status and the link, not the proposal's contents. The same
app sends DMs to the current owner of an open ask, with Approve buttons for eligible item-level plan
and amend asks, and Answer modals for eligible free-text asks. With no Slack block, neither the sender nor
the Socket Mode receiver runs.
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
| [`views.open`](https://docs.slack.dev/reference/methods/views.open/) | Bot token for the installed app; Interactivity enabled |
| [`apps.connections.open`](https://docs.slack.dev/reference/methods/apps.connections.open/) | App-level token with `connections:write` |

Put the bot token in `METRONOME_SLACK_BOT_TOKEN` and the app token in `METRONOME_SLACK_APP_TOKEN` through
the operator's secret store, not in JSON or the command line. `slack check` captures and unsets both;
`serve` captures both and removes them from its initial environment through the
[startup handoff](operations.md#startup-secret-handling). Logging and health redaction retain the exact
secrets. The runner, manager, intake, publisher,
notify, browser, `az`, and `gh` launchers strip both independently. With only the bot token, `serve`
still sends link-only proposal notices and buttonless ask DMs. Slack does not support `--secret-file`
delivery for its tokens; `--secret-files-only` rejects either direct token, so do not use that mode
with a Slack block.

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
user IDs, or the token. A recipient must have the same `team_id` as `auth.test` and a `profile.email`
equal to the input once ASCII letters in both are lowercased, so `Pat@Example.com` matches `pat@example.com`
but no other case folding applies. The input address, which must be lowercase, must have its domain in
`email_domains`. Slack must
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
already be a full address. A case difference in the actor is not normalized into a match; Slack's
`profile.email` is compared with the address ignoring ASCII letter case only. The supervised loop reports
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

## Ask DMs

By default, a decide, answer, approve, verify, merge, or review ask flag gets one DM per ownership span. The message
contains the item ref and title, slice or item-level label, ask type, up to 240 characters of the
normalized question, a next-step hint, and an item link. Unlike proposal notices, these messages disclose
a question preview to Slack; do not put secrets in questions. Merge and review hints point to GitHub.
Generic PR review waits are not ask flags and are neither sent nor counted as skips. There are no reminders.

When the ask moves, the old DM is edited to name the next owner (or say it is no longer assigned).
The new owner gets a new DM if the ask is still open, even when it returns to a previous owner. A later
close does not overwrite earlier move edits. A close edits the most recent DM with the recorded resolution
and resolver, if any, but never the answer text. Standard move and close edits put this status first,
retain the posted header, bounded question preview and escaped item link, and remove the hint and buttons.
The status stands alone, for example “Moved to sam.” or “Answered by pat.”; only a status-only edit
without an item uses the prefix “Metronome ask F1:”.
Review and merge asks closed by a PR outcome show “Closed: PR merged.” or “Closed: PR closed.”;
review outcomes show “Closed: review submitted.” without resolver attribution.
The receipt captures redacted, normalized ref and title before sending and preserves them through retries.
Legacy receipts reconstruct missing fields at replay, or use current context when available; without an
item the edit is status only. Explicitly empty posted fields stay empty. There is nothing to edit for an unsent span. Edits use
the original workspace and continue even after the recipient opts out.

`metronome settings show` shows your effective preference. `metronome settings slack off` stops new
ask posts to you; `metronome settings slack each` (the default) enables posts for open spans without
individual receipts. `metronome settings slack digest --every 1h|4h|24h` switches to a periodic inbox DM.
The corresponding API is `GET /v1/me/settings` and `POST /v1/me/settings/notify-slack` with `{"mode":"off"}`,
`{"mode":"each"}`, or `{"mode":"digest","every":"4h"}` (also accepts `1h` and `24h`). `every` is required
in digest mode and must be omitted otherwise. Only the verified signed-in
person can read or change their own setting. This is the personal native Slack **ask** exception to
F129(7): operators still configure the instance and notify command, and this preference changes neither
proposal DMs nor the notify-command protocol.

A digest is due one full interval after entering or re-entering digest mode, changing the interval, or
recording a digest for the current schedule. Setting the same interval again does not reset it. An empty
inbox sends nothing; later open asks can go out on the next Slack poll. Each digest summarizes open,
unexpired ask flags across all workstreams, including ones with an individual DM, oldest first. It lists up
to 20 single-line summaries with bounded question previews and no answers. The complete escaped text fits
within 3,500 UTF-8 bytes, including the `and N more` count when truncated and a link to `board_url`. Digests
have no buttons and are not edited when asks close, move or expire. The sender rechecks the rendered inbox
and schedule before posting; if they changed, it leaves delivery to a later poll. A later scheduled digest
may include asks that are still open, but there are no separate reminders or catch-up bursts. Individual DMs
already sent still get move/close edits.

In `/healthz`, `slack_asks.skipped` gives last-observed counts of open asks whose current owner has not
received a DM. Digest-mode asks are excluded, even if Slack identity lookup would fail. Posts with a receipt
pending are reported separately, not counted as skips. An empty
owner counts as `no_owner`; otherwise invalid actor, denied domain, missing Slack user, or denied Slack
identity takes precedence over `off`. A missing key is zero. Verification rotates through large backlogs,
so mapping results can reflect an earlier pass; a mapping that has not been checked does not count as
`off`. A failed Slack workspace or user lookup invalidates the affected observations; transport errors
are not identity skips. Ask work has its own budget after proposal work. The budget stops new writes
from starting; a write already started keeps the Slack client's normal request timeout and a separate
receipt-recording window, subject to service cancellation. Slack's `Retry-After` cools down only the
affected API method.

For individual DMs the event log stores the ownership span, operation, workspace, channel and timestamp.
A digest stores only person, schedule basis sequence, channel, timestamp, listed count and overflow count,
not per-ask receipts, message text or notification-command records. The public event feed redacts receipts.
If Slack confirms a write but the tracker
cannot confirm the receipt, the sender keeps it in a bounded in-memory queue and retries only recording.
A pending digest blocks another for that person and keeps its original `slack-digest:<person>:<basis_seq>`
request ID. A late receipt neither restarts a disabled schedule nor resets a newer one. A full
queue prevents further writes. The engine reconciles an ambiguous receipt against the stored event log before
validating another write or advancing a tick. If it cannot prove the receipt was stored or absent, it pauses
new sends and writes, including proposal posts and updates that were already selected for delivery.
A committed receipt survives restart. A lost Slack response or a crash before the
receipt commits can repeat a digest. If PostgreSQL fences the writer, a controlled reopen must replay the
event log; Metronome does not assume the append succeeded or bypass the fence.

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

### Auto-merge hold notices

`auto_merge_hold` asks are delivered with the PR, hold deadline and board link. Holds require
recorded green checks on every unmerged sibling; preserved approval during a failed-check rerun cannot
start a new hold. Holds also require
current-head required AI reviews, whether approved by a human or delegate. Notices include
`metronome merge veto I1.1 --reason TEXT` instead of an answer hint; these system asks cannot be
answered. Authorized signed-in board users can enter a Veto reason in the item dialog. The veto
persists across new heads and sends its reason to the rework runner. Clearing it requires an
explicit authorized clear or a live verified write-access human approval. There are no new Slack
write controls. A verified human override clears the veto but keeps that head manual, even if auto
tiers remain enabled. Recording the PR merge also clears its veto. The board shows the reason
alongside the real next step, and offers Veto only to signed-in item owners, item/slice approvers
and workstream owners. Settled activity still gates merge readiness. If approval verification is
unavailable, including a missing verifier, the tracker retries without changing the hold or veto.

At expiry, the poller rechecks live readiness and approvals before persisting a fenced attempt
and issuing one head-pinned merge write. Eligibility loss falls back to a manual ask; unready
work cancels the hold without a ready merge ask.

## Direct plan and amend approval asks

An eligible item-level plan or amend approval DM posted after Socket Mode `hello` has one **Approve**
button. The DM discloses its pinned plan or amend revision, live tier, slice count (patch count for
an amend), affected amend positions and, for plans only, every assumed decision. Amend approvals
do not accept new assumptions and omit the baseline answered decisions, which may change independently
of the amend revision. If the complete escaped plan decisions
would exceed the message limit, it says `Approving accepts N assumed decisions — review on the board`.
The approval section stays below 2,800 characters. These disclosures send plan assumptions to Slack;
run-token and GitHub credential patterns are redacted before normalization, truncation and Slack
escaping, including in decisions already in history. Keep secrets out of plans and decisions as well
as questions; pattern redaction cannot recognize every secret.

Approval requires a known tier below 3: **tier-3 plans cannot be approved from Slack**. Unknown,
out-of-range and defaulted unconfirmed tiers have no approval button. A recorded confirmation of
zero counts. The maximum predicted and confirmed tier is stored as the displayed tier and checked
again at the click. Any difference, even between two eligible tiers, refuses with no events.
The recipient must be the ask's current owner and qualify as an active item owner or distinct named
approver in sign-in mode; auth-off mode retains its board-actor requirement. Existing plan and amend
rules still apply, including the separate approver for a hand or tokenless claimant proposal.
Slack cannot approve a self-proposed hand or claimant plan or amend. This action accepts existing
assumptions; it provides no tier or decision overrides.

The stored post receipt pins the owner span, Slack recipient, displayed tier and exactly one plan or
amend revision. Older actionable receipts lacking a displayed tier remain replayable but cannot
authorize a fresh approval; use the board. An exact verified replay of an approval already committed
with such a receipt can still report its recorded result.
A fresh `auth.test` and `users.info` must verify the clicker against that owner before every attempt,
including a redelivery. A moved, closed, replaced or tick-invalidated ask cannot authorize a fresh
approval. Moving away and back does not revive an old button. Approval uses the same command events
and authorization as the board, adds `via: slack` and Slack identity audit to the direct approval event,
and triggers an edit removing the buttons. If an open ask loses eligibility or its revision or tier
changes, the sender permanently disables that message’s buttons and records a separate `disable`
receipt. It neither reposts the DM nor re-enables buttons if eligibility returns; later move and close
edits still update that message. Eligible approval posts without buttons also pin the revision, but
have no action, recipient or tier metadata and cannot authorize a click or acquire buttons later.
Approval edits keep the 60-rune header, pinned revision and bounded board link, without question or
decision text; disable edits start with “Buttons disabled — review on the board.” Legacy buttonless
receipts without a revision retain the standard layout. Receipt coordinates remain redacted from event readers;
unverified event readers also lose the Slack team and user IDs, while retaining actor, item and `via`.

A ten-second worker deadline covers admission, identity calls and waiting for the engine lock. Once
admitted to commit, the append runs without that cancellation. A commit error can follow a durable
write, so the reply is neutral and asks the person to check the board. The deterministic ownership-span
request ID prevents a second approval batch. An exact, freshly verified redelivery returns
`Metronome already recorded this decision.` with no new events; mismatched replays are refused.
While an approval is uncertain, all event appends pause, including board approvals, tick writes and
delivery receipts. The next write automatically reconciles the deterministic batch from stored
history: a committed batch is projected without another append; a proven absent batch clears the
fence so the pending command can proceed under its usual authorization. Failed recovery reads or
unexpected history leave the fence in place. No Slack re-click or restart is needed for recovery.
A later verified Slack retry returns the recorded result if Slack committed, or is refused without
writing if the board approved instead.

## Answering ask DMs

Eligible decide, answer and verify asks, and slice-level approve asks, posted after Socket Mode `hello`
have an **Answer** button. Clicking opens a modal with `views.open`, an escaped question preview, and a
multiline `plain_text_input` with min_length 1 and max_length 3000 characters. Choice buttons await
structured options in the flag model. An item-level approve ask cannot be answered as free text;
eligible plan and amend approvals retain their separate Approve button. An auto-approval verify notice
can be answered without approving a plan. Parked/about-to-park amend asks remain answerable when tick
would not close them.

Thread-backed triage asks have no Answer button; a previously delivered button is disabled if
unanswered inline threads arrive. Reply to or resolve those threads on GitHub, or request a fix.
Answering a conversation/review-comment-only triage ask marks its tracked comment IDs handled and
durably clears the ask, including on replay. A changed PR, head or slice status refuses the answer
before tick cleanup runs.

Opening and submitting both perform fresh `auth.test` and `users.info`/`checkUser` checks against the
receipt owner's mapped email. `view_submission` rechecks the durable receipt, current owner span,
addressed-person authority (board actor membership with auth off), live known tier below 3 and tick invalidations. Switching delivery preferences
to digest does not revoke an already-delivered Answer button; the opening precheck returns the question
in the same engine snapshot without applying delivery filters. Closed, moved (even away and
back), timed-out or otherwise invalidated asks refuse with zero events and no housekeeping writes.
Tier 3, unknown/out-of-range/defaulted-unconfirmed tiers and ineligible recipients get no Answer button;
forged interactions refuse as well.

The tracker requires valid UTF-8, at most 8192 bytes, no control characters except newline/tab, and a
nonblank answer after trimming. Slack's 3000-character input limit does not replace this byte limit.
Valid answers are stored exactly as entered, including surrounding whitespace and literal mention/link
syntax such as `<!channel>`. Submitted answers never appear in DM close edits, ephemeral replies or
logs. Closing edits remove buttons and retain ask context as described above. An open Answer button
disable edit retains the posted header, question, board link and next-step hint.

The modal's `private_metadata` is an opaque random handle, bound to owner span, team, user and DM
coordinates in memory. The mutex-guarded table holds at most 128 handles total and four per
Slack team/user pair, for 15 minutes each. Expired entries are reclaimed; reaching either limit
refuses new opens without evicting existing handles, and a failed `views.open` releases its handle.
Handles are never persisted. Unknown, expired and post-restart submissions refuse with zero events;
use the original eligible button to open a fresh modal. Submitted handles remain until expiry so
redelivery can reach the engine's exact replay check; they count toward both limits.

Success records the board's `flag_resolved` command with owner and direct `via: slack`, `slack_team_id`
and `slack_user_id` audit. Ordinary board/CLI answers and proposal-confirmation effects keep their
existing payloads. Verified authorized history retains the audit; unverified readers retain actor,
flag ID and `via` while losing Slack identity IDs. Routing receipts remain fully redacted.
The deterministic request ID is `slack-ask:answer:<flagID>:<ownedSeq>`. An exact freshly verified replay
with matching actor, answer and audit returns `Metronome already recorded this decision.` and writes
nothing; mismatched replay refuses. The ten-second deadline covers admission, identity calls and
engine lock waiting, and commit uses `context.WithoutCancel`. An uncertain append gets the same neutral
reply and reconciliation fence as direct approvals, so a lost acknowledgement cannot append twice.
Both answer phases share the bounded Socket Mode workers and early ACK/busy behavior. Generic refusal
replies use only the handle's bound DM destination; unknown handles provide no trusted reply destination.

Release sign-off needs deployment evidence and remains board/CLI-only. Merge asks stay on
the board/GitHub and review asks on GitHub, despite the broader issue's intent. Plan/amend declines,
tier overrides and decision overrides also require the board/CLI. Manual approval flags and automatic
approval notices confer no direct approval action. Bot-only and pre-hello DMs and digests remain
buttonless; existing DMs never gain buttons later.

A custom notifier may share this Slack app only as a **poster**. Metronome owns interactivity and
events through its Socket Mode receiver; do not install another interaction receiver for the shared app.

Before enabling Answer buttons, take a compatible backup and review the
[forward-only answer receipt and rollback boundary](operations.md#staging-and-rolling-back-runtime-loop-management).
Posting the first actionable Answer DM crosses that boundary even without a submission.

Before rollout, perform a manual real-workspace check: record sanitized `slack check` diagnostics,
verify eligible plan and amend disclosures and buttons, approve each and confirm its durable result and
button-removing close edit. Open a real Answer modal, submit and verify the durable answer and its
button-removing edit without echoed answer text; verify exact redelivery, stale/expired refusal, and
tier-3 asks remaining buttonless. Verify that Slack supplies all required identity fields. Record sanitized evidence in the review/release gates;
mocked tests do not establish field availability in a real workspace. Do not record tokens, addresses,
receipt coordinates or raw Slack responses.
