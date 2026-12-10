# cg-21e59d2a — opt-in promotion of a slice's draft PR to ready for review

Repository: `playlist-tech/metronome` (default branch `main`, investigated at `cb1e1e5`). Task `AB#1604031`.

## Ask

Add an opt-in review setting, off by default, that lets the GitHub poller mark a slice's draft PR ready for
review (`markPullRequestReadyForReview`) once its checks are green on the recorded head. Today Metronome never
moves a draft PR into review. Draft PRs therefore wait for a person before review asks, required AI reviews,
merge readiness and auto-merge can start. The only built-in route is manual: an approve ask,
`github ready-for-review`, then `github changes-requested`. The repository is public, so the change follows
AGENTS.md "Keep it generic": no company, team, private repository or internal host names anywhere, including
the PR description and branch names. Test fixtures use `acme`, `example` and `example.com` only.

No answers were given. No questions were asked.

## Assumptions

1. Setting shape. The setting copies `ReviewSettings.ReadyRequires` (string enum, `internal/flow/review.go:263-282`):
   - Go: field `PromoteDrafts string` with tag `json:"promote_drafts"`.
   - Constants: `PromoteDraftsOff = "off"` (the default from `DefaultReviewSettings`) and `PromoteDraftsChecksGreen = "checks_green"`.
   - Settings path: `review.promote_drafts`.
   - CLI: `workstream set NAME --promote-drafts off|checks_green`.
   - Instance config key: `promote_drafts` under `review`.
   - When older stored settings have an empty value, it normalizes to `off`, the way `events.go:565` handles `ReadyRequires`.
2. Timeline rule. Metronome never converts a PR to draft. So any `ConvertToDraftEvent` on the PR's timeline means a
   person moved the PR back to draft after it was ready. Its presence blocks promotion permanently for that PR.
   If the timeline cannot be read, or is truncated, promotion is held for that round with a note.
3. Recording. After a successful mutation the poller records nothing new. On the next poll the PR is non-draft, and
   `reconcileInPhase` (`internal/github/reconcile.go:409-411`) emits the existing `ready-for-review` action. That
   action goes through `holdReadyForReview` (`internal/github/poll.go:684`) to `EvPRReadyForReview`
   (`internal/flow/events.go:78`). Review, merge readiness and auto-merge therefore continue unchanged. No new flow
   event is added.
4. Dedup. Each attempt has the key `github:<slice>:<repo>#<n>:promote-draft:<head>:v<slice version>`. That matches
   the `github:%s:%s:%s` request-ID form in `reconcile.go:174-176`. An in-process tracker on the `Poller` makes at
   most one attempt per key per poll round, and never repeats a key that succeeded. It follows the
   `SkippedCommands` / `DroppedPRTracker` pattern (`internal/github/poll.go:103`).
   - A failed attempt (permission, rate limit, GraphQL error) is added to `res.Notes`, not `res.Errors`. The note
     reads `<slice>: draft promotion failed: <reason>`.
   - The same key may be retried on a later poll at the normal cadence. A failure never retries within a round.
5. Wiring. A new optional interface `DraftPromoter` has two methods:
   - `DraftHistory(ctx, repo, number) (convertedToDraft bool, err error)`
   - `MarkReadyForReview(ctx, repo, number) error`

   `GH` implements it with GraphQL through `g.call(..., "api", "graphql", ...)`, the same way
   `ReplyToThread`/`ResolveThread` do (`internal/github/comments.go:136-170`). It is a new `Poller` field
   (`Drafts`), set in `internal/cli/cli.go:2211` from the poll source when it implements the interface. If it is nil,
   no promotion happens.
6. No sentence in `docs/runners.md` says literally that Metronome never moves a draft into review. Line 1440 says a
   new PR "is ready for review unless `--draft` is set", and the review-entry sections (lines 855-866 and 925-933)
   assume a person marks drafts ready. The builder updates those passages and adds a short "Draft promotion"
   subsection. Settings help is updated in `docs/configuration.md` (around lines 520-540), in the
   `internal/cli/cli.go` usage block (lines 97-130), and in the `docs/runners.md:29` field list.
7. Lists that are already sorted stay sorted when `review.promote_drafts` is added. Lists that are not sorted, such
   as `reviewFields` and the sources list in the docs, get the new entry next to `review.ready_requires`.
8. Size. No size limit is written down in the repository (searched CONTRIBUTING.md, README.md, AGENTS.md, docs/,
   .github/). The builder measures `git diff --stat origin/main` before the first push and applies its own PR size
   policy. If the diff is over that limit, it proposes a split to the requester and does not push.
9. Another request, cg-8b6f63af, works in `internal/notion`. This change does not touch `internal/notion`. If both
   edit `docs/configuration.md`, the builder rebases onto `main` before pushing.
