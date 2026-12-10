# Spec — code request cg-3b2c3a31 (part A of the slice release gate split)

## Ask

Build part A of the five-part split of the opt-in per-slice release gate in `playlist-tech/metronome`, as ONE
draft pull request from a branch off `main`, with `AB#1604044` in the body. Part A = the workstream setting key
`release.slice_gate` (default off, its own key, settable via `workstream set NAME --release-slice-gate
true|false`, but `true` REFUSED for now by both the CLI setter and the settings API route) plus the optional
planned-slice mark `release` on `SliceSpec` (accepted by proposal and amend paths, recorded, no behavioural
effect). Both omitted from JSON while off/unset. Fully inert.

Reference implementation: draft PR #493, head `ef35458` (branch `code-generator/cg-46ee418b-metronome`), base
`cb1e1e5` (= current `main`). Carve part A out of `ef35458` and reuse its code, tests and docs as written,
adjusting only what part A's narrower scope requires. Do NOT re-derive the design. Do not touch #493 or its branch.

Later parts (NOT in scope): B1 gate state, slot accounting, board/`list_work` wording; B2 slice release run
(claim, brief, `released` clearing dependents, history); B3 failed-release decide ask and removing the `true`
refusal; C `land_before_dependents` for Release items.

No answers were given (new request, no questions asked).

## Assumptions

1. The refusal of `true` lives in one place, `flow.PartialReleaseSettings.Validate()` (new in part A, from
   `ef35458` `internal/flow/release.go`), returning a `CodeInvalid` error whose message says the slice release
   gate is not yet implemented and a later change enables it. That one check covers the CLI (which calls
   `release.Validate()` before posting, as in `ef35458` `internal/cli/cli.go` ~2556), the engine's
   `SetReleaseSettings` (so the `POST /v1/workstreams/{name}/release` route and any other caller), and
   instance-file `release` objects / `workstream_defaults.release`, which all validate through it. The gate is
   thus unreachable from every input path, which is the intent of "unreachable while inert". Where validation
   errors carry a setting path (`WorkstreamDefaults.CanonicalWith` in `internal/flow/settings.go`, and the
   `workstream_defaults.release` / per-workstream `release` checks in `internal/instance/config.go`, which in
   `ef35458` report under `release.claim_tiers`), the refusal of `slice_gate: true` is reported under
   `release.slice_gate` and claim-tier errors stay under `release.claim_tiers`.
2. The CLI refuses `--release-slice-gate true` before any request is sent (usage error exit 2, as other
   `workstream set` validation failures do), and nothing is posted.
3. Because `true` cannot be set, the flow test for key independence uses an explicit `false` pin on
   `release.slice_gate` (an own override with source `workstream`) to show that `--inherit release.claim_tiers`
   leaves the gate pin in place and `--inherit release.slice_gate` leaves the claim-tiers pin in place.
   `ReleaseSettings.SliceGate` is `json:"slice_gate,omitempty"`, so even an explicit `false` pin is omitted from
   settings JSON / recorded policy, as #493 does.
4. The slice mark is carried onto `Slice.Release` (`json:"release,omitempty"`), as `ef35458` does at plan
   approval (`internal/flow/events.go` ~916) and amend approval (`internal/flow/amend.go` ~472), and into the
   amend baseline (`internal/flow/amend.go` ~207), so it round-trips and is visible on the slice. It is accepted
   by `plan propose` (array and plan-object forms, via `flow.SliceSpec` JSON), MCP `propose_plan`
   (`internal/cli/mcp.go` input struct field `Release`, ~line 408) and backlog sync (same `SliceSpec`). No other
   `Slice` gate fields (`ReleasePending`, `Released`, `ReleaseRunID`, `ReleaseFailure`, `LastRelease`,
   `WaitsFor`) are added. The amend `WaitsOn` condition stays as on `main` (no `sibling.ReleasePending`).
