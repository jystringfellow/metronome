# Decisions and open questions

This file records what was decided about Metronome, what the review of SPEC.md found, and what was still open,
up to 2026-12-02. It is frozen and takes no new entries. Decisions that change behaviour now go into SPEC.md
and the docs, and each PR records its other decisions and open questions in its description.

## Agent decision (2026-12-02): Clear your inbox over MCP (I76.1)

- Implement F140 and F147 for the local stdio connector. `my_inbox` is always available; `--write`
  opts into `answer_ask`, `approve_plan`, `send_back_plan`, `sign_off_release` and `merge_pr` only for
  a person's session without a runner, run token or held run. Existing lifecycle privileges are unchanged.
- Return a form in `InputRequests` and pair it with `RequestState`, not a direct `Elicit` call. The SDK
  bridges the form on 2025-11-25 and the client handles the round trip on 2026-07-28. A single-use,
  ten-minute nonce binds the tool, arguments, actor, displayed message and pinned state. Acceptance
  requires boolean `confirm: true`; no form capability, a decline, or cancellation cannot write.
- Re-read the pinned target after consent. Approval and send-back POST the displayed proposal revision;
  an answer or sign-off POSTs the flag ID and its owner. The tracker checks these optional preconditions
  inside the command. Conditioned replays need a matching actor, action, target and revision or flag
  owner. A flag closed without an answer cannot replay as an answer. Omitting a precondition preserves
  existing API behavior.
- Use only `GH_HOST` or `github.com` and the person's cached `gh` login. Do not derive a host from an
  ask or pass GitHub tokens or `METRONOME_*` settings to `gh`. Recheck the same ask and PR, require
  live approval and green checks at the full recorded head, and pin the head in the merge PUT. Choose
  the first of merge, squash, then rebase allowed by every applicable pull-request rule and by the
  repository. Refuse merge queues, enabled classic branch protection, and unknown queue/protection
  status. Leave the tracker update and ask closure to the poller.
- The `gh pr view`, branch rules, branch protection and GraphQL fixtures use read-only captures from
  public GitHub with neutral identifiers and a normalized ready PR. The merge PUT response is simulated
  from the documented shape and a read-only merged PR record; verification never sends a live merge PUT.

## Open (2026-12-02): Send back a pending plan over MCP

- The tracker and CLI can decline a pending plan (I85.1); supporting it in MCP is a follow-up. The MCP
  tool only sends back unclaimed, automatically approved plans and does not change the tracker
  requirement for human approval after a send-back.

## Decided by the maintainer (2026-12-02): F130 a merge during rework is recorded

- When the recorded PR of a slice waiting for rework (queued or stalled) or being reworked by a run
  merges and GitHub names the merger, Metronome returns the slice to review at the merged head,
  records approval by the merger, then records the merge, regardless of checks. An active rework run
  closes as superseded. Flagged slices and merges with no named merger stay report-only.
- This narrows the 2026-11-26 and 2026-11-27 rules against recording merges during rework, the
  2026-11-28 "running rework is unaffected" rule and, for merges only, the 2026-11-28 rule that a red
  or unchecked head leaves the slice in rework.

## Agent decision (2026-12-02): recording a merge during rework

- Record the entire merge in one `PRMergedWith` command; `PRMerged` delegates without PR identity.
  For queued or stalled slices with a new green head, emit `pr_opened`, green `checks_completed`,
  `rework_fixed` by the pusher, `pr_approved` by the merger, then `pr_merged`. Otherwise emit
  `run_closed` with reason `superseded` if running, `pr_opened` if the head moved, and `rework_merged`
  to return the slice to review without asserting green checks, then `pr_approved` and `pr_merged`.
  The approval moves slots as usual; `item_done` may follow the merge. The superseded close clears
  the slice run without changing its status before `rework_merged`; later commands for the run conflict.
  `rework_merged` enters review like `rework_fixed`, so it starts a review wait key, and the approval
  and merge in the same command end that wait at once.
- A supplied repo or number must match the recorded PR in every status; a supplied head must match
  in `pr_open`, `in_review`, and `approved`. A merge during rework requires repo, number, head and
  merger; refusals are conflicts. Matching or omitted identity keeps repeat merges idempotent.
- The merge request carries `pushed_by` and `checks_green`, exposed as `--pushed-by` and
  `--checks-green`. The poller sends a single `merged` action. For non-adopted rework slices eligible
  for this rule, it looks up the recorded PR by number when branch lookup does not find it, using
  that snapshot only if merged. A lookup error is reported without recording anything for the slice.
- On 2026-12-02, clarified the lookup diagnostic: ordinary failures name the slice and the recorded
  repository and PR number. A missing GitHub App installation keeps its once-per-repository note.
- On 2026-12-02, with I74.1 merged from the base, keep `commands_from` for submissions only;
  `pr_opened` during a rework merge leaves it unset.

## Agent decision (2026-12-02): submit-time review command floor (I74.1)

Record `commands_from` when deciding `pr_opened` for a submitted slice, using its submit time. Other PR
openings clear the field. Replay copies the recorded value without deriving it for older events. For fix
commands only, use the earlier of the usual head-or-rework cutoff and the later of submit and last rework.
The cutoff is exclusive. Plain comments, quiet periods, and Request changes (including its brief) are
unchanged. A bare command with no other brief entries gets one empty-text entry.

Report trusted, unhandled commands skipped at the cutoff once per slice and comment in a poller process,
excluding commands at or before the last rework and reviews acted on through Request changes. The note
omits the body, records no event, and can appear again after a restart.

## Agent decision (2026-12-02): required AI reviewers and fallback approvers (I64.1)

- Store `required_ai_reviewers` as normalized GitHub bot logins and `fallback_approvers` as sorted,
  deduplicated, exact Metronome identities validated as both actors and identities. Both default to empty,
  including when replaying older review settings events. Fallback approvers are stored for ownerless items;
  a later slice uses them for notices.
- `required_ai_reviewers` grants no rework trust. `CanApprove` excludes those logins and `trusted_bots`,
  regardless of case or `[bot]` suffix. `PRApproved` rejects them with a conflict, and the poller filters
  them before choosing an approval in both `follow` and the review-source `reviewActions` path, including
  recovered rework. Standalone `Reconcile` and `ReconcileWith` use default review settings.
- No legacy recovery is promised for slices already approved by a bot. Merge before approval remains
  unchanged: the merger is recorded as approver. For a merge ask, `mergeReadinessBlocker` requires an
  approved slice, a non-empty head matching both the recorded PR head and approved SHA, recorded green
  checks, and every item slice approved or merged. The item must not be awaiting release and, if it needs a
  release slot, must be releasing and hold that slot.
- 2026-12-02: merged main (I71.1 wait notifications) into I64.1; notify does not yet read
  `fallback_approvers` — wiring it is left to I64.2.
- 2026-12-02: merged main (workstream settings need an owner or operator) into I64.1;
  required AI reviewers and fallback approvers are review settings, so changing them needs workstream
  management permissions like the rest.

## Open (2026-12-02): review-ready notices (I64.2)

- The production approval selector is covered in I64.1. The read optimization must preserve existing rework
  behavior; positive proof of readiness and suppression of repeat notices on unchanged polls carry forward
  to I64.2.

## Agent decision (2026-12-02): workstream settings use management permissions

- Changing workstream limits, adopt label, run-as identity, merge, planning repositories, release and review
  settings now uses workstream management permissions, like the plan gate, sources and dispatchers: a
  workstream owner or instance operator, never a run token. Refusals return forbidden (HTTP 403) and write
  nothing. Old logs replay unchanged.
- Why: any authenticated actor could previously change these through `POST /v1/workstreams/{name}/...`.
  That let an unprivileged actor change the identity remote work runs as, the merge rules, the release
  policy and the review settings, including which bots are trusted to trigger rework.
- Their events join workstream management for request-ID replay: an ID first used for a settings change
  cannot be replayed through a non-management command or another workstream. An ID first used for an
  ordinary command and repeated on a settings change returns the earlier result and changes nothing.
  Like other management commands, a settings change no longer runs a tick before it applies.
- `serve --config` still applies the file's workstream settings at startup without making the instance actor
  an owner or operator. The service marks its own in-process configuration requests; HTTP callers cannot.
- With sign-in off and no operators, a workstream without owners, including `default` unless the file seeds
  owners, refuses settings changes. Add an `operators` entry to allow them.

## Agent decision (2026-12-02): notify people about waits (I71.1)

F129 numbering follows the product decisions in this slice's criteria:

1. F129(1): Run one operator-configured, supervised notify command per workstream.
2. F129(2): Tell the addressee of each open owned ask and the distinct named approvers of slices in
   review, falling back to the item's approver and then owner when no approvers are named.
3. F129(3): Tell once per wait and person, record it in the event log, and do not send reminders.
4. F129(4): Require a strict ID-only report and record it all or nothing.
5. F129(5): Keep message bodies, delivery targets, credentials and child output out of events, health
   and logs. Notification event payloads contain only wait keys and persons.
6. F129(6): Strip Metronome and GitHub credential settings; the command is trusted, not sandboxed.
7. F129(7): Only operators can configure or disable delivery in the instance file. No HTTP configure
   or suppression route is available.

- A review key includes the event sequence at entry into `in_review`, set by `pr_ready_for_review`
  or `rework_fixed`, not a head-only `pr_opened` update. A pair ID is `n-` plus the hex SHA-256 of
  the wait key, a NUL byte, and the person.
- Record exactly the issued pairs, using historical workstream membership even after a wait ends or
  a slice disappears. The tracker retains the last-recorded time, which can go stale when a wait
  with the same key and person becomes active again: it is not re-told. A move to a different
  addressee does produce a new pair; this does not decide when the ask times out.
- Carry failed batches in memory, retaining order for pairs still waiting. Losing carry on restart
  is safe: the log holds successful records, and IDs for pending pairs stay the same. Fit all issued
  pairs under the record body cap using a 768 KiB JSON budget; skip identities or single pairs that
  cannot be recorded.
- Kill the command process group on report overflow. Strip the `METRONOME_CREDENTIALS` key itself
  rather than inheriting the usual `none` marker. A trusted command can still load credentials from
  disk with its service account's permissions.
- `waits_notified` is forward-only. Restore a pre-upgrade backup to roll back after recording it.

## Open (2026-12-02): notify follow-up

- Reminders, real delivery channels, a told-at display, stored notifiers, stderr exposure, and a
  persisted carry for restart-stable retry ordering.

## Agent decision (2026-12-01): built-in paired connectors

- Run built-ins as child invocations of Metronome, not provider calls in the server. Validated
  built-in options use `--flag=value` argv with no shell; this is safe for the fixed flag parsers and
  does not relax the env-only rule for arbitrary registered commands. On replacement or removal, stop
  both halves, including their local provider subprocesses, before starting either replacement.
- In built-in loop health and logs, mask the self-exec prefix and flag values, including local WIQL
  paths. Leave fixed subcommand words visible so ordinary summaries remain readable.
- Profiles bind the actor, claim instance, allowed repositories/projects, GitHub App owner, Azure
  organization, assignee/process and any local WIQL paths. HTTP bearer values are read from configured
  environment names, never saved as parameters. HTTP bodies are limited to 16 MiB and 30 seconds; check
  every redirect against the prefixes, refuse downgrades and strip authorization on origin changes.
- Record the resolved target in source settings and item intake events. Shelve old-target Ready work
  on a target change or recreation; keep held work and unique refs but exclude them from the new pair.
  HTTP is intake only and has no stored target identity.
- Use `workstream/name@target` for paired publisher cursor and state. Legacy events without a target
  keep `workstream/name`. The source publisher routes are in-process only and use the loop revision
  fence. A pair has two health rows; a configured name clash disables both.
- An explicit execution-run drop releases the external claim only for the matching stored pair, and
  only if no sibling slice still holds it. Keep the slice stalled and resumable, keep its local
  slots, and leave provider workflow state and links alone. Legacy publishers and lease expiry keep
  `stalled`; do not rewind acknowledged cursors to replay cleanup.
- 2026-12-01: In paired-source tests, propose hand plans as a different actor from the owner who
  approves them. PR CI tests the merge with `main`, where hand proposals require separate approvers.
- 2026-12-02: Count resolved connector actors as intake actors for owner changes. Paired readers
  use the publisher's assignee to exclude its assignment on items with their own claim marker.
- 2026-12-02: Pass the configured GitHub assignee to intake even when publishing is disabled.
- 2026-12-02: Exclude the GitHub Project from intake identity so project edits preserve Ready items.
  Key publisher cursors and state by a separate target that includes the project.
- 2026-12-02: Hide raw item targets on the board; use a short SHA-256 target ID for intake snapshots.
  Keep raw targets in events for replay.
- 2026-12-02: Normalize combined GitHub targets in older source and item events on replay, without
  changing event payloads or the original publishing cursor key.

## Open (2026-12-01): connector follow-up

- Should removing a source shelve its Ready items? Should an HTTP URL edit orphan previously imported
  items? Should GitHub accept multiple labels or OR selection? The distributed-claim race is unchanged.
- Should a workstream refuse two stored sources that resolve to the same target? Today each publisher acts only on its own items.
- The hosted CI matrix and PostgreSQL job execution on the reviewed head remain pending. Local
  PostgreSQL was unavailable; package and container registry downloads returned HTTP 403.
- Tier-3 gate evidence remains pending: staged UAT against approved targets, rollback rehearsal,
  two human approvers including a domain owner, and the repository approver's verdict for the reviewed
  head. Maintainer confirmation against the original F78 wording remains open.

## Agent decision (2026-12-01): who may change owners through intake

