# Proposed actions

A signed-in actor, including a bot acting as itself, can draft an answer or a plan approval for an ask's
addressee. Drafting leaves the ask open and does not advance the work. Only that addressee can confirm;
Metronome executes the existing domain action as the addressee and records both verified identities in the
audit log. Direct commands and the local MCP client's confirmation channel are unchanged.

## CLI

Sign in to the same OIDC-enabled Metronome instance with your own identity. For example:

```sh
metronome login --server https://metronome.example.com
metronome --server https://metronome.example.com proposal answer F12 'Use JSON' --note 'Matches the API'
metronome --server https://metronome.example.com proposal approve-plan I4 --tier 2
metronome --server https://metronome.example.com proposal list
metronome --server https://metronome.example.com proposal show P1
metronome --server https://metronome.example.com proposal confirm P1
metronome --server https://metronome.example.com proposal decline P2 --reason 'Needs more detail'
metronome --server https://metronome.example.com proposal withdraw P3 --reason 'Superseded'
```

For a pending proposal, `confirm` previews the proposer and arguments along with the pinned ask's question
or the pinned plan's title, revision, tier and slices. On a terminal, the preview goes to stderr immediately
before `Confirm proposal ID? [y/N] `. Only `y` or `yes` posts the confirmation; an empty reply, EOF or any
other answer exits non-zero without posting. `--yes` prints the same preview to stdout and posts without
prompting. Without a terminal, `confirm` refuses unless you pass `--yes`.

`confirm` refuses redacted records before reading the board and refuses pending proposals whose pinned ask
is not open on the board or whose pinned plan revision is not on the board, even with `--yes`. For a
non-pending proposal it skips the board, reports that the pinned target is no longer available, and lets the
server decide the request if you proceed (for example, on a same-key replay). Operators can still use
`list --all` and `show` to read non-party records with private fields removed.

## MCP

In `metronome mcp --write`, `list_proposals` and `get_proposal` are read-only. `propose_action`,
`confirm_proposal`, `decline_proposal` and `withdraw_proposal` ask for confirmation in your MCP client.
All six tools need verified sign-in; `--write` alone is not a sign-in. Confirming in your own client
grants no new permission: it only permits sending the API request. The tracker separately decides
whether the signed-in actor may apply the proposed action.

MCP re-reads the resolved target before drafting and the proposal and pinned question or plan before
applying. Unlike the CLI's explicit replay path, MCP only offers to apply a pending, unredacted proposal.
Drafting a plan approval uses the board's current proposal revision and its open approval ask ID, not
another approval ask on the same item.
Closing previews the ID and an editable reason, not private proposal details. It does not require a
successful detail lookup: an unrelated caller can receive 404 on lookup but 403 on decline or withdraw,
even for a non-pending proposal. The tracker checks close authorization before returning a status conflict.

## API and permissions

- `POST /v1/proposals` accepts `{kind, flag_id?, item_id?, args, note?}` and returns `proposal_id` with the
  command's events. For `answer`, send `flag_id` and `args: {answer: "Use JSON"}`. Item and slice approval asks,
  merge asks, GitHub human review and reply asks, and release sign-off asks reject answer proposals with 409.
- For `plan_approve`, send `item_id` and `args: {tier: 2}`. An empty args object pins the predicted tier;
  an explicit tier must be an integer from 0 to 3. The item must be planning and the current revision's
  own approve ask must be open. The ask's owner must be eligible under the ordinary plan-approval rules.
  A gate-approved revision is not eligible, and an approve ask raised separately cannot replace the pin.
