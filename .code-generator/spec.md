# Code request cg-1e148ae9 — spec

Status: needs-human. Spec review rounds are exhausted (3 of 3, last verdict CHANGES_REQUESTED). The round 3
findings are folded in below but have not been reviewed.

## Ask

Open one draft PR on `playlist-tech/metronome` off `main` (`fc5145a` or later) with `AB#1604240` in the body.

A required AI reviewer posted an approving summary as a PR conversation comment on a PR head and, 4 seconds
later, approved that head with an APPROVED review. The comment came from a bot login (`<name>[bot]`) and the
review from a different, user-type login. Metronome counted the summary toward the quiet-period review
trigger, recorded `review_rework_requested` (trigger `comments`), and started a rework run that pushed
nothing, replied only to the summary, and reset the slice's review hold (it would also have cancelled an
auto-merge hold). The approval was recorded later (`pr_approvals_recorded`).

Outcome: an AI reviewer's approving summary on an approved head does not start a rework run; a summary that
asks for changes, a review thread, and a `/metronome fix` command still do. Generic: no bot text markers, no
assumption that comment and review share a login. Behaviour change behind a switch that is off by default;
with it off, behaviour, recorded events and replay are identical.

No answers were given (no questions were asked).

## Cause (confirmed by reading `fc5145a`)

1. `internal/github/comments.go:855-880` (`collectReviewEntries` -> `addComment`): every conversation comment
   that passes `Counted` (`comments.go:386`; bot authors count when their login is in `trusted_bots`,
   `comments.go:395-396`) and has text calls `scope.consider(..., quiet=true)`, which increments the quiet
   count once the comment is newer than the anchor (`comments.go:662-666`). The only approval skip is for
   APPROVED review *bodies* when `sl.Status == flow.SliceApproved` (`comments.go:886-889`). Conversation
   comments get no skip, whatever reviews exist on the head.
2. The anchor from `reviewTriggerFloor` (`comments.go:578-603`) includes `sl.PR.ApprovedAt`, but `ApprovedAt`
   is only set by the full-approval event `EvPRApproved` (`internal/flow/events.go:1622`). A required AI
   reviewer's approval while GitHub's review decision is still `REVIEW_REQUIRED` is recorded only as partial
   approvals (`partialApprovals`, `internal/github/reconcile.go:546`; `Engine.PRApprovalsRecorded`,
   `internal/flow/review_decision.go:22`, event `pr_approvals_recorded`), which never moves the anchor. So
   recording the approval earlier would not have prevented the trigger.
3. In the poll round where the quiet-period verdict fires, partial approvals are not recorded:
   `internal/github/poll.go:639` records `decision.Approvals` only when `decision.Verdict == nil`. That is why
   `pr_approvals_recorded` landed only after the rework (22:50). This is a symptom of (1), not its cause; it is
   left unchanged (see Out of scope).

Conclusion: the root cause is (1) — an approving summary counts as feedback. The fix reads the current head's
approval directly from the GitHub snapshot (`Snapshot.Reviews`, `internal/github/snapshot.go:44`), so it does
not depend on when Metronome records the approval.

## Assumptions

- AS1: the "qualifying head approval" is the newest AI approval: among `latestVerdicts(snap.Reviews, nil)`, the newest review
  (`internal/github/reconcile.go:503`; `nil` so `sl.Approvers` never hides the AI reviewer) with
  `State == ReviewApproved`, `CommitSHA == snap.HeadSHA`, and an author in `required_ai_reviewers` (compared with
  `flow.NormalizeBotLogin`), provided no latest verdict at the head is `ReviewChangesRequested`. Its `SubmittedAt`
  is the cover time. Slice status alone never supplies a cover time: an `approved` slice with no AI approval at
  the head covers nothing. Approvals are not tied to the comment's login.
- AS2: with the switch on and a cover time present, these are "covered" (no text matching):
  (a) a conversation comment (`activity.Conversation`) by a bot author (`Author.Bot` or `[bot]` suffix; the only
  bot comments `Counted` accepts are `trusted_bots`) or by a `required_ai_reviewers` login of any account type,
  with `CreatedAt` at or before the cover time;
  (b) an `ReviewApproved` review body at the head (`ReviewBody.CommitSHA == snap.HeadSHA`) whose author is in
  `required_ai_reviewers`, on any slice status. Today such a body is skipped only on an `approved` slice
  (`internal/github/comments.go:886-889`); on an in-review slice a user-type AI reviewer login passes `Counted`
  under trust `auto` on a private repository (`comments.go:404-407`) and its non-empty body counts.
  Never covered: a body that is a fix command (`commandBody(..., settings.Command)` matched), comments after the
  cover time, comments by people not in `required_ai_reviewers`, thread comments, CHANGES_REQUESTED or COMMENTED review bodies.
  Consequence (follows from not pairing logins): any trusted bot's conversation comment at or before the AI
  approval is covered, including another trusted bot's. `docs/configuration.md` and `docs/runners.md` state this.
