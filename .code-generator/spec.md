# Code request cg-c359fb00 — spec

Derived from the reviewed spec of request `cg-1e148ae9` (branch `code-generator/cg-1e148ae9`). The requester
approved its cause analysis, its off-by-default switch, and leaving late approval recording
(`internal/github/poll.go:639`) unchanged. This request applies two requester changes (CHANGE 1: where the cover
time comes from, AS1; CHANGE 2: Security Impact lines, AS5 and A7) and builds it.

## Ask

Open one draft PR on `playlist-tech/metronome` off `main` (`fc5145a` or later) with `AB#1604240` in the body.

A required AI reviewer posted an approving summary as a PR conversation comment on a PR head and, 4 seconds
later, an APPROVED review landed on that head. The comment came from a bot login (`<name>[bot]`) and the
review from a different, user-type login that is NOT in `required_ai_reviewers` but that Metronome counts as an
approver (it recorded it in `pr_approvals_recorded`). Metronome counted the summary toward the quiet-period
review trigger, recorded `review_rework_requested` (trigger `comments`), and started a rework run. The approval
was recorded only later.

Outcome: an AI reviewer's approving summary on an approved head does not start a rework run; a summary that
asks for changes, a review thread, and a `/metronome fix` command still do. Generic: no bot text markers, no
assumption that comment and review share a login. Behaviour change behind the switch
`review.approval_covers_bot_summaries`, off by default; with it off, behaviour, recorded events and replay are
identical. No workstream setting is changed.

Requester changes in this request:
- CHANGE 1: the cover time comes from the newest APPROVED latest verdict at the head by any login Metronome
  counts as an approval — a counted approver OR a `required_ai_reviewers` login — guarded by no latest verdict at
  the head being CHANGES_REQUESTED. New test: approving login is a counted approver not in
  `required_ai_reviewers`, summary comment from a trusted bot. The AS2 never-covered list stays as it was.
- CHANGE 2: PR body Security Impact uses `- [ ] No security impact` and
  `- [ ] The security impact is documented below` (as merged PR #494 does), exactly one ticked and explained,
  under a heading exactly `## Security Impact`.

No questions were asked; no answers.

## Cause (confirmed by reading `fc5145a`)

1. `internal/github/comments.go:855-880` (`collectReviewEntries` -> `addComment`): every conversation comment
   that passes `Counted` (`comments.go:386`; bot authors count when their login is in `trusted_bots`,
   `comments.go:395-396`) and has text calls `scope.consider(..., quiet=true)`, which increments the quiet
   count once the comment is newer than the anchor (`comments.go:662-666`). The only approval skip is for
   APPROVED review *bodies* when `sl.Status == flow.SliceApproved` (`comments.go:886-889`). Conversation
   comments get no skip, whatever reviews exist on the head.
2. The anchor from `reviewTriggerFloor` (`comments.go:578-603`) includes `sl.PR.ApprovedAt`, set only by the
   full-approval event `EvPRApproved` (`internal/flow/events.go:1622`). An approval while GitHub's review
   decision is still `REVIEW_REQUIRED` is recorded only as partial approvals (`partialApprovals`,
   `internal/github/reconcile.go:546`; `Engine.PRApprovalsRecorded`, `internal/flow/review_decision.go:22`, event
   `pr_approvals_recorded`), which never moves the anchor.
3. In the poll round where the quiet-period verdict fires, partial approvals are not recorded
   (`internal/github/poll.go:639` records `decision.Approvals` only when `decision.Verdict == nil`). A symptom of
   (1); left unchanged (Out of scope).

The fix reads the current head's approvals directly from the GitHub snapshot (`Snapshot.Reviews`,
`internal/github/snapshot.go:79`; type `Review` at line 44), so it does not depend on when Metronome records the approval.

## Assumptions

