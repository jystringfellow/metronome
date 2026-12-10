# Code request cg-01c283c1 — slice release gate, part B1

## Ask

Build part B1 of the five-part split of the opt-in per-slice release gate in `playlist-tech/metronome`
(work item `AB#1604044`). One draft pull request from a branch off `main` at `fc5145a` or later (part A
merged as `fc5145a`). Carve B1 out of the reference branch `code-generator/cg-46ee418b-metronome`
(commits `ef35458` + `19eb0a1`, based on `cb1e1e5`) rather than re-deriving it, and drop what part A
already landed on `main` (`equalSliceSpec` release comparison in `internal/flow/commands.go`, the
`release.slice_gate` setting key, `PartialReleaseSettings`, the `release` mark on `SliceSpec`/`Slice`).

B1 = gate state (per-slice release pending), Release slot accounting (one slot per item, taken before a
marked slice merges and before an early merge in an item that needs Release; slice releases run under it;
withdrawing an approval does not free it), and the board / `list_work` / UI wording naming what a waiting
dependent waits for. The setting stays refused at `true`; B2 (slice release run) and B3 (failed-release
ask, makes the setting settable) complete it.

No answers were needed (no questions asked).

## Assumptions

1. **B1 event names.** B1 adds three new event types, carved from the reference `internal/flow/events.go`
   const block: `EvReleaseSlotHeld = "release_slot_held"`, `EvReleaseSlotFreed = "release_slot_freed"`,
   `EvSliceReleasePending = "slice_release_pending"`. `EvSliceReleaseDone` (`slice_release_done`) is the
   hand-recorded release from B3 and is **not** added. These events are only ever written with the gate on,
   so with the setting off or unset nothing new is recorded.
2. **Item-level guards belong to B1.** Because B1 records pending slices, it also carries the gate-state
   invariants that keep an item from bypassing a pending slice: `ReleaseDoneIf` and the item path of
   `ClaimRelease` refuse with a conflict naming the pending slice; `releaseWait` reports
   `Kind: "slice"`, `"Waiting on the release of slice ID"`; item completion in `recordPRMerged` and
   `DropSliceExpected` waits while any slice is release pending. The slice-scoped claim path
   (`sliceEligible`, `pendingTarget`, `EvReleaseClaimed` with `SliceID`, `Run.ReleaseSlice`),
   `reportSliceRelease`, `finishSliceRelease`, `sliceReleaseDone`, `SliceReleaseHistoryOf`,
   `Slice.Released/ReleaseRunID/ReleaseFailure/LastRelease`, the release brief `slice` section
   (`internal/api/brief.go`, `internal/api/server.go` release-history `?slice=`, `internal/cli/release.go`),
   the `FlagRun` slice subject in `commands.go`, `fix_forward.go` changes, `errorMessage` and
   `sliceReleaseFailureQuestion` are B2/B3 and stay out. `State.sliceReleased` is B2 and stays out;
   `State.clearWaitsOn` (used by `EvPRMerged` apply) is B1.
3. **Shared line `release.go:151`.** B1 adds `mergeNeedsReleaseSlot` exactly as the reference
   (`sl.Release || (d.releaseRequired(it) && d.landsBeforeDependents(it) && d.landsAhead(sl, it))`) together
   with `landsAhead`. The `landsBeforeDependents` change in `internal/flow/merge.go` (reference adds
   `|| d.s.sliceGate(it.Workstream)`) is part C and is **not** made, so in B1 the second operand is always
   false for items that need Release; the early-merge slot path is written but unreachable until C.
4. **Setting the gate in tests.** The setter refuses `true` (`PartialReleaseSettings.Check` in
   `internal/flow/release.go`) and must not change. Tests set the gate directly by recording
   `release.slice_gate: false` through `SetReleaseSettings`, adding `"slice_gate": true`
   to that recorded `workstream_release_set` event's `settings` (the key is omitted while `false`; `own`
   already lists `release.slice_gate`) in a fresh `store.NewMemory()` and
   reloading the engine — the same pattern as `reloadFromLogWithoutFeedbackAnyTime` in
   `internal/flow/feedback_migration_test.go`. Replay accepts it because the replay path in
   `internal/flow/events.go` (`case EvWorkstreamReleaseSet`) validates with `ReleaseSettings.Validate`, which
   only checks `claim_tiers`. The api and cli tests seed their store the same way
   (`newEnvWithStore` in `internal/cli/cli_test.go`; `flow.NewEngine` over a seeded `store.NewMemory()` in
   api tests). The builder may instead use a package-internal `export_test.go` hook if that is simpler,
   provided no production code path can set the gate to `true`.
5. **Planner wording.** The `planSlice.Release` jsonschema text in `internal/cli/mcp.go` keeps part A's
   wording (planner support is out of scope).
