# Backlog JSON contract

Metronome reads ranked work from an external backlog; it does not own that backlog. Supply this JSON
to `metronome backlog sync [--workstream NAME] FILE` or `POST /v1/backlog/sync`, or print it from
an [intake command](intake.md).

## Request fields

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `workstream` | string | No | `default` | Target workstream. Must agree with `--workstream` when both are supplied. |
| `items` | array of items | No | empty | Ranked by position; the first item has rank 1. |

Scheduled intake command output additionally accepts optional `ignored` refs; this is an intake-only
field, not a `backlog sync` field. It preserves matching tracked exclusions without treating them as
missing. See the [intake command contract](intake.md#command-contract) for validation and rolling upgrades.

## Item fields

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `ref` | string | Yes | — | Backlog reference, unique among current ref owners across workstreams. Known refs are skipped; archive releases ownership. |
| `title` | string | Yes | — | Item title. |
| `intent` | string | No | `""` | Why the work is needed. |
| `details` | string | No | `""` | Longer source description, at most 4000 runes. Intake rejects control characters other than newline and tab, and mirrors details on Ready items. |
| `criteria` | array of strings | No | empty | Item acceptance criteria (at most 50 nonempty entries). Intake updates these on Ready items. |
| `criteria_withheld` | boolean | No | `false` | True when the source has acceptance criteria it cannot carry, such as more than 50. Requires empty `criteria`. Intake keeps the stored criteria on an existing item instead of clearing them; a new item starts with none. |
| `labels` | array of strings | No | empty | Short tags from the source. |
| `owner` | string | Yes | — | Identity responsible for the item and its plan approval; the source can name a team. Intake updates an open item when the source reports a different owner and the caller is the instance actor, a configured intake loop actor, a registered intake command actor or an operator. |
| `owner_defaulted` | boolean | No | `false` | True when `owner` is a fallback rather than a source assignment. Intake uses it for new items but does not use it to change an existing owner. A fallback on a new item still allows a driver transfer. |
| `value` | number | No | `0` | Item value. |
| `predicted_tier` | integer, 0 to 3 | No | `1` | Tier proposed for confirmation. If absent or `null`, the approval ask explains the default; explicit `0` stays 0. |
| `slices` | array of slices | No | empty | Pre-planned slices. Absent, `null` or `[]` means the plan must be proposed in Plan. |
| `labels` | array of strings | No | empty | Source labels saved with the item and shown in board JSON; each must be nonempty. |
| `claimed_by` | string | No | `""` | Nonempty when the source reports a claim held by someone other than this Metronome instance. The source command recognises its own claims. |
| `started` | string | No | `""` | Source state of work already in progress. Intake can update or clear it on Ready items. Plan includes any authored slices in the planner's brief instead of proposing them automatically. |
| `takeover` | object | No | absent | Snapshot with nonblank `assignee` and `state` strings. Captured on add or the first Ready update that supplies it, and copied onto every transition. Only a restore can replace or clear it. |
| `prs` | array of strings | No | empty | Existing GitHub PR references, `OWNER/NAME#N`, normally for adoption. |
| `prs_complete` | boolean | No | `false` | The source's PR link set is complete. `true` requires `takeover` and nonempty `prs`. |
| `after` | array of strings | No | empty | Refs of items in the same workstream that must be done before any slice of this item is claimed. |

**PR references:** repository names are lowercased; references are de-duplicated and sorted. At most ten
distinct references are allowed. Invalid references refuse the whole sync or intake. Items naming PRs may
have at most one pre-planned slice, with no dependencies. Its title, criteria and approvers are used, but
the chosen PR determines the repository. Without a pre-planned slice, the adopted slice takes the item's
title and criteria, with no named approvers. `github poll` adopts a single open PR, preferring the only non-draft
when several are open; otherwise it reports ambiguity. A Ready item with `prs_complete` is offered for
planning instead if all its PRs are observed merged or closed. The brief includes them as `earlier_prs`.
If GitHub cannot resolve a linked PR, the poller names it in a note and blocks the earlier-work offer,
but can still adopt a single open sibling under the usual adoption rules.
Without that evidence, `started` does not make a PR item eligible for planning.

**Source metadata:** `started`, `takeover.assignee` and `takeover.state` are each limited to 200 Unicode
characters and cannot contain control characters. Their values are not trimmed. Invalid values refuse the
whole sync or intake.

**Labels:** absent, `null` and `[]` all mean no labels. Each label is trimmed, internal whitespace runs
are collapsed to a single space, and the result is lowercased. Labels are de-duplicated and sorted.
After normalisation, an item may have at most 20 distinct labels, each 1 to 40 characters long,
starting with an ASCII letter or digit and containing only `a-z`, `0-9`, space and `. _ - : /`.
Commas are not allowed. An invalid label refuses the entire sync or intake, even on a known ref.

## Slice fields

These are the same fields as each slice in the array accepted by `plan propose ITEM --slices FILE`, whether
passed directly or as `slices` in a [plan object with decisions](runners.md#decisions-or-ask).

| Field | Type | Required | Default | Meaning |
| --- | --- | --- | --- | --- |
| `title` | string | Yes | — | Slice title. |
| `repo` | string | Yes | — | Repository, in `OWNER/NAME` form. |
| `criteria` | array of strings | No | empty | Slice acceptance criteria. |
| `notes` | string | No | `""` | Planner notes for the implementer, up to 8 KiB of UTF-8; only newline and tab controls are allowed. |
| `approvers` | array of strings | No | empty | GitHub logins whose reviews count; when empty, anyone's review counts. |
| `after` | array of integers | No | empty | 1-based positions of other slices in this item's array that must merge first. |
| `after_items` | array of strings | No | empty | Refs of items that must be done before this slice is claimed. |
| `release` | boolean | No | `false` | Marks a slice that produces something later slices need after it merges. Recorded on the slice only; it has no effect on scheduling. |

Required strings must be nonempty. Dependency positions must be in range, distinct, not refer to the
slice itself and not form a cycle. Unknown JSON fields are refused. All items are validated before refill,
even known refs; an invalid slice refuses the entire sync and names its item by ref.

Planner proposals additionally require `OWNER/NAME` repositories and respect the workstream restriction
set by `metronome workstream set default --repos acme/app,acme/docs`, run as a workstream owner or instance
operator. An empty restriction permits any valid repository name. Owner approval is still required.

## Dependencies between items

Use `after` on an item for all its slices, or `after_items` on a slice for an additional prerequisite.
For example, a library release and its adoption can be ranked independently:

```json
{"items":[
  {"ref":"ACME-1","title":"Release library","owner":"pat","predicted_tier":2},
  {"ref":"ACME-2","title":"Adopt library","owner":"pat","after":["ACME-1"],
   "slices":[{"title":"Update dependency","repo":"acme/app"}]}
]}
```

Each list accepts at most 20 distinct, nonempty refs without surrounding whitespace. Self-dependencies,
cycles across items (including slice-level item dependencies), and dependencies declared by items naming
PRs for adoption are refused. The built-in source adapters instead report and omit predecessors on
items with PR references so adoption and the rest of the intake remain possible. The GitHub adapter also
reports and skips self-referencing `After:` lines. A hand-written plan
must name known refs in its workstream. Backlog sync and intake
report and omit refs outside the source and Metronome, or in another workstream. A new or restored item
whose predecessor is in the source but not yet in Metronome waits to enter Ready until the predecessor is
added. A returning unclaimed predecessor previously shelved as missing must be restored before admitting
a new or restored successor. Refill makes repeated passes in source order, retaining the original ranks; a predecessor claimed
elsewhere may defer a successor until a later round. Intake applies new `after` refs to Ready items only
once their targets are known locally. Ready and restored items keep a stored `after` ref if its target
disappears from the source but is held in Plan, Execute or Release, unless the successor now names PRs
for adoption. For example, closing a source issue during release does not clear the wait, even for a new
successor naming that predecessor. Removing the link while the target is still listed does
clear it. Intake does not rewrite pre-planned slices or items in Plan or later. Cycle checks count the
slice dependencies of the approved plan, current proposal, or pre-planned slices (in that order). A
shelved item's old item-level `after` is inactive, including an item shelved in the same round;
restoring it checks the refs that would be stored.

Done means all slices have merged at tiers 0 and 1, and release has completed at tiers 2 and 3. The tracker
resolves prerequisites by ref, so no new event is needed when an item becomes done. The board, claim
conflicts and no-work messages show waiting dependencies; the brief and intake notes report released ones.

| Predecessor | Wait? | Reason when reported |
| --- | --- | --- |
| Done | No | — |
| Ready, planning, executing, awaiting release or releasing | Yes | — |
| Shelved because claimed elsewhere | Yes | Claimed by the source owner |
| Shelved because missing | No | Left the source |
| Dropped | No | Dropped |
| In another workstream | No | Names that workstream |
| Unknown | No | Not in Metronome |

If an item held elsewhere disappears from the source, intake records `item_unlisted` for the shelved
item, releasing its dependants without marking the predecessor done. Items already in Plan or later
remain held locally even when the source omits them; a person must decide.

Refill adds items only when Ready is below the workstream's refill threshold. For a Ready limit of 10
or less, the threshold is `limits.ready_refill_below` (default 6). Above 10, the configured value is
ignored: the threshold is 60% of the Ready limit, rounded down to a minimum of 1 (12 for a limit of 20).
Refill stops at the Ready limit. A workstream at or above its Ready limit does not refill, even if
the threshold is higher than the limit.
Known references are skipped in their entirety, including any new slices or tier in the request.
`backlog sync` also skips and reports items with `claimed_by` set. For an actual mirror rather than
add-only refill, use [intake](intake.md), which requires an explicit workstream and a non-null `items` array.
The built-in `metronome github issues` and `metronome ado items` commands produce this contract; see [intake](intake.md).
`plan start` proposes authored backlog slices and raises an approval ask for the owner, who can approve
even if they started the plan. With `owner_on_claim: driver`, an eligible caller who takes ownership gets
the approval ask; if no transfer occurs, the current owner gets it. A person can replace the proposal
with `plan propose`, but a hand proposal needs a different actor to approve it. `plan approve ITEM [--tier N]`
approves the plan and confirms the tier; without `--tier`, the predicted tier is confirmed.
If intake changes the owner while an authored plan is pending, the approver and open approval ask move
to the new owner. This is routing, not a restriction on direct approval of an authored plan: the person
who started it can still approve it. A plan proposed with a run token instead requires the current owner.
For an item without `started` whose backlog entry lists slices, the plan is those authored slices. It
cannot be declined or withdrawn with `plan send-back`, whether pending, approved, or replaced by a hand
proposal. To change the plan, edit the backlog item. Authored slices do not block send-back on started items.
For other plans, the owner or named approver may decline a pending proposal. A hand proposer or a claimant
who proposed without a run token cannot approve or decline their own proposal; the approval ask names the
proposer and says so. Self-decline on an otherwise eligible plan returns `forbidden` (HTTP 403), even if
the proposer becomes the owner. If the proposer is also the owner and sole approver, they can replace the
proposal with `plan propose`, naming another approver. The owner or recorded approver may withdraw a
person-approved plan; only the owner may withdraw an automatic approval. In either case, no slice can have
been claimed or have a PR. See the [Plan gate](runners.md#plan-gate).
For a planning run, only its token or its claimant can propose. See [planning work](runners.md#planning-work).

## Example

```json
{
  "workstream": "default",
  "items": [
    {
      "ref": "ACME-1",
      "title": "Add export",
      "intent": "Let people save their records",
      "labels": ["business", "slow"],
      "owner": "pat",
      "value": 5,
      "slices": [
        {"title": "Export API", "repo": "acme/app"},
        {
          "title": "Export page",
          "repo": "acme/web",
          "criteria": ["Records can be saved as a file"],
          "approvers": ["rev"],
          "after": [1]
        }
      ]
    },
    {"ref": "ACME-2", "title": "Update docs", "owner": "pat"}
  ]
}
```

Changes to this contract are additive only: fields may be added, and existing fields keep their meaning
and defaults.

## Released refs and historical item IDs

A ref identifies its **current owner**, while an item ID identifies one immutable historical identity.
Archiving a workstream permanently releases refs owned by all its items, including done and dropped
items. Intake and backlog sync may then import those refs into another stream as new item IDs.
Unarchive does not reclaim refs or restore dropped items; reimport into that same stream also creates
new IDs. Repeated archive cycles cannot release refs now owned by another stream. A ref-only PR adoption
can reuse a released ref, but a PR already followed by a historical slice remains followed and cannot
be adopted as a second PR identity.

Old stored item fields, events, slices, runs and release history remain attached to the old ID and do
not receive incoming metadata after ref reuse. Dependencies are derived from current ref ownership,
so their displayed resolution can change. Read old items through `GET /v1/board?archived=true`,
`GET /v1/events`, existing run/release-history routes, MCP `get_item` or browser `/items/ID`. These
retain the existing authorization policy; browser history is bounded to recent retained board events.
Drain and stop the old publisher before reusing refs; see [operations](operations.md#retiring-a-workstream-and-rollback).