- AS3: covered comments are excluded where they are collected, like the existing APPROVED-body skip: they do not
  count toward the quiet trigger and are not review entries. One helper decides coverage and is used in
  `collectReviewEntries` (`comments.go:806`, called from `reviewTrigger` at line 670 with the cover time in
  `reviewEntryScope`) and in `assessFeedback`'s conversation eligibility (`internal/github/review_triage.go:42-82`),
  so post-approval triage's pending feedback and `LatestAt` ignore covered summaries too.
  `internal/github/live_reviews.go:32` also calls `collectReviewEntries`; it passes no cover time and stays
  unchanged by intent (nothing is skipped there).
- AS4: switch name `review.approval_covers_bot_summaries`, bool, default `false`. Workstream JSON key
  `approval_covers_bot_summaries` in `review`, CLI `workstream set NAME --approval-covers-bot-summaries on|off`
  following `--changes-requested`. On `flow.ReviewSettings` the field uses `omitempty` so serialized settings and
  events are byte-identical when off.
- AS5: no PR template or `Security Impact` text exists in the repository (searched: no
  `pull_request_template*`, no "Security Impact" string). The PR body uses exactly these two lines under a heading
  exactly `## Security Impact`, ticking the second with an explanation:
  `- [ ] This change has security impact`
  `- [x] This change has no security impact` — it only narrows which already-trusted bot comments start rework;
  trust, permissions and approvals are unchanged.
- AS6: no CODEOWNERS file exists in the repository; the PR requests no reviewers itself. Code owners review on
  GitHub and the user merges.
- AS7: no workstream's settings are changed; enabling the switch stays with the user.

## Repository: playlist-tech/metronome

Default branch `main`. Go (`go.mod`), CI on GitHub Actions (`.github/workflows/ci.yml`: gofmt, `go vet ./...`,
`go test -race ./...` on ubuntu/macos, plus windows, postgres, helm and browser jobs). Local checks per
`CONTRIBUTING.md` "Before you push".

Change:
- `internal/flow/review.go`: add `ApprovalCoversBotSummaries bool \`json:"approval_covers_bot_summaries,omitempty"\``
  to `ReviewSettings` (line 274) and `*bool` to `PartialReviewSettings` (line 324), overlay in the partial apply
  (near line 423); default false in `DefaultReviewSettings` (line 290).
- `internal/flow/settings.go`: add `scalarSetting("review.approval_covers_bot_summaries", ...)` to `reviewFields`
  (line 166).
- `internal/instance/config.go`: add `approval_covers_bot_summaries` to `reviewWire` (line 197) and map it.
- `internal/cli/cli.go`: add `--approval-covers-bot-summaries on|off` next to `--changes-requested` (lines 109,
  2483, 2624) and show it where review settings are printed if `changes_requested` is shown there.
- `internal/github/comments.go` and `internal/github/review_triage.go`: compute the cover time (AS1) from the
  snapshot in `reviewTrigger` (line 616) and `assessFeedback` (`review_triage.go:27`), add it to
  `reviewEntryScope` (line 798), and skip covered comments (AS2, AS3) in `collectReviewEntries` and in
  `assessFeedback` only when `settings.ApprovalCoversBotSummaries` is true. With the switch off, no code path
  changes.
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
  `docs/configuration.md`.
- R2 (playlist-tech/metronome): with the switch on, when the current head has an APPROVED review from a
  `required_ai_reviewers` login and no CHANGES_REQUESTED latest verdict, a trusted bot's conversation comment
  posted at or before that approval (any login) and that approval's own non-command body do not count toward the
  quiet-period trigger and start no `review-rework` and no post-approval triage, on an in-review or approved slice.
- R3 (playlist-tech/metronome): with the switch on, a CHANGES_REQUESTED review at the head, a bot summary with no
  qualifying approval (or posted after it), an unresolved review thread, and a `/metronome fix` command still
  start rework exactly as today.