6. **SPEC.md.** Part A did not describe `release.slice_gate` in SPEC.md, and B1's behaviour is unreachable
   while the setting refuses `true`; SPEC.md is left unchanged (the reference SPEC.md hunk describes the
   enabled gate and part C, which belong to B3/C).
7. **Docs scope.** `docs/runners.md` gets a short "Slice releases" subsection limited to B1: the gate state
   (a merged marked slice is recorded release pending and its dependents keep it in `waits_on`), the Release
   slot accounting paragraph, and the `waits_for: ["release of I1.1"]` field on `/v1/board` and MCP
   `list_work`, stating the gate cannot be turned on yet. The `release.slice_gate` entry is added to the
   sorted settings list near the top of `docs/runners.md` (`release.claim_tiers`, `release.slice_gate` …).
   `docs/configuration.md` gets at most one sentence pointing at that subsection, keeping part A's
   "refused for now" wording. `docs/operations.md` names the three new events in the forward-only list in
   part A's style.
8. **UI bundle.** The `ui/src/Columns.tsx` / `ui/src/api.ts` change requires rebuilding the embedded bundle
   `internal/api/board/assets/` (CI job `browser` runs `ui/check-bundle.sh`, which fails if the committed
   bundle differs from `npm run build`). Run npm under `corvus-tool pkg exec --`.
9. **Size limit.** The task's stated 1000 added+deleted line limit applies; B1 was measured at about 473
   lines. If the measured diff exceeds 1000 lines, the builder stops and reports a split instead of pushing.

## Repository: playlist-tech/metronome

Go module (`go.mod`), CI on GitHub Actions (`.github/workflows/ci.yml`: gofmt, `go vet ./...`,
`go test -race ./...`, Postgres store contract, helm, `browser` job with `ui/check-bundle.sh`). Local checks
from CONTRIBUTING.md "Before you push": `gofmt -l .` empty, `go build ./...`, `go vet ./...`,
`go test ./internal/flow ./internal/api ./internal/github ./internal/instance ./internal/cli`.

### Change (carved from the reference diff `cb1e1e5..19eb0a1`)

- `internal/flow/events.go`
  - add `EvReleaseSlotHeld`, `EvReleaseSlotFreed`, `EvSliceReleasePending` to the const block next to
    `EvReleaseSlotTaken`;
  - `apply`: `case EvReleaseSlotHeld` (sets `it.HoldsRelease, it.SliceReleaseSlot = true, true` via
    `itemFor`), `case EvReleaseSlotFreed` (both false), `case EvSliceReleasePending` (`sliceFor`, sets
    `sl.ReleasePending = true`);
  - `EvPRMerged` apply: replace the inline sibling `WaitsOn` loop with `if !sl.ReleasePending { s.clearWaitsOn(sl) }`;
  - approval-withdrawn apply (the hunk using `keepsReleaseSlot` around reference line 1682): keep the slot
    when `keepsReleaseSlot(it)`, set `it.SliceReleaseSlot = keeps`;
  - item dropped / item done / release done applies also clear `SliceReleaseSlot`;
  - `Release: spec.Release` on planned slices is already on `main` (`internal/flow/events.go:915`); do not
    duplicate it.
- Test helpers the reference adds and `main` lacks (`releaseUsage`, `wantConflictNaming`,
  `MergeReadinessBlocker` in `internal/flow/slice_release_gate_export_test.go`) are created by this change.
- `internal/flow/state.go`: `Item.SliceReleaseSlot bool json:"slice_release_slot,omitempty"`;
  `Slice.ReleasePending bool json:"release_pending,omitempty"`; `Slice.WaitsFor []string json:"waits_for,omitempty"`.
- `internal/flow/engine.go`: `decider.heldReleaseSlots map[string]bool`.
- `internal/flow/release.go`: `State.releaseRequired` (decider delegates), `State.sliceGate`,
  `State.pendingSliceReleases`, `State.keepsReleaseSlot`, `State.clearWaitsOn`, `State.sliceWaitsFor`,
  `decider.mergeNeedsReleaseSlot` (the shared line), `decider.landsAhead`, `decider.holdsReleaseSlot`,
  `decider.holdReleaseSlot`, `decider.releaseSlotIdle`, `decider.freeReleaseSlot`,
  `decider.wantsReleaseSlot`; `releaseWait` returns nil unless `it.Status == ItemReleasing` and reports the
  `slice` wait for a pending slice; item path of `ClaimRelease` refuses while a slice release is pending.
- `internal/flow/commands.go`: `recordPRMerged` (emit `EvSliceReleasePending` before `EvPRMerged` when
  `sl.Release && sliceGate`, hold the slot, item completion waits on pending slices, free an idle slot);
  `ReleaseDoneIf` pending refusal; `fillReleaseSlots` + new `takeReleaseSlot`; `approve` (hold slot before a
  marked slice merges; `holdsReleaseSlot` case taking `EvReleaseSlotTaken` without a second slot);
  `tick` counting held slots and items that want one. No `equalSliceSpec` change (already on `main`), no
  `FlagRun` change (B2/B3).
