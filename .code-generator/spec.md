# Spec — code request cg-69ea514d (part B2 of the per-slice release gate, AB#1604044)

## Ask
Build part B2 (the slice release run) of the opt-in per-slice release gate in `playlist-tech/metronome` as ONE
draft pull request off `main` at `897215e` or later. Carve B2's code, tests and docs from the reference branch
`code-generator/cg-46ee418b-metronome` (commits `ef35458` and `19eb0a1`, base `cb1e1e57`), dropping everything
parts A and B1 already landed on `main`. Also fix two carry-overs from B1's review: the board UI (Release column and
`nextStep`) for gated Executing items, and `prepareFinishRelease` agreeing with `ReleaseDoneIf` on pending slices.
The gate stays off (`release.slice_gate: true` still refused). No answers were needed.

## Assumptions
- A1: A `failed` slice release report in B2 records the outcome on the slice (`last_release`) and in the slice's
  release history, closes the run (`run_closed` reason `reported`), raises no ask, and leaves the slice release
  pending: dependents keep waiting and the slice release can be claimed again. The failed-release decide ask at
  slice scope (run-again / release-done / drop, fix-forward refused) is part B3 and is not built.
- A2: B2 carries the reference's `FlagRun` change (reference `internal/flow/commands.go` FlagRun: subject is the
  slice when `r.ReleaseSlice != ""`), and an open ask on the slice blocks re-claiming that slice's release
  (reference `sliceEligible`).
- A3: Forward-only events for `docs/operations.md`: `release_claimed` and `release_reported` carrying `slice_id`,
  and the `run_closed` of such a run. They are written only while `release.slice_gate` is on.
- A4: The repository has no PR template and no CODEOWNERS file; the PR body follows AGENTS.md (Decisions and Open
  questions headings) and carries the required `## Security Impact` block.
- A5: UI semantics. The Release column lists items in `releasing` (as today) plus Executing items with a pending
  slice release; an Executing item that only holds the slot for an approved, not-yet-merged marked slice is not
  listed as Release work. `nextStep` for an Executing item with a pending slice release shows an open slice release
  run as the wait, otherwise suggests `metronome next --stage release --runner R --item ID` naming the slice, and
  never suggests `release-done` while a slice release is pending. Slice release runs are recognised on the board by
  the run's `release_slice` field, so they are not taken for the item's release run.
- A6: The builder measures changed lines against `main` before its first push; the hard limit is 1000.

## Repository: playlist-tech/metronome (only repository; no ordering)

Already on `main` (do NOT re-add): `PartialReleaseSettings` + `Check()` refusing `slice_gate: true`
(`internal/flow/release.go`), `Slice.Release`/`Slice.ReleasePending`/`Item.SliceReleaseSlot`
(`internal/flow/state.go`), `EvSliceReleasePending`/`EvReleaseSlotHeld`/`EvReleaseSlotFreed`
(`internal/flow/events.go`), `pendingSliceReleases`, `clearWaitsOn`, `keepsReleaseSlot`, `releaseSlotNeeded`,
`sliceWaitsFor`, `mergeNeedsReleaseSlot`, `releaseWait` kind `slice`, the merge leaving `waits_on` in place while
`ReleasePending` (events.go `EvPRMerged` branch), `waits_for` in board/MCP and `ui/src/Columns.tsx:127`, the
`### Slice releases` section of `docs/runners.md`, `docs/configuration.md` release settings (~line 836) and
`docs/operations.md` forward-only paragraphs (~lines 147-155), the test helpers `gatedHarness`/`enableSliceGate`
(`internal/flow/slice_release_gate_test.go`) and `identicalReplay` (`internal/flow/auto_merge_hold_test.go:48`).

Change (carve from the reference; diff each file against `main` first):
- `internal/flow/planning.go`: `SliceID string json:"slice_id,omitempty"` on `itemClaimed` and `ItemClaim`, set in
  `itemClaimFrom`.