5. SPEC.md and `docs/runners.md` are left unchanged: the ask limits docs to `docs/configuration.md` and the plan
   proposal schema, and the gate's behaviour is documented by the later parts. The "plan proposal schema" is the
   "Slice fields" table in `docs/backlog.md` (line 62), which states it is the schema of `plan propose ITEM
   --slices FILE` and the plan object's `slices`.
6. The replay fixture `internal/flow/testdata/pre_slice_release_gate.jsonl` and `.golden.json` are copied from
   `ef35458` (generated from `cb1e1e5` code). The golden state JSON must equal part A's serialization; since
   all part A fields are omitempty and absent from the fixture, it should match as is. If it does not, the
   builder regenerates the golden from `cb1e1e5` (`main`) code, never from part A code. The replay test's
   assertions on `ReleasePending`/`Released` are removed; the assertion that no slice has `Release` set stays.
7. The `ef35458` subtest "gate on and off rebuild the live state" needs the gate on and slice release claims
   (B1/B2); part A keeps only a gate-off variant: a marked chained pair, gate unset, merged first slice,
   `identicalReplay` (existing helper on `main`, `internal/flow/auto_merge_hold_test.go`). The test helpers
   `sliceGateHarness`, `gateChain`, `runChainedPair` and `normalisedAfterProposal` (flow) and `recordPosts`
   (cli) do not exist on `main`; the change creates them by copying them from `ef35458`'s new test files,
   trimmed to the gate-off cases part A needs (no `setSliceGate(true)`, no `claimGateRelease`).
   `amendHarness`, `amendPatch`, `claimAmend` (`internal/flow/amend_test.go`) and `roundTripFunc`
   (`internal/cli/run_test.go`) exist on `main`.
8. `--release-claim-tiers` and `--release-slice-gate` may be given together (one POST with both keys), as in
   `ef35458`; combining either with other settings stays a usage error.
9. The PR body carries the repo's required headings (Decisions, Open questions per AGENTS.md) and the exact
   `## Security Impact` block (heading `## Security Impact`, then the lines `- [ ] No security impact` and
   `- [ ] The security impact is documented below` in that order), with `- [x] No security impact` ticked and the prose below the two
   lines. No real backlog names, real private repo names, or Slack links; tests use `acme`/`example` names.

## Repository: playlist-tech/metronome

Builds with Go (`go.mod`); CI is GitHub Actions `.github/workflows/ci.yml` (jobs `test` [ubuntu+macos: gofmt,
`go vet ./...`, `go test -race ./...`], `windows`, `postgres`, `helm`, `browser`). Local checks per
CONTRIBUTING.md "Before you push" (line 147): `gofmt -l .` empty, `go build ./...`, `go vet ./...`,
`go test ./internal/flow ./internal/api ./internal/github ./internal/instance` plus touched packages.

### Change and files (all taken from `ef35458`, trimmed)

- `internal/flow/release.go`: `ReleaseSettings` (line 22) gains `SliceGate bool json:"slice_gate,omitempty"`;
  `validateClaimTiers` helper; new `PartialReleaseSettings{ClaimTiers *string; SliceGate *bool}` with
  `Validate()` (claim-tier check + refusal of `SliceGate == true`); `SetReleaseSettings` (line 47) takes
  `PartialReleaseSettings` and resolves it per key via `resolveSettings`/`settingsUpdate` as in `ef35458`.
  NOT copied: `releaseRequired` refactor onto `State` (unless needed to compile), `sliceGate`,
  `pendingSliceReleases`, `keepsReleaseSlot`, `clearWaitsOn`, and everything else gate-related.
- `internal/flow/settings.go`: `WorkstreamDefaults.Release` becomes `PartialReleaseSettings`;
  `releaseFields` (line 198) becomes per-key over `PartialReleaseSettings` with `release.claim_tiers` and
  `release.slice_gate` (sorted); canonical defaults handling as in `ef35458`.
- `internal/flow/state.go`: `Workstream.OwnRelease` becomes `PartialReleaseSettings`; `SliceSpec` (line 189)
  gains `Release bool json:"release,omitempty"`; `Slice` gains `Release bool json:"release,omitempty"`. No
  `Item.SliceReleaseSlot`, no `Run.ReleaseSlice`, no other slice fields.