- R4 (playlist-tech/metronome): with the switch off (default), behaviour, recorded events, serialized settings and
  replay are identical to `main`. The only visible addition is the new field's `built_in` entry in the settings
  `sources` view (`docs/runners.md:25-29`); tests that compare the full sources map are updated for it.
- R5 (playlist-tech/metronome): one draft PR off `main` with `AB#1604240`, the two `## Security Impact` lines (AS5),
  Decisions and Open questions headings (AGENTS.md), no Slack links, diff under 1000 lines measured before the
  first push, left in draft.

## Acceptance checks

- A1 (R2, playlist-tech/metronome, level 1): `go test -count=1 -run 'TestPollApprovedSummary' ./internal/github`
  — subtest, switch on, slice `in_review`, review decision `REVIEW_REQUIRED`: trusted bot `reviewer-bot[bot]`
  posts a non-empty conversation summary at T; user-type login `reviewer` (in `required_ai_reviewers`) submits an
  APPROVED review at the head at T+4s with a NON-EMPTY body; clock past T+quiet; `poll` records no `review-rework`
  and the slice stays in review. Expected: PASS.
- A2 (R2, playlist-tech/metronome, level 1): same command — subtest, switch on, slice `approved` (via the
  harness's approve path) with the bot summary posted AFTER `sl.PR.ApprovedAt` and before the AI reviewer's
  APPROVED review at the head; clock past quiet: no triage `review-rework`. Paired control with the switch off and
  the same fixture DOES record the triage `review-rework`, proving the check exercises the change. Expected: PASS.
- A3 (R3, playlist-tech/metronome, level 1): same command — subtests with the switch on each still start rework:
  (a) CHANGES_REQUESTED review at head from `rev` (the harness slice's approver, `review_commands_poll_test.go:70`; `reviewTrigger` and `recordReviews` read change requests through `latestVerdicts(snap.Reviews, sl.Approvers)`) records `changes-requested`; (b) bot summary with no AI
  approval at head; (c) bot summary posted after the approval; (d) unresolved thread opened by the bot;
  (e) `/metronome fix` conversation command (trigger `command`), each records `review-rework`; (f) a person (`rev`)
  approves after the AI approval and the cover still applies (no rework, A1 fixture); (g) the A1 case with the
  summary posted by the user-type `reviewer` login instead of the bot starts no rework; (h) documented edge: a
  second trusted bot's earlier conversation summary is covered by the AI approval unless that bot submits a
  CHANGES_REQUESTED review, which does start rework. Expected: PASS.
- A4 (R4, playlist-tech/metronome, level 1): same command — subtest with the switch off and the A1 fixture
  records `review-rework` with trigger `comments`, identical to `main`. Expected: PASS.
- A5 (R4, playlist-tech/metronome, level 1): `go test -count=1 -run 'Replay|Golden|Legacy' ./internal/flow` and
  `go test -count=1 ./internal/flow ./internal/api ./internal/github ./internal/instance ./internal/cli`.
  Expected: PASS, no golden files changed (`git diff --stat -- internal/flow/testdata` empty).
- A6 (R1, playlist-tech/metronome, level 1): a settings test in `internal/flow` or `internal/instance` shows the
  default is false, a workstream JSON `"approval_covers_bot_summaries": true` round-trips, and JSON of default
  `ReviewSettings` has no `approval_covers_bot_summaries` key; `grep -n approval_covers_bot_summaries
  docs/configuration.md` finds the entry. Expected: PASS / non-empty grep.
- A7 (R1-R4, playlist-tech/metronome, level 2): `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...`
  (CI `test` job), and GitHub Actions `ci` green on the PR. Expected: PASS.
- A8 (R5, playlist-tech/metronome, level 1): `git diff --stat origin/main...HEAD` total under 1000 lines before
  the first push; PR is draft; body contains `AB#1604240`, a heading line exactly `## Security Impact` followed by
  exactly the two AS5 lines verbatim (`- [ ] This change has security impact` and
  `- [x] This change has no security impact` plus its explanation), and no `slack.com` link. Expected: true.

## Out of scope

- Changing when partial approvals are recorded (`internal/github/poll.go:639`) or making `pr_approvals_recorded`
  move the trigger anchor: it would change recorded events with the switch off, and the snapshot-based check
  makes the fix independent of it.
- Bot-specific text markers, login pairing between comment and review.
- Changing any workstream's settings; enabling the switch anywhere.
- Converting the PR out of draft or merging it.