- `internal/flow/merge.go`: `mergeReadinessBlocker` reports `no longer ready: waiting for a release slot`
  when `!it.HoldsRelease && d.mergeNeedsReleaseSlot(sl, it)`; `WaitsBehind` follows release-pending links;
  `withdrawApproval` keeps a slot `keepsReleaseSlot` protects. **Not** the `landsBeforeDependents` change.
- `internal/flow/slice_drop.go`: `DropSliceExpected` reuses a held slot, defers completion while slices are
  pending, fills/frees slots as in the reference.
- `internal/flow/review_decision.go`: `PRApprovalWithdrawn` `releasing := it.HoldsRelease && !d.s.keepsReleaseSlot(it)`.
- `internal/flow/item_dependencies.go`: `SliceView` sets `sl.WaitsFor = s.sliceWaitsFor(&sl)`.
- `internal/cli/mcp.go`: `sliceWork.WaitsFor []string json:"waits_for,omitempty"` filled in `listWork`.
- `ui/src/api.ts` (`waits_for?: string[]` on `Slice`), `ui/src/Columns.tsx` (`SliceState` "waits on" line
  shows `release of ID`), rebuilt `internal/api/board/assets/`.
- Tests carved from the reference `internal/flow/slice_release_gate_test.go` are **added to the existing
  file on `main`** (part A's tests and helpers stay as they are — do not copy the reference file whole, its
  `TestReleaseSliceGateSetting` expects `true` to succeed), plus new files carved from reference
  `internal/flow/slice_release_gate_export_test.go`, `internal/api/slice_release_gate_test.go`,
  `internal/cli/slice_release_gate_test.go`), with the gate set directly (assumption 4).
- Docs: `docs/operations.md`, `docs/runners.md`, `docs/configuration.md` (assumption 7).

Depends on: part A on `main` (`fc5145a`). No other repository.

## Order between repositories

Single repository; no ordering.

## Requirements

- **R1** (playlist-tech/metronome): With the gate on, a merged slice planned `release: true` is recorded
  `slice_release_pending` before `pr_merged`; its dependents keep it in `waits_on` and cannot be claimed;
  unmarked slices clear dependents at merge as today. The item does not finish, and `release-done` / an
  item-level release claim is refused naming the slice, while a slice release is pending.
- **R2** (playlist-tech/metronome): Release slot accounting with the gate on: an item counts at most once
  against `limits.release`; it takes its single slot (`release_slot_held`) before a marked slice merges —
  approval of a marked slice holds it, otherwise merge readiness reports
  `no longer ready: waiting for a release slot` until a tick or freed slot gives it one; pending slice
  releases keep running under that one slot (usage stays 1, the item-level Release reuses it via
  `release_slot_taken` without a second slot); withdrawing an approval does not free it while a slice is
  pending (or, for an item that needs Release, while any slice has merged); a slot nothing needs any more is
  freed (`release_slot_freed`), e.g. when the approved marked slice is dropped.
- **R3** (playlist-tech/metronome): `/v1/board` slices (`State.SliceView`), MCP `list_work` and the board UI
  show `waits_for: ["release of ID"]` on a dependent whose predecessor merged and is release pending.
- **R4** (playlist-tech/metronome): Off path unchanged: with `release.slice_gate` off or unset, behaviour and
  recorded events are identical to `main`, no B1 event is written, the part A tests
  `TestSliceGateOffUnchanged` and `TestSliceReleaseGateReplay` (fixture
  `internal/flow/testdata/pre_slice_release_gate.jsonl` / `.golden.json`) pass unchanged, and
  `PartialReleaseSettings.Check` still refuses `true` for the CLI, the settings API route and instance files
  (`TestReleaseSliceGateSetting`, `TestWorkstreamSetReleaseSliceGate`, `TestReleaseSettingsRoutePartial`
  unchanged and passing).
- **R5** (playlist-tech/metronome): Docs: the three new events are named in `docs/operations.md`'s
  forward-only list in part A's style (older binaries cannot replay them; rollback means restoring the
  pre-upgrade backup); `docs/runners.md` and `docs/configuration.md` describe only B1 behaviour, sorted
  lists stay sorted, nothing under `internal/notion` is touched, and everything follows AGENTS.md
  "Keep it generic" and "Code comments".
