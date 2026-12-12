# SPEC.md: Metronome, an AI-driven work platform (full design)

This is the complete design for Metronome, a generic, shareable platform for AI-driven work tracking with built-in orchestration. It is written to be read by an AI agent. Your job has two parts. First, vet the design: list contradictions, gaps, and anything that cannot be built as described. Second, help build a proof-of-concept. Do not guess at anything marked Open or Unverified. Ask the human.

Status labels used below: Decided (agreed, change only after discussion), Default (a working number to validate), Open (undecided), Unverified (a claim not yet checked).

## 1. Goal and principles

One shared tracker where agents, local or cloud, pick up work and people set the pace. Skills and plugins cover each stage of delivery. An orchestrator hands out work within WIP limits so planning and execution never exceed what the team can review and release.

- Pull, never push.
- Agents propose and the tracker decides. State changes come from verifiable events.
- The AI produces findings. Deterministic rules owned by each repo decide approvals.
- Authored docs are normative and generated docs are descriptive. The resolver never lets a generated doc win a conflict.
- An incomplete result is never treated as clean.
- Humans are a flag and an inbox, not a stage.

## 2. The loop: seven stages

Backlog, Plan and refine, Execute, Test, Review, Release, Monitor, then back to the backlog. Each stage has skills, context, and an exit gate.

### 2.1 Backlog

- Purpose: discover, create, and prioritize work.
- Skills: /discover mines feedback, incidents, and metrics. /capture writes intent.md. /prioritize scores and ranks.
- Context: roadmap and strategy, support and sales signals, Monitor findings, past decisions.
- Exit gate: the item has intent, a value score, and an owner. A human sets the top of the ranked list.
- Source metadata (2026-12-03): `started` records the source state of work already in progress, separately
  from intent and criteria. Ready intake can change or clear it. For started items without PRs, Plan gives the
  runner any authored slices rather than proposing them automatically. Items with PRs go to adoption unless
  they qualify for planning with earlier PR work under the Azure Boards takeover rule in section 4.
- Intent provenance (Decided 2026-12-04, not yet built): an item records `intent_origin` as `authored`,
  `edited` (a person revised a generated draft) or `generated`. Source intake reports `authored` unless the
  source command says otherwise, because the source owns the backlog. Items that Metronome's own loops file,
  such as /learn and the flake manager, are `generated`. A `generated` item cannot satisfy this exit gate until
  its owner has edited or confirmed the intent, which sets `edited`. Authored beats generated applies to the
  inputs of a plan as well as to docs.
  Intake may report `authored` or `generated` and never `edited`: only the owner's confirm action sets it,
  and the tracker records who confirmed and when. An absent value means `authored`. The item drawer shows the
  value, and the card shows a badge for `generated` and `edited` only.

### 2.2 Plan and refine

- Purpose: turn intent into executable pieces.
- Skills: /refine asks open questions and proposes a risk tier. /slice splits the item into one-session tasks. /spec writes acceptance criteria and a release hypothesis (what should change, measured how).
- Context: intent.md, AGENTS.md and architecture notes, dependency map.
- Exit gate: a human approves the plan and confirms the predicted tier, or the workstream's plan gate approves
  a qualifying run-token or backlog-authored proposal automatically. Both establish `Item.PlanConfirmedTier` for
  `merge.auto_tiers`; automatic plan approval preserves confirmation while send-back clears it.
  Adoption does not confirm a plan tier. For example, `plan_gate` with `human_from_tier: 2` composes
  with `merge.auto_tiers: [0, 1]`. Execution and release gates still apply. Slices are independent where possible.
- Automatic start (`plan_auto_start`, a workstream setting, default off, changed only by an owner or operator):
  whenever Plan has room, the tracker starts the highest-ranked Ready item with authored slices exactly as
  `plan start` would, recorded as a `plan_started` event by `metronome` with reason `plan_auto_start`. It never
  starts an item with an open ask, an item assigned to a runner, an item naming PRs, a `started` item, an item
  whose owner lacks a workstream role under sign-in, or anything while Plan is full.
- A proposal can carry up to 10 open decisions alongside its slices. Each has a question, an assumed answer,
  optional options (up to 10), and optional `affects` listing distinct 1-based positions of slices that depend
  on the answer. The question, assumption and option text each have a 2000-rune limit and cannot be blank.
  Ask and stop when there is no sensible default; otherwise include the assumption in the proposal.
- Review-cost budget (Default, not yet built): a slice carries a predicted review cost in changed lines
  (added plus removed, excluding lockfiles and generated files), and a workstream sets a ceiling, default 400.
  A slice predicted above the ceiling returns to /slice before it can take an Execute slot, unless the plan
  approver accepts it explicitly. WIP limits count items, so this bounds how much each one asks of a
  reviewer. A PR whose measured size exceeds twice the ceiling raises an Answer ask to the item owner.
  One ceiling covers every slice, docs included, and a workstream can override it. A separate docs ceiling
  waits for a month of review-time data.

### 2.3 Execute

- An instance may configure up to 50 upstream-to-fork mappings in `forks`. Names are complete `OWNER/NAME`
  pairs, normalized to lowercase; malformed, identical and duplicate upstream mappings are refused.
  The optional map is exposed on `/v1/board` for both scheduled and standalone pollers and omitted when empty.
  The first execute claim or adoption records the branch push repository in its event, including upstream
  when no fork is configured; historical events without this field mean upstream.
  Replay and rework preserve that identity independently of later configuration. Briefs expose it as
  `slice.push_repo`. PR creation, follow, checks and review remain against upstream; fork PR lookup matches
  the complete head repository and branch, and adoption accepts only upstream or the configured fork.
  Creation includes both the owner-qualified head and full head repository, including for same-owner forks.
  New adoptions with missing or invalid head metadata are refused; this does not change historical replay.
  Recorded fork PRs are followed by number and verified against the pinned head. When a PR URL is
  returned, its repository and PR number must agree with the lookup before any facts are recorded.
  A missing or closed non-adopted PR may be replaced by an open PR on that same head repository and branch;
  subsequent polls follow the replacement number. While merge-order evaluation is active (ordering enabled, a hold, or a
  pending hold recheck), replacement requires confirmed closure: a missing or still-open recorded PR keeps
  its identity and age, even after a rework submission changes branch. A recorded PR's merge remains
  authoritative on its original branch; its number, upstream and pinned fork must still match and its
  head branch metadata must be present. Discovery reconciles a merge only when it follows submission and names
  the merger; an older merge on a reused branch is not the slice's merge. A merge of the recorded PR remains
  authoritative during rework. Adopted slices remain bound to their recorded PR and branch.
  Non-adopted rework submitted on a new branch discovers its PR in the pinned fork.
  Fork observations use the same merge-order holds as upstream observations. Missing or invalid recorded
  blocker metadata cannot establish closure or merge and cannot lift a hold; replacements reset PR-specific
  readiness and must pass current-head checks, review and merge-order evaluation.
  The fork setting grants no permission and does not change review trust or approval rules.
- Purpose: runners, local or cloud, deliver each slice in isolation.
- Skills: /build plans first, then implements. /isolate gives each slice its own workspace. /handoff writes progress notes.
- Context: approved plan, AGENTS.md and repo skills, tool access and sandbox, work claimed through the claim protocol.
- The execution brief has a top-level `decisions` list, empty when there are none, with approved answers
  snapshotted at slice claim. Follow them like answered asks, subject to authored guidance and higher-priority rules.
- Exit gate: runner self-checks pass. A draft PR links back to the work item and plan.

### 2.4 Test

- Purpose: earn confidence before a human looks.
- Skills: /verify runs unit, integration, and end-to-end tests. /evals checks AI behavior in CI. /confidence maps results to acceptance criteria.
- Context: acceptance criteria, test data and fixtures, staging environment.
- Exit gate: checks are green and the confidence report is attached to the PR.

### 2.5 Review