The owner-change review (PR #121) found that an intake caller could bypass manual owner permissions,
and that intake could mistake publisher assignments and configured fallbacks for source changes.

- Intake applies source owner changes only for the resolved instance actor, configured intake loop
  actors and operators. For anyone else, keep the owner, report a note and apply other intake updates
  as before. With authentication off, actor identities are still self-asserted.
- Mark fallback owners with `owner_defaulted`. New items still use the fallback, but it is not a
  source assignment and never changes an existing owner. Old events replay as before.
- Readers exclude the publisher's assignee on items bearing this instance's claim marker. Use matching
  `--instance` and `--assignee` values; GitHub can default to the signed-in login.
- Manual permission refusals return forbidden (HTTP 403), not conflict. Note a difference from the
  last reported source owner when setting the owner by hand, not on each intake poll.
- 2026-12-01, after merging runtime loop management: the instance `operators` list serves both
  workstream/loop management and item owner changes. Entries must be valid identities with no
  surrounding spaces. Registered intake commands' resolved actors count as intake actors; stored
  sources can change owners only for their own items. The item-owner API type is `ItemOwnerRequest`,
  distinct from workstream `OwnerRequest`.

## Agent decision (2026-12-01): changing an item's owner

- `metronome owner ITEM WHO` is limited to the current owner and explicitly configured instance
  `operators`, matched exactly. The instance actor has no implicit permission. With auth off, actors
  remain self-asserted. A refused actor gets forbidden (HTTP 403), even when requesting the existing owner.
- Intake applies owner changes to listed items in the same workstream except Done and Dropped, which
  also refuse manual changes. Add-only sync still does not update items.
- Track the last source-reported owner separately, initialized from the owner on item creation
  (including direct PR adoption and legacy events). An unchanged source owner does not undo a manual
  change. If the source changes to the current owner, record a source-only sync with no ask moves or
  change to the previous owner shown on the board.
- `item_owner_changed` records the old and new owners, whether the change came from intake, and exactly
  which open asks and plan approver move. Replay applies what the event records without rechecking
  operator permissions. The board keeps the most recent prior owner; the feed keeps the history.
- Move open item and slice asks addressed to the old owner and the plan approver if they are that
  owner. Keep the ask clocks and leave other addressees, closed asks and named PR reviewers alone.
  Active claims, leases, slots and assignments do not change; newly read briefs show the live owner.
  Existing separate-person rules still govern planner approvals and release sign-off.
- Owner changes do not emit publisher transitions.

## Open (2026-12-01): owner follow-up

- Should operators come from workstream roles once membership exists? Should the instance actor be
  an operator by default?
- Should publishers mirror owner changes back to the source?
- Should intake also update value, tier or slices?
- Should moving an ask restart its timeout? Moving an ask does notify the new addressee (I71.1);
  the timeout question remains open.
- Should Metronome learn the publisher's assignee instead of requiring a matching reader flag?
- Should intake from untrusted actors be refused outright rather than noting the skipped owner change?
- Should workstream owners be allowed to change item owners in their workstream?

## Agent decision (2026-12-01): implementing runtime loop management

- Replay `workstream_owner_added`, `workstream_owner_removed`, `workstream_owners_seeded`,
  `workstream_source_set`, `workstream_source_removed`, `workstream_dispatcher_set` and
  `workstream_dispatcher_removed`. The creator owns the new workstream and owner names are visible on
  the board, like the actors already visible on items. Config seeding does not undo later revocation.
- Use the setting event's sequence as the definition revision. Fence intake and claims under the engine
  lock. Stop replaced or removed dispatcher children using existing shutdown and lease semantics: send
  SIGTERM to local process groups and wait for the commands to exit, without force-killing them.
- Pass validated parameters only as `METRONOME_PARAM_*` environment variables, never as argv.
  Configured loops win a later name clash; show the stored loop as stopped.
- Store item source provenance separately from its ref; legacy intake and each stored source reconcile
  only their own items and continue sharing ref uniqueness and workstream limits. Dependency validation
  retains other sources' stored edges and ignores their incoming duplicates.
- Roll back across the event format change by restoring a pre-upgrade backup before opening the log
  with an older binary.
- 2026-12-01: CI uses Go 1.26.0 from `go.mod`; match both embedded `command` paths in loop-management
  decode errors and verify locally with `GOTOOLCHAIN=go1.26.0`.
- After merging main, stored dispatchers accept stage `release` with the same rules as configured
  dispatchers (no remote, no `open_pr`); manager loops are configuration-only and not managed at runtime.

## Open (2026-12-01): runtime loop follow-up

Built-in ADO, GitHub and HTTP connectors, loop origin in the browser board, a backward replay compatibility
shim, stored publishers and per-action roles are outside this slice.

- 2026-12-01: Maintainer confirmation is pending for the wording against the original F78 text and for
  the predicted tier 3. The repository approver determines the effective tier for the reviewed head.
- 2026-12-01: PostgreSQL replay and service evidence is pending from the CI `postgres` job; no local
  PostgreSQL server was reachable. Confirm the job is green and `TestContract/postgres/loop-replay` ran.
- Tier-3 evidence is pending human action: staged UAT and the rollback rehearsal in
  [operations](docs/operations.md), two human approvals including a domain owner, and the repository
  approver's verdict on the reviewed head.

## Agent decision (2026-12-01): leased release work

- Release runners claim fully merged items that already hold a Release slot. A report emits
  `release_reported` and closes the run as `reported`; the existing close reason `released` still means dropped.
- Workstreams default to `claim_tiers: 2_and_3`; `all` is evaluated at final PR approval and does not
  change the path of items already approved. Opted-in tiers 0 and 1 finish on `released` without sign-off.
- At tiers 2 and 3, only the item owner can sign off a report without a run token. See F84 below for
  the distinct-actor rule on unverified reports.
  Failure keeps the slot and creates an ask that blocks automatic claims until answered; an explicit
  `--item` claim supersedes that ask. Neither the sign-off nor the failure ask times out.
- Drops and expired leases do not free the slot or park the item. `release-done` finishes by hand and
  supersedes any open release run. The wrapper runs release commands locally only.
- Earlier attempts are exposed in item release history. Old merge records use their event time when a
  GitHub merge time is unavailable.
- After merging I56.1, release brief types and projection live with the other briefs in `internal/api`.
  `GET /v1/runs/{id}/brief` serves the same release JSON as `next --stage release --json` and accepts that
  run's token. The CLI still reads `/v1/board` and `/v1/items/{id}/release-history` with the wrapper's
  credentials.
- On a duplicate release claim, the CLI reads the original run via `/v1/runs/{id}` for its latest
  recorded lease deadline, matching the served brief even after renewal or closure. Replaying a claim
  does not renew or reopen it. Execution and planning claim replay are unchanged.
- Automatic release claims prefer retries, then first attempts, then items with two or more drops
  or expired leases since the last report. Each band is ordered by rank, then item ID. Repeated
  stalls demote rather than park an item so it keeps its Release slot. A report resets the count;
  explicit claims are unchanged.
- Sign-off requires `Signed off`, ignoring case and surrounding whitespace. Other answers are refused
  and leave the verify ask open. Previously recorded answers replay unchanged.
- The release history handler takes a snapshot under the engine lock and writes the response after
  releasing it.

## Open (2026-12-01): release follow-up

- Should owners be able to reject a reported release instead of signing off or using the manual path?
- Should opted-in tier 0 and 1 releases require sign-off?
- How should remote release runners work?
- Should failure asks time out or park the item?
- Should repeatedly stalled release items raise an ask or park? Demoting them currently does neither.

## Decided by the maintainer (2026-11-30): F78 managing workstream loops

The wording below follows I57.1's acceptance criteria; confirm against the original F78 text.

- Only workstream owners and configured operators can change owners, sources or dispatchers. Run tokens
  never authorize these writes, even when the claimant is an owner.
- OIDC uses the verified actor. Auth-off trusts the asserted actor and belongs only on loopback or behind
  an authenticating proxy that strips client-supplied `X-Metronome-Actor` and sets the verified actor.
- Operators own the executable, allowable parameters, execution actor and credentials.

## Agent decision (2026-11-30): building on Windows

- The `metronome` binary builds for Windows, so people on Windows can sign in, read the board and assign
  work. The credential lock uses `LockFileEx` there and `flock` on Unix, with the same non-blocking retry.
- Go reports every regular Windows file as `0666` or `0444`, so mode bits cannot show credential privacy
  there. On Windows the CLI writes each credential file with a protected DACL that grants only the
  signed-in user, and refuses a file whose DACL allows anyone except that user, `SYSTEM` or
  `Administrators`. Unix keeps the `0600` check.
- On Windows `logout` keeps the lock file. Windows cannot delete a file while the held lock handle has
  it open, and keeping it still serializes sign-ins.
- Windows cannot send SIGTERM or SIGINT to another process. When `run` or `dispatch` forwards a signal or
  cancels a child there, it stops the child outright, and the child's own children keep running. Unix
  behaviour is unchanged.
- On every platform, once a runner's command exits, `run` waits at most 5 seconds for processes it left
  holding its output, then stops waiting. A clean exit still counts as success. Before, a leftover process
  kept `run` waiting and the lease renewing until it exited.
- `serve` hands its startup secrets to a fresh copy of itself through a pipe and an in-place exec, which
  Windows does not have. On Windows the handoff always fails, so `serve` refuses to start while its
  environment holds secrets, as it does on Unix when the handoff fails.
- A Windows CI job runs `go vet` and the sign-in, lock and output-wait tests natively. Tests that rely on
  Unix signals, process groups and FIFOs are in `unix`-tagged files.

## Open (2026-11-30): Windows follow-up

- Should `run` and `dispatch` on Windows put the child in a job object so that stopping it also stops
  everything it started?
- Should more of the `cli` tests run on Windows? Most start their runners through `sh`.

## Agent decision (2026-11-30): instance branding

- The optional `branding` block supplies the board's display name, light and dark logos, favicon,
  theme and mark visibility. The name answers the display-name question for the page, not the API;
  the host remains visible separately. Render the escaped name and asset links at startup instead of
  adding a JSON endpoint, so branding works without JavaScript and applies before first paint.
- Use the Metronome mark by default, or show it in a small "Powered by Metronome" label alongside a
  custom logo. `show_metronome_mark: false` hides either mark treatment.
- Resolve relative paths against the instance file. Read only once at startup and restart to apply
  changes. Match SVG, PNG and WebP content to the extension (256 KiB per image); require namespaced
  SVG XML without directives. Require UTF-8 `.css` (64 KiB), no imports or backslash escapes, and
  only single-slash same-origin `url()` paths. Serve configured `/brand/*` files anonymously with a
  sandbox CSP; the board's own CSP is unchanged.
- Agent additions to the documented theme contract are `--font` and `--brand-logo-height`. Helm
  mounts an existing ConfigMap at `/etc/metronome-brand`, separate from the read-only instance
  configuration mount. Branding is configuration only and does not change event replay.

## Open (2026-11-30): branding follow-up

- Should the JSON API or `metronome board` expose the display name?
- Should we add cache validators, web fonts, a manifest or touch icons, or live reload?

## Agent decision (2026-11-30): loop health on the board

- Keep health in memory in `serve`, reset it on restart, and show the service start time. No health
  events are written. Standalone intake, publish, GitHub polling and dispatch do not report health.
- A supervised loop is not run yet, healthy, failing or stopped. Dispatch reports claims and child
  outcomes during its long-running round. Claims do not clear a failed-child streak, and reaching its
  failure limit stops dispatch until restart. A shutdown cancellation is not a failure.
- `GET /v1/board` exposes this runtime data, including to anonymous readers when enabled. Sanitize
  errors and summaries with the application's redactor (issued App tokens, cached OIDC credentials and
  token environment variables), the GitHub App secret patterns, then the run-token pattern. Replace
  controls with spaces, trim and render as text. The agent chose a 300-rune cap before the ellipsis,
  a next-retry timestamp, and the first problem as context when a poll reports multiple errors.
- Show instance-wide GitHub polling in every workstream (agent decision). For empty stages use intake
  for Ready, the corresponding dispatcher for Plan and Execute, and a failing GitHub poll for Review;
  leave Release and stages with no matching loop unchanged. The agent chose to rank finder badges
  failing, stopped, not run yet, then healthy. Show a healthy dispatch outcome after its last-run
  time as a separate phrase, since outcomes such as "no work to claim" are not verbs.

- Review decision (2026-11-30): because loop health reaches anonymous readers, the shared redactor also masks
  the values of environment variables whose names look secret (TOKEN, SECRET, PASSWORD, PRIVATE_KEY, API_KEY,
  CREDENTIAL, PAT) when at least 8 characters long, each long line of a multi-line value, and passwords in
  URLs. Logs get the same masking.

## Open (2026-11-30): loop health follow-up

- Should separate `--every` processes report health through an additive authenticated API?
- Should readiness or alerts use loop health, alongside the open tick-freshness question?
- Should health be persisted or exposed as metrics? Should there be a separate `/v1/loops` endpoint?

## Agent decision (2026-11-30): board redesign

- Keep the page read-only and use the existing board and event feeds, with no API or replay change. Index
  run and ask placement over the full log the page already reads to show each workstream's latest activity.
  Show the host where an instance display name would go.
- Drive the view with `workstream`, `item`, `label` and `filter` in the URL. Keep favorites and the Me
  identity in `metronome.favorites` and `metronome.me` in local storage, never transmitted. Me accepts
  comma-separated, case-insensitive identities and matches owners, assignees, claimants and approvers.
  As agent extensions, count open ask owners as Mine and let search match item refs and titles as well.
- Use item cards in Ready, Plan and Release and slice cards in Execute and Review. Show twenty Ready cards
  before collapsing the rest. The detail panel picks a CLI next step in this order: answer an open ask, start
  or approve planning, claim planning or a claimable slice, record a PR or wait on checks/review, finish an
  active release, or inspect a live run. Show why there is no command when waiting for a Release slot or
  when work is terminal. Ready items naming source PRs show that they await adoption instead of offering
  `plan start`, which the tracker rejects for those items. Use current workstream capacity for `plan start`
  and slice claims. Count Review reservations, and do not require new slots for stages a slice already holds.
  Commands are previews only; the tracker still decides.
- Local buttons and inputs supersede the 2026-11-28 links-and-details-only decision. Nothing submits;
  `form-action 'none'` and the existing CSP remain. Drive Chromium interaction tests through the DevTools pipe
  with the Go standard library.

## Open (2026-11-30): board redesign follow-up

- When browser sign-in exists, should Mine use the signed-in
  identity or include the assigner? Should identity or favorites ever be stored server-side?
- Should item history have its own events query when the 300-event buffer no longer suffices, and should
  search also cover intent and acceptance criteria?

## Agent decision (2026-11-30): assigning items to runners

- `item_assigned` records the runner on the item and takes the assigner from the event actor, with issuer
  and subject from authenticated events. `item_unassigned` clears it. Neither publishes a status transition.
- The assignment covers planning and all the item's slices, including future slices and rework. It is
  captured at claim time and the assigner takes precedence over workstream `run_as`. Assignment changes
  do not interrupt a claim, change its captured identity or move its slots.
- A plain runner can take unassigned work and its own assignments, not another runner's assignments.
  `--assigned` takes only its assignments. Names match exactly and are case-sensitive. Both runner and
  assigner must be nonempty UTF-8 of at most 256 bytes without controls or surrounding whitespace.
- Plain planning claims report otherwise plannable Ready items routed to other runners in `no_work`;
  those items never count toward the claim's capacity refusal.
- Repeating the same runner and assigner, or clearing an already unassigned item, emits no event.
  Assignment is refused for done and dropped items, but clearing is allowed.
- New event and run-state fields omit empty values, so legacy events still replay as before. Briefs
  always include `assigned_to` and `assigned_by`; they are empty for unassigned claims.

## Open (2026-11-30): assignment follow-up

- Who may assign and unassign beyond the current write access check?
- Should reassignment ever cancel or release an active claim?
- Should intake sources or publishers be able to set assignments?
- Should anonymous reads hide the assigner's subject?
- Should platform-issued credentials bind to the assigner?
- Should a stale assignment raise an ask?

## Agent decisions (2026-11-29): dispatch and PR opening

- Reuse the claim and run lifecycle in process. This preserves tracker refusals, renewals, drops, remote
  polling, planning and review replies without interpreting CLI output. No new event types are needed.
- Open PRs on opt-in, on the host after an accepted execute submit. The runner pushes while the host uses
  its GitHub App installation or ambient `gh` credentials, so PR creation needs no host key in the child.
  Reuse an open PR without edits (also after a create race); do not supersede a closed or merged PR.
  Use the default branch unless overridden. Default to ready for review so polling can advance the slice.
  Opening failure is nonzero but cannot roll back the submit.
- Capture `pr_footer` on opening, not in a claim event. Match reply-footer validation, append it verbatim,
  and interpret absent settings in old events as empty. Metronome supplies no attribution of its own.
  Quote untrusted text using fences longer than embedded backticks, replace control/format characters and
  escape each angle bracket (even ordinary comparisons) to neutralize overlapping comment markers. Replace
  `@` in the single-line title. Byte caps: title 200; item ref, item and slice title 500 each; branch 256;
  criteria 1000 each, at most 50; summary 8192; generated body at most 60,000 bytes before the footer.
  Read the originally opened summary file so replacing its path cannot redirect the host to another file.
- Use one serial claimer per dispatcher and at most N active runs. Idle, capacity, conflict and transient
  claim refusals wait uniformly between half and all of a doubling interval (30s to 5m by default).
  Reuse the request ID on uncertain claim outcomes. Reset the interval on a claim. Count failures in
  completion order: only a zero exit and a tracker-confirmed submit, proposal or ask reset the count.
  Delay after failure; keep a slot reserved if closure is unconfirmed. Stop after three consecutive failures
  by default. Under `serve`, stay stopped until restart.
- First signal drains, second terminates child process groups, third abandons close retries. Null stdin and
  separate groups prevent terminal contention and accidental early interrupts. Service shutdown terminates
  children immediately and waits for closes before closing the store. Child processes need the real listener
  URL, not the service's in-process transport placeholder. Workspace isolation belongs to the runner command.

## Open (2026-11-29): dispatcher follow-up

- Reconcile the draft wording in SPEC section 2.3 with review polling; consider per-repository base branches.
- Whether GitHub PR titles notify mentions is unverified. Should rework update an existing PR body?
- Should a stopped dispatcher raise an ask? Should failed PR opening be retried automatically?
- Should service shutdown force-kill children after a grace period? Tracker-wide local-runner caps remain open;
  per-dispatcher concurrency is not a global limit.

## Agent decision (2026-11-29): planners pull planning work

Planning runs share run IDs, reporting, asks and lease semantics with slice runs, but have a distinct
stage and item subject. Use `--stage plan` and prefer items holding Plan slots; pull eligible Ready items
when capacity allows, skipping pre-planned and PR-bearing items. Expiry and release retain the Plan slot
until the stall timeout parks the item. Proposals close the run as `proposed`; a human proposal or drop
supersedes it. The original distinct-actor approval rule is superseded by F84 (2026-12-01) below.
The lease fences proposals; workstream repository settings optionally fence repo names. Item criteria
and slice notes travel in briefs; source text is data and is quoted in planner text output. Planning
transitions are distinct from slice transitions and built-in publishers ignore them. Existing slice event
meanings are unchanged.

Agent decision (2026-11-29): retain a nonempty plan in a private temporary file if a close cannot be
confirmed, whether the lease expired or retries stopped before expiry. Recovery uses the planning claim
and proposal commands, never the execute branch command. A timed-out planning ask is recorded as
`ask_timed_out`; completing or superseding a proposal clears the planning stall timestamp. A new planning
claim moves the item's resume reason into the run's history. Approval also clears any reason remaining
on the item, including when the owner proposed a plan by hand without a new claim (which now needs another
actor to approve).

## Open (2026-11-29): planning follow-up

- Should plan rejection return the proposal to a planner with a reason?
- Should publishers map planning transitions and tag source items, and should adapters populate item criteria?
- Should planning have a separate lease duration or carry repository guidance in the brief?
- How should actors be authenticated so owner approval is more than a convention? Hosted API actor
  authentication is addressed by OIDC below; wider authorization remains open.

## Agent decision (2026-11-28): run identity per workstream

The maintainer chose team-owned, shareable identities and external platform adapters. Store the opaque
identity verbatim (valid UTF-8, up to 256 bytes, no controls or surrounding whitespace) and snapshot
it in `slice_claimed`, so replay and duplicate claims preserve it. A missing legacy field means `""`.
Always export `METRONOME_RUN_AS`, even when empty. Change one kind of workstream setting per CLI call.

## Agent decision (2026-11-28): remote mode for `metronome run`

