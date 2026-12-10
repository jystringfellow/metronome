# Spec: cg-8b5a0161 — opt-in per-slice release gate

Repository: `playlist-tech/metronome` (only repository; default branch `main`, base commit `cb1e1e5`).
Builder branch: `code-generator/cg-8b5a0161-metronome`. One draft PR, body contains `AB#1604044`.

## Ask

Open one draft PR on playlist-tech/metronome with `AB#1604044` in the body. The repo is public: follow
AGENTS.md "Keep it generic" (synthetic examples only: `acme`, `example`, `team`, hosts under `example.com`;
no real backlog, team, company or private repo names in code, tests, docs, commits, PR text or branch names).

Problem (main cb1e1e5):
- Release is per item only. `releaseRequired` (`internal/flow/release.go:59`) decides it from
  `release.claim_tiers`; the item-level Release runs after every slice merges.
- Dependents start at merge: `EvPRMerged` apply in `internal/flow/events.go:1874-1906` removes the merged
  slice from every sibling's `WaitsOn` (lines 1900-1904), so a dependent is claimable as soon as its
  predecessor merges, even when it needs a post-merge result (a published package, a deployed healthy service).
- Release and `land_before_dependents` cannot be combined: `landsBeforeDependents`
  (`internal/flow/merge.go:535-537`) returns false whenever `releaseRequired` is true (comment at
  merge.go:534: "an early merge would bypass the Release slot"), so a Release item whose slices chain with
  `after` deadlocks.