- AS1 (revised, CHANGE 1): the cover time is the `SubmittedAt` of the newest review that is an APPROVED latest
  verdict at the head (`State == ReviewApproved`, `CommitSHA == snap.HeadSHA`) by a login Metronome counts as an
  approval, i.e. either:
  (i) a **counted approver**: a review in `latestVerdicts(snap.Reviews, sl.Approvers)`
  (`internal/github/reconcile.go:503`) for which `eligibleApproval(sl, r, policy.review.CanApprove, policy)`
  (`reconcile.go:526`) returns `allowed` — the same predicate `partialApprovals` (`reconcile.go:546-557`) uses to
  build the `pr_approvals_recorded` list. The builder factors that predicate into one helper used by both
  `partialApprovals` and the cover, so they cannot drift; or
  (ii) a `required_ai_reviewers` login: a review in `latestVerdicts(snap.Reviews, nil)` whose author, compared with
  `flow.NormalizeBotLogin`, is in `settings.RequiredAIReviewers` (`nil` so `sl.Approvers` never hides the AI
  reviewer; `ReviewSettings.CanApprove`, `internal/flow/review.go:298`, excludes these logins, so (i) alone never
  matches them).
  Guard: no review in `latestVerdicts(snap.Reviews, nil)` with `CommitSHA == snap.HeadSHA` is
  `ReviewChangesRequested`; otherwise there is no cover time.
  The `approvalPolicy` (`reconcile.go:484`) for (i) is built the way the existing call sites build it
  (`internal/github/poll.go:653-658`, `internal/github/human_review.go:98-99,132-135`: item, merge settings,
  review settings, `canWrite`); at poll call sites that lack one, it comes from `res.items[sl.ItemID]` and
  `res.mergeSettings[sl.Workstream]` (`internal/github/poll.go:140`). `requiredReviewReady` is computed exactly as
  the call site computes it for `partialApprovals` (`HumanReviewReadiness(...).Readiness == ReadinessReady`), never
  forced: a delegate approval that Metronome would not record while the required AI review is unsatisfied gives
  no cover time. The `sl.AutoMergeVeto` rule inside `eligibleApproval` stays in force.
  At call sites with no `partialApprovals` to copy readiness from (`internal/github/review_triage.go:160`,
  `internal/github/auto_merge_approval.go:67`, `internal/github/poll_auto_merge.go:278`), readiness is computed with
  `HumanReviewReadiness` when the inputs are at hand, else treated as not ready (delegate approvals give no cover).
  Review author types are filled in with `enrichReviewAuthors` (`internal/github/human_review.go`) before the cover
  time is computed, so the cover sees the same `AuthorPerson`/`AuthorBot` as `partialApprovals`. Slice status alone never supplies a cover time. Approvals are not tied to the comment's login.
- AS2 (unchanged): with the switch on and a cover time present, these are "covered" (no text matching):
  (a) a conversation comment (`activity.Conversation`) by a bot author (`Author.Bot` or `[bot]` suffix; the only
  bot comments `Counted` accepts are `trusted_bots`) or by a `required_ai_reviewers` login of any account type,
  with `CreatedAt` at or before the cover time;
  (b) a `ReviewApproved` review body at the head (`ReviewBody.CommitSHA == snap.HeadSHA`) whose author is in
  `required_ai_reviewers` or is a counted approver at the head (AS1 (i)), on any slice status. Today every
  non-command APPROVED body is skipped only on an `approved` slice (`internal/github/comments.go:886-889`); an
  approval's own body is part of that approval, so a counted approver's approving body would otherwise re-create
  the incident on an `in_review` slice.
  Never covered: a body that is a fix command (`commandBody(..., settings.Command)` matched), comments after the
  cover time, conversation comments by people not in `required_ai_reviewers`, thread comments, CHANGES_REQUESTED or COMMENTED
  review bodies.
  Consequence (follows from not pairing logins): any trusted bot's conversation comment at or before the cover
  time is covered, including another trusted bot's. `docs/configuration.md` and `docs/runners.md` state this.
