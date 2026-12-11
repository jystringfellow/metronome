# Spec — code request cg-df604dac

Repository: `playlist-tech/metronome` (public upstream engine). Base: `main` at `f3269ae` (merge of #496) or later.
Everything added must be generic to the engine. Do not name any user's company, team, private repository or
deployment in code, tests, docs, commit messages, branch names or the PR description (AGENTS.md "Keep it generic").
Use neutral logins in tests, e.g. `acme-reviewer` (listed) and `reviewer-bot` (alias).

## Ask (paraphrased, generic)

Add opt-in multi-login alias support for `review.required_ai_reviewers`, so that an AI reviewer that posts its
reviews under a second login (for example a user account `reviewer-bot` rather than the listed `acme-reviewer`)
satisfies a workstream that lists the first login. It is off by default. With the option off, behaviour, recorded
events and replay stay byte-identical to today.

Observed incident (generic): on an auto-tier (`merge.auto_tiers` [0,1]), plan-confirmed (tier 1) slice with
`merge.auto_merge_delay` 10m and empty `merge.approvers`, a human with write access approved a CLEAN PR with no open
threads. Metronome recorded `pr_approved` (human) and then raised a manual merge ask instead of starting an
`auto_merge_hold`, because the required AI reviewer had reviewed under a different login than the listed one.

No answers were given (no questions asked).

## Confirmed trace (verified at `f3269ae` in this run)

- `internal/flow/merge.go:381` `mergeReadiness` calls `e.liveApprovals` (`internal/flow/auto_merge.go:100`), which calls
  `ApprovalVerifier.VerifyApproval` with `RequireSettled: by == ""`.
- `internal/github/auto_merge_approval.go:17` `LiveReviews.VerifyApproval`: at lines 89-96, when `RequireSettled` and
  `RequiredAIReviewers` is non-empty, it calls `HumanReviewReadiness` and returns
  `ErrApprovalDenied: required reviews not ready` when it is not ready (the readiness reason is dropped).
- `internal/github/human_review.go:372-377` `HumanReviewReadiness` requires a qualifying review body
  (`qualifyingAIReview`, line 150) at the head from EVERY login in `RequiredAIReviewers`, otherwise it returns
  "waiting for <login> to review the current head".
- `internal/flow/merge.go:422-446`: with an `ErrApprovalDenied` error `autoMergeEligible` is false, so it calls
  `cancelAutoMergeHold` and raises a plain `AskMerge` with the fixed text
  "<repo>#<n> is ready to merge: approved, checks green and up to date with its base. <link>". The text gives no reason.
- `internal/flow/review.go:299` `ReviewSettings.CanApprove` excludes only exact listed logins, so the alias login
  passes `CanApprove` and is counted as an ordinary approver (`MergeSettings.ApprovalKind`, merge.go:578;
  `eligibleApproval`, reconcile.go:526).
- Ask-to-hold upgrade path: `internal/github/poll.go:1051-1063` re-posts `merge-ready` for an open `MergeAsk` on an
  auto-tier plan-confirmed slice once per poll, with a backoff keyed by `reconsiderationKey` (poll.go:73; backoff at
  poll.go:1200-1211). An existing test, `TestPollReconsidersManualMergeAskWhenAutoMergeBecomesEligible`
  (`internal/github/auto_merge_poll_test.go:512`), covers sibling-driven upgrades. Nothing yet covers an upgrade
  where the late arrival is a required AI review.

## Assumptions

1. Setting shape: a new review setting `review.ai_reviewer_aliases`, a JSON object mapping a required AI reviewer
   login to an array of additional logins that count as that reviewer, e.g.
   `"ai_reviewer_aliases": {"acme-reviewer": ["reviewer-bot"]}`. The default is empty or absent (off). Keys and values are
   normalised like `required_ai_reviewers` (trim, lowercase, strip `[bot]`) with `flow.NormalizeBotLogin`.
   Validation rejects empty logins, an alias equal to its key, an alias listed under two keys, and an alias that is
   itself a key of the same map. That last rule stops one review from satisfying two required reviewers. A key that is not in the
   effective `required_ai_reviewers` has no effect, and the docs say so. Settings inherit per field, so this is not
   cross-validated at write time.
2. The struct field is `AIReviewerAliases map[string][]string` with JSON tag `ai_reviewer_aliases,omitempty` on
   `flow.ReviewSettings`. Its pointer form is on `flow.PartialReviewSettings`. With the map empty, JSON
   serialisation of settings, approval snapshots (`approvalSnapshotJSON`), events and replay output stays byte-identical.
3. The ways to set it are the instance config `review.ai_reviewer_aliases` (`internal/instance/config.go`
   `reviewWire`), the engine `SetReviewSettings` partial, and the CLI flag
   `workstream set NAME --ai-reviewer-aliases "acme-reviewer=reviewer-bot,other-login;second=login"` (entries separated by
   `;`, logins by `,`, and an empty value clears it). Inheritance is restored with
   `--inherit review.ai_reviewer_aliases` through the settings registry in `internal/flow/settings.go`.
4. One helper decides alias membership, so every read site agrees. Suggested names: a method on `flow.ReviewSettings`
   such as `RequiredAIReviewerFor(login) (reviewer string, ok bool)`, which returns the listed login a login stands for,
   and `RequiredAIReviewerLogins(reviewer) []string`, which returns the listed login plus its aliases. The builder may
   rename them.
5. Fallback reason (outcome 3) is gated by the same opt-in: it appears only when the slice's workstream has a
   non-empty `review.ai_reviewer_aliases`. When enabled, the merge-ask text for an auto-tier, plan-confirmed slice that fell
   back gets a suffix such as " Not held for auto-merge: <reason>." The reason comes from the verification error, and
   `VerifyApproval` should carry `HumanReviewReadiness`'s `Reason` in its `ErrApprovalDenied` message, e.g.
   "required reviews not ready: waiting for acme-reviewer to review the current head". The error string itself is
   not a recorded event, so changing its wording is allowed with the option off. With the option off the ask text
   is unchanged. When the fallback happens with no verification error because the slice is not structurally eligible,
   the reason is the first blocker found, in order:
   "auto-merge vetoed" (`AutoMergeVeto`), "manual merge chosen for this head" (`AutoMergeManualHead`),
   "this slice's approval is not eligible for auto-merge" (the slice's own status, approval head, checks or
   `ApprovedKind` fails the per-slice check), "a sibling slice is not ready" (another unmerged slice of the item
   fails it), and otherwise "not eligible for auto-merge". A slice that is not auto-tier or not plan-confirmed gets no
   suffix. The reason is written when the merge ask is raised. A merge ask that is already open keeps its text until
   it closes; it is not rewritten on later polls, so no new events are recorded for an open ask. The docs say the
   reason describes the state when the ask was raised.
6. The human-review raise request IDs (`flow.HumanReviewRaiseID`, `req.Reviewers` in human_review.go:266) and the
   `ai:` trigger display in `internal/cli/cli.go:2739` keep using the listed logins only, so IDs are unchanged.
7. If the ask-to-hold upgrade already works for a late required-AI review, a test proving it is enough. If it does not,
   the builder fixes it within the `merge-ready` reconsideration path.
8. The repo has no PR template and no CODEOWNERS file. The PR body uses the two Security Impact lines from the ask.

## Change — playlist-tech/metronome (the only repository; no cross-repo ordering)

Files expected to change (the builder may touch more if needed):
- `internal/flow/review.go` — `ReviewSettings.AIReviewerAliases`, `PartialReviewSettings.AIReviewerAliases`,
  validation in the partial apply (next to `required_ai_reviewers`, ~line 484), `clone()` deep copy, alias helpers,
  `CanApprove` (line 299) returning false for an alias login of a listed required reviewer.
- `internal/flow/settings.go` — register `review.ai_reviewer_aliases` in `reviewFields` (~line 176) with a map equality.
- `internal/flow/owner_driver.go:37` — treat alias logins like `RequiredAIReviewers` entries.
- `internal/flow/human_review.go:113` `reviewAskSettingsChanged` — also compare `AIReviewerAliases`, so changing
  aliases closes open review asks just as changing `required_ai_reviewers` does.
- `internal/flow/merge.go` (~422-446) — opt-in fallback reason on the merge-ask text.
- `internal/github/auto_merge_approval.go:89-96` — carry the readiness reason in the denial.
- `internal/github/human_review.go` — `qualifyingAIReview`/`HumanReviewReadiness` (lines 150, 353-378) and
  `humanReviewReach` (line 170) accept a review or thread opener by any alias login of each required reviewer.
- `internal/github/comments.go:501` `startedByRequiredAI` and its caller at line 853 — accept alias logins.
- `internal/github/reconcile.go:648` `requiredAIReviewer` — accept alias logins. This reaches `coverFor` (line 594),
  `coversConversation` (line 660) and `coversApprovedBody` (line 670).
- `internal/github/merge_pr.go:39,202` `MergeTarget.RequiredAI` check, plus its constructors
  `internal/github/poll_auto_merge.go:80` and `internal/cli/mcp_merge.go:82` — accept alias logins (e.g. add a
  `RequiredAIAliases` field or pass the settings). `internal/cli/mcp_merge.go:128` `sameMergeTarget` must also compare
  the alias data, so an alias change between MCP merge preview and confirm refuses the confirm. This is the same
  pinning that the existing "required AI policy changed" case in `internal/cli/mcp_merge_test.go` gives `RequiredAI`.
- `internal/instance/config.go` `reviewWire` (~line 197) — `ai_reviewer_aliases`.
- `internal/cli/cli.go` (~2455-2500) — `--ai-reviewer-aliases` flag.
- `docs/configuration.md` (~line 528, next to `required_ai_reviewers`) — document the setting, its default, its
  effect on who counts as an approver, and the fallback reason. Update `docs/runners.md` "human review readiness"
  (~line 727) and SPEC.md where `required_ai_reviewers` behaviour is described (SPEC.md:690, 2101) if the behaviour text
  changes (AGENTS.md: docs change in the same PR).
- Tests in `internal/github/*_test.go`, `internal/flow/*_test.go`, `internal/instance/config_test.go`,
  `internal/cli/cli_test.go`.

Depends on: nothing outside this repository.

## Requirements

- R1 (playlist-tech/metronome): Add the opt-in `review.ai_reviewer_aliases` setting (shape in Assumptions 1-3), settable
  through instance config, `SetReviewSettings` and `workstream set --ai-reviewer-aliases`, with inheritance and
  validation. It is documented in `docs/configuration.md`. Changing the setting counts as a review-ask settings change
  in `reviewAskSettingsChanged` (`internal/flow/human_review.go`).
- R2 (playlist-tech/metronome): `HumanReviewReadiness` and `humanReviewReach` treat a qualifying head review by an
  alias login as that required reviewer's review.
- R3 (playlist-tech/metronome): `ReviewSettings.CanApprove` returns false for an alias login of a listed required
  reviewer. Its approval is then never counted as an ordinary human approver (`ApprovalKind`, `eligibleApproval`,
  `partialApprovals`, `VerifyApproval`), unless it qualifies as a `merge.approvers` delegate on a plan-confirmed
  auto tier, exactly as a listed login does today. `owner_driver.go` treats alias logins like listed ones.
- R4 (playlist-tech/metronome): Required-reviewer thread checks accept alias logins: the unresolved-thread check in
  `HumanReviewReadiness` and `startedByRequiredAI` in comments.go.
- R5 (playlist-tech/metronome): `requiredAIReviewer` in reconcile.go accepts alias logins, so the approving-summary
  cover works through `coverFor`, `coversConversation` and `coversApprovedBody` when the AI reviewer approves under an
  alias login, with `approval_covers_bot_summaries` on. This holds for both alias account types: a Bot with no
  approval kind, and a User account (not `[bot]`, `Author.Bot` false). With a User account only an alias-aware
  `requiredAIReviewer` makes its summary comments covered. Without that, `assessFeedback` in `VerifyApproval` keeps
  returning "review triage pending" and the slice falls back to a manual merge ask.
- R6 (playlist-tech/metronome): The merge-time required-AI check (`merge_pr.go` `MergeTarget.RequiredAI`, built
  in poll_auto_merge.go and mcp_merge.go) accepts alias logins. `sameMergeTarget` in `internal/cli/mcp_merge.go`
  compares the alias data, so an alias policy change between preview and confirm refuses the merge.
- R7 (playlist-tech/metronome): With aliases configured for the workstream, when an auto-tier, plan-confirmed slice
  falls back to a manual merge ask in `mergeReadiness`, the ask text states why it was not held (the
  verification denial reason, including the readiness reason). With aliases off the text and events are unchanged.
- R8 (playlist-tech/metronome): An open manual merge ask on an auto-tier, plan-confirmed slice becomes an
  `auto_merge_hold` on a later poll once verification passes because the required AI review arrived (under the listed
  login or an alias). This is proved by a test through the public poller path, and fixed if broken.
- R9 (playlist-tech/metronome): Off path unchanged. With no aliases, existing tests and all replay or golden fixtures
  under `internal/flow/testdata` pass unchanged, serialised settings omit the new field, and the alias login is still
  counted as an ordinary approver, exactly as today.
- R10 (playlist-tech/metronome): One draft PR to `main` from `code-generator/cg-df604dac-metronome`. The body has `AB#1604241`,
  a `## Security Impact` heading (exactly that) with the lines `- [ ] No security impact` and
  `- [ ] The security impact is documented below`, and one box ticked and explained. The explanation says that an alias
  login stops counting as an ordinary human approver and is treated as the required AI reviewer. The body also has
  Decisions and Open questions headings (AGENTS.md). It contains no Slack links and no private names. Measure the diff
  before the first push: if it is over 1000 lines, stop and propose a split instead. Do not mark it ready.

## Acceptance checks

- A1 (R1, playlist-tech/metronome, level 1): `go test ./internal/flow ./internal/instance ./internal/cli -run 'AIReviewerAlias'`
  — new tests cover parsing, normalisation, validation errors (empty login, alias equals key, alias under two keys, alias that is another key),
  inheritance via `--inherit review.ai_reviewer_aliases`, the CLI flag, and the instance config key. A further test
  checks that changing aliases on a workstream with an open human-review ask closes it as a settings change.
  Expected: PASS.
- A2 (R2, playlist-tech/metronome, level 1): `go test ./internal/github -run 'AIReviewerAlias.*Readiness'`. A new test
  through `Poller` or `EvaluateHumanReview`: the listed `acme-reviewer` and a review at the head by `reviewer-bot` (alias)
  give `ReadinessReady` with aliases on and "waiting for acme-reviewer to review the current head" with aliases off.
  Expected: PASS.
- A3 (R3, playlist-tech/metronome, level 1): `go test ./internal/flow ./internal/github -run 'AIReviewerAlias.*Approv'`.
  With aliases on, `CanApprove("reviewer-bot")` is false, and an approval by `reviewer-bot` through the poller records no
  `pr_approved` as an ordinary approver. With aliases off it is counted as today. Expected: PASS.
- A4 (R4, playlist-tech/metronome, level 1): `go test ./internal/github -run 'AIReviewerAlias.*Thread'`. An unresolved
  thread opened by the alias login blocks readiness, and `startedByRequiredAI` treats it as a required reviewer's thread
  (outdated thread stays top-level). Expected: PASS.
- A5 (R5, playlist-tech/metronome, level 1): `go test ./internal/github -run 'AIReviewerAlias.*Cover'`. With
  `approval_covers_bot_summaries` on and aliases on, the review login `reviewer-bot` differs from the listed
  `acme-reviewer`. Run two cases.
  (a) `reviewer-bot` is a Bot with no approval kind: its APPROVED head review sets the cover time in `coverFor`, and
  its approval body is covered by `coversApprovedBody`.
  (b) `reviewer-bot` is a User account (`Author.Bot` false, no `[bot]` suffix, `AuthorPerson` true, no write access):
  its APPROVED head review sets the cover time, its approval body is covered, and its conversation comment posted
  before the cover time is covered by `coversConversation`. Through the poller and `LiveReviews.VerifyApproval`, case
  (b) does not yield "review triage pending" and the slice reaches `auto_merge_hold_started`.
  With aliases off, case (b) gives no cover: the comment is not covered and the conversation cover is not set by
  `reviewer-bot`. Exercise both cases through the poller as well as at unit level. Expected: PASS.
- A6 (R6, playlist-tech/metronome, level 1): `go test ./internal/github -run 'AIReviewerAlias.*Merge'`. The merge-time
  required-AI check passes with the alias review and fails with "waiting for acme-reviewer ..." when aliases are off.
  Also `go test ./internal/cli -run 'MCPMerge|SameMergeTarget|AIReviewerAlias'`: a new case "required AI alias policy
  changed" refuses the confirm. The existing "required AI policy changed" case still passes. Expected: PASS.
- A7 (R7, playlist-tech/metronome, level 1): `go test ./internal/github ./internal/flow -run 'MergeAskFallbackReason'`.
  Through the public poller, or `Engine` `merge-ready` with `LiveReviews` as `ApprovalVerifier`, an auto-tier
  plan-confirmed slice that is denied because the required review is missing raises a merge ask whose text includes the
  reason when aliases are configured. A second case covers a structurally ineligible fallback (e.g. veto), which
  shows its blocker reason. A third case checks that a fallback on the slice's own approval kind is not labelled as a
  sibling problem. With aliases off the ask text equals the existing fixed text. Expected: PASS.
- A8 (R8, playlist-tech/metronome, level 1): `go test ./internal/github -run 'ReconsidersManualMergeAsk'`. The existing
  `TestPollReconsidersManualMergeAskWhenAutoMergeBecomesEligible` plus a new case or test: the first poll raises a
  merge ask because the required AI review is missing. A later poll, after the required review (listed login, and alias
  login with aliases on) appears at the head, emits `auto_merge_hold_started` and closes the merge ask. Expected: PASS.
- A9 (R9, playlist-tech/metronome, level 1): `test -z "$(gofmt -l .)" && go build ./... && go vet ./... && go test ./internal/flow ./internal/api ./internal/github ./internal/instance ./internal/cli`
  — all pass with no golden or fixture file under `internal/flow/testdata` modified (`git diff --stat origin/main -- internal/flow/testdata` is empty). Expected: PASS and empty diff.
- A10 (R9, playlist-tech/metronome, level 2): CI workflow `.github/workflows/ci.yml` jobs `test` (ubuntu, macos:
  gofmt, `go vet ./...`, `go test -race ./...`), `windows`, `postgres`, `helm` and `browser` are green on the PR.
  Expected: all success.
- A11 (R10, playlist-tech/metronome, level 1): `git diff --shortstat origin/main...HEAD` before the first push reports
  at most 1000 changed lines (insertions + deletions). The PR is open as a draft against `main`, and its body has `AB#1604241`,
  the exact `## Security Impact` heading with both lines and one ticked, no `slack.com` link, and no private names.
  Expected: true.

## Builder notes (round-3 review, non-blocking)

- At use time, the alias helper ignores an alias login that is itself listed in the effective `required_ai_reviewers`.
  For example, with required [a,b] and aliases {a:[b]}, a review by b counts only as b. The docs say so.
- `internal/github/merge_pr.go` manual-merge preview counts person approvals without `CanApprove`. Listed logins
  behave the same today. Leave it as is and note it under Open questions in the PR, unless excluding alias logins there is trivial.
- Registering `review.ai_reviewer_aliases` adds a key to workstream `Sources` maps (API and `workstream list --json`)
  even when the option is off. That additive key is accepted under R9. The map equality must treat nil and empty as
  equal, so replaying old events does not mark the field as workstream-owned.

## Out of scope

- Configuring aliases for any workstream or deployment (the requester's step).
- Changing `trusted_bots` semantics, human-review raise IDs, or the `ai:` trigger display.
- Any private-deployment adapter, names or hardcoded logins.
- Marking the PR ready for review or merging it.