- `GET /v1/proposals` lists your proposals as proposer or addressee. `GET /v1/proposals/{id}` shows one
  record. Records include the proposer (`actor`, `issuer`, `subject`), target, addressee, status, arguments,
  and any note or close reason; for a plan the record also includes the pinned `plan_seq`. Operator
  `?all=1` lists every proposal. Non-party operator views omit `args`, `note` and `reason` and mark
  `redacted: true`. Anyone else gets 404 for a proposal they are not party to.
  A proposal stale because its pinned answer ask timed out also carries `stale_reason: "timed_out"`,
  including in redacted views. Stored statuses such as confirmed, declined and withdrawn do not carry
  `stale_reason`. These GETs do not run housekeeping or append events.
- `POST /v1/proposals/{id}/confirm` takes no body. `/decline` and `/withdraw` accept `{reason?}`.
  The confirmation preview shows the plan's assumed decision answers. Confirming accepts them and records
  the confirmer as the answerer.
  Decision overrides are not action-proposal arguments; use direct plan approval at the proposal revision.
  Once a proposal is confirmed, declined, withdrawn or stale (recorded or computed), new confirm, decline
  and withdraw requests from an authorized caller return 409.

| Caller | Create | List / show | Confirm | Decline | Withdraw | Proposal data in `/v1/events` |
| --- | --- | --- | --- | --- | --- | --- |
| Auth off, with or without actor header | 403 | 403 | 403 | 403 | 403 | Redacted |
| Trusted local transport | 403 | 403 | 403 | 403 | 403 | Redacted |
| Valid run token | 403 | 403 | 403 | 403 | 403 | 403 (run tokens read only their own run) |
| OIDC on, no bearer | 401 | 401 | 401 | 401 | 401 | 401, or redacted with anonymous reads |
| Signed-in proposer | Yes | Own: full | 403 unless also addressee | 403 unless also addressee or operator | Yes | Full for own |
| Signed-in addressee | Yes | Own: full | Yes | Yes | 403 unless also proposer or operator | Full for own |
| Signed-in operator, not a party | Yes | Default list excludes non-party records; `all=1` includes them; show redacted | 403 | Yes | Yes | Redacted |
| Other signed-in actor | Yes | Empty list; show 404; `all=1` gives 403 | 403 | 403 | 403 | Redacted |

The confirm, decline and withdraw permissions in the table apply to pending proposals. For a new request
on a proposal that is no longer pending, an authorized caller gets 409; an unauthorized caller still gets
403. `all=1` is operator-only, even for parties. An invalid bearer gets 401. Party membership uses the
actor name from a verified bearer, not an actor header. The [actor claim](authentication.md) must be stable,
unique and provider-controlled. A proposal can be addressed to its own proposer, who can then confirm as
the addressee if the domain rules allow it.

## Staleness and retries

Proposals have no separate expiry. A pending proposal reads as stale if its pinned ask is closed or the plan
is declined or superseded. At its pinned answer ask's `timeout_at`, a pending proposal reads as stale with
`stale_reason: "timed_out"` even if housekeeping has not closed the ask yet. Status reads and housekeeping
use the same timeout rule. The CLI displays `stale (timed out)` in `list` and `show`. Housekeeping runs
before proposal commands, so a timed-out ask can close during a confirm request and cause 409. If an owner
change moves the pinned ask, pending proposals against it close as stale without a reason. Changing
ownership back cannot reopen them. Intake that updates only the recorded source owner, without moving the
ask, does not close its proposals.

`Idempotency-Key` retries of creation return the original proposal ID only to the same verified issuer and
subject. A retry of confirm, decline or withdraw also requires the same operation, proposal ID and actor.
Successful retries are `duplicate` and append no events. A mismatch or reuse between a proposal operation
and a legacy command returns 409. A legacy owner-change batch that happens to close proposals as stale
still replays as a legacy batch. After run-credential ownership is checked, a proposal key used on a
workstream management or handoff route returns 409 before the legacy replay checks, including the management
403 check. Legacy keys on those routes behave as before. A tick using an existing proposal key still
runs housekeeping and leaves the proposal key bound to the proposal.