- `internal/flow/events.go`: plan approval carries `spec.Release` onto the new slice. No new event types, no
  `slice_id` on claims, no apply changes beyond that.
- `internal/flow/amend.go`: baseline carries `Release`; amend approval assigns `slice.Release = spec.Release`.
- `internal/instance/config.go`: `WorkstreamDefaults.Release` and `Workstream.Release` become
  `*flow.PartialReleaseSettings`, conversion as in `ef35458`.
- `internal/api/server.go` (line 529): release route decodes `flow.PartialReleaseSettings`.
- `internal/cli/cli.go`: help line for `--release-slice-gate true|false` (after line 105); flag and
  `PartialReleaseSettings` assembly as `ef35458` ~2460-2560, with `Validate()` now refusing `true`.
- `internal/cli/mcp.go`: proposed-slice input field `Release` and its pass-through into `flow.SliceSpec`
  (~line 408 and ~791). No `WaitsFor` on `sliceWork`.
- Test call-site updates for the `SetReleaseSettings` signature / partial type, as in `ef35458`:
  `internal/api/server_test.go`, `internal/api/remote_url_test.go`, `internal/flow/dispatcher_drain_test.go`,
  `internal/flow/release_test.go`, `internal/flow/settings_test.go`, `internal/flow/workstream_test.go`,
  `internal/flow/rename_internal_test.go`, `internal/github/review_decision_poll_test.go`,
  `internal/github/triage_regression_poll_test.go`, `internal/instance/config_test.go`,
  `internal/cli/serve_config_test.go` (`TestServeRestartWithChangedDefaultsWritesNoEvents`, line 244: add
  `release.slice_gate` to the built-in list).