- `internal/flow/state.go`: `Run.ReleaseSlice` (`release_slice,omitempty`), `Slice.Released`, `Slice.ReleaseRunID`
  (`release_run`), `Slice.LastRelease`; add `Slice.ReleaseFailure` only if A1's design needs it (it should not).
- `internal/flow/release.go`: `ClaimRelease` slice targets (reference `sliceEligible`, `pendingTarget`, candidate
  pairs, `EvReleaseClaimed` with `SliceID`, bundle hash keyed by slice id) for both automatic claims and `--item`
  (`req.Item`); keep main's item-level refusal message for an item whose pending slice release is not claimable;
  `releaseReported.SliceID`; `reportSliceRelease` (without the B3 flag: see A1); `finishSliceRelease` (item done
  or slot freed once no slice release is outstanding, as on the reference); `sliceReleased` (clears `ReleasePending`,
  sets `Released`, calls `clearWaitsOn`); `SliceReleaseHistoryOf` and the `releaseHistory` split so
  `ReleaseHistoryOf` excludes slice release runs; `applyReleaseReported` slice branch; `errorMessage` helper.
- `internal/flow/events.go`: `EvReleaseClaimed` with `slice_id` sets `r.ReleaseSlice`, `sl.ReleaseRunID`;
  `EvRunClosed` branch for slice release runs (clears `sl.ReleaseRunID`; non-reported closes record a `dropped`
  outcome on the slice). Do NOT add `EvSliceReleaseDone` (B3).
- `internal/flow/commands.go`: `FlagRun` raises a slice-subject ask for a slice release run (A2).
- `internal/flow/rename_internal_test.go`: classify the new string-bearing fields (reference adds
  `Slice.LastRelease{struct}`, `Run.ReleaseSlice`, `Slice.ReleaseRunID`); `TestRenameTypeInventory` must pass.
