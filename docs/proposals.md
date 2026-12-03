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

`confirm` shows the proposer, target and arguments before posting. Review with `show` before choosing to
run `confirm`. Operators can use `list --all` to see non-party records with private fields removed.

## API and permissions

- `POST /v1/proposals` accepts `{kind, flag_id?, item_id?, args, note?}` and returns `proposal_id` with the
  command's events. For `answer`, send `flag_id` and `args: {answer: "Use JSON"}`. Item and slice approval asks,
  merge asks, and release sign-off asks reject answer proposals with 409.
- For `plan_approve`, send `item_id` and `args: {tier: 2}`. An empty args object pins the predicted tier;
  an explicit tier must be an integer from 0 to 3. The item must be planning and the current revision's
  own approve ask must be open. The ask's owner must be eligible under the ordinary plan-approval rules.
  A gate-approved revision is not eligible, and an approve ask raised separately cannot replace the pin.
- `GET /v1/proposals` lists your proposals as proposer or addressee. `GET /v1/proposals/{id}` shows one
  record. Records include the proposer (`actor`, `issuer`, `subject`), target, addressee, status, arguments,
  and any note or close reason; for a plan the record also includes the pinned `plan_seq`. Operator
  `?all=1` lists every proposal. Non-party operator views omit `args`, `note` and `reason` and mark
  `redacted: true`. Anyone else gets 404 for a proposal they are not party to.
- `POST /v1/proposals/{id}/confirm` takes no body. `/decline` and `/withdraw` accept `{reason?}`.
  A new request cannot close a proposal again after a recorded confirmation, decline, withdrawal or stale
  close. A pending proposal that only *reads* as stale may still be declined or withdrawn to close it out.

| Caller | Create | List / show | Confirm | Decline | Withdraw | Proposal data in `/v1/events` |
| --- | --- | --- | --- | --- | --- | --- |
| Auth off, with or without actor header | 403 | 403 | 403 | 403 | 403 | Redacted |
| Trusted local transport | 403 | 403 | 403 | 403 | 403 | Redacted |
| Valid run token | 403 | 403 | 403 | 403 | 403 | Not allowed for run tokens |
| OIDC on, no bearer | 401 | 401 | 401 | 401 | 401 | 401, or redacted with anonymous reads |
| Signed-in proposer | Yes | Own: full | 403 unless also addressee | 403 unless also addressee or operator | Yes | Full for own |
| Signed-in addressee | Yes | Own: full | Yes | Yes | 403 unless also proposer or operator | Full for own |
| Signed-in operator, not a party | Yes | `all=1` lists all; show redacted | 403 | Yes | Yes | Redacted |
| Other signed-in actor | Yes | Empty list; show 404; `all=1` gives 403 | 403 | 403 | 403 | Redacted |

An invalid bearer gets 401. Party membership uses the actor name from a verified bearer, not an actor
header. The [actor claim](authentication.md) must be stable, unique and provider-controlled. A proposal can
be addressed to its own proposer, who can then confirm as the addressee if the domain rules allow it.

## Staleness and retries

Proposals have no separate expiry. A pending proposal reads as stale and cannot be confirmed if its pinned
ask is closed or the plan revision is superseded. Housekeeping runs before confirmation, so a timed-out answer
ask can close during that same request and cause 409. If an owner change moves the pinned ask, pending
proposals against it close as stale without a reason. Changing ownership back cannot reopen them. Intake
that updates only the recorded source owner, without moving the ask, does not close its proposals.

`Idempotency-Key` retries of creation return the original proposal ID only to the same verified issuer and
subject. A retry of confirm, decline or withdraw also requires the same operation, proposal ID and actor.
Successful retries are `duplicate` and append no events. A mismatch or reuse between a proposal operation
and a legacy command returns 409. A legacy owner-change batch that happens to close proposals as stale
still replays as a legacy batch. `POST /v1/tick` retains its existing behavior.

## Audit events

`action_proposed` records `proposal_id`, `kind`, `item_id`, `flag_id`, `addressee`, optional `plan_seq`,
`args` and an optional `note`. The plan tier is only inside `args`. The event records the proposer's actor
and verified issuer and subject. A confirmation emits the usual `flag_resolved` (answer) or item flag
resolutions followed by `plan_approved` (plan approval), with the confirming actor and their verified identity.
`action_confirmed` then records the target metadata and the emitted event IDs in `events`. `action_closed`
records the target metadata, `status` (`declined`, `withdrawn` or `stale`) and an optional `reason` for
decline and withdrawal.

Proposal reads and `/v1/events` use `Cache-Control: no-store`. The event feed omits `args`, `note` and
`reason` from proposal events for readers who are not verified parties. For confirmation results it omits
`answer` from `flag_resolved` and `confirmed_tier` from `plan_approved`. Redacted payloads carry
`redacted: true`; the event envelope (including `seq`, `id`, `type`, `actor` and `auth`) is preserved. Each
redacted result carries `proposal_id`, `kind`, `addressee`, `item_id` and `flag_id`, even when the result is
the only event on the page. For a flag resolution, `flag_id` is the flag actually resolved. The remaining
domain fields (`resolution` or `slice_ids`) stay as recorded. `action_confirmed` has no private text and is
unchanged. Direct-command events are unchanged, as are board and inbox projections: the resulting flag
answer and confirmed item tier remain visible wherever those projections already show them.