Change: opt-in, off by default, backwards compatible (details below). Tests and docs as listed.
Out of scope: structured release outputs reaching dependent briefs (AB#1604046, a later PR), planner support,
any pin bump, turning the setting on anywhere.

Answers: none (no questions were asked).

## Assumptions

- AS1 Setting name is `release.slice_gate` (bool, default `false`), stored as `ReleaseSettings.SliceGate`
  with JSON `slice_gate,omitempty`, so settings JSON, policy JSON and the `workstream_release_set` event
  payload are byte-identical while it is off. CLI flag `workstream set NAME --release-slice-gate true|false`,
  inheritable with `--inherit release.slice_gate`.
- AS2 Because `releaseFields` (`internal/flow/settings.go:198-200`) today treats the whole `ReleaseSettings`
  as one scalar setting (`release.claim_tiers`), the builder may either (a) split it into per-key fields
  (`release.claim_tiers`, `release.slice_gate`) with a partial-settings type, like `mergeFields`, or (b) keep
  one struct but make the CLI and `POST /v1/workstreams/{name}/release` preserve the other key when only one
  flag is given. Either is acceptable provided replay of logs written before this change yields identical
  state and `--release-claim-tiers` alone behaves exactly as today. Sorted lists of setting keys (e.g. the
  `--inherit` key list, settings docs, CLI usage text at `internal/cli/cli.go:105`) stay sorted.
- AS3 Slice mark is `SliceSpec.Release bool` with JSON `release,omitempty` (`internal/flow/state.go:189-200`),
  copied to `Slice.Release` (JSON `release,omitempty`) where slices are created from a proposal
  (`internal/flow/events.go:905-912`) and where an amend replaces/appends a slice (`internal/flow/amend.go`
  ~470-480). A marked slice under a workstream with the gate off behaves exactly like an unmarked slice
  (the mark is recorded but inert).
- AS4 "Waits for its own release": the gate applies to a marked slice regardless of whether its item needs
  item-level Release; a marked slice in an item that does not need Release still gets a slice release.
- AS5 Release limit accounting (the PR must explain this): an item counts at most once against
  `limits.release`. Under the gate, an item must hold a Release slot before (a) a marked slice merges, or
  (b) for an item that needs Release, any slice merges ahead of unapproved siblings via
  `land_before_dependents`. Until a slot is free, that slice's merge readiness reports the existing
  `no longer ready: waiting for a release slot`. Slice release runs run under that one slot and take no
  extra slot. An item that needs Release keeps the slot through to its item-level Release (no re-queue);
  an item that does not need Release frees the slot once none of its merged marked slices is still awaiting
  release (released, finished by hand, or dropped). The builder may represent the slot with the existing
  `Item.HoldsRelease` or a new field, as long as `StageUsage(ws).Release` counts it once and the item-level
  Release behaviour for items without early/marked merges is unchanged.
- AS6 How the "bypass the Release slot" concern is handled: with the gate on, an early merge in a
  release-required item is allowed only while the item holds its Release slot (AS5), and the item-level
  Release still runs at the end over every merged PR (unchanged `releaseRunBrief` contents). So no merged
  but unreleased change escapes the Release limit or the item-level Release/sign-off. With the gate off,
  `landsBeforeDependents` keeps returning false for release-required items (unchanged).
- AS7 Failed slice release raises an `AskDecide` flag scoped to the slice (`Subject{Kind: SubjectSlice}`),
  owned by the item owner, with a question that names the slice. Choices that apply: `run-again` (also a
  plain answer: the slice release becomes claimable again), `release-done` (owner records the slice
  released by hand; dependents' waits clear), `drop` (drops the item, as today). `fix-forward` does not
  apply at slice scope (the item is still executing; adding a follow-up slice would not clear the
  dependents) and is refused with a conflict whose message says so; the question text lists only the three
  applicable choices. While the failure ask is open the dependents keep waiting.
- AS8 Slice release report has the same shape as `ReleaseReport` (`internal/flow/release.go:242-247`:
  `outcome`, `summary`, `evidence`, `reason`) and the same validation. A `released` slice report raises no
  verify/sign-off ask; the item-level sign-off at the end is unchanged. Room for AB#1604046: new slice
  release events carry `slice_id` and reuse the report struct, so a later optional field (e.g. `outputs`)
  can be added without migrating events; no outputs field is added now.
- AS9 New event types (e.g. `slice_release_claimed`, `slice_release_reported`, `slice_release_done`, or the
  existing `release_claimed`/`release_reported` with an added `slice_id,omitempty`) are emitted only when the
  gate is on and a marked slice is involved. Whichever is chosen, events from logs written with the gate off
  replay identically, and the dispatcher drain (`internal/flow/dispatcher_drain.go:223`) and release
  history (`ReleaseHistoryOf`, release.go:370) keep item-level semantics: slice release attempts are not
  mixed into the item release `history.attempts` (they may be listed in the slice brief's own history).
- AS10 Dependent wait clearing: with the gate on and the predecessor marked, the `EvPRMerged` apply does not
  remove the predecessor from siblings' `WaitsOn`; the slice-release `released` (or slice `release-done`)
  apply removes it. `WaitsBehind` (merge.go:504) must treat a merged-but-unreleased marked slice as still
  pending so `land_before_dependents` readiness stays correct.
- AS11 No repo-stated PR size limit exists in AGENTS.md or CONTRIBUTING.md. The builder measures
  `git diff --stat origin/main` before its first push; if it exceeds the builder's own size limit it
  proposes a split along these seams, each safe behind the off switch: (1) setting + slice mark + docs,
  (2) gate engine + brief + tests, (3) `land_before_dependents` with Release + board/list_work wording.
- AS12 Stay out of `internal/notion` (in-flight cg-8b6f63af). Prefer not touching `internal/github`
  (in-flight cg-21e59d2a touches the poller and review settings). The poller's `heldBehind`
  (`internal/github/poll_auto_merge.go:317-326`) calls the exported `flow.WaitsBehind` with board slice data
  and `policy.LandBeforeDependents`; with the gate on the tracker admits early merges of release-gated items
  that hold their slot, so the AS10 change to `WaitsBehind` must be computable from `flow.Slice` fields
  exposed on the board (e.g. `Release` plus a released marker on the slice view) so the poller and tracker
  agree; the tracker's `mergeReadinessBlocker` remains the authority and still refuses an early merge
  without the slot. If the poller needs a change anyway, keep it minimal and rebase over cg-21e59d2a. If `docs/configuration.md` or
  `internal/cli/cli.go` collide with that work, rebase.
- AS13 The UI board (`ui/src/Columns.tsx:126-128`) names what a waiting dependent waits for; if the builder
  changes the UI it runs `ui/check-bundle.sh` as CI does. A server-side text field consumed by the UI is
  acceptable.
- AS14 PR body: includes `AB#1604044`, Decisions and Open questions headings (AGENTS.md "How to work"), an
  exact `## Security Impact` heading with exactly one box ticked and explained (expected: no security
  impact — no new credentials, permissions or network surface; slice release claims reuse the existing
  release claim permission `requirePermission(ctx, "claim", ...)` and run-token rules), any "user confirms
  at review" line under the heading, no Slack links, and the Release-limit (AS5) and bypass (AS6)
  explanations. Opened as a draft; never marked ready by the run. Repo has no CODEOWNERS file or PR
  template on main; reviewers are the maintainers per CONTRIBUTING.md §5.

- AS15 Slot retention on approval withdrawal: today the `EvApprovalWithdrawn` apply
  (`internal/flow/events.go:1652-1654`) returns an `ItemReleasing`/`ItemAwaitingRelease` item to
  `ItemExecuting` with `HoldsRelease=false`, and `withdrawApproval` (`internal/flow/merge.go:546-560`) then
  calls `fillReleaseSlot`. With the gate on, once an item holds its slot because a slice merged early or a
  marked slice merged (AS5), a withdrawn approval on any sibling must not free that slot: the item keeps
  counting once against `limits.release` while it has any merged slice that took the slot under the gate.
  The withdrawn sibling goes back through review as today. Both withdrawal paths are covered: the new-head
  path `withdrawApproval` (`internal/flow/merge.go:546-560`) and the GitHub `REVIEW_REQUIRED` path in
  `internal/flow/review_decision.go` (`Engine.PRApprovalWithdrawn`, review_decision.go:52; lines 66-77: `releasing := it.HoldsRelease`, emit
  `EvApprovalWithdrawn`, then `fillReleaseSlot`). When the slot is retained, neither path may call
  `fillReleaseSlot`/`fillReleaseSlots` as if a slot was freed, so `StageUsage(ws).Release` never exceeds
  `limits.release`. The same invariant holds for the other callers of `fillReleaseSlot`
  (`internal/flow/slice_drop.go:120`, `internal/flow/fix_forward.go:135,201`, `internal/flow/release.go:354`):
  they refill only when a slot was actually freed. Without such a merged slice (gate off, or no gate-taken
  slot), the existing withdrawal behaviour is unchanged.
- AS16 Item completion and item-level Release with slice releases outstanding: with the gate on, an item
  neither finishes nor becomes claimable for item-level Release while any of its merged marked slices is
  not yet `released` or finished by hand (`release-done` at slice scope). Concretely: the `item_done`
  emission at the item's last merge (`internal/flow/commands.go:2154-2160`, and `internal/flow/slice_drop.go:144`)
  is deferred until the last outstanding slice release completes, and is then emitted by that completion;
  `ClaimRelease`'s `eligible` check (`internal/flow/release.go:166-193`) refuses item-level Release while a
  slice release run is open, unclaimed or failed for that item, naming the slice. An item has at most one
  open release run (slice or item) at a time. Dropping the item (failure choice `drop`) ends everything as
  today.
## Repository: playlist-tech/metronome

Build/test: Go 1.26 (`go.mod`). Local checks per CONTRIBUTING.md "Before you push": `gofmt -l .` empty,
`go build ./...`, `go vet ./...`, `go test ./internal/flow ./internal/api ./internal/github ./internal/instance`
plus every touched package (e.g. `./internal/cli`). CI is GitHub Actions `.github/workflows/ci.yml` (jobs
`test` matrix ubuntu/macos running `gofmt`, `go vet ./...`, `go test -race ./...`; `windows`; `postgres`;
`helm`; `browser` running `ui/check-bundle.sh` and browser tests).

Files the change touches (expected; the builder may add tests files):
- `internal/flow/release.go` — `ReleaseSettings.SliceGate`, validation, slice release claim/report/finish.
- `internal/flow/settings.go` — `releaseFields` for `release.slice_gate` (and defaults/validation ~48-55).
- `internal/flow/state.go` — `SliceSpec.Release`, `Slice.Release`, slice release state fields, usage (~884).
- `internal/flow/events.go` — `EvPRMerged` wait clearing (1900-1904), new/extended event apply, slice
  creation (905-912).
- `internal/flow/amend.go` — carry `release` through amend replace/append (~468-480); the amend wait rebuild at
  amend.go:475-478 (`sibling.Status != SliceMerged`) must also keep waiting on a merged-but-unreleased marked
  slice under the gate.
- `internal/flow/merge.go` — `landsBeforeDependents` (535-537), `WaitsBehind` (504-521),
  `mergeReadinessBlocker` (470-500), `withdrawApproval` (546-560, AS15).
- `internal/flow/events.go` `EvApprovalWithdrawn` apply (1652-1654, AS15) and `EvItemDone` apply (1942-1951).
- `internal/flow/slice_drop.go` — `item_done` emission (144, AS16), slot refill (120, AS15).
- `internal/flow/review_decision.go` — GitHub `REVIEW_REQUIRED` approval withdrawal (66-77, AS15).
- `internal/flow/commands.go` — `item_done` at last merge (2154-2160, AS16), `approve` (2267-2296) / slot filling (2235-2252) for AS5.
- `internal/flow/fix_forward.go` — slice-scoped failure question and choice handling (AS7).
- `internal/api/server.go` — release brief for a slice release run (`releaseRunBrief`, ~1254-1275), routes
  for setting/claim/report if new ones are needed.
- `internal/api/brief.go` — `ReleaseBrief` (340-345) gains an optional `slice` section.
- `internal/cli/cli.go` — `workstream set --release-slice-gate`, usage text (105), `--inherit` key.
- `internal/cli/mcp.go` — `list_work` slice view (~480, ~623) names what a waiting dependent waits for.
- `ui/src/Columns.tsx` (optional, AS13) — board text.
- Docs: `docs/runners.md` "Release work" (2376), `docs/configuration.md` release settings (~702-705) and
  `land_before_dependents` paragraph (608-617), `docs/backlog.md` "Slice fields" table (62-75, the plan
  proposal slice schema referenced from runners.md 2264-2265), `SPEC.md` where release/land behaviour is
  described (936, 983-991) per AGENTS.md.
- Tests in `internal/flow` (and `internal/api`/`internal/cli` where touched).

Depends on: nothing external.

## Order between repositories

Single repository; no ordering.

## Requirements

- R1 (playlist-tech/metronome) Workstream setting `release.slice_gate`, bool, default off, settable with
  `metronome workstream set NAME --release-slice-gate true|false`, inheritable/clearable like other keys,
  validated in instance-file `release` settings, and omitted from settings/policy/event JSON while false.
  `--release-claim-tiers` alone keeps working exactly as today.
- R2 (playlist-tech/metronome) Optional planned-slice field `release` (bool) on `SliceSpec`, accepted by
  `plan propose` (array and plan-object forms), MCP `propose_plan` (`internal/cli/mcp.go:440`), backlog sync
  (`Engine.SyncBacklog`, `internal/flow/commands.go:118`) and amend patches
  (replace and append), carried onto the created slice and shown on the board slice view; unknown-field
  refusal for other fields is unchanged.
- R3 (playlist-tech/metronome) With the gate on and a marked slice merged, the slice waits for its own
  release; its dependents' `waits_on` entry for it does not clear at merge.
- R4 (playlist-tech/metronome) A release-stage claim (`metronome next --stage release`, `ClaimRelease`) can
  claim a merged marked slice's release (automatic and by `--item`), producing a run whose brief keeps the
  item release brief's shape (`claim`, `item`, `prs`, `history`) plus a `slice` section; `prs` holds only
  that slice's PR, so existing release runners work unchanged. Slice releases count against the Release
  limit as described in AS5.
- R5 (playlist-tech/metronome) A `released` slice release report clears the dependents' waits on that
  slice, making them claimable.
- R6 (playlist-tech/metronome) A `failed` slice release report keeps dependents waiting and raises the
  owner's decide ask scoped to the slice, with choices `run-again` (and plain answer), `release-done`,
  `drop`; `fix-forward` is refused at slice scope (AS7).
- R7 (playlist-tech/metronome) The board (`/v1/board` slice view and UI) and MCP `list_work` name what a
  waiting dependent waits for (e.g. `release of I1.1`) when its predecessor is merged but unreleased.
- R8 (playlist-tech/metronome) Unmarked slices clear their dependents at merge as today, and the item-level
  Release at the end (slot, claim, brief listing every merged PR, sign-off) works exactly as today, also
  when the item has marked slices.
- R9 (playlist-tech/metronome) With the gate on, `land_before_dependents` works for items that need
  Release: chained slices land in dependency order, the item holds its Release slot before the first early
  merge (AS5/AS6), and the item finishes through item-level Release without deadlock. With the gate off,
  release-required items keep waiting for every slice (unchanged).
- R10 (playlist-tech/metronome) With the setting unset/off, behaviour and recorded events are identical to
  main, and replaying event logs written before this change yields the same state.
- R11 (playlist-tech/metronome) Docs: `docs/runners.md` "Release work" describes slice releases, the brief,
  limit accounting and failure choices; `docs/configuration.md` describes `release.slice_gate` and updates
  the `land_before_dependents` paragraph; `docs/backlog.md` "Slice fields" table documents `release`;
  `SPEC.md` updated where it describes the changed behaviour. All examples generic.
- R12 (playlist-tech/metronome) One draft PR from `code-generator/cg-8b5a0161-metronome` to `main` whose body
  contains `AB#1604044`, Decisions and Open questions headings, the AS5/AS6 explanations, an exact
  `## Security Impact` heading with exactly one box ticked and explained, no Slack links, and no
  non-generic names; it stays draft. `internal/notion` is untouched.

- R13 (playlist-tech/metronome) With the gate on, an item that holds its Release slot because of an early or
  marked merge keeps it when a sibling's approval is withdrawn (AS15), and an item does not finish or become
  claimable for item-level Release while a merged marked slice's release is unclaimed, open or failed; the
  last slice release completion finishes an item that needs no item-level Release (AS16).

## Acceptance checks

All level 1 (toolchain) unless stated; commands run from the checkout root. Test names are created by the
change unless they exist on main.

- A1 (R1, playlist-tech/metronome, level 1) New test `TestReleaseSliceGateSetting` in `internal/flow`:
  default `SliceGate` false; `SetReleaseSettings` with gate true emits `workstream_release_set` with
  `slice_gate:true`; setting only claim tiers leaves the gate unchanged; inherit clears it. Command:
  `go test ./internal/flow -run TestReleaseSliceGateSetting -count=1`. Expected: PASS.
- A2 (R1, playlist-tech/metronome, level 1) New CLI test `TestWorkstreamSetReleaseSliceGate` in
  `internal/cli` covering `--release-slice-gate true` posting the setting and `--release-claim-tiers all`
  alone not touching it. Command: `go test ./internal/cli -run TestWorkstreamSetReleaseSliceGate -count=1`.
  Expected: PASS.
- A3 (R2, playlist-tech/metronome, level 1) New test `TestSliceReleaseMarkProposalAndAmend` in
  `internal/flow`: a proposal with `{"release":true}` creates a slice with `Release` true; an amend patch
  replacing/appending a slice carries the mark; a proposal without it has `Release` false and its JSON
  omits `release`. Command: `go test ./internal/flow -run TestSliceReleaseMarkProposalAndAmend -count=1`.
  Expected: PASS.
- A4 (R3, R4, R5, playlist-tech/metronome, level 1) New test `TestSliceReleaseGateClearsDependentsOnReleased`
  in `internal/flow`: gate on, `land_before_dependents` on, item not needing Release, slices 1 (marked) and
  2 (`after:[1]`); after slice 1 merges slice 2 stays queued and `Engine.Claim` (`internal/flow/commands.go:1241`) returns no work for it; a
  release claim returns a slice release run for slice 1; after a `released` report slice 2 is claimable.
  Command: `go test ./internal/flow -run TestSliceReleaseGateClearsDependentsOnReleased -count=1`.
  Expected: PASS.
- A5 (R6, playlist-tech/metronome, level 1) New test `TestSliceReleaseGateFailedRaisesDecide` in
  `internal/flow`: same setup; a `failed` slice release report keeps slice 2 waiting, raises an
  `AskDecide` flag with subject slice 1 owned by the item owner; answering `--choice fix-forward` is
  refused; plain answer makes the slice release claimable again; `release-done` clears slice 2's wait.
  Command: `go test ./internal/flow -run TestSliceReleaseGateFailedRaisesDecide -count=1`. Expected: PASS.
- A6 (R4, playlist-tech/metronome, level 1) New test `TestSliceReleaseBrief` in `internal/api`: the brief of a
  slice release run has top-level keys `claim`, `item`, `prs`, `history`, `slice`; `prs` has exactly the
  marked slice's PR. Command: `go test ./internal/api -run TestSliceReleaseBrief -count=1`. Expected: PASS.
- A7 (R4, playlist-tech/metronome, level 1) New test `TestSliceReleaseCountsAgainstReleaseLimit` in
  `internal/flow`: with `limits.release` 1 held by another item, the marked slice's merge readiness reports
  `waiting for a release slot`; once free, `StageUsage(ws).Release` counts the item once during the slice
  release. Command: `go test ./internal/flow -run TestSliceReleaseCountsAgainstReleaseLimit -count=1`.
  Expected: PASS.
- A8 (R7, playlist-tech/metronome, level 1) New tests asserting the board slice view and MCP `list_work` for
  the waiting dependent name `release of <slice id>`: `go test ./internal/api -run TestBoardNamesSliceReleaseWait -count=1`
  and `go test ./internal/cli -run TestListWorkNamesSliceReleaseWait -count=1`. Expected: PASS.
- A9 (R8, playlist-tech/metronome, level 1) New test `TestSliceReleaseGateUnmarkedClearsAtMerge` in
  `internal/flow`: gate on, unmarked slice 1 merging clears slice 2's wait at merge exactly as today; and an
  item needing Release with a marked slice still goes through item-level Release whose brief lists every
  merged PR and raises the usual sign-off. Command:
  `go test ./internal/flow -run TestSliceReleaseGateUnmarkedClearsAtMerge -count=1`. Expected: PASS.
- A10 (R9, playlist-tech/metronome, level 1) New test `TestSliceGateLandBeforeDependentsWithRelease` in
  `internal/flow`: tier 2 item (needs Release), gate on, `land_before_dependents` on, slices 1 and 2
  (`after:[1]`): slice 1 gets merge readiness once approved and the item holds its Release slot; slice 1
  merges, slice 2 is claimed, approved and merged, item-level Release is claimed, reported `released`,
  signed off, item is `done`. Same setup with gate off still reports `waiting on a sibling that depends on
  this slice`. Command: `go test ./internal/flow -run TestSliceGateLandBeforeDependentsWithRelease -count=1`.
  Expected: PASS.
- A11 (R10, playlist-tech/metronome, level 1) New test `TestSliceGateOffUnchanged` in `internal/flow`: with
  the setting unset, a marked chained pair records the same event types/payloads as an unmarked pair on
  main semantics (dependent clears at merge, no slice release events), and the workstream settings JSON
  has no `slice_gate` key. Command: `go test ./internal/flow -run TestSliceGateOffUnchanged -count=1`.
  Expected: PASS.
- A12 (R10, playlist-tech/metronome, level 1) New test `TestSliceReleaseGateReplay` in `internal/flow`:
  (a) rebuild state from the engine's event log for a gate-on scenario (A4 flow, including a failed report)
  and a gate-off scenario and compare it to the live state; (b) replay a log fixture recorded on main before
  the change (a new `internal/flow/testdata/pre_slice_release_gate.jsonl` covering settings, a chained
  pair, merge, item Release and sign-off, generated from `cb1e1e5` code) against a golden state file, in the
  style of `TestPreAccessRequestLogReplaysUnchanged` (`internal/flow/access_requests_replay_test.go:42`,
  `internal/flow/testdata/pre_access_request.jsonl`/`.golden.json`), and the existing golden replay tests
  still pass. Command: `go test ./internal/flow -run 'TestSliceReleaseGateReplay|TestPreAccessRequestLogReplaysUnchanged' -count=1`.
  Expected: PASS.
- A13 (R1–R10, R13, playlist-tech/metronome, level 1) Full local checks: `test -z "$(gofmt -l .)"`,
  `go build ./...`, `go vet ./...`, `go test ./internal/flow ./internal/api ./internal/github ./internal/instance ./internal/cli`.
  Expected: all exit 0, gofmt prints nothing.
- A14 (R1–R10, R13, playlist-tech/metronome, level 2) CI mirror: the GitHub Actions `ci` workflow
  (`.github/workflows/ci.yml`) jobs `test` (ubuntu, macos), `windows`, `postgres`, `helm` and `browser` are
  green on the PR head. Expected: all checks succeed.
- A15 (R11, playlist-tech/metronome, level 1) `git diff origin/main -- docs/runners.md docs/configuration.md docs/backlog.md SPEC.md`
  shows the `release.slice_gate` setting, the `release` slice field row in the "Slice fields" table, slice
  release brief/limit/failure text under "Release work", and the updated `land_before_dependents`
  paragraph. Expected: all four present.
- A16 (R11, R12, playlist-tech/metronome, level 1) Genericness and scope: `git diff --name-only origin/main`
  lists nothing under `internal/notion/`; `git diff origin/main | grep -n -i -E "playlist|slack\.com"` prints
  nothing (no org names or Slack links in the change). Expected: both empty.
- A17 (R12, playlist-tech/metronome, level 2) The PR read back with the GitHub tools: draft, base `main`,
  head `code-generator/cg-8b5a0161-metronome`, body contains `AB#1604044`, `## Decisions`,
  `## Open questions`, exactly one line `## Security Impact` with exactly one `[x]`, the Release-limit and
  bypass explanations, no Slack links. Expected: all true.

- A18 (R13, playlist-tech/metronome, level 1) New test `TestSliceGateApprovalWithdrawnKeepsReleaseSlot` in
  `internal/flow`: tier 2 item, gate on, `land_before_dependents` on, `limits.release` 1, a second item
  awaiting release, chained slices 1 and 2; after slice 1 merges early (item holds the slot), slice 2 is
  approved and then (a) its approval is withdrawn by a new head (`withdrawApproval` path) and, in a second
  subtest, (b) withdrawn through the GitHub `REVIEW_REQUIRED` path in `internal/flow/review_decision.go`. In
  both, the item still holds the slot, `StageUsage(ws).Release` is exactly 1, and the second item stays
  awaiting release. Command: `go test ./internal/flow -run TestSliceGateApprovalWithdrawnKeepsReleaseSlot -count=1`.
  Expected: PASS.
- A19 (R13, playlist-tech/metronome, level 1) New test `TestSliceGateMarkedFinalSliceDefersCompletion` in
  `internal/flow`: (a) tier 0 item (no item Release), gate on, single marked slice: after merge the item is
  not `done` and its slice release is claimable; after `released` the item is `done` and its slot is free.
  (b) tier 2 item, gate on, marked final slice: after merge, an item-level release claim with `--item` is
  refused naming the slice while the slice release is unclaimed, open or failed; after the slice is
  `released`, item-level Release is claimable and finishes with sign-off. Command:
  `go test ./internal/flow -run TestSliceGateMarkedFinalSliceDefersCompletion -count=1`. Expected: PASS.
## Out of scope

- Structured release outputs reaching dependent slices' briefs (AB#1604046, separate later PR).
- Planner support for proposing `release: true`.
- Any pin bump, and enabling the setting anywhere.
- Changes in `internal/notion`; changes to the GitHub poller unless strictly needed.
- Changing item-level Release behaviour, `release.claim_tiers` semantics, or fix-forward at item scope.