- Purpose: the same AI review passes on every PR.
- Skills: /review calls the repo's approver through the reviewer contract. /fix runs on changes_needed and repairs CI, conflicts, and review feedback, 3 passes max. /rank sorts findings by severity.
- Context: diff and approved plan, reviewer contract inputs, team standards and past review patterns.
- Approving summaries: with the off-by-default workstream switch `review.approval_covers_bot_summaries`, an approval at the current head by a required AI reviewer or a recorded approver, with no change request at that head, keeps earlier trusted bot summaries and approval bodies from starting rework; fix commands, review threads and change requests still do.
- Review status: on each PR whose slice is in review, approved or queued for rework, the poller keeps one viewer-marked conversation comment, edited in place, that lists the feedback it is acting on and the feedback it is not acting on with the reason its own decision applied. It is written only from a complete activity read at the recorded head, never repeats comment text, never counts as feedback, adds no flow event, and a failed write is a poll note reported once without holding rework. See [the review status comment](docs/runners.md#the-review-status-comment).
- Exit gate: the verdict is approve, or a human approves per tier, and the PR has merged. An evidence link is attached to the item. Merging is the last step of Review: when every PR of an item is approved, the item takes a Release slot and its PRs merge. If no Release slot is free, the last approved PR keeps its Review slot until one frees, so a full Release stage backs up into Review and the wait is counted.

### 2.6 Release

- Purpose: UAT and go-to-market.
- Skills: /uat drafts scripts and collects sign-off. /gtm drafts notes, docs, and enablement. /rollout manages flags and stages. /cleanup removes flags and rollout scaffolding once the release is stable.
- Context: acceptance criteria, audience and launch calendar, flag configuration.
  Owner revisions made while Executing carry into the release brief and verify ask with their revision,
  actor and reason. MCP sign-off displays and pins this criteria context; source intake cannot overwrite it.
  Items already awaiting release or releasing cannot receive an item criteria revision.
- Exit gate: UAT signed off at tiers 2 and 3, the rollout approved per tier (a human for tiers 2 and 3, notify and veto for tiers 0 and 1), and cleanup scheduled.
- Current implementation: final PR approval decides the release path. The default `2_and_3` policy
  reserves Release capacity for tiers 2 and 3, `all` covers all tiers, and `none` skips Release so every
  tier finishes at its last merge. Switching to `none` leaves items in or waiting for Release on their
  existing path. An open release run can still report and raise its sign-off ask.
  A tick fills free Release slots from each workstream's waiting queue in rank order, breaking ties by
  item ID. This applies to scheduled, explicit, and pre-command ticks, and to items already waiting even
  if the current policy is `none`. Lowering a limit never revokes a slot. At runtime, an explicit increase,
  including one from clearing an override, fills in the settings command's commit.
  Once all PRs merge, a local or remote runner can claim an item holding a slot with a renewable lease
  and report a release with evidence or a failure with a reason. Success needs a separate owner's sign-off
  at tiers 2 and 3; opted-in lower tiers finish on a successful report. Failures, drops and expired
  leases leave the item holding its slot. Remote status `succeeded` collects a release file and counts either
  reported outcome as dispatch success. Platform failure, cancellation, and invalid reports drop the run
  as a dispatch failure. Manual `release-done` is allowed only for the owner of the open ask linked by
  `Item.ReleaseSignoff` or an instance operator. Without an open linked sign-off, the active item owner, distinct recorded
  item approver, or an instance operator can finish by hand, even with an open release claim. Manual completion
  supersedes that claim and prevents a late report or ask. Generic `AskVerify` flags neither grant nor
  block permission to finish by hand. Run tokens cannot finish a release by hand.
  Dropped slices are not release work: the release brief, the release claim and the merged check consider
  only slices that are not dropped, so an item with merged slices and dropped siblings releases normally
  and its brief lists only the merged slices' PRs. An item whose slices are all dropped is dropped, as before.
  A claim refuses an item whose release brief cannot be built, for example because a remaining slice has
  no PR, without creating a run; an automatic claim skips it and claims the next eligible item in the same pass.
  For fully merged items holding a slot, `/v1/board` includes `release_wait`: the open release run,
  the open sign-off ask, `blocked` with the reason the release brief cannot be built, or the fallback that
  no release runner is dispatching for the workstream. MCP `list_work` shows the blocked reason as the
  item's `release_blocked`. The reason is derived from current state, so it needs no event and replay is unchanged.
  The board's Release card shows that line. For those items, the drawer's next step is manual completion
  if a release run is open, otherwise sign-off, an answerable ask, or claiming a release run, in that order.
- `/healthz` reports the answering process's version, commit and modified state; a null modified state
  is unknown, not clean. `metronome version` reports the CLI and server builds without sending Metronome
  credentials or following redirects, and warns on stderr when both are release versions whose major or minor
  numbers differ. A runner can compare a verified clean revision with the merged
  commits of this repository, but must verify each required replica separately.

### 2.7 Monitor

- Purpose: watch, learn, and feed the backlog.
- Skills: /watch sets dashboards and alerts per release. /triage runs on a breach, ticket, or schedule. /learn turns findings into backlog items.
- Context: metrics and logs, support tickets, hypotheses written at plan time.
- Exit gate: findings logged to the backlog, and each hypothesis written at plan time marked proved or not.
- The scheduled [GitHub flake manager](docs/manager.md#filing-suspected-flaky-actions-checks) files at most five
  suspected Actions checks per round, prioritizing the most distinct head commits with a failure that passed on
  a later attempt of the same run, then breaking ties by check key. Checks held back remain eligible in later
  rounds while their evidence is in the configured window. Filing does not trigger retries or change Ready limits.
  With a GitHub App, the manager must set `github_permissions: write` to file issues.
- Recurring findings (Default, not yet built): when the same reviewer-contract finding category appears on
  a second PR in the same repo within 30 days, /learn files a backlog item to add a rule, linter or check
  rather than another fix to the output. The item is `generated` for intent provenance.
- Outcome-first reporting (Decided 2026-12-04, not yet built): board and report summaries lead with, over
  the trailing 30 days, hypotheses proved versus not proved, escaped defects, and rework rate (items that took
  a backward transition as a share of items finished). Counts of PRs merged, tokens spent or agents running
  are secondary and are never the headline.

## 3. Orchestrator and WIP limits

Workstream `merge.auto_tiers`, `merge.approvers` and `merge.auto_merge_delay` opt into the fenced
automatic execution described in §6. Holds release Execute/Review capacity; active attempts preserve
their fence until finalization even if current settings change. Unset auto tiers remain manual.

Pull, never push. A stage starts new work only when the next capped stage is under its limit.

- Defaults (Default): ready backlog 10, Plan 3, Execute 5 slices (local or cloud, never above the free Review slots), Review 8 (pipeline depth), 2 PRs in review per approver, Release 2. Test and Monitor have no cap because they are automated.
- A claim reserves a Review slot up front and takes an Execute slot. The Execute slot is released when the PR moves into review. For poller-driven review entry, checks must be green and review activity settled. The Review slot is held until the PR is approved. So a slice never finishes with no reviewer capacity waiting, and Execute's effective limit is the smaller of its own limit and the free Review slots. Test has no cap of its own.
- Review is the throttle. A claim succeeds only if a Review slot is free. When Review is full, Execute stops pulling new slices. The Review limit measures pipeline depth, because a reservation is held through Execute and Test.
- Cloud dispatch means the orchestrator claims a free slot on a runner's behalf. It never pushes work onto a full stage.
- Backlog refills when Ready is below the workstream's refill threshold: 6 of 10, scaled with the workstream's Ready limit, from the ranked list. Plan pulls when an item leaves planning and Execute has room. Release pulls after review approval and a free slot. Monitor retires watches after the hypothesis window.
- Waiting on a human still counts as WIP. A flagged item keeps its slot, and a growing inbox is the signal to stop pulling.
- One expedite slot for incidents from Monitor. It may exceed a limit by one and must be logged.
- Limits are tuned in a monthly retro using review cycle time and blocked-item age. Raise a limit only after a stage stays idle.
- Scope: stage limits are set per workstream. A workstream is a board with a backlog: one team's board, or an initiative that spans teams. Two caps protect one person across every workstream they touch, and are ceilings, not capacity. The per-approver cap (Default 2) is the number of PRs ready for review that wait on one named approver. Because a Review slot is reserved at claim, it is what measures reviewer attention. A PR whose approvers are all at their cap stays a draft until one frees. The local runner cap is how many claims one person's runners may hold. Cloud Execute capacity is a workstream budget.

Each stage limit, review or merge setting, Release policy and plan gate resolves independently. A
workstream's own value wins, then any instance-wide default for that field, then the built-in value.
This includes runtime-created workstreams and the implicit `default`. Setting a field pins it even if it
already has that effective value; `workstream set NAME --inherit FIELD,...` clears the named overrides.
Instance defaults come from the instance file's `workstream_defaults`, apply on restart, and have no
runtime API or dedicated event. Live-eligible `slice_claimed` events snapshot effective review settings at
claim time, so changed defaults on restart do not alter an already-claimed run's live review scope.
Legacy claims without the snapshot retain replay-time inheritance. File declarations reapply their overrides
at restart. Startup application holds
Release admission until the first tick after startup completes, whether scheduled, explicit, or implicit
before a command.
The `sources` object on `/v1/workstreams` and `/v1/board` reports `workstream`, `defaults`, or `built_in`
for each field using configuration names. `workstream list --json` is the complete CLI view; the text list
summarizes inherited instance fields on a `NAME from defaults:` line.

Workstreams may belong to zero or more named `groups` (many-to-many, lowercase workstream-name format,
deduplicated, sorted, up to 50 per workstream), configured in the instance file or changed at runtime by a
workstream owner or operator via `workstream set NAME --groups ...` or `POST /v1/workstreams/{name}/groups`
(recorded as `workstream_groups_set`). `GET /v1/workstreams?group=NAME`, `GET /v1/board?group=NAME`,
`workstream list --group NAME`, `board --group NAME`, and MCP `list_work` (`group`) scope results to that
group; repeated `group` query parameters are rejected with 400, and combining `workstream` with `group` on
`/v1/board` returns their intersection with 200 (or 404 if `workstream` is unknown). When any workstream has groups, the web board organizes the
finder rail into collapsible group sections (plus Ungrouped when needed), groups overview cards by section,
and supports shareable `/?group=NAME` scoped views. When no workstream has groups, the board keeps its flat
finder and overview layout.

The board shows each stage's used/limit as a chip on overview workstream cards and on the corresponding Kanban
column header, without usage pips or a repeated strip in the selected workstream header. The five columns fit side
by side on desktop and stack on narrow screens.
Usage above the limit is Over limit (danger); a zero limit with no usage is No capacity (warning); usage equal to
a positive limit is Full (warning); other stages show the counts without a state word (info).
Execute and Review chips count slot holders, not cards. The column header splits holders by where their slice cards
are: here, in the other column, in Execute's Up next, or with no slice card. Expand the split for slice IDs, titles,
locations and item links. Filters do not change reservation totals: a hidden card retains its location with a
“hidden by filter” mark, not “here,” and its item link still works. The header also notes primary cards that hold no
slot in their column, qualifying that count if some are filtered out. At zero usage this note is a plain line with
no holders list.
Item-card PR rows show whether checks are unrecorded (info), passed (ok) or failed (danger), plus Ready to merge (ok)
when a fresh merge ask is open. Out-of-date merge asks show a warning with their raised and current
criteria revisions on both slice and item cards, even when a merge-order hold is present.
The web and CLI boards also show a recorded review-entry hold on a `pr_open` slice. It retains its
Execute slot and does not put the slice in the Held lane or the `hold_asks` field. An eligible thread hold
queues review triage after the quiet period, or raises one tracked owner decision ask when triage is off.
The board turns off transitions and animations when the browser prefers reduced motion.
Without a saved choice, the board follows `prefers-color-scheme` and leaves `data-theme` unset on the document root.
The Light/Dark switch stores `light` or `dark` in `localStorage` under `metronome.theme` and sets `data-theme` to
that choice, including on reload. The switch labels the mode it will select.
Built-in mode selectors have the same specificity as `:root` so a later hosted theme can override them in either mode.
Legacy hosted media queries still follow the browser's preference. Hosted themes can use the
[scoped selectors](docs/theming.md#stable-theme-properties) to honor the explicit choice as well.
The overview alone renders `#tiles`; workstream views omit it. Workstreams counts unique visible workstreams,
with the group's total as the denominator on group overviews.
Needs attention counts the scoped asks, leases that need attention, slice issues and over-cap reviewers, with a
breakdown of nonzero categories. Running totals planning, execution and release runs across visible workstreams
regardless of item filters. In review counts item-filtered slices in those workstreams whose status is `in_review`,
not Review reservations. Its approver load/cap note and the standalone reviewer panel are instance-wide, even
on group views where attention is group-scoped. The tile highlights approver load only when someone exceeds the cap.

Needs attention and Recent activity start collapsed, with a first-item preview and waiting count for attention,
and a matching count and latest timestamp for activity. Show/Hide controls reveal the full attention list and up
to 30 newest matching events. Activity respects workstream or group scope and the board filters. When there are
neither matching nor unplaced events, activity shows only its empty summary, without a disclosure control.
Live updates refresh the summaries and lists without resetting their disclosure state.

Kanban columns show one loop health dot if any loops applicable to the selected workstream match the column,
including instance-wide loops: intake for Ready, dispatchers for Plan, Execute and Release by stage, and GitHub
polling for Review. The dot shows the worst matching state. Hover or focus summarizes the matching loops;
activating the dot opens details for all of them. The workstream health pill lists all applicable
loops and the service start time when expanded. It resets on workstream change and opens on initial or newly failing
or stopped health; a manual collapse survives subsequent polls while health remains unhealthy.

On desktop, `#rail-toggle` hides or shows the workstream rail and saves `hidden` or `open` in `metronome.rail`.
The narrow drawer ignores that preference. Pressing `/` opens the rail if needed and focuses Search on either layout.
The local Me input shows one removable chip in `#me-chips` per trimmed nonempty comma-separated name. Removing a chip
updates the field and `metronome.me`. In a signed-in board session, the field and chips instead show the read-only
session identity, without changing the local preference. Long run chip text wraps; the item dialog shows labels as
pills and slices and asks as inset bordered list cards.

## 4. Work model and backward transitions

Approval reconciliation runs continuously in `github poll`, including for pre-upgrade logs.
On an open, unchanged approved head with known `REVIEW_REQUIRED`, the idempotent
`/v1/github/approval-withdrawn` command appends `approval_withdrawn` with explicit provenance
clearing. It returns the slice to `in_review` when checks are recorded and green, otherwise
`pr_open`; it restores Review capacity without taking Execute. The item returns to executing,
its merge asks and auto-merge holds close, and a freed Release slot goes to the next waiting item
in the workstream. Historical withdrawal events retain their original replay meaning.
Unknown or conflicting evidence waits for another poll. Trusted actionable change requests keep
using rework; non-actionable `CHANGES_REQUESTED` on an already-approved slice retains its phase.

Workstreams record sorted, deduplicated collaborators through `workstream_collaborator_added`,
`workstream_collaborator_removed` and `workstream_collaborators_seeded` events. Instance
`workstreams[].collaborators` is a one-time seed like owners, including an explicit empty seed;
restarting or changing that file does not restore removed entries. Active collaborators are recomputed
from recorded identities using identity validation, redaction safety, current service actors and every
workstream's current `run_as`. A collision excludes an identity immediately without deleting its record;
clearing it restores eligibility. An owner or operator may still remove a collided record. Adds refuse
collisions. Both mutations require an owner or operator even with auth off, and refuse run tokens.
Active lists have the same read visibility as owners, including aggregate anonymous reads when enabled.
In sign-in mode, active collaborators can contribute on their workstream and qualify as drivers.
File members and RuntimeMembers grant no permissions or driver eligibility. Board admission defaults to verified people; `auth.board_sign_in: roles` retains the owner/operator gate.
The engine enforces the [permission matrix](docs/authentication.md#permission-matrix) before housekeeping or replay.

**Collaborator access requests.** A signed-in person with no role on a workstream (not an operator,
owner or active collaborator) can ask for collaborator access from the board, `metronome workstream access request WS [MESSAGE]` or
`POST /v1/workstreams/{name}/access/request` with an optional `{"message":"..."}`. The request is one ask,
`A1`, `A2` and so on, addressed to the workstream's owners at filing time and answerable by those owners
and instance operators. The message is trimmed, at most 500 bytes of text, and refused if it holds a run
token or a GitHub credential. With sign-in on the request needs a verified sign-in; run tokens can never
file, decide or withdraw one. A second request while one is pending is a no-op with a note.

An owner or operator approves with `POST /v1/workstreams/{name}/access/{id}/approve`, which records
`workstream_access_approved` and, in the same append, adds the requester through the collaborator command's
`workstream_collaborator_added` event and checks. `/decline` records `workstream_access_declined` with an
optional `{"reason":"..."}` under the same text rules. The requester alone may `/withdraw` a pending
request (`workstream_access_withdrawn`). A requester cannot decide their own request, even after gaining
a role; collaborators and people with no role cannot decide any request. Decisions on an archived
workstream are refused.

Limits: one pending request per person per workstream, at most 3 pending requests per person and 20 per
workstream, and a 24-hour cooldown after a decline before the same person may ask that workstream again.
These are fixed in this version.

`GET /v1/workstreams/{name}/access` returns `{"requests":[...],"can_decide":bool}`: every request on the
workstream for its owners and operators, and only the caller's own requests (pending, approved, declined
or withdrawn, with decider and reason) for anyone else. The event feed keeps access events but drops their
`message` and `reason` for callers who are neither the requester nor a decider. Board workstream views carry
`access_requesters` (everyone with a recorded request) and `access_pending` (a count), without text, so
the board fetches `/access` only for a requester or for a decider with pending requests. The four access events
are forward-only additions: logs written before them replay to identical state.

Instance `workstream_creation` accepts `anyone` (default) or `operators`. Explicit `operators` requires
an operator to create workstreams, even with auth off; startup instance declarations remain allowed.
Run tokens cannot create workstreams. With auth off actor headers are self-asserted, so this setting
is not a security control. A creator remains the first owner.

An item owner, workstream owner or instance operator may drop a non-merged executing slice, with an
optional single-line reason (at most 500 bytes). Run tokens cannot drop slices. A merged, already dropped
or amend-held slice cannot be dropped; resolve the amendment first. A drop also conflicts while any slice
of the item has an automated merge attempt in flight, identifying the blocking slice and AttemptID.
Wait for its result or timed unknown-outcome recovery before dropping a slice or the last slice of an item.
Conditional drops check the expected slice status and run, and request IDs replay only the same actor
and arguments. An open execution run
is closed with `slice_dropped` before the slice drop in the same transaction. The dropped slice records
actor, time and reason, frees execution and review reservations (including per-approver usage), closes
its asks and lifts merge holds on it or waiting for it. Its PR identity remains recorded; the drop neither
closes the external PR nor permits further slice PR mutations or re-adoption of that PR.
CLI/API drop results (including exact retries) and MCP confirmation name the retained PR as recorded open,
warn that it can still be merged, and qualify that the operation does not check live GitHub state.
The external PR, labels, approval and comments are untouched; a person must close it if it should not ship.
When a submitted slice has no recorded PR, CLI/API drop results (including exact retries) name its
recorded branch and warn that any PR opened from it is not tracked. A person must inspect GitHub separately.
The GitHub poller reads the exact retained repository/number, including for done or all-dropped items,
without branch discovery, review, rework or check reconciliation. A confirmed merge raises one persistent
item-scoped decide flag naming the item, slice and PR for its owner to reconcile shipped code and replacement
work. This flag holds both automatic-selection and explicit-item Release claims and queued amendment
claims until explicitly answered by a person; run tokens cannot resolve it. Release completion, amend
parking, plan withdrawal and other bulk ask closure leave it open, even on terminal items.
Replay exposes the observation as optional `flag.dropped_pr` metadata and the matching observation as
`slice.dropped_pr_merged`; once recorded, polling
stops reading that PR or posting merge observations, including after the flag is answered. Duplicate
acknowledgements emit no poll note. Retries accept any currently authorized operator or configured poller,
so changing the observer does not conflict. Repeated observations, restarts and retries do not recreate an answered flag. Missing/failed or
mismatched reads and ownerless items produce diagnostics and retry later; open or closed-unmerged PRs
produce no merge flag. Closed-unmerged retained PRs use exponential back-off from 5 minutes, doubling
to at most 24 hours, with the next read capped at the inactivity window end. Per-instance
`github_poll.dropped_pr_closed_window` defaults to `168h` (7 days); standalone `metronome github poll`
accepts `--dropped-pr-closed-window`, also defaulting to `168h`. Both accept positive whole-second Go
durations. The baseline is the later of GitHub's closed and updated timestamps, clamped to observation
time if in the future, or the first closed observation when timestamps are absent. Advancing timestamps
restart the window and back-off; a reopen observed before retirement resets tracking. Only a successful
still-closed read at or after the deadline retires the PR; lookup errors never retire it. This bound is
process-local, not preserved across separate one-shot `metronome github poll` runs. A reopen and merge
after retirement can be missed. Operators can raise the window or restart the poller to permit a fresh
read; an already-stale closed PR can retire immediately again, so restart does not guarantee continued
observation after retirement.
The observation route requires an operator or configured GitHub poller and fences
the current dropped slice and retained identity. The slice stays dropped; completion, dependencies and
merge accounting are unchanged. Archived workstream write restrictions still apply.
The retained PR is terminal for older-first merge ordering. Slice drops publish `slice_dropped` transitions;
`dropped` transitions are reserved for items, so a partial drop does not release the item claim.
The payload fields `slice_dropped.retained_pr`, `slice_dropped.submitted_branch` and `flag_raised.dropped_pr`
are forward-only. Older payloads replay without these fields; older builds may ignore them and lose
protective behaviour, so successful decoding does not establish safe downgrade compatibility.
The default HTTP service exposes `POST /v1/slices/{id}/drop` with the same person authorization.
Unauthenticated requests with sign-in configured require authentication; run tokens and marked browser
board-action POSTs are refused. There is no browser drop action.
Publishers acknowledge slice drops without changing external item status, claims, PR links or baseline;
they also ignore slice-scoped `dropped` records in the same way.

If every slice is dropped, the item becomes dropped: its open plan and release runs and ordinary asks close, its
Plan and Release reservations are freed, and a waiting Release slot is filled only if one was freed.
Item-level `After:` dependencies no longer wait on it. Otherwise only the remaining slices count toward
approval and merge completion: release-required items enter Release when all remaining slices are approved
or merged, and finish only after all remaining slices merge and release is complete. Without Release, all
remaining slices must merge before the item is done. This is an audited departure from §1's incomplete-is-never-clean
principle: done can include explicitly dropped work, not implicitly merged or completed work. Completion
events, the item view and the done transition list the dropped slice IDs. A sibling's `waits_on` entry for
a dropped prerequisite is preserved; it cannot be claimed until a person decides how to change the plan.

The board keeps dropped slices in the item dialog with status, actor, timestamp and optional reason,
and lists dropped slice IDs explicitly, including on done items. Dropped slices are omitted from Execute,
Up next, Review, slot holders and Needs attention, and retained PRs are historical evidence rather than
current review or merge actions. The historical PR row says “merged on GitHub after the drop” when
`slice.dropped_pr_merged` is present and “no merge observed” otherwise, without promising continued polling.
Merged progress, Release next steps and the release brief count only non-dropped slices;
all-dropped items are dropped, not release candidates. The workstream summary distinguishes dropped items,
merged slices and dropped slices. Dependent siblings show the dropped prerequisite and plan-change guidance.
History and activity format `slice_dropped`, `item_dropped`, `run_closed` with reason `slice_dropped`, and
completion events `item_done`/`release_done` with their `dropped_slices` audit list.

- Item: a unit of value with intent, an owner, and a predicted tier. It may span several repos. It counts against the Backlog and Plan limits.
  Optional authored details carry longer context (at most 4000 runes, with no control characters except newline
  and tab). Ready intake mirrors details like intent; idle Planning intake also refreshes title, intent,
  details, criteria and labels when listed without a foreign claim, even while held or assigned.
  An open planning run, proposal, approved plan or open item ask prevents Planning refresh.
  Planning refresh preserves operational fields including rank, PRs, dependencies, started and takeover.
  The briefs and board show the text as source data.
  Azure Boards takes details from description headings, paragraphs and list items, in order, after removing
  `Repo:` and `PR:` directives. It separates blocks with blank lines, prefixes list items with `- `, and ends
  details with an ellipsis when capped.
- ADO item intake is work-item-type agnostic. Every source excludes work items tagged with an active
  `metronome:slice:` or retired `metronome:slice-retired:` prefix and a nonempty suffix, case-insensitively,
  from any instance, even without slice configuration or `--instance`. Exclusions are noted on stderr,
  reported as `ignored` refs, and removed before predecessor mapping so offered items never depend on them.
- Intake command stdout must be valid UTF-8 for every source, including commands run without redaction.
  Invalid byte sequences fail the round before JSON decoding, without backlog changes, rather than being
  replaced with U+FFFD.
- Intake optionally accepts `ignored` refs: nonempty, trimmed, valid UTF-8 strings without controls,
  duplicates or overlap with items. These request-scoped observations preserve matching tracked items,
  including Ready capacity and item-level and planned-slice dependency edges; they neither import unknown
  refs nor shelve, unlist or report missing-source notes for tracked exclusions. Ordinary source and target
  ownership still applies. Later snapshots without an exclusion reconcile missing refs normally.
- ADO profiles may declare allowed child types in `slice_types`; other connector kinds reject it.
  Entries follow work-item-type validation and are case-insensitively unique. A stored ADO source may set
  the `slice_type` parameter only to an exact (case-sensitive) entry of its profile's `slice_types`. It
  appends `--slice-type=<type>` and `--server-cutover` to the paired publisher and requests slice
  lifecycle batches, and appends `--slice-type=<type>` to intake, which reads each item's open children
  of that type as an imported plan: offered once through the plan gate as an `imported` proposal (never
  automatically approved, and declinable), not reinstalled after a send-back, and bound to its children
  by the publisher instead of creating new ones. It leaves the intake and publisher targets unchanged,
  so changing or removing it neither shelves Ready items nor resets the publisher cursor. Standalone
  `ado publish --slice-type` enables the same child writes as described below.
- ADO client helpers retain hierarchy parents, children and original relation positions. PATCH responses
  omitting relations retain cached links, PR counts and dependency/hierarchy data; explicit empty relations
  clear them. The `az` process classifies explicit HTTP diagnostics from a bounded 64 KiB stderr tail
  and returns sanitized status or kind; with neither, it adds az's redacted 300-character error line, never
  failed stdout, logged bodies or credentials. Conflicting
  statuses remain unclassified, and recognized pre-HTTP failures (missing az, network, login) are classified
  apart from HTTP statuses; live HTTP behavior remains **Unverified**. Child-only State lookup requires a typed map and
  uses it as a full replacement and falls back from `merged` to `done` only when `merged` is absent.
  Explicit empty mappings disable writes. Parent State lookup is unchanged; live ADO behavior remains Unverified.
- Standalone ADO child publishing: `--slice-type TYPE` requires persisted state, a `--slice-lifecycle`
  feed and exactly one of `--slice-since SEQ` (explicit zero allowed) or `--server-cutover`. Validate the
  entire batch before any ADO call: positive generation/creation sequence, valid `I1.1` slice identity,
  and positive server cutover in server mode. Only creation strictly after cutover mirrors; older slice
  execution and PRs keep parent routing. `--max-children-per-item` is positive, defaults to 10 and counts
  create attempts across pages by `METRONOME_PUBLISH_ROUND` (per invocation if unset). `--board-url`,
  falling back to `METRONOME_BOARD_URL`, optionally adds a safe HTTP(S) board Hyperlink.
  Children have a title capped at 255 UTF-16 code units, Hierarchy-Reverse parent and active generation tag
  `metronome:slice:INSTANCE:SLICE_ID:gN`. Project-scoped `@project` WIQL looks up active and retired tags
  before POST, with exact client-side matching. Active matches bind; retired matches suppress replay;
  `ambiguous_marker` and `marker_elsewhere` forbid POST and candidate writes. An uncertain create stores
  `create_ambiguous` and a pre-POST durable lookup-only fence; absent lookups never authorize another POST.
  HTTP 403/429 hold creates (`create_forbidden`/`create_rate_limited`); definite rejection reports
  `create_failed`. Invalid child State and missing child report `invalid_state` and `child_missing` without
  parent fallback. Other retries report `lookup_failed`, `child_update_failed` or `retire_failed`.
  Issues persist in health and loop summaries while other work continues. Child State uses per-type maps
  with absent-only merged-to-done fallback; PRs belong only to children. Parent claims, assignments,
  takeovers, claim release and parent-level States remain on parents. Child claim release writes State
  only when mapped. `slice_updated` edits bound or pending titles; deferred creates coalesce States/PRs.
  After config/departure housekeeping and before draining, current-page supersession cancels every matching
  never-attempted create. Unbound superseded history and retired-marker execution do not report
  `child_missing`; parent ownership effects still apply. Bound and ambiguous work drains normally before
  current-page retirement runs in record order. Later-page supersession cannot cancel an earlier POST. It retires the child to
  mapped dropped State and swaps to `metronome:slice-retired:INSTANCE:SLICE_ID:gN`, never deleting it.
  Invisible uncertain creates remain lookup-only retirement work, independently of later generations.
  Retirement preserves unrelated relations, including Development-panel PR ArtifactLinks; child PR
  publication continues to add Hyperlinks.
  ADO tags and children grow over time. Completed retirements, item done/drop and adopted-away departures
  prune local work; a newly rejected retirement State remains a health issue after tag-only retirement.
  Tracking, departure pruning and record filtering consistently use adoption sequence, not slice creation.
  Departed records are acknowledged without fetching their parents, so unavailable departed items do not
  block live work. Both direct and deferred retired-marker lookups preserve rejected-State evidence.
  Deferred work drains previously acknowledged updates before current-page records apply chronologically;
  bound retries retain all coalesced State/title/PR updates. Transient saturation diagnostics are removed
  before retrying a drain so diagnostic headroom cannot prevent space-freeing progress. Changing/removing slice type or configuration clears local mirroring, leaving previous
  remote children open with active markers; empty-input cleanup makes no ADO calls for that cleanup.
  Legacy cleanup also removes isolated empty or null mirroring fields once, without ADO calls or
  changes to parent bookkeeping and replay progress. Loop summaries preview up to three retained issues,
  sharing a bounded, redacted text budget, with remaining issues and overflow counted separately.
  Health tracks config (environment identity or slice type), refs, pending operations and issues. Pending,
  ambiguous and retained issues share a 100-operation cap; at most 20 issues are retained, with overflow
  counted and informational issues yielding space. Whole state, including Items/Completed/health and both
  possible create outcomes, is checked against 240 KiB before external work. Parent ownership reservations
  cover both the intermediate checkpoint with old completion keys and the final completed record,
  comparing string sizes after JSON escaping. A retired-marker lookup clears stale lookup and missing-child
  issues while preserving rejected-State evidence from a tag-only retirement. Saturation saves completed
  progress and queue_full/state_budget within the 256 KiB limit and exits nonzero with cursor held. Drain
  queues or prune multiple departed items before replay for non-destructive recovery; removing slice type
  destructively discards mirroring on the blocked page. The single-sequence/irreducible active-set ceiling
  remains 240 KiB. Live POST/WIQL and the narrow
  acceptance/crash/checkpoint plus WIQL-indexing-lag residual remain **Unverified**; fixtures are not live
  evidence. See [slice children](docs/intake.md#opt-in-slice-children).
  Predecessor links: `slice_created` and `slice_updated` name the slice's sibling `SliceAfter`
  predecessors. Each post-cutover predecessor (`SliceAfterSeq` above the cutover; a missing or zero
  sequence counts as pre-cutover) becomes a `System.LinkTypes.Dependency-Reverse` relation on the
  successor child pointing to the predecessor child's work item URL. The binding records the predecessor
  child IDs Metronome added; only those are ever removed, and a matching link a person added is never
  recorded or removed. Ownership is recorded only after a successful add PATCH; recorded desired IDs
  absent on a live read are durably cleared before a replacement PATCH. If ADO accepts an add but the
  response is lost or the process crashes before committing ownership, the link remains unowned and
  is left alone on amendment. Pre-cutover targets are neither linked nor queued. While a predecessor child is still
  queued for creation, the successor keeps link-only work in Pending, counted toward the shared 100-operation
  and 240 KiB caps, and links once both children are bound; a predecessor that can no longer bind is dropped.
  Link changes are fenced in Pending before each PATCH. Obsolete recorded links are removed after a fresh
  `$expand=relations` read, in descending relation index order, before any link is added: across every
  same-sequence `slice_updated` record, and across the startup drain, so a reversed edge never coexists with
  its replacement. A removal left pending for retry pauses additions only for that item's generation
  until a later run; terminal removal failures do not pause additions. Global round holds still apply.
  A child the fresh read shows in another project, type or parent ends as `marker_elsewhere`
  with its relations untouched. Each add is one PATCH. 401/403/407/429 hold the round; 404 reports `child_missing`;
  timeouts, 409/412 revision conflicts, 5xx and unclassified failures keep the work pending. Any other
  rejection, such as an opposite link added by hand, isolates `link_failed` on that slice without failing the
  batch or holding the cursor. It clears on a later clean link sync, merge, supersession, retirement,
  item completion or a slice type/config change. Item completion does not sync links. Live
  Dependency-Reverse add and index-based remove behaviour, rejection status codes, and whether PATCH
  responses include relations remain **Unverified**.
  Child-create preflight lazily reads project/type and required-field metadata once per invocation,
  before an eligible POST. Missing types and discoverable required caller fields without defaults report
  `create_config`; unavailable or malformed metadata reports retryable `preflight_failed`. All `System.*`
  fields are exempt from caller-required preflight checks; the server supplies them. Metadata cannot
  prove all process rules; live POST, WIQL and metadata behavior remain **Unverified**. Empty or blank titles report terminal `create_failed`.
  Titles are truncated to 255 UTF-16 code units without splitting a Unicode character. A definite 400 rejection of a
  create, such as a title ADO still refuses, reports terminal `create_failed`, not `retry_exhausted`.
  Supplementary characters count as two units; truncation keeps whole Unicode characters. The live ADO limit remains Unverified.

  Definite create HTTP 4xx other than 401/403/407/408/429, marker conflicts (`marker_elsewhere`,
  `ambiguous_marker`), and confirmed deleted children (`child_missing`) are terminal per-slice issues.
  They remain in health and stderr notes and normally leave Pending/Ambiguous without idle retries.
  An active item's uncertain POST with a marker conflict retains its lookup-only fence and
  requests reconciliation.
  While the item is active, a later explicit transition can look up a repaired marker. Incomplete
  reads remain retryable; queued uncertain POSTs remain lookup-only and never authorize another POST.
  Item-level `done`/`dropped` reconciles fences before pruning local tracking, retaining unresolved evidence.
  Children require a matching per-type State map; without one only titles and links are updated.
  Slice drops (`slice_dropped`, or historical `dropped` with a SliceID) never change parent State,
  claim, assignment, takeover or publisher baseline, and never attach PR links. Pre-cutover drops
  make no ADO calls when no other work is due and are durably acknowledged. Before draining,
  current-page drops cancel queued uncreated children, including definitely-rejected 401/407/403/429
  holds, and suppress creation for that generation in the batch. Uncertain POST fences remain
  lookup-only. A later-page drop cannot undo an earlier successful POST. Bound or uncertain children still
  reconcile and receive only child State updates: explicit per-type `slice_dropped` wins, otherwise
  `dropped` applies; explicit empty disables the write. A drop retains the active marker and binding;
  item-level completion remains separate. Exact-generation rejection evidence suppresses `child_missing`;
  compacted ref-level scopes cannot prove rejection for another slice or generation.

  Retry limits are per work type. Each counts charged failures, at most one per named publish round
  (per invocation otherwise): `--create-retry-limit` (default 5) for creates, including uncertain POST
  fences; `--update-retry-limit` (default 10) for bound child reads and updates; `--retire-retry-limit`
  (default 5) for retirements, including the lookup-only retirement of an uncertain POST; and
  `--lookup-retry-limit` (default 10) for lookup-only reconciliation that never POSTed. Limits must be
  positive, and they and `--create-min-age` require `--slice-type`. A create, and the retirement of an
  uncertain POST, also never gives up before `--create-min-age` (default `24h`, zero allowed) has passed
  since the POST, or since the first charged failure of a never-POSTed create. State written before the
  age floor existed starts the age at its first charged failure. Uncertain POST fences remain lookup-only
  and never authorize another POST. The POST reservation counts no lookup failure. Payload changes restart
  the count for bound and never-POSTed work; supersession and payload changes preserve an uncertain
  POST's count and age. A marker found on the final lookup binds before exhaustion. Exhaustion leaves a
  durable `retry_exhausted` issue naming the failing code and the active marker, and may leave an
  invisible child open remotely. An exhausted update keeps its binding for later retirement or item
  completion; an exhausted item-completion effect leaves `completion_unresolved`.
  When a superseded generation has an unresolved uncertain POST, its retirement obligation stays in
  Pending as lookup-only retirement work. Later supersessions, later generations of the same slice,
  replayed pages and restarts keep it. The first marker lookup that finds the child retires it, and it
  gives up only under the retire limit and the create age floor, with `retry_exhausted` naming the marker.
  Definite non-hold 4xx rejections of active child reads, updates or retirements (except PATCH 409/412) are isolated as
  `child_update_failed` or `retire_failed` without further idle retries; confirmed 404 remains
  `child_missing`. An isolated non-final update retains the child ID for later retirement or item
  completion, while discarding the rejected title, State and PR payload without idle retries.
  Metadata may establish an invalid State after an unclassified az exit; remaining title, link or
  retirement-tag effects must still succeed. HTTP holds, 408 and 5xx failures stay queued.
  Transient and unclassified failures otherwise retain their queued work.
  Never-POSTed creates and pending PATCHes keep their coalesced title, State, PR links and retirement
  intent queued through unclassified, transient, 5xx and incomplete-response failures until their type's
  limit, and for creates the age floor, is reached.
  A prolonged outage may cause `queue_full`, holding the cursor until recovery drains the queue.
  Backoff remains deferred to I162.

  Caps and held work do not increment failures.
  HTTP 401/407
  (`create_auth_required`), 403 (`create_forbidden`) and 429 (`create_rate_limited`) from any child
  call hold the round losslessly: WIQL, marker batch reads, GET, PATCH, create POST, metadata, and
  subsidiary State-validation reads. No fallback PATCH follows a credential hold. Holds persist through
  named-round pages (one invocation without a round ID). Parent read/PATCH failures leave current-page
  records unacknowledged while preserving checkpointed child progress.
  Credential holds never become `create_config` or uncertain POST fences for definitely rejected creates.
  Persistent holds can reach `queue_full`; drain after fixing the hold. Explicit HTTP outcomes
  from the transport drive these codes. The az process classifies explicit HTTP diagnostics from a
  bounded 64 KiB stderr tail. In az's `--debug` log only the logged HTTP status lines (urllib3's request
  line and `Response status:`) or az's final `ERROR:` line are read, never logged request or response
  bodies. A failure with an HTTP status or a classified pre-HTTP kind returns status or kind only, never
  diagnostic text or failed stdout. A failure with neither also returns az's own final error or exception
  line, at most 300 characters with control characters removed; before it is returned, the
  `AZURE_DEVOPS_EXT_PAT` value, URL userinfo, `Authorization`/`Basic`/`Bearer` values, `pat`/`token`/
  `password`/`secret`/`sig` parameter values and runs of 32+ letters and digits are replaced with `***`.
  That line can still carry other text az or the server put in it, such as an org URL, a field name or a
  work item field value.
  Failures before any HTTP response are classified apart from HTTP 4xx/5xx, from the same bounded stderr
  and only when it names no HTTP status: a missing az binary (`az_unavailable`), a network, proxy or DNS
  failure (`az_network`), and a login or token error (`az_login_required`). Login errors cover no login,
  an expired login, no usable subscription and a rejected PAT. ADO answers a rejected PAT with
  `TF400813`, which az prints without a status. Each holds the round like a credential hold. No pre-HTTP
  failure counts toward any retry limit, and pending, ambiguous and fenced work stays queued unchanged.
  Each kind is one `metronome_health` issue, not one per slice, and it clears on the next successful az
  call. A login refusal or missing binary on a create POST means nothing was created, so the create stays
  queued rather than becoming an uncertain POST. A network failure on a POST remains uncertain and uses
  the lookup-only fence. Held and fenced work still counts toward the 100-operation cap and the 240 KiB
  state budget, so a long outage can reach `queue_full`.
  Conflicting statuses, bare process errors and other unrecognized text remain unclassified.
  An unknown error after a create attempt remains an uncertain POST and uses the lookup-only fence.
  Classification tests use stderr captured from real az runs (`internal/ado/testdata/az_stderr_*`);
  other az versions remain **Unverified**.
  Synthetic fixtures supply HTTP statuses; live az HTTP-status reporting, POST and WIQL behavior
  remain **Unverified**.

  Item-level `done`/`dropped` prunes the item's Slices, Pending, Ambiguous, issues, attributable overflow,
  parent bookkeeping and tracked ref when its terminal record is acknowledged, preserving other items.
  Completion performs one marker lookup for each uncertain POST or deferred lookup-only entry,
  including never-attempted unbound slices and lookup-only retirement fences, even if the named-round
  drain was already marked complete. A found child binds and receives final effects; retired matches
  clear tracking. A miss, marker conflict or classified non-hold terminal lookup rejection leaves
  `completion_unresolved` in `metronome_health.issues` (or bounded `omitted` overflow), never another POST.
  Expired uncertain-POST fences (`retry_exhausted`), including identity and ref/adoption/code scope
  omissions, convert to `completion_unresolved` without any ADO lookup or retry.

  A bound child's final GET, update PATCH or retirement PATCH that receives a classified non-hold
  terminal 4xx leaves `completion_unresolved` with the slice ID, child ID (`AB#<id>`) and HTTP status.
  A bound `marker_elsewhere` identity mismatch leaves those IDs and that fixed reason without an HTTP
  status. Health never includes raw az diagnostics. Completion stderr notes use `completion_unresolved`
  instead of the active-work `child_update_failed`/`retire_failed` codes. Confirmed 404 remains
  `child_missing` and prunes cleanly; State validation/stripping runs before terminal rejection.
  401/403/407/429 holds, 408, transient, 5xx and unclassified read/PATCH or lookup failures retain
  completion and parent ownership. Ordinary terminal diagnostics prune; unrelated evidence stays intact.
  On item done, children named in DroppedSlices keep their dropped State rather than receiving done.
  Acknowledged completion makes no later child lookup or retry and retains no active tracked ref.

  PATCH 409/412 conflicts (including named Conflict and Precondition Failed diagnostics) skip invalid-State
  handling: re-read the child, recheck project/type/parent identity, recompute effects against its fresh
  revision, and retry once in the same round. Already-satisfied effects need no PATCH. A repeated conflict
  keeps work queued and completion/parent ownership held for a later round. Fresh reads use the same
  missing-child, hold, transient and terminal rejection handling as initial reads. State already stripped
  as invalid stays stripped during the retry. Other terminal 4xx do not retry; preflight 409/412
  classification remains `create_config`.
  Parent-item PATCH 409/412 conflicts also skip invalid-State stripping, but fail the current round
  for replay with a fresh read on the next invocation; they do not retry within the round.

  Completion warnings survive pruning and clean rounds, then expire after 20 distinct **active**
  `ado publish` rounds. `METRONOME_PUBLISH_ROUND` deduplicates pages; without it each invocation counts.
  Creation, conversion and merging rounds do not count; merged scopes restart at age zero. Visible issues,
  omitted identities/scopes and `unresolved_overflow` (completion evidence that lost attribution) age
  consistently. Expiry subtracts only their own counts from `issues_overflow`, clamped at zero, and an empty
  mirror envelope clears. Scope-cap/budget drops and evictions preserve their full unresolved counts.
  Legacy counter-only overflow from other saturation remains conservatively counted and never expires.
  Expiry deletes warning evidence without a durable trace and can happen quickly in a busy loop.
  Warnings alone keep HasPending false and TrackedRefs empty: idle ticks do not invoke the publisher,
  so warnings persist indefinitely while idle. Changing/removing slice_type/config also clears warnings
  and destructively discards active mirroring; automatic departure housekeeping normally leaves warnings.

  A successful lookup or terminal outcome clears resolved read/PATCH holds. A rejected create's
  credential/permission/rate-limit diagnostic persists through marker binding, child updates and clean
  rounds until a later create succeeds, or retirement/completion/departure/config cleanup removes its generation.
  This distinction also survives issue overflow compaction.

  Pending drains once per `METRONOME_PUBLISH_ROUND` (per invocation when unset), in creation-sequence
  then natural numeric slice order. A 401/403/407/429 hold lasts through the round's later pages; held ordinary
  creates defer before WIQL/batch reads. Supersession cancellation still runs on every page.
  Item done/dropped attempts known children's mapped terminal State and coalesced title/PR effects before
  pruning. It creates no new children and leaves active markers intact. Definite non-hold 4xx update rejections
  are isolated and do not survive acknowledgment as retry work. Transient failures and holds leave
  completion unacknowledged, preserving known-child updates and parent ownership for a later round.
  Completion checkpoints children in deterministic order one at a time before acknowledging the item
  or releasing its parent; saturation preserves unfinished bindings and leaves completion unacknowledged. Idle children with no mapped terminal State or staged
  effects need no reads. Known pending retirements retain their dropped-State and retired-marker behavior
  during this final attempt; unbound retirement fences receive marker reconciliation.
  Omitted health issues retain at most 256 compact generation identities, then at most 20 additional
  ref/adoption/code scopes. Individual resolution and retirement remove attributed identities; departure
  or whole-code resolution clears aggregate scopes while other items remain tracked. Attribution yields
  byte space to durable work. Unattributed counts remain
  conservative until their tracking envelope is cleaned up.

- Item ownership on leaving Ready: each workstream defaults to `owner_on_claim: keep`. With `driver`, a
  planning claim uses the assigner, or the signed-in claimant if there is no assignment. `plan start`
  uses its caller. The transfer happens at most once, while the owner still comes from intake (including a
  defaulted owner). A manual change, even back to the source value, does not restore eligibility. Adoption,
  shelving and claims of already-Planning items do not transfer ownership.
  The gate admits the item's workstream owners and the instance operators. It also admits active collaborators
  of the item's workstream on `plan start` or an unassigned planning claim, only with sign-in on and
  verified identity from the caller's own request, never a run token. The assigned runner's request and
  recorded assignment evidence cannot qualify a collaborator through this rule. Only owners and
  operators can grant ownership of an existing workstream at runtime; operator membership comes from
  instance configuration, which can also seed workstream owners. Operators can already make themselves item
  owner. An actual `driver` transfer gives the driver item-owner powers, including plan approval and
  release sign-off, subject to the usual rules. Refusing intake actors (including the instance
  actor), any workstream's `run_as`, `[bot]` identities, effective `review.trusted_bots` and
  `review.required_ai_reviewers` with their `review.ai_reviewer_aliases`, and run tokens keeps known machines from collecting approval asks; these
  filters are not the authorization gate.
  With sign-in on, owners and operators need issuer and subject from the request or the recorded assignment,
  not the assigned runner's request. Handoffs persist their actor's sign-in evidence; take-back restores the
  original assignment. Legacy assignments without that evidence do not transfer. With sign-in off, an eligible
  owner or operator can transfer as assigner or `plan start` caller, but not as an unassigned claimant.
- Intake owner changes: a report of the same source owner or a fallback owner leaves the current owner
  alone, after either a manual or driver change. A new explicit owner reported by an authorized intake actor
  or operator wins. A past driver transfer stays recorded across source changes, parking and replay.
- Provider-derived email owners: Azure Boards intake lowercases ASCII `A`–`Z` in the resolved
  `AssignedTo` (`uniqueName`, then `displayName` fallback); Notion does the same for the trimmed first
  person email from `--owner-property`. Only bare email-shaped strings qualify: exactly one `@`, no
  double quote or backslash, and `mail.ParseAddress` succeeds with empty Name and Address equal to the
  input. Non-ASCII characters (including U+212A), non-email identities and explicit `--owner` fallbacks
  pass through unchanged. Claim and takeover metadata retain their original identity. No intake domain
  stripping or global stored-actor normalization occurs. OIDC mapping applies the same bare-email
  ASCII normalization to the selected claim before optional domain stripping; non-email usernames
  keep their case. The shared helpers live in the stdlib-only `internal/identity` package. Bare
  email-shaped selected actor claims must be unique without regard to ASCII case. A provider with
  case-sensitive usernames could otherwise merge two accounts when using an email-shaped
  `preferred_username`; choose a claim with the required uniqueness. Authorization and actor
  matching remain exact. A verified full-email claim,
  including one originally in mixed case, matches the normalized owner
  when `actor_domain` is empty. A configured actor domain strips the OIDC suffix while intake retains
  it, so instances must arrange matching formats. Raw mixed-case actors remain invalid for Slack.
- Existing mixed-case owners, including Notion owners, have no blanket migration. Authorized intake
  updates a changed explicit source owner on any listed open item: Ready, Shelved, Planning, Executing,
  AwaitingRelease or Releasing. The existing owner-change rules move its approver and eligible open
  asks addressed to the old owner without interrupting claims when ownership still comes from the
  source. After a manual or driver transfer, while Owner differs from the exact current SourceOwner,
  a report equal to the normalized last source owner updates only SourceOwner through
  `item_source_owner_normalised`, preserving ownership flags, approvers, asks and active work.
  Intake notes the normalization and preserved owner; the summary counts it separately as
  `normalized source owner of N`. Replay requires the item to exist, SourceOwner to equal Previous
  exactly, and event Owner to equal Previous under ASCII-only case-insensitive comparison. It changes
  only SourceOwner, without email parsing or normalization; equal spellings are harmless. Unicode
  folds such as U+212A versus `k` and U+017F versus `s` are not equivalent. A genuinely different
  source owner still wins. Incoming still-defaulted reports and
  unlisted items do not migrate ownership; unauthorized intake keeps the existing owner. A previously
  defaulted item may acquire a later explicit source owner. Historical logs replay unchanged. A lowercase
  caller who does not exactly match a stored mixed-case owner needs an instance operator running
  `metronome owner ITEM WHO`, or authorized intake reporting a changed explicit source owner; case
  similarity gives no self-transfer permission. OIDC normalization can break exact matches to mixed-case
  configured owners, operators, members, collaborators, approvers and run identities; operators must
  align those values with the mapped actor. Auth-off actors and explicit `--as` remain exact.
- Transfer-back normalization: `SetOwner` keeps exact input. If an operator transfers an item back
  to its exact current mixed-case SourceOwner before intake normalizes it, the next authorized
  lowercase source report uses `item_owner_changed`. Owner, SourceOwner, the old-owner approver and
  eligible open asks move to lowercase. This restores OwnerFromSource=true and preserves OwnerDriven:
  a manual transfer with OwnerDriven=false permits a later eligible driver transfer, while a prior
  driver transfer remains consumed. Other explicit spellings remain preserved. Once SourceOwner is
  already lowercase, a later manual transfer to the old mixed-case spelling is left alone by an
  unchanged source report. This is a current-SourceOwner boundary, not a historical identity migration.
- When `run_as` represents a signed-in identity, it must exactly match the lowercased sign-in after
  optional actor-domain stripping; stored configuration is not automatically normalized.
- An instance operator can adopt listed open refs into a named stored source. Ordinary intake never takes
  over another source's refs. Adoption checks all refs locally, reads the live source once and validates the
  full query response, then rechecks the source revision and ref eligibility. The whole request fails if a
  ref is absent from the query, the source definition changed, or a ref is no longer eligible. No run token
  or request key is accepted. Preview, refusal and an already-owned repeat write no events or cursors.
  Each changed ref records an `item_source_adopted` event with old and new source and target. Replay changes
  only provenance and adoption metadata; no transition is emitted. The next sync follows ordinary rules,
  including updating explicit owners on held items without discarding held work.
- Paired publishers receive only transitions after the ref's latest adoption and only while the current
  source and intake target match. A new `adopted_seq` starts a fresh live baseline for that ref. Past ADO
  takeover snapshots do not transfer; fresh allow-listed snapshots keep takeover protections without
  seeding the State baseline. The batch reports `adopted_away` departures after the pair cursor, even
  across a return to the same source. Notion uses the page identity and departure sequence to retire an
  older pending status write before other records run. Adoption does not cancel in-flight writes or
  filter standalone publish streams. See [migration steps](docs/intake.md#migrate-open-items-to-a-stored-source).
- Stored source replay records `slice_mirror_since` at the source event enabling a nonempty `slice_type`
  or changing that type or either target. Unrelated edits retain the sequence; removing the type clears it.
- Publisher batches may opt into slice lifecycle records with `slice_lifecycle=1` (standalone CLI:
  `--slice-lifecycle`). The original feed and pagination remain the default. Slice identity consists
  of a plan generation and creation sequence; amendments preserve identity of replacements. New slices
  carry title and predecessor identities. Creations precede execution (and adoption); amendments emit
  appended creations before changed replacements, and withdrawal supersedes slices before item status.
  Legacy filtering happens before pagination, omitting all new metadata. Opted-in batches mark missing
  or older-generation slices superseded. Paired cutover is the maximum of a positive stored source
  cutover and item adoption; standalone cutover stays zero. Creation must strictly follow cutover to
  qualify for future child mirroring. See
  [the publisher contract](docs/intake.md) for lifecycle ordering and cutover annotations.
- Publisher health may request empty-input housekeeping once per idle round with no cursor advance.
  The generic `metronome_health` envelope requests work through `has_pending`, a checked nonempty
  changed `config`, or `tracked_refs` older than a matching `adopted_away` departure. Ordinary empty
  publishers run no subprocess, and nonempty rounds add no idle drain. Every page receives the same fresh
  `METRONOME_PUBLISH_ROUND`; config-aware invocations also receive `METRONOME_PUBLISHER_CONFIG`.
  Successfully committed issues and overflow appear immediately and persist across clean rounds until
  cleared. Fixed-format per-slice and invalid-State stderr warnings are redacted before bounded summaries.
  See [the publisher contract](docs/intake.md) for fields, cleanup and existing failure semantics.
  These hooks support standalone ADO child publishing and stored ADO sources with `slice_type`: the paired
  publisher requests lifecycle batches, receives `METRONOME_BOARD_URL` from the instance `board_url` when
  set, and checks health config `slice_type=<type>;since=<slice_mirror_since>` (empty without
  `slice_type`). Removing or changing the type, or setting it again with a new mirror start, therefore runs
  one idle round that discards the stale mirror state with the cursor unchanged; existing children stay
  open with their active markers. Completed-record replay remains unchanged; child state uses the bounded
  contract below.
- Replacing a stored GitHub or Azure source cancels its built-in commands so they can stop and wait for
  their provider calls before the replacement runs. A canceled publish round does not advance its cursor.
- Azure Boards State mapping: `ado` profiles may replace the `--process` preset with a flat `state_map`;
  `{}` disables State writes, not tags, assignments or PR links. A case-insensitive work item type entry
  replaces the whole map for that type, including when its map is empty. Other or missing types use the
  flat map when supplied, otherwise the preset. After an `az` PATCH exit on a State write, the publisher
  lazily reads and caches `wit/workitemtypes` per project and type for the batch. Only metadata confirming
  an absent State or forbidden transition permits isolation; the empty source key for creation does not
  restrict updates. For a State-only forbidden transition, an
  unchanged revision, project and State must also be confirmed by reread. Non-State operations can then
  retry once under the original revision guard. A successful isolation leaves the State baseline unchanged,
  completes the record and reports `AB#<id>`; uncertain or failed writes still fail the round and hold the
  cursor. PATCH and metadata shapes are tested with recorded-shape fixtures; live-organization behavior is
  Unverified. Acknowledged warnings survive later page failures, appear on clean recovery, and stay visible
  on idle rounds until a later clean non-empty round. See [Azure publishing](docs/intake.md#built-in-azure-devops-publisher).
- Stored source listing resolves the current effective `state_map` and optional `type_state_maps` for valid
  paired Azure Boards, Notion and GitHub sources after taking the source snapshot. Map-only configuration
  changes do not change source identity; sources without a pair or with changed targets omit both maps.
- GitHub external claims may opt into issue comments: `github issues --claim-comments` reads the
  first nonblank command line, `/metronome claim INSTANCE` or `/metronome unclaim INSTANCE`.
  Keywords ignore case; instance names retain their validation. Latest creation-order command per
  author and instance wins. Only that author can release the claim. Own means the same instance
  and login (`--claim-login`, then `--assignee`, then signed-in login); foreign claims report the
  instance, or `INSTANCE@AUTHOR` for another author's same-instance claim, merged with label claims.
  Comment-derived summaries are sorted and de-duplicated, display at most five names plus `,+N more`,
  and fit within 512 bytes using UTF-8-safe name truncation; all claims still decide foreign ownership.
  Label-only output is unchanged.
  Comment-only ownership never hides a human assignee. Reads paginate and fail closed on incomplete
  snapshots. Anyone able to comment can advertise a claim; this grants no permission and can suppress
  intake abusively. Original authors unclaim, or maintainers delete offending held commands and re-intake.
  Hiding/minimizing a comment does not release it: the API still returns hidden comments.
- `github publish --claim=comment` permits no project and writes only claim/unclaim and PR-link
  comments, never labels, assignments, Status or issue closure. Live comments govern repeat safety
  across invocations, including resumed claims. Failed reads or writes do not acknowledge the failed
  transition; retries consult live history, including comments posted before a later failure.
  Direct refs resolve in the configured repository; paired sources also resolve unique legacy body
  refs across open and closed repository issues carrying the intake label (`--label`, default `metronome`,
  forwarded by stored comment pairs). Legacy lookup snapshots are lazy and local to each invocation.
  Acquisition and release both prefer a unique open match over closed duplicates, falling back
  to all matches if none is known open. Multiple open matches remain ambiguous.
  Missing or ambiguous legacy refs are noted, skipped and acknowledged; unresolved releases may need
  manual external-claim cleanup. Actual read/write failures, malformed lookup data and cross-repository
  direct refs fail the round. A supplied project is read-only ref context, without Status option validation.
  Standalone legacy refs need project or repository context. Explicit `--map` and `--status-field` are refused
  in comment mode; explicit `--label` is refused in default or explicit label mode.
  Claim/unclaim POST responses must identify the resolved expected author in `user.login`, ignoring case;
  a missing, malformed or mismatched author fails without acknowledging the transition. The remote write
  may already have happened. Automatic publishers, including standalone `publish --every`, stop after
  this failure, retaining earlier completed state and the pending transition. After an unverifiable POST, no further POST occurs
  in that publisher loop lifetime. Correct credentials/identity, clean up wrongly authored held claims and
  deliberately restart the publisher; restarting without correction may post once more. Ordinary
  read/write failures retain existing retry behavior.
  Directly adopted PR refs without a backing issue are skipped with a note and advance the cursor.
- GitHub connector `comment_claims=read|write` enables reading; `write` pairs a comment publisher
  even without a project and requires operator-bound `publish: true`. App profiles capable of publishing
  require `assignee`, including projectless comment writers. App-backed read and write comment modes
  additionally require operator-bound `claim_login` matching the App's actual `SLUG[bot]` author,
  forwarded as `--claim-login` to both comment children; the assignee is not the App comment author.
  Without an explicit `github_owner`, paired comment publishers mint the repository owner's token,
  including when intake selects a project owned elsewhere; label-mode inference remains unchanged.
  Source parameters cannot grant write capability or change identity/credentials. With a project, intake
  ranking remains and the sole publisher is comment-only with an empty effective Status map. Its target adds ` claims=comment`; defaults
  and intake targets remain unchanged. Paired explicit last-holder drops deliver `claim_released`;
  legacy drops and lease expiry remain `stalled`. Removing sources needs external cleanup. The
  snapshot race between instances remains unchanged. See [claim comments](docs/intake.md#github-claim-comments).
- GitHub issue planning intake (2026-12-03): `github issues --plan` opts into item-level acceptance criteria
  and omits pre-planned slices. More than 50 criteria on any issue fails the command without backlog JSON.
  Default output still carries all criteria in the authored slice. Ready intake preserves existing authored
  slices. When adopting a linked PR for a Ready item from any source, use the first pre-planned slice if
  present; otherwise use the item's title and criteria with no named approvers.
- GitHub intake ready statuses: `github issues --ready-statuses LIST` (source parameter `ready_statuses`)
  requires a project and reads the single-select `--status-field` (default `Status`) in the same query as
  Rank. Only issues whose Status matches a listed value, ignoring case, are listed; issues missing from the
  project or without a Status are left out, so Ready items that leave the list are shelved as missing.
  Issues carrying any claim, and refs the intake snapshot shows as planning or later, stay listed whatever
  their Status. Without the option, intake is unchanged. See [ready statuses](docs/intake.md#ready-statuses).
- Notion intake and publisher (2026-12-03): one standalone feed per data source; a person assigned on the
  page is its owner, not a claim. Intake rejects incomplete query, block or property reads and any query reaching
  500 rows. Without `--intent-property`, top-level paragraphs supply intent (capped at 500 runes). Paragraphs,
  headings, bulleted and numbered list items, and to-dos supply details (redacted before capping at 4000 runes).
  The scan stops when both rune bounds are passed, at the end of the children, or after 200 returned blocks:
  up to two block requests per row with full 100-block pages, and more requests to reach the block bound with
  shorter returned pages. It can read further than before because it no longer stops at the intent bound or
  after two requests. Intent and details end with an ellipsis when truncated by their cap or the block bound.
  Setting `--intent-property` skips block reads and leaves details empty. `--after-property` reads a paginated
  same-data-source relation, carrying only refs in the query result and noting excluded refs on stderr.
  Off by default, `--context-properties` (source parameter `context_properties`) follows named relations to
  any data source and appends each linked page's redacted title and body to details as `[<Property>] <Title>`,
  capped at 1500 runes per page and 5 pages per item, stopping once details exceed 4000 runes; unreadable
  (403/404) or trashed linked pages are skipped with a note on stderr, and other failures still fail intake.
  Publishing respects recorded human status edits, persists replay progress and pending writes
  under the named publisher, and halts on inaccessible pages unless explicitly skipped. A mapping for
  `planning` requires a mapping for `ready` so a return to Ready can restore an intake-ready status.
  The integration writes no claim marker or assignment. The `notion` connector binds databases and a token
  environment name at the operator level. The server removes the directly supplied token from its initial
  environment; a file-delivered token never enters it. Both go only to matching stored Notion children.
  Stored loops do not start unless the token is nonblank and at
  least eight bytes, so every bearer they use is eligible for global runtime redaction. Publishing is opt-in;
  an explicit `status_map` replaces the defaults.
  See [Notion intake and publishing](docs/intake.md#built-in-notion).
- Startup secret isolation: on Linux and macOS, `serve` snapshots the configuration once and, if any captured
  value is nonempty, replaces its image with the same PID. A private, bounded pipe carries the exact config bytes
  and the captured `--db-env`, four GitHub App settings, four ambient GitHub token names, both Slack tokens,
  and configured HTTP and Notion bearer values. Process tests inspect the serving image's initial environment on both platforms. Startup
  rejects reserved DB names and DB/connector collisions as usage errors. An invalid or unavailable handoff is a
  fixed failure before listening; oversize failures report only the size and 64 KiB limit. The limit applies to
  the combined handoff, including declared file values at a mixed start, not to starts that need no handoff;
  reduce the payload or use supported file-backed credentials without direct captured values.
  Children no longer incidentally receive the DB URL or HTTP tokens. Each stored HTTP or Notion child receives
  just its selected bearer. HTTP masks any nonempty bearer at the connector and loop levels, including stderr
  from unrelated intake commands hosted by `serve`. In both `serve` and `config check`, loop policy refuses
  values containing a configured nonblank Notion bearer of any length. At runtime, Notion loops require a
  nonblank bearer of at least eight bytes. `config check` rejects shorter configured bearers with a
  fixed readable diagnostic, independent of short-bearer masking in runtime health.
  Global name-based masking still requires a nonblank value of at least eight bytes. Ambient GitHub tokens are
  restored only for eligible GitHub consumers, registered commands and runners, not notify.
  Dispatch commands declaring `github_token` instead remove all four ambient GitHub token variables.
  Database environment names reserve `METRONOME_GITHUB_TOKEN` and the `METRONOME_GITHUB_TOKEN_` prefix,
  including case variants. Child environments strip inherited variables in that namespace. The handoff does not protect
  from a pre-exec reader, same-UID ptrace, debugging or `/proc/<pid>/mem`,
  a nonparticipating executable swapped after the macOS replacement check, or container `tini` keeping injected
  secrets in `/proc/1/environ` (account for the same-UID access or mount secrets as files). Standalone intake, poll
  and publish are not covered. See [startup secret handling](docs/operations.md#startup-secret-handling).
- Takeover snapshot (2026-12-03): intake can record the source assignee and state on add or on the first Ready
  update that supplies them. Later updates cannot replace or clear the snapshot. Restoring a shelved item takes
  a new snapshot or clears it if the source supplies none. Each transition carries the snapshot at that event.
- Azure Boards takeovers (2026-12-03): intake can offer work assigned to listed people without changing its
  owner. Taken items can adopt GitHub PRs from Hyperlinks and resolved Development-panel ArtifactLinks.
  Taken-only resolution uses the owner-recorded `ms.vss-work-web.github-link-data-provider` contribution,
  POST `_apis/Contribution/HierarchyQuery/project/{projectId}?api-version=7.1-preview.1`, through `az rest`
  with the Azure DevOps resource audience and work-item context. Identifiers match by type, internal
  repository ID and PR number; only non-null-state results with valid repository/number refs, provider
  `github.com` and a matching canonical GitHub PR URL are added. Nonempty workstream `repos` restricts
  artifact refs to those repositories; absent policy trusts connected repositories. Malformed supplied
  policy discards optional additions. People able to link PRs in admitted repositories are trusted.
  Optional lookups are bounded and non-fatal: failures or unresolved identifiers retain coverage holds,
  never remove an item or its authored refs. At most ten optional az calls run per round, including
  project resolution, with ten-second deadlines and eleven unique identifiers per item. Any process
  failure stops optional calls for that round. Destinations require validated Azure HTTPS organisation
  URLs. Authored PRs and Hyperlinks take precedence: artifacts can only duplicate a usable baseline.
  Without a baseline, artifact sets exceeding ten refs or naming multiple preview-open PRs are discarded
  as unresolved. These rules prevent optional links from adding an adoption hold or ambiguity.
  Completeness requires every PR artifact resolved and no unreadable PR-shaped Hyperlink or overflow.
  Preview data is not gate evidence; GitHub remains authoritative.
  If intake marks the PR list complete, a Ready item is offered for planning once the poller records
  every PR as merged or closed. A linked PR that GitHub cannot resolve blocks the offer and is named in a
  note, but does not prevent adoption of a single open sibling under the usual rules. The brief includes
  `earlier_prs` and any authored slices as quoted input, not an automatic proposal. A reopen observed while
  Ready blocks the offer; observations do not unwind a started plan. Approval follows the usual gate rules,
  and send-back stays refused when an item without `started` has authored slices. If nothing remains, the planner asks;
  the owner closes the source item and runs `metronome plan drop`. On claim or adoption the publisher tags
  the source item without changing its State or assignment; later mapped writes respect human edits using
  the snapshot's State as the initial baseline and never clear the person's assignment.
- Slice: a one-session piece of an item with its own acceptance criteria. It counts against Execute from claim until its PR moves into review, and it reserves a Review slot at claim.
- PR: one per slice per repo touched, so slices do not stack and parallel slices never share a PR. Each PR gets its own effective tier from that repo's approver. Its slice reserved a Review slot at claim, held until the PR is approved. The item's effective tier is the highest among its PRs. No PR of an item with several PRs merges until all of them are approved, and they then merge together, unless `merge.land_before_dependents` lets a slice merge ahead of siblings that wait on it. An approved PR releases its Review slot while it waits for its siblings, so an item can have more PRs than Review slots. If an approved PR's branch changes, it needs a fresh Review slot and a new approval. The item releases when all its PRs have merged.
  If checks fail after approval and rework is queued, a green rerun at the same head restores the recorded
  approval with its original approver while the slice waits for rework. Unknown mergeability, or a conflict or
  behind policy of `rework` that applies to the PR, defers restoration. Claimed rework still follows the run
  protocol. A merge ask returns only when the usual readiness gates pass and review activity on the current head
  is settled: a complete read, no pending replies, and no unanswered trusted review thread. A rework event ID
  binds a request to restoring that occurrence at the recorded head; a manual restore without one targets the current
  occurrence. Metronome reruns checks at most once per head.
  With `merge.on_behind: update`, `merge.update_behind` defaults to `approved`: the tracker allows a
  branch update only after approval. `always` also allows updates before approval. In `approved` mode a
  mergeable BEHIND PR can be ready for human review but is not ready to merge. Red checks after approval
  take precedence over branch updates. The poller reads the PR's base branch name and its live tip via
  `git/ref/heads/{base}` and records each update by PR head, observed base tip and attempt ordinal. If the
  read fails, it matches by PR head alone rather than using the PR's reported base SHA. GitHub's request
  guards the PR head, not the observed base. An in-flight, unrefused attempt recorded without a base
  matches any base at the same PR head until rework or refusal resolves the wait, or the PR head moves.
  Before recording an update or rerun intent, a failed board read prevents the action. After the intent
  is acknowledged, a failed board read is reported but the GitHub action and any resulting rework
  proceed; a successful read proving changed state still prevents them. Fail-safe merge-ask withdrawals
  need no further board read: the tracker conditions them on the recorded PR head and ask ID.
  A 422 queues rework; accepted or unknown results wait for the head to move, then normally rework after
  15 minutes using the attempt's recorded base and ordinal without assuming acceptance. After terminal
  rework, a same-head resubmission does not retry or queue another timeout while the base is unreadable
  or matches the recorded base. A different known base can get a fresh attempt. A permission 403
  names the documented Contents write requirement and checks for workflow changes. It queues rework at
  most once per observed base head per slice, even across new PR heads and restarts. Repeat permission
  refusals and permission refusals with no observed base are recorded without changing the slice's status.
  A timeout at a previously capped base also records a refusal without changing status, because a permission
  outcome may have been lost before the tracker recorded it.
  The poller reads GitHub's required-check flags for the current head. When at least one check is required,
  only required checks set the head's check state; failing optional checks are named in a poll note but
  don't trigger rework or reruns or block review or merge. When none are required, or when the read is
  unavailable, every check counts. An unavailable read adds a poll note and a notice to the supervised
  poll's health summary or error without itself failing the round. Merge confirmation uses the same fallback.
  Reruns target only Actions runs with failing required checks when the required set is known and nonempty;
  an unmatched scope never widens. Otherwise all failed Actions runs are eligible. The attempt records the
  latest known all-check failure time so switching modes doesn't mistake an unchanged failure for a new one.
  Moving into review and recording approval both require green checks on the current snapshot head, even
  when that head was previously recorded green.
  A workstream's `review.approval_checks` names approval-gate checks that the poller leaves out of the head's
  check state, so a head whose other checks are green records green checks and moves into review while those
  gates are pending. A head that reports only listed checks records green checks the same way. Merge readiness
  still counts them: a listed check that GitHub requires (or any listed check
  when none is required) must be green before a merge ask, auto-merge or `merge_pr` merges, and live merge reads
  never leave them out.
- `merge.land_older_first` defaults to `false`. When enabled, eligible `conflicts_with_base` rework
  leads its workstream's execute queue, ahead of other rework and new work even when they hold slots
  or were returned to the front. Order these reworks by first PR observation (known before unknown),
  then by lower positive PR number (known before unknown), then by the ordinary local order: rework,
  held slots, front, item rank, item ID and slice sequence. Across workstreams, compare only exposed
  queue heads by rework, held slots, front, local position, item addition time, workstream and slice ID.
  Changing a head can change which workstream wins, but never reverses a local queue. With the setting
  off everywhere, the claim order is unchanged. Eligibility and slot capacity still govern claims.
  `merge.land_before_dependents` defaults to `false`. Off, a slice raises no merge ask and starts no
  auto-merge hold while any sibling is unapproved, even a sibling whose `after` chain leads back to it
  and which therefore cannot be claimed until it merges. On, such a sibling (an unapproved, unmerged,
  undropped slice whose unmerged `waits_on` links reach this slice) does not count against this slice's
  merge readiness, auto-merge structural eligibility, live approval verification or the poller's live
  sibling checks. Any other unapproved sibling still blocks. Items whose release is required keep
  waiting for every slice so an early merge cannot skip the Release slot. When the only remaining
  blockers are such siblings and the setting is off, or the item needs a release, readiness reports
  `no longer ready: waiting on a sibling that depends on this slice (IDS)` and the board names them on
  the approved slice. The key is omitted from settings and policy JSON while `false`, so logs written
  with it off replay and serialize as before.
  `merge.hold_timeout` defaults to four hours and accepts positive whole-second Go durations up to
  seven days, stored in canonical form. Both fields independently resolve from workstream override to
  `workstream_defaults.merge` to built-in; explicit `false` overrides, and `--inherit` clears a pin.
  In the same workstream and repo, a newer PR waits on the oldest applicable open PR that is GitHub
  `DIRTY`/conflicting or in tracker `conflicts_with_base` rework. Exact changed-path overlap (including
  both names of a rename) is a conservative proxy for conflicts. The poller brackets paginated path
  reads with live PR identity, open state, head, changed-file count and base-ref checks. Missing file
  sources or counts, incomplete files or rename data, stale heads and uncertain blocker observations
  (including missing mergeability data) cannot prove safety. Disjoint PRs can proceed through the ordinary
  readiness checks.
  A hold is recorded against the newer head and closes its merge ask atomically. If safety is uncertain
  and a hold cannot be recorded, the poller retries withdrawal via a merge-unready fact, never ready.
  If neither write succeeds, tracker state is unchanged until a later write succeeds. MCP refuses held
  or withdrawn asks before GitHub access and without writing to the tracker.
  A hold lifts when the blocker merges, its recorded PR is confirmed closed, it resolves or becomes
  disjoint, the held PR merges, or the setting is disabled. A replacement on the branch does not
  establish the recorded PR's state; the poller checks it by PR identity. Observed Dropped/Done blockers
  are also terminal defensively; DropPlan is still Planning-only. Shifting blockers does not extend the hold.
  When a blocker merges, the tracker lifts the active hold but retains its deadline until the poller
  checks for another blocker. A confirmed clear head ends that hold episode; no merge ask opens while
  that recheck is pending. Uncertain older PR observations also create visible, timed holds. Age is
  Metronome's first observation (adoption for an adopted PR); replacement PR identities restart age.
  The original hold deadline survives same-PR head updates. Expiry re-grants a head-pinned bypass
  on subsequent heads; operator release bypasses only the current head until expiry. Path-only failures
  after verified metadata do not defeat a bypass; failed target head validation still blocks readiness. Use
  `metronome merge-hold release SLICE_ID` or `POST /v1/slices/{id}/merge-hold/release`, not a run token or
  browser board action. Parking or replacement PR identity clears the clock and bypass. An ordinary lift does not reopen
  an ask. The board API, CLI and UI show `waits on #A`; GitHub polling health counts active holds.
- Run: one claim attempt on a slice by a runner, with a lease and a bundle hash. The run holds the lease. The slice holds its Execute slot until its PR moves into review, and its Review reservation from claim. A poller-proposed `ready-for-review` waits for green checks and settled review activity on the recorded, non-draft PR and head. Operator `ready-for-review` and `rework-fixed` do not wait on this hold. Metronome does not move a draft PR into review unless the workstream sets `review.promote_drafts: checks_green` (default `off`). Then the poller marks the slice's recorded, open draft PR ready for review on GitHub once checks are recorded green at the recorded head and live checks are green, the slice is `pr_open`, not adopted, with no run in flight and no review-entry hold, merge ask or hold, auto-merge hold or veto, open triage ask, amend hold or open review ask, and the PR's timeline has no convert-to-draft event. A PR moved back to draft is never promoted again. Promotion adds no flow event: the next poll records the now non-draft PR through this same `ready-for-review` path. A failed promotion is a poll note, retried on a later round, never twice in one round.
- Waiting states (Decided), for items and slices alike:
  - Flagged: waiting on a human ask. Keeps every slot it holds.
  - Stalled: its run's lease expired. Keeps every slot it holds, and another runner can claim it unless it is held. A stall that lasts past the stall timeout (Open) parks it.
  - Held: a queued or stalled slice with an open decide, answer, approve or verify ask (`metronome ask --slice`).
    Claims skip it until the ask is answered (`metronome answer`). A timed-out answer ask lifts its hold;
    a decide ask does not time out. Merge and review asks never hold a slice. A hold keeps any slots the
    slice already has and does not stop a stall from parking it.
  - Parked: an ask or a stall timed out. Frees every slot it holds and returns to the front of its stage's queue with handoff notes.

Backward transitions (Decided). Rework outranks new pulls for the next free Execute slot (Default, watch for starvation of new work).

Plan approval records each assumed answer with the approver's identity and the approval time. The approval
ask, MCP `my_inbox` and the board show the assumptions. Action-proposal confirmation accepts the assumptions
and records the confirmer; it does not take overrides. An automatic approval records them as the plan gate
actor and lists the questions and answers in its verify notice.

For an override, use `metronome plan approve ITEM --revision N --decide K=TEXT` (repeat `--decide` as needed),
or send `decisions: [{"decision": K, "answer": "TEXT"}]` with the proposal revision to the approval API.
MCP `approve_plan` shows and pins overrides with the revision before confirmation; the board accepts the
assumptions without an override control. `K` is the 1-based decision position. Overrides without a revision or
an unknown position are invalid. A stale revision conflicts. An exact retry with the same request ID is a
duplicate; changing the overrides, including adding or removing one, or dropping the revision from an override-carrying retry conflicts.
Override-free command replays still support revisionless retries, subject to existing request-identity checks
(board sessions still require a proposal revision and match the signed-in request fingerprint).

An approval override that changes an affecting answer materialises the whole baseline, retains its Plan slot,
and queues an amend holding only the union of affected positions. Other slices can be claimed immediately.
After approval, the owner can record answers with `plan decide ITEM --revision N --decide K=TEXT` or
`POST /v1/items/{id}/plan/decide`. Supply the displayed `decision_revision` as `revision`, with one or more
numbered `decisions` entries. The decision pin starts at the approved plan revision and advances on answer
edits, independently of the baseline and amend proposal pins. Run tokens cannot decide. Stale edits conflict.
An unchanged or non-affecting answer needs no amend. If any affected slice is no longer replaceable, record
the answer without amending those slices. Replacement requires a queued slice that has never been claimed
(even by a dropped run) and has no PR or adopted work. Only future
execution claims see the new answer; issued briefs are immutable. Another affecting edit while an amend
exists conflicts atomically. Exact request-ID retries use the original item, actor, revision and answers.

Criteria revision (Decided). The current item owner can change acceptance criteria independently of the
plan with `criteria revise ITEM|SLICE --revision N --reason TEXT`, `POST /v1/criteria/revise`, or confirmed
person-only MCP `revise_criteria`. Operators acting under their own identity and run tokens cannot revise;
existing verified act-as rules still apply. Owner board sessions may use the HTTP revision route with
the configured Origin and board marker and a matching actor header when supplied. Item edits require Executing. Slice edits allow queued, running,
flagged, stalled, submitted, pr_open, in_review and approved, on nonterminal items, without an amend hold.
Merged slices and done/dropped items refuse. Notes, dependencies, approval and status do not change.

Revision 0 is initial. Supply the exact current nonnegative revision and a nonblank reason. At most 50
nonblank UTF-8 criteria of at most 1,000 Unicode code points each are allowed; reasons have at most
2,000 Unicode code points. Text permits newline/tab but no other controls or run credentials. Empty lists
are allowed. The HTTP endpoint and CLI criteria files reject malformed UTF-8 bytes before JSON decoding
can replace them, without recording a revision. A stale revision conflicts even for identical text; identical current text writes no event.
A real edit writes one `criteria_revised` with target, old/new text, actor, reason and incremented revision.
Event-backed request-ID retries must match the original actor and arguments. A no-op binds no durable key.
Current attribution and ordered history are replayed and visible in briefs, board JSON, status and events.
A criteria-changing approved amend advances the same revision and records amend history, clearing current
owner-edit attribution without a `criteria_revised` event. The amend approval ask and MCP approval
confirmation warn when a replacement changes owner-revised criteria, showing current revision, attribution
and the proposed replacement. Baseline withdrawal retains retired slice history;
a replacement plan reusing a slice ID starts above its retired revision, even with identical text. Item
revision history survives send-back, replanning and source refresh.

Issued brief files remain immutable. Claims snapshot their criteria revision; renewal, progress, submit and
run asks report drift with the current revision on each response, so one caller cannot silence another.
The runner renewal loop prints each observed revision once. Live briefs and subsequent claims use current criteria.
New PR creation reads the live brief with the parent CLI credentials after submission, including for
configured-fork execution: current criteria go to the upstream PR while the claimed push repository stays
pinned. Existing PR sync is eventual: owner revisions queue immutable per-revision work pinned to the recorded repository/PR number.
First PR observation, or replacement with a different PR identity, queues owner edits in the active plan generation.
Replacement clears pending acknowledgements, synced-body revision and comment IDs from the previous PR.
Observing a PR does not prove which criteria revision its creator used. `github poll` requires complete
activity reads and a known viewer. Recorded fork PRs must pass pinned upstream, number and head validation
before criteria synchronization. It updates only an intact generated criteria block, preserving adopted and
hand-edited bodies, and posts one viewer-marker-idempotent revision comment per revision. Notices escape user markers and never count as rework activity. The poller acknowledges
only completed revisions with `POST /v1/github/criteria-synced`; a failed acknowledgement reuses the posted
comment on retry. Acknowledgements require an instance operator or the resolved configured GitHub poller
actor, checked before replay; unrelated service identities and run credentials are refused. Standalone
pollers without a configured poller actor must use an operator identity. Revision notices quote actor
and reason, escape markers and bound rendered source text below GitHub's comment limit, including legacy
oversized events. Failed or unavailable PR body operations still deliver comments, but leave revisions
pending with diagnostics until the body operation succeeds; retries reuse the comments. Deliberate skips
for adopted or successfully read hand-edited bodies can acknowledge comment-only synchronization.
Generated-section matching is byte-exact: CRLF introduced by GitHub web edits can leave a body untouched.
Newer revisions remain pending. Merge and item drop clear pending work.

The React board displays item and slice criteria with revision, owner-edit actor/reason or plan approval/amend
origin, and expandable earlier criteria history independent of the recent event window. Criteria editing
remains in the CLI, API and MCP. For a tracked PR on a nonterminal item, the dialog shows pending criteria
sync when queued revisions exist or the recorded body revision trails the newest owner revision after the last plan-origin history entry.
Plan-only revisions do not require synchronization. Comment-only synchronization and read-only pollers
can leave owner edits unsynced; green checks do not clear this warning. Merged and dropped slices suppress it.
Cards, dialogs, attention and next steps show out-of-date merge asks with raised/current revisions instead of readiness.

Merge asks retain their raised revision and project the current revision and out-of-date state. Revising
criteria does not withdraw approval or automatically demand rework. A prepared MCP merge confirmation
becomes stale when criteria change. Human-confirmed MCP `merge_pr` is the manual merge path; prepare
again to review current criteria and obtain fresh confirmation. Revised item criteria flow into release
briefs and the verify ask; MCP sign-off displays and pins the current criteria and revision. Intake
reports source divergence and preserves owner revisions, including after send-back into Ready or idle
Planning and after restoration. Permitted source updates
continue to apply without changing revision attribution or history.

An amend keeps the item Executing. `next --stage plan` prefers eligible work already holding Plan slots, then
queued amends before Ready items; a slotless amend needs capacity. Held slices cannot be claimed explicitly
or automatically. An amend claim has an ordinary planning lease and a frozen `history` with `reason: amend`,
the whole current baseline (specs, IDs and positions), final decisions, changed answers and affected positions.
Amend patches replace every affected position exactly once with `replaces: N`, preserving its slice ID;
entries without `replaces` append at the end. No removals or new decisions are allowed. Dependencies use
final positions, must be acyclic, and already merged siblings do not block new or replaced slices. Approval
changes only the patch and leaves the baseline approval and tier intact.

An amend is never auto-approved. Approval and send-back both require its exact positive revision; the
baseline or superseded amend revision conflicts. Only the current owner can approve an amend proposed
through a run, in a separate person request. If the run proposal was made without a token, the proposer
cannot approve or decline it, and an outsider cannot approve in the owner's place. This is stricter than
the ordinary baseline rule. An owner who proposed without a token can replace the pending patch using
`plan propose ITEM --approver OTHER --slices FILE`. Only the named approver can approve that hand
replacement, and the new revision supersedes the old one.
An owner transfer passes approval and decline authority for a run proposal to the new owner, subject to
the tokenless proposer restriction. A hand replacement keeps its named approver and leaves the approval
ask in that person's inbox.
Approval clears the holds and frees the slot. Decline keeps the holds and slot and requeues the amend with
the reason. A dropped or expired amend run can be reclaimed; after the stall timeout or an answer-ask timeout,
only the amend parks at the front of its queue, freeing Plan but keeping holds. A blocking ask suspends
retry and an answer to the last blocker restarts the stall clock. The baseline auto-approval verify notice
does not block the amend and is not closed by parking it.

While an amend proposal is pending, the baseline cannot be withdrawn. The board and MCP show the patch and
pin approval and decline to it. They offer those actions only to eligible actors; the tokenless owner-proposer
still sees recovery guidance. The automatic approval notice is then acknowledgement-only. MCP has no
`plan decide` tool. A queued or running amend is cancelled if the eligible baseline is withdrawn; its run
and applicable asks close, any held Plan slot is retained, and final decisions appear in the next planning brief.
Withdrawal clears the active answers and decision revision. The cancelled amend's final answers are history
for replanning, not active answers on the board or in MCP; this history retires on replacement approval or drop.

- Plan rejected: the owner or named approver can decline a pending plan with a reason. A hand or tokenless
  run proposer cannot approve or decline their own plan; the ask names the proposer and says so. A self-decline
  on an otherwise eligible plan returns `forbidden` (HTTP 403), even if the proposer becomes the owner. If the
  proposer is also the owner and sole approver, they can replace the proposal with `plan propose`, naming another approver.
  A decline leaves the item in Plan with its slot. The owner or recorded approver can withdraw a person-approved
  plan; only the owner can withdraw an automatic approval. Either withdrawal requires that no slice has been claimed
  and no slice has a PR. Withdrawal clears recorded decisions and returns the item to Plan or to the front of
  Ready if Plan is full.
  For an item without `started` whose backlog entry lists slices, the plan is those authored slices and
  cannot be declined or withdrawn; to change the plan, edit the backlog item. The plan gate approves it
  automatically below its threshold, whether `plan start` or `plan_auto_start` proposed it. Authored slices do not
  block send-back on started items. The next planner receives the reason, with `send_back_reason_stale`
  when intake has changed intent or unprotected criteria on a Ready, restored or idle Planning item since send-back.
  A source criteria difference rejected in favor of an owner revision does not mark the reason stale.
  The marker persists until a new send-back; other text changes do not set it. Later run proposals require
  human approval. Dropping the plan frees its slot and clears pending proposal decisions.
  The board's item dialog lists the decline or withdrawal command for eligible plans without replacing
  the next step for an open ask. If withdrawal is unavailable, an open automatic-approval notice in the
  dialog only asks for acknowledgement; the stored notice is unchanged.
- Test fails: returns to Execute on the same slice, which keeps its Execute slot and its Review reservation. Automatic.
  A slice waiting for rework after failed checks returns to review when the same head turns green on a rerun.
- Conflict fixed outside a run: a queued or stalled `conflicts_with_base` rework clears into `pr_open`
  when its recorded open, non-draft PR has a head different from the conflict-causing head (`FailedHead`,
  falling back to the recorded head) and GitHub reports `MERGEABLE`, neither mergeability field `UNKNOWN`,
  and merge state other than `DIRTY`. `BLOCKED` is allowed. Clearing does not assert green checks or review
  readiness: ordinary checks, review-entry holds and behind policy apply, including immediate `behind_base`
  rework where configured. Unknown or conflicting observations keep the old recorded head even with green checks
  and retry the same observed SHA later. The clear command fences on an explicit expected recorded prior head,
  records a moved head before a separate `rework_cleared` event, and preserves Execute until review admission,
  Review capacity, the rework cycle and uncarried commands. Running and flagged slices are excluded.
  Other rework reasons retain new-green-head recovery; manual `github rework-fixed` is unchanged.
- Review says changes_needed: goes to the fixer for up to 3 passes, then a human. It keeps its Review slot. Decided by the reviewer verdict.
- Human rejects the PR: returns to Execute with findings in the handoff notes. It keeps its Review reservation and reclaims an Execute slot ahead of new pulls. Decided by the approver.
- A trusted reviewer's fix command seen during a review-entry hold, in review or during rework is recorded and carried into a later rework brief (Default).
- A recorded, uncarried fix command on a `pr_open` slice whose checks are pending, missing, not recorded or failing starts a `command` rework without waiting for green checks; automatic triage of other comments still waits for green checks (Default).
- UAT fails: returns to Execute for a defect, or to Plan if the intent was wrong. Frees its Release slot. Decided by the UAT owner.
- Rollout or monitor breach: rolls back through the expedite lane, becomes a backlog item, and holds its Release slot until rolled back. Decided by on-call.
- Lease expires: the run is closed and the slice becomes stalled, keeping its Execute slot and Review reservation until another runner claims it or the stall timeout parks it. Automatic.

### Runner identity and reply conventions

Execution claims optionally record `github_login`, supplied by `--github-login` on next/run/dispatch,
the execution profile stage, or the claim API. MCP next_work uses only the
`METRONOME_GITHUB_LOGIN` default and accepts no per-call login input. Explicit values override
`METRONOME_GITHUB_LOGIN`. Normalize case and a terminal `[bot]`; reject invalid GitHub login
syntax or more than 39 characters. Refuse explicit logins matching the slice's approvers,
`ReworkBy`, `ChangesRequestedBy`, or any recorded review-comment or review-command author,
using the same normalization. Earlier self-comments in `runner_notes` do not prevent reclaiming
with the runner's own login. Without an explicit login, use claim-time `run_as` only when
`AssignedBy` is empty and it itself matches that syntax: this is the workstream service identity.
Assigned claims never infer a login from the assigner; without an explicit login they record none.
Never infer from an email or claim actor. Missing usable identity
excludes nobody. This metadata is caller-supplied, not verified GitHub identity linkage, and fixed
at claim time. Run tokens cannot create claims; submit never accepts `github_login`.

Replay derives each slice's run windows from claim, run-close and PR-opened events. A matching
login's comments from claim time truncated to whole seconds through close time are self-comments;
both boundaries are inclusive. Submitted runs await the next recorded PR head, including the same
SHA, to end their windows. Other closes end them immediately. Other reviewers and comments strictly
after a window still count. Self-comments are excluded before trust checks from feedback, commands,
settlement and live reply pages. Slice approvers never match self-comment windows, including
windows recorded before they became approvers. Author/viewer replies can still answer another reviewer's thread;
missing timestamps and incomplete reads retain their existing fail-closed behavior.

Review rework and Request changes events carry optional `runner_notes`. Subsequent briefs expose
`history.runner_notes` as an array (empty when absent in legacy logs), separate from actionable
`review_comments`, commands and pending replies. Notes retain individual comment IDs, including
in mixed-author threads, before feedback cutoff filtering; they are ordered newest first, then by ID,
and capped at 100 entries and 8 KiB of quoted text per entry. Notes alone never cause rework.
Metronome's own replies and criteria notices, blank bodies and comments without IDs are excluded.
Their IDs cannot be submitted as reply targets. Stored claim history is stable across replay.

Runners report outcomes through the replies file rather than direct GitHub comments. A true entry's
note explains “answered, no change needed” on an unchanged head, or “fixed” on a new head; a false
entry's reason records what remains unresolved. The poller owns posting and thread resolution.
The triage and standing-approval rules below extend these conventions to held and approved PRs.

### Review command tracking

- For every command trigger, `reviewTrigger` skips live commands already seen and recorded commands
  already handled or acted on, including commands consumed through Request changes.
- The poller holds `ready-for-review` until the open PR has complete review activity for its recorded head,
  a known viewer, no pending replies bound to that PR, and no unanswered trusted thread. An unresolved thread
  counts if its earliest comment is trusted and is not by the PR author or poller viewer. It is answered if
  the PR author or poller viewer comments in that thread strictly later. A strictly later reply by a human
  GitHub account also counts if the login matches the current item owner (ignoring case) and the comment
  counts under `review.trust`. Metronome matches by name, not through a verified GitHub identity link.
  An unanswered thread with a live trusted fix command or an uncarried recorded fix command does not hold
  review entry when the command is in that thread: command rework can answer it.
  An eligible top-level fix command in a PR conversation comment or review body also covers unanswered
  threads whose latest comment across all actors is strictly older than the command. Untrusted or
  non-answering replies advance this boundary; equal-time or newer activity remains held. A missing or
  zero timestamp on any unresolved thread comment makes settlement unknown before opener selection or
  trust checks; previous thread evidence remains visible as stale until activity is complete or resolved. Top-level
  actors use Counted trust, including a trusted PR author or viewer. Live commands must be unseen and
  unhandled. Both live and recorded top-level commands must be strictly after the latest rework start
  and the current submit/head cutoff to cover threads. Carried, handled and acted-on commands are
  excluded. Pending uncarried records may cover threads despite capture marking their IDs seen, but
  later head recording or rework can make them too old. Disabled commands provide no coverage.
  Pending replies and incomplete activity still hold.
  With an active command, the hold reason names remaining unhandled threads in canonical order: up to
  ten path/line locations (falling back to thread IDs), each capped at 200 runes, with a remaining count.
  This is entry-only coverage: strict merge readiness and team notification still require unanswered
  threads to be handled, and same-head recovery queues pending command rework before restoring approval.
  Trust uses the usual comment rules; required AI reviewer status alone is not trust. No review source,
  unreadable, incomplete or wrong-head activity, failed capture or permission reads, and an unknown viewer
  fail closed. Reaching the page budget or a paging guard also holds review entry if the read is incomplete.
- The poller records that blocker on the exact slice PR and head as `review_hold` on `/v1/board`.
  `threads` lists unanswered trusted threads; `pending` means replies are still queued and shows the current
  scan's list, which may be empty. `unknown` retains the last complete list as stale, not as a new finding.
  CLI board and item or slice status show the recorded reason and thread locations, marking retained stale
  evidence and directing users to reply to or resolve each unanswered thread, or post the configured fix
  command on the PR (omitted when disabled). Web cards, item dialogs and next-step guidance show the same
  release routes and the post-command reason naming remaining threads. Reply asks and direct-answer
  refusals also explain every enabled release route.
  A snapshot with no checks can update this observation only when the tracker already has green checks on
  that head; it cannot admit the slice. A generation fence protects both read-based hold updates and poller admission.
- GitHub triage reporting (`triage-ask` and `triage-ask-cleared`) requires an instance operator or trusted
  in-process loop in sign-in mode, checked before housekeeping and request-ID replay. Run tokens are refused.
- Held `pr_open` slices with complete current-head `threads` evidence and approved slices also triage
  unresolved trusted feedback. `pending` and `unknown` holds never start triage. With
  `review.quiet_period > 0`, the newest eligible comment starts the quiet-period deadline; another comment
  resets it. The event is `review_rework_requested` with `trigger: triage`, and the brief carries
  `history.review_trigger: triage`, `history.rework_reason: review_triage` and a notice that comments need
  a reasoned reply or a fix, without requiring a code change. Explicit fix commands remain immediate.
  Routine `APPROVED` review bodies are excluded unless they carry the configured fix command; unanswered
  inline threads in an approving review still count, even when their comments predate approval
  recording. Unanswered threads also remain eligible after an earlier rework cycle. Inline fix commands
  are evaluated independently of whether a thread is already answered.
  On held `pr_open` slices, command coverage still governs review entry: equal-time or newer
  unanswered threads remain held and use quiet-period triage or a triage-off owner ask.
- Trusted feedback counts by state, not by time. While a slice's PR is open, every unresolved, resolvable
  review thread started by a trusted author counts whenever it was posted, and stops counting when resolved
  or answered. A fix command counts once, deduplicated by comment or review ID: a command already in the
  slice's recorded review commands, or carried by an earlier rework (`carried_commands`, set from the
  rework's `command_id`), does not trigger again; any other is carried by the next rework regardless of its
  age. Plain comments without the command never trigger rework, untrusted authors are ignored, and the
  claiming run's own comments follow the self-comment window. Threads, fix commands and the merge gate all use
  the single `Counted` trust rule (people per `review.trust`, bots only if in `review.trusted_bots`). The time
  cutoff (`reviewTriggerFloor`: later of submit, head recording and last rework) remains only for PR records
  from logs written before this change, which lack the `feedback_any_time` marker; replay of those logs yields
  identical state. When `metronome serve` starts on a build with the rule, it moves every open slice (submitted,
  `pr_open`, `in_review` or `approved`) whose PR record lacks the marker onto the rule by appending one
  `feedback_any_time_enabled` event per slice. The request ID is fixed by slice and PR, so a restart, a second
  start or a replay never adds another; merged, dropped and reworking slices are left alone (a rework resubmit
  records its PR under the rule). The move is forward-only and only this event, never replay, turns the rule on.
  Older binaries cannot replay `feedback_any_time_enabled`: back up before upgrading; rollback requires
  restoring a pre-event backup and loses later writes.
  Slice views, the board and `list_work` carry `feedback_rule` (`any_time` or `time_floor`) for a slice with a
  recorded PR.
- When the poller records trusted feedback as picked up (a fix command, a triage or rework request, or a
  triage ask when `review.quiet_period` is `0`), it adds one best-effort "eyes" reaction to each picked-up
  comment: the opening comment of a thread, the command comment, or the carried conversation comment or
  review body. Ignored comments and comments still in the quiet period get none. The reaction is not a board
  event; a refused reaction is reported once as a poll note, is not retried, and never blocks rework.
- Merge readiness uses the same feedback: an approved slice with an unresolved trusted thread or an unhandled
  trusted fix command is neither merged nor auto-merged. It goes to triage, or to an owner ask when
  `review.quiet_period` is `0`; it is never held without a loop acting on it.
- Triage started from approved keeps standing approval, including manual approval, and closes only this
  slice's merge ask. It preserves an existing Release slot or awaiting-Release position. Completed
  reply-only work on the same head restores approval after green checks, complete reviews without
  `CHANGES_REQUESTED`, a satisfied GitHub review decision, settled activity, posted replies and no
  uncarried commands. `REVIEW_REQUIRED` withdraws standing approval before review entry; an unknown
  or inconsistent decision holds admission. An empty decision retains compatibility with PRs without
  a GitHub review requirement. A new PR/head,
  failed checks, parking, or any effectively unaddressed reply emits `approval_withdrawn`, closes item
  merge asks and frees Release capacity. Blank-note addressed entries and omitted replies count as
  unaddressed on an unchanged head; explicit false outcomes remain unaddressed and retain a nonblank
  reason. The decider records withdrawal immediately after recording the submitted PR/head, before
  acknowledging replies or restoring approval. An unsuccessful unchanged-head completion requires
  an approval newer than the withdrawal. A new change request or
  uncarried fix command during standing triage withdraws approval and admits normal review/rework;
  incomplete reviews continue to hold admission.
- Approved branch updates (`update_behind: approved`) and merge readiness share the pending-feedback
  guard. The quiet period, an open triage owner ask and triage in flight block updates and merge asks;
  definite feedback closes stale merge asks and automatic merge holds. Live automatic merge checks
  apply this guard when verifying approvals, before creating an initial hold and before and after
  recording an attempt, including feedback on sibling slices. Complete current-head comment and thread pages with known
  viewer, trust and review decision still establish that blocker when only reviews are incomplete.
  Those partial observations cannot start triage or establish that feedback is absent.
  Incomplete activity, reviews, viewer or permission evidence
  cannot authorize updates or advertise readiness. `PR.TriageSince` preserves the old feedback floor
  across approval-withdrawing head moves, so comments posted on H1 are not hidden by H2's recording
  time. Rework boundaries and fresh approval consume that boundary; a standing approval restore keeps
  the triage-start boundary so comments posted during the run remain pending. Replacement PRs do not
  inherit it. Approval freshness after withdrawal applies only to the unchanged head, and superseded
  change requests do not become active again when an old approval cannot be reused.
- With `review.quiet_period == 0`, eligible feedback instead raises one durable tracked `decide` ask
  without a timeout.
  Routing selects the first available tier: item owner, review fallback approvers, workstream owners,
  instance operators, then poller actor with a warning note (deterministic selection within a tier).
  This path supersedes delayed `hold_ask_after` reply asks for the same feedback. Thread asks cannot be
  answered directly in Metronome or Slack: reply to or resolve the threads on GitHub, or request a fix.
  Slack omits or disables their Answer buttons and refuses stale PR/head/status targets. Answering
  a conversation/review-comment-only ask, including through Slack, marks those exact IDs handled and
  records the ask clearance, unblocking updates and readiness;
  only newer feedback starts another episode. Complete blocker removal, PR/head/status changes and
  confirmed draft/closed/missing observations close the ask without an answer. An automatic-merge veto
  closes it immediately when requeuing the slice. Unknown evidence does not.
  Ask record/clear events and standing approval replay without GitHub reads; legacy logs remain readable.
- The hold ends when the slice leaves `pr_open` or changes PR or head. It also ends on confirmed draft,
  closure, merge or absence of the held PR itself, even if no merge is recorded. Failed lookups and unrelated
  branch snapshots are not evidence of that PR's state. Manual review entry ends the hold through the normal
  state transition, without a GitHub terminal reason.
- On first admission and after approval withdrawal, the hold starts command tracking in `pr_open`. Its floor
  is `ReadySince`: the first recorded green, non-draft checks time for the head. If checks were already green
  without that timestamp, the poller records the floor before starting the hold; an engine hold without a
  recorded floor uses its event time. The window does not cover commands posted while a green PR was still
  a draft before it was first marked ready. A new head on the same PR during a hold preserves live tracking;
  rework reuses its tracking. Changing back to draft does not pause existing tracking.
- Outside the hold, tracking normally fixes a floor at the latest of head recording, rework start and entry
  to review. Capture records trusted commands once, strictly after both the tracking floor and the first PR
  recording. On an already tracked PR, first-page commands are captured before lifecycle recording (PR opening,
  checks, conflict or behind rework, and merge or closure observations). Later-page commands follow those
  observations and precede verdicts. `ready-for-review` is separate and waits for complete, settled activity.
  The held capture pass runs over the full paged read and scans resolved as well as unresolved threads so a
  command resolved before the next
  read is not lost. Other capture passes skip resolved threads. Reply writes invalidate the activity read;
  admission and verdicts use a fresh full read. Capture does not advance status or version.
  Approval ends the capture window and resets the floor but keeps seen IDs; replacing the PR resets tracking
  and discards its old uncarried commands.
- A claim owns uncarried commands on the current PR by command identity. It takes up to 100, newest first as
  the distinct reply entries fit within 100 slots, with the Request changes body reserving the last slot if present.
  The brief lists carried commands in posting order and puts their entries first. Among other entries, current-head
  entries and threads opened by required AI reviewers come first, after covered unanswered threads.
  Covered threads have priority after carried entries even if outdated; coverage is independent of which
  command wins trigger selection. Earliest counted openers supply thread author, URL and timestamp;
  counted text is chronological and excludes untrusted replies. Page and overflow caps, omitted counts,
  notes and live page access are unchanged. Feedback remains untrusted data under ReviewCommentsNotice.
  Within each group, entries sort by newest
  counted activity, then ascending ID. The brief reports commands left for a later brief and other entries omitted
  by the cap separately. The rework event keeps a second bounded page for the same PR. Runners can reply
  using IDs from either stored page; only explicitly reported entries receive a reply on page two. If the
  submitted head is unchanged, `addressed: true` with a nonblank `note` is an answered outcome:
  the poller quotes the note with reply-only wording and resolves review threads. On a changed head,
  addressed replies retain commit-SHA wording. Explicit `addressed: false` with a meaningful `reason`
  preserves that reason on either head. Unreported entries, blank-note addressed entries and blank or
  missing reasons on an unchanged head become unaddressed with `run pushed no new commit`, without
  resolving threads. Conversation/review replies are grouped and marked handled.
  Claims eligible for live feedback persist their effective review settings; legacy claims without the snapshot
  retain replay-time resolution of inherited defaults. Unknown reply IDs reject submission without recording replies,
  listing at most 20 unknown IDs in submission order with quoted tokens capped at 100 bytes and a remaining count.
- Replies clear only their run's commands, even for a shared thread. Submit clears carried commands without an
  entry; other run closes release ownership. Approval and merge clear uncarried commands. A fix outside a run
  clears only uncarried commands present when a command-triggered rework started. Other rework preserves them.
- After Request changes and fresh command triggers, uncarried records can trigger command rework ahead of the
  quiet period when the command setting is enabled. A green rerun that would restore approval instead queues
  command rework if the current PR has uncarried commands. The newest uncarried command supplies the author.
  If none of the waiting commands would have a reply entry, the newest gets a fallback entry so it can be answered.
- Polling pages review threads, thread comments, conversation comments and reviews. PR opening, checks and
  conflict or behind rework do not wait for follow-up pages. Each activity read and each bounded snapshot
  review read allows 50 GraphQL calls by default,
  including the first page. A head mismatch or unfinished read is incomplete and reports coverage per slice.
  Snapshot reads from `gh pr list` or `gh pr view` with at least 100 reviews are incomplete until verified.
  Incomplete data holds verdicts and same-head approval recovery, including command rework during recovery.
  Unknown readiness holds new review or merge asks without withdrawing existing asks; known blockers still
  withdraw them. A complete current-head activity read can establish a merge blocker (pending replies or an
  unanswered trusted thread) even when the snapshot review list is incomplete. Visible trusted commands can
  still be captured from partial activity. A merged or closed PR gets no verdicts or snapshot review-list
  completion. Pending replies still use bounded activity to find existing markers, post replies and resolve
  addressed threads.
  The board shows one "review data incomplete" note per affected slice, with counts and reasons for the
  incomplete parts. The poller does not post this note for a merged slice or a done item. Reports apply only to the
  current PR generation (repo, number, head SHA and when the head was first seen). Each part is ordered by its
  own observation time: a complete read clears that part, and a part not attempted leaves its previous
  observation alone. The poller sends a review-read request only when any attempted part has new or
  changed incomplete counts (read, total or threads) or reason, or when a visible incomplete part clears.
  That request includes all attempted parts, including unchanged and complete parts; observation
  timestamps alone do not cause a post.
  With concurrent pollers, an older delayed incomplete observation can become visible after another
  poller observed completion while no note was present. It remains until the first later eligible round
  that both observes that part complete and sees the note; unattempted parts are left alone.
  The note raises or withdraws no ask, adds no event, and does not change slice status or
  the poller's existing error reporting. It is lost on server restart until the next poll reports incomplete
  data again.

## 5. Humans in the loop

Humans are a flag and an inbox, not a stage.

- Every work item can carry a needs-human flag with an ask type, a question or notice, an owner, and time waiting.
- A runner ask without a named owner goes to the person who assigned the item at claim time, or to the item owner if the run was claimed without an assignment. Asks on an item or slice without a run default to the item owner. The workstream's `run_as` service identity is not a fallback.
- A driver transfer uses the normal owner-change routing: open asks and plan approvals addressed to the old
  owner move, and pending action proposals on moved asks become stale. If `plan start` transfers ownership
  while proposing an authored plan, the new owner is its approver and receives the approval ask.
  A later source owner change moves that routing but does not make direct approval of a backlog-authored
  plan owner-only. The current-owner guard still applies to approvals of plans proposed with a run token.
- Ask types: Decide (priorities, rollback or fix forward), Answer (open questions, unblocking a runner), Approve (plans, PRs, rollouts), Verify (UAT, things automation cannot judge), and automatic Reply (reply to or resolve held review threads on GitHub). Reply asks close automatically, have no timeout and cannot be answered in Metronome.
- The inbox is a query per person, oldest first, not a column.
- Answer asks have a timeout: remind, then reassign, then park. A GitHub review ask is an automatic,
  non-answerable notice to the item owner (or the configured fallbacks for an ownerless item). It requires
  green checks and complete current-head readiness evidence and exists only while that PR is in review.
  A mergeable `UNSTABLE` PR is ready for human review only when a complete read proves that at least one
  check is required, the required checks are green, and an optional check is failing or pending. Other
  readiness gates still apply.
  Setting or inheriting review settings closes open review asks when the effective required AI reviewers
  or fallback approvers change, not when only the source changes.
- An opt-in instance `team_notify` loop tells the configured team for a repo about PRs first recorded
  at or after that team's `since`. The optional instance-level `workstreams` filter limits notices
  to the workstream recorded at the most recent PR registration or adoption; omission includes all
  workstreams, and setting the filter alone does not opt into staged mode. In staged mode the scope
  also governs revisits of closed PRs: a PR outside scope is not revisited for reopen or terminal stages;
  receipts already delivered are still recorded. An optional `route_command` looks up owning teams in repo pages:
  returned routes override the file and use the later of `route_since` and their own optional cutoff.
  Omitted repos fall back to the file; a failed lookup stops the round without fallback or cursor progress.
  The registry follows PR identities, so replaced-but-open PRs still qualify. Legacy mode tells an open
  non-draft PR once and ends are final. Configuring `stages`, `per_head`, `stages_since`, or per-team stages
  opts into staged notices: `ready < checks_green < in_review < review_ready < approved < merge_ready`, plus the independent terminal
  stages `merged` and `closed`. Teams can override stages by name, including stage-only entries for command
  routes. Only the highest configured non-terminal stage reached is considered. `per_head` permits
  repeating `checks_green`, `in_review` and `review_ready` on a new head without lowering the team's told floor across heads.
  `in_review` requires current-head admission after the ready-for-review hold. The built-in poller supplies
  the `review_hold_gen` fence after settled activity; this is a caller contract, not authentication.
  Fenced `pr_ready_for_review` records `after_hold: true`, whose event time is `InReviewAt` for the inclusive
  cutoff. Missing markers on replay, unfenced operator entry, synthetic merge catch-up, unheld `rework-fixed`
  and direct pushes already in review do not qualify. Same-head approval, rework and red-then-green reruns
  preserve admission, including admission immediately followed by review rework in the same poll;
  notices still require live open non-draft and matching green head evidence.
  Live `RequiredChecks` reads are cached per snapshot and shared across path-routed teams, renewed on
  confirmation and fall back to the full rollup on failure or unavailability. New heads repeat only after passing the hold (runner rework or
  approval withdrawal). Closed current PRs remain watched for eligible reopen notices. No AI reviewers
  are required for `in_review`; the default activity policy adds no notifier board or activity reads.
  Receipts for the new stage are forward-only in `pr_stage_notices_recorded`.
  `review_ready` requires a green live rollup and shares the poller's current-head human-review readiness
  decision, not its ask delivery conditions. An empty required AI reviewer list or unknown evidence never
  reaches it. Its cutoff evidence is the latest check completion, qualifying current-head required review,
  or review thread comment (a lower bound). The cutoff for other stages uses check completion, approval event,
  merge ask or GitHub end time as appropriate; missing times (including all `ready` times) use first recording.
  The registered workstream's `review.ready_requires` adds an independent gate for all non-terminal notices
  in both modes: `checks` (default, no additional activity gate), `complete_activity` (complete current-head
  activity), or `no_open_threads` (also satisfies the review admission thread and pending-reply rules).
  This setting neither enables staged mode nor delays terminal notices.
  A closed end can be upgraded to merged or cleared by a live open read; a merged end never clears.
  Staged discovery recognizes recorded merges after legacy closes without changing legacy eligibility.
  Outside path mode, a recorded merge without a reach timestamp can be skipped if it was already
  known to be merged before the cutoff. A later merge observation can prompt a live read, but does
  not prove the stage was reached after the cutoff. The staged loop revisits PRs while a receipt
  can be owed and retries undurable receipts before issuing new ones.
  `route_paths: true` requires `route_command` and also opts into staged mode. The private router input
  can include the PR's changed path prefix (300 paths, at most 64 KiB as JSON),
  accompanied by the base branch name, registered workstream, linked item ID, ref, effective owner
  and source owner (empty when defaulted), as `base_ref`, `workstream`, `item`, `ref`, `owner`,
  and `source_owner`, always present. Unlinked PRs have empty `ref`, `owner` and `source_owner`. A missing
  or changed base branch name on confirmation skips the PR; matching durable markers remain keyed
  by the revision SHA pair, so retargeting to another branch at the same SHA may not trigger routing.
  A capped list is
  marked truncated only when filenames remain. A short final page below `changedFiles` is incomplete
  even if it fits the byte cap exactly. An incomplete uncapped read, a failed or malformed
  page (including a duplicated filename), or a change to either head or base on the recheck skips
  the PR without carry.
  A valid `pr_routes` entry names a PR in the confirmed input and replaces the repo/file fallback
  with one to ten distinct teams, each with its own identity cutoff and configured stages, or an
  explicit unroutable reason, or a temporary gap/retry outcome described below. Durable unroutable
  reasons must be 1–256 UTF-8 bytes without surrounding whitespace, control characters,
  Unicode line separators or run tokens. `routes` remains required even when empty. An explicit
  unroutable outcome records zero teams. A report that routes an unconfirmed PR is invalid. Invalid reports do not mutate end, reopen, receipt,
  marker or cursor state. The durable `pr_routed` fact stores the PR, revision pair and eligible
  team names or an optional unroutable reason; a matching marker without an owed reached stage avoids the files read and lookup.
  Loop health exposes up to 20 active unroutable PRs, with the last routed revision pair and reason.
  A failed reroute retains the previous marker and shows its provenance while the loop is failing.
  Observed close or merge removes the PR from the active preview. The board, CLI and
  `GET /v1/team-notify/unroutable` page through overflow from durable state, within the discovery scope.
  The endpoint uses board authentication, including board sessions and configured anonymous reads,
  and refuses run tokens.
  Reasons are persisted verbatim in `pr_routed`, readable through `/v1/events` without board
  redaction. Board/health displays sanitize each reason and allow anonymous readers when configured;
  routers must never include secrets, file paths or private destinations in reasons.
  Routing adds at most three file pages and one confirmation PR read per PR, with one shared router
  invocation per round that needs a lookup.
  Path discovery takes repo allowlists, not repo routes. Carry outside the fresh page is explicitly
  scoped and uses the same discovery cutoff without advancing the fresh cursor. Open PRs stay candidates. Ended PRs
  need a live observation of their routed revision plus a told,
  passed or unconfigured matching terminal stage for every marked team; the cutoff uses live reach
  time or first registration, not observation time. A current closed PR is watched when a marked
  team can still resume a stage above its told floor, repeat `checks_green`, `in_review` or `review_ready` under `per_head`, or
  receive `merged`. Unrelated teams don't keep it in the scan. A settled merge is not revisited.
  Deliveries are bounded by `(PR, team, stage)` tuples; fan-out spill is carried first without
  counting as a failure retry. Candidate paging retains unvisited carry but drops skipped entries
  once it advances past them. Paths, route stdout and destinations are never logged or stored.
  Each PR is checked at its
  own final read before the command starts and can still close after that read. The loop rotates a
  repo/number cursor, with bounded retries, and passes `METRONOME_TEAM_NOTICES` to the command. The
  command reports `{"delivered":[...]}` covering every issued ID and deduplicates by that ID, including
  when an undurable receipt causes the same ID to be reissued after restart.
  Revision to #203's fail-closed rule: team route and delivery reports may explicitly mark individual
  entries as `gap: {reason}` or `retry: {reason}` after the entire report validates. Other entries
  continue; malformed or incomplete unmarked reports still fail closed atomically. Route omissions
  request fallback; delivery reports must cover every issued ID exactly once. Outcomes cannot mix
  with destination or thread fields, or with durable `unroutable`. Different PR entries may mix
  teams, durable unroutable, temporary gap and retry outcomes in one report; only durable outcomes
  write routing markers. The durable unroutable preview remains independent of gap expiry.
  Reasons are strict safe-to-display, trimmed UTF-8 strings of
  1–256 bytes without controls. Adapters must not include secrets, paths, destinations or raw output.
  Repo gaps suppress fallback for 24 hours (TTL only). PR route and notice-scoped delivery gaps
  expire after 24 hours or a valid live read proving a different nonempty valid head. A notice gap
  does not suppress another eligible stage/team. In path mode explicit PR entries precede fresh
  repo entries, stored repo gaps, then file fallback; a later omission does not erase a repo gap.
  Explicit retries receive three further opportunities before promotion to a gap with the last
  reason. Resolved repo retries drain independently of fresh paging; delivery retries retain their
  counters through temporary route loss, retiring on eligibility loss or the 24-hour retention cap.
  Retained carry is validated in bounded requests and filtered by routing before candidate caps.
  Ordinary failure carry retains per-PR attempts across other repos' drains; unvisited keys spend
  no retry. Intentional route omissions resolve retry state, and transient read skips retain
  explicit PR-route retries.
  Only delivered receipts are recorded, and pending recovery retains exact delivered receipts
  separately from retries. An all-gap/retry page advances fresh progress without failing the round.
  Gaps and retry state are in memory, cleared on restart, without new flow events. Structured
  `LoopStatus.Gaps` on `GET /v1/board` is authoritative across loop states, with live-clock snapshot
  expiry even when stopped. Healthy summaries add only a bounded sanitized preview; the structured
  list is sorted and capped at 100 without discarding suppression state. Both gap reasons and
  summaries mask captured configured connector secrets, including short and file-supplied bearers.
  Full secrets and token patterns are masked before short bearers, preserving existing redaction markers.
  Both legacy and staged notices include `title`, `author`, `author_is_bot`, `item_owner`, `source_owner`,
  and `head_sha`, empty or false when unknown. The title and author describe the PR; real `gh` bot logins
  such as `app/example-bot` are preserved, the bot flag also recognizes `[bot]` suffixes, and the missing-author
  sentinel `app/` maps to empty/false. Owners are the current tracker owner and last source-reported owner,
  carried within the existing candidate budget (oversized candidates are skipped). Legacy heads pass through;
  staged heads are validated. `stage` and `thread` remain staged-only.
  `report_version: 2` opts into staged notices and accepts receipt objects with optional thread handles;
  the first recorded handle per PR and team is passed to later staged notices and redacted from public events.
  The notice command alone receives `METRONOME_NOTICE_STATE`, a private file containing instance-local
  durable text (initially empty). Valid UTF-8 without NUL, at most 256 KiB, is preserved byte for byte;
  atomic regular-file replacement is supported, and truncation clears state. Reads stay bound to the
  original input directory if its pathname is replaced: valid unchanged original state succeeds, and
  missing or invalid original state is refused regardless of replacement-directory contents. Changed state
  commits with successful delivered receipts only after a successful round; valid gap/retry entries
  do not produce receipts, and zero delivered entries commit neither receipts nor state. Invalid reports
  retain prior state and apply no explicit delivery outcomes. Refusal preserves old state and valid receipts, reports failing
  health without contents, and does not charge delivery retries. Known pre-commit failures discard new
  state; pending staged receipts retry without state and are not durable until committed. Lost commit
  acknowledgments may replay both receipts and state. Adapters must deduplicate by ID despite stale state.
  HTTP event and record responses redact state; the local-only GET, raw store, backups and migrations retain
  it. Never store credentials. `team_notice_state_updated` is forward-only once changed state commits.
  `pr_ended`, `pr_notices_recorded`, `pr_stage_notices_recorded`, `pr_reopened`, and `pr_routed` are forward-only events.
  See [team notices](docs/team-notify.md).
- Personal notify rules (2026-12-03): verified actors may add and list their own rules, and list
  and copy live shared rules in a workstream. Rules start private; only their owner may share,
  unshare or remove them. Sharing never crosses workstreams. Copies belong to the copying actor,
  start private and inherit settings, not matches. The copy's `rule_added` records `copied_from`
  with the immediate source's `rule_id`, `owner` and add `seq`; plain adds omit it. The source's
  copy count measures reuse, not delivery, and never decrements. Existing copies continue to
  match independently when the source is unshared or removed.
  Moderation remains Open. Rule data is limited to a closed trigger and an optional approver filter.
  Matching happens at stored event
  sequence and snapshots subject metadata for replay. At most 500 rules per workstream and 100
  pending matches per rule are kept; removal retains released matches for issued acknowledgements,
  bounded by the newest 20 removed rules per owner and 200 per workstream. Rule commands bind
  request IDs to verified identity, actor, workstream and operation. Rule writes and tick cannot
  reuse each other's IDs: explicit tick requests reserve fresh IDs durably with `tick_request_bound`,
  even when there is no housekeeping to do. This slice implements F159(7)
  as an independent delivery loop rather than a second phase of the wait loop. Operators opt into a separate
  `notify-rules` loop; a rule child waits for an active wait round, but never holds up a later wait
  round. Rule events are forward-only. See [personal rules](docs/notify.md#personal-rules) for the
  trigger mapping, retry and rollback contracts. The proposed tier is 3; the repository approver determines
  the effective tier.

With OIDC enabled, any verified signed-in actor can propose an answer to an open ask or approval of a
specific plan revision. Proposing does not answer or approve anything. Only the ask's addressee can confirm,
using their own verified bearer; the tracker then runs the normal command as that actor and records both
identities in the audit trail. Approval proposals pin the current revision's own open ask and tier, respect
the same actor rules as direct plan approval, and record the pinned revision when confirmed. Answer proposals
cannot target item or slice approval, merge, GitHub human review, reply, or release sign-off asks. Closing or
superseding the pinned ask makes confirmation stale, including when the plan is declined. A timed-out
pinned answer ask makes a pending proposal stale with reason `timed_out` even before housekeeping closes it.
Moving the ask to a new owner permanently closes its pending proposals. The CLI previews the pinned target
before confirming and requires `y` or `yes` on a terminal, or `--yes` to skip the prompt. It refuses redacted
records and pending proposals whose pins are not on the board. See [proposed actions](docs/proposals.md)
for permissions and audit visibility.

An instance can require the literal JSON boolean `email_verified: true` in verified OIDC tokens without
changing how actors are mapped. [Slack proposal delivery](docs/slack.md) additionally requires a Slack address
that matches ignoring ASCII letter case, explicit Slack email confirmation, and a non-guest, non-bot, non-deleted
member of the bot's workspace. A true external, stranger, workflow-bot or app-user flag denies delivery
even if the other fields match. OIDC verification does not substitute for Slack verification. With Slack
configured and authentication enabled, a single supervised sender posts generic DMs linking to the pinned
proposal on the board. Its pending plan preview shows the assumed decision answers that confirmation will
accept. An optional Slack app token enables Socket Mode. Only new pending DMs posted after the first
`hello` can carry buttons, and only when the maximum of the item's predicted and confirmed tiers and any
pinned proposal tier is known and below 3. A defaulted tier requires recorded confirmation, including an
explicit confirmation of tier zero; unresolved or unknown tiers and tier 3 remain link-only.

The sender records the workspace, recipient, channel, message timestamp, whether buttons were posted, and
the rendered revision. Slack may accept a post before the receipt commits; only the recorded button message
can authorize a click. The workspace and message must match the receipt, and a fresh Slack identity lookup
must match its recipient and, ignoring ASCII letter case only, the proposal addressee's lowercase mapped
address. Under the engine lock,
both decisions recheck the receipt, live tier and the existing proposal rules. Authorized history identifies
the proposer and acting person and records `via: slack` with the Slack team and user IDs. The sender edits
the recorded DM and removes buttons on the durable outcome, using a linked effect only if one was committed.

Socket Mode acknowledges the envelope before a bounded worker tries to commit. ACK is not a decision: after
a crash or busy reply the person clicks again if the action is still pending, or uses the board. There is no
automatic decision retry. The durable action-and-verb key makes redelivery safe; only the same verified Slack
decision can be reported as already recorded. Other refusals get generic best-effort replies. Request keys
starting with `slack:`, `slack-ask:`, or `slack-digest:` are reserved at the HTTP and MCP boundaries.

By default the same [Slack app](docs/slack.md) sends one DM per ownership span of an open ask flag, not for
generic review waits. A DM includes the item and slice context, a bounded question preview, an item link,
and a next-step hint. On a move it names the next owner; a close updates the last sent span with the
resolution and resolver, if any, but never the answer. A move takes precedence over later closure for the
former owner. Standard move and close edits retain the original header, bounded question and escaped item
link, after the bare status line (for example “Moved to sam.”) and without the hint or buttons. Only
a status-only edit without an item uses the “Metronome ask F1:” prefix. PR outcome closes of review/merge asks show
“Closed: PR merged.”, “Closed: PR closed.” or (for review asks) “Closed: review submitted.” without
resolver attribution. Post receipts capture normalized, redacted and bounded ref and title before the
Slack write, including explicitly empty fields; retries preserve that exact evidence. Missing legacy fields
use replay-time item context, then current context, or status alone when the item is missing.
The sender records receipts separately from proposal delivery and reports counts of skipped
open asks by reason, excluding digest-mode owners and spans with posted messages or pending post receipts.
Eligible item-level plan and amend approval asks posted after Socket Mode `hello` offer an Approve
button. The DM discloses its pinned plan or amend revision, tier, slice/patch count, affected amend
positions and, for plans only, all assumed decisions, or `Approving accepts N assumed decisions — review on the board`
when the complete escaped decisions do not fit. Amend approvals omit baseline answered decisions,
which can change independently of the amend revision. Run-token and GitHub credential patterns are
redacted before normalization, truncation and Slack escaping, including for historical decision text.
The approval section stays below 2,800 escaped UTF-8 bytes. Eligible buttonless posts also pin their
revision but contain no actionable receipt metadata. Move, close and disable edits retain the 60-rune
header and pinned revision, and the board link if its escaped URL is below 500 bytes, without the
question, decisions or other approval details. Disable edits begin “Buttons disabled — review on the board.”
Ambiguous legacy buttonless receipts and ineligible proposals use the standard layout. Open Answer
disable edits keep their posted header, question, link and hint. New posted context and revision-only
receipts extend the forward-only rollback boundary even for buttonless posts.
Only known tiers below 3 qualify: tier-3 plans cannot be approved from Slack. Defaulted unconfirmed,
unknown and out-of-range tiers, ineligible approvers and self-proposed hand/claimant plans or amends do
not qualify. In sign-in mode an active item owner or distinct named approver qualifies; auth-off mode retains its board-actor requirement. Manual approval asks and auto-approval notices offer no direct approval action.

A durable ask post receipt pins its ownership span, recipient, displayed tier (including explicit
zero) and exactly one revision. The displayed maximum predicted/confirmed tier must still match at
the click, even when both tiers are below 3. Older receipts lacking a tier can replay an existing
verified result but cannot authorize a fresh approval; use the board. Fresh
`auth.test` and `users.info` verify the owner on every click, including replays. Under the engine lock,
approval rechecks current plan-approval authority, current ownership, proposal association, revision, live tier,
board refusal rules and read-only tick invalidations. It refuses stale, closed, moved or superseded
work without housekeeping writes. Success emits the same board command events, with `via: slack`,
`slack_team_id` and `slack_user_id` on the direct plan/amend approval event only. Verified authorized
history retains that audit; unverified readers retain actor, item and `via` but lose Slack identity IDs.
All delivery receipts and their coordinate-bearing event IDs remain redacted.

The ask worker's ten-second deadline covers admission, identity calls and lock waiting. Commit uses
`context.WithoutCancel`; an append error gets neutral ambiguous-result text, since the write may have
committed. The deterministic `slack-ask:approve:<flagID>:<ownedSeq>` key prevents a second batch.
Exact freshly verified redelivery returns the existing replay reply with zero new events, including
after restart; mismatched replay is refused. All event appends pause while an approval is uncertain,
including board, tick and receipt writes. The next write automatically reconciles stored history
before proceeding: it projects a committed batch or clears uncertainty for a proven absent batch,
then lifts the fence. Failed recovery reads or unexpected history keep writes fenced. Recovery
requires no Slack interaction; new actions still require their usual authorization. Close/move
edits remove buttons. Open asks whose eligibility, tier or revision changes get a durable `disable` edit removing buttons permanently, without reposting or suppressing later
move/close edits. Pre-hello and bot-only
messages remain buttonless and never acquire buttons later.

Eligible decide/answer/verify and slice-level approve DMs posted after Socket Mode `hello` offer an
Answer button. `views.open` opens a modal with an escaped, bounded question preview and a multiline
`plain_text_input` (1–3000 characters). Both opening and `view_submission` require fresh `auth.test`
and `users.info`/`checkUser` verification against the receipt owner's email. Submission rechecks the
current ownership span, addressed-person authority (board membership with auth off), known tier below 3 and read-only tick invalidations under
the engine lock; it never ticks. Opening returns the question atomically with its eligibility check;
switching to digest delivery does not revoke an already-delivered Answer button. Tier 3, unknown/out-of-range/defaulted-unconfirmed tiers and ineligible
recipients get no Answer button, and forged interactions write nothing. An auto-approval verify notice or
slice ask on a parked/about-to-park amend remains answerable when tick would not close it.

Answers must be nonblank after trimming, valid UTF-8, at most 8192 bytes, and free of control characters
except newline and tab. Accepted text is stored as entered, including whitespace and literal Slack
mention/link syntax. Answers are never echoed in DM edits, ephemeral replies or logs. Success emits the
ordinary `flag_resolved` event with owner and direct Slack audit (`via: slack`, `slack_team_id`,
`slack_user_id`); proposal-confirmation effect payloads are unchanged. Verified history retains the audit;
unverified readers retain actor, flag ID and `via` but lose Slack identity IDs. Delivery receipts stay
fully redacted. The deterministic `slack-ask:answer:<flagID>:<ownedSeq>` key permits only exact freshly
verified answer/actor/audit redelivery with zero new events; mismatched replays refuse. Answers use the
same worker deadline, uncancelled commit, neutral uncertain reply and reconciliation fence as approvals.

Modal metadata is a cryptographically random handle bound to span, team, user and DM coordinates in a
mutex-guarded in-memory table, limited to 128 entries total and four per Slack team/user pair,
with a 15-minute lifetime. Handles are never event store data. Expired, unknown and post-restart
handles refuse with zero events; submitted handles remain until expiry to support verified redelivery
and count toward both limits. Failed modal opens release their handles. At either limit, opening
refuses without evicting existing handles. Item-level approve asks cannot be answered as free text:
eligible pinned plan/amend asks use Approve. Reply asks also remain outside this flow.
Release sign-off stays board/CLI-only; merge asks stay board/GitHub-only and review asks stay on GitHub.
Plan/amend declines and tier/decision overrides require the board/CLI. A notifier sharing the Slack
app may act only as a poster: Metronome owns interactivity and events on its Socket Mode receiver.
Before rollout, manually verify sanitized `slack check` diagnostics, real-workspace plan and amend
buttons/disclosures, successful approvals and button-removing edits, a stale/refused click, tier-3
buttonless behavior and required identity fields. Also open a real answer modal, submit and verify its
durable answer and button-removing close edit, and verify exact redelivery and stale/expired refusal.
Review/release gates collect sanitized evidence;
mocked tests are not proof of real-workspace identity field availability.

Verified people can set their own native Slack ask preference to `off`, `each` (default), or `digest`
via `metronome settings slack digest --every 1h|4h|24h` or `POST /v1/me/settings/notify-slack` with
`{"mode":"digest","every":"4h"}` (also `1h` or `24h`). `every` is required only for digest and refused
otherwise. `GET /v1/me/settings` returns the active preference, including the interval for digest.
The ask work budget limits when a write can start, not how long an already-started write can wait for
Slack's acknowledgement within the normal request timeout.
Identity rejections take precedence over `off`; unchecked mappings and Slack transport failures are
not identity skips. Changing mode does not prevent edits of already sent individual DMs; switching to `each`
sends only open spans without an individual receipt.

Digest mode sends at most one inbox DM per person per interval. Entering or re-entering digest mode or
changing the interval sets a new basis; saving the same interval does not. A durable receipt advances the basis
only if its `basis_seq` still matches the current schedule. Wait a full interval from the basis event. Empty
inboxes do not send or advance the basis. A digest covers open, unexpired asks from all workstreams, oldest
first, with no more than 20 ask lines and 3,500 escaped UTF-8 bytes including an overflow count and
`board_url` link. Recheck the rendered inbox and basis before posting; if either changed, defer to a later
poll. There are no digest edits, separate reminders or catch-up bursts. Receipts store only
person, basis sequence, channel, timestamp, and listed and overflow counts. No individual ask or
notify-command receipt is written. After a Slack acknowledgement, retry recording the exact receipt under
`slack-digest:<person>:<basis_seq>`. While it is pending, do not post another digest for that person, even
if a newer schedule is due.
A lost Slack response or crash before a durable receipt can repeat a digest. Reconcile ambiguous receipt
appends against the stored log before validating a new write or ticking.
Until the receipt is proven present or absent, suppress sends and writes, including proposal posts and
updates that were already selected. A fenced PostgreSQL writer must reopen and replay before sending or
writing again.

This is the F129(7) exception for the personal native Slack ask preference
only: operators still configure the instance and control the notify command, and the setting affects
neither proposal DMs nor the notify-command protocol.

CLI browser sign-in (I167.1): instance-file-only `auth.cli_sign_in` accepts `device` or `code`.
`auth.cli_code_client_id` selects a separate public code client and implies code when the flow is
omitted. Explicit code without a separate client reuses `client_id`; client-ID-only configurations
remain device. Either new CLI setting requires `client_id` so device fallback always remains
available; explicit device with a code client is invalid. Effective code scopes require `openid`.
Code client IDs cannot contain spaces or controls and must differ from `board_client_id`, but may
equal `client_id` or `audience`. Board redirect-only configurations remain valid without `client_id`.
`/v1/auth/config` advertises the normalized CLI flow and effective code client with optional fields;
older servers can omit them. It never exposes `board_client_id`.

Fresh CLI code sign-in binds `127.0.0.1` on an ephemeral port and requests authorization code + PKCE
S256 with independent state and nonce and `http://127.0.0.1:<port>/callback`. Only exact GET callbacks
can claim the flow; invalid/missing state leaves it pending. A unique code and optional matching
RFC 9207 issuer are required. The first valid-state callback gets static HTML with no tokens or codes,
no-store, no-referrer, nosniff and restrictive CSP; the listener closes before exchange. ID tokens
are required and nonce-verified even when the API bearer is an access token. Tokens use the existing
0600 cache and refresh silently with the cached client ID while it still matches either configured
CLI client, regardless of the selected fresh-login flow; whoami confirmation precedes saving.
A successful login to a server named by `--server` saves it as the default server for later commands, in
`metronome/defaults.json` under the user config directory. `--server` and then `METRONOME_URL` override the
saved default, which overrides `http://127.0.0.1:7340`. A login whose server came only from `METRONOME_URL`
does not change the saved default.
Configured `offline_access` is preserved on CLI code requests. Board redirects keep it only when `auth.board_durable_sessions` is on, and omit it otherwise.
The issuer's public code client needs standard flow, mandatory PKCE S256 and loopback redirect URIs
on any port. `auth.client_id` must enable the device authorization grant for fallback and manual use.

`--no-browser` selects device directly with no fallback notice. Otherwise, fresh sign-in prints one
safe reason and falls back for older/device servers, missing usable code client/authorization endpoint,
listener bind failure, unsafe URL, unsupported OS, headless Linux, missing launcher/start failure or
synchronous opener failure. A failed launcher is not invoked again on fallback. macOS open and Linux
xdg-open retain fire-and-forget launch: once started, later nonzero exit cannot trigger fallback.
The CLI prints a waiting hint with Ctrl-C and --no-browser and withholds the authorization URL.
Callback denial, verification failure, parent cancellation, Ctrl-C or the default five-minute timeout
end sign-in and close the listener. Codes, verifier, state, tokens and launcher diagnostics never
appear in output, errors or browser HTML. Cached refresh is silent and launches nothing.

Invalid server-advertised hint settings also trigger device fallback with a validation reason.
The device page can still open because no authorization launch was attempted; unsafe authorization
URLs suppress browser launch. A sign-in deadline reports that sign-in timed out.

Optional instance-file-only `auth.idp_hint` is forwarded by CLI code and board redirect sign-in,
including silent redirects. Keycloak issuer paths ending `/realms/<realm>` default to `kc_idp_hint`;
other issuers require `auth.idp_hint_param` (for example `domain_hint`). Hints cannot be blank or
contain controls; parameter names must be valid query names, require a hint and cannot be OAuth-owned
(`response_type`, `response_mode`, `client_id`, `redirect_uri`, `scope`, `state`, `nonce`,
`code_challenge`, `code_challenge_method`, `prompt`, `code_verifier`, `client_secret`,
`request`, `request_uri`, `id_token_hint`, `login_hint`, `claims`). No hint is sent
when unset; configured hints and resolved names are advertised publicly in `/v1/auth/config`.

An instance can opt into board device sign-in by setting `auth.board_origin` in its instance file
(no serve flag). Use the exact HTTPS origin (HTTP only on loopback), with a lowercase host and no
path, query, fragment or user info. Omit default ports; other ports must be decimal from 1 to 65535
without leading zeros. An empty port is invalid. The server checks startup readiness, run-token and
trusted local requests first, then disabled board mode and public reads. Enabled session routes and marked POSTs require the
configured Origin and the board marker, never forwarded identity, and reject mixed bearer/session
credentials. Unmarked bearers keep their usual behavior; a cookie without a bearer is checked on
protected GET/HEAD requests, not on unmarked POSTs. Stale cookies cannot fall back to anonymous reads.
Verified people admitted by `auth.board_sign_in` can use sessions to read whoami, board, events and workstreams,
and to approve or send back plans, assign or unassign items, answer flags, and revise criteria as the item
owner across workstreams under the existing command rules. Sessions can also read individual proposals subject to proposal visibility;
only the addressee can confirm or decline a pending proposal from the board. Plan approval requires the
displayed proposal revision. Event-writing
requests bind their idempotency key to the signed-in actor, issuer, subject, command and arguments;
CLI and run-token replay keep their old rules. Sessions expire with the verified token. By default they live in one replica's memory and do not survive restart;
with `auth.board_durable_sessions` they live in the store and survive restart and writer handover until the token
expires, while pending device and redirect sign-in flows stay replica-local. Signing out does not revoke the issuer's token.
`auth.board_sign_in` is exactly `anyone` (default) or `roles`; a nonempty setting requires
`board_origin` and unknown values fail startup/config check. Direct API construction fails closed to
`roles` for unknown nonempty values. `anyone` admits all verified actors passing issuer, audience,
actor-domain and required-email-verification checks and retains sessions after role loss. This widens
board read access within `actor_domain`. `roles` admits only operators and owners of active workstreams
and revokes sessions after loss of those roles. Slice 2's engine permission matrix remains authoritative:
unauthorized writes return a role-specific 403 without dropping open-mode sessions.

Sessions expose `operator` and `can_create_workstream` on whoami and device completion. The board offers
POST `/v1/workstreams` under the instance creation policy, and owner/operator people controls using POST
`/v1/workstreams/{name}/collaborators/add|remove` and `/owners/add|remove`. A role change is those same
requests in sequence. A board session may not remove a workstream's last owner (409), and its `/owners/add`
refuses any identity a collaborator add would refuse, with the same message; other callers keep the
existing owner rules. Read-only `GET /v1/workstreams/{name}/people/suggestions?q=` suggests known people
(role holders on any workstream and event actors) for owners and operators of that workstream, excluding
current role holders and identities a collaborator add would refuse; run tokens are refused. Active collaborators can answer
ordinary asks on their stream; release sign-off retains the item-owner requirement. Collaborator added,
removed and seeded events render in activity. Idempotency fingerprints include the workstream name.

Each mapped actor holds at most 16 live sessions, replacing its soonest-expiring session (lowest key hash on a tie) on arrival.
The replica cap is 1024. Expired sessions are cleared first, then unroled sessions are evicted before
operators, active owners or active collaborators. Unroled arrivals receive 429 when all slots are held
by role holders; role holders may evict the soonest-expiring role-holder session as a last resort.
Both device and redirect completion use this atomic policy and preserve prior sessions on refusal.
After expired sessions are cleared, the all-role-holder capacity check includes live sessions identified
for replacement at sign-in start or completion. Those sessions cannot make room for an unroled arrival.

Once admitted, successful sign-in replaces all local sessions identified by session cookies on the completing
poll, before any remaining capacity eviction. Unsuccessful or pending sign-in leaves existing sessions intact.

Workstream members are distinct from owners. Owners and instance operators manage a persistent runtime
set; the instance file contributes a separate per-workstream list. Reads return the sorted union with
file/runtime provenance and active status. Runtime removal clears only the runtime entry; it reports
when the file still keeps it, and file-only removal conflicts without writing. Service identities and
current `run_as` values anywhere in the instance block runtime adds and mark existing entries inactive,
without blocking startup. Invalid identities and credentials are rejected. Startup checks file members
against captured connector credentials before opening the store; runtime adds and removes use the
same check. Neither file members nor runtime-added RuntimeMembers grant driver eligibility or permissions.
Use active collaborators for contribution and the opt-in `owner_on_claim: driver` rule.
The union is visible on the board and regular workstream reads under `anonymous_reads`; the member
management routes still require OIDC in sign-in mode and never accept run tokens.

Pending device flows are capped at 4 per client IP and 64 per replica, including discovery and
uncollected completions. IPv6 keys use the full address, IPv4-mapped addresses use the equivalent IPv4
address, and missing or invalid peers share one bucket. Pending flows expire at the earliest of
`auth.board_sign_in_timeout` from registration (15m by default; 1m–1h in whole seconds), issuer expiry,
and idle time of the greater of 60 seconds or three times the current issuer polling interval, including
`slow_down`. Only a live unfinished browser poll renews idle time. Expiry removes the slot and cancels
issuer work without waiting for another browser request.

`auth.trusted_proxies` opts in to `X-Forwarded-For` from listed direct peers solely for rate-limit keying.
Walk the ordered chain from right to left, skip trusted CIDRs and use the first untrusted IP. A malformed
hop encountered during the walk or a chain with no untrusted IP falls back to the peer. Forwarded
headers are untrusted everywhere else, including for identity, authorization and origin checks.
Both settings are instance-file only; a supplied timeout or non-empty proxy list requires `board_origin`.

Board redirect sign-in. Setting the instance-file-only
`auth.board_client_id` alongside `board_origin` switches board sign-in from the device flow to an
authorization code flow with PKCE (S256) for that public client. `board_client_id` requires `board_origin`
and `openid` in the effective `scopes`, and must differ from `audience` and from a non-empty `client_id`;
with it, `board_origin` no longer requires `client_id`. `auth.board_auto_sign_in` requires
`board_client_id` and allows silent starts. `/v1/auth/config` reports `board_sign_in` as `device` or
`redirect` whenever browser sessions are on, and `board_auto_sign_in: true` only in redirect mode with
the setting on; the client ID itself is not exposed. Without `board_client_id` the device flow is
unchanged, except that `/v1/session/callback` now returns `404` for every method.

`POST /v1/session/start` keeps the device-mode Origin, marker and no-Authorization checks and strictly
decodes an optional JSON body of at most 4 KiB with only `return_to` (a same-origin path of at most
2 KiB, default `/`) and `silent` (default `false`); unknown fields, `null`, wrong types and trailing
values are refused with `400`. A silent start without `board_auto_sign_in` is refused with `400` before
any state changes. It returns `authorization_url` (`response_type=code`, `response_mode=query`, the
`redirect_uri` `<board_origin>/v1/session/callback`, the configured scopes (`offline_access` only when `auth.board_durable_sessions` is on),
a 32-byte `state`, a `nonce`, the S256 `code_challenge` and, only for silent starts, `prompt=none`;
other query parameters on the issuer's `authorization_endpoint` are kept, a preexisting `prompt` is
dropped on interactive starts) and `expires_in`. Discovery reads `authorization_endpoint` tolerantly, so
an absent or malformed value never affects CLI, device or JWKS callers; only a redirect start requires
it to be a secure URL.

Each start registers a pending flow with its own cookie, `[__Host-]metronome-redirect-<random suffix>`,
holding a 256-bit secret stored only as a SHA-256 hash. The cookie is `HttpOnly`, `Path=/`,
`SameSite=Lax` (so the issuer's top-level redirect carries it; session cookies stay `Strict`), `Secure`
with the `__Host-` prefix on HTTPS, and lives exactly as long as the flow: `board_sign_in_timeout` for
interactive flows and 60 seconds for silent ones, with no idle deadline. Separate cookies keep
concurrent tabs from overwriting each other. Redirect flows share the device flow's caps of 4 per client
and 64 per replica. An interactive start replaces the live interactive flows whose cookies it presents,
freeing their slots and expiring each of their cookies; silent starts replace nothing. Abandoned flows
hold their slot until their lifetime ends. The start snapshots the session cookies it carries, because
the cross-site callback cannot carry `Strict` cookies; a successful callback replaces those sessions and
any session cookies on the callback, before capacity eviction. In redirect mode `POST /v1/session/poll`
returns `404`.

Callback routing. For an external request in redirect mode whose path is exactly `/v1/session/callback`
(no encoded path), the callback guards run before the run-token check, in this order: startup (both
bootstrapping and not yet ready) returns `503` with `Retry-After: 1`; a method other than GET returns
`405` with `Allow: GET`; any `Authorization` header, including a run token, returns `400`; and more than
20 callbacks per client per minute return `429`. The callback limiter is a fixed one-minute window per
client key (the sign-in client, so `trusted_proxies` applies), bounded to 4,096 keys, separate from the
in-progress caps and not tied to the starting client. Clients behind one NAT or proxy share its budget,
and a flood of callbacks from one key can delay that key's legitimate callbacks. These early refusals
are a minimal HTML page (`text/html`, `nosniff`, a `default-src 'none'` CSP that allows only
same-origin images, `no-store`, `no-referrer`) with an escaped link back to `/` and the board's `/favicon.svg` as
its icon, so browsers make no default `/favicon.ico` request. Trusted-local callbacks, callbacks outside redirect
mode and every other route keep the JSON `503` while starting.

Callback contract. Every response is `no-store` and `no-referrer`. The callback matches exactly one
`state` and the flow's pending-cookie secret in constant time before it looks at `error` or `code`. An
unmatched callback (missing, duplicated or unknown state, wrong or missing cookie, expired, replayed or
already consumed flow) redirects `303` to `/` without issuer I/O and leaves any live flow and its cookie
untouched; a rate-limited callback likewise consumes nothing. A match removes the flow atomically, so
concurrent and replayed callbacks become unmatched, and every outcome from then on expires that flow's
cookie. Duplicate `code` or `iss`, an `iss` other than the configured issuer (RFC 9207), any `error`
(such as `login_required`) or a missing `code` is a refusal. The code is exchanged with
`grant_type=authorization_code`, `code`, the exact `redirect_uri`, `client_id=<board_client_id>` and
`code_verifier`, with no client secret, under a 10-second bound tied to the request and the server.
A missing `id_token` is refused. The ID token is checked by a board-only verifier that never
authenticates API requests: signature, `RS256`/`ES256` only, `iss`, `aud` containing the board client,
`exp`/`nbf` with the usual 60-second skew, a non-empty matching `nonce`, a non-empty `sub`, and `at_hash`
when present. Deviation from OpenID Connect Core: when `azp` is present it must be the board client ID
as a string, even with a single audience, and it is required when `aud` has several values. With
`cli_token: id_token` the identity comes from the ID token; with `access_token` it comes solely from
the access token verified as an API bearer, which must have the same `iss` and non-empty `sub` as the ID
token, and the session expires at the earlier of the two tokens. The API verifier refuses any token whose
`aud` names `board_client_id` (`ExcludeAudience`), so board ID tokens are never accepted as bearers.
Before eligibility, replacement, eviction or install, a session that has already expired (possible
within the verifier's skew) is refused. Eligibility uses the same `auth.board_sign_in` policy as device completion and session requests.
Success sets the `Strict` session cookie and redirects `303` to the start's `return_to`, validated again.
A refusal after a match never reveals the issuer's `error_description`, the code or any token: a silent
flow redirects `303` quietly to its `return_to`, and an interactive flow gets the HTML page with an
escaped link back to it. Refusals leave existing sessions intact.

Redirect pending flows live in one replica's memory. A permanent forwarding standby
(`standby.replicas: 2`) forwards `/v1/session/start` and `/v1/session/callback` to the writer, so a browser
reaches the same process and no sticky routing is needed. The sessions a completed redirect installs live in
the store and transfer across replicas, restarts and writer takeovers until the sign-in token expires when
`auth.board_durable_sessions` is on; with it off they are replica-local too, so a restart or takeover requires
signing in again.

Board UI in redirect mode. The board reads `/v1/auth/config` and treats the sign-in mode as unknown until
a read returns `200`; concurrent reads share one request, a failed read is retried by the next caller
whether or not polling is paused, and sign-out, expiry and revocation each start a read. While the mode is
unknown, Sign in stays enabled but never posts `/v1/session/start` or shows a device code: a click waits
for the config read (retrying it if the last one failed) and shows a retryable error, without posting, if
the mode is still unknown. In redirect mode Sign in posts `{"return_to": location.pathname +
location.search}`, accepts only an absolute `http(s)` `authorization_url`, calls `location.assign` in
the same tab and keeps the button disabled as "Signing in…" while the browser leaves; a `user_code`
response falls back to the device flow. Without `board_client_id` the device flow is unchanged. A
navigation the browser blocks or cancels leaves the button busy until a reload (a known limit).

Silent sign-in. With `board_auto_sign_in`, a fresh page load whose first `whoami` is `401` tries
`{"return_to", "silent": true}` at most once, only after `/v1/auth/config` reported redirect mode with
auto sign-in. A per-tab `sessionStorage` flag (`metronome.auto_sign_in`) is written before every silent
start, on Sign out, expiry and revocation, and nothing clears it. Ordinarily a tab that tried once or
lost its session never tries again, including across reloads; a new tab starts without it. A separate
permanent `metronome.auto_sign_in_signed_out` marker prevents silent attempts after explicit Sign out,
even following manual sign-in. This suppression is local to the tab: another tab sharing the cookie, hidden
when Sign out occurred, can sign in silently after a server restart. Silent starts require successful writes
and exact read-back; storage uncertainty refuses an attempt.

Restart recovery is the bounded exception. Each API Service with authentication enabled generates a fresh
random, non-secret 128-bit `instance_id`, stable across config requests and Bootstrap-to-Ready transitions.
`GET /v1/auth/config` publishes it, including with board sessions disabled. Board-session `GET /v1/whoami`
and device `POST /v1/session/poll` return the matching ID; bearer and auth-off identities omit it.
Entering a session records only its whoami ID and finite parsed `session_expires` together in
`metronome.session_instance`, in memory and sessionStorage; absent/invalid metadata invalidates any old
record and suppresses ordinary initial sign-in. Signed-in landing still makes no config request.

An active-session server `401` may consume that evidence and force a shared fresh config read. A first-load
`whoami` `401` consumes stored evidence too, so reloading before polling can recover. Recovery requires a
successful fresh config response from a read started for recovery (or another pending recovery),
never an ordinary read already in flight, browser sessions, redirect mode, auto sign-in, no explicit sign-out,
different nonempty recorded/fresh instance IDs, and recorded expiry strictly after the fresh server Date
(or client time plus known server skew if Date is unavailable). It writes and reads back ordinary suppression
and a permanent `metronome.auto_sign_in_retry:<id>` marker before posting. One retry per instance permits
successive restarts but prevents loops, including replica flapping. Missing evidence, invalid records, failed
storage or config reads refuse recovery; no cached instance ID substitutes for fresh evidence. A failed
silent start or callback leaves Sign in available without a reload loop. Historical tabs without evidence
or suppression retain the initial-attempt behavior; a recorded expired session in a discarded tab cannot
use that behavior to bypass the expiry guard.

A changed ID indicates only a process change, not the absence of revocation. Server authentication and
callback token/expiry/admission-policy checks remain authoritative: in `roles` mode an actor revoked
before an unobserved restart may trigger one attempt, but the callback refuses a session. Same-instance expiry and revocation, a local
expiry timer, `403`, non-`401`/exceptional session checks and sign-out invalidate evidence without recovery.
Later restarts/reloads cannot revive consumed evidence. Sign-in required renders immediately while the
asynchronous check runs, so there can be a brief flash before silent redirect. Manual Sign in cancels pending
recovery without aborting shared config; Sign out marks suppression and cancels recovery before its POST.
Duplicate loss notifications do not cancel a pending check. Device mode and disabled auto sign-in are
unaffected. This is neither durable sessions nor global/issuer logout. A blocked silent navigation leaves
the page paused until reload; a failed start (non-`200`, malformed body or invalid URL) and a failed quiet
callback leave Sign in available.

Durable board sessions. Instance-file-only `auth.board_durable_sessions` (default `false`, requires
`board_origin`) keeps board sessions in the event store's `board_sessions` table instead of process memory.
`auth.board_session_max_lifetime` (default `24h`; whole seconds, `1m`–`720h`; requires
`board_durable_sessions: true`) bounds a session from sign-in, and a session expires at the earlier of that
bound and the token's expiry. There is no `auth.board_scopes`. `serve` and `config check` refuse durable
sessions without a valid 32-byte standard-base64 key from exactly one of `METRONOME_BOARD_SESSION_KEY`,
`METRONOME_BOARD_SESSION_KEY_FILE` or `--secret-file METRONOME_BOARD_SESSION_KEY` (which skips the native
`_FILE` loader); `--secret-files-only` refuses only the direct variable. Raw key values, read file contents
and the file path are registered for redaction before the key is validated. Both names are reserved
`--db-env` names, captured for the exec handoff and stripped from every child environment.
Rows are keyed by the SHA-256 of the session ID and hold the actor, expiry, generation and an envelope:
version byte `1`, a fresh 12-byte random nonce and AES-256-GCM ciphertext whose additional data is the
length-prefixed version, key hash, actor, expiry (UTC nanoseconds) and generation. The v1 plaintext holds
issuer, subject, mode (`device` or `redirect`), the active mode's client ID (`board_client_id` for
redirect, `client_id` for device), token expiry and lifetime, and empty refresh fields. Every read compares
the sealed issuer, mode and active-mode client ID with the current configuration. A mismatch, an expired
row, an unknown version or an envelope that fails to open (for example after key rotation) deletes the
row, clears the cookie and returns `401`. With durable sessions off the in-memory session keeps only actor,
issuer, subject and expiry, and no refresh token is stored in either mode.
Both device poll and redirect callback refuse a token with `!now.Before(token expiry)` before computing the
session expiry, so a token inside the verifier's 60-second skew never installs a session. A token that
reaches its expiry between that check and the durable store's install gets the same refusal (`401` and a
consumed pending flow for a device poll, the expired callback page for a redirect), not `503`. Each actor keeps
at most 16 sessions and a replica or store at most 1,024, with or without durable sessions; eviction removes
the soonest expiry first, then the lowest key hash. A store error while reading a session, on sign-out or
on install returns `503` without clearing or setting the session cookie. `serve` attaches the store, key
and lifetime after it acquires the store (or the PostgreSQL writer lock, including standby takeover) and
before readiness, and deletes expired rows on each tick; with durable sessions off it clears the table at
the same point. The board treats a `503` from a session check as transient, a `503` on the first
`whoami` retries on the next poll, and a `503` from a device poll keeps polling until the code expires. A restored database backup revives its sessions until they expire or
the key is rotated. Until the board keeps refresh tokens, a durable session that survives a restart or
handover still ends at its sign-in token's expiry.

With `cli_token: id_token` a board session ends when its ID token expires, so a short-lived ID token means
a short board session. Board Sign out ends only the Metronome session, not the issuer's: a new tab can
sign in again silently while the issuer session lasts, so leave `board_auto_sign_in` off on shared
devices.
The board acts as the session actor. Me is read-only. Mine includes workstreams owned by the signed-in actor
and workstreams with a matching personal item. Item cards and personal counts match the exact item owner
or assigned runner. Bearer and anonymous modes keep the local Me filter and have no board writes. The item dialog
confirms the displayed proposal revision and predicted tier; tier overrides stay in the CLI. Session expiry
and revocation pause polling until the person signs in again, without requiring a page reload.

The board endpoint caches up to 64 normalized query variants per flow, loop-health and review-read
generation, coalescing concurrent misses for retained entries. It evicts the oldest completed entry;
when all 64 slots are in flight, additional variants build without retention/coalescing. Events always
advance validators, including when filtered bytes are unchanged. Only effective health/review-read
changes invalidate; gap expiry is pruned lazily on reads. Any loop run, including a healthy run
finding no new work, changes reported timestamps and the board's health version. A 304 requires
that no loop ran during the poll interval and no other tracked state changed. Each build captures its
exact flow sequence, tip event identity, health and review-read versions; older or incomparable builds
cannot roll back the cache generation. Conditional GET and HEAD use strong ETags scoped to the
service incarnation, reader, query and encoding; eligible readers share the same JSON. gzip is served
when accepted at positive quality (`gzip;q=0` overrides wildcard permission); encoding-specific tags
include a payload digest. A new service incarnation changes validators even at the same log position
with different health start times, notes or a restored log. Matching `If-None-Match` (weak comparison,
lists or wildcard) yields an empty 304 after authentication and query validation, including unknown
workstream checks. HEAD sends the selected representation headers without a body.
Responses vary by Accept-Encoding, Cookie when browser sessions are enabled, and Authorization when
OIDC is enabled. Authenticated deployments retain no-store; otherwise the board uses no-cache.
The visible browser board polls every five seconds with its last successfully reconciled ETag. A 304
skips event reads and preserves the board and its update timestamp; the first unchanged poll clears
any change highlights and the changes-since banner without changing Last updated, and subsequent
unchanged polls do not redraw the board. Independent clock ticks continue. The browser retains
`cache: no-store`, clears validators on sign-in/resume, and installs a new validator only after both
board and event reconciliation succeed. A 200 after service/log replacement reconciles event history.
Each successful refresh, including a 304, reloads an open proposal through its independently authorized
endpoint for the current reader. A board validator does not validate proposal details; those details may
update while the unchanged board DOM and Last updated remain intact.

The CLI and MCP inbox queries treat the owner as one literal path segment, including actor IDs that contain `/`.

Touchpoints by stage, with what the agent does while waiting and what happens with no answer:

- Backlog, Decide: the human sets the top of the ranked list and kills items. The agent keeps discovering and scoring. The queue stays as ranked.
- Plan, Answer: the human resolves open questions from /refine. The agent drafts slices for the confident parts. The item parks, freeing its Plan slot.
- Plan, Approve: the human signs off the plan and slices. The agent does nothing, since work is gated. Reminder, then escalate to the workstream owner.
- Execute, Answer: the human unblocks a runner that hit ambiguity. The run is released and the agent may claim another slice, while the flagged slice keeps its slots. The slice parks.
- Test, Verify: the human judges what automation cannot, such as UX feel. The agent runs remaining checks. The item stays red and does not advance.
- Review, Approve: tiers 2 and 3, the human approves the PR after reading ranked findings. Tier 1, the human skims ranked findings and merges, unless the owner explicitly opts into auto-merge. Tier 0, the human can veto the automated approval before the auto-merge. The fixer repairs CI, conflicts, and feedback, 3 passes max. Reminder, then reassign the reviewer.
- Review, Answer: the human takes over after the fixer hits its cap, or settles a gap between predicted and effective tier. The agent holds the PR and logs the gap. Reminder, then reassign the reviewer.
- Release, Verify: tiers 2 and 3, the human runs UAT and signs off. The agent prepares GTM drafts. The rollout does not start.
- Release, Approve: tiers 2 and 3, the human approves the rollout through a hook. Tiers 0 and 1, the human is notified and can veto, otherwise the rollout proceeds once review is approved. The agent holds at the gate. For tiers 2 and 3 the rollout does not start without approval.
- Monitor, Decide: the human chooses to roll back, fix forward, or accept. The agent gathers evidence and proposes an option. On no answer, page on-call per policy.

## 6. Risk tiers and approvals

Scrutiny follows risk. Four tiers. The tier defaults below describe the design. Current unset merge
settings retain manual `AskMerge` behavior at every tier, including tier 0.

Per-workstream merge policy (also accepted under `workstream_defaults.merge`):

- `auto_tiers`: sorted unique integers in 0..3, default `[]`. Every tier, including tier 3, requires
  explicit opt-in. Delegation applies only when `Item.PlanConfirmedTier` is true. Human plan approval
  and `plan_gate` automatic approval both confirm the tier; send-back clears confirmation and adoption
  leaves it false. `human_from_tier: 2` can therefore compose with `auto_tiers: [0, 1]`.
- `approvers`: default `[]`, GitHub logins trimmed, lowercased, terminal `[bot]` removed, sorted and
  deduplicated. Startup, config check, defaults canonicalization and runtime updates validate login
  syntax locally: after bot-suffix removal, 1–39 characters consisting of ASCII letters, digits and
  single hyphens between alphanumeric groups. Leading, trailing and consecutive hyphens are refused.
  There is no account-existence lookup. A valid misspelling never matches an approval.
- `auto_merge_delay`: default `10m0s`, a positive whole-second Go duration from `1s` through `168h`,
  stored canonically. This is separate from `merge.hold_timeout` (default `4h0m0s`), which bounds
  land-older-first conflict holds.

Each key inherits independently; an explicit empty list pins empty over inherited defaults. Workstream
owners and instance operators can set these keys through `workstream set` or
`POST /v1/workstreams/{name}/merge`; run tokens cannot. `--inherit merge.auto_tiers,merge.approvers`
clears just those overrides.

Approval evidence records `PR.ApprovedKind` and `ApprovedBy`. A `human` is a GitHub User passing
`CanApprove`, with repository write, maintain or admin access verified by `GH.CanWrite`. A `delegate`
is a configured `merge.approvers` identity on a plan-confirmed tier in `auto_tiers`; this exception
can override `CanApprove` for approval eligibility, including identities also in `review.trusted_bots`
or `review.required_ai_reviewers` (including their `review.ai_reviewer_aliases` logins). Their rework trust and
required-review gates remain intact.
Before recording a delegate approval or raising its merge ask, the poller requires complete current-head
required AI reviews and no unresolved threads opened by those reviewers. Missing, stale or unread
evidence cannot satisfy that gate. This additional delegate gate does not change legacy manual approvals.
Both kinds must match the slice's named approvers when set. Non-delegate bots and Users without
verified permission retain an empty, unverified kind for compatibility with the manual workflow.
On non-auto or unconfirmed tiers a listed identity can approve only as a verified write-access User
passing `CanApprove`. With both policy lists unset, polling makes no additional permission calls
and preserves today's manual approval and merge asks. Old approval events replay as unverified.

For poller approval recording and merge readiness, the PR snapshot must also report a known GitHub
review decision: `APPROVED` or an explicitly empty string in `gh pr list/view`.
A null or omitted PR snapshot decision is unknown and cannot authorize approval, a hold or a PUT.
Complete GraphQL activity pages must explicitly include `reviewDecision`: null and an empty string
represent no required reviews and can agree with an explicitly empty snapshot string. Activity evidence
cannot repair a null or omitted snapshot decision. Omission, incomplete pages, or disagreement between
the snapshot and any same-head activity/review page fail closed. This applies to live approval
verification, auto-merge holds, veto overrides, same-head recovery and merge readiness as well.
Delegate eligibility does not replace the GitHub decision requirement: delegate auto-merge approvals
do not reach approved where repository rules require reviews the delegate does not satisfy.
Required AI reviewers and fallback approvers remain additional workstream conditions, never substitutes.

For known `REVIEW_REQUIRED` or `CHANGES_REQUESTED`, an in-review PR records sorted, deduplicated
Metronome-eligible current-head approvers in `PR.Approvals`, with `PR.ReviewDecision`, through
`pr_approvals_recorded` only when evidence changes. These are eligible approvers, not every raw
GitHub approval. Dismissals remove evidence; an initially empty set creates no extra event.
Partial recording is independent of non-actionable change requests and does not suppress human-review
asks. With required AI reviewers configured, known `REVIEW_REQUIRED` or `CHANGES_REQUESTED` can
explain GitHub's `BLOCKED` state for human-review readiness: a non-actionable change request still
permits an ask when all other readiness gates pass. This does not relax approval or merge gates.
Actionable requests still queue rework and clear partial evidence; head changes clear it too.
Legacy direct `metronome github approved` reports omitting `--review-decision` remain compatible,
but the next poll can withdraw them. A supplied nonempty decision other than `APPROVED` is refused.

`merge.auto_tiers` with empty `merge.approvers` still requires a write-access human approval and only
skips the merge click after the veto hold. All existing gates remain: green checks,
complete settled reviews, no blocking findings, every PR of the item approved (except siblings excused by
`merge.land_before_dependents`), and GitHub branch rules.
One eligible approval suffices on an opted-in tier, including tier 3; repositories needing more enforce
that count in GitHub rules. Eligible single-repository items enter an event-sourced `auto_merge_hold` after ordinary readiness passes.
Structural eligibility for the entire unmerged sibling set is checked before any GitHub read.
Unknown approval evidence at hold start or veto override returns a retryable error without events;
a definite denial falls back to manual merge or refuses the override. A missing approval verifier is
unavailable evidence and must retry.
On a veto override, a live lookup outage remains retryable even when caller-supplied approval
metadata cannot establish eligibility; it cannot turn unknown GitHub evidence into a denial.
Every unmerged sibling must have recorded green checks, including while an approved head awaits a rerun;
preserved approval alone cannot restart a cancelled hold.
The tracker re-reads the latest current-head GitHub approval for every eligible sibling, including its
actual author, account type from `__typename`, APPROVED state, head SHA and repository permission.
Caller-supplied approval fields alone cannot start a hold. Unverified kinds, adoption, a standing veto,
and missing current-head required AI reviews block a hold even when the approving identity is human.
Manual fallback on this head and items with unmerged PRs in multiple repositories stay manual. The hold releases Execute and Review capacity, has no ask timeout, and expires after
`auto_merge_delay`. Cancellation and expiry restore the slice's pre-hold Review reservation,
never Execute. Releasing items and siblings without a pre-hold Review reservation do not reclaim Review.
Replay preserves this reservation, including for earlier hold events.
If another slice claimed the freed capacity, Review usage can exceed its limit; existing holders stay
held and further allocations wait for capacity. Cancelled holds advance a generation so the same head
can enter a fresh hold.
Checks failures, head/PR changes, rework, sibling withdrawal, appended unapproved siblings, slice drop/park,
merge and review or eligibility-changing merge settings cancel unattempted holds.
DropPlan applies only to items still in planning and cannot encounter an active auto-merge hold.
Polling continues to evaluate trusted current-head change requests after approval. With complete review
evidence and request-changes rework enabled, a qualifying request withdraws approval, queues rework with
its feedback and cancels every auto-merge hold of the item, including sibling holds.
Dropping a slice cancels its item's unattempted holds; surviving slices re-evaluate readiness without
the dropped sibling.
An in-flight attempt on any sibling blocks the drop until its result or recovery ends the attempt.
On opted-in confirmed tiers, ready polling reconsiders an existing manual merge ask against fresh
live approval evidence after structural rejection checks. It can become a hold when missing sibling
reviews arrive or the last unmerged foreign-repository sibling merges. An active hold keeps its original deadline; a head pinned to manual
merge by expiry or human veto override remains manual.
When a ready poll receives a clean no-event denial, unchanged inputs delay further live approval
checks with exponential backoff from one minute to one hour. Changed PR, review, policy, ask or
sibling observations permit immediate reconsideration; periodic retries recover permission grants.
Review readiness checks continue, unready states withdraw the manual ask, and verifier errors retry.

Same-head green recovery re-evaluates a kept approval against current policy. A kept human approval
requires a fresh matching current-head APPROVED GitHub review by a User with current write access.
A complete read denying eligibility returns the slice to review without restoring approval.
Unavailable or incomplete GitHub reads return a retryable error without recording events or consuming
the kept approval; a retry verifies it again. An unconfigured verifier also returns a retryable error.
Verification runs outside the writer lock and is fenced against changed PR, rework and policy state.
Uncarried review commands retain precedence over restoring approval. A known unsatisfied GitHub
review decision returns both kept human and delegate approvals to review after recording green
checks and rework completion, without restoring approval or taking Release; unknown decisions retry.

The active item owner, recorded item/slice approver, workstream owner or operator can veto with a required reason
through `POST /v1/slices/{id}/auto-merge/veto`; run tokens are refused. Veto revokes approval and queues
rework on the recorded PR branch with the reason in the execution brief. The veto survives new heads.
In sign-in mode named approvers must currently contribute to the workstream. A pending amend nomination
grants no veto, clear or manual release-done authority; those use the recorded item approver.
Only the same authorized roles using `/auto-merge/veto/clear`, or a live verified write-access human
GitHub approval, clear it. Recording the PR merge also clears the veto in the same event batch.
Archived workstreams refuse explicit clear. Fresh explicit clear requests on merged slices return
`409 Conflict`, even though merge already cleared the veto, without recording events.
Explicit clear does not restore approval. Human override requires manual
merge on that head, even if the auto tier policy is still enabled. Unsettled review threads do not prevent
a verified human from clearing the veto through approval; they still block merge readiness. Delegates
are skipped while vetoed.

The board shows the countdown and approval provenance. Signed-in item owners, item/slice approvers
and workstream owners see a Veto reason action on active holds. Veto reasons accompany the real next
step without hiding review, merge or claim work; merged slices show no active veto or hold. Hold asks cannot
be answered, including by proposals or MCP. Anonymous board views remain read-only. Slack hold notices
point to the board and CLI veto command. At expiry the poller re-reads every unmerged sibling's
PR state, current-head required checks, mergeability, complete settled review activity and pinned
approval evidence. A real current-head APPROVED review must match the author and `__typename`;
human write permission is read live without the round cache. Missing, dismissed or ineligible
approvals, vetoes and changed heads prevent a merge write. Missing or dismissed counted reviews on
any unmerged sibling cancel readiness in the expiry round without raising a ready merge ask.
Once an item has entered a hold on an opted-in confirmed tier, later polls must keep its manual
merge asks withdrawn while any unmerged sibling lacks its counted current-head approval or required
AI review, even after every hold has ended. The same live readiness check applies to manual recovery
on an attempted head after settings changes. Complete live review evidence is checked again before
reopening an ask or restarting a hold; a recorded approval alone cannot reopen it. Restored evidence
may restart an unattempted hold with a fresh delay, while an attempted head stays pinned to manual
recovery. Permission loss or permission-read errors still permit manual recovery when the review
readiness gates pass; they never grant another automatic PUT.
A non-rate-limit HTTP 403 reading branch rules, classic protection or repository merge methods is
a deterministic preview refusal. Restoring access on the same head does not resume automation.
Deterministic refusals and approval permission errors end the hold through
`/v1/github/auto-merge-hold-expire` with a manual head pin;
generic transient read failures leave an unattempted hold retryable. Unready work cannot acquire a
ready merge ask. Manual fallback survives the same PR/head and resets only on a real identity/head change.

`POST /v1/github/auto-merge-start` atomically fences the hold ask, generation, head, tracker-clock
expiry and current eligibility, after fresh live approval verification for every unmerged sibling.
An `auto_merge_attempted` event persists a nonce AttemptID and manual head pin before any PUT.
Only a non-duplicate response containing that exact attempt authorizes a single SHA-pinned merge PUT.
The poller refreshes tracker state and repeats all live gates immediately before PUT. Each pass
requires the PR snapshot and complete activity read to agree on the GitHub review decision, for
every unmerged sibling. `REVIEW_REQUIRED` and `CHANGES_REQUESTED` withdraw merge readiness even
when the pinned individual review still says APPROVED. An omitted or null snapshot decision,
omitted activity decision or conflicting reads cannot authorize an attempt or PUT. Explicit empty
and `APPROVED` decisions still require all other gates. Incomplete reads before attempt authorization
leave the hold retryable; a failed re-check after authorization finalizes the attempt without a PUT.
Concurrent pollers, lost responses and crashes cannot obtain a second write authorization on that head.
During an attempt veto, same-head rework and dropping any slice of the item conflict; drop conflicts
name the blocking slice and AttemptID. Cancellation and settings changes preserve the attempt.
New heads invalidate callbacks. `/v1/github/auto-merge-result` accepts only matching attempt, PR and head. Both routes refuse run tokens. Success records `auto_merge_succeeded` and normal merge
bookkeeping. Non-rate-limit HTTP 403/405/409/422 fail deterministically to manual recovery;
timeouts, transport errors, rate limits and 5xx record `auto_merge_unknown`, never another PUT.
A crash before PUT sacrifices automatic progress. After five minutes from the tracker-recorded
attempt start, a later poll finalizes an orphaned attempt as unknown without a PUT.
The tracker clock enforces the recovery bound. This clears the hold, reconciles removed
delegates and opens a manual ask when ready; inspect GitHub before merging manually.

Automatic merge events carry an immutable `auto_merge` record: approving identity and kind, tier,
effective policy and verified sibling evidence. Later status/settings changes cannot erase it.
Observed merges on an attempted head recover this provenance after an unknown result or lost callback.
Manual merges retain `approved_kind`/`approved_by` on the PR without invented automatic provenance.
Removed delegates are reconciled after failed/unknown attempt finalization. GitHub branch rules and
the SHA precondition remain the final enforcement; reads and PUT cannot be atomic across services.
Runner credentials must not approve PRs; GitHub also blocks PR author self-approval.

The human-confirmed MCP `merge_pr` uses complete live review evidence rather than recorded approval kind.
It accepts a configured eligible delegate when GitHub requires zero human approvals, respecting the
slice's named approvers. Unlisted bots cannot supply this approval. Required human counts come from
live people counts and cannot be replaced by delegates. Effective delegates are pinned in confirmation;
removing a delegate or its auto tier requires fresh consent and prevents the merge write.

- Tier 0 Routine: docs, copy, dependency patches, flagged-off code. Evidence: green tests, no findings. Automated approval, then a short hold (Default 10m), then auto-merge where the policy allows, once every PR of the item is approved. The human is notified. A veto before merge revokes the approval. A veto after merge opens a revert item in the expedite lane, because an approval cannot be revoked once the change has merged.
- Tier 1 Standard: a contained feature or fix behind a flag. Evidence: green tests, confidence report, no blocking findings. Automated approval in active mode. Auto-merge is off by default at this tier. The human skims ranked findings and merges.
- Tier 2 Sensitive: shared services, schema changes, user-facing behavior. Evidence: full evidence plus UAT. The reviewer runs in shadow mode. One named approver reads the diff and approves.
- Tier 3 Critical: auth, payments, data migrations, public API. Evidence: full evidence, UAT, and a rollback rehearsal. Always-human guards. Two approvers, one a domain owner, with a staged rollout.

How a tier is set:

- Predicted at plan time by /refine from blast radius, reversibility, and data or security surface. The highest signal wins. A human confirms it at plan approval.
- The repo's approver computes the effective tier from the repo's rules during review and reports it with its verdict. It is computed again for every new head SHA and can only rise. The predicted tier is kept for comparison and logging only. A gap is logged and fed back to /refine.
- If the effective tier is higher than predicted, or a finding is blocking, a human is pulled in. Tiers never drop mid-flight.
- Earned trust (Default): a change type moves down a tier after a run of clean releases, for example 20 with no rollback and no escaped defects. A human grants the move and it is written down.
- Lost trust: an incident traced to an auto-advanced change moves that change type up a tier immediately and goes into the backlog as a learning item.
- Human audit sampling (Default, not yet built): a share of changes approved without a human read is
  routed to a person for a read after the fact, and the result is recorded. Defaults: 20% of tier 0 and 10% of
  tier 1 automatic approvals, and 10% of plans approved by the plan gate. Tiers 2 and 3 always have a human
  approver. A failed audit counts as a release with an escaped defect for earned trust of that change type.
  Rates are per workstream and are never set to zero by default.
  Selection is deterministic: hash the item or PR ID with a per-workstream secret salt and compare the
  result with the rate, so a retry or replayed event gives the same answer and the choice can be recomputed.
  The salt is never in runner-visible context. The first 5 changes of a new change type are always audited. A
  failed audit doubles that change type's rate, up to 100%, until 5 consecutive audits are clean.

## 7. Review: one contract, swappable reviewers

`merge.approvers` is an owner-authored deterministic delegation rule, consistent with “rules decide
approvals”. Prefer rules-gated approvers that enforce repository policy; advisory AI reviewers alone
should not be granted approval authority. Explicit auto-tier policy overrides the tier defaults below.

Reviewer contract inputs: pr_ref (repo, PR number, head SHA), plan_ref (approved plan and acceptance criteria), and predicted_tier (logging only). An adapter may start a review or observe one the approver ran on its own GitHub events; either way the result is for that exact head SHA.

Outputs: verdict (approve, comment, changes_needed, or human_review), effective_tier (from the repo's rules, as the approver applied them), mode (shadow or active, as the repo's rules set it), findings (ranked by severity, each with file, line, and category), evidence_url (link to the audit record or dossier), and complete (false if any reviewer failed or the diff was truncated). If complete is false, the verdict becomes human_review. changes_needed triggers the fixer. comment means not approved: the PR goes to a human per its tier. An adapter reports the approver's tier and mode and never computes its own; an approver that cannot report a tier is advisory only.

Rules:

- The AI produces findings and deterministic rules owned by each repo decide. The AI cannot assert approval.
- Only one adapter per repo may approve. Others run in shadow and only comment.
- A crashed, partial, or truncated review is never treated as clean.
- A repo with no rules file gets the platform baseline guards and a default policy in shadow mode. It never auto-approves until the repo adds its own rules and switches to active.
- The fixer agent runs on changes_needed, makes up to 3 passes (Default), and the PR keeps its Review slot meanwhile. After the cap, a human is flagged.

Adapters (roles):

- Rules-gated approver: default approver. Rules decide, the AI only supplies findings, audit is replayable, and it is model-agnostic. Needs a per-repo rules file and a shadow soak.
- Hosted AI code review: advisory reviewer. Low setup, adjustable depth. Check how its findings map to your categories.
- Policy-file approver: candidate approver, shadow first. Approval policy kept in the repo. Check advisory-only mode, tier output, and data-retention fit (Unverified).
- Fixer agent: repairs, not a reviewer. Handles failing CI, conflicts, and review feedback. Check the iteration cap and slot accounting.
- Human only: fallback, used for tiers 2 and 3.
- Any other reviewer: advisory first. It can plug in once it passes a shadow bake-off against the current approver.

Tier to policy mapping (Default, a draft, written for a rules-gated approver with allow rules, guards and an AI review panel):

- Tier 0: docs-only and similar allow rules, AI review skipped, auto-merge allowed per policy, human notified and can veto.
- Tier 1: standard guards plus an allow rule on clean AI findings in active mode, no auto-merge, a human merges after skimming ranked findings.
- Tier 2: guards on paths such as schemas and shared services, or the AI-findings allow rule in shadow, no auto-merge, one named approver.
- Tier 3: always-human guards on payments, auth, migrations, and public API, AI review runs as advisory, no auto-merge, two approvers.

## 8. Runners: local and cloud

Both models run at the same time through one claim protocol.

- Cloud runners are dispatched work when the orchestrator claims a free slot on their behalf. Local runners pull work from the engineer's own agent tool.
- Claim protocol calls: claim (checks the stage WIP limit, grants a lease with a runner id, takes a slot), get_context (returns the context bundle), heartbeat (renews the lease and records progress), flag (sets needs-human with an ask type and question, the slot is kept), submit (links the branch or PR and evidence, moves the item toward Test), release (ends the run on abandon; the slice's slots are freed only when it parks).
- Execution claims skip held slices. An explicit slice claim conflicts and names the open holds and their
  owners. `no_work` lists held slices as `I1.2 held: F4 waiting on pat`.
- Keeping the tracker current: state comes from runner reports (proposals only), from git and GitHub events (a branch name or a Work-Item commit trailer ties a PR to an item, and PR opened, CI results, and review events move the item), and from leases and timers (a missed heartbeat expires the lease and the slice becomes stalled, as defined in section 4).
- Events are idempotent. A PR with no item is adopted by attaching or creating an item, flagged as untracked, and never rejected.
- Gates rely on verified evidence such as CI and the repo's reviewer, never on a runner saying tests passed.
- Local and cloud runs count against the same Execute limit. Each person's local runners are also held to the local runner cap.
- After a runner exits, `run` treats a submit conflict as a successful already-closed outcome only after
  reading a closed run. An open run or an unavailable state read makes the wrapper fail and prevents PR
  opening. A refused submit leaves the active claim open; renewal has stopped, so the caller must correct
  the submission or explicitly drop it before the lease deadline, or let it expire.
- Hosted remote Execute, Plan, and Release dispatchers can record a task and its private status command when
  submit opts in with the JSON boolean `"resumable":true`. On restart,
  a matching dispatcher of the same stage adopts open live leases before claiming, without resubmitting work or
  issuing a new run token. A resumed planning result is proposed on the original run with claimant provenance,
  without automatic approval or an extra plan revision. A resumed release result uses the original run and
  claimant provenance; a sign-off owner must be distinct from the claimant and reporter. The host status
  command has no run token and cannot ask on the run; the remote agent can still ask with the original token.
  A superseded run cannot record a late result,
  and counts as a dispatcher failure if already adopted. Unmatched runs expire normally. Removing
  a stored dispatcher releases its recorded runs in the tracker transaction and names the remote task in each
  close note; it does not cancel the task.
  A task reference that prevents recording because it contains a credential or run directory is omitted
  from wrapper diagnostics.
- Stored dispatcher tuning changes only concurrency, idle, max_idle, max_failures, poll, every and a
  loosening of assigned from true to false, which only widens what the dispatcher may claim; the next claim
  includes unassigned items. `workstream_dispatcher_tuned` advances ConfigRevision while preserving the running Revision, runs and
  leases. Loop health every_seconds updates immediately. Limits and intervals apply to subsequent claims;
  existing polling and renewal intervals stay intact. Raising concurrency wakes the claimer; lowering it
  drains toward the limit without closing runs. Changed settings restart a stopped loop after held runs drain.
- Command, params, runner, stage, remote, tightening assigned from false to true, open_pr, pr_base, draft,
  skill, sandboxed and changes to the resolved immutable skill pin require a restart, including when they are
  combined with a tuning change in the same set. Local
  definitions apply immediately. A remote definition with any open attributed run instead records
  `workstream_dispatcher_update_pending` containing desired Spec and sorted AffectedRuns, keeping the active
  Revision. Partial sets patch Pending.Spec; scheduling changes during a drain remain desired settings
  until promotion or reversion applies them, without tuning the active definition. Pending fences all new
  claims from that dispatcher under the tracker lock, allowing only matching live-lease replays. After every
  affected tracker run closes, a separate system-authored `workstream_dispatcher_set` promotes the latest
  specification. Tick retries promotion after interruption. Reverting restart fields to active values clears
  pending; remove retains immediate release semantics; pause/resume is independent. Previously committed
  verification holds survive these operations.
- The pending update durably records its validated desired skill pin alongside Spec. Active runs retain
  the active pin while draining; promotion uses the recorded desired pin even if the registry changes or
  removes it. Skill collection retains both active and pending pins. Unknown skills and incompatible
  sandbox policy are rejected before the update is recorded.
- Tracker closure is distinct from platform termination. Only the matching in-process hosted dispatcher
  can assert `remote_terminated: true` on release, submit, propose or release-report of its attributed run.
  Terminal platform status or failure before submit starts establishes termination/no launch; a started
  submit's exit does not. Platform-confirmed succeeded completions retain their submit/propose/report
  reasons and require no termination-verification hold. Planning and release wrappers may also carry the
  matching held run token to preserve proposal provenance; external run tokens, unaffiliated callers and
  mismatched dispatcher identities/revisions cannot supply termination evidence. `submit` and `release`
  confirmation remain refused under a run grant. Unconfirmed submit/propose/report/flag completions still
  require verification during pending: tracker completion alone does not prove the remote task stopped.
  Permanently terminal tracker closures (slice drop; supersession with the matching PR merge, plan/item
  drop or release completion) need no new termination hold because the work cannot be claimed again,
  and preserve recorded task warnings.
  Every non-terminal unconfirmed release, expiry or supersession in Pending.AffectedRuns atomically raises
  AskVerify with UnconfirmedRemote metadata on the slice or item. All claimants wait for human verification.
  Only the ask owner, current item owner with an active workstream role when sign-in is enabled,
  an owner of that workstream or an instance operator may resolve
  the hold after checking or stopping the platform task; being signed in alone grants no resolution right.
  Run tokens, generic ask cleanup and timer parking cannot resolve these holds. Ordinary ask permissions
  and closure behavior outside pending are unchanged.
- Pending survives service restart. Recorded resumable live leases adopt the active definition and poll
  without resubmitting; non-resumable and mid-submit runs release unconfirmed on shutdown or expire after a
  crash, installing durable verification holds during pending even without a recorded task reference.
  Scoped-token recovery also requires recorded dispatch token protection; missing protection refuses
  adoption and leaves the run for lease expiry. Mint or fingerprint persistence failures withhold tokens
  from status invocations. Five resulting status errors release unconfirmed, preserving the pending
  verification hold requirement. These failures never cause resubmission.
- A registered dispatch command may declare an optional `cancel` argv, rejected for intake or with an empty
  executable, validated with the registry, returned on resolution and redacted in loop logs and health.
  When a set records `workstream_dispatcher_update_pending` on a remote stored dispatcher whose active
  command declares cancel, the service runs it once per open held run with a known task reference
  (recorded, or in memory for non-resumable runs), in parallel under the service loop context: direct exec
  without a shell, null stdin, its own process group, a one-minute timeout with SIGTERM and a 5s wait delay,
  and the sanitized runner environment with the active definition's `METRONOME_PARAM_*` and `METRONOME_TASK`
  but never `METRONOME_RUN_TOKEN`. Attempts are deduplicated per (workstream, name, staging sequence), so
  idempotent retries never cancel twice; a later staging retries only failed attempts.
- The set handler commits the pending update, then waits at most one 10s budget for cancellation. Exit 0
  confirms a cancellation: `CompleteDispatcherCancel` records it with `workstream_dispatcher_cancel_recorded`,
  closes the run as released with `remote_terminated: true` and a note naming the task, and promotes with
  `workstream_dispatcher_set` once no held run is open. If every held run is cancelled within the budget the
  outcome is `cancelled` with affected_runs and cancelled_runs. Otherwise (no cancel, no canceller, an
  unknown task reference, a failed cancel or an expired budget) it is `pending` with affected_runs,
  cancelled_runs and pending_runs, while background attempts continue and record their final results in
  Pending.Cancellations (status and dispatcher views) and run close notes. Runs closed by a cancellation are
  neutral for max_failures. Uncancelled runs stay open and polling. A task reference that arrives while
  pending triggers cancellation, and after restart reconciliation resumes it for adopted resumable runs.
  Removing a dispatcher still never cancels tasks.
- Dispatcher set returns Result.Dispatcher with outcome unchanged, applied_in_place, applied, pending or
  cancelled, affected_runs, cancelled_runs and pending_runs. For in-place tuning, affected_runs lists the sorted open attributed runs
  retained at the update; pending_runs is empty because tuning needs no drain. An idempotent replay returns
  the original run lists. Text/JSON CLI output names those runs; status exposes pending_update and
  dispatcher views expose pending. These event additions are forward-only: rollback requires restoring a
  pre-upgrade backup before opening the log with an older reader.
- Owners and operators can pause a hosted dispatcher by workstream and name without stopping or preventing
  adoption of its runs. Pause persists across restarts. The claim fence permits only replays of matching
  claims with live leases; manual `metronome run` is not fenced. A dispatcher is drained only when paused
  and no attributed run of any revision is open with a live lease. Older binaries cannot replay
  `workstream_dispatcher_paused` or `workstream_dispatcher_resumed`; rollback requires restoring a pre-upgrade backup.
- Supervised dispatch exposes a bounded, whole-line-redacted failure diagnostic in loop health, not command
  stderr in the event log. Diagnostics do not delay lease handling. Loop health follows board read access.
- A runner profile runs one dispatcher per configured stage. It checks named workstreams against one startup
  snapshot and reports stage self-stops and a final exit summary. By default peers continue after a self-stop;
  with `on_stage_stop: "exit"`, peers stop admitting claims and drain without killing their runs.

Local vs cloud:

- Start: cloud is dispatched by the orchestrator. Local is pulled by the engineer's agent.
- Best for: cloud suits long, parallel, well-specified slices. Local suits private networks, local secrets, and exploratory work.
- Liveness: the platform tracks cloud jobs. Local relies on heartbeats and is lost when the laptop sleeps.
- Evidence trust: cloud runs in a controlled environment. Local evidence is a claim until CI confirms it.

Local runner closure (2026-12-05): a heartbeat conflict identifying the held run as `superseded`, `slice_dropped`,
`released` or `lease_expired` stops its command once: SIGTERM followed by SIGKILL after 30 seconds if needed, with
no new CLI flag. Standalone `run` keeps the shared terminal process group and signals only the child PID;
orphaned descendants can survive. `dispatch` owns a separate group and escalates against surviving group
members even after leader exit. Local inherited-output draining is bounded to five seconds after teardown,
including escaped descendants. For an unstopped command, forced draining warns that inherited output
pipes were closed and may truncate late output; it does not fail the run. Genuine output errors still fail.
Leader exit is observed separately from output EOF, including before reaping; a nonzero exit observed
before signalling cannot be reclassified by a queued stop notification. After a delivered server stop,
no submit, drop, proposal, release report or PR creation follows, even with an existing artifact.
Command-initiated (`submitted`, `flagged`, `proposed`, `reported`) and unknown close reasons stop renewal
without stopping the child. Other heartbeat errors retain retries. Remote submit, polling, recovery and
failure accounting are unchanged.

Dispatch reuses a server-stopped local slot after bounded teardown without a post-exit run GET. A local
`superseded` or `slice_dropped` stop logs `run RN closed by the server (REASON); stopped its command`
(with the actual reason) and is neutral:
it neither increments nor resets consecutive failures, adds no failure backoff and introduces no drain
failure. An unstopped zero child exit with an independently confirmed rejected `superseded` or `slice_dropped` close is also
neutral, including execute conflict and planning/release run-token 401; its log omits the stopped suffix.
This excludes dispatch cancellation and ordinary wrapper-credential refusals and requires no unrelated
artifact, output, flush, wrapper or run-read error. Nonzero exits before stop delivery remain failures;
a nonzero cleanup exit after delivery does not defeat neutrality. Released and lease-expired stops remain
failures. Service shutdown, caller cancellation, dispatch drain and stored
dispatcher changes alone retain SIGTERM-only behavior, without force-killing. An independently observed
qualifying server closure still starts the server-stop deadline. See docs/runners.md for the full contract.

Older runners that do not recognize `slice_dropped` may continue the local command and count the closure
as failure. The tracker still closes the run and refuses late mutations. Back up and upgrade replay-capable
standby readers and runner/dispatcher binaries first, then upgrade the active service **last**. There is no
switch: the default active service accepts authorized drops immediately on startup.
Remote `slice_dropped` runs report the uncollected task and count toward dispatch `--max-failures`;
stopping polling does not cancel the platform task.
The live execution brief includes `slice.status`. Before opening a submitted PR, the wrapper refreshes
that brief and refuses a dropped slice before GitHub lookup or creation. This covers drops between submit
and the live read; remote PR creation cannot be atomic with a later tracker drop.

### Dispatcher task links

Workstream owners and instance operators can add or set dispatcher templates; run tokens and
non-owners cannot. An empty string clears the template, while an omitted patch field preserves it.

Template-only changes emit an audited `workstream_dispatcher_set` while preserving both execution
revision and scheduling config revision. They update live links without restarting active or stopped
loops. During a pending update, a template-only patch updates the active and desired template without
clearing the pending execution change or its claim fence; promotion preserves the latest template.
Mixed scheduling and template edits follow scheduling rules; mixed execution and template edits keep
the desired template in the pending specification.

Dispatchers accept an optional `link_template`, for example
`https://runner.example.com/tasks/{task}?run={run}`. It is allowed with or without remote mode;
a link requires a recorded remote task. Templates support `{task}`, `{run}` and `{slice}` only
in the path or query, never in the scheme, host or port. HTTPS is required except for loopback
HTTP (localhost or a loopback IP). Userinfo, fragments (even a trailing `#`), raw whitespace,
invalid UTF-8 (including raw bytes in instance files), control characters, malformed or unknown
placeholders and unsafe static paths are refused.
Static paths cannot contain traversal segments, encoded slashes or percent signs, double slashes,
backslashes, question marks, hashes or semicolons.

Stored non-empty templates are limited to 2048 bytes and screened before saving for run tokens,
credential redaction, the configured identity checker and temporary run directory paths. Unsafe or
oversized writes are refused as invalid input without exposing the value.

Placeholder values use path escaping in the path and query percent-encoding in the query, including
`&`, `=`, `+`, `/`, `?`, `#` and `%`, with spaces encoded as `%20`. Values cannot change the host
or introduce query parameters. Missing tasks or templates omit the link; `{slice}` also omits it
for item-scoped plan and release runs. Links containing run tokens, redacted secrets or temporary
run directory paths are omitted, including credentials assembled during expansion. The private
status command is never used in a link. The supervised dispatcher also declines resumable recording
if task references or status arguments contain a `metronome-run-` path under the native temporary
directory or `/tmp`, even when it differs from the current run directory. It continues polling
without recording the task and hides unsafe task references in diagnostics.
A link is also omitted if any expanded path segment decodes once to `.` or `..`, including encoded
dots assembled with placeholder values.

`GET /v1/board` returns output-only `remote_url` on open runs in `runs`, `plan_runs` and
`release_runs`. Ordinary `GET /v1/runs/{id}` responses and remote task event schemas are unchanged.
Anyone allowed to read the board, including anonymous readers when `anonymous_reads` is enabled,
can see the destination link. The destination must enforce its own access control; templates and
task references must contain no credentials.

Template-only stored dispatcher updates emit `workstream_dispatcher_set` for audit while keeping
the execution Revision across replay. They do not release recorded runs or restart active or stopped
dispatchers, and board links change immediately. Execution field changes follow the local restart or
remote pending-drain rules above. File template edits take effect on service restart.

## 9. Context bundle and resolution

Every runner receives the same bundle from one resolver, wherever work starts. The resolver is a context service, reached over MCP.

Bundle layers (kind, resolver rank in parentheses):

- Work item: id, title, intent, optional details (at most 4000 runes), owner, predicted tier. Authored, context only. Source: tracker.
- Review feedback: page one stores up to 100 entries at 8 KiB of text each; page two stores up to 100 more
  at 1,000 runes each, including the truncation suffix. The rework event stores both pages and counts the
  remainder. When there is unstored feedback, brief pages 3 and up read it live from GitHub using claim-time
  eligibility, review settings persisted at claim, and the rework-time cutoff. Legacy claims without settings
  retain the fallback to replay-time settings, including inherited defaults. Activity and permissions remain live.
  Unresolved threads can predate the PR's first observation;
  live conversation comments and review bodies cannot. Submit verifies replies to live entries with
  a fresh GitHub read and records only the entry metadata needed to post them. Unknown-ID errors display at most
  20 quoted IDs, each at most 100 bytes including escapes, and the count of further unknown IDs.
- Plan and slice: approved plan, this slice's scope, acceptance criteria, out of scope. Authored (rank 3). Owned by the plan approver.
- Repo guidance: AGENTS.md, repo skills, conventions files, code owners. Authored (rank 2). Read at the default branch tip. Owned by the repo team.
- Related work: dependency map, linked PRs, prior decisions, past review findings. Generated (rank 5).
- Constraints: allowed and protected paths, tool permissions, secrets policy, budget. Authored (rank 1). Set by the policy for the item's tier.
- Protocol: how to heartbeat, flag, and submit, plus branch name and commit trailer convention. Authored (rank 1). Owned by the platform.
- Handoff notes: progress, decisions, and open questions from earlier runs. Generated (rank 5). If a runner writes none, the tracker generates a baseline from git and CI events.
- Personal preferences: the engineer's own style and tool settings. Authored (rank 4).

Authored vs generated:

- Authored docs say what must be true, are written by people or approved agent output, and win conflicts. Examples: AGENTS.md, conventions files, the approved plan, acceptance criteria, rules and policy files.
- Generated docs say what appears to be true, are written by agents or tooling, always carry source commit and age, and lose conflicts. Examples: repo maps, dependency maps, architecture summaries, handoff notes, code summaries. Best used for orientation and filling gaps.

Precedence, highest first: tier constraints and policy, authored repo guidance, approved plan and slice, personal preferences, generated docs.

Conflict handling:

- Generated vs authored: the authored doc wins silently, a stale-doc finding is logged, and regenerating the doc becomes a backlog item.
- Authored vs authored: higher precedence wins and the runner is told which source it followed. A conflict between plan and repo guidance sets needs-human with an Answer ask.
- Local and cloud runners call the same resolver. Only layer 4, personal preferences, may differ between them, and the bundle hash records it.

Assembly rules:

- Small layers are inline. Large ones are references fetched on demand within a size budget (Open). Repo guidance is read at the default branch tip.
- Every reference is pinned by commit SHA or content hash at claim time. Each claim stores a bundle hash that includes the pins, so any result can be traced and replayed with the same bytes.
- Secrets never enter the bundle. Text from tickets, comments, and web pages is fenced as untrusted and cannot change constraints.

**Child-token scope.** With a GitHub App, intake, manager and publisher children get a read-only token
scoped to the installation's granted permissions in the read set. Read-only minting fails closed. Commands
can opt into the full installation grant with `github_permissions: write`. Only the built-in GitHub publisher
invoked as Metronome's own binary, or through a paired-source GitHub connector, gets the full token by default;
`github_permissions: read` overrides that default for a configured publisher. In discovery mode, a stored
registered intake command without an explicit or inferred GitHub owner gets no GitHub token. In installation-limit
mode it gets the configured installation's token. Metronome's own `gh` calls
always use the full installation token. See [GitHub App authentication](docs/github-app.md).

**Dispatch GitHub tokens.** Registered dispatch commands and file-declared dispatchers may opt into
`github_token: {"permissions": {"actions": "read"}}`. A configured App is required; preliminary
configuration parsing defers App presence to the post-loading policy check. Intake commands and
runner profile stages cannot declare it. Permissions are a nonempty subset of `actions`, `contents`,
`checks`, `deployments`, `statuses`, `metadata`, each exactly `read`; duplicate keys, unknown fields
and other levels are refused.

Each local invocation, remote submit and status poll (including resumed runs) mints fresh, uncached
tokens independently of the Full/ReadOnly installation cache. Scope includes execute `repo` and
`push_repo`, release merged repositories, or planning workstream repositories, authored slices and
earlier PR repositories; never `known_repos`. Owner grouping is case-insensitive. Requests send only
owner-local bare names and exactly the declared permissions. Responses must confirm all requested
read permissions, allowing only implicit `metadata: read`, and `repository_selection == "selected"`
with exactly the nonempty requested `full_name` set. Omitted, malformed, extra, missing or wrong-owner
repositories are refused; supplied `name` and `owner.login` must agree. Installation-limit mode also
verifies the configured installation's `account.login` before minting, even for identical bare names
under different owners. Ambiguous JSON in the installation-owner lookup or token grant is refused.
Non-dispatch installation-limit behavior is unchanged.

One owner receives `METRONOME_GITHUB_TOKEN`; multiple owners receive
`METRONOME_GITHUB_TOKEN_<OWNER>` with uppercase alphanumerics and `_` replacing other characters.
Mapped collisions and suffix `ERROR` fail before minting. `METRONOME_GITHUB_API_URL` is delivered only
when explicitly configured. Opted-in commands strip all four ambient GitHub token variables;
commands without the declaration retain their existing behavior. Tokens never enter briefs, tracker
events, logs, loop diagnostics or submitted artifacts. Exact invocation secrets remain protected through
output draining and artifact validation even after expiry; credential-bearing task references, status
arguments, branch/plan/release/reply files and PR summaries are refused.

Hosted dispatch records SHA-256 fingerprints and byte lengths before giving a token to a child.
The private `dispatch_tokens_recorded` event and run state contain no token values. Only the
in-process dispatcher can record or recover fingerprints; public run, board and event responses
omit them. Recovery restores all earlier invocation fingerprints, including expired tokens, before
polling or validating artifacts. Stream redaction buffers enough raw trailing bytes to recognize
split and overlapping opaque tokens. Failure to commit protection withholds token delivery and
uses the ordinary mint-failure path. A task without a committed protection marker is not made
resumable; an opted-in historical run without that marker is refused on recovery. Stop its remote
task and drop/reclaim the run instead of resuming it without protection.

`dispatch_tokens_recorded` is forward-only. Back up before enabling this feature and upgrade all
readers before the active service. Old binaries cannot replay the new event; rollback requires
restoring the pre-upgrade backup. Drain older opted-in remote runs before upgrading.

Delivery is atomic across owners. Any preflight or mint failure still runs the command without token
variables and with a one-line, secret-free `METRONOME_GITHUB_TOKEN_ERROR`. The total invocation budget
is ten seconds across owners, with at most two token POST attempts per owner (including one possible
404 rediscovery), a one-second transient retry delay and no 422 retry, escalation or token fallback.
Discovery's bounded retries share that deadline. Lease renewal and status polling pace remain independent.
See [runner contract](docs/runners.md#dispatch-github-tokens) and [App authentication](docs/github-app.md#scoped-dispatch-tokens).

**Offline instance pre-check.** `metronome config check FILE` shares `serve`'s local pre-database
validation and accepts `--db`, `--db-env`, repeatable `--secret-file`, `--secret-files-only` and
`--auth-*` overrides. It reports one path-bearing decode error, then no further errors, or collects
independent post-decode errors. Exit `0` means valid; `1` means unreadable target `FILE`; `2` means
invocation syntax; `3` means validation failed, including unreadable referenced branding, WIQL,
key or secret files. `serve` retains fail-fast startup and exits `2` on validation refusals.
The check also requires nonblank referenced connector credentials (stricter than `serve`), the
Slack bot token when configured, declared mounts and explicit `--db-env`, and validates an activated
`METRONOME_GITHUB_APP_*` configuration. It uses the invoking flags and environment, including files-only
policy and actor fallback (`--as`, `METRONOME_ACTOR`, `$USER` when `actor` is omitted); a CI runner's
`$USER` can mask a container's missing actor. Use pod flags/env/mounts for parity or `--as` and dummy
nonblank placeholders for presence-only checks. It changes no environment, opens no DB, starts no
loops and makes no network calls. It validates file members without checking stored or runtime
member clashes. It cannot check replay or locks, post-replay `applyInstance` limits,
release settings or `adopt_label` collisions, owner seeding, stored-loop clashes/target drift, or
live-provider checks such as `metronome slack check`.
See [checking an instance](docs/configuration.md#check-an-instance-before-startup).

**Serve secret files.** `serve --secret-file NAME` reads a declared `NAME_FILE` path once at startup,
without changing the process environment or trimming the bytes. The base must be an uppercase identifier
without the `_FILE` suffix; reserved process names are refused except the four GitHub CLI token names,
`METRONOME_DB` and the GitHub App private key. Duplicate declarations, direct definitions of the same name,
missing paths, unreadable files and files containing NUL or outside 1 byte to 1 MiB fail before App or store
setup. Restart to rotate credentials. The overlay respects existing child credential filters; the DB and
App key stay in `serve`, declared paths are not passed to children, and file-delivered HTTP and Notion tokens
go only to the matching connector children. `--secret-files-only` additionally refuses nonempty real
environment values under known credential names, the `--db-env` name, configured connector credential names
and secret-pattern names, except declared paths and the native App key path. Slack's required bot token
and optional app token are direct environment values; Slack cannot be configured in file-only mode.
Generated paths cannot double as connector credential names. This keeps the values out of initial
container/PID 1 environment, but does not
isolate mounted files, protect intentionally inherited credentials, or detect all neutral credential names.
Both the direct-definition check and files-only guard use the original environment before any replacement.
The Helm chart opts into this guard with `secretFiles` or PostgreSQL `database.postgres.asFile`; it refuses
mixed env and file secret settings but does not inspect external injection, referenced contents or sidecars.
Upgrade to a supporting image before enabling it, accounting for `image.digest` overriding `image.tag`.

### 9.1 Pinned skill ingestion and storage foundation (I155.1)

`internal/skill` supplies ingestion, verification and unpacking. Registry/configuration, startup
hydration and dispatcher binding are shipped in I155.2 below; API delivery and runner exports
remain later work. Script classification never supplies a sandbox or proves an operator's sandbox assertion.

The canonical digest is `sha256:` followed by lowercase hex. Sort entries by raw UTF-8 path
bytes, relative to the selected subtree. For each entry hash, in order: uint64 big-endian
record length, uint64 big-endian path byte length, path bytes, uint32 big-endian Git mode,
uint64 big-endian content byte length, then exactly those content bytes. Record length
excludes its own eight bytes and includes all subsequent fields (20 + path length + content
length). Modes are exactly `100644`, `100755` or `120000` (octal); symlink content is its
literal target. Directories and tar/gzip metadata are not entries. Check arithmetic overflow.

Tree paths must be nonempty slash-separated relative UTF-8, without NUL, backslash, colon,
empty, dot or parent components, leading slash, or components ending in a dot or space. Cap path bytes at 4,096 and component bytes at 255.
Reject duplicates, file/symlink parents, and collisions after Unicode NFC normalization and
Unicode case folding, including component-prefix collisions. Preserve accepted spelling for
hashing. Accept only regular files and in-tree symlinks; validate relative targets through
intermediate symlinks (including case/Unicode aliases) and refuse escapes, ambiguous dot/space-suffixed target components, absolute/drive/UNC targets, cycles and chains requiring more than 40 link resolutions. Gitlinks
(submodules), escaping links and Git LFS v1 pointer blobs have distinct refusal errors.

Classify a tree as script-bearing if any entry has executable bits, a `scripts/` component,
a shebang at byte zero (optionally following a UTF-8 BOM), ELF, PE (`MZ`) or Mach-O magic
(including fat, 64-bit and byte-swapped forms), a Makefile/GNUmakefile or package.json, or
an extension in this case-insensitive set:

`.py .pyw .pyc .sh .bash .zsh .fish .js .jsx .mjs .cjs .ts .tsx .rb .ps1 .psm1 .psd1
.bat .cmd .com .jar .class .exe .dll .so .dylib .wasm .pl .pm .php .lua .r .vbs .vbe
.wsf .msi .scr .app .deb .rpm .bin`.

Also flag `.claude.json`, `.codex.toml`, `opencode.json`, `.mcp.json`, `mcp.json`, `mcp.yaml`, `mcp.yml`, and hook/MCP/settings/config
paths under `.claude/`, `.codex/`, `.gemini/`, `.cursor/`, `.vscode/`, `.github/hooks/`,
`.agent/`, `.agents/`, `.kiro/`, `.continue/`, `.roo/` or `.opencode/`, including nested occurrences. Link paths are inspected and the
reachable regular content is inspected independently. Nothing is executed.

Guidance is warning-only: SKILL.md body over 500 lines or 5,000 estimated tokens, front-matter
name over 64 Unicode characters, or description over 1,024 Unicode characters. The offline
token estimate is ceil(body bytes / 4). A final newline terminates a line without adding an
empty line; a nonempty unterminated last line counts. Front matter starts with `---` on the
first line and ends at the next standalone `---` line (LF/CRLF and an unterminated final delimiter are accepted); only the following body contributes
to line/token guidance. Invalid or absent YAML metadata supplies no name/description guidance.
These checks do not truncate or refuse valid content.

Fetch accepts an explicit HTTPS URL, or credential-free HTTP/file URL, a full 40-character
commit SHA and a subtree (empty or `.` selects the root). Reject userinfo, control characters,
query/fragment, opaque/helper URLs and all other schemes before starting Git. `token_env`
is refused for HTTP/file even when unset. Fetch uses a private bare repository without checkout,
submodules or filters. Configuration is exclusively `GIT_CONFIG_COUNT/KEY_n/VALUE_n`:
`http.followRedirects=false`, `protocol.allow=never`, only the validated
`protocol.<scheme>.allow=always`, empty `credential.helper`, disabled hooks and, when needed,
`http.<exact-source-url>.extraheader`. Credentials appear only in that scoped config value;
they never enter argv, URLs or reported Git diagnostics. System/global Git configuration is
ignored and the minimal child environment excludes inherited Git injection, tracing, askpass,
SSH/proxy commands and the source-token variable. Fetch has a two-minute default timeout,
honors caller cancellation, and terminates transport helpers on cancellation.

Inspect `git ls-tree -r -l -z` sizes, types, modes and entry count before reading any blob.
Stream exact-length `git cat-file --batch` blobs into private spools. Default compressed
`skill_max_bytes` is 25 MiB; its configured value must be positive. The expanded payload cap
is four times the compressed cap (100 MiB at the default), with 10,000 entries by default.
Enforce all caps before/during streaming and on archive close, with no successful partial
archive or storage. Refusals report observed size/count, limit and up to five largest files.
When compression exceeds its cap, stop retaining output but finish counting bounded input,
including tar/gzip trailers, to report the full compressed size.

Store deterministic sorted tar.gz: zero timestamps, uid/gid and user/group names, stable
gzip fields, regular modes 0644/0755 and symlink mode 0777. `archive_sha256` separately hashes
the compressed bytes using `sha256:hex`. The validating unpacker enforces compressed,
expanded payload and entry caps; framing/extended-header expansion also has a hard budget
of expanded payload cap + 16 KiB per allowed entry + 1 KiB. Validate effective PAX/GNU names,
complete content lengths, gzip checksum/end, no trailing/multistream data and the canonical
digest. Refuse hardlinks, directories, devices, FIFOs, special entries, unsafe modes and all
path/collision/link refusals above. Spool entries privately, create regular files before links
through a rooted filesystem, refuse symlinked destination parents, and publish a new folder
only after verification. A failed unpack never publishes a partial folder. Read-only runner
delivery remains for the delivery slice.

`SkillStorage` is independent of the event-log interface. Memory, SQLite and PostgreSQL store
`skill_blobs(digest, archive, archive_sha256, size, script_bearing, created_at)` by digest and
`skill_verified_pins(source_url, path, commit_sha, digest, verified_at)` by the exact four-part
pin tuple. Timestamps are RFC3339Nano text; archives are BLOB/bytea. Verify incoming blobs
and all blob reads against archive hash, size, canonical digest and script classification.
A valid existing blob deduplicates without changing its timestamp/bytes; a corrupt existing
blob is atomically replaced by valid input. Invalid input never replaces a good row. Pins
require a verified stored blob; repeated tuples preserve their first timestamp. Memory returns
defensive copies. Store handles accept explicit verification limits; defaults match ingestion. Reopen and migration callers must use the same configured limits for larger skills. These writes allocate no event sequence. PostgreSQL methods hold the
shared-connection mutex and check the writer fence/sequence before all skill reads and writes.

PostgreSQL schema v3 adds both skill tables alongside `board_sessions` and its indexes, with
atomic upgrades from empty v0, v1 and v2 under the writer/schema gates. **Schema v3 blocks rolling back to v2 binaries**, even before any
skill is registered. Back up before upgrading; rollback requires restoring a compatible
pre-upgrade backup with all writers stopped. Standby creates an empty v3 schema but refuses
existing v2 schemas; it validates and locks sessions and both skill relations alongside events/version.
Every later PostgreSQL schema change is a new schema version with one ordered, forward-only
migration step after the v3 baseline. A writer runs pending steps in one transaction under the
writer lock and schema gate, and logs each step it applies. A second start, or a writer that loses
the race for the writer lock, applies nothing. A standby whose schema is behind (a version from v3 up to
its own minus one, or a v3 schema written before the skill tables existed) starts, reports ready as a
standby, and serves and writes nothing: its checks take ACCESS SHARE locks in a read-only transaction
and run no DDL. When it takes the writer lock it runs the pending steps once, the same steps a writer runs
at startup, inside its takeover transaction under the exclusive schema gate, then serves. A standby that
loses the race keeps waiting and checks the migrated schema like any current one. A behind standby checks
everything its stored version already had: only tables and columns that its own pending steps add may be
missing. A schema ahead of the standby's minimum reader, an empty version table, a version below v3, a
missing `events` table, wrong column types, foreign tables or unknown stored event types are still
refused before the standby tries the lock. A standby creates the current schema when the target is
empty. Upgrade order with standby on: roll the new image out as the standby; the old writer keeps serving
until it hands off, and the new pod migrates at takeover. Rolling back after that migration follows the
minimum reader rule below. Each step records a minimum
reader version in `metronome_schema.min_reader`. Additive steps (new table, nullable or defaulted
column, index) keep the previous minimum, so a binary meeting it still starts as a writer or standby
and rollback needs no restore. Any other step raises the minimum to its own version, and older binaries
refuse it with an error naming the version they need. Binaries built before versioned migrations
refuse every version above v3, so the first bump past v3 cannot be rolled back to them. There is no
down-migration; a backup restore is the rollback for a non-additive step. Frozen DDL snapshots of
every released shape (v1, v2, session-only v3, v3 and each later version) are upgraded by a current
writer in the PostgreSQL tests and must keep their events and match a fresh schema. A recorded digest
of the fresh-schema DDL fails the tests when the DDL changes without a version bump.
[Operations](docs/operations.md#schema-migrations) describes how to add a schema change.
SQLite adds the tables without an event-schema/version change. `CopySQLite` detects the
optional tables independently on its read-only source (including legacy databases), copies
and verifies exact rows even for an already-copied event prefix or complete log, preserves
unrelated destination rows, and refuses same-key conflicts without overwriting durable state.
The auxiliary copy is transactional, checks source snapshots/fingerprints for change and is
safe to retry after interruption; it never uses corrupt-row repair to resolve a copy conflict.
Board sessions are excluded from copying; existing destination sessions survive and source
sessions are untouched. Whole-database SQLite and PostgreSQL backups include both auxiliary data sets.

### 9.2 Skill registry and startup hydration (I155.2)

The instance file accepts `skill_sources: [{repo, path_prefix?, url?, token_env?}]` and
`skills: [{name, kind, repo, path, commit, digest, scripts}]`. Sources allow exact owner/repository
identities and optional subtree prefixes at component boundaries. URL defaults to
`https://github.com/<owner>/<repo>.git`; explicit HTTPS, credential-free HTTP and local file URLs
are supported under §9.1's URL rules. Credentials require HTTPS. Entries have unique names,
`kind: skill` (default) or `kind: plugin` (see below), a full 40-hex commit, canonical SHA-256 digest, safe relative subtree and
`scripts: none` (default) or `sandboxed`. `skill_max_bytes` defaults to 25 MiB compressed and
`skill_retention` to `720h`; explicit nonpositive values are refused.

Config check and pre-database validation remain offline: no database, Git, commands or provider
contact. They validate static registry/source/path/ref/digest and dispatcher sandbox declarations.
Config check requires nonblank referenced source credentials. Content-dependent refusal happens
in serve startup hydration before active readiness, traffic or loops: fetch every missing or
unverified exact `(source URL, path, commit, digest)` pin, verify its digest and store its archive
and verified tuple. Skip Git only when that exact tuple was verified previously and its stored
blob still verifies under current limits. On both fetch and cache hit, refuse script-bearing trees
registered `none` at the entry's dotted `skills.<index>.scripts` path. Failure stops startup.
Pins pre-staged with `skill add`/`update` (section 9.4) are exact verified tuples, so their
hydration needs no Git; other new pins depend on Git availability during deployment.
Standby/takeover probe statuses retain their documented lifecycle meanings.

**Plugins.** `kind: plugin` pins a plugin tree exactly as a skill is pinned: same sources, path
rules, commit and digest, fetch, verified-tuple cache, archive, delivery, retention and provenance;
the verified archive for a digest never depends on the kind. Any other `kind` value is refused at
`skills.<index>.kind` by config check. Config check stays offline and does not read the tree.
Hydration, on both fetch and cache hit (a stored blob is inspected again), additionally requires the
manifest `.claude-plugin/plugin.json` to exist as a regular file and parse as a JSON object, and
refuses the entry at `skills.<index>` otherwise. It then validates every path the manifest declares:
the string, list or `source` values of `skills`, `commands`, `agents` and `outputStyles`; a string
path, list or inline definition for `hooks`, `mcpServers` and `lspServers`; and each
`${CLAUDE_PLUGIN_ROOT}/…` path inside inline definitions or referenced definition files. A path must
be relative, and must stay inside the pinned tree at every step including through in-tree symlinks;
absolute paths, backslashes, `..` climbing out of the tree and a root variable not followed by `/`
are refused. Symlinks that leave the tree are already refused when the tree is built or read back.
A plugin is executable when it declares non-empty `hooks`, `mcpServers` or `lspServers`, or ships
`hooks/hooks.json`, `.mcp.json` or `.lsp.json`. An executable plugin registered `scripts: none`
(default) is refused at `skills.<index>.scripts`; `scripts: sandboxed` binds only to a
`sandboxed: true` dispatcher, as for a script-bearing skill. Script-bearing classification of the
tree (§9.1) applies to plugins unchanged. A pinned plugin's `kind` appears in the `skill_pin` as
`"kind":"plugin"`; skill pins omit it, so existing pins, registry events and `bundle_hash` values
are unchanged and logs written before this field replay identically.

Source credential variables join startup secret capture, private secret-file classification,
child-environment stripping and diagnostic redaction. Startup initializes redaction from raw declared
credential names and captured or mounted values before strict configuration decoding, including
quoted/escaped forms in early errors. Fetch uses an explicit captured lookup and
never restores credentials to the process environment. `METRONOME_SKILL_DIR`, `METRONOME_SKILL_KIND`,
`METRONOME_SKILL_REF`, `METRONOME_SKILL_ARCHIVE` and `METRONOME_SKILL_QUERY` are reserved against credential/database use.

Dispatcher file/API/CLI settings accept `skill` and `sandboxed` (default false), including explicit
clearing. A `scripts: sandboxed` skill requires a `sandboxed: true` dispatcher. This flag is an
**unverified operator statement**, not isolation provided or checked by Metronome. Only workstream
owners and operators can edit stored bindings; run tokens cannot. `workstream_dispatcher_set`
retains the resolved immutable skill pin and sandbox flag, and changes fence execution revisions
without weakening existing pause/revision semantics. Board loop status exposes both settings.
Skill-bound dispatchers deliver verified stored archives with Plan, Execute and Release claims;
see section 9.3. Ordinary unbound claims require no archive access.

After all configured trees hydrate successfully, registry reconciliation emits `skill_registered`,
`skill_updated` (old/new commit and digest) and `skill_removed` under the resolved instance actor.
Unchanged restarts emit nothing. Serving without an instance file preserves the persisted registry;
an explicitly empty registry removes entries. Reconciliation refuses invalid actors before audit writes.
Registry state replays from events; dispatcher and run pins retain
historical provenance independently. Run claim events carry optional skill pins and bundle hashes;
older events lacking these fields retain absent provenance. `run_closed` always stamps `ClosedAt`
for all stages.

GC runs under `Engine.mu` after file-driven startup reconciliation and successful explicit
`Tick`/`TickRequest` calls, including scheduled ticks. Ordinary commands' implicit housekeeping never
collects blobs. A periodic collection failure leaves the committed tick successful, reports a generic
result note and a separate internal housekeeping error for operator logging, and retries on the next
explicit tick. Retain digests from
the active registry, every stored dispatcher, every open run (`!Closed`) regardless of age or lease,
closed runs within `skill_retention` of closure, and blobs younger than the window. Retain unknown
closure/creation times conservatively. Delete only expired unreferenced blobs together with their
verified tuples, transactionally on SQL stores and under the PostgreSQL writer fence. Registry
removal alone never overrides these references. GC requires DELETE privileges on both skill tables.

### 9.3 Pinned skill delivery and provenance (I155.3)

Dispatcher revision and claim fences run under the engine lock before request-ID replay.
Only a fresh claim that has selected eligible work and checked capacity resolves a binding and
verifies the stored blob, including `archive_sha256`, content digest and limits. Stored dispatcher
bindings retain their recorded immutable pin; file dispatchers resolve their configured registry
entry and sandbox policy. No claim or download contacts Git. Idle, blocked and full-capacity polls
neither verify archives nor emit skill failures. Duplicate claims retain their original provenance
and token-rotation rules without reading archives, subject to the existing dispatcher fences.

Missing or tampered blobs refuse the claim before token, slot, owner or planning/release-start effects.
A separate durable `skill_fetch_failed` audit, deduplicated by content digest across restart, is
committed under the lock even though the unsuccessful claim is discarded. Failure to record that
audit also refuses the claim. Failure messages are credential-free; selected work remains claimable.

`GET`/`HEAD /v1/runs/{id}/skill` verifies the archive before writing success headers or bytes and
serves the run's original persisted pin, independently of later registry or dispatcher changes.
Delivery uses gzip content type, compressed content length and `Cache-Control: no-store`. With
authentication enabled, only the run's own valid grant, trusted in-process requests and instance
operators may download. Other runs' tokens, signed-in non-operator readers, anonymous board reads
and all board sessions are refused. No-auth operation remains supported.

`POST /v1/runs/{id}/release` optionally accepts `skill_fetch_error` only under that run's own grant,
including before replay resolution. The run must be skill-bound. Text must be valid UTF-8, at most
500 bytes, without control characters, run tokens or configured secrets; rejection never reflects
it. A successful report releases the run and records a digest-deduplicated `skill_fetch_failed` in
one batch. Existing empty/bodyless releases remain valid. Released work can be claimed again.

Runners use a capped streaming HTTP client with HTTPS credential rules and no redirects. The
compressed cache publishes atomically by digest after validation; every hit revalidates content.
`internal/skill` validates and unpacks a fresh directory per run with compressed/expanded/entry caps.
Runner-owned temporary roots are canonicalized before extraction so platform temporary-directory
symlinks work without relaxing the unpacker's rejection of symlinked destination ancestors.
Files and directories lose write bits, preserving executable bits; cleanup restores permissions
without following symlinks. Source credentials stay server-side. A bound fresh run exports absolute
`METRONOME_SKILL_DIR`, stable `METRONOME_SKILL_REF` and, for remote submission, absolute
`METRONOME_SKILL_ARCHIVE`. Every bound run also exports `METRONOME_SKILL_KIND`, `skill` or `plugin`;
an unbound run exports no `METRONOME_SKILL_*` variable. A recovered remote task skips
download/unpack even without a run token and exports only REF and KIND. Inherited delivery variables cannot override these values. Delivery failure
starts no child and releases using the run's own grant and a sanitized fixed failure reason.
During fresh standalone skill preparation, SIGINT and SIGTERM cancel delivery and clean temporary
artifacts before attempting that release; release failure remains an error.
Read-only delivery is not process isolation; `sandboxed: true` remains an unverified operator assertion.

Claim events, extracted claims, runs, fresh/live briefs and all board run lists retain `skill_pin`
and `bundle_hash`. Plan and amend proposal events snapshot the proposing run's pin, projected as
`Item.ProposalSkill` and `PlanAmend.Skill`; hand/authored proposals have none. Replacement and
withdrawal clear unrelated attribution. Generated PR bodies and METRONOME_SKILL_REF display
`repo@<first 12 commit hex> digest`, prefixed with `<source host>/` when it is not github.com.
Structured pins always retain the full commit, digest, source URL, repository, subtree and scripts policy.

`bundle_hash` is new and covers only tracked claim/skill inputs; the full context resolver remains
unimplemented. It is `sha256:<lowercase hex>` over compact UTF-8 JSON with fields in this exact order:
`stage` (`plan`, `execute`, `release`), `workstream`, `target` (slice ID for execute, item ID otherwise),
and optional `skill_pin`. The pin's field order is `name`, `repo`, `source_url`, `path`, `commit`,
`digest`, optional `scripts`, optional `kind` (present only as `plugin`); JSON uses Go encoding/json escaping with no trailing newline.
An absent pin omits `skill_pin`; empty scripts omit `scripts`. No run ID, token, lease, credential
name/value, timestamps or untracked resolver context enters the hash. Reclaims with the same inputs
have the same hash. Historical events without these additive fields are never backfilled.

### 9.3a Owner-scoped skill sources

A `skill_sources` entry whose `repo` is a bare owner (`acme`) rather than `owner/repo` is an owner
entry. It must set `resolver_trusted: true`, which `config check` refuses unless a `skill_resolver`
is configured, and it names exactly one read credential: `token_env` (a static read token) or
`github_app: true` (the instance's GitHub App). Naming both, or neither, is refused. An owner entry
allowlists every repository under that owner, compared case-insensitively, and nothing under any other
owner; `path_prefix` applies to all of them and `url`, if present, is an HTTPS base replacing
`https://github.com`. A `github_app` owner entry instead fetches from the App's own web host, derived
from `METRONOME_GITHUB_API_URL` (`https://github.com` for `api.github.com`, otherwise the GitHub
Enterprise host that issued the token), so the installation token only ever goes to the host that
minted it. `url` is refused alongside `github_app`, naming the owner, because that host is derived
from the App and is not operator-chosen. Resolver output, `skill add` input and `skills` pins are all checked against the
entries, and a repository under an unlisted owner is refused before any fetch with an error naming the
owner. An exact `owner/repo` entry always wins over an owner entry for the same repository, and exact
entries cannot set `resolver_trusted` or `github_app`.

With `github_app`, each fetch for the owner mints an installation token scoped to the one repository
being read with `contents: read` only, through the same scoped minting dispatch commands use. An owner
with no installation of the app is refused, naming the owner, at startup hydration and at `skill add`
before anything is fetched. A fetch uses only the credential of the repository's own owner, never
another owner's and never an ambient `GH_TOKEN`; installation tokens are never written to logs,
errors, events or pins. Pins stay exact: the resolver chooses among repositories but cannot choose a
credential, a host or a path outside the pinned tree, and every pin is a full commit with a content
digest. A pin's `source_url` and the verified-pin cache key stay the config-derived
`https://github.com/<owner>/<repo>.git` for `github_app` owner entries; the App's host affects only
the Git transport URL of a fetch, so changing App hosts neither rewrites pins nor alters replay. No
events or stored state change shape, so earlier logs replay identically.

### 9.4 Skill CLI, resolver hook and board provenance (I155.4)

`metronome skill add|update|verify|list` call the server; only the server contacts Git, using the
running instance file's `skill_sources`, path prefixes, limits and captured source credentials.
`POST /v1/skills/pin`, `/diff` and `/verify` refuse run tokens and board sessions and, with
authentication enabled, require an instance operator or a trusted in-process request.
`GET /v1/skills` returns the active registry sorted by name.

`skill add NAME OWNER/REPO//PATH@REF --config FILE` validates the reference (repository, safe
non-empty subtree, and a ref that is a full SHA or a Git-fetchable name without `-` prefix, `..`,
`@{`, control, space or `~^:?*[\` characters). The server resolves the ref by a shallow fetch to
`FETCH_HEAD^{commit}`, fetches that full commit under section 9.1's rules, refuses a script-bearing
tree unless `scripts: sandboxed`, then stores the blob and verified tuple before responding with the
commit, digest, archive size, sorted file list with script-bearing entries, and guidance warnings.
The CLI writes the entry (`kind: skill`, full commit, digest, scripts) into the `skills` member of
`FILE`, replacing only that member's bytes, validates the result with the offline instance checks
and replaces the file atomically with its previous mode; `--print` prints the patch instead. Adding
an existing name or updating a missing one is refused. `skill update NAME [@REF]` (default `HEAD`)
prints the server's `git diff --stat --patch` of the entry's subtree between the pinned and resolved
commits, capped at 1 MiB, before pinning the resolved full commit. Registry state changes from these
commands only when the reviewed file is deployed and reconciled (section 9.2); section 9.5 is the one
runtime path that registers a pin.

`skill verify` reads every stored blob through the verifying store read and computes referenced pins
with the same rules as retention: active registry entries, every stored dispatcher's active and
pending pin, open runs and runs closed within `skill_retention`. It reports tampered blobs
(verification or limit failures) and referenced digests with no stored blob, each with its
references, and the CLI exits 1 when either list is nonempty. Storage errors fail the command.

`skill_resolver: {command: [...]}` is optional. Only `skill add` and `dispatcher set --skill` (section
9.5), given an argument that is not a repository reference, run it: on the CLI host, with `METRONOME_SKILL_QUERY` set to the catalog name,
an environment without Metronome, GitHub or configured source credentials, no stdin, a 30-second
timeout and 4 KiB of output. Its single output line must be a repository reference whose source and
path the local file allowlists; the server re-checks its own allowlist. Claims, hydration,
dispatchers and runners never run it.

The board renders `repo@<first 12 commit hex>` (with `<host>/` for a non-github.com source) on run
views of Plan, Execute and Release runs, on proposed plans (`proposal_skill`) and amends
(`amend.skill_pin`), adds `skill` and `sandboxed` to dispatcher loop health, and writes sentences for
`skill_registered`, `skill_updated`, `skill_removed` and `skill_fetch_failed`.

### 9.5 One-step dispatcher skill binding by reference

`metronome dispatcher set WORKSTREAM NAME --skill OWNER/REPO//PATH@REF` binds a stored dispatcher to a
skill without editing the registry first. Authority is `skill add` plus `dispatcher set`: an owner of
that workstream or an instance operator, checked before any Git access. Run tokens and board sessions
are refused. The server checks `skill_sources` and `path_prefix`, then resolves the ref to its full
commit (section 9.4), and classifies the `(repository, path)` against the active registry:

- not registered: fetch, verify and store the blob and verified tuple as `skill add` does, then commit
  `workstream_dispatcher_set` and `skill_registered` in one batch. The entry is named after the last path
  component, and a different skill already holding that name is refused. Script-bearing trees
  register `scripts: sandboxed`, and the dispatcher's sandbox rule then applies.
- registered at the resolved commit: bind only. No registry event is written, and an already bound
  dispatcher writes nothing. If this dispatcher is bound to the same `(repository, path)` at another
  commit, the bind is a move for it and is treated as a moved ref below, with the dispatcher's own
  commit as the old commit, but writes only `workstream_dispatcher_set`.
- registered at another commit (a moved ref): the caller must have reviewed the subtree diff from the
  dispatcher's own commit (or the registry's, when the dispatcher is not bound to that skill) and
  confirmed the new commit. The CLI prompts or takes `--yes`. Declining changes nothing. Confirmation
  commits `workstream_dispatcher_set` and `skill_updated` in one batch. Entries declared in the instance
  file are refused here and re-pin through `skill update`.

Any refusal (source, path, unresolvable ref, sandbox mismatch, name collision, authority, a registry
entry that changed since review) writes no event. A blob fetched before a later refusal stays an
unreferenced cache entry, which collection removes under section 9.2 retention. The HTTP form is
`skill_ref` plus optional `skill_commit` on `POST /v1/workstreams/{name}/dispatchers/{dispatcher}`.
`skill_commit` is required for a moved ref and must equal the resolved commit. `skill` cannot be
combined with `skill_ref`. `POST .../skill-preview` reports `status` (`new`, `registered`, `moved`),
name, full commit and, for a moved ref, the old commit and the diff, without writing. The MCP
`set_dispatcher` tool accepts `skill_ref`, previews it into its confirmation and commits with the
previewed commit; its `Changed` line lists `skill` whenever the preview is not a plain `registered` bind. Catalog names resolve only in the CLI: with `--config FILE`, the CLI runs that file's
`skill_resolver` and checks the result against the file's `skill_sources` before calling the server.

Registry events written this way carry `by_reference: true`. Startup reconciliation keeps such entries
when the instance file omits them. A file declaration of the same name takes the entry over
(`skill_updated` without the flag), after which normal reconciliation applies. A reference-registered
entry is shared by name across workstreams, so the registry holds the latest pin while each dispatcher
keeps the pin it was bound to. A stored dispatcher edit that keeps a reference-registered skill name
(for example `--concurrency`) keeps that dispatcher's own pinned commit, subject to the current
`skill_sources` and sandbox rule; only a re-bind of that dispatcher by reference, by its own owner or
an operator, moves it. Naming the skill again in `skill` does not. Another workstream re-pinning the
shared entry therefore leaves this dispatcher where it was. Re-binding a dispatcher by reference at the commit it
already holds is a plain `registered` bind and leaves the shared entry where it is. A reference-registered pin was chosen by a
workstream owner, not an operator, so a dispatcher not already bound to that name cannot bind it by
name (`skill`, stored or added); that is refused (`conflict`), and the dispatcher binds by reference,
resolving its own commit under `skill_sources` and the moved-ref confirmation. An operator who wants the
entry shared by name declares it in the instance file, which takes it over.
With `--json`, the CLI writes the `skill_resolver` line and a moved ref's diff to stderr so stdout is
only the JSON result. A repeated request ID returns the recorded outcome (`registered`, `updated` or
`bound`), rebuilt from the recorded registry events. Older logs lack the field and replay unchanged.
Dispatcher events a by-reference bind writes carry
`bound_by_reference: true`; a request ID first used for another dispatcher command, such as a
`--concurrency` edit, is refused as used for a different command (`conflict`).
The `by_reference` field is forward-only. Older builds ignore it and replay such entries as
file-declared, so their startup reconciliation removes every reference-registered skill the instance
file omits (`skill_removed`), and rolling forward again replays that removal. Rolling back below this
change therefore requires restoring a pre-upgrade backup, or re-registering those skills afterwards
(`skill add`, or `dispatcher set --skill OWNER/REPO//PATH@REF` again); dispatcher pins already bound
survive, but an edit to such a dispatcher is refused as an unknown skill until the name is registered.

## 10. Local connector and tool adapters

Automated merge uses the poller integration identity; manual MCP merge uses the person’s cached gh
identity. Live review verification defends against self-asserted `by`, `author_type` and
`author_can_write` in `/v1/github/approved`: recorded metadata is not proof of a GitHub approval.
Every unmerged sibling is verified again at decision time along with current checks and mergeability.
Runner credentials must not approve PRs. Never grant ruleset bypass to enable automated merging.

`metronome workstream collaborators list|add|remove WS [ACTOR]` manages collaborator records;
`workstream show WS [--json]` includes active collaborators. HTTP exposes
`GET /v1/workstreams/{name}/collaborators` with `{"collaborators":["sam"]}`, and POSTs to
`/v1/workstreams/{name}/collaborators/add` and `/remove` with `{"actor":"sam"}`. GET has no
owner check; POST requires a workstream owner or operator. Exact event-backed Idempotency-Key retries
bind caller, action, workstream and target. No-op writes consume no durable key. Aggregate workstream
and board views also expose active collaborators; they do not expose inactive stored entries.
`metronome workstream access list|request|withdraw|approve|decline WS [ID] [MESSAGE|REASON]` drives
collaborator access requests (section 4) over the same `/access` routes.

Read-only MCP `list_collaborators` takes `workstream`. Person-only `--write` tools
`add_collaborator` and `remove_collaborator` take `workstream` and `actor`, require form elicitation,
and use InputRequests with a single-use ten-minute RequestState nonce binding tool, arguments,
actor, displayed message and pinned state. They re-read active collaborators, owners and archive
status before posting; drift returns 409. Decline, cancellation or invalid consent writes nothing.
The re-read and POST are not atomic; the API rechecks authority and target eligibility. Removal may
name an inactive recorded identity. Active collaborators have the workstream contribution powers in the permission matrix, including driver eligibility.
MCP `answer_ask` permits ordinary asks on their workstream; `merge_pr` and `sign_off_release` still require the addressed actor.

Read-only MCP `list_dispatchers` takes `workstream` and `dispatcher_status` takes `workstream` and
`name`; they return the JSON of `dispatcher list --json` and `dispatcher status --json`. Person-only
`--write` tools `add_dispatcher`, `set_dispatcher`, `remove_dispatcher`, `pause_dispatcher` and
`resume_dispatcher` take the CLI's inputs, defaults and validation; `command` names only a command
registered for dispatch, and `every`, `poll`, `idle` and `max_idle` are positive whole-second
durations. They require form elicitation with the same RequestState nonce as the collaborator tools,
show the full resulting dispatcher, and pin the stored definition (including execution/config revisions
and pending update) and paused state; drift returns 409. During a pending drain, set patches the desired
pending definition shown in the confirmation. Clients without form elicitation are refused with the equivalent CLI
command. Set posts every field of the confirmed result. The re-read and POST are not atomic; the API
rechecks owner or operator authority and refuses run tokens. See [runners](docs/runners.md#managing-dispatchers-from-mcp).

Stored publishers are the runtime counterpart of file publishers. The instance file registers a `commands`
entry of kind `publish` (`github_owner` and `github_permissions` allowed, as for intake); a stored
publisher names only such a command, with declared params, `every` (default 5m), `batch` (1 to 1000,
default 100) and an optional `github_owner` that may only repeat the command's. The token owner and
permissions always come from the registered command; serve re-checks a stored owner against the current
command and disables a stored publisher whose owner no longer matches. A command whose `github_owner`
is `repo` (discovery mode only) gives its child one token per repository owner in the round and withholds,
without advancing past, the first transition from an owner where the App is not installed and every
transition after it
([per-repository owner mode](docs/github-app.md#per-repository-owner-mode)). Each round probes at most
three repositories per owner for an installation, and only an explicit `github_owner: repo` selects the
mode; a repository owner inferred for a paired publisher is always a literal owner.
The CLI (`metronome publisher add|set|remove|pause|resume|list`), `/v1/workstreams/{name}/publishers`
routes and MCP `list_publishers`, `add_publisher`, `set_publisher`, `remove_publisher`,
`pause_publisher` and `resume_publisher` (write tools need `--write` and form confirmation) share one
engine path: owners and operators only, never run tokens. Names share the workstream's loop namespace:
a file-declared publisher or dispatcher name, or any stored loop name, is refused; file publishers are
not managed at runtime. The cursor key is the file publisher's (`workstream/name`). A new stored
publisher clears any earlier cursor for its name and starts at the beginning of the stream; set, pause
and resume keep the cursor and state. Paused publishers do not run, and an in-process advance is fenced to
the current unpaused revision. Events `workstream_publisher_set`, `workstream_publisher_removed`,
`workstream_publisher_paused` and `workstream_publisher_resumed` are forward-only; logs without them
replay unchanged. See [stored publishers](docs/intake.md#stored-publishers).

Connector operations: next_work (maps to claim), get_bundle (get_context), report (heartbeat, sent automatically on an interval), ask_human (flag), submit_work (submit), drop_work (release), my_inbox (items flagged for this engineer).

Behavior:

- One protocol, two doors: an MCP server where a tool supports it, and a CLI everywhere else. Both call the same tracker API.
- Identity: the engineer signs in once and the connector holds a person token for next_work and my_inbox, which run before any claim. On claim it swaps to a token scoped to the claimed item only. Each session gets a runner id and a lease. Lease and heartbeat length are Open.
- Offline: events queue locally with ids and replay on reconnect. The tracker ignores duplicates and trusts git and CI events over late reports.
- Least privilege: runner sessions cannot approve, merge, or change limits. The tracker still decides
  writes and rules still decide approvals; the person's own local MCP session can ask them to confirm
  inbox actions, not grant them new privileges.

`get_item` reads one item by ID with its slices, their open asks, and any pending or recorded decisions.
It and `my_inbox` are available on every local stdio MCP session. `my_inbox` lists human review and reply asks without an action
tool: review the PR on GitHub, and the tracker closes the ask. Opt in with `metronome mcp --write` to also
expose `answer_ask`, `approve_plan`, `send_back_plan`, `start_plan`, `drop_plan`, `drop_slice`, `sign_off_release`,
`merge_pr`, `change_owner`, `finish_release`, `assign_runner`, `unassign_runner`, `ask_question`,
`hand_off`, `take_back_handoff`, `add_dispatcher`, `set_dispatcher`, `remove_dispatcher`,
`pause_dispatcher` and `resume_dispatcher`.
A session with a runner, a run token, or a held run cannot use these writes. The MCP client
must support form elicitation:
the person confirms the shown details, and a decline, cancellation, stale target or invalid confirmation
does not write. Plan approval and send-back pin the proposal revision, and flag writes pin the owner
and flag ID. For an automatic approval, the inbox offers baseline send-back and the tool requests confirmation
only for the item owner, unless the plan was authored in the backlog, a slice has been claimed or has a PR,
or an amend proposal is pending. The verify notice can still be answered if it is open.
For a pending plan, the owner or named approver can decline it with a reason, unless they proposed it or the
plan was authored in the backlog. The inbox suggests send-back only when that actor can decline the plan.
The tool does not withdraw human-approved plans. Direct `approve_plan` shows assumed decision answers and any
requested overrides at the pinned revision. The tracker's optional baseline send-back revision applies to declines,
withdrawals and automatic-approval send-backs alike. Amend approval and decline always require the exact amend
revision, as described in §4.

`metronome slice drop SLICE_ID [--reason TEXT]` posts to `/v1/slices/{id}/drop`; it differs from
`drop RUN`, which abandons only the run. Person-only confirmed MCP `drop_slice` takes `slice_id` and an
optional editable `reason`. Its form shows the slice ID/title, parent item, status, open execution run
(or none), the retained PR warning or submitted-without-PR branch warning, and open slice asks that will close.
The confirmation re-read requires fresh confirmation if the branch changes or the retained PR identity
changes or appears. It re-reads the board before posting `expected_status` and `expected_run` (including
an explicit empty run). Merged, dropped, amend-held and stale slices are refused. Permission remains
the tracker's decision. Dropping does not close an external PR.
The CLI board's active table and MCP `list_work` omit dropped slices; `get_item` retains slice history,
including `dropped_by`, `dropped_at`, `dropped_reason` and item `dropped_slices`.

`start_plan` names a ready item explicitly and never claims a run;
omitted, empty and whitespace-only IDs are refused, not treated as the next ready item. It refuses before
confirmation when Plan is at capacity (including 0/0) or the item names PRs without qualifying earlier work.
`drop_plan` drops a planning item. Both re-read the shown details before sending the write, including the
backlog-authored slice specs, eligibility and current PR references for start. Changed details require a new
confirmation.

`POST /v1/plan/start` and `POST /v1/items/{id}/plan/drop` accept optional `expected_status`,
`expected_revision` (the last recorded proposal revision, or 0 before any proposal) and `expected_plan_run`
(empty means no open planning run). MCP sends all three; start also sends `expected_authored` for the ordered
backlog-authored slice scope, even when no proposal was shown. A conditioned start needs a nonblank item ID.
The tracker checks the supplied conditions after housekeeping and returns conflict without appending command
events on mismatch. This checks current state, not history: a claim can expire before the check and restore the
same tuple. The tuple does not fence declines without re-proposal, newly raised independent asks or metadata-only
Ready edits.

If any of the three new fields is supplied, an exact retry by request ID, actor, item and recorded arguments
returns the original events as a duplicate; changed arguments or a key belonging to another command conflict,
with reserved keys still forbidden. Start also binds the supplied workstream and authored scope. Omitting all
three fields preserves legacy payloads and replay, including `expected_authored`-only starts.

`hand_off` requires an explicit source and destination. It validates the note before requesting a preview
and shows every move and run release plus any skips; releasing a claim does not stop its local process.
`take_back_handoff` shows every restore target, including unassigned. Both re-read the signed-in preview
before posting the confirmed candidate IDs, which the tracker checks atomically as described in §11.
`change_owner` shows the open asks on the item and its slices that move from the previous owner. Pending proposals
on those asks become stale. The owner POST checks optional `expected_owner` before deciding the write, including
when the caller used to own the item. `finish_release` is direct by-hand completion under the rules in §2.6,
not the ask owner's `sign_off_release`. On a fresh release-done POST the tracker checks authority before any
implicit tick and before release-state or wait conflicts; an unauthorized actor gets 403 with no appended events.
MCP can return 409 before posting if the target is stale or is not ready to finish. The POST checks optional
`expected_wait` against the current wait: `run` with `run_id`, `verify` with `flag_id`, or `unclaimed` with neither
ID. A mismatch returns 409 without finishing the release. A conditioned `release_done` event records the wait
for exact same-actor replay. Omitting either precondition from its API command skips that condition, not authorization.

`assign_runner` and `unassign_runner` show the item status and current and new assignments; open runs are unchanged.
The tracker allows the item owner, workstream owners, and instance operators to assign open items and unassign
items of any status. Active collaborators can assign and unassign on their own workstream in sign-in mode.
File and runtime members grant no permissions. Run tokens are refused.
`ask_question` raises an ask on an item or slice, with an editable question and the item owner as the default
recipient. These tools re-read the confirmed details, but their commands have no matching
tracker precondition and can race after that read. Fact recording, including release reports, stays CLI-only.

Human-confirmed merges require the current merge ask and an approved slice whose recorded PR head
matches its approved SHA. At preview and again before the SHA-conditioned GitHub write, they require
the exact PR head, `MERGEABLE` and `CLEAN`, green required checks, complete current-head review evidence,
required approvals, no changes requested or unresolved threads, and completion by required AI reviewers.
Each read matches the head's check results against the active base-branch status check rules, including
any required GitHub App source. Missing evidence blocks the merge even when GitHub reports `CLEAN`.
The confirmed base and allowed method must still match. This is stricter than poller readiness heuristics
and does not change the tracker merge-ask gate. These merges use the
person's cached `gh` login on `GH_HOST` or `github.com`, never the host from an ask or exported tokens.
Merge queues, classic branch protection (unless `merge.classic_protection` is `evaluate`), and unreadable
or unsupported branch rules are refused. With `evaluate`, classic protection is read with the merging
identity, which needs repository admin access, and is refused unless every rule can be proven.
A merge does not update the tracker directly; its usual GitHub observation records the result.

With verified sign-in, `--write` also exposes read-only `list_proposals`, `get_proposal` and `list_rules`, plus
form-confirmed `propose_action`, `confirm_proposal`, `decline_proposal`, `withdraw_proposal`, `add_rule`,
`remove_rule`, `share_rule`, `unshare_rule` and `copy_rule`. Trusted-local requests and scoped run tokens
cannot use these tools. Confirmation in the person's own MCP client grants no new permission: it only lets
the client submit the request. For [proposed actions](docs/proposals.md), the tracker separately decides
whether the signed-in actor may apply the pinned action. An agent acting from another channel signs in as
itself to propose, and the addressee signs in separately to confirm. Read visibility is not close authority.
Confirming a plan approval proposal displays and records the pinned plan's assumed decision answers, without overrides.
For [personal rules](docs/notify.md#personal-rules), the tracker still enforces ownership and copy eligibility.

Adapter anatomy:

- Guidance file: tells the agent how to use the connector and where the bundle lives. AGENTS.md is the source, and tools that need their own file point to it.
- Connection: MCP config or CLI on the path, installed by one setup command per tool.
- Session hooks: start, stop, and commit events become report and submit calls. Optional, where the tool supports hooks.
- Git conventions: branch name and Work-Item trailer. Required for every tool. This is the fallback sync path.
- Conformance test: runs a fake item end to end through claim, report, flag, and submit. A tool is supported only when it passes.

Tool matrix (all Unverified, check before committing):

- Claude Code: CLAUDE.md that imports AGENTS.md. MCP, with hooks for session events. Check hook coverage for heartbeat and stop.
- Codex: AGENTS.md directly. MCP or CLI. Check background session lifecycle.
- Copilot agent: AGENTS.md or its own instructions file. MCP or CLI depending on the surface. Check which surfaces allow tool servers.
- Antigravity: AGENTS.md or its own rules file. MCP or CLI. Check rules file format and hook support.
- Any other tool: AGENTS.md, CLI plus git conventions only. Must pass the conformance test.

## 11. Routing between local and cloud

Signals, cloud vs local:

- Spec quality: a clear slice with testable acceptance criteria points to cloud. Ambiguous work needing back and forth points to local.
- Environment: reproducible in a clean container points to cloud. A private network, local services, or special hardware points to local.
- Secrets and data: none beyond what the sandbox may hold points to cloud. Credentials or data that cannot leave the machine points to local.
- Size and duration: long or highly parallel points to cloud. Short, exploratory, or interactive points to local.
- Tier: tiers 0 and 1 point to cloud. Tiers 2 and 3, where a person is close to the work, point to local.
- Engineer availability: away or at capacity points to cloud. Present and wanting to drive points to local.
- Cost: compute budget remaining points to cloud. A tight budget with a local seat already paid for points to local.

Rules:

- The orchestrator suggests a route at plan approval. The engineer can override it and the choice is logged.
- Hard limits beat preferences. Local-only data never goes to cloud. Tier policy can require a human nearby, which forces local.
- Work can move either way. [`metronome handoff`](docs/runners.md#hand-off-to-another-runner) moves a person's
  Ready, Planning and Executing items by changing assignments, and take-back restores the earlier assignments.
  With `--release-running`, the person's source claims go through the normal release path: released execution
  slices stall and, if not reclaimed, park while keeping their branches.
- Signed-in people can preview either decision without writing or running housekeeping: use
  `GET /v1/handoffs/preview?from=&to=&workstream=&release_running=` (no note) or
  `GET /v1/handoffs/{id}/take-back/preview`. The previews list candidates and skips, apply the same
  selection and permissions as the writes, and reject run tokens.
- On `POST /v1/handoffs`, optional `expected` pins the item and run ID sets; on
  `POST /v1/handoffs/{id}/take-back` it pins the item set. After housekeeping the tracker returns 409
  if the set differs, without committing any handoff changes. Housekeeping events are independent.
  A conditioned handoff stores its normalized arguments and expected IDs on each handoff event,
  including run releases. A conditioned retry must match the recorded request and full event set;
  a conditioned take-back retry must match the original handoff ID and restored set. Release-only
  handoffs create no handoff ID. Omitting `expected` keeps the CLI write behavior.
- Unclaimed eligible work: if nobody pulls it within a set time (one working day proposed, Default) and the policy allows, the orchestrator claims a free Execute slot for a cloud runner. It never exceeds the Execute limit.

## 12. Status of defaults and open items

Automated merge installation permissions remain **Unverified**; mocks establish behavior, not live
App grants. Attempt/result events are forward-only. Older binaries cannot replay the new auto-merge
events: back up before upgrading; rollback requires restoring the pre-upgrade backup and loses later
events. Upgrade standby readers before enabling this policy.

Default (validate):

- Tier 0 hold length before auto-merge: Default 10m (`merge.auto_merge_delay`).
- WIP limits 10, 3, 5, 8, 2, per workstream, and 2 PRs in review per approver. Validate by watching idle time and queue age for a month.
- Fixer pass cap of 3. Track how often a third pass succeeds.
- Tier downgrade after 20 clean releases. Compare with rollback and escape rates.
- Review-cost ceiling of 400 changed lines per slice. Compare with review time and changes_needed rate.
- Human audit sampling at 20% of tier 0, 10% of tier 1 and 10% of plan-gate approvals. Lower a rate only
  after a month of audits with no escaped defect for that change type.
- Recurring-finding window of 30 days and a second occurrence as the trigger. Watch how many learning items
  produce a rule rather than a one-off fix.
- Unclaimed work timeout of one working day. Measure how long eligible items wait today.
- Rework outranks new pulls. Watch whether new work starves.
- A claim reserves a Review slot. Watch for Execute capacity idling while reviews are slow.
- Tier to policy mapping is a draft. Check against real rules files.
- Review-feedback size budget: 100 entries × 8 KiB on page one, 100 entries × 1,000 runes in overflow;
  further brief pages read GitHub live, up to 100 entries × 8 KiB per page. The overall bundle size budget is still open.

Open (decide):

- Heartbeat and lease length, and the stall timeout.
- Bundle size budget for layers other than review feedback.
- Merge order across repos for items with several PRs.
- Whether plain comments arriving during running rework should trigger again on their own.
- Whether and how operators should moderate another person's notification rules. Removal is owner-only for now.

Unverified (check):

- Per-tool support for MCP, hooks, and background sessions in each tool above.
- Whether any hosted policy-file approver can run advisory-only, report a tier, and fit data-retention constraints.
- Board redirect sign-in against a live issuer: that `prompt=none` returns `login_required` or
  `interaction_required` to the callback without showing any UI.
- That the issuer accepts a public-client PKCE code exchange with no client secret and the exact `redirect_uri`.
- The `aud` and `azp` shape of the issuer's ID tokens for the board client, and that its API access tokens
  never name the board client in `aud`.
- Whether the issuer sends the RFC 9207 `iss` response parameter and honours `response_mode=query`.

### PostgreSQL writer handoff

Several replicas are no longer out of scope for PostgreSQL handoff, but exactly one writer owns the
instance. A standby does not preload state or run loops: it waits for the main session advisory lock,
then cold-replays the log, applies configuration and seeds owners before admitting external traffic.
SQLite and ordinary PostgreSQL opens retain their existing single-writer startup rules.

The Helm chart keeps Recreate and unchanged probes by default. Opt-in `standby.enabled` requires
PostgreSQL without the auth-proxy sidecar (its Service target is not drained), an integer termination
grace of at least 20s, and positive integer `standby.minReadySeconds` (default 5). It keeps `standby.replicas`
desired replicas (default one) with RollingUpdate maxSurge 1/maxUnavailable 0 and passes `--standby --standby-hold` (25s).
The chart requires `standby.hold` to be a Go duration string of at least 1s within Go's duration
range, strictly exceeding `standby.minReadySeconds + 18` seconds (3s drain + 15s release allowance).
This minimum budget needs extra measured startup/replay, controller and admitted-write headroom.
First upgrade to a compatible image with standby off (a Recreate interruption), setting termination
grace to at least 20s on that first pod, then enable standby. The terminating pod uses its own grace.
Deployment rollout completion can precede completed takeover: verify the replacement pod directly
for `/readyz` JSON `status: ready` and a safe application read, including after compatible rollback.
A replay/configuration/owner-seeding failure after the incumbent is removed is an outage;
maxUnavailable 0 protects against candidate failures before Kubernetes Ready, not afterward.
Minimum readiness delays old-pod removal, not Service eligibility, and consumes the request hold;
raise hold with it (for example 12s readiness/40s hold with at least 42s client/ingress budgets).
Continuity requires measured B routability before A's stale routes end, and removal before A's drain
ends. Increase minimum readiness if addition propagation needs more overlap; it cannot fix excessive
removal or replay latency.
The 30s default grace is unchanged; SIGKILL at expiry releases the session but may lose in-flight
responses. Increase grace for admitted-write bounds and cleanup. A standby-off chart rollback is a
Recreate interruption; an image-only rollback to a binary rejecting standby flags stalls while the
incumbent serves. Compatible historical rollback still needs stored-format and persisted-read/write
evidence. With `auth.board_durable_sessions` on, board sessions live in the store's `board_sessions`
table and transfer with the writer lock; with it off they remain replica-local. Pending device/redirect
flows are always replica-local. The executable
staging procedure and routing/latency limits are in [Kubernetes](docs/kubernetes.md#standby-rollouts-postgresql-only).

Keys are FNV-1a hashes of `metronome:<schema>` (main), `metronome-handoff-v1:<schema>` (shared session
marker), and `metronome-gate-v1:<schema>` (gate). A writer with positive drain takes the marker before
main; append and schema setup take the exclusive transaction gate. A candidate takes the shared gate
before establishing its read-only repeatable-read snapshot, checks the target schema and known event
types, and verifies any main holder has the marker on the same PID before trying main. It releases the
gate between attempts and repeats compatibility checks in a fresh exclusive-gated transaction under
main before create-only setup. Resolve the target schema once; qualify catalog lookups and DDL so
later search-path schemas cannot supply the target tables. Check the complete stored type set on
every attempt and again under main, rather than trusting an unchanged sequence watermark: old rows
can change without advancing max(seq). Each attempt holds the shared gate during the full scan, so
cooperating appends wait for it. Attempts retry after 100ms plus check time; scan cost grows with the
log and may delay incumbent writes throughout a long standby wait. The 2,000-event rehearsal provides
evidence at that scale, not a general throughput bound. Recognized event types come from the replay
dispatcher, so supported additions cannot be omitted from a separate compatibility list. Retain
relation locks through validation/setup; no DDL precedes the successful
under-main check. The unsigned high/low halves of bigint keys match `pg_locks` with `objsubid=1`;
marker detection uses the actual main holder PID and requires no monitoring or superuser role.
Advisory locks protect cooperating writers, not arbitrary ungated DDL. Future format changes require
a durable gated compatibility barrier rejected by older candidates, including under main; a future
`event_format_raised` event must reach the ordinary `matchRules` path in `events.go`, before any
writer uses the new format. Do not copy a switch arm that returns early. A marker advertises the
handoff protocol, not schema or payload compatibility; cold replay can still refuse invalid data.
The fresh check catches ungated changes committed before it; arbitrary concurrent SQL outside
the protocol after validation is outside this guarantee.

### Permanent warm standby (`standby.replicas` above 1)

With `--standby` and `--advertise-url`, a standby is permanent: it keeps waiting for the writer lock for as
long as the writer lives, so an instance can keep two replicas through node evictions. Exactly one process
holds the writer lock and appends; every other replica is a standby and never appends.

Each process that holds or waits for the lock publishes where it serves HTTP. The writer stores its
`--advertise-url` under the lock (the chart passes `http://$(POD_IP):7340`; `serve` brackets a bare IPv6 host,
so an IPv6 pod IP publishes `http://[addr]:7340`), and a waiting standby reads it. The address is carried in
the lock connection's `application_name` as `mtr-writer=<url>`, or `mtr-w=<url>` when the longer prefix would
pass PostgreSQL's 63-byte limit (a full-width IPv6 pod IP), so an advertise URL may be up to 57 characters.
Advertisements are not authenticated, so `serve` refuses an advertise URL, and a standby ignores an
advertisement, whose host is not a loopback, private (10/8, 172.16/12, 192.168/16, fc00::/7) or shared
(100.64/10) IP address or a `.svc`/`.cluster.local` name. Pods whose IPs are public (for example global unicast
IPv6 pod networks) cannot run more than one replica.
A standby forwards each board, API, CLI and MCP request to that writer unchanged and returns the writer's
status and body. A forwarded request carries `X-Metronome-Forwarded`, and a standby never forwards a request
that already carries it, so two standbys that disagree about the writer cannot loop a request. The standby does
not authenticate on the writer's behalf; the writer authenticates the forwarded request as it does a direct one.
When the writer stops, a request that the writer answers `503` with `X-Metronome-Unavailable`, or that cannot
reach it, is held for up to `--standby-hold` and replayed against the next writer, or against this process once
it takes over. If the hold expires the answer is `503` with `Retry-After: 1`. A `SIGTERM` or a dropped connection
on the writer starts the takeover. To replay a request the standby buffers its body: a body with a
`Content-Length` of at most 1 MiB, while fewer than 32 other bodies are buffered. A body without
`Content-Length`, over 1 MiB, or past that buffer limit is streamed to the writer once and is not replayed; a body
the client does not finish sending within 10s gets `503` with `Retry-After: 1`. Once any of a request may have
reached the writer, a failure without a response leaves its outcome unknown. Only `GET`, `HEAD`, `OPTIONS` and
`TRACE` requests and requests carrying `Idempotency-Key` (which the writer deduplicates) are then replayed; any
other request gets `502` `bad_gateway` ("it may have been applied") with no `Retry-After`, and the client must
check before retrying. A writer's `503` with `X-Metronome-Unavailable`, or a failed dial, proves nothing was
applied, so a buffered request is then held and replayed whatever its method; a streamed one is answered `503`
with `Retry-After: 1` instead. Without an advertised writer (for example a writer
started without `--advertise-url`) a standby holds requests as before.

While waiting, a standby runs the full schema and event-type check once per connection, then reads only the
lock table, the recorded schema version and the types of events appended since the last sequence it saw (a
primary-key range without the gate), so a long wait adds no per-attempt `SELECT DISTINCT type FROM events` and no
gate contention with appends. A schema version change reruns the full check. A newly appended type this build
cannot replay (a forward-only type from a newer writer) ends the wait at once rather than when the writer goes
away, so an older standby does not stay ready behind a writer it could never succeed. The full check still runs
again before takeover. A standby that loses its database connection reconnects with backoff (0.5s to 10s) and
keeps waiting, and keeps forwarding to the writer it last saw meanwhile;
only errors that waiting cannot clear (an incompatible schema, a SQL error other than a connection or server
availability class) end it. Readiness is unchanged: a waiting standby reports `200 standby`, and `draining` and
`fenced` remain `503`.

Without `auth.board_durable_sessions`, board sessions are held in memory by the process that signed the user
in, so a request forwarded to the writer signs in on the writer, and a takeover signs board users out. With it
on, sessions live in the store and the new writer honours them.

Readiness is 503 starting, 200 standby after compatibility, 200 taking_over after acquisition, 200
ready after startup, and 503 draining or fenced. After configuration and owner seeding, startup
reconciles stored loops (registering them in health and starting their supervision) and registers the
stored source reader before publishing the complete handler in one Ready transition. Configured
loops start after Ready. Bootstrap keeps the source reader unavailable to local management calls.
External requests wait through standby and takeover for up to `--standby-hold` (25s), before
authentication; timeout or failed startup returns 503 with `Retry-After: 1`. The rollout client latency
budget is 27s. From observed candidate 200 readiness, measure M until incumbent SIGTERM and P until
candidate routability; S is the post-signal stale-route overlap. The supported routing condition is
`P <= M + S` and `S < drain`.
The default `--drain-delay` is 3s; a signal marks readiness draining immediately but serves ordinary
requests during that interval. Parent cancellation does not add a drain. The shutdown budget is 15s
after drain: stop HTTP admission, shut down HTTP (up to 5s), finish admitted handlers, cancel and join
loops, close store admission, release main then marker, and close the session. Already admitted
appends must finish, while queued appends after admission closes fail with `ErrReleased`. Deadline
expiry closes store admission atomically, without waiting for its mutex; it does not close the
connection beneath a transaction. The 15s budget is a graceful orchestration budget, not an absolute
exit limit: a previously admitted append may finish within its existing 30s cancellation-independent
transaction bound, followed by bounded release/close. Loop joins end at the graceful deadline,
reporting overdue loops and continuing to release. Release takes the store mutex, so admitted
appends finish before unlock without an unbounded wait for unrelated loop work. Stop/join the
watchdog before explicit main unlock (which must return true), then shared marker unlock, then
session close. A 2s watchdog
detects idle session loss; if safe reconnect cannot recover exclusive ownership and the same log,
fencing preempts drain, cancels loops and exits nonzero with an error wrapping `store.ErrFenced`.
Pending device and redirect sign-in flows are replica-local and do not transfer. Board sessions are
replica-local too unless `auth.board_durable_sessions` is on, when the new writer honours them.

## 13. Build order and how to work

Build order:

- 1 Tracker and claim protocol: work items, leases, WIP slots, the needs-human flag, a CLI, and sync from git and CI events.
- 2 Review contract: wrap the existing rules-gated approver behind it in shadow mode so Review reports into the tracker.
- 3 Context resolver: serve the bundle and the authored-over-generated precedence for local and cloud.
- 4 Pilot with one team: two adapters that pass conformance, one cloud runner, one repo. Tune the defaults, then widen.

For the proof-of-concept, start with steps 1 and 2 only.

How to work:

- Vet first. Before building, list contradictions, missing pieces, and anything that cannot be built as described, and propose fixes.
- Verify the unverified. Where you can check a claim on this machine, such as a tool's MCP or hook support, check it and record the result.
- Keep the principles intact: agents propose and the tracker decides, rules decide approvals, authored beats generated, and incomplete is never clean.
- Record decisions as you go: in this spec when they change behaviour, otherwise in the PR description. Ask the human when this spec does not answer something.

## Workstream retirement (Decided, 2026-12-07)

An instance operator may archive a named workstream with `POST /v1/workstreams/{name}/archive`
and unarchive it with `POST /v1/workstreams/{name}/unarchive` (empty JSON objects). Owners alone,
run tokens and board-session writes are refused with 403. The implicit `default` cannot be archived.
Archive conflicts while there is open work (Plan, Execute including Review, awaiting or active Release),
an open ask, a pending action proposal, any stored source, dispatcher or publisher (including paused ones), or an
instance-file declaration. All blockers are reported together; refusal records nothing.

One atomic `workstream_archived` event drops Ready and shelved items, returning sorted `dropped_items`,
and releases the workstream's current ref ownership, including done and already-dropped items. It emits
no item drop publication transitions. Item IDs, stored history, slices, runs and releases remain readable.
Intake, backlog sync and ref-only adoption can import a released ref as a new ID; followed PR identity
and branch checks still apply. Dependencies resolve against the current ref owner and are a live view.
Unarchive records `workstream_unarchived`; it restores visibility and writes, never old items or refs.
Re-archiving releases only refs still owned by that workstream. Active adopt labels remain unique;
archived labels are available for reuse, and a collision blocks unarchive.

Default board/workstream lists hide archived streams. `archived=true` includes both active and archived
streams, intersecting other filters; selecting a known archived stream without it returns an empty 200.
Archived JSON entries add `archived` and `archived_at`; active entries keep their existing shape.
Fresh repeated archive/unarchive requests conflict; exact Idempotency-Key retries return the original
result with `duplicate=true`, including dropped IDs, bound to actor, target and operation.
Archived streams reject creation, intake, adoption, asks, assignments, owners, members, groups, settings
and rule writes with 409. Standalone publisher batch/advance remain available to drain old transitions.
Serve preflights every instance declaration against inclusive stored state before applying any writes;
an archived declaration fails startup naming the workstream.

CLI equivalents are `workstream archive NAME`, `workstream unarchive NAME`, `workstream list --archived`
and `board --archived`. MCP `list_work` accepts `archived: true`; `get_item` and browser `/items/ID`
fall back to an inclusive board only after a successful primary miss. The browser keeps the overview
and rail filtered and renders historical details read-only. Existing authentication and recent-history
bounds apply: in `roles` mode archived ownership alone no longer grants BoardActor access; operators
and owners of other active streams remain eligible. Open-mode sessions retain verified read access. Anonymous reads expose archive metadata and history. Archiving
is not a confidentiality boundary and adds no board-cookie access to run/release history endpoints.
Both archive events are forward-only; unarchive cannot restore compatibility with older binaries.
See operations for pre-upgrade backups, rollback and publisher handoff before ref reuse.

## Repository identity changes

An instance operator can record a followed repository's transfer or rename with
`metronome [--request-id ID] repo rename [--json] FROM TO`, or
`POST /v1/repos/rename` with `{"from":"acme/app","to":"beta/newapp"}`. The management
route calls `Engine.RenameRepo` and emits `repo_renamed {from,to}`. Complete owner/name
pairs are required; case-only moves are invalid (400). Unknown/already-renamed sources and
already-followed destinations conflict (409). An exact same-actor request-ID retry returns
200 with the original result and `duplicate: true`; key reuse with different arguments or
actor conflicts. Workstream ownership alone does not authorize rename. Non-operators,
run tokens and board sessions receive 403; unauthenticated requests receive 401 when OIDC
is enabled, including with anonymous reads. No MCP tool exposes this operation.

Before transferring on GitHub, stop external loops and restart the API on a maintenance
configuration on every replica and standby that omits file intake/publish/manager,
`github_poll` and affected connector profiles (or registered intake commands). Stored sources
remain saved but stopped with resolution errors; omitted file loops are absent from the new
process's health. Confirm external process exit
separately. Require HTTP 200 with `"status":"ready"` from the active writer's `/readyz`;
standby/taking_over HTTP 200 responses do not establish writer readiness. Keep dispatch paused.
An empty GitHub connector allowlist is invalid. Before moving/recreating a project, save a complete
issue identity/Rank (including unranked)/optional Status inventory, Ready order and `last_seq`.
If intake records destination-named linked PR references before rename, the destination is
already followed: rename returns 409 `destination repository is already followed` without
partial changes. Stop writers and restore the pre-transfer backup with loops disabled before
retrying; reconcile the GitHub move separately. Do not delete events or force a reverse rename.

Replay rewrites structural repository and issue/PR ref identities, dependencies, stored
source/publisher targets and cursor keys. Changed stored sources receive a new revision so
supervision replaces their loops. PR identity, head generation, approvals, review/merge holds
and item IDs remain continuous. Case-insensitive aliases canonicalize subsequent old-name
facts and alternate-case destination spellings, including review-read coverage generations.
Auto-merge holds and vetoes follow the canonical repository identity without resetting hold
deadlines, generations, approval evidence, manual-head pins or veto reasons. Alias facts use
the same live approval verification and expiry checks as canonical facts.
Forward chains are supported. Reverse renames (A to B to A) are unsupported because old names
remain reserved aliases; reusing one would make stale facts ambiguous. Historical event
payloads and free text are not rewritten.

Rename changes tracker state only. Operators own the GitHub move and all configuration
updates: connector allowlists, github_owner/App installation (including the configured
installation ID in limit mode), poll adoption repos, fork mappings, team routes, file-declared
workstreams/loops and runner remotes. Connector allowlists remain strict: unchanged config
refuses a renamed stored source and supervision reports a disabled loop in health. Restart
with updated config to resolve the new stored targets and paired publishers. A transfer does
not move a project: App-backed pairing requires a project under the destination owner, an
updated project allowlist and a full-params `source set` to select it, or removal of the project
selection and loss of that integration. Populate the destination from the saved inventory, preserve
numeric Rank/unranked values and map optional Status names to destination option IDs; verify a
complete export against the inventory before selecting it. Restore updated configuration and all
four file loops (intake, publish, manager, github_poll) on every replica and standby, with dispatch
still paused. Compare Ready order against the pre-transfer baseline and inspect subsequent events
for unexpected rank updates or duplicate additions; positional intake ranks alone can hide loss.
Only a user token authorized for both owners can retain the old-owner project; explicit
`github_owner` grants no cross-owner permission. Off-log publisher state is not migrated;
ref-keyed state may cause one duplicate PR-link comment per linked issue and repeat assignment
or Project Status work once.

`repo_renamed` is **forward-only**: an older binary fails replay with an unknown event type.
Back up before a rename and upgrade all readers first. Rollback requires stopping writers and
restoring a pre-rename backup with compatible binary/config, losing subsequent tracker events;
GitHub and operator configuration must be reconciled separately. Follow the seven-step
[transfer runbook](docs/operations.md#repository-transfer-or-rename).

### Central engine permission enforcement (I150.2)

Sections 4, 5 and 10 use the same current-role permission predicates across API, CLI, MCP, proposal
confirmation and Slack. In sign-in mode contribution requires an operator, this workstream's owner or
`State.IsActiveCollaborator`; file members and runtime-added RuntimeMembers grant no powers. Checks run
before housekeeping and replay, and permission refusals append zero events. Wildcard claims filter by
contribution and refuse no-role actors with 403. Item-owner plan and release authority requires an active
role, with only distinct named plan approvers exempt from role checks for approval/send-back. Collaborator
status alone does not grant PR approval, merge or management authority. The complete action table and
rollout changes are in [authentication](docs/authentication.md#permission-matrix).

Signed-in CLI `github adopt` records adoption only, including for operators; it does not compose the
contributor action with operator-only GitHub reporting. A supervised poller or explicit operator
`github poll` updates checks and review afterward. Auth-off and trusted local adoption retain immediate
follow-up polling. GitHub review evidence (`/v1/github/review-approvals`) and approval withdrawal
(`/v1/github/approval-withdrawn`) require an operator or trusted in-process loop before housekeeping or replay.
Automated merge start and result recording (`/v1/github/auto-merge-start` and `/v1/github/auto-merge-result`),
including timed unknown-outcome recovery and retries, require the same authority and refuse run tokens.
Start checks authority before reading live approvals and again under the engine lock before writing.

Local-loop context is attached only after run-token authentication for trusted in-process transport.
It grants enumerated claims, dispatcher callbacks, backlog/publisher and GitHub reporting exceptions;
it never grants management, item-owner authority or HTTP tick. Named intake remains in-process-only.
Non-dispatcher run callbacks require current contribution; bearers also require claimant or workstream
management authority, with propose claimant-only. Revoked collaborator tokens cannot renew leases.

### Board session storage foundation (schema v3)

Memory, SQLite and PostgreSQL implement `BoardSessionStore` independently of the event log.
`BoardSession` contains a SHA-256 `[32]byte` key hash, actor, expiry, positive generation and opaque
byte envelope. Raw session IDs, tokens and encryption keys are not accepted by this contract.
The SQL `board_sessions` primary key is `key_hash` (32-byte BLOB/bytea); `actor` is text,
`expires_at` is UTC Unix nanoseconds (INTEGER/bigint), `generation` is INTEGER/bigint, and
`envelope` is BLOB/bytea, all NOT NULL. Indexes order `(actor, expires_at, key_hash)` and
`(expires_at, key_hash)`. Session writes never append events or advance the event watermark.
This is storage capability only; sign-in, encryption and refresh integration are later work.

Install atomically removes named replacement hashes and rows with expiry <= the supplied now,
reserves room under the per-actor cap 16 and global cap 1024, then inserts generation 1. Eviction
chooses existing rows by `(expires_at ASC, key_hash ASC)` using unsigned byte ordering, actor
first and global second. Expired inputs and collisions with retained hashes fail without changes.
Callers must use fresh hashes for sign-in. Memory copies envelopes on input/output.
Get returns the stored row without interpreting expiry; the later integration handles expired reads.
List returns every row with expiry after the supplied now, ordered by `(expires_at, key_hash)`, with hash,
actor, expiry and generation but no envelope; `serve` reads it to apply the role-holder capacity policy before install.
Conditional update preserves the installed actor, rewrites expiry and envelope only for an existing
hash at the expected generation, and increments that generation. Stale or absent rows return
applied=false without error and cannot be resurrected after delete, replacement, eviction or clear.
Generation overflow is refused. Delete is idempotent; expiry cleanup includes the boundary. SQL clear checks SELECT EXISTS first, then DELETE only if
nonempty, never TRUNCATE, allowing standby ACCESS SHARE locks. PostgreSQL methods serialize on
the writer mutex and check admission, fencing and the event sequence before accessing sessions.

PostgreSQL ordinary setup migrates v1/v2 to v3 without changing event rows (v1 also gains `auth`).
A foreign events table at version 0 or pre-existing auxiliary tables below v3 are refused.
A partial current-v3 shape is refused without repair; the version number alone does not establish
compatibility. The one exception is the session-only v3 shape (both skill tables missing), which a
writer completes at startup and a standby completes when it takes the writer lock, never while waiting.
Current-v3 ordinary setup checks that all required tables exist, with no extra DDL or
session-column inspection; standby validates exact ordered session columns under ACCESS SHARE and never repairs or migrates v1/v2. An empty standby
creates metadata version 3, events, board_sessions and indexes, skill_blobs and
skill_verified_pins together.

Upgrade order: take a backup, stop all v2 writers, start a v3 writer without `--standby` to migrate,
then start v3 standbys. Older binaries' existing `setupPostgres` version > postgresVersion and
`checkStandby` *version != postgresVersion checks enforce refusal of v3; in-repo tests exercise
the current binary, not old release code. Operations documents a one-time previous-release refusal
rehearsal. Rollback requires the pre-upgrade backup and loses later writes; changing version rows
is not a rollback. PostgreSQL needs SELECT on board_sessions always, DELETE for nonempty clear,
and INSERT/UPDATE/DELETE for durable session writes. Schema CREATE normally makes a writer the
table owner; a pre-created SELECT/INSERT-only table fails at the first durable write.
`migrate-store` copies events and verified skills, excluding sessions. Whole-database restores revive stored
sessions until expiry or encryption-key rotation when durable sessions are enabled.

### Fixing forward from a failed release

A failed release report raises a decide ask for the item owner. The ask offers four choices, picked with
`metronome answer --choice CHOICE FLAG TEXT` (API: `choice` on `POST /v1/flags/{id}/resolve`):

- `run-again`: the check runs again. A plain answer with no `--choice` means the same, exactly as before.
- `fix-forward`: adds a follow-up slice to the same item (also `metronome --request-id ID release fix ITEM --reason TEXT`,
  API `POST /v1/items/{id}/release-fix`).
- `release-done`: finishes the release by hand, like `metronome release-done`.
- `drop`: drops the item.

In Slack, the Answer button on the failed-release ask opens a modal with a menu of the four choices (run-again is
preselected) above the text field; the menu appears on this ask only, and the engine refuses a choice on any other
ask. A Slack answer follows the same rules and the same request-ID replay as any Slack answer, and records the
Slack decision audit. The board shows the commands rather than a button.

The text is recorded as the ask's answer, prefixed with the choice for the last three, and appears in
`history.attempts[].failure_resolution`. A failed report now keeps the runner's `evidence` in the attempt as well.

Fix forward adds one slice to the item (`release_fix_forward` event). Its notes carry the failure reason, the
runner's evidence and the owner's text, and it repeats the repo of the item's last merged slice. The new slice goes
through the workstream's plan gate like any other new work, at the item's confirmed tier. When the gate approves
automatically (`never`, or `human-from-tier:N` above the tier), the slice is added and queued at once and the event
records the gate. Otherwise Metronome proposes the slice as an amend to the item and asks the item owner to approve
it; nothing runs until the owner approves with `metronome plan approve ITEM --revision N`, the same approval
any amend takes. Declining it with `plan send-back ITEM --revision N --reason TEXT` sends the amend to a plan
run, which proposes a replacement for the owner to approve. Once approved, the slice goes through execute, review
and merge. When it merges, the item holds a Release slot again; the release brief lists every merged PR including
the new one, and earlier attempts stay in `history`.

**Release slot rule: released.** Fix forward returns the item to Executing and frees its Release slot at once,
handing it to the best-ranked item awaiting release. While the slice is in flight the item counts nothing against the
Release limit. It takes a slot again when the new slice's PR is approved, like any item, and waits as
awaiting-release if the limit is then full. Choosing release-done or drop also frees the slot.

In sign-in mode, `release fix`, `answer --choice fix-forward|release-done|drop`, MCP
`fix_forward_release` and the corresponding API and Slack decisions require the item owner with an active
workstream role, a distinct recorded item approver, or an instance operator. An ask addressee without that
authority may still answer normally or choose `run-again`; collaborator or workstream-owner status alone
never grants the other choices. Slack also requires the matching delivered receipt and addressee. A pending
amend's approver gains no release-decision authority. Run tokens are refused, and trusted local-loop context
alone grants nothing. Auth-off keeps the existing item-owner, named-approver, ask-owner and operator rules.

Current authority is checked before housekeeping and request-ID replay: a revoked item owner gets 403 with
zero events even on a formerly successful retry. An authorized same-request-ID retry adds no second slice;
a new request ID after the item has left the failed release is refused with a conflict. Fix forward is refused
while the item has an amend in progress or another open ask (for example a dropped-PR merge flag), so resolve those first. It is also refused with a conflict while any slice of the item
holds an auto-merge hold or a running attempt. A release runs only once every slice has merged or dropped, which ends
any hold or attempt, so this refusal guards against state no current command produces; the new slice starts with no
hold and the usual veto and hold rules apply to it. The event is
forward-only: logs written before it replay unchanged, and old failed-release asks keep working with any answer.
The board's next-step line for a failed release shows the `answer --choice` command and names the four choices; MCP offers `fix_forward_release`.