- New tests (trimmed from `ef35458`): `internal/flow/slice_release_gate_test.go` (and
  `slice_release_gate_export_test.go` only if part A's tests need its helpers), `internal/cli/slice_release_gate_test.go`,
  `internal/api/slice_release_gate_test.go`; fixtures `internal/flow/testdata/pre_slice_release_gate.jsonl` and
  `.golden.json`.
- Docs: `docs/configuration.md` `release` bullet (line 702): `slice_gate` key, default `false`, separate key
  from `claim_tiers` (each given alone, each inherits on its own, omitted from JSON while `false`), and that
  `true` is refused for now because the slice release gate is not yet implemented. Do NOT copy `ef35458`'s
  `land_before_dependents` paragraph change (line ~613) or the `runners.md#slice-releases` link.
  `docs/backlog.md` "Slice fields" table (line 62): `release` row, boolean, optional, default `false`, marks a
  slice that produces something later slices need after merge; recorded only, no effect on scheduling.
- NOT touched: `internal/notion/**`, `docs/runners.md`, `SPEC.md`, `internal/api/brief.go`,
  `internal/flow/{commands,fix_forward,merge,review_decision,slice_drop,engine,item_dependencies,planning}.go`,
  `internal/cli/release.go`, `ui/**`, `internal/api/board/assets/index.js`.

Depends on: nothing. Single repository, no ordering.

## Requirements

- R1 (playlist-tech/metronome): `release.slice_gate` is a workstream release setting key of its own in
  `ReleaseSettings`/`PartialReleaseSettings`, default `false`, listed in `flow.WorkstreamSettingFields`
  (sorted) next to `release.claim_tiers`, with per-key source resolution (workstream / defaults / built-in).
- R2 (playlist-tech/metronome): `metronome workstream set NAME --release-slice-gate true|false` exists (help
  text included); `false` posts `{"slice_gate":false}` to `/v1/workstreams/NAME/release`; other values are a
  usage error; `--inherit release.slice_gate` works.
- R3 (playlist-tech/metronome): `true` is refused by the CLI setter (nothing posted, error names the slice
  release gate as not yet implemented and says a later change enables it) and by the settings API route
  `POST /v1/workstreams/{name}/release` with body `{"slice_gate":true}` (error status, no event recorded);
  `false` and unset are accepted.
- R4 (playlist-tech/metronome): `release.slice_gate` and `release.claim_tiers` inherit independently:
  inheriting one does not clear or change the other's pin or source.
- R5 (playlist-tech/metronome): `SliceSpec` and `Slice` have optional `release` (bool), accepted through
  plan proposal (`ProposePlan`, MCP `propose_plan`) and amend (replace and append), carried onto the slice,
  round-tripping through replay, with no behavioural effect.
- R6 (playlist-tech/metronome): with the setting unset/off, behaviour and recorded events are identical to
  `main` (a marked and an unmarked chained pair produce the same events after the proposal), `slice_gate`
  and the slice `release` field are omitted from JSON while off/unset, and an event log written before this
  change replays to the same state (golden fixture).
- R7 (playlist-tech/metronome): docs: `docs/configuration.md` release settings (including that `true` is
  refused for now) and the `release` row in `docs/backlog.md` "Slice fields"; no other docs changes.
- R8 (playlist-tech/metronome): scope and hygiene: no part B1/B2/B3/C code (no new event types, no gate
  state, no claim/brief/board/`list_work` change, no `land_before_dependents` change); `internal/notion`
  untouched; added+deleted lines (`git diff --numstat origin/main`, summed) < 1000, measured before the first
  push (if over, stop and report); no real organisation/repo names or Slack links in the diff or PR body.
- R9 (playlist-tech/metronome): ONE draft PR from `code-generator/cg-3b2c3a31-metronome` to `main`, body
  containing `AB#1604044`; says it is part A of five, inert, and the gate cannot be turned on yet; says B1 and
  B2 implement the gate, B3 makes the setting accept `true` and adds the failed-release decide ask, C extends
  `land_before_dependents` to items that need Release; has Decisions and Open questions headings; has the
  `## Security Impact` heading exactly, followed by exactly the two lines `- [ ] No security impact` /
  `- [ ] The security impact is documented below` in that order with exactly one ticked, prose below them.
  The PR stays a draft; #493 and its branch are not modified.

## Acceptance checks

All run from the checkout root.

- A1 (R1, R4; metronome; level 1): `go test ./internal/flow -run TestReleaseSliceGateSetting -count=1` →
  PASS. The test (trimmed from `ef35458`) asserts default `SliceGate == false`/`ClaimTiers == "2_and_3"`;
  `SetReleaseSettings` with `SliceGate: new(true)` returns a `CodeInvalid` error and records no event; with
  `SliceGate: new(false)` own = `["release.slice_gate"]`; then `ClaimTiers: new("all")` gives own =
  `["release.claim_tiers","release.slice_gate"]`; inheriting `release.slice_gate` leaves claim tiers `all`
  with source workstream; re-pinning `false` then inheriting `release.claim_tiers` leaves slice_gate source
  workstream and claim tiers built-in; `WorkstreamSettingFields` contains both keys and is sorted; no
  workstream view JSON contains `slice_gate`.
- A2 (R2, R3; metronome; level 1): `go test ./internal/cli -run TestWorkstreamSetReleaseSliceGate -count=1` →
  PASS. Asserts `--release-slice-gate true` exits non-zero with text containing `not yet implemented` and
  posts nothing; `--release-slice-gate false` posts `{"slice_gate":false}`; `--release-claim-tiers none
  --release-slice-gate false` posts `{"claim_tiers":"none","slice_gate":false}`; `--inherit
  release.slice_gate` posts `{"fields":["release.slice_gate"]}`; `maybe` → usage error `true or false`;
  combining with `--ready 3` → `cannot be combined with other settings`; help contains
  `--release-slice-gate true|false`.
- A3 (R3; metronome; level 1): `go test ./internal/api -run TestReleaseSettingsRoutePartial -count=1` → PASS.
  Asserts `{"claim_tiers":"all"}` and `{"slice_gate":false}` succeed with sources `workstream` for both keys;
  `{"slice_gate":true}` returns an error whose message contains `not yet implemented`, and the workstream view
  afterwards still has `Release == {ClaimTiers:"all"}`.
- A4 (R5; metronome; level 1): `go test ./internal/flow -run TestSliceReleaseMarkProposalAndAmend -count=1` →
  PASS (from `ef35458` with the gate off): marked proposal slice has `Release`, unmarked slice JSON has no
  `"release":`; amend replace and append carry `Release`; `identicalReplay` holds.
- A5 (R6; metronome; level 1): `go test ./internal/flow -run 'TestSliceGateOffUnchanged|TestSliceReleaseGateReplay|TestPreAccessRequestLogReplaysUnchanged' -count=1`
  → PASS. `TestSliceGateOffUnchanged` compares events after the proposal for a marked vs unmarked chained pair
  with the gate unset. `TestSliceReleaseGateReplay` replays `testdata/pre_slice_release_gate.jsonl` to the
  byte-identical `.golden.json`, asserts `ReleaseSettings() == {ClaimTiers:"2_and_3"}`, both sources built-in,
  and no slice has `Release`; plus a gate-off live-state `identicalReplay` of a merged marked slice.
- A6 (R1–R6; metronome; level 1): `go test ./internal/instance -count=1` → PASS, including instance-file
  `release` with only `claim_tiers`, and (new case) `"release":{"slice_gate":true}` refused with the
  not-yet-implemented error under the path `release.slice_gate` (for both `workstream_defaults.release` and a
  per-workstream `release`) while `"slice_gate":false` is accepted.
- A7 (R1–R6; metronome; level 1/2): `test -z "$(gofmt -l .)"`, `go build ./...`, `go vet ./...`,
  `go test ./internal/flow ./internal/api ./internal/github ./internal/instance -count=1` → all exit 0;
  `go test ./internal/cli -count=1` → passes except tests that fail identically on `main` `cb1e1e5` in the
  sandbox (pre-existing; #493 recorded `TestServeEnvironmentVetoes` and
  `TestServeRefusedNotionProfileKeepsEnvironment`), which must be shown failing on `main` too.
- A8 (R7, R8; metronome; level 1): `git diff --name-only origin/main` lists only files named under "Change and
  files" (docs: exactly `docs/configuration.md` and `docs/backlog.md`); `git diff --name-only origin/main |
  grep -E '^(internal/notion|SPEC.md|docs/runners.md|ui/|internal/api/brief.go)'` → empty; `git diff
  origin/main | grep -E '^\+.*(EvSliceRelease|EvReleaseSlot|ReleasePending|SliceReleaseSlot|WaitsFor)'` →
  empty.
- A9 (R8; metronome; level 1): `git diff --numstat origin/main | awk '{a+=$1+$2} END {print a}'` → < 1000,
  run before the first push; `git diff origin/main | grep -iE 'playlist|slack.com|hooks.slack'` → empty.
- A10 (R9; metronome; level 2): GitHub `pull_request_read get` on the new PR → `draft: true`, base `main`, head
  `code-generator/cg-3b2c3a31-metronome`, body contains `AB#1604044`, "part A", B1/B2/B3/C roles, and the
  exact Security Impact block (heading `## Security Impact`, two lines in order, one `[x]`, prose after);
  `pull_request_read get` on #493 → still head `ef35458`.
- A11 (R1–R8; metronome; level 2): GitHub Actions on the PR — `ci.yml` (jobs `test` ubuntu/macos, `windows`,
  `postgres`, `helm`, `browser`) and `cli-race-macos.yml` if it triggers — → all green, or failures shown
  identical on `main`.

## Out of scope

Everything in parts B1, B2, B3 and C: gate state on slices or items, release slot accounting, new event types
(`slice_release_pending`, `slice_release_done`, `release_slot_held`, `release_slot_freed`), `slice_id` on
release claims/reports, slice release run claim or brief, `SliceReleaseHistoryOf` and the `?slice=` history
query, `released`/`failed` slice handling and decide asks, board/`list_work` `waits_for` wording, UI bundle,
`land_before_dependents` with Release, SPEC.md and `docs/runners.md` changes, `internal/notion`. Modifying,
closing or pushing to #493 or its branch. Marking the new PR ready for review.