`--remote` captures one JSON object naming the task and a status argv. Ignore unknown fields. Poll
every `--poll` (default 30s), passing the reference in `METRONOME_TASK`. Bound stdout to 64 KiB and
each poll to one minute with a five-second termination grace. A single line reports `running`,
`succeeded`, `failed REASON` or `cancelled REASON`; success uses the existing branch file and close
path. Report failure via a heartbeat note before release rather than changing `run_closed`. Stop after
five consecutive status errors. Failure, give-up and lease loss exit 1; success and other external
closes exit 0; interrupted polls exit 128 + signal. Preserve a failed submit command's exit code.
Never cancel a platform task implicitly. See [runners](docs/runners.md#run-on-a-remote-execution-platform).

## Agent decision (2026-11-29): remote mode after lease loss

A failed submit keeps its exit code even if the run closed or expired during submission; invalid
task output exits 1 and retains its diagnostic. Print a task reference only when one exists, and
announce polling only while renewal has not stopped. Preserve branch recovery instructions when a
successful status poll races with lease expiry. A failed close after success exits 1 without repeating
the close diagnostic. No event or replay changes.

## Open (2026-11-28): remote execution follow-up

- Should `run_closed` carry a separate close reason, and should adapters expose cancellation? If so,
  when should the wrapper cancel a task it stops waiting for?
- Should instances configure polling defaults, status timeouts or the consecutive-error limit?
- Should the identity bind cloud-runner tokens? Who can change it once workstreams have owners?
- Should `workstream create` accept `--run-as`, or slices override the workstream's identity?

## Agent decision (2026-11-28): GitHub App authentication

- Keep App configuration in the environment, validate at service startup, and mint lazily through a shared
  single-flight source. Refresh ten minutes early or at half-life for shorter tokens.
- Retry transport errors, HTTP 429 and 5xx up to four times with waits of 1s, 2s and 4s. Fall back to a
  cached token only while more than one minute remains. Report safe error categories and HTTP status only,
  not arbitrary endpoint messages, which could echo credentials.
- Give GitHub clients and intake/publish children the current `GH_TOKEN` (also `GH_ENTERPRISE_TOKEN` for
  non-public API hosts); strip App settings from children and runners. Redact known credentials by format
  and exact issued value, and refuse intake output or publisher state containing issued tokens. Unrelated
  token-shaped content is allowed in GitHub data; pattern matching is only for diagnostic redaction.
- At each successful mint, discard exact values whose installation tokens have expired. Keep overlapping
  unexpired tokens protected without making each scan grow with service uptime.
- Explain the explicit assignee requirement for App publishers. No event or replay changes.

## Open (2026-11-28): App authentication follow-up

- Whether to add a config-file block, narrow installations by request-body permissions or repository list,
  honour `Retry-After`, or give runner commands an App token.
- Whether to add a short cooldown after refresh failure while using a still-valid cached token.
- Unverified: GHES and `GH_HOST` end-to-end, and the exact permission requirements per feature against
  a live GitHub installation.
- Whether children should receive tokens for multiple owners, including cross-owner Project issues.
- Whether limit mode should check that an owner matches the configured installation, and whether five
  minutes is the right negative-cache TTL for operators.
- Unverified: user-installation fallback for organisations and GHES discovery paths on live installations.
- Follow-up test coverage (2026-11-29): lookup 5xx retries with 1s/2s/4s waits and non-retryable 401, with no response body echoed.

## Agent decision (2026-11-28): per-owner GitHub App installations

- Installation ID is optional, as decided by the maintainer on 2026-11-28; when set it limits all calls
  to that installation without lookups. Otherwise the in-process `gh` client supplies the repository or
  Project owner for each call, using the existing JWT, retry, refresh and redaction rules.
- Cache positive lookups by case-folded owner; look up repositories directly, or organisations then users
  for bare owners. Cache 404s by lookup target for five minutes; a successful owner lookup supersedes them.
  Coalesce lookups by owner and token mints by installation; a mint 404 triggers one rediscovery.
- Give each child one owner's token, inferred from `--repo` and `--project` or explicitly selected with
  `github_owner` / `--github-owner`. No key or token map is passed to children. Report missing installations
  once per repository per poll round and continue other repositories; no event or replay changes.
- A poll round with errors now fails with `N problem(s) in this poll round`; operators matching the old message must update.

## Agent decision (2026-11-29): per-owner token tests

- Pin the repository or Project owner for each issue intake, rank lookup, Project status and issue edit
  in `TestGHTargetsPerCall`.
- Extend `TestPollReportsMissingInstallationOnce` to cover source PRs, labelled PR discovery and adopted
  slices, while a healthy repository still reconciles and the missing one is reported once per round.
- Exercise both configured `github_owner` values through discovery-mode `serve` in
  `TestGitHubAppDiscoveryServe`, verifying the distinct tokens received by intake and publish children.
- No routing defect was found. A dedicated refresh-log mutex avoids blocking credential checks on slow
  log writes. Document the selected-repository lookup limitation; no event or replay changes.
- Defer `TestLookupFailures` to the App authentication follow-up; this rework adds only the requested
  regression tests.

## Decided by the maintainer (2026-11-28): hosted shadow mode

- Run one server with its event store (see the PostgreSQL store decision), the workstreams' intake and publish loops and
  GitHub poller alongside it, and an authenticating proxy in front of the board. No laptop writers yet;
  OIDC and runner tokens come later.
- Publish a generic image and Helm chart in the public repository. Organisations extend the image
  with FROM and keep their own tools, values and infrastructure elsewhere.

## Decided by the maintainer (2026-11-28): the PostgreSQL store

- PostgreSQL is the recommended default for hosted instances. SQLite remains the default for a laptop or
  a single small host and remains fully supported. Operators choose by `--db`; PostgreSQL is not required.
- One writer per instance, enforced for PostgreSQL by an advisory lock. Several replicas are out of scope.

## Agent decision (2026-11-28): implementing the PostgreSQL store

- Use pure-Go pgx v5, an actively maintained driver that preserves static builds. Use one dedicated
  `pgx.Conn`, not a pool or `database/sql` adapter, to keep reads and writes on the advisory-lock session.
- Version the PostgreSQL schema independently of SQLite. Keep timestamps as RFC3339Nano text and payloads
  as bytea, preserving exact timestamps and payload bytes. Allocate explicit, gapless sequences inside
  the append transaction instead of using an identity sequence that can leave gaps after rollback.
  Check for foreign event tables before DDL and create the initial schema in one transaction.
- Hash the current schema name into the advisory lock key; PostgreSQL scopes the lock to the database.
  Explicitly unlock before disconnecting so an immediate restart need not wait for backend teardown.
  Reconnect on lost connections, reacquire the lock, and fence permanently if the lock is held by another
  writer, the log has moved or the schema/version changed. A fenced process needs a restart and replay.
  Bound service appends to 30 seconds independently of the caller's cancellation to avoid interrupting
  a commit when a caller disconnects.
- Accept `--db-env` as an alternative to `--db` for credentials without command-line exposure. Never print
  the URL, user credentials, query parameters or arbitrary driver/server error text; describe the database
  and host, and report safe error categories and SQLSTATE when available. Backup remains SQLite-only.
  Reject unsupported or mistyped connection strings instead of interpreting them as SQLite file paths.
- `migrate-store` requires an existing gapless SQLite log and an empty or exactly matching prefix in the
  destination. Copy the suffix transactionally, verify every event and replay both logs, and refuse to
  report success if the source grew. The source stays read-only. Bulk migration honors caller cancellation
  without a fixed transaction timeout.
- Run the same store contract for memory, SQLite and PostgreSQL, including intra-batch duplicate refusal.
  PostgreSQL integration tests use isolated schemas in `METRONOME_TEST_POSTGRES_URL` and explicitly skip
  when it is unset.
- CI runs the whole suite against a PostgreSQL service in its own job, which fails if the PostgreSQL tests
  were skipped (added outside the sandbox, 2026-11-28).

## Open (2026-11-28): PostgreSQL store follow-up

- Whether fencing should exit the process, or startup should wait for the lock for rolling deployments.
- Whether SQLite should gain a versioned schema, and whether to support PostgreSQL keyword/value DSNs.
- Whether to change pgx's default TLS mode (`prefer`) or support reverse migration to SQLite.

## Agent decision (2026-11-28): the Helm chart

- Deploy one replica with Recreate rather than allowing overlapping writers. Default to PostgreSQL,
  as decided by the maintainer; use `--db-env METRONOME_DB` from an existing Secret. Fail if it is
  missing from values. SQLite uses a persistent volume and retains a chart-created PVC on uninstall.
- Require an explicit image tag or digest, not a rolling tag. Preserve the image entrypoint.
- Render the versioned config values map to JSON in a ConfigMap, restart on checksum changes, and
  reference existing Secrets rather than generating them. Do not change events or replay.
- Default to a private Service and reject ingress without a proxy unless external authentication is
  acknowledged. The optional proxy-neutral sidecar receives all traffic through the Service;
  probes still address Metronome directly.
- Default to restricted security settings and provide emptyDir mounts for HOME and /tmp.
- Test the documented values using Helm lint and template. Skip when Helm is unavailable locally,
  but require it in CI with `METRONOME_TEST_HELM=1`.
- CI runs `helm lint --strict` and `TestHelmChart` with `METRONOME_TEST_HELM=1` in a `helm` job pinned to Helm v4.3.1,
  added outside the sandbox (2026-11-28). Null or empty map values render as empty maps.

## Open (2026-11-28): Helm chart follow-up

- Whether to publish the chart as OCI to GHCR and version it with the image so appVersion can default the tag.
- Whether to ship a NetworkPolicy: the direct pod port remains reachable in-cluster even with a proxy.
- Whether to default to a specific proxy or accept an existing ConfigMap.
- Whether and how to schedule SQLite backups in-cluster, alongside the existing backup scheduling question.

## Agent decision (2026-11-28): the container image

- Alpine provides a small base with a shell and package manager for derived images. Build a static
  Go binary with `CGO_ENABLED=0`, `-trimpath` and `-ldflags='-s -w'` for the target architecture.
  Pin gh by release version and verify its tarball against the release checksum list before extraction.
- Use BuildKit's bundled Dockerfile frontend: neither build needs a separate frontend image pull.
- Run with numeric UID/GID 65532 and tini as PID 1. The container default binds all interfaces and
  stores the database under `/data`; the binary's defaults remain unchanged. Do not declare a VOLUME,
  so persistent storage is explicit rather than an anonymous volume.
- Stable version tags move version aliases and `latest`; prereleases only publish their full version.
  Main publishes `edge` and `main-<sha>` separately. Propose BuildKit SBOM and provenance attestations
  and keyless Cosign signing by digest; the maintainer installs and reviews the workflow outside the
  protected agent sandbox.

## Open (2026-11-28): container image follow-up

- Whether to pin actions and base images by digest and verify gh's release attestation as well as checksums.
- Whether to add a version command or build stamp, a health endpoint or HEALTHCHECK, and environment
  variables for the server address and database.
- When to cut the first release and whether pre-1.0 releases should publish a `0` alias. The maintainer
  must confirm public package visibility after first publication.

## Decided (2026-11-27): backlog item labels

- Agent's decisions: accept optional source labels, trimming and collapsing whitespace, lowercasing,
  de-duplicating and sorting before comparison. Allow at most 20 distinct labels, each 1 to 40
  characters, starting with an ASCII letter or digit and containing only `a-z`, `0-9`, space and
  `. _ - : /`. Exclude commas to keep the text board unambiguous. Refuse invalid sources rather than
  dropping labels.
- Keep sync add-only. Intake updates labels only on Ready items and on restoration, with full replacement
  in `item_updated` and `item_restored`; absent labels mean none. Existing payloads replay without migration.
- Filter the board server-side with the normalised `label` query (CLI `board --label`), keeping matching
  items, their slices, open runs and open asks. Capacity is unchanged. The read-only page shows labels.
- Always include `item.labels` in JSON briefs, using `[]` when empty.
- Agent's testing decision (2026-11-27): test the served page and automatic label refresh only when
  `METRONOME_BROWSER` explicitly names a Chromium executable. CI skips this test by default; a skip does
  not verify rendering.

## Decided (2026-11-27): what the brief tells a resuming runner

- Maintainer's decision: add rework status and reason, the previous branch and PR, and answered asks to the
  brief, additively.
- Agent's decisions:
  - Add a `history` section with `reason`, `rework`, `rework_reason`, `failed_head`, `changes_requested_by`,
    `previous_run`, `branch`, `pr` and `asks`, leaving existing brief fields unchanged.
  - Use resume reasons `checks_failed`, `changes_requested`, `lease_expired`, `dropped`, `answered_ask` and
    `ask_timed_out` (empty for fresh work). Include `ask_timed_out` so a runner can distinguish a timeout
    from an answer. Keep the rework reason and associated evidence until the next submit, so interruption
    does not obscure the original reason for rework.
  - Use `null` for an absent PR and `[]` for no answered asks. List only resolved slice asks, in raised
    order, because a timeout is not a decision and an item ask is not specific to the slice. Take the
    answerer and answer time from the `flag_resolved` event envelope.
  - Derive state from existing events so old logs replay without migration. Snapshot history when the
    claim is applied, so a repeated request for the same run reads the same history even after submit.
  - Read that snapshot via `GET /v1/runs/{id}/history`. This extends the earlier choice of no new endpoint
    for the slice brief: the board omits closed asks, and live slice history can change after a claim.

## Decided (2026-11-27): the board page

- Maintainer's decision: on 2026-11-27 the maintainer asked for a way to watch work being picked up and
  worked on. `metronome serve` now serves a read-only board page at `/`, the first version of the proposed
  web view, brought forward ahead of the reviewer and intake adapters.
- Agent's decisions:
  - Read only `GET /v1/board` and `GET /v1/events`, because they already carry the required data. The first
    load reads the whole event log in pages to find the latest 30; subsequent reads are incremental. Verify
    the last event's ID and sequence before continuing, because a replaced database can otherwise leave a
    stale event history even when an incremental query returns no events.
  - Refresh every five seconds and pause when the tab is hidden, because leases and polling move on minute
    scales and the service is local.
  - Hide done and dropped items and merged slices, with counts, to match `metronome board`.
  - Compute lease time left against the service's clock using the HTTP `Date` header, so skewed viewer
    clocks do not mislead.
  - Embed separate scripts and styles and use a strict Content-Security-Policy (`default-src 'none'`,
    `form-action 'none'`) to let the browser enforce the read-only, self-contained view.
  - Link PRs only for validated `OWNER/NAME` repositories and positive PR numbers, so other repository
    identifiers remain plain text rather than misleading links.

## Agent decision (2026-11-28): board page with workstreams first-class

- Read the unfiltered board and scope items, slices, runs and asks in the page, mirroring the server's
  label filter without filtering capacity. Keep one label at a time because multiple-label OR is Open.
  Switch scope with address links and `pushState`, without reloading; browser history restores scope.
- Add `lease_seconds` to the board contract. Mark leases expiring within the greater of 60 seconds and
  20% of the configured lease, and distinguish expired open runs from stalled slices.
- Put all workstreams' live lanes before any backlog in All view, then group the backlog by workstream.
  In a single-workstream view, keep the backlog inside its lane after live work. Show five Ready rows per
  workstream with the remainder and shelved items in collapsed details. Keep global per-approver usage
  separate from workstream capacity.
- Buffer the latest 300 events and show up to 30 matching sentences; explicitly count recent events that
  could not be placed in the filtered view. Highlight new or changed entities and events until the next
  successful refresh; preserve keyboard focus and expanded details across refreshes.
- Keep links and details as the only controls (superseded on 2026-11-30), and keep the original read-only CSP
  and embedded assets.

## Decided (2026-11-27): runner instructions

- [docs/runners.md](docs/runners.md) is the guide for agents taking work from Metronome and people wiring
  them up. Keep it in sync with the CLI.

## Decided (2026-11-27): metronome run

- `run --runner ID [--slice S] [--every D] -- CMD [ARGS...]` claims exactly as `next` does. The global request
  ID applies only to the claim. If the brief cannot be read or the command cannot start, the wrapper drops the
  run best effort. Metronome's own messages go to stderr; the command keeps stdin, stdout and stderr.
- The command inherits its environment with these overrides (changes to this contract are additive only):
  - `METRONOME_RUN_ID`: the claimed run ID.
  - `METRONOME_SLICE_ID`: the claimed slice ID.
  - `METRONOME_RUNNER`: the runner ID from `--runner`.
  - `METRONOME_BRIEF`: absolute path to a file containing the same bytes as `next --json` for the claim.
  - `METRONOME_BRANCH_FILE`: absolute path to an initially empty file for the command to write its branch name.
  - `METRONOME_URL`: the service URL in effect.
  - `METRONOME_ACTOR`: the actor in effect.
  Both files live in a private temporary directory removed when `run` returns.
- Renew every five minutes by default, leaving margin on the 15-minute lease. A conflict stops renewal without
  killing the command; other renewal errors are reported and retried. Renewal stops before closing the run.
- On command exit 0 with a branch, submit; otherwise drop, keeping the slice's slots. The branch is the file's
  content with surrounding whitespace trimmed; missing, empty or multi-line content means no branch. If the run
  is already closed, do not close it again. A conflict on closing is reported, including the intended branch
  when submitting.
- Always forward SIGTERM to the command and forward SIGINT only when stdin is not a terminal; cancellation
  of the caller forwards SIGTERM. Exit with the command's
  code (128 plus the signal number if killed by a signal), except that failure to close the run other than a
  conflict changes a successful command's exit code to 1. A submit lost to lease expiry also exits 1,
  as described in the closing retry decision below. Invalid usage exits 2; claiming or starting the
  command failing exits 1.

## Agent decision (2026-11-27): metronome run retries closing its run

- After the command exits, retry submit or drop on transport errors and HTTP 500 or above, with a 10-second
  timeout per attempt and exponential backoff from one second to at most 30 seconds. Other HTTP errors,
  including conflict, are not retried. Best-effort drops before command start remain single attempts.
- Remember the latest lease deadline returned by a heartbeat without changing the renewal schedule or
  conflict behaviour. Stop retrying one minute past the last known deadline to allow for clock skew, or
  after 30 minutes from the first close attempt to bound retries even with a wrong clock or long lease.
  The grace exceeds the maximum delay so there is an opportunity to learn about expiry from the service.
- All close attempts use `metronome-run-<runID>-close` as their request ID; a committed close whose response
  was lost is then recognised as a duplicate success. The global request ID still applies only to the claim.
- Add `api.StatusError`, wrapping the original error without changing its text or flow error code, so the
  CLI can distinguish server errors from permanent HTTP failures. Add read-only `GET /v1/runs/{id}` to
  retrieve a run even when closed, without ticking, extending the earlier choice to read only the board and
  run history. Use it once after a closing conflict to distinguish lease expiry from another closure.
- A submit lost to lease expiry, whether confirmed by a conflict or inferred when retries give up, reports
  the deadline, slice and branch to resubmit and changes a successful command's exit code to 1. A drop
  overtaken by lease expiry keeps the conflict rule (the command's code). Giving up without an answer is
  a failure to close, so exit 1 for a successful command or preserve a non-zero command code. Other
  conflicts retain the existing exit-code rule.
- SIGINT and SIGTERM received while closing stop retries as well as in-flight close attempts. Discard a
  signal still buffered from the command's exit before watching for closing interrupts, so the run can
  still close after the command is interrupted. Caller cancellation still does not prevent closing the
  run after the command exits.

## Decided (2026-11-27): each interrupt reaches the command once

- Decided by the maintainer: keep the command and its own subprocesses in the wrapper's process group, so
  terminal Ctrl-C reaches the whole tree once. Do not create process groups, change the terminal's foreground
  process group or use raw system calls. The separate-process-group approach was tried and rejected as too
  complex and untested on macOS.
- Suppress SIGINT forwarding when stdin is a terminal, as checked by the existing `go-isatty` dependency
  (`/dev/null` is not a terminal). Keep catching SIGINT so the wrapper can close the run when the command
  exits. Always forward SIGTERM, and forward SIGINT when stdin is not a terminal.
- Limitation: with a terminal on stdin, SIGINT sent only to the wrapper's PID (for example `kill -INT`) is
  not forwarded. Process managers and automation send SIGTERM, which is forwarded.

## Decided (2026-11-27): the slice brief

- `metronome next` prints the claim, slice and item. With `--json`, it prints one object with these sections:
  `claim` (`workstream`, `run_id`, `slice_id`, `lease_until`; `workstream` added 2026-11-27), `slice` (`id`, `repo`, `title`, `criteria`, `approvers`),
  and `item` (`id`, `ref`, `title`, `intent`, `labels`; `labels` added 2026-11-27). Every field is always
  present; empty criteria, approvers and labels are arrays, absent intent is an empty string, and the
  lease is an RFC 3339 timestamp in UTC. Changes to this
  contract are additive only. `metronome run` will hand this same object to its command.
- The CLI reads `GET /v1/board` after claiming. No new endpoint is needed because the slice and item brief
  fields are fixed once written. If the read fails or the slice or item is missing, the CLI reports the run
  and fails without printing a partial brief.
- The brief is not the context bundle (`get_bundle`) in SPEC.md section 9, which stays as designed and is
  still to be built.

## Decided (2026-11-26)

- **Local first, hosted as the goal.** The local version proves the protocol with one person and one repository.
  WIP limits are per workstream and work is shared across people, so the real thing needs one shared, hosted
  record.
- **Its own repository.** Metronome is not part of kapellmeister or scoring-stage.
- **It does not own the backlog.** Teams keep their backlog wherever they like: a tracker, an issue list or a
  file. Mirroring status back into it is the team's own skill or plugin. Metronome cares only about the shape of
  what the backlog hands it.
- **The proof of concept is build steps 1 and 2:** the tracker and claim protocol, then the review contract
  wrapped around a rules-gated approver in shadow mode.
- **Public and generic.** Organisation-specific adapters and notes live in a separate private repository. See
  AGENTS.md.
- **Go,** to match kapellmeister and scoring-stage. One binary serves the API, the CLI and the MCP server.
- **One HTTP API from the first day.** The CLI and the MCP server both call it, even when it is a process on a
  laptop.
- **An append-only event log is the source of truth.** Slots, leases and item state are derived from it. That
  makes events idempotent and replayable, lets SQLite be swapped for Postgres, and makes review cycle time and
  blocked-item age queries over the log.
- **GitHub events sit behind one interface:** polling `gh` locally and webhooks when hosted, with the same event
  shape.

## Decided (2026-11-26): workstreams, identity and execution

- **WIP limits are set per workstream.** A workstream is a board with a backlog and stage limits: one team's
  board, or an initiative that spans teams. It replaces the team as the scope of limits in SPEC.md section 3.
- **Two limits protect one person across every workstream they touch:** the per-approver cap, and the local
  runner cap (how many claims one person's runners may hold). They are ceilings, not capacity, and never decide
  what a workstream takes on.
- **No directory groups.** A workstream's settings list its members and their roles (owner or member). Owners
  change its limits and settings.
- **Who is accountable for automatic cloud dispatch is a workstream setting:** a named service identity or the
  item's owner. A runner handoff only changes assignments and, with `--release-running`, releases the
  person's running claims through the existing release path, leaving their branches.
- **Execution starts local only.** Runners on people's machines claim work through the CLI, the MCP server or
  the API, from one shared, hosted record. Authentication for cloud runners is deferred. The preferred design is
  a cloud runner platform that issues tokens with Metronome as their audience, bound to the run.
- **People sign in with any standard OIDC provider,** by device flow or browser sign-in with PKCE. Metronome
  records whom it acts for and never acts as anyone: each event carries the accountable person, the actor (the
  runner and its lease) and where the credential came from. On claim, Metronome issues its own short token
  scoped to the claimed slice, which also fences stale writes.
- **Identity links are optional and made by the person.** `metronome login` offers to link a GitHub account
  through GitHub's OAuth device flow. A link ties an outside author ID to a person and is used only to attribute
  work. A missing link never blocks anything, and approver caps count GitHub logins directly.
- **Names:** workstream; item, a backlog entry; slice, the claimable unit, usually one PR; run, one claim
  attempt; thread, the conversation on a slice. "Task" is avoided because other tools use it for other things.
- **Every item carries its workstream and an optional source link from the start,** so pulling work between
  workstreams can be added later without migrating data.

## Decided (2026-11-26): a merge before approval

- **A merge counts as approval by whoever merged.** When a tracked PR merges while its slice is in `pr_open` or
  `in_review`, Metronome records the slice as ready for review if it was not yet, approved at the merged head by
  the user GitHub names as the merger, and then merged. Review and Release slots move exactly as for an approval
  through review. Why: GitHub never lets a PR's author approve it, so a maintainer whose agents open PRs under
  their own account, or a team that merges with admin rights, would otherwise leave slices holding Review slots
  forever. Merging is already a deliberate human act, which section 1's "rules decide approvals" allows as the
  rule.
- **Not recorded:** a merge while the slice is being reworked (queued, running, flagged or stalled), and a merge
  GitHub reports no merger for. The poller says so instead.
- Proposed by the agent and accepted by the maintainer on 2026-11-26.

## Decided (2026-11-26): failed checks in review

- **A red head sends a slice in review back to the fixer.** Failed checks on the PR's current head of an
  `in_review` slice stall it as rework, exactly as on `pr_open`: the next claim takes it first, it keeps its
  Review reservation, and the claim takes an Execute slot again, as rework after a change request does. It
  leaves its approver's count until it returns to review on green checks. Why: a red head cannot be approved,
  so leaving it in review held Review capacity and the approver's attention while nobody could fix it.
- **Failed check results for any other head are refused as stale** and change nothing.
- Proposed by the agent and accepted by the maintainer on 2026-11-26.

## Decided (2026-11-27): current-head checks

- **Green check results for any other head are also refused as stale.** A new head must be recorded with
  `pr-opened` before recording checks on it, including when checks are entered by hand. Why: a stale green
  result would move the recorded head back and let `ReadyForReview` trust an old commit.
- Proposed by the implementing agent and accepted by the maintainer on 2026-11-27.

## Decided (2026-11-27): a head that moves after approval

- A new head recorded for an `approved` slice withdraws the approval. The slice goes back to `pr_open` on the
  new head, with its approval and checks cleared. It needs green checks and a fresh approval, or a merge, which
  counts as approval by whoever merged. The poller records the moved head; a merge at a head other than the
  approved one records the new head first, then the merge. Approvals are per head SHA, so unreviewed commits
  must not ride an old approval.
- Decided by the maintainer on 2026-11-27.

## Agent decision (2026-11-27): withdrawing an approval

- Restore the Review reservation even over the Review limit. New claims needing a reservation wait until usage
  drops below the limit. The moved head is a fact: refusing it would preserve a stale approval, and leaving it
  uncounted would hide reviewer load.
- Return a `releasing` or `awaiting_release` item to `executing`, because it no longer has every approval. Free
  its held Release slot and hand it to the best-ranked item awaiting release, just as `release-done` does.
- Approved or merged siblings hold no Review slot while waiting on an unapproved slice, so move the awaiting
  item's reservation to the withdrawn slice if a sibling kept it, even if that sibling has already merged.
  Only the withdrawn slice needs review again; keeping both reservations would count it twice.
- Do not take an Execute slot, because no runner is working on the new head.
- Refuse `pr-opened` at the approved head, so a repeat cannot erase an approval or its checks.
- Report another open PR on the branch at the approved head without recording it, since no new head withdraws
  the approval.
- Report, but do not record, a merge at a moved head with no merger named, following the 2026-11-26 rule that
  approval by merge needs a named merger.
- Decided by the implementing agent on 2026-11-27, separate from the maintainer's decision.

## Decided (2026-11-27): tier 0 and 1 items are done at their last merge

- Decided by the maintainer on 2026-11-27: items whose confirmed tier is 0 or 1 never take a Release slot or
  await release. Merging ends Review, and the item is done when its last slice merges, without `release-done`.
  UAT is required only at tiers 2 and 3; low-risk items had nothing to release but held one of two Release slots,
  backing up Review. Tiers 2 and 3 keep the existing release path.

## Agent decision (2026-11-27): finishing low-tier items

- The confirmed tier from plan approval is stored as `confirmed_tier` using the existing `plan_approved` event.
  Only the confirmed tier decides whether Release is needed, because effective tiers are not recorded yet.
- The last approved slice keeps Review until its own merge, so the wait for merging is counted. Siblings
  approved earlier free Review as before. Corrected by the implementing agent on 2026-11-27 after live testing:
  keeping Review until the item's last merge contradicted the maintainer's rule that merging ends Review.
- New merges of executing low-tier items record `frees_review` in `pr_merged`, so Review is freed even when
  another slice has not merged. Historical events without that field retain their original meaning, and tier
  2 and 3 or legacy release-path merges continue to use the original payload.
- The item stays executing until a new `item_done` event at its last merge frees every slot its slices hold.
  Existing events are not reinterpreted, so replay preserves historical release state.
- A low-tier item already releasing or awaiting release in an existing log follows the old path and finishes
  with `release-done`. If its approval is withdrawn and it returns to executing, it follows the new rule from
  then on.
- This decision supersedes the Release slot requirement for tiers 0 and 1 in SPEC.md sections 2.5 and 4 until
  the maintainer updates the SPEC.

## Decided (2026-11-27): merges and closes during rework

- Decided by the maintainer on 2026-11-27: the poller follows queued, running and flagged slices with a recorded
  PR, as it does stalled slices, only to report a merge or close. The note names the slice, the PR, what happened,
  who merged if known, and that a person must decide. Nothing is recorded, and an open PR on such a slice
  records nothing until the fixer resubmits. Merged slices and rework slices without a recorded PR are not
  followed; tracking of submitted slices and slices waiting for review or merge is unchanged.

## Agent decision (2026-11-27): reporting during rework

- The note names the slice's status so a person can tell a running fixer from a waiting one. Stalled notes
  keep their wording.
- A parked slice is queued, so it is followed too if it has a PR, consistent with the maintainer's decision.
- An open PR on these slices produces no note, as for stalled slices, to keep polls quiet while a fixer works.

## Decided by the maintainer (2026-11-28): a slice fixed outside a run returns to review

- A slice waiting for rework (queued or stalled, not claimed by a run) returns to review when its recorded
  PR gets a new green head. Record the pusher; no runner is needed. This avoids the stuck item seen in #48.
- A subsequent merge is recorded as for any slice in review, counting as approval by whoever merged it.
- Running rework is unaffected: the runner's push and submit remain the path. (Narrowed for merges by F130, 2026-12-02.)
- A new red head or one without completed checks leaves the slice in rework. (Narrowed for merges by F130, 2026-12-02.)
- Cover these rules in reconcile cases and end-to-end poll tests. This narrows the 2026-11-26 rule against
  recording merges during rework and the 2026-11-27 rule that open PRs wait for resubmit, for queued and
  stalled slices only.

## Agent decision (2026-11-28): implementing fixes outside a run

- Compose a new `rework_fixed` event after `pr_opened` and green `checks_completed` in one command, so
  existing event logs retain their meaning.
- Use the head commit's first linked author login as the pusher because `gh pr list` does not expose the
  push actor. Record the fix even if the login is missing, with a note rather than inventing a name.
- Exclude flagged slices because an open ask awaits a person; only queued and stalled slices qualify.
- Only the recorded PR counts, since a replacement PR has not been associated with the slice.
- Draft PRs stay in rework because drafts do not move into review.
- Restore the Review reservation even over its limit, as for approval withdrawal; do not take an Execute
  slot because no runner is working.
- Clear rework evidence as at submit because the slice is no longer waiting for a fix.
- A merge first seen at a new green head with a known merger records the fix then the merge, as if a poll
  had observed the push before the merge.
- Note a new head with no checks so a person knows why the slice stays in rework. Other open-PR rework
  polls stay quiet unless recording a fix or evaluating its review.
- A claim racing with the poll surfaces as a poll error rather than displacing the run.

## Designed, not built: open workstreams and shared work (2026-11-26)

Recorded so the data model leaves room for it. Nothing here is in the proof of concept.

- **Anyone can create a workstream.** Its intake is pluggable: a skill, script or adapter fills its backlog and
  ranks it, for example by usage or performance data.
- **People find workstreams and choose how to give them time.** They participate by joining one as a member and
  claiming from it directly, or they pull an item from it into their own workstream by reference.
- **A pull by reference moves the work, not the record.** The item counts against the limits of the workstream
  that pulled it, and keeps its link to the source, so the source's ranking and reporting still see it. An item
  is in one workstream at a time, and the source shows where it went.
- **A workstream may have no capacity** (limits of 0) and only supply ranked work. Other workstreams subscribe
  to it, or pull from it by reference, using an ownership filter (the paths, routes or repositories they own).
- **The source's ranking holds.** Within its filter, a subscriber takes items in the source's order. Taking one
  out of order is allowed, needs a reason, and shows in the source's view.
- **A subscription is a standing pull:** an allocation (at most N slices in flight) plus an ownership filter, so a
  team keeps drawing from a source without pulling each item by hand.
- **Staffing an initiative is a settings change:** the source gains limits and members, who take items in
  strict priority order. Subscriptions carry on alongside.
- **An item flows through the workstream that pulled it** and keeps its link to the source. The source's view
  is a query across every item linked to it.

## Decided by the maintainer (2026-11-27): workstreams, minimal first cut

- Each workstream has a name and five stage limits, defaulting to today's config. The per-approver cap stays
  global per person. Zero capacity is allowed. Anyone may create a workstream; create, set and list are CLI
  commands. Items belong to exactly one workstream; ranks are local to it. Sync, plan start, next and board
  accept a workstream filter. Existing logs replay into `default`. Pull by reference and subscriptions remain
  designed, not built, following the decisions of 2026-11-26.

## Agent decision (2026-11-27): implementing workstreams

- Across workstreams, priority classes (rework, held slots, front) win first, then position in each workstream's
  own priority order, then oldest item, workstream name and ID. Planning uses front, position and the same
  tie-breakers. This avoids comparing unrelated source ranks, while keeping the old single-stream order.
- Names match `^[a-z0-9][a-z0-9._-]{0,63}$` for URL path compatibility. Creation and limit edits record all five
  resolved limits to keep replay independent of later defaults. `default` follows config until explicitly set.
- Ready zero adds nothing; the global refill threshold is compared against each workstream's Ready usage.
  This preserves the current refill policy. Refs remain globally unique and known refs are skipped, since moving
  items by reference is not implemented.
  Resolved 2026-12-02: the threshold is now per workstream; see the maintainer decision of 2026-12-02.
- Lowering limits retains held slots; no new slot is allocated while usage meets or exceeds the limit. Release
  increases fill waiting items immediately, and a freed Release slot goes to the same workstream only, so
  release capacity is neither stranded nor transferred to another board.
- The board's top-level limits remain config defaults and usage remains aggregate, for existing consumers.
  Workstream views carry their own limits and usage. The claim event and claim result name the workstream for
  auditing and the future brief. No source link field is needed yet; absence means none and a later field is
  additive.

## Open (2026-11-27): workstream follow-up

- Who may change limits once membership and ownership are built? For now anyone can, with the actor recorded.
- Should sync report refs skipped because they already belong to a different workstream?
- Should the Ready refill threshold become per workstream?
  Resolved 2026-12-02: yes, derived from the Ready limit; see the maintainer decision of 2026-12-02.
- This branch lacks the main branch's claim brief, `metronome run`, runners guide and web board. On merge,
  carry `claim.workstream` from `flow.Claim` into the brief; carry `--workstream` into `next` and `run` and the
  runners guide (`docs/runners.md`); group the web board by workstream.
  Also add `slice.dependencies: [{"slice_id":"I1.1","title":"schema","status":"merged"}]` to the brief,
  resolving `after` against the board slices in listed order, and show `after: I1.1 (merged)` in the text
  brief. Test dependency reporting by `next --json` and claim gating by `run` on merge. In `docs/runners.md`,
  explain that a slice with unmerged dependencies is not offered; `next --slice` on one fails with a
  conflict naming what it waits on; `no_work` may list waiting slices. Show `waits_on` on the web board.
  Link `docs/backlog.md` from `docs/runners.md` and list it beside the brief and the run environment as an
  additive-only contract.

- Agent update (2026-11-28): the web board is now grouped by workstream and shows `waits_on`.

## Decided by the maintainer (2026-11-27): pre-planned slices in the backlog

- Backlog items may carry `slices` with the fields accepted by `plan propose`. On entering Plan these
  become the proposed plan, and the owner is asked to approve it. Items without slices behave as before.
- `predicted_tier` is optional; when absent, the item is tier 1 and the approval asks to confirm it.
  Previously a missing tier silently became 0. Present tiers retain their validation.
- The backlog contract is documented in `docs/backlog.md` and is additive only. Existing logs replay unchanged.

## Agent decision (2026-11-27): implementing pre-planned slices

- Store optional `slices` and `tier_defaulted` on `item_added`, with the resolved tier. Emit an explicit
  `plan_proposed` and approval ask on plan start, without changing `plan_started` replay semantics.
- The item's owner is the plan approver; the source cannot supply a different plan approver because the
  maintainer specified owner approval. Empty slices mean no plan, since a proposal needs at least one slice.
- Validate all items, including known refs, before refill, matching tier validation. A known ref is skipped
  entirely, including its slices and tier, since updating an authored plan needs a separate rule.
- Parking clears the proposal but not the backlog slices, so re-entering Plan proposes them again. A hand
  proposal supersedes the current proposal, preserving the existing plan replacement behaviour.
- Keep the approval question's prefix and add sentences identifying a defaulted tier and backlog-supplied
  slices, so the owner understands what is being confirmed.
- Link the runners guide on merge: this branch lacks `docs/runners.md`, and a stub would conflict with main.

## Open (2026-11-27): pre-planned slices follow-up

- Should a re-sync update slices or tier of a known item that is still Ready?
- Should a source be able to name the plan approver?
- Should the text board show that a tier was defaulted?
- Resolved 2026-11-29: slices can depend on whole items via `after_items`; see the item dependencies decision.

## Decided by the maintainer (2026-11-27): intake runs a source command

- The source owns the backlog. `metronome intake --workstream NAME [--every D] -- CMD` reads backlog JSON
  from CMD's stdout, once or periodically, without holding source credentials. Stderr passes through;
  a failed command or invalid result syncs nothing, reports the error and does not stop a periodic loop.
- Intake mirrors the source: add within Ready limits, rerank and update Ready titles, intent and labels
  (labels added 2026-11-27), and remove missing items from Ready. Work in Plan or later is never automatically
  dropped; report a disappearance.
  Report and skip claims held by other instances, local or hosted. Repeating the same sync is idempotent.

## Agent decision (2026-11-27): implementing intake

- Shelve rather than drop missing Ready items, preserving their identity for later restoration. The existing
  `item_parked` event returns an item to the front of Ready, so shelving has its own status and additive
  events. Hide shelves from the text board, but retain them in JSON and replay. The stored reason and claimant
  describe the shelving event, not a continuously updated source observation.
- Shelve before refill so newly freed room is usable immediately. Add and restore in source order under
  the existing refill threshold and Ready limit. Never evict an existing Ready item merely to make room
  for a higher-ranked new one; retain front priority for parked items.
- Update only rank, title, intent and labels on Ready items, including on restoration (labels added
  2026-11-27). Report changes to owner, value, tier or slices instead of deciding the open question about
  changing those fields.
- A foreign claim shelves a Ready item and prevents adding or restoring it. A foreign claim or disappearance
  in Plan or later produces a note, leaving authored work intact. Done and dropped items need no note.
  Report cross-workstream refs rather than moving them. Add-only `backlog sync` also skips foreign claims.
  In add-only sync, a reported foreign claim takes precedence over duplicate unmarked entries for that ref.
- Require a workstream and a non-null `items` array for intake, and reject repeated refs: there must be a
  single unambiguous, complete ranked list before removing work. Preserve add-only sync's existing defaults.
- Pass `METRONOME_WORKSTREAM` and the temporary `METRONOME_ITEMS` snapshot to the command so it can publish
  and recognise its own claims with its own credentials. `claimed_by` identifies someone else's claim.
  Metronome never writes to the source, preserving the decision that status mirroring is a team's skill or plugin.
- Refuse `--request-id` on intake because reusing one ID would suppress later rounds. Return informational
  notes in optional `Result.notes` to make skips and conflicts visible even when there are no events.

## Open (2026-11-27): intake follow-up

- Two instances can take an unmarked item before either source command publishes a claim. Should Metronome
  detect this or write the marker itself?
- Should a higher-ranked new item displace a lower-ranked Ready one?
- Should intake update value, tier or slices of Ready items? The owner part of this question was
  answered by MET-55 (2026-12-01).
- Should shelved items expire?
- Should an intake command have a timeout?
- On merge with main, link `docs/intake.md` from `docs/runners.md` and list it alongside `docs/backlog.md`
  as an additive-only contract; also point to the built-in GitHub Issues source. This branch lacks the
  runners guide; do not create a conflicting stub.

## Decided by the maintainer (2026-11-27): a GitHub Issues intake command

- `github issues --repo OWNER/NAME [--label L] [--project OWNER/N --rank-field Rank] [--owner WHO]`
  reads open labelled issues via `gh`, default label `metronome`, and prints the backlog contract.
- Order by numeric project rank with unranked last, or oldest first without a project.
- Ref is `OWNER/NAME#N` unless a `Metronome: REF` line preserves the existing reference. Map title, body intent,
  first assignee or fallback owner, and optional `tier:N` label; supply one pre-planned slice in the issue's
  repository, with criteria from a task list or Acceptance criteria section. Skip pull requests and non-issue project items.

## Agent decision (2026-11-27): implementing GitHub Issues intake

- Paginate REST issues and typed GraphQL number fields to avoid truncation and guessing at project field keys.
  Fail on missing or nonnumeric fields and incomplete reads. Default the rank field to `Rank`, require a project
  when specifying it, and reject comma-separated labels (the REST filter would mean AND).
- Sort ranks ascending to match Metronome, breaking ties by creation time then issue number.
- Use the first prose paragraph, collapsed and capped at 500 runes, for one-line intent. Ignore template comments
  and fenced code. Match the ref marker case-insensitively outside fences; prefer an acceptance section over
  task lists, join wrapped items and retain checked tasks so authored criteria survive import.
- Agent follow-up (2026-11-27, gate 1): strip only closed HTML comments and refuse backtick fence openings
  whose info string contains a backtick, so literal Markdown examples do not discard subsequent refs or criteria.
- Missing owners, invalid or conflicting tiers, invalid issue identity and duplicate refs fail the entire read
  with per-issue errors, rather than silently omitting work. Validate repository names to avoid malformed REST paths.
- The command adds no events, contacts no tracker, sets no value or claim marker, and leaves approvers empty
  (the existing default review rule applies). Existing approval gates remain unchanged.

## Open (2026-11-27): GitHub Issues intake follow-up

- Resolved below: an instance-specific label marks external claims; an assignee alone does not.
- Should approvers or multiple slices (such as sub-issues) come from the issue?
- Should value come from a project field?
- Should the label filter support multiple labels (OR)?

## Decided by the maintainer (2026-11-27): publish mirrors intake

Metronome hands workstream transitions to the source's own command, which updates the source's workflow.
This refines the November 26 decision that mirroring status back is the team's own skill or plugin: the
core still never writes to a source or holds its credentials. The GitHub publisher is one such command.

## Agent decision (2026-11-27): implementing publish

- Derive flat transition names from status differences while applying events, with separate ask transitions.
  Existing events keep their meaning; live and replayed transitions use the same derivation.
- A new `publisher_advanced` event stores a sequence cursor per workstream and publisher. Advance uses
  compare-and-set; batches have a bound but never split one event. Rounds drain batches and skip empty runs.
- Keep opaque publisher JSON beside the cursor, limited to 256 KiB. Save changed valid state even on command
  failure, without advancing its cursor. This lets the GitHub publisher preserve last-written Status across
  machines and partially failed batches without a new field, a hidden comment before a PR, or an unreliable
  inference from the GitHub user (who can also edit the board) or the current mapping.
- Claims use `metronome:claimed:INSTANCE` labels; each instance uses the same name on intake and publish.
  Assign on claim and remove only assignments the publisher made. One hidden PR marker per distinct PR
  prevents duplicate comments. Keep a completed-transition watermark with keys at its last sequence so
  terminal state can be pruned without replaying completed claim and Status writes after partial failure.
- Default mapping: planning and ready → Ready; claimed, submitted, pr_open and rework → In progress;
  in_review and approved → In review; done → Done. Latest mapped transition wins for multi-slice items.
  Adopt an already matching Status on first observation; otherwise only change a value matching the last-written
  value. Do not adopt a later human edit even if it matches a mapped target: doing so would give subsequent
  transitions permission to overwrite the edit. Report unresolved or ambiguous body references and skip;
  fail on configuration and gh errors.
- Review follow-up (2026-11-27): save changed publisher state after an interrupted command using a separate,
  five-second commit context. Only successful commands advance the cursor. Parking a slice already in rework
  publishes `parked`, not another `rework` transition. Keep publisher state out of the generic State JSON.

## Open (2026-11-27): publish follow-up

- How should a publisher recover if it changed an issue but Metronome was killed before committing its state,
  or the advance POST failed (service unavailable or five-second timeout)? On replay, the publisher can mistake
  its own Status for a human edit and stop updating it, or leave its assignee on the issue after completion.
  Should a person reconcile the issue, or should replay adopt a Status matching the transition's target?
- The race before a claim marker appears remains open. Concurrent publishers or a person editing during
  a GitHub write are not protected by a source-side atomic compare-and-set.
- Should a new publisher be able to start at the current end of the log?
- How should Status aggregate for multi-slice items?
- Should publish commands have a timeout, and should publisher state expire? Each state-saving cursor event
  stores the complete opaque state, so the log can grow by up to 256 KiB per such event.
- How should a publisher recover from a permanently inaccessible direct issue ref (deleted or transferred)?
  For now a failed direct issue read retries the round: a missing issue and insufficient permissions are not
  always distinguishable, and incomplete reads must not be acknowledged as success.
- On merge, link the publish contract from `docs/runners.md` and list it with the other additive-only contracts.

## Agent decision (2026-11-27): implementing Azure DevOps intake

- Map work item tags, other than `tier:N`, to the item's labels (added to the backlog contract on
  2026-11-27). Each tag is normalised with Metronome's label rule; a tag the rule refuses is skipped rather
  than failing the whole read, and at most 20 labels are kept, in tag order. (Merged with main by the
  maintainer's reviewer on 2026-11-27, replacing this branch's own labels field.)
- Parse Predecessor links and retain their reference mapping in the adapter. Report links inside and
  outside the result, except finished predecessors. The brief's dependency criterion is only partly met:
  cross-item dependencies remain open (#46), and `after` cannot express these links.
- Use `az devops invoke` to distinguish empty flat queries from link queries and read expanded relations.
  POST WIQL text or GET a saved query, then POST batches of up to 200 IDs. Require complete results;
  use private temporary files for request bodies and disable automatic organisation detection.
  **Unverified:** the `wiql` and `workitemsbatch` resource names and response shapes are based on the
  planned REST contract and recorded-shape fixtures, not a live Azure DevOps organisation.
- Default ready states are New, Approved, To Do and Proposed; a comma-separated override replaces them.
- Done, Closed and Removed are always finished, omitted with notes so local Ready copies are shelved.
- Any assignee is a foreign claim; otherwise non-ready unfinished states are claimed as `state STATE`.
  Claimed items keep their rank position in the result.
- Owners use uniqueName, then displayName, then the explicit fallback. Rank uses BacklogPriority, then
  StackRank, ascending, missing last and ties by ID. Refs are always AB#ID; tier comes from a tier tag,
  value is zero, and a Repo marker supplies a single pre-planned slice. Without one, Plan proposes slices.
  Convert HTML to blocks before decoding entities; use the first description paragraph for intent and
  acceptance list items or paragraphs for criteria. Keep approval gates unchanged.
- Agent follow-up (2026-11-27, gate 1): recognise only syntactically valid tag names and delimiters,
  rejecting unquoted opening angle brackets inside tags. Preserve literal or malformed angle brackets
  as text and split plain fields by line when no tag or closed comment is consumed, so comparison
  expressions and standalone Repo markers survive conversion.

## Open (2026-11-27): Azure DevOps intake follow-up

- Should Business Value supply value, or a migration marker preserve existing refs?
- How should the adapter publish claims, and should ready-state categories replace process state names? (publishing: see 2026-11-29)
- Resolved 2026-11-29: carry Predecessor links as `after` refs; see the item dependencies decision.
- Verify the az invoke call and response shapes against a live organisation.

## Decided by the maintainer (2026-11-27): slices can depend on other slices

- A proposed slice may list `after`, 1-based positions of slices of the same item that must merge first.
  Refuse cycles, self references and out-of-range positions at proposal. Neither automatic nor explicit
  claims (`next`, `next --slice`, `run`) may claim a waiting slice; an explicit claim names what it waits on.
  The last dependency merge makes it claimable without further action. The board, board data and brief
  show dependencies; existing event logs replay unchanged.

## Agent decision (2026-11-27): implementing slice dependencies

- Store `after` in the existing `plan_proposed` specs, resolve positions to slice IDs at `plan_approved`,
  and derive `waits_on` by removing IDs on `pr_merged`. No new event is needed; old logs have no
  dependencies. The board exposes both `after` and `waits_on`. Refuse duplicate positions rather than
  silently normalise the authored plan.
- Explicit waiting claims return `conflict` with each unmerged dependency's status. When no claim is
  possible, `no_work` names waiting slices in the requested workstream (or all workstreams without a
  filter), so a runner can see why. Existing capacity errors keep precedence.
- An approved item or slice cannot be dropped by the current engine: `plan drop` is only for items still
  planning. Dropping a plan therefore cannot strand a recorded dependent slice. A closed PR, or one
  merged on GitHub but not recordable in Metronome (for example, on a flagged slice or with no named merger
  when one is required), can still leave dependencies waiting. A qualifying rework merge satisfies slice
  prerequisites; item prerequisites still require the item to be done. On each poll, report the waiting slices
  alongside the dependency's PR and say a person must decide. Record no new event and do not release
  dependencies on an unrecorded merge. This surfaces the blockage without treating incomplete work as clean.
  (Updated 2026-12-02.)

## Open (2026-11-27): slice dependencies follow-up

- SPEC.md section 2.5 and finding 7 say an item's PRs merge together once all are approved. Ordered slices
  require an earlier PR to merge before the dependent slice can be claimed. The engine already accepts
  a merge of an approved slice before its siblings are approved, so ordered slices of a tier 2 or 3 item
  merge one by one ahead of Release. Is that intended, or should dependent tiers be separate items?
- Resolved 2026-11-29: allow dependencies across items in the same workstream; see the item dependencies decision.
- Should there be a recorded slice drop or PR abandonment event? Should dependent slices be dropped,
  released from the dependency, or raise an ask for the item owner?

## Proposed (2026-11-26), not decided

- **Release and Monitor read signal adapters.** An adapter records evidence on an item from a feature flag
  service (on or off, rollout percentage, targeting), traffic data (for example, the share of sessions on a new
  page against the old one) or an observability service (errors, latency, page load time). Each piece of
  evidence names its source and when it was read. Metronome keeps snapshots and a link, and the time series stay
  in the service that owns them. Uses:
  - Release progress and gates, such as "done when the flag is at 100% and the new page carries 90% of traffic".
  - Monitor checks, marking each hypothesis written at plan time proved or not from real numbers. A breach opens
    a triage item or uses the expedite slot.
  - Intake, where the same signals rank the backlog.
- **A read-only web view served by the Metronome binary,** built on the same HTTP API and event feed: the
  first version (one board, open runs, open asks and recent events) was built on 2026-11-27 at the maintainer's
  request. Per-workstream boards with stage columns and WIP counts and an item panel with recent history
  were added on 2026-11-30. A personal inbox and panels for signal adapters stay proposed. Writes such as
  approving or answering an ask stay in the CLI and MCP server.

## Decided from the SPEC review (2026-11-26), now in SPEC.md

- **WIP defaults:** Review 8, counting every slice from claim to approval, and a per-approver cap of 2 PRs ready
  for review. The per-approver cap is the real throttle on reviewers; Execute 5 can now bind. (Finding 1.)
- **Three waiting states:** flagged keeps its slots; stalled (lease expired) keeps its slots and another runner
  can claim it; parked (an ask or a stall timed out) frees every slot. The stall timeout is Open. (Finding 2.)
- **Tier and mode are outputs of the approver,** reported for an exact head SHA. The adapter may start the review
  or observe one the approver ran on its own events. The tier is recomputed for every new head SHA and can only
  rise. An approver that cannot report a tier is advisory only. (Findings 3 and 6.)
- **Merging is the last step of Review.** When every PR of an item is approved, the item takes a Release slot and
  its PRs merge. If Release is full, the last approved PR keeps its Review slot, so the wait is counted. UAT is
  required only at tiers 2 and 3. (Finding 7, except merge order across repositories, which stays Open; for
  tiers 0 and 1, see the decision of 2026-11-27.)
- **Default:** a `comment` verdict means not approved, and the PR goes to a human per its tier. (Finding 4.)
- **Default for the proof of concept:** the backlog is a local file. Metronome reads items from it and writes the
  items it proposes to a separate file. The read-side contract is now in `docs/backlog.md` (2026-11-27);
  the write-side contract is still to be written. (Finding 5.)

## How the existing tools fit

- A runner is a scoring-stage sandbox playing a kapellmeister ensemble. `claim` starts the sandbox, the context
  bundle becomes the kapellmeister task, and `stage ship` with the Work-Item trailer delivers the branch.
- A kapellmeister result is a runner's report, never gate evidence.
- Neither tool records which work item a run was for. The claim protocol and the commit trailer join them.
- Nothing pushes from inside a sandbox; a person publishes with `stage ship`. So `submit` records what the runner
  intends, and the item moves only when the GitHub event arrives.

## Review of SPEC.md (2026-11-26)

The findings as raised. Findings 1–4, 6 and most of 7 are settled above; 5 is settled only for the proof of
concept; 8–11 are still proposals.

These affect the proof of concept:

1. **The WIP defaults no longer add up.** A claim holds a Review slot until approval, so at most 3 slices can be
   in flight and the Execute limit of 5 can never be reached. The Review limit now measures pipeline depth, and
   the per-approver cap (Open) is the real throttle on reviewers. Proposed: raise the Review pipeline default to
   6–8 and decide the per-approver cap.
2. **"Park" and lease expiry contradict each other.** Section 5 has a parked Plan item keep its slot; section 4
   has parking release the Review reservation; section 8 has `release` free the slot on park. Section 4 keeps the
   Execute slot on lease expiry; section 8 frees it. Proposed: three named states. *Flagged* keeps its slots.
   *Stalled* (lease expired) keeps its slots and another runner can take it. *Parked* (an ask timed out) frees
   everything.
3. **The reviewer contract assumes an approver it can call.** The rules-gated approver available for the pilot
   reviews on GitHub events, so nothing calls it. It takes its mode from the repository's rules file and chooses
   its own rule, which in effect computes the tier. Proposed: the adapter observes a review for
   `(repo, PR, head SHA)` and reports `effective_tier` and `mode` as outputs, never as inputs.
4. **`comment` has no transition.** Section 7 lists it as a verdict, but nothing says what it does to an item.
5. **The backlog contract is missing, and it must cover writing as well as reading.** Metronome creates backlog
   items in about six places: `/learn`, regenerating a stale doc, an incident after an auto-advanced change, a
   rollout breach, adopting an untracked PR, and a dropped plan. Proposed: the backlog hands over an item with
   intent, value score, owner, predicted tier and an external reference. Metronome proposes new items back
   through the same adapter. The backlog owns intent and rank; Metronome owns the ready queue and everything after
   it.
6. **The tier is computed only once, but the fixer and rework change the diff.** Proposed: recompute on every new
   head SHA, and only ever upward.

These can wait:

7. **Where merging happens is undefined.** The SPEC doesn't say whether merge belongs to Review or Release, or
   where an approved item waits when Release is full, which leaves a queue nobody counts. The Release exit gate
   requires UAT at every tier, while section 6 requires it only from Tier 2.
8. **Items with PRs at different tiers.** When a Tier 0 PR would auto-merge and its Tier 2 sibling needs a human
   merge, the SPEC doesn't say which rule applies. Proposed: the item's tier sets the merge mode for all its PRs.
9. **Sibling PRs in one repository.** Merging one leaves the other out of date. Updating its branch counts as a
   change, so it needs a fresh Review slot and a new approval. Dependencies between slices aren't modelled, and
   stacking is ruled out.
10. **Approved slices waiting to be claimed aren't counted anywhere.** It's also unstated when an item gives up its
    Plan slot, and "Plan pulls when Execute has room" compares items with slices.
11. **Smaller gaps.** "Change type", which earned trust depends on, is never defined. Fixer passes use runner
    compute without an Execute slot.

Wording: section 1's "one shared tracker" may read better as "one shared flow record", since Metronome owns flow
state (slots, leases, flags, gate evidence) and not the backlog.

## Proof-of-concept choices (2026-11-26), to confirm

Choices made while building step 1 where SPEC.md was silent. Each is easy to change.

- **Placeholder timings:** lease 15 minutes, stall timeout 2 hours, ask timeout 24 hours. All three are still
  Open in SPEC.md section 12.
- **Only Answer asks park on timeout.** SPEC.md section 5 has Plan approvals escalate, Review approvals reassign
  and Verify asks keep the item red. Escalation and reassignment are not built yet, so those asks stay open past
  their timeout.
- **An answered ask leaves a slice stalled:** it keeps its slots, and the next claim resumes it.
- **Abandoning a run (`drop`) leaves the slice stalled too,** per the decided waiting states.
- **Claim order within a workstream:** rework first, then slices already holding slots, then parked slices
  returned to the front, then new slices by backlog rank. See the 2026-11-27 workstream ordering rule for
  selection across workstreams.
- **Moving into review needs green checks on the PR's head.** The per-approver cap is shown on the board but not
  enforced, because a person can mark a PR ready on GitHub at any time.
- **An approval must name the PR's current head SHA,** or it is refused as stale. A moved head withdraws the
  approval, per the decision of 2026-11-27.
- **The expedite slot is not built yet.** Untracked PR adoption is implemented (2026-11-28).
- **The GitHub poller is level-triggered.** `metronome github poll` compares what GitHub shows now for each
  submitted slice's branch with what Metronome has recorded, and records only what differs, through the same API
  calls a person would make. Each slice carries a version that every event on it raises, and request IDs combine
  the GitHub fact with that version. A repeated poll records nothing, and a fact that comes back (a head pushed
  away and back, a check that fails and passes again) is still recorded. A webhook, when hosted, only needs to
  trigger the same comparison for one PR. It reads GitHub through the `gh` command, as whoever `gh` is signed in as.
- **What counts in review:** only reviews of the PR's current head count, each reviewer's latest review wins, a
  dismissed review counts as none, and a comment never approves. When a slice names approvers, only their reviews
  count; otherwise anyone's does. An approval also needs green checks on the head. A change request sends the
  slice back once; while it stands on the same head, the poller says it is waiting for that reviewer.
- **Checks:** only the latest run of each check on the head counts, and the worst of those decides. Skipped and
  neutral runs pass; cancelled runs fail. A head with no checks is never green, so a repository without CI keeps
  its slices out of review. A draft PR never moves into review.
- **Reported, not recorded:** a PR closed without merging, and a closed or merged PR on the branch that
  Metronome never recorded for the slice, such as one left from an earlier use of the branch name. The poller
  also follows a slice being reworked (queued, running, flagged or stalled) that has a recorded PR. Queued
  or stalled slices return to review on a new green head. A merge of the recorded PR by a named merger
  is recorded for queued, stalled or running rework, regardless of checks. A close, a merge of a flagged
  slice's PR, or a merge without a named merger still gets a note naming the slice, the PR, what happened
  and who merged if known, saying a person must decide.
  A submitted slice with a branch but no recorded PR is the exception. Each poll looks up
  PRs whose head is exactly that branch in the slice's repository. It links an open one (latest update,
  then highest number), otherwise the most recently merged one (latest merge, then highest number), if it
  merged after the slice was submitted.
  Forks and PRs closed without merging are ignored. A merge without a named merger is reported,
  not recorded. An empty result changes nothing and is retried each poll. (Updated 2026-12-02.)

## Verified on the development machine

- 2026-11-26: the `codex`, `copilot` and `agy` command-line tools are installed alongside Claude Code. Each one's
  hook, MCP and background-session support has not been checked yet.

## PR adoption (2026-11-28)

Maintainer decisions (2026-11-27 and slice criteria): adopt existing PRs once through a workstream label,
`github adopt`, or a source item naming a PR; new items belong to the adopting workstream and are owned
by the author. Normal review rules apply. Forks are refused (narrowing SPEC section 8's never-rejected rule).
Prefer the only non-draft open PR when a source names several, and report ambiguity. Rework runners update
the shared branch before working and ask if that cannot be done cleanly.

Agent decisions (2026-11-28):

- Record adoption in one additive `pr_adopted` event, using the existing Ready item ID for source adoption,
  because prior events require a run to record a branch. The slice holds Review at `pr_open`; green checks
  and a non-draft PR are still required to enter `in_review`. New work waits when Review is full.
- Skip plan approval because the work already exists; use the source tier or a PR's `tier:N` label (default 1).
  New items rank after existing work. Keep the source item's owner, recording PR authorship separately.
- Store the workstream adoption label with a separate event; opt into repository discovery with `--adopt-repo`
  rather than searching other people's repositories. Removing a label does not stop existing tracking.
- Use a per-item `prs` list so the poller can choose from current PR facts. Never plan Ready items naming PRs.
  Intake may update references only on Ready items, preserving work already in progress.
- Expose the adopted PR in `slice.adopted` and require the recorded branch on submit, because the service cannot
  inspect a runner's checkout. Follow the specific PR number rather than guessing from a reused branch name.
- Engine PR uniqueness plus request IDs make retrying safe. Reuse issue body parsing for PR criteria.
- Add an `adopted` publisher transition, mapped to In progress; set the claim marker without assigning the issue.
  Since adoption immediately tracks a PR, do not raise an extra untracked ask as described in SPEC section 8.
- Azure DevOps GitHub ArtifactLink repository resolution: **Verified 2026-12-06** by the owner's
  sanitized live recording of the Development-panel request and response (not a live lookup by this run).
  The board UI POSTs `_apis/Contribution/HierarchyQuery/project/{projectId}?api-version=7.1-preview.1`
  with `ms.vss-work-web.github-link-data-provider`, identifiers and `workItemId`, reproduced through
  `az rest` with resource `499b84ac-1321-427f-aa17-267ca6975798`. The GUID is a repository internal ID;
  results match by type, repository ID and PR number, with null-state or missing results unresolved.
  See `internal/ado/testdata/github_artifact_*` and its provenance README. Preview lookup failures retain
  the hold and guidance to add a `PR:` line rather than guessing a repository.
- Agent decision (2026-11-28 review): keep unresolved linked-PR items out of fresh planning by marking them
  claimed when no explicit PR reference exists. Skip direct PR references in the issue publisher (including
  later item transitions); intake does not report direct adoptions missing from its source or newly named PRs
  already followed by the item. These observations do not require a human decision.

## Agent decision (2026-11-28): health probes and database backups

- Listen before replay. `/healthz` returns 200 `{"status":"ok"}` without touching the store, so a slow disk
  does not trigger a liveness restart. `/readyz` returns 503 `{"status":"starting"}` during replay and 200
  `{"status":"ready","last_seq":N}` after replay and a successful event table read. A failed read returns
  503 `{"status":"unavailable","error":"..."}`. Other routes return 503 until replay completes.
- The local CLI uses `VACUUM INTO` for a consistent snapshot without blocking WAL writers, verifies
  `integrity_check`, and syncs a temporary file before publishing with an atomic hard link. Unlike a rename,
  the link cannot overwrite a destination created by another backup concurrently. Restore is an offline
  file swap. There is no HTTP backup endpoint because the unauthenticated API would expose the whole log.
- No event or schema change; existing logs replay unchanged.

## Decided by the maintainer (2026-11-28): hosted shadow mode

One hosted instance runs `serve` with its event store, intake, publish and GitHub polling beside it, and an
authenticating proxy in front of the board. PostgreSQL is the recommended default store for hosted instances
and SQLite remains supported; operators choose (see the PostgreSQL store). Laptops do not write to it yet; OIDC and runner tokens
come later. Publish a generic image to GitHub's container registry and a generic Helm chart. Operators extend
the image with their own tools and maintain their own values and infrastructure elsewhere.

## Agent decision (2026-11-28): one configuration runs an instance

- Use strict JSON version 1, additive-only; unknown fields fail rather than silently changing behaviour.
- Apply declared workstream settings through the existing API. Omitted limits and labels stay unmanaged;
  nothing is deleted. No new events or replay semantics.
- Run existing intake, publish and poll rounds in-process through the service handler. Log each round by
  loop name; failures and panics retry with exponential backoff from one second capped at the interval.
- Inherit the operator's environment for secrets, with no secret fields or implicit shell expansion. Do not
  log command arguments or environment. Restart to apply changes; no reload in this slice.

## Open (2026-11-28): instance configuration follow-up

- Whether to accept YAML or reload on SIGHUP.
- Per-round command timeouts (see intake and publish follow-up); whether standalone loops should share backoff.
- Whether to pass `METRONOME_URL` to children, or have the file own `addr`, `db` and `tick`.
- Whether omitted limits should converge to defaults or undeclared workstreams be reported.
- Whether to support structured JSON logs for hosting.

## Open

Everything section 12 of SPEC.md marks Open or Unverified, plus:

- 2026-11-28: whether `serve` should schedule backups itself, and the retention and off-volume copy policy.
- 2026-11-28: whether to offer an authenticated backup endpoint once OIDC exists.
- 2026-11-28: whether readiness should change before shutdown to allow draining, or probes use a separate port.
- 2026-11-28: whether readiness should check freshness, such as the tick loop's last success.

- 2026-11-28: whether adoption should bypass full Review, whether label removal or PR closure should drop
  adopted items, whether forks allowing maintainer edits can be supported, how to resolve Azure DevOps linked
  PR repositories, whether intake should change PR references after Ready, and whether adopted items need
  an untracked ask.

- 2026-11-28: whether a flagged slice should also return to review on a green push.
- 2026-11-28: whether to use the push or timeline actor instead of the head commit author for the pusher.
- 2026-11-28: whether to adopt a replacement PR on a rework slice's branch.

- 2026-11-27: whether the closing retry schedule and bounds should become flags, and whether a lost submit
  should automatically raise an ask for the item owner.

- 2026-11-27: agent's open questions: whether labels should update on items in Plan or later, and whether
  to allow non-ASCII labels.
- 2026-11-27: what happens when an approver reports an effective tier of 2 or more on a tier 0 or 1 item.
  Effective tiers are not recorded yet, so only the confirmed tier decides today.
- 2026-11-27: whether plan approval should stop overwriting the predicted tier, which SPEC.md section 6 keeps
  for comparison. The existing board behaviour is preserved for now.
- 2026-11-27: what a withdrawal should do when a sibling PR of the item has already merged; today the item
  returns to executing and the merged PR stays merged.
- 2026-11-27: the board page has no authentication, like the API it reads; keep it on the default loopback
  address unless protected. OIDC now protects API data; built-in browser sign-in remains open.
- 2026-11-27: whether to add a tail query to the events feed once logs grow, to avoid reading the whole log
  on first load.
- 2026-11-27: whether to list item-level asks and timed-out asks in the runner brief.
- 2026-11-27: whether to record the head SHA a change request reviewed; this needs a new event payload field.
- The repository for the proof-of-concept pilot, and the mapping from its approver's rules to tiers 0 to 3.
- How the local service authenticates to the approver's results.
- When a workstream's own backlog and its subscriptions compete for one free slot, which goes first.
- Which other kinds of identity link to support, such as agent attribution tools.
- How the OIDC provider is configured for a self-hosted install: addressed by the OIDC decision below.

## Agent decision (2026-11-29): OIDC sign-in

- Use the standard library with RS256 and ES256, 60 seconds of skew, an hourly JWKS refresh and a
  30-second unknown-key refresh limit. Provider outages fail closed with 503 without preventing startup.
- Require an explicit actor claim and allow domain stripping. Expose issuer and public client settings
  for device sign-in; allow selecting access or ID tokens. Probes, assets and auth configuration are open.
  Optional anonymous reads cover board, events and workstreams, but a bad bearer gets 401 even there.
  Conflicting actor headers get 403. Only in-process `LocalHTTP` calls bypass bearer authentication.
- Stamp optional issuer and subject on events. SQLite upgrades additively; PostgreSQL advances to v2
  under the writer lock and older binaries cannot use it. Replay does not interpret the new field.
- Use a private per-server cache and a file lock for refresh, refuse unsafe modes and require TLS
  except on loopback. Only `login` starts a device flow. A bearer supersedes the `$USER` fallback,
  but must match an explicit actor. Children get neither the person's bearer nor default cache access.

**Open (2026-11-29):** proxy identity headers, browser PKCE sign-in, per-action roles, provider-specific
`audience`/`resource` device parameters, additional signing algorithms, logout revocation, GitHub identity
linking and whether to hide authenticated subjects from anonymous feeds.

## Agent decision (2026-12-02): open the device verification page (I62.1)

- The plan records Tier 2 approval (F91), overriding the Tier 1 intake prediction. Desktop UAT and human
  sign-off are release evidence.
- After printing the manual sign-in instructions, fresh `login` opens only the exact base
  `verification_uri`, not the complete link. `--no-browser` skips the launch; refresh and logout never launch.
- Use `open` on macOS and `xdg-open` on Linux without a shell. Strip Metronome credentials and GitHub App
  settings from the child environment, discard child output and reap the child without delaying polling.
  A launch error prints a fixed manual sign-in reminder and does not affect authentication.

## Agent decision (2026-11-29): run tokens

These are implementation decisions beyond the backlog's run-token criteria:

- Issue `mrt_<run-id>_<base64url-secret>` using 32 random bytes. Persist the SHA-256 hash in additive
  claim data so credentials survive replay with their leases. Legacy events need no migration.
  Audit scoped actions using the claimant's identity and the first 16 hex characters of the hash.
- On a duplicate claim for an active run, the same claimant and OIDC identity get a fresh token.
  A `run_token_issued` event replaces the hash, fencing stale requests without taking another slot.
- Allow reads of the run and its own history for runner recovery and submit with review replies.
  Run-token writes cannot reuse another credential's idempotency results.
- After closure or expiry, let the same run token retrieve its own recorded command result using
  the original request ID. This is a replay only: reads and new commands remain unavailable, and
  a replaced token cannot replay results.
- Return the secret in the API claim response, not in `next` output or the brief. Run and dispatch
  pass it to local and remote adapters only for HTTPS or loopback URLs. The wrapper keeps using its
  own credentials except for wrapped plan proposals and release reports, as decided in F84 below. With OIDC off, run tokens
  still work but are not required by the API.

**Open (2026-11-29):** whether intake and publish need scoped credentials; whether to offer explicit
revocation or reissue; whether other wrapper commands should use the run token; whether to hide token
hashes from anonymous event reads; and how Metronome-issued tokens relate to the preferred platform-issued
credentials for cloud runners.

## F84 maintainer decisions (2026-12-01): planning approval, release sign-off and wrapper credentials

- A planning run accepts proposals using its own token or, without a token, from its claimant only.
  This applies on signed-in and unsigned boards. The additive event `source` marks verified proposals and
  release reports as `run`, unverified ones as `claimant`, and direct plans as `hand` or `backlog`.
  Unscoped release reports retain their existing acceptance, including from actors other than the claimant.
  Public `proposed_by` still names the actor of a proposal through a run. Verified proposals also record
  `runner_id` and expose `proposal_runner` for display on the board and in history.
- Wrappers use the fresh claim token for plan proposals and, when available, release reports on HTTPS or
  loopback. They never retry a refused run token with the person's bearer. On a proposal 401, read the run
  using the wrapper's credentials and preserve any unconfirmed plan privately. On unsigned non-loopback HTTP,
  propose without a bearer. Other wrapper commands are unchanged.

Same-actor rules and how runs are treated (2026-12-01):

- Plan approval: only token-verified proposals and historical proposals with a run ID but no `source`
  get the run-backed rule. The owner approves separately and may be the claimant. An unverified claimant
  proposal needs a different actor: the owner approves if someone else proposed, or another actor approves
  if the owner proposed. Direct hand proposals also need a different actor. The actor who started an authored
  backlog proposal may still approve it.
- Release sign-off: only the owner signs off. The owner may be the claimant or reporter on a token-verified
  report or a historical run report with no `source`. On a new unverified report the owner must be distinct
  from both the claimant and reporter. Run tokens never approve plans or sign off releases, including over
  trusted in-process HTTP.

Agent decisions (2026-12-01): a legacy proposal without a run or source is authored only if it immediately
follows a start for the same item, actor and timestamp, reproduces the authored slices, and matches the request
prefix when both events have one. A start alone never supplies a proposal. A credential-safe claim missing
its token preserves nonempty plan output privately, drops the run and exits nonzero without proposing.

Agent decision (2026-12-01): after a proposal 401, only `proposed` and `flagged` run closures confirm a
proposal or ask. A drop or supersession is not confirmation: preserve nonempty plan output privately and
exit nonzero, without retrying with the person's bearer.

Agent decision (2026-12-01): after merging `main`, run-backed and hand-proposal approval rules apply unchanged
to items from stored intake sources. `Item.Source` records intake provenance separately from the internal proposal source.

Maintainer decision (2026-12-01): this item stays at tier 2, as confirmed at plan approval. Run-bearer
handling on trusted in-process HTTP was surfaced as a Tier 3 authentication signal under SPEC.md §6.

## Agent decision (2026-11-30): credential-bearing branches

- The wrapper refuses branch-file values containing the claim's token, an issued run-token shape,
  anything matched by GitHub redaction, or another credential known to the wrapper. It drops the run
  and exits 1 without submitting or printing the branch. Credential refusal takes precedence over
  the ordinary multi-line check so that a multi-line private key is also reported as a credential.
- The engine refuses run-token shapes on submit. The API also refuses GitHub redaction shapes,
  regardless of the authenticating credential, with HTTP 400 `invalid` and no echo of the branch.
  Refusal adds no events, and existing events are neither rewritten nor reinterpreted.

**Open (2026-11-30):** whether to extend checks to other wrapper-forwarded text (plan files, review
reply reasons and notes, or remote status reasons beyond current redaction), scrub tokens already
stored in old events, or recognise other providers' credential shapes.

## Review comments become rework (2026-11-29)

- Maintainer, 2026-11-27: per-workstream Request changes (on), command (`/metronome fix`, empty disables),
  and quiet period (10m, zero disables) triggers. Trust defaults to `auto`, counting people on private
  and internal repositories and writers on public repositories; alternatives are `all`, `write`,
  `approvers` and named logins. Bots require explicit `trusted_bots` on every repository because they can
  quote third-party text.
- Agent, 2026-11-29: trust also filters Request changes. Trusted bots bypass
  the people trust setting; ghosts and mannequins do not count. Unknown visibility uses the write rule;
  `approvers` without named approvers falls back to write access.
- Agent, 2026-11-29: triggers run only in review, in Request changes, command, quiet-period order. The
  anchor is the later of recording the head and the last rework. Commands match the trimmed first nonblank
  line, case-insensitively. Conversation comments and review bodies count after first recording the PR,
  once each. If a bare command is the only feedback, it carries an empty comment entry so a command-only
  run can reply as well. Previously acted-on formal review IDs are derived from the existing event IDs to
  avoid suppressing other new triggers while a standing change request remains.
- Agent, 2026-11-29: cap briefs at 100 entries and 8 KiB per entry; reply notes/reasons at 500 bytes.
  Incomplete activity (including truncation) or a failed permission lookup makes the poll round report an
  error. Defer both approval and review rework for that slice until a complete read; a formal verdict is
  not a substitute for the missing evidence. Missing settings use the defaults.
- Agent, 2026-11-29: poller posts replies rather than the sandboxed runner; one PR comment covers
  conversation/review replies, with markers for retry idempotence. Unreported entries are not addressed;
  a run without a new head addresses nothing. Malformed files and invalid notes/reasons still submit
  without replies and exit 1. Missing, duplicate or out-of-brief reply IDs instead reject the submission
  atomically so the runner can correct them under the same claim.
- Agent, 2026-11-29: additive events `workstream_review_set`, `review_rework_requested`,
  `review_replies_submitted`, `review_replies_posted`; additive comments on `pr_changes_requested`.
  Existing events retain their meaning.
- Agent, 2026-11-29: review rework submits must use the recorded PR branch, including Request changes
  rework replayed from legacy logs and runs open before upgrade. Unavailable threads are recorded as
  handled without a posted ID so other replies can finish. Explicit missing replies files are errors;
  the wrapper's optional missing file is still allowed.
- Agent, 2026-11-29: review bodies of every state, including approvals, are eligible feedback under the
  same trust rules as conversation comments; a formal approval still applies under the reconciliation rules.
- Open, 2026-11-29: comments arriving during a running rework are older than its push and do not trigger
  again by themselves; whether they should is undecided. Whether commands should trigger in `pr_open`
  or `approved`, the fallback for unnamed approvers, pagination beyond 100, and whether an untrusted
  change request should raise an ask remain open. The GitHub App viewer identity and required reply
  permissions are Unverified.

## Review reply footer (2026-11-29)

- Reviewer proposal, not yet decided by the maintainer: a per-workstream review setting, empty by default,
  containing plain operator text with no attribution added by Metronome.
- Agent, 2026-11-29: capture the footer at submission in the additive `review_replies_submitted.footer`
  field, so retries are consistent and changing the setting never alters earlier replies. Legacy events
  have no footer. Old workstream settings also replay with an empty footer.
- Agent, 2026-11-29: place the footer after the reply text with a blank line, before the hidden marker;
  once per conversation comment, before its final marker. Empty footers leave reply bodies unchanged.
- Agent, 2026-11-29: require valid UTF-8, at most 1000 bytes, no controls except newline, no Unicode
  format characters, no surrounding whitespace and no `<!--` or `-->`. Pass the footer through the
  existing marker escape as well.
- Agent, 2026-11-29: validate the raw JSON footer bytes in both API updates and instance configuration
  before decoding can replace malformed UTF-8. An explicitly encoded replacement character is valid text.
- Agent, 2026-11-29: reject footer lines starting with a Markdown code fence (three backticks or three
  tildes, preceded by zero to three spaces) so an unclosed fence cannot expose the hidden reply marker.
- Open, 2026-11-29: whether replies submitted before a footer was set should pick it up; whether to
  provide default attribution; whether to restrict Markdown or mentions; whether to show the footer in
  the `workstream list` table.
- Open, 2026-11-29: whether to restrict raw HTML block starts in footers to further protect marker rendering.

## 2026-11-29: PR merge readiness

- Maintainer: conflict rework by default; merge the base into the PR branch, resolve, test and push.
  Withdraw existing approval. Update behind branches by default, with rework on failure; `rework` and
  `ignore` are alternatives. Only act on GitHub's `BEHIND` status. Rerun failed approved-head checks once
  by default, then withdraw approval and rework on repeat failure or an unavailable rerun; alternatively
  rework immediately. Workstream settings control all three policies; unknown mergeability waits.
- Agent: allow `ignore` for conflicts. Use an additive `workstream_merge_set` event and partial `merge`
  configuration block. Skip drafts and give conflict rework precedence over checks and behind rework.
  Ignoring conflicts does not disable the independent policy for checks failing after approval.
  Reasons are `conflicts_with_base`, `behind_base`, `branch_update_failed`, `checks_failed_after_approval`.
  Base-related rework must submit the recorded branch. Detail is recorded in the event and poll output, not the brief.
- Agent: record intent before acting, deduplicate attempts per head and rework per reason and head.
  Wait 15 minutes for a moved head or new failed result before fallback; compare failed check start times
  using GitHub's clock. Non-Actions failures cannot be rerun by this implementation; incomplete Actions
  run listings also fail closed. Clear the approved SHA in the new rework event, without changing old events.
- Open: whether conflict rework counts toward the three-pass fixer cap; whether non-Actions suites should
  be re-requested; how to handle busy repositories where repeated updates withdraw approval.
- Unverified: GitHub reporting `BLOCKED` instead of `BEHIND` before reviews are satisfied, empty
  `workflowName` for non-Actions check runs, update and rerun permissions, and GHES `mergeStateStatus` support.

## Agent decision (2026-11-29): implementing the Azure DevOps publisher

There are no maintainer decisions beyond the backlog criteria; the following choices are the agent's.

- Use the intake's `AB#ID` reference, skip other refs and project mismatches, and never create work items.
  Persist last-written state, assignment, links and completed transition keys like the GitHub publisher.
- Mark claims with `metronome:claimed:INSTANCE` among semicolon-separated tags. Intake gains `--instance`:
  foreign tags take precedence over assignment and state, while only one's own marker suppresses those
  claim signals. Neither becomes a backlog label.
- Require `--assignee` instead of guessing the az identity. Assign on claimed only if unassigned and not
  changed since a previous write; clear only a still-matching publisher-added assignment on done/dropped.
- Default to Scrum (Committed/Done); Agile and CMMI use Active/Closed, Basic Doing/Done. Map claimed,
  adopted and done only by default; repeatable `--map` overrides after the preset, including unmapping.
  Protect changed state before checking whether it matches the next target.
- Batch-read revisions and fields, use one JSON Patch per record with `test /rev`, and advance publisher
  state only after success. The revision guard protects edits between read and write.
- Link GitHub PRs with Hyperlink relations, not ArtifactLinks (the Boards connection ID is not known).
  Deduplicate against both current hyperlinks and publisher state.
- Agent review correction (2026-11-29): retain batch-read hyperlinks and successful hyperlink additions
  when a PATCH response omits relations. Ignore empty claim-tag suffixes so they cannot erase an existing
  intake claim, and preserve a human unassignment on later claims without sending a redundant release write.
- Suppress az stderr and omit raw az output and error text in both intake and publishing. Credentials
  remain with az. The PATCH resource `workitems`, response shape and empty-string unassignment are
  Unverified live; fixture tests cover the planned contract.

## Open (2026-11-29): Azure DevOps publisher follow-up

- Per-work-item-type mappings: a Scrum Task has no Committed state; failed writes retry until the mapping is fixed.
- Real GitHub ArtifactLinks through the Boards connection and live verification of the az PATCH contract.
- Handling deleted work items that currently fail the batch and wedge the round.
- Whether to retain the assignee on done instead of clearing it.
- Recovery after a crash between the external write and the publisher state commit, shared with GitHub.

## Agent decision (2026-11-29): items can depend on other items

- Maintainer criteria: carry item dependencies from intake, gate slice claims until prerequisites are done,
  report blockers and unavailable refs, preserve replay and test the behaviour.
- Agent: add optional item `after` and slice `after_items` ref lists, limited to 20 distinct, nonempty refs
  each, without surrounding whitespace. Refuse self-dependencies, cycles over item and slice prerequisites,
  and dependencies on the dependent item's adopted PR plan. Hand-written proposals require known refs in
  the same workstream. Existing slice `after` positions are unchanged.
- Agent: done is the existing `done` item status, after all slices merge at tiers 0–1 and after release at
  tiers 2–3. Resolve refs against state at claim and display time. Ready, planning, executing, awaiting
  release, releasing and shelved/claimed prerequisites wait; done does not. Unknown, dropped, shelved/missing
  and other-workstream refs do not wait and have a reported reason. Do not mark them done.
- Agent: carry only refs known locally or in the source and in the workstream. Defer adding/restoring a
  successor until its carried refs are known, including when its predecessor is claimed in the source.
  Refill with repeated source-order passes, preserving rank. Intake mirrors `after` on Ready and restored
  items, omitting unknown refs until known; it reports changes to held items rather than rewriting them.
  Record `item_unlisted` when a shelved/claimed item vanishes from the source, clearing the claimant and
  changing the reason to missing. Items already held in Plan or later stay held. New event payload fields
  are optional and omitted when empty; legacy logs retain their meaning.
- Agent: add derived item dependencies and slice waits to board views; explicit claims conflict naming the
  blockers and `no_work` lists waiting slices. Claims and intake note released dependencies, and briefs
  include `slice.item_dependencies` (empty list when none). Polling reports a waiting item ref alongside
  a predecessor's closed or unrecorded merged PR without treating that PR as merged.
- Agent: Azure DevOps carries unfinished `System.LinkTypes.Dependency-Reverse` targets in the query result
  and reports targets outside it. GitHub uses repeatable standalone `After: TOKEN` body lines outside
  fences, resolving local issue numbers and refs within the open labelled result. Report and omit targets
  not in that result. This works with existing issue reads and needs no extra permissions or per-issue
  requests, including on hosts without a native dependency API.
- Agent review follow-up (2026-11-29): cycle checks use only the active slice plan or proposal (falling
  back to pre-planned slices) and source dependencies that intake or sync may store, not ignored edits.
  Refill restores a returning, unclaimed, previously missing predecessor before admitting a new or
  restored successor. Only queued or stalled slices show claim waits in board views; a returning
  prerequisite does not retroactively unclaim an active slice.
- Agent review follow-up (2026-11-29): the built-in adapters omit and report dependencies declared by
  items with PR references, including a linked GitHub PR, rather than refuse the entire source round.
  Hand-written backlog items with both PRs and dependencies remain invalid. GitHub `After:` lines with
  zero or multiple tokens are treated as prose, not errors, to preserve ordinary issue descriptions.
- Agent review follow-up (2026-11-29): exclude shelved items' old item-level edges from cycle checks;
  keep their pre-planned slice edges and check the effective `after` on restoration. On Ready and restored
  items, retain a stored ref omitted by intake if its target is absent from the source but still blocks
  in this workstream. Source closure cannot stand in for release completion. Removing a link to a target
  still in the source is an edit. For held items report actual changes to known, same-workstream refs,
  not the omission of absent predecessors or refs intake would not carry.
- Agent review follow-up (2026-11-29): retain omitted, absent predecessor refs on Ready or restored
  items only while the predecessor is held in Plan, Execute or Release, and not when the successor names
  PRs for adoption (report the omitted wait). Exclude old item-level edges from cycle checks for Ready
  items being shelved in the same round. Superseding the earlier source mapping rules, Azure DevOps
  carries finished predecessors in the query result, and GitHub carries unresolved local issue numbers
  as default `OWNER/NAME#N` refs. Known releasing predecessors thus block successors that enter later;
  unknown refs are reported and omitted by Metronome. Closed issues with `Metronome:` ref overrides
  cannot be resolved by issue number without further reads. GitHub reports and skips self-references
  instead of refusing the source round; hand-written self-dependencies remain invalid.

## Open (2026-11-29): item dependencies follow-up

- Whether to allow cross-workstream dependencies.
- Whether to read GitHub's native blocked-by dependencies; API availability on GHES is Unverified.
- Whether intake should update `after` on items in Plan or later, or raise an ask when a prerequisite is released.
- Whether to defer planning a Ready item whose edited `after` ref is not yet known locally: intake reports
  and omits the ref until it arrives, but the item may enter Plan before the next source round.
- Whether the brief should also include slice-level dependencies and whether deferred successors should
  be visible on the board before entry.

## Agent decision (2026-11-29): dispatcher tests name their actor

- The failing tests relied on ambient `METRONOME_ACTOR` or `$USER`. Without either, the tracker refused
  their claims, including the two runs whose test commands never started and timed out waiting for readiness.
- Dispatch and run already preserve the resolved actor (`--as`, then `METRONOME_ACTOR`, then `$USER`)
  on tracker requests, including the PR footer read, and export it to child commands and remote status
  commands. GitHub PR operations use the host's GitHub credentials. No product or event change is needed.
- Tests now name their actors explicitly. The dispatch regression checks child execution, PR creation
  and all tracker request headers with the ambient actor absent and with an unrelated actor present.

## Open (2026-11-29): dispatcher actor follow-up

- Should `run` and `dispatch` return a usage error before claiming if no actor resolves, rather than
  fail with the tracker's `missing X-Metronome-Actor header` error?

## Agent decision (2026-11-29): children that name no GitHub owner

- In discovery mode, an intake or publish child whose arguments name no GitHub owner, and that has no
  `github_owner`, runs without a GitHub token instead of failing the round. The first hosted instance's
  intakes read Azure DevOps and an HTTP backlog, touch no GitHub owner, and failed every round with
  "cannot tell which GitHub owner the command touches".
- The child still never sees the App settings, and ambient `GH_TOKEN`, `GITHUB_TOKEN` and enterprise tokens
  are removed too, so an instance signed in as an App never hands a child a person's token. A command that
  needs GitHub but names no owner fails with its own authentication error; `github_owner` fixes it.
- Conflicting owners still fail the round.

## Decided by the maintainer (2026-12-01): a scheduled backlog manager (F70)

- Workstreams can supply a backlog management command rather than adding Go code. It files, labels and
  ranks source issues without overwriting human edits; intake still mirrors the source into the tracker.
- `serve` supervises one `manager` loop per configured workstream. `max_failures` defaults to 3 and
  stops the loop until restart after that many consecutive failures. Scheduled summaries go only
  through the redacting loop health reporter.
- `metronome manage` runs the same contract once. To preserve the single-writer rule it refuses if
  the board lists a scheduled manager unless the operator passes `--force`.
- The instance file change is additive; the version remains 1.

## Agent decision (2026-12-01): implementing the manager contract

- The context uses board item objects because ranking and labelling need more than the intake
  snapshot's IDs and status. Repositories come from the board workstream view.
- Managers use intake's installation selection and credential stripping, and expose the selected App
  token as both `GH_TOKEN` and `GITHUB_TOKEN`. Other command environments are unchanged.
- Empty stdout is a valid report. Notes are an array of strings and are printed as individual
  redacted lines. One-shot output also prints a nonempty redacted summary.
- A stopped loop still reserves the workstream's manager slot for the single-writer check.
  Cancellation during shutdown does not count as a failure. The cap round records both failure and
  stop so the board shows the full consecutive failure count.
- Manager failures retry on `every` via an opt-in supervisor flag, so the cap counts scheduled rounds.
  Other loops keep their backoff. The stopping round logs `stopped` instead of a retry delay.
- Manager summaries are redacted before truncation, rendered on one line and capped at 300 Unicode
  characters including the truncation marker. Manager decoding errors name the workstream and block.

## Open (2026-12-01): manager follow-up

- Filing reviewers' notes as backlog issues is a separate item.
- Whether to impose a per-round timeout or explicitly supply `METRONOME_URL` to managers.
- Whether to provide a way to restart a stopped manager without restarting `serve`.

## Agent decision (2026-12-01): filing DECISIONS.md follow-ups

- File only top-level bullets that end with an HTML comment containing `metronome:follow-up ID`
  in an ATX heading section starting with `Open`, case-insensitively. Subheadings remain in the
  section until a heading of the same or higher level. Indented text continues a bullet; markers
  in fenced code are ignored. IDs start with an ASCII lowercase letter or digit and use at most
  64 lowercase letters, digits, dots, underscores or hyphens. Report malformed and misplaced
  markers; any duplicate ID outside fenced code blocks all copies.
- Read the file at the default branch's head SHA and use the repository's HTML URL for immutable
  line links. Deduplicate against all issues regardless of state or labels, excluding pull requests.
  Never edit an existing issue.
- Require an assignee and use the fixed labels `metronome` and `follow-up`. Collapse the bullet text,
  cap the title at 100 characters and put the bullet text before the source link and hidden marker.
  Escape paragraph prefixes that GitHub Issues intake would otherwise read as structure or directives.
- Always read the project and its numeric field, even when there are no new issues. Set each new
  item's rank to the project-wide maximum plus one (1 when nothing is ranked). Stop on the first
  write failure. If a created issue fails to reach the project or receive its rank, name it for manual
  repair; a later round skips its marker rather than trying to repair it.
- Refuse with exit 1 if `METRONOME_CONTEXT` is empty. The file's contents are not needed.
  GitHub App access to Contents is read-only.
- Live-test follow-up (2026-12-01): when a body has the filed format (the immutable source link
  and final marker), intake reads the first paragraph as literal intent, undoing the generated
  escape and preserving inline HTML comments. Do not parse issue-body directives in this format:
  stripping a comment can turn ordinary prose into a directive. Ordinary authored bodies and
  PR links supplied separately by GitHub keep their existing interpretation. Double a literal
  leading backslash in a newly filed body so it survives the round trip.
- Review follow-up (2026-12-01): supersede the earlier continuation and block parsing rules. Require
  a single-line bullet starting at column 0 with `- ` or `* `, nonempty text and exactly one trailing
  marker. Recognise ATX headings indented up to three spaces; deeper subheadings still stay inside
  the Open section. Refuse the whole section and name each offending line if it contains any other
  HTML comment delimiter (including in code) or a setext heading. Setext headings do not start an Open
  section. Count IDs in refused sections for duplicate detection, but not markers in fences.
- Live-test correction (2026-12-01): carry unmatched HTML comment openers across non-fenced source
  lines, even outside Open sections. A line starting inside a comment cannot change the active section
  or contribute a bullet. Keep the per-section refusal rule and duplicate counting unchanged.
- Review follow-up (2026-12-01): the marker is the only duplicate check against existing issues;
  transfer, deletion or marker removal can cause a new filing. Match markers anywhere in issue
  bodies, including fenced code, as a conservative superset of matching outside fences. Edits
  above the marker cannot hide it from the duplicate scan. Do not backfill markers.

## Open (2026-12-01): follow-ups manager follow-up

- Should the manager repair Project membership or Rank for already-filed follow-ups?
- Should the two follow-up labels be configurable?
- Reviewers' notes remain a separate source, outside this command.

## Agent decision (2026-12-01): serving the brief to a run

- `GET /v1/runs/{id}/brief` returns the brief `next --json` prints, for execution and planning runs. The
  types and builders moved from the CLI to `internal/api` so the CLI and the server share one projection;
  the JSON is unchanged, including empty arrays, `pr: null` and the source notices.
- The server builds it from the run: the slice or item as `/v1/board` serves them, the run's claim-time
  history (`/history` or `/plan-history`) and the claim fields recorded on the run. `lease_until` is the
  run's current lease, so it moves after a heartbeat; right after a claim it equals the CLI's value.
- A run token may read its own run's brief and nothing more. Run grants, approval, dependency, slot and
  lease rules are unchanged; another run, the board and other reads stay 403, and a closed, expired or
  replaced token gets 401. The brief never contains the token or its hash.
- Ordinary credentials can read any run's brief, including a closed run's, as they can read the run and its
  history. This supersedes "no new endpoint is needed" in the 2026-11-27 slice-brief decision for this
  read only.
- The CLI still reads `/v1/board` and the history endpoints with the wrapper's credentials, so it keeps
  working against older servers and its error and partial-brief behaviour does not change.

## Open (2026-12-01): serving the brief follow-up

- Should `next`, `run` and `dispatch` switch to `GET /v1/runs/{id}/brief` once older servers are gone?
- Should a closed run's brief be refused to ordinary credentials too, or keep matching `/v1/runs/{id}`?

## Agent decision (2026-12-01): runner profiles

- `dispatch --profile FILE` loads strict version 1 JSON with a shared runner ID and one command and
  optional dispatcher settings per configured stage. Omit unused stages. As with instance configuration,
  add only optional fields compatibly within version 1; breaking changes require a new version.
  Profiles are exclusive with other dispatch options and command arguments, and are validated before
  claiming. The actor still comes from normal CLI resolution.
- Stages run independently: a failure limit or fatal claim error stops only that stage. Signals fan out
  to all stages using the existing drain, terminate and stop-retrying sequence. Stage output is prefixed
  with the stage; child output also keeps its run ID. After all stages stop, exit 0 for a clean shutdown
  or 1 for any failed stage. Invalid options or profiles exit 2.
- Following the maintainer's answer to F81 (2026-12-01), the profile's `release` stage uses the
  MET-52 release-claim contract (`dispatch --stage release`, dispatcher stage `release`). As with
  `serve` dispatchers, release is local only and cannot open PRs. A recorded `released` or `failed`
  report counts as success for the failure limit.
- Agent test follow-up (2026-12-01): Dispatch frames child stderr separately from runner diagnostics.
  An unterminated child line ends at process exit, including for remote submit and status commands.
- 2026-12-01, run R126: merged main's stdio MCP server (MET-56, PR #110) and merge asks (PR #111);
  profiles and stage contracts are unchanged, and `mcp` is not a profile stage.

## Open (2026-12-01): runner profile follow-up

- Should `serve` configuration accept runner profiles?
- Should profiles allow multiple dispatchers per stage or a profile-wide actor?

## Agent decision (2026-12-01): asking a person to merge

- Only Metronome raises a `merge` ask. It closes itself, never times out, and cannot be answered.
  The item's approver is responsible, falling back to its owner or the poll actor for ownerless items.
- Readiness requires the approved head and green checks, a mergeable, open, non-draft PR that GitHub
  reports as clean, unstable or having hooks, all sibling slices approved or merged, and a held Release
  slot at tiers 2 and higher. Behind and blocked PRs are not ready. Unknown mergeability alone leaves the ask alone.
- Reuse `flag_raised` and `flag_resolved` without changing the meaning of older events. Readiness on the
  slice view is derived from these flags; merge asks are not runner handoff history.
- 2026-12-01, run R123: merged main's release runs. Merge readiness still keys the Release-slot rule on the
  item's tier; with `claim_tiers: all`, a tier-1 item waiting for a Release slot is not ready (`awaiting_release`),
  and one holding the slot is. Sign-off (`verify`) asks stay answerable; merge asks still cannot be answered.

## Open (2026-12-01): merge asks

- Should the SPEC list `merge` separately or under `approve`?
- Should PRs at tier 2 or higher be handed over before a Release slot is available?
- Is a GitHub `BLOCKED` PR ever ready? Reporting `BLOCKED` instead of `BEHIND` and GHES
  `mergeStateStatus` support remain unverified.

## Agent decision (2026-12-01): live reviews and PR links for merge asks

- Readiness also requires the latest verdicts, filtered by slice approvers as for approvals, to
  contain no Request changes verdict and an approval on the current head. A review blocker keeps
  the ask from opening or closes it even when mergeability is unknown. Recorded approval is not withdrawn.
- The poller sends GitHub's PR URL, and the engine checks the URL against the tracked repo and number.
  The configured or default web base is the fallback. `api.<sub>.ghe.com` maps to `<sub>.ghe.com`.

## Open (2026-12-01): live reviews follow-up

- Should an earlier head's Request changes verdict keep blocking the ask if someone else approves
  the current head? It does until that verdict is dismissed or superseded.
- Should a later Request changes review or dismissal withdraw recorded approval as well as closing the ask?

## Agent decision (2026-12-01): local stdio MCP server

- `metronome mcp` serves one MCP client over stdio from the same binary, using the official Go SDK
  (`github.com/modelcontextprotocol/go-sdk` v1.9.0) rather than a hand-written JSON-RPC loop, so protocol
  negotiation and schema validation follow the specification. Hosted transports are not served.
- The tool surface is fixed and typed: `list_work`, `get_brief`, `next_work`, `renew`, `report`,
  `ask_human`, `submit_work`, `drop_work` and `propose_plan`. There are no approval, answer, merge,
  generic command or HTTP proxy tools. Tracker denials are returned as tool errors unchanged in meaning.
- The server, actor and credentials resolve exactly as for other commands (`--server`, `METRONOME_TOKEN`,
  the `login` cache, `METRONOME_CREDENTIALS=none` skipping the cache when no token is set). Stdout carries
  only protocol messages; diagnostics go to stderr, and both tool results and diagnostics have run tokens
  and the resolved credential removed.
- Read-only tools work without a runner. Claims need `--runner NAME` or `METRONOME_RUNNER`; the flag wins.
  Both `stage: execute` and `stage: plan` claims are supported.
- Lifecycle tools act only on runs the session claimed, and are refused locally for any other run. They
  use the run's token for HTTPS or loopback servers, as a `run` child does; renewal uses the wrapper's
  credentials every `--every` (default 5m), as `run` does. A submit, drop, ask, proposal or a closed run
  stops renewal. Disconnecting stops all renewal without dropping, reporting or replaying anything; the
  tracker's normal lease expiry releases the work.
- When a claim succeeds but its brief cannot be read, the error names the run and the session keeps
  holding it, so `get_brief` can recover it without another slot. The planning claim's brief error now
  names the run as the execution claim's already did.
- `propose_plan` only proposes; the item owner still approves. `submit_work` checks review replies against
  the run's history before submitting and leaves the run open when they are invalid.
- The global `--request-id` is refused for `mcp`; each mutating tool takes a `request_id` instead, so one
  key is never reused across calls.
- `my_inbox` from SPEC §10 is left out of this slice.
- A replayed `next_work` with the same `request_id` returns the same run, and the tracker issues a new run
  token. The session keeps the new token and the existing renewal, so later lifecycle calls keep working.
- 2026-12-01, run R106: kept R102's design and tool surface unchanged and tightened the tests. Lifecycle
  tests count heartbeat requests, so they show no heartbeat follows a submit, drop, ask, proposal or
  disconnect, and at most one follows the tracker closing a held run. A test has the server echo every
  credential it has seen in its errors and checks that tool results and stderr hold none of them. A
  subprocess test runs the real binary over its own stdin and stdout. No production fix was needed.
- 2026-12-01, run R118: `next_work` calls that share a `request_id` are serialized within a session across
  the claim, the brief read and the hold, so the session always keeps the run token the tracker issued
  last, even when the earlier call's brief read finishes later. Calls with different request IDs, or none,
  stay concurrent. Tool results redact JSON object keys as well as values, so a server cannot leak a
  credential through a key in `get_brief`'s pass-through JSON. Replays across separate sessions remain the
  caller's concern, as with the CLI.

## Open (2026-12-01): hosted MCP

- How should a hosted MCP transport authenticate callers and isolate requests between them?
- Should a session's held runs and leases survive a reconnect, and should anything be replayed after one?
- Should `my_inbox` be exposed, and with what scope?
- Should `mcp` default to a shorter renewal interval than `run`, given that agents may idle between calls?

## Open (2026-12-01): MCP context bundles

- Should `get_brief` become or sit beside SPEC §9's `get_bundle`?
- Who resolves context for a bundle?

## Agent decision (2026-12-02): branch PR discovery (I65.1)

Only validated branch discovery can record an already-merged PR on a submitted slice without a recorded PR.
Legacy branch lookup is unchanged. Discovery retries every poll without a limit, pages the REST listing,
and reads the selected PR with `gh pr view` to get the merger.

Updated after review (2026-12-02): GitHub's merge time must be strictly after the slice's latest submit
time, projected from the submit event's timestamp on replay. The poller compares the two clocks directly.
Earlier merges, including a PR merged by hand before submission, and merges without timing evidence are
reported as never recorded; a person decides. Matching the submitted head instead would require changes to
the submit API, CLI and event. If GitHub returns PRs for the exact branch but the head repository name does
not match, the poller reports the mismatch rather than retrying silently.

## Agent decision (2026-12-01): per-workstream plan gate (I69.1)

- This relaxes SPEC §2's human plan approval only for workstreams that opt in. The runtime setting is
  `always` (the default), `never`, or `human_from_tier` with a threshold from 1 through 3. Changing it
  uses workstream management permissions: owner or instance operator, never a run token. Old logs replay
  unchanged and show the default gate.
- For eligible run-backed proposals the tracker closes the newly raised approval ask and emits the existing
  approval event as `metronome`, with a `plan_auto_approved` marker recording the gate, tier, run and notice.
  Direct proposals and defaulted tiers require a person. An item question (`decide`, `answer` or `verify`)
  is unanswered if open, timed out or closed by the tracker. Any such question or earlier send-back
  requires human approval.
- The verify notice can be acknowledged or ignored and is closed on the first slice claim. Before that
  claim only the item owner can send back the plan. A new approval reuses slice IDs because none of the
  withdrawn slices were claimed. The original rule that a veto retakes a Plan slot even at the limit is
  superseded by the plan gate review decision below.
- Board history identifies automatic approvals by the `plan_approved`, verify notice and
  `plan_auto_approved` sequence, not the actor name. Ask resolutions record whether someone answered or
  the tracker closed the ask without an answer. On replay, unmarked closures are treated as park closures
  only when the item, actor, timestamp and standard park answer match a recorded park.

## Agent decision (2026-12-01): plan gate review fixes (I69.1)

- Only a proposal authenticated with its planning run's own token can be approved automatically.
  Tokenless proposals still go to the owner for approval, even when submitted through a run.
- A question answered by the proposer or any planning-run claimant for the item does not count as answered
  for automatic approval.
- Send-back closes open asks on withdrawn slices and excludes all their asks from the histories of future
  slices that reuse those IDs.
- Send-back retakes a Plan slot only if there is room. At the limit, the item moves to the front of Ready;
  its next planning claim still carries the send-back reason.
- The automatic approval and related ask events are attributed to Metronome without the proposer's auth.
  The proposal events retain their original auth for audit and idempotent retries.
- A release claim that supersedes a release-failure ask records it as closed without an answer.

## Agent decision (2026-12-01): plan gate after MET-69 merge (I69.1)

- The gate uses `plan_proposed` provenance: only `run` (verified with the planning run's own token) is
  eligible for automatic approval. `claimant`, `hand`, `backlog` and historical proposals without a source
  are never approved automatically. `ApprovePlan` keeps MET-69's human approval rules.
- With PR #124 merged, `metronome run --stage plan` sends the run token on HTTPS and loopback HTTP, so its
  proposals can qualify there. On non-loopback HTTP the proposal waits for a person.

## Open (2026-12-01): plan gate follow-up

- Publishers dedupe by item, slice and transition; a second `planning` transition after send-back may not
  reach GitHub or Azure DevOps boards.
- The plan gate cannot be set in the instance configuration file.
- Merge, execution and release gates are separate items.
- There is no hold window before an automatically approved plan's slices can be claimed.

## Agent decision (2026-12-02): React + MUI board at /ui-v2/ (I63.1)

- Use Vite with Node 24.13.0 pinned in `ui/.nvmrc`. Commit the generated bundle under
  `internal/api/ui-v2/` so Go can embed it without Node. The bundle has fixed asset names and Vite
  clears the output directory on each build. `ui/check-bundle.sh` checks for changes before and after
  a rebuild, including untracked files that Vite would otherwise erase.
- Serve `/ui-v2/` alongside the unchanged `/`. Register only the page, redirect, single-segment
  item route, and exact embedded asset paths, with no SPA catch-all. Record mux registrations for
  the auth table test; keep the anonymous data reads and bearer rules unchanged.
- MUI alone supplies interactive component behaviour, including tabs, dialog dismissal and focus trapping.
  Use React and the browser history API for state and URLs, without a second behaviour library.
  Poll the read-only board snapshot while the page is visible.
- Generate a fresh `crypto/rand` nonce per page response and add it only to `style-src`. Pass it through
  a meta element to Emotion's cache. Serve the page with `Cache-Control: no-store`.
- Use the same 24 properties as the original board. Load the hosted stylesheet after the bundle CSS.
  Read the computed colours through a CSSOM probe and normalise them to RGB, including named colours,
  before passing them to MUI. Rebuild the theme when the system colour scheme changes.
- Chromium checks wait for each mapped style after switching schemes. The body colour can settle before
  MUI's chip backgrounds do; test both directions without disabling those transitions.

| Properties | UI mapping |
| --- | --- |
| `--bg`, `--text`, `--font` | CssBaseline body background, foreground and font |
| `--surface`, `--surface-2` | Card and column Paper backgrounds |
| `--muted`, `--border`, `--focus` | Secondary text, outlined card border and button focus outline |
| `--accent`, `--accent-text` | Active Tab background and text; accent text also supplies primary colour |
| `--ok`, `--ok-bg`, `--warn`, `--warn-bg` | Positive and warning Chip text and background |
| `--danger`, `--danger-bg`, `--info`, `--info-bg` | Danger and information Chip text and background |
| `--radius-s`, `--radius-m`, `--radius-l` | Chip, Card and Dialog Paper radii |
| `--brand-ink`, `--brand-pendulum`, `--brand-logo-height` | Mark path fills and hosted logo height |

## Agent decision (2026-12-02): /ui-v2/ parity (I63.2)

- Build Needs attention and Mine from `/v1/board` and read recent history from `/v1/events`. Keep Me and
  favorites in `metronome.me` and `metronome.favorites` in local storage. The personal inbox remains proposed;
  the board does not call `/v1/inbox/{owner}`. CLI commands remain read-only previews.
- Read `/v1/whoami` before `/v1/board`. With board sign-in (I58.2), Mine uses the session actor: exact item
  owner or assigned runner. Otherwise Mine uses local-storage Me. A 401 or the `session_expires` timer shows
  sign-in required; polling resumes after browser sign-in. Tier override stays in the CLI.
- Accept both `?item=` and `/ui-v2/items/<id>` for item details. With no selected workstream, All, Favorites
  and Mine show the overview; Needs attention and Recent activity cover every workstream in view, as on `/`.
- Match `/` for connection status, lease countdowns on open runs and relative last-activity times.
- Browser tests require each allowed `(path, status)` error exactly once and reject all others.
  The legacy merge-handoff test now sets a wide viewport and focuses Me before typing; the original board
  is unchanged.

## Agent decision (2026-12-02): React board at / (I63.3)

- Replace the original board with the React + MUI board at `/` and `/items/<id>`. Remove the original
  HTML, CSS and JavaScript, and embed the regenerated bundle from `internal/api/board/`. Keep the
  per-response style nonce, branding routes and 24-property theme contract.
- Use 301 redirects (F95(d)) from `/ui-v2`, `/ui-v2/` and `/ui-v2/items/<id>`, preserving the query.
  Redirect `/?item=<id>` only for a single-segment ID, dropping `item` and preserving the other
  query parameters in order. Do not redirect old `/ui-v2/assets/` paths.
- Adjust only the always-public GET/HEAD set (F97): add single-segment item pages and exact bundled
  asset paths, keep the redirect sources, and drop the old asset paths. Tier 2 rests on the
  route-derived auth table; follow the approver if it computes tier 3.
- Port the owner-handoff browser test and use `TestBoardPage*` for all board browser tests so the
  existing CI filter runs them without a workflow change.

## Open (2026-12-02): Browser CI filter cleanup

- Drop the obsolete `TestUIV2` alternative from the CI browser test filter in a change that can edit `.github/`.

## Agent decision (2026-12-02): dispatch-branch-token flake (I73.1)

- The test's immediate `context.Canceled` wait raced the second failed completion, so it could take either
  a failed drain (exit 1) or a clean drain (exit 0). Keep the documented drain exit codes and production
  code unchanged. The test waits for dispatch to cancel the backoff and asserts the `--max-failures 2` stop.

## Decided by the maintainer (2026-12-02): per-workstream Ready refill threshold (I75.1)

- For a workstream Ready limit of 10 or less, use `limits.ready_refill_below` (default 6). Above 10,
  ignore that setting and use 60% of the workstream's Ready limit, rounded down to a minimum of 1.
- Sync and intake refill only below that threshold and only up to the Ready limit. A workstream
  at or above its Ready limit does not refill. Intake counts Ready after shelving and reports the
  same threshold in wait notes. No new setting, event or API field is needed.
- Compute the scaled threshold with integer quotient and remainder to avoid overflow at large limits.

## Agent decision (2026-12-02): none release policy and release_wait (I66.1)

- Keep `2_and_3` as the default and `all` as the opt-in for every tier. With `none`, every tier finishes
  on its last merge without Release capacity, a release run or sign-off. Final approval fixes the path:
  items already in or waiting for Release keep that path, and items approved under `none` still finish
  at merge if the policy switches to `2_and_3`.
- Base merge completion and merge readiness on the item's recorded status, not its tier or live policy.
  Awaiting Release still blocks merge readiness. An early merge while executing now records `frees_review`
  even at tiers 2 and 3; the approval already cleared that slice's hold, so Review accounting is unchanged.
- On `/v1/board`, only fully merged items holding a Release slot get `release_wait`. Prefer the open run,
  then the open sign-off ask, then `No release runner is dispatching for this workstream`. The fallback
  does not inspect dispatcher configuration. Failure and unrelated asks do not replace it.
- Release settings follow the 2026-12-02 decision "workstream settings use management permissions"
  (PR #147): a workstream owner or instance operator can change them, but a run token cannot.
  `serve --config` applies the file's release policy at startup through the in-process instance-config marker.
  Validate `workstream_release_set` on replay as well as on write.
- Switching to `none` leaves items awaiting a slot in the queue and lets open release runs report and raise
  sign-off as before.

## Open (2026-12-02): release policy role gating and richer release_wait (I66.1 review)

PR #143 raised three questions. PR #147 answered the first:

- Answered: Workstream owners and instance operators can set the release policy. `serve --config`
  uses the in-process instance-config marker, not a seed path or an owner requirement for its actor.
- Should `release_wait` name configured release dispatchers (stored or from `serve --config`) and
  blocking failure or item asks before falling back to the unclaimed text?
- Should items in `awaiting_release` without a Release slot get a line explaining that they are waiting
  for a slot?

The remaining questions would change I66.1's board acceptance criterion (12). Amend that criterion
before changing the board behavior, or specify the new contracts in a follow-up slice.

**2026-12-02, I66.1 rework:** CI tests the PR merged with `main`. Since PR #147 restricts release
settings to owners and operators, these tests now set the policy as an operator. PR #147 supersedes
criterion 11's requirement to keep `SetReleaseSettings` on `e.execute` and out of `managementWorkstream`;
the valid run-token refusal still applies.

## Agent decision (2026-12-02): nightly seeded monkey test (I25.1)

- F106, F108, F112 and F117 are final. This slice uses an opt-in seeded schedule with trusted input witnesses and
  a periodic interaction probe, reconciles armed and delivered faults against Chromium's completed requests,
  and verifies both replay signatures and shutdown draining. The lossless CDP transport and raw observer are
  monkey-only for now; PR browser CI keeps the existing filter and transport.
- A restart means service recovery in one test server: swap to a new engine and service over the same event
  store, and require the first completed post-swap board request to return 200 before checking the renamed card.
  Persist the rename through an unserved engine, so even an overrun of the bounded 503 window cannot expose
  the renamed card from the old service. Intake and replay do not hold the request routing lock.
- In a Chromium 158 run, the shutdown sentinel happened to arrive before its evaluate response. HTTP error logs carried
  `networkRequestId` without a separate app `console.error`. An explicit fetch abort reported `canceled=true` and
  `net::ERR_ABORTED`; a reload with a deliberately held response did not emit a terminal event for that old request.
  Scheduled document changes wait for outstanding API requests first; the oracle still treats any missing terminal
  event as a finding.
- Merged main (dialog fit #145, I73.1 #148) without changing the monkey test design.
- Updated after review (2026-12-02): Clear inputs with the `selectAll` editing command and a trusted Backspace,
  not platform modifiers. Identify the first post-swap board request by the serving handler's ticket sequence,
  not Chromium's `wallTime`. Wait for the shutdown sentinel and evaluate response in either order. Include seed
  and action overrides in the replay command only for `TestMonkeyBoard`.

## Open (2026-12-02): Schedule and file monkey findings

- Add the nightly workflow in a slice allowed to edit `.github/`. Issue filing from actionable findings is also
  follow-up work.