10. The repository has no CODEOWNERS file and no PR template (searched `find . -iname CODEOWNERS -o -iname
    '*pull_request_template*'`). The PR body follows CONTRIBUTING.md section 5: a Decisions heading and an Open
    questions heading. It also has the Security Impact section the requester asked for.

## Change (playlist-tech/metronome)

- `internal/flow/review.go`:
  - Add field `PromoteDrafts` and the two constants.
  - Default to `off` in `DefaultReviewSettings`.
  - Add `PromoteDrafts *string` to `PartialReviewSettings`.
  - Validate it in `MergeWith`. The error is "review promote_drafts must be off or checks_green".
- `internal/flow/settings.go`: add `scalarSetting("review.promote_drafts", ...)` to `reviewFields`.
- `internal/flow/rename_internal_test.go`: add `PartialReviewSettings.PromoteDrafts` and `ReviewSettings.PromoteDrafts` to the `renameFieldClassification` metadata class next to `ReadyRequires` (lines 449, 465), keeping those sorted lists sorted, so `TestRenameTypeInventory` passes.
- `internal/flow/events.go`: when stored settings have an empty `PromoteDrafts`, normalize it to `off` (next to line 565).
- `internal/instance/config.go`: add `PromoteDrafts *string` with tag `json:"promote_drafts"` to `reviewWire`, and pass it into `partial`.
- `internal/cli/cli.go`:
  - Add the `--promote-drafts` flag next to `ready-requires` (lines 2484 and 2632).
  - Add a usage line next to line 111.
  - In `reviewPoller` (line 2202), wire `Drafts`. Pass the dedup tracker in as a long-lived parameter that its callers create once, like `droppedPRs *github.DroppedPRTracker`, so dedup holds across production poll rounds.
- `internal/github/` (new file `draft_promotion.go`, called from `poll.go` after the ready-for-review action
  is split off, around lines 520-565):
  - The `DraftPromoter` interface.
  - `GH.DraftHistory`, which runs a GraphQL query for `timelineItems(itemTypes:[CONVERT_TO_DRAFT_EVENT])` with a
    total count.
  - `GH.MarkReadyForReview`, which looks up the PR node `id`, then calls
    `mutation{markPullRequestReadyForReview(input:{pullRequestId})}` and checks that `isDraft` is false.
  - The dedup tracker.
  - The eligibility check from R3.
- Tests: new `internal/github/draft_promotion_test.go`, plus additions to `internal/flow/settings_test.go`, `internal/cli/cli_test.go` and `internal/instance` config tests.
- Docs: `docs/runners.md`, `docs/configuration.md`, and `SPEC.md` where it describes the poller-proposed
  `ready-for-review` (line 1022). AGENTS.md requires SPEC.md to be updated when behaviour changes.

Depends on nothing outside the repository. There is one repository, so there is no ordering between repositories.

## Requirements

- R1 (playlist-tech/metronome): `ReviewSettings` gains `promote_drafts`, which accepts `off` (default) or
  `checks_green` and rejects any other value.
  - It can be set through `workstream set NAME --promote-drafts VALUE`, through `workstream_defaults.review.promote_drafts`
    in instance config, and through the workstream settings API.
  - `--inherit review.promote_drafts` restores inheritance.
  - The value and its source appear in `workstream list --json`.
- R2 (playlist-tech/metronome): with `promote_drafts` set to `off`, the poller makes no `DraftHistory` or `MarkReadyForReview` call, and poll results match current behaviour.
- R3 (playlist-tech/metronome): with `checks_green`, the poller calls `MarkReadyForReview` only when all of these hold:
  - the snapshot PR is the slice's recorded PR (`sl.MatchesPR`), open (`PROpen`) and `Draft`;
  - `sl.PR.HeadSHA == snap.HeadSHA`;
  - `sl.PR.ChecksRecorded && sl.PR.ChecksGreen && snap.HeadChecks == ChecksSuccess`;
  - `sl.Adopted == nil`;
  - `sl.Status == flow.SlicePROpen` and `sl.RunID == ""`, meaning no run is in flight;
  - nothing blocks it: `sl.ReviewHold`, `sl.MergeAsk`, `sl.MergeHold`, `sl.AutoMergeHold` and `sl.AutoMergeVeto`
    are all nil, there is no open `sl.TriageAsk`, `sl.AmendHold` is false, and the poll target has no open ask IDs;
  - `DraftHistory` reports no convert-to-draft event and no error.
- R4 (playlist-tech/metronome): a PR with any convert-to-draft event on its timeline is never promoted, whatever its checks.
- R5 (playlist-tech/metronome): promotion is recorded only through the existing ready-for-review path. On the next poll
  the non-draft PR yields the `ready-for-review` action and `EvPRReadyForReview`. No new flow event exists.