HTTP request keys beginning with `slack:` are reserved. Metronome rejects them before authentication;
the reservation does not enable Slack confirmations. See [Slack proposal notices](slack.md). A board
session can open an individual proposal via `?proposal=P1`; only its addressee sees decision controls
while it is pending. The pinned plan preview shows the assumed decision answers that confirming will
accept, with no overrides. A superseded proposal does not show the replacement plan's assumptions.
Normal proposal permissions still govern bearer-authenticated API calls.

## Audit events

`action_proposed` records `proposal_id`, `kind`, `item_id`, `flag_id`, `addressee`, optional `plan_seq`,
`args` and an optional `note`. The plan tier is only inside `args`. The event records the proposer's actor
and verified issuer and subject. A confirmation emits the usual `flag_resolved` (answer) or item flag
resolutions followed by `plan_approved` (plan approval), with the confirming actor and their verified identity.
The confirmed approval records the pinned `plan_seq` as `plan_approved.revision`.
`action_confirmed` then records the target metadata and the emitted event IDs in `events`. `action_closed`
records the target metadata, `status` (`declined`, `withdrawn` or `stale`) and an optional `reason` for
decline and withdrawal.

Proposal reads and `/v1/events` use `Cache-Control: no-store`. For readers who are not verified parties,
the event feed preserves the envelope (including `seq`, `id`, `type`, `actor` and `auth`). Redacted payloads
carry `redacted: true` and the following fields, even when the result is the only event on the page:

| Event | Fields retained or added for redacted readers |
| --- | --- |
| `action_proposed` | `proposal_id`, `kind`, `item_id`, `flag_id`, `addressee`, and `plan_seq` when present |
| `action_closed` | `proposal_id`, `kind`, `item_id`, `flag_id`, `addressee`, and `status` |
| Confirmation's `flag_resolved` | `proposal_id`, `kind`, `addressee`, `item_id`, the resolved flag's `flag_id`, and `resolution` |
| Confirmation's `plan_approved` | `proposal_id`, `kind`, `addressee`, `item_id`, the pinned ask's `flag_id`, `slice_ids`, and `revision` |

This omits `args`, `note` and `reason` from proposal events, `answer` from a confirmation's `flag_resolved`,
and `confirmed_tier` from its `plan_approved`. Parties get the stored payloads unchanged, without the injected
fields; they link results to proposals through `action_confirmed.events`. `action_confirmed` has no private
text and is unchanged for all readers. Direct-command events are unchanged. Board and inbox ask data list
only open asks.

Known places a confirmed answer stays visible as of this release:

- The proposal record via `GET /v1/proposals`, `GET /v1/proposals/{id}` and `proposal list`/`show`
  (`args.answer`, for parties only).
- The confirm response, including same-key replay by the same verified caller (the `flag_resolved` event).
- Slice run history and the execution brief, including its CLI text and `next --json` output
  (`history.asks[].answer` in the brief is a claim-time snapshot).
- Plan history and the plan brief.
- Release history, the release brief and CLI output for a release-failure ask
  (`attempts[].failure_resolution.answer`).
- Publisher batch transition feeds (`ask.answer`, which the built-in GitHub and Azure Boards publishers
  do not copy to the tracker).
- `/v1/events` and the board UI event log (full for verified parties, redacted for others).

The stored event log itself also holds the answer, as can consumers that replay or export it and tools
that relay these projections, such as MCP tools returning briefs. This inventory is best-effort, not
exhaustive; future projections may expose the answer in more places.

In sign-in mode plan approval preparation and confirmation both require the item owner to hold an active
workstream role, or the addressee to be a distinct named plan approver. Collaborator status alone cannot
approve someone else's item. Revocation or an identity collision between draft and confirmation returns
403 without events, including through Slack. Drafting remains available to any verified bearer. Ordinary
ask answers remain available to their addressee without a role; dedicated sign-off/merge/review asks cannot
be answered through a generic answer proposal. See the [permission matrix](authentication.md#permission-matrix).