- **R6** (playlist-tech/metronome): One draft PR from `code-generator/cg-01c283c1-metronome` off `main`
  (`fc5145a` or later) with `AB#1604044` in the body; the body says what stays off, that the setting still
  refuses `true`, that B2 and B3 complete it, explains the one-slot-per-item accounting (a marked slice holds
  a slot earlier than today; withdrawing an approval does not free it), has a `## Security Impact` heading
  with exactly the two checkbox lines (`- [ ] No security impact`, `- [ ] The security impact is documented
  below`), exactly one ticked, prose underneath, and no Slack links. The measured diff is at most 1000
  added+deleted lines; CI green.

## Acceptance checks

- **A1** (R1, metronome, level 1): `go test ./internal/flow -run 'TestSliceGateHoldsDependentsAtMerge|TestSliceReleaseGateUnmarkedClearsAtMerge|TestSliceGateMarkedFinalSliceDefersCompletion' -count=1`
  (tests created by this change; the latter two carved from the reference and trimmed to what B1 can reach:
  pending recorded, `wantWaits` keeps the marked slice, dependent not claimable, `ReleaseDone`/item
  `ClaimRelease` conflict naming the pending slice, item still executing/releasing) → `ok`.
- **A2** (R2, metronome, level 1): `go test ./internal/flow -run 'TestSliceReleaseCountsAgainstReleaseLimit|TestSliceGateApprovalWithdrawnKeepsReleaseSlot|TestSliceGateDroppedApprovedMarkedSliceFreesSlot' -count=1`
  (created by this change, gate set directly): with `limits.release` 1 and another item holding the slot,
  readiness of the approved marked slice is `no longer ready: waiting for a release slot` and the item does
  not hold a slot; once freed the item holds one and usage is 1; after the marked slice merges usage stays 1
  and the item-level release takes no second slot; a withdrawn approval (new head and `REVIEW_REQUIRED`)
  leaves `HoldsRelease` true and usage 1 while a slice is pending; dropping the approved marked slice frees
  the slot; each ends with `identicalReplay` → `ok`.
- **A3** (R3, metronome, level 1): `go test ./internal/flow ./internal/api ./internal/cli -run 'TestSliceGateHoldsDependentsAtMerge|TestBoardNamesSliceReleaseWait|TestListWorkNamesSliceReleaseWait' -count=1`
  (created by this change; api/cli tests seed a gate-on store instead of calling the refused setter) →
  board `I1.2.waits_for == ["release of I1.1"]`, `list_work` slice `I1.2` has `waits_for ["release of I1.1"]`, `ok`.
- **A4** (R3, metronome, level 2): `ui/check-bundle.sh` (via `corvus-tool pkg exec --`) → exits 0, bundle
  under `internal/api/board/assets/` matches the build; CI job `browser` green.
- **A5** (R4, metronome, level 1): `go test ./internal/flow ./internal/api ./internal/cli ./internal/instance -run 'TestSliceGateOffUnchanged|TestSliceReleaseGateReplay|TestReleaseSliceGateSetting|TestWorkstreamSetReleaseSliceGate|TestReleaseSettingsRoutePartial' -count=1`
  → `ok`, with `git diff origin/main -- internal/flow/testdata/` empty, and a gate-off subtest (new) asserting
  `eventCount(h, flow.EvSliceReleasePending, flow.EvReleaseSlotHeld, flow.EvReleaseSlotFreed) == 0` after a
  marked chain merges with the setting unset and with it set `false`.
- **A6** (R4, metronome, level 2): CI mirror: `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...`
  → all pass; GitHub Actions `ci` workflow green on the PR.
- **A7** (R5, metronome, level 1): `grep -n 'release_slot_held\|release_slot_freed\|slice_release_pending' docs/operations.md`
  → each named in the forward-only paragraph; `git diff --stat origin/main -- internal/notion` empty;
  `grep -n 'release.slice_gate' docs/runners.md` shows the sorted settings list entry; no Slack links or
  internal names in the diff.
- **A8** (R6, metronome, level 2): `git diff --shortstat origin/main...HEAD` ≤ 1000 added+deleted lines
  before the first push; PR is draft, head `code-generator/cg-01c283c1-metronome`, base `main`, body contains
  `AB#1604044`, `## Security Impact` with exactly one of the two checkbox lines ticked and prose beneath, no
  `slack.com` links.

## Out of scope

- B2: slice release run (claim auto and `--item`, slice release brief, `released` clearing dependents,
  `slice_release_done`, release history per slice).
- B3: failed-release decide ask (run-again / release-done / drop, fix-forward refused) and making
  `release.slice_gate` settable to `true`.
- C: `land_before_dependents` for items that need Release (`landsBeforeDependents` change), SPEC.md wording
  for it.
- AB#1604046 structured release outputs, planner support, pin bumps, turning the gate on anywhere.
- `internal/notion` (also in flight in cg-8b6f63af).
- Anything part A already merged (`equalSliceSpec`, the setting key, the `release` mark, the replay fixture).