- AS3: covered comments are excluded where they are collected, like the existing APPROVED-body skip: they do not
  count toward the quiet trigger and are not review entries. One helper decides coverage and is used in
  `collectReviewEntries` (`comments.go:806`, reached from `reviewTrigger` at line 616/670 with the cover time in
  `reviewEntryScope`, line 798) and in `assessFeedback`'s conversation eligibility
  (`internal/github/review_triage.go:27-82`), so post-approval triage's pending feedback and `LatestAt` ignore
  covered summaries too. `internal/github/live_reviews.go:32` also calls `collectReviewEntries`; it passes no
  cover time and stays unchanged. The cover time is computed only when the switch is on.
- AS4: switch name `review.approval_covers_bot_summaries`, bool, default `false`. Workstream JSON key
  `approval_covers_bot_summaries` in `review`, CLI `workstream set NAME --approval-covers-bot-summaries on|off`
  following `--changes-requested`. On `flow.ReviewSettings` the field uses `omitempty` so serialized settings and
  events are byte-identical when off.
- AS5 (revised, CHANGE 2): the PR body has a heading line exactly `## Security Impact` (no suffix), followed by
  exactly these two lines, the first ticked, then one explanation paragraph:
  `- [x] No security impact`
  `- [ ] The security impact is documented below`
  Explanation: it only narrows which already-trusted bot comments start a rework run; trust, permissions,
  approvals and credentials are unchanged. The ask says "Tick exactly one and explain it"; the two lines it quotes
  are the unticked template, as in PR #494. Any "the user confirms at review" line goes under the heading, not in
  it. Source: merged PR #494's body uses these two lines; the repository has no PR template.
- AS6: no CODEOWNERS file in the repository; the PR requests no reviewers. Code owners review and the user merges.
- AS7: no workstream's settings are changed; enabling the switch stays with the user.
- AS8: request `cg-01c283c1` (mostly `internal/flow`) may run concurrently. This change touches
  `internal/flow/review.go` and `internal/flow/settings.go` only for the new field; on a merge conflict the builder
  reports it rather than resolving it by guessing.
- AS9: the repository is public (AGENTS.md "Keep it generic"). Code, tests, docs, commit messages and the PR body
  describe the triggering case only in general terms: no private repository, organisation or bot login names;
  tests use neutral logins (`reviewer-bot[bot]`, `reviewer`, `approver-bot`, `rev`) and `acme/app`.

## Repository: playlist-tech/metronome

Default branch `main` (`fc5145a`). Go (`go.mod`), CI on GitHub Actions (`.github/workflows/ci.yml`: gofmt,
`go vet ./...`, `go test -race ./...` on ubuntu/macos, plus windows, postgres, helm and browser jobs). Local
checks per `CONTRIBUTING.md` "Before you push".

Change:
- `internal/flow/review.go`: add `ApprovalCoversBotSummaries bool \`json:"approval_covers_bot_summaries,omitempty"\``
  to `ReviewSettings` (line 274) and `*bool` to `PartialReviewSettings` (line 324), overlay in the partial apply;
  default false in `DefaultReviewSettings` (line 290).
- `internal/flow/settings.go`: add `scalarSetting("review.approval_covers_bot_summaries", ...)` to `reviewFields`
  (line 166).
- `internal/instance/config.go`: add `approval_covers_bot_summaries` to `reviewWire` (line 197) and map it.
- `internal/cli/cli.go`: add `--approval-covers-bot-summaries on|off` next to `--changes-requested` (lines 109,
  2483, 2624) and show it where review settings are printed if `changes_requested` is shown there.
- `internal/github/reconcile.go`: factor the counted-approval predicate out of `partialApprovals` (AS1 (i)); add the
  cover-time helper (AS1).