- R6 (playlist-tech/metronome): attempts are deduplicated by the request-ID key in Assumption 4. A failed mutation
  produces a `res.Notes` entry, not a `res.Errors` entry, and is not retried within the same round.
- R7 (playlist-tech/metronome): the documentation is updated:
  - `docs/runners.md`, `docs/configuration.md` and `SPEC.md` describe the opt-in promotion and its conditions.
  - The CLI usage text lists `--promote-drafts off|checks_green`.
  - The PR description states that promotion is one more GitHub write mutation through Metronome's existing GitHub
    identity, with no new secret. `markPullRequestReadyForReview` needs pull-request write. The PR confirms that the
    identity already holds the pull-request write the poller uses today: PR body edits (`BodyEditor`),
    review-thread reply and resolve (`internal/github/comments.go` `ReplyToThread`/`ResolveThread`), and
    merging PRs (`internal/github/merge_pr.go`). It does not claim that merge alone needs only pull-request write.
  - Any "user confirms at review" line goes under the `## Security Impact` heading, never in it.
- R8 (playlist-tech/metronome): the PR is opened as a draft with `AB#1604031` in the body. It has a section whose
  heading is exactly `## Security Impact`, with exactly one ticked box, "documented below". It contains no Slack
  links. It does not touch `internal/notion`, and nothing in it names a company or private system.

## Acceptance checks

- A1 — R1, playlist-tech/metronome, level 1. Run `go test ./internal/flow -run 'Settings|PromoteDrafts'`.
  - Passes.
  - New tests cover: the default `off`; `checks_green` is accepted; `bogus` is rejected with the validation
    message; inheritance and sources report `review.promote_drafts`.
- A2 — R1, playlist-tech/metronome, level 1. Run `go test ./internal/cli -run 'PromoteDrafts|WorkstreamSet'` and `go test ./internal/instance`.
  - Passes.
  - The new test sets `--promote-drafts checks_green`, reads it back from `workstream list --json`, then runs
    `--inherit review.promote_drafts`.
  - Instance config accepts `review.promote_drafts`.
- A3 — R3, R5, playlist-tech/metronome, level 1. Run `go test ./internal/github -run PromoteDraft`.
  - Passes.
  - Case "promotes on green at recorded head": exactly one `MarkReadyForReview` call. When the next poll sees the PR
    non-draft, a `ready-for-review` action is recorded.
- A4 — R3, playlist-tech/metronome, level 1. Same command as A3.
  - Each of these gives zero calls: red checks, pending checks, no checks, unknown checks, checks not recorded,
    and live head different from the recorded head.
- A5 — R4, playlist-tech/metronome, level 1. Same command as A3.
  - `DraftHistory` reporting a convert-to-draft event gives zero calls, even with green checks.
  - A `DraftHistory` error gives zero calls and a note.
- A6 — R3, playlist-tech/metronome, level 1. Same command as A3.
  - An adopted slice gives zero calls.
  - `RunID` set or status not `pr_open` gives zero calls.
  - An open review hold, merge ask or auto-merge veto gives zero calls.
- A7 — R2, playlist-tech/metronome, level 1. Same command as A3.
  - With the setting `off`, the fake promoter records zero `DraftHistory` and zero `MarkReadyForReview` calls.
  - Recorded actions equal those of a poller with `Drafts` nil.
- A8 — R6, playlist-tech/metronome, level 1. Same command as A3.
  - A mutation error yields a note containing `draft promotion failed`, nothing in `Errors`, and one call in the round.
  - A key that succeeded is not called again.
- A9 — R1-R6, playlist-tech/metronome, level 2 (CI mirror of `.github/workflows/ci.yml` job `test`). Run
  `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...`.
  - Exits 0.
  - Postgres, Windows and macOS jobs are left to CI.
- A10 — R7, playlist-tech/metronome, level 1. Run `grep -n "promote_drafts\|promote-drafts" docs/runners.md docs/configuration.md SPEC.md internal/cli/cli.go`.
  - Every file has at least one match.
  - Reading `git diff origin/main -- docs/runners.md` shows that the draft/ready passages near lines 855-866,
    925-933 and 1440 were updated.
  - It also shows a subsection that lists every R3 condition, the R4 never-re-promote rule, and the R6 failure-note behaviour.
  - The PR body contains the identity and permission statement from R7.
- A11 — R8, playlist-tech/metronome, level 1. Run `git diff --name-only origin/main...HEAD | grep -c '^internal/notion/'` and review the PR body.
  - The count is 0.
  - The PR is a draft and its body contains `AB#1604031`.
  - It has the exact line `## Security Impact` and exactly one ticked box, "documented below".
  - There is no `slack.com` link.

## Out of scope

- Bumping the playlist-metronome pin.
- Turning `promote_drafts` on for any workstream or instance.
- Converting PRs to draft.
- Anything in `internal/notion`.
- New flow events or store schema changes.