- `internal/api/brief.go`: `ReleaseBrief.Slice *ReleaseSlice json:"slice,omitempty"`, `ReleaseSlice{id,title,repo,
  criteria,dependents}`, `ReleaseContext` slice branch (`prs` = only the slice's PR); `PlanBriefClaim` passes SliceID.
- `internal/api/server.go`: `releaseRunBrief` sets `SliceID: run.ReleaseSlice` and uses the slice history;
  `releaseHistory` handler accepts `?slice=` (404 when the slice is not on that item).
- `internal/cli/release.go`: `claimRelease` requests `/release-history?slice=`; `writeReleaseText` slice lines.
- `internal/cli/mcp_items.go` `prepareFinishRelease`: refuse with a conflict naming the slice when the item's
  `release_wait` kind is `slice` or any of its slices is release pending, matching `ReleaseDoneIf`
  (`internal/flow/commands.go`, "item %s waits on the release of slice %s").
- UI: `ui/src/nextStep.ts` (branch at ~line 50), `ui/src/Columns.tsx` `stageGroups` (~line 253), `ui/src/api.ts`
  (Run `release_slice?`, Slice `release_pending?`/`released?` if needed), and any `derive.ts` lookup of open release
  runs, per A5, including the `slice` `release_wait` kind. Rebuild `internal/api/board/assets/index.js` with
  `npm run build` in `ui/` (Node 24.13.0 per `ui/.nvmrc`; wrap installs in `corvus-tool pkg exec --`); never hand-edit.
- Docs: `docs/runners.md` "### Slice releases" (release claim auto/`--item`, brief shape + `slice` section, `prs` only
  the slice's PR, `claim.slice_id`, `GET /v1/items/{id}/release-history?slice=ID`, `released` clears dependents'
  waits, failed report per A1, board/MCP behaviour); keep the "cannot be turned on yet" sentence; `docs/configuration.md`
  release settings only where B2 changes what is described; `docs/operations.md` forward-only paragraph per A3;
  `SPEC.md` where it describes release behaviour (AGENTS.md rule). Keep sorted lists sorted. Synthetic examples only.
- Tests (new or extended, mostly in `internal/flow/slice_release_gate_test.go`, `internal/api/slice_release_gate_test.go`,
  `internal/cli/slice_release_gate_test.go`, a browser test in `internal/api/*_browser_test.go`).

Out-of-diff: `internal/flow/testdata/` stays unchanged unless a fixture genuinely must change (state why in the PR).
`internal/notion` untouched.

## Requirements
- R1 (playlist-tech/metronome): With the gate on (set via `enableSliceGate` in tests), a merged marked slice's
  release can be claimed by an automatic release claim and by `--item` (`ClaimRelease` with `Item`), producing a
  release run with `ReleaseSlice` set and `release_claimed` carrying `slice_id`.
- R2 (playlist-tech/metronome): The slice release brief has the item release brief's `claim`, `item`, `prs`,
  `history` plus `slice` (`id`, `title`, `repo`, `criteria`, `dependents`); `claim.slice_id` names the slice and `prs`
  holds only that slice's PR; both the server-built brief (`releaseRunBrief`) and the CLI-built brief agree.
- R3 (playlist-tech/metronome): A dependent of a marked slice stays queued after the predecessor's merge and becomes
  claimable only after a `released` report on the slice release run, which clears its `waits_on` and marks the slice
  released; an unmarked slice still clears its dependents at merge.
- R4 (playlist-tech/metronome): Slice release history: `SliceReleaseHistoryOf` and
  `GET /v1/items/{id}/release-history?slice=ID` list only that slice's release attempts; the item history excludes them.
- R5 (playlist-tech/metronome): `release_reported` and `release_claimed` for slice runs carry `slice_id`; no `outputs`
  field is added anywhere.
- R6 (playlist-tech/metronome): A failed slice release report behaves per A1; once the last outstanding slice release
  succeeds an item that needs no item-level Release finishes, and the slot is freed when nothing needs it.
- R7 (playlist-tech/metronome): UI per A5: Release column and `nextStep` correct for a gated Executing item with a
  Release slot held or with a pending slice release, handling `release_wait.kind == "slice"`; bundle rebuilt from
  `ui/` and `ui/check-bundle.sh` passes.
- R8 (playlist-tech/metronome): `prepareFinishRelease` refuses an item whose release wait is kind `slice` (or with a
  pending slice release), matching `ReleaseDoneIf`.
- R9 (playlist-tech/metronome): Gate stays off: `PartialReleaseSettings.Check()` unchanged and still refuses `true`;
  with the gate off/unset, behaviour, recorded events and replay are byte-identical to `main`; existing replay
  fixtures pass; `internal/flow/testdata/` unchanged; `TestRenameTypeInventory` passes.
- R10 (playlist-tech/metronome): Docs for everything B2 adds in `docs/runners.md`, `docs/configuration.md` (where
  relevant), `SPEC.md` (where it describes release behaviour) and the forward-only list in `docs/operations.md`;
  sorted lists stay sorted; AGENTS.md "Keep it generic" and code-comments rules followed.
- R11 (playlist-tech/metronome): One draft PR, base `main`, total changed lines (additions+deletions incl. tests)
  measured before the first push and below 1000 (otherwise no push; propose a split with measured lines). Body has
  `AB#1604044` (no other ticket ids), says the gate still refuses `true` and that part B3 turns it on, and has
  `## Security Impact` with exactly `- [ ] No security impact` / `- [ ] The security impact is documented below`,
  exactly one ticked, explanation below. The PR stays a draft; never converted after creation.

## Acceptance checks
- A1 (R1, metronome, level 1): new flow tests in `internal/flow/slice_release_gate_test.go`, e.g.
  `TestSliceReleaseClaimAuto` and `TestSliceReleaseClaimExplicitItem`, via
  `go test ./internal/flow -run 'TestSliceRelease' -count=1` — pass; the run has `ReleaseSlice == "I1.1"` and the
  recorded `release_claimed` has `slice_id: "I1.1"`; `identicalReplay` holds.
- A2 (R2, metronome, level 1): `internal/api/slice_release_gate_test.go` test (e.g. `TestSliceReleaseBrief`) via
  `go test ./internal/api -run 'SliceRelease' -count=1` — pass; brief JSON keys are `claim,item,prs,history,slice`,
  `len(prs)==1` with the slice's PR number, `claim.slice_id` set; and `internal/cli/slice_release_gate_test.go` CLI
  claim test via `go test ./internal/cli -run 'SliceRelease' -count=1` — pass, history fetched with `?slice=`.
- A3 (R3, metronome, level 1): flow test (e.g. `TestSliceReleaseReleasedClearsDependents`) — after `PRMerged` of
  marked I1.1, I1.2 `waits_on == [I1.1]` and `Claim` of I1.2 is refused; after `ReportRelease` outcome `released`,
  `waits_on` is empty and I1.2 is claimable; existing `TestSliceReleaseGateUnmarkedClearsAtMerge` still passes.
- A4 (R4, metronome, level 1): flow + api tests — `SliceReleaseHistoryOf("I1.1")` holds the slice attempt and
  `ReleaseHistoryOf("I1")` does not; `GET /v1/items/I1/release-history?slice=I1.1` returns it and a foreign slice 404s.
- A5 (R5, metronome, level 1): flow test asserts recorded `release_reported` has `slice_id`; `git diff origin/main
  | grep -c '"outputs"'` returns 0.
- A6 (R6, metronome, level 1): flow tests — a `failed` report leaves `ReleasePending` true, raises no flag, the slice
  release is claimable again and its history has 2 attempts after a second claim; a tier-0 item whose final marked
  slice is released becomes `done` and frees its Release slot.
- A7 (R7, metronome, level 2): `ui/check-bundle.sh` exits 0 (CI `browser` job); a browser test (e.g.
  `TestBoardPageSliceReleasePending` in `internal/api`) via `go test -count=1 -run '^TestBoardPage' ./internal/api`
  with `METRONOME_BROWSER` set (CI `browser` job) — passes, showing the gated Executing item's next step is the slice
  release claim (no `release-done`) and the Release column per A5.
- A8 (R8, metronome, level 1): test in `internal/cli` (e.g. `TestPrepareFinishReleaseRefusesSliceWait`) via
  `go test ./internal/cli -run 'FinishRelease' -count=1` — pass; prepare returns a conflict naming the slice.
- A9 (R9, metronome, level 1): `go test ./internal/flow -count=1` passes including `TestSliceGateOffUnchanged`,
  `TestSliceGateOffUnchangedRecordsNoGateEvents`, `TestSliceReleaseGateReplay`, `TestReleaseSliceGateSetting`,
  `TestRenameTypeInventory`; `git diff --stat origin/main -- internal/flow/testdata` is empty; the `Check()` body in
  `internal/flow/release.go` is unchanged (`git diff origin/main -- internal/flow/release.go` shows no change to it).
- A10 (R10, metronome, level 1): `git diff origin/main --stat -- docs SPEC.md` shows `docs/runners.md` and
  `docs/operations.md` changed; `grep -n 'release_claimed' docs/operations.md` finds the forward-only sentence;
  manual read confirms sorted lists and generic names.
- A11 (R9/R10 hygiene, metronome, level 2): `test -z "$(gofmt -l .)"`, `go vet ./...`, `go test -race ./...` (CI
  `test` job) green; all CI jobs on the PR green.
- A12 (R11, metronome, level 2): `git diff --shortstat origin/main...HEAD` before push reports insertions+deletions
  < 1000; the PR is draft, base `main`, body contains `AB#1604044`, the gate statement, and the exact Security Impact
  block with one box ticked.

## Out of scope
The failed-release decide ask at slice scope and `slice_release_done` (B3); making `release.slice_gate` settable,
`--release-slice-gate` and MCP `planSlice.Release` (B3); `land_before_dependents` with Release (part C); structured
release outputs (AB#1604046); planner support; any pin bump; turning the gate on anywhere; `internal/notion`.