- `internal/github/comments.go`, `internal/github/review_triage.go`, `internal/github/human_review.go`, and the
  `assessFeedback` call sites (`internal/github/poll.go:989`, `internal/github/review_triage.go:160`,
  `internal/github/auto_merge_approval.go:67`, `internal/github/poll_auto_merge.go:278`): pass what the cover
  needs (approval policy or precomputed cover time), add the cover time to `reviewEntryScope` (line 798), and skip
  covered comments (AS2, AS3) in `collectReviewEntries` and in `assessFeedback` only when
  `settings.ApprovalCoversBotSummaries` is true. With the switch off, no code path changes.
- `docs/configuration.md`: name and describe `approval_covers_bot_summaries` in the `review` bullet (line 519)
  and in the example at line 41 only if every review key is listed there.
- `docs/runners.md`: add `review.approval_covers_bot_summaries` to the `sources` settings list (line 28), and one
  sentence in "What counts as trusted feedback, and when it is picked up" (line 789).
- `SPEC.md`: one sentence in section 2.5 Review (line 105) describing the switch.
- Tests (new file `internal/github/approved_summary_poll_test.go`), using the existing `commandPoll` harness
  (`internal/github/review_commands_poll_test.go:21`, `newCommandPollWithReviewDefaults` line 54, `poll` line 82).

Depends on: nothing.

## Order

Single repository; no ordering.

## Requirements

- R1 (playlist-tech/metronome): new review setting `review.approval_covers_bot_summaries`, bool, default off,
  settable per workstream (JSON, CLI) and inherited from `workstream_defaults`, documented in
  `docs/configuration.md` and `docs/runners.md`.
- R2 (playlist-tech/metronome): with the switch on, when the current head has a cover time (AS1: newest APPROVED
  latest verdict at the head by a counted approver or a `required_ai_reviewers` login, and no CHANGES_REQUESTED
  latest verdict at the head), a trusted bot's conversation comment posted at or before the cover time (any login)
  and a non-command APPROVED body at the head by a `required_ai_reviewers` login or counted approver do not count toward the quiet-period trigger and
  start no `review-rework` and no post-approval triage, on an in-review or approved slice.
- R3 (playlist-tech/metronome): with the switch on, a CHANGES_REQUESTED review at the head, a bot summary with no
  qualifying approval (or posted after it), an unresolved review thread, and a `/metronome fix` command still
  start rework exactly as today.
- R4 (playlist-tech/metronome): with the switch off (default), behaviour, recorded events, serialized settings and
  replay are identical to `main`. The only visible addition is the new field's `built_in` entry in the settings
  `sources` view (`docs/runners.md:25-29`); tests that compare the full sources map are updated for it.
  `partialApprovals` records the same approvals as before the refactor.
- R5 (playlist-tech/metronome): one draft PR off `main` with `AB#1604240`, the `## Security Impact` section (AS5),
  Decisions and Open questions headings (AGENTS.md), no Slack links, diff under 1000 lines measured before the
  first push, left in draft.

## Acceptance checks

- A1 (R2, playlist-tech/metronome, level 1): `go test -count=1 -run 'TestPollApprovedSummary' ./internal/github`
  — subtest, switch on, slice `in_review`, review decision `REVIEW_REQUIRED`: trusted bot `reviewer-bot[bot]`
  posts a non-empty conversation summary at T; user-type login `reviewer` (in `required_ai_reviewers`) submits an
  APPROVED review at the head at T+4s with a NON-EMPTY body; clock past T+quiet; `poll` records no `review-rework`
  and the slice stays in review. Expected: PASS.
- A2 (R2, playlist-tech/metronome, level 1): same command — subtest (CHANGE 1), switch on, slice `in_review`,
  review decision `REVIEW_REQUIRED`: trusted bot `reviewer-bot[bot]` posts a non-empty conversation summary at T;
  a user-type login that is NOT in `required_ai_reviewers` and that Metronome counts as an approver (the subtest
  asserts the same poll fixture, without the summary, records it in `pr_approvals_recorded`) submits an APPROVED
  review at the head at T+4s with a NON-EMPTY body (AS2 (b)); clock past T+quiet; `poll` records no `review-rework`. Paired control with the switch
  off and the same fixture records `review-rework` with trigger `comments`. Expected: PASS.
- A3 (R2, playlist-tech/metronome, level 1): same command — subtest, switch on, slice `approved` (via the
  harness's approve path) with the bot summary posted AFTER `sl.PR.ApprovedAt` and before an APPROVED review at
  the head by a `required_ai_reviewers` login; clock past quiet: no triage `review-rework`. Paired control with the
  switch off and the same fixture DOES record the triage `review-rework`. Expected: PASS.
- A4 (R3, playlist-tech/metronome, level 1): same command — subtests with the switch on each still start rework:
  (a) CHANGES_REQUESTED review at head from `rev` (the harness slice's approver,
  `review_commands_poll_test.go:70`) records `changes-requested`; (b) bot summary with no approval at head;
  (c) bot summary posted after the approval; (d) unresolved thread opened by the bot; (e) `/metronome fix`
  conversation command (trigger `command`), each records `review-rework`; (f) a person (`rev`) approves after the
  AI approval and the cover still applies (no rework, A1 fixture); (g) the A1 case with the summary posted by the
  user-type `reviewer` login instead of the bot starts no rework; (h) documented edge: a second trusted bot's
  earlier conversation summary is covered unless that bot submits a CHANGES_REQUESTED review, which does start
  rework; (i) a workstream with `required_ai_reviewers` set whose required AI review is not ready: an approval
  that `eligibleApproval` allows only as a `delegate` (so `partialApprovals` does not record it) gives no cover
  time, and a trusted bot's earlier summary still records `review-rework` (trigger `comments`). Expected: PASS.
- A5 (R4, playlist-tech/metronome, level 1): same command — subtest with the switch off and the A1 fixture
  records `review-rework` with trigger `comments`, identical to `main`; plus
  `go test -count=1 -run 'Replay|Golden|Legacy' ./internal/flow` and
  `go test -count=1 ./internal/flow ./internal/api ./internal/github ./internal/instance ./internal/cli`.
  Expected: PASS, no golden files changed (`git diff --stat origin/main -- internal/flow/testdata` empty); existing
  `partialApprovals` tests pass unchanged.
- A6 (R1, playlist-tech/metronome, level 1): a settings test in `internal/flow` or `internal/instance` shows the
  default is false, a workstream JSON `"approval_covers_bot_summaries": true` round-trips, and JSON of default
  `ReviewSettings` has no `approval_covers_bot_summaries` key; `grep -n approval_covers_bot_summaries
  docs/configuration.md docs/runners.md` finds both entries. Expected: PASS / non-empty grep for each file.
- A7 (R5, playlist-tech/metronome, level 1): the PR body (read back with `pull_request_read` method `get`)
  contains `AB#1604240`; a line exactly `## Security Impact`; directly under it exactly the two lines
  `- [x] No security impact` and `- [ ] The security impact is documented below` (exactly one ticked), followed by
  the AS5 explanation; neither `This change has security impact` nor `This change has no security impact`
  appears; `Decisions` and `Open questions` headings exist; no `slack.com` link; no private repository or
  organisation name (AS9); PR `draft` is true; and
  `git diff --numstat origin/main...HEAD` summed added+deleted is under 1000 before the first push.
  Expected: true for every condition.
- A8 (R1-R4, playlist-tech/metronome, level 2): `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...`
  (CI `test` job), and GitHub Actions `ci` green on the PR. Expected: PASS.

## Out of scope

- Changing when partial approvals are recorded (`internal/github/poll.go:639`) or making `pr_approvals_recorded`
  move the trigger anchor.
- Bot-specific text markers, login pairing between comment and review.
- Changing any workstream's settings; enabling the switch anywhere.
- Converting the PR out of draft, re-applying draft state, or merging it.
