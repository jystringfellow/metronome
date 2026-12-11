# Spec: cg-668ad712 — opt-in evaluation of classic branch protection for merges

## Ask

Open a draft PR on `playlist-tech/metronome` off current `main`. If B2's run (`cg-69ea514d`) blocks a second
request in this repo, queue this one behind it.

`GH.readMergePolicy` in `internal/github/merge_pr.go` returns
`mergeRefusal("classic branch protection is enabled; use GitHub")` whenever `repos/R/branches/B` reports
`protection.enabled: true`. `MergePreview` uses it both for the auto-merge pass at hold expiry and for the manual
`merge_pr` tool, so a base branch with classic protection never auto-merges. Add an opt-in merge setting,
`merge.classic_protection` = `refuse` (default) | `evaluate`. With `evaluate`, read
`repos/R/branches/B/protection`, map what Metronome can prove onto `mergePolicy`, and refuse with a clear reason
for anything it cannot prove. Leave the hold-start path, expiry, the manual-head mark and ask wording alone.
Table tests, docs, `AB#1604819`, a `## Security Impact` section, and a draft PR.

No answers (no questions were asked).

## Assumptions

- AS1 (queueing): B2 (`cg-69ea514d`, builder `task-34e9d091`, branch `code-generator/cg-69ea514d-metronome`) is
  still running but nothing blocks a second request in this repo, so this request is not queued. B2 touches
  `internal/flow` release code and the docs' slice-release sections; this change touches `internal/github/merge_pr.go`,
  the merge settings and the docs' merge sections. Whichever PR merges second rebases; no code overlap is expected.
- AS2 (storage, byte-identical replay): `MergeSettings.ClassicProtection` is a string with JSON key
  `classic_protection,omitempty`. `refuse` is stored as the empty value, so `DefaultMergeSettings()`, events
  (`workstream_merge_set`), policy snapshots and settings JSON stay byte-identical to `main` until a workstream
  chooses `evaluate`. This follows `land_before_dependents` (`internal/flow/merge.go:38-39`, omitted while
  `false`). The docs state that the key is omitted while it is `refuse`.
- AS3 (`strict`): `required_status_checks.strict: true` is honoured, not refused. `MergePreview` already refuses
  anything but `mergeStateStatus == "CLEAN"` (`internal/github/merge_pr.go:107-109`), and GitHub reports `BEHIND`,
  not `CLEAN`, for a head that is out of date with its base under strict protection. A test pins that a strict
  protection with a `BEHIND` PR is refused and a `CLEAN` one merges.
- AS4 (relaxing and neutral fields): these fields of the protection response add no requirement Metronome must
  prove, so they are accepted when present: `url`, `enforce_admins`, `allow_force_pushes`, `allow_deletions`,
  `block_creations`, `allow_fork_syncing`, `required_status_checks.url`, `required_status_checks.contexts_url`,
  `required_status_checks.enforcement_level`, `required_pull_request_reviews.url`,
  `required_pull_request_reviews.dismissal_restrictions`, `required_pull_request_reviews.bypass_pull_request_allowances`,
  `required_signatures.url`. Any other field, at any level, is refused as unrecognised.
- AS5 (classic check sources): in `required_status_checks.checks[]`, `app_id` greater than 0 maps to
  `mergeRequiredCheck.IntegrationID`; `app_id` null, absent or `-1` means any source (`IntegrationID: 0`). Each
  entry of the legacy `contexts[]` list maps to a check with `IntegrationID: 0`. A blank context or an `app_id`
  below `-1` is an incomplete response and refuses.
- AS6 (read errors): with `evaluate`, a non-rate-limit HTTP 403 or an HTTP 404 reading `.../protection`, or a body
  that does not decode or is incomplete, returns `ErrMergeRefused` with today's text
  `classic branch protection is enabled; use GitHub` (wrapped with the read error where there is one). Any other
  read error (rate-limit 403, 5xx, network) is a retryable error that is not `ErrMergeRefused`, as
  `mergePolicyReadFailure` (`internal/github/merge_pr.go:234-243`) treats the rules read. So hold expiry pins a
  manual head on a deterministic refusal and retries a transient one, exactly as today.
- AS7 (how the setting reaches `GH`): `MergeTarget` gains `ClassicProtection string`. It is set from the slice's
  workstream merge settings at both construction sites: `internal/cli/mcp_merge.go:82` (`ws.Merge`) and
  `internal/github/poll_auto_merge.go:80` (`policy`). The manual tool's confirm step (`commitMerge`) rebuilds the
  target and compares it with the pinned one through `sameMergeTarget` (`internal/cli/mcp_merge.go:128-132`), then
  merges with the pinned target. `sameMergeTarget` must also compare `ClassicProtection`, so a setting change
  between preview and confirm returns `the confirmed merge ask or PR changed` and needs fresh consent, like a
  delegate change today.
- AS10 (permission): `GET repos/R/branches/B/protection` needs repository admin access (Administration read for a
  GitHub App). Without it the read returns 403 and `evaluate` refuses with today's text (AS6). The docs say which
  identity needs it: the person's cached `gh` login for `merge_pr`, the poller's integration identity for
  automatic merges.
- AS8 (no UI change): `land_before_dependents` has no UI surface (`ui/` has no reference), so this setting adds none.
  It is shown the way the other merge settings are: settings JSON on `/v1/workstreams` and `/v1/board` and the
  per-field `Sources` map (`docs/runners.md:26-33`).
- AS9 (PR template): the repository has no PR template and no CODEOWNERS file; the PR body follows AGENTS.md
  (Decisions and Open questions headings) plus the required lines below.
- AS11 (unknown vs malformed): the builder tells an unrecognised field apart from a malformed body by decoding
  twice: first into the known struct without `DisallowUnknownFields` (failure or a missing required value is
  malformed or incomplete and gets today's text, AS6), then into `map[string]json.RawMessage` per object to list
  keys not in the known set (refused as `classic branch protection has unrecognised field <name>; use GitHub`).
- AS12 (A10 scope): `mergeReadiness`, `mergeReadinessBlocker` and the ask texts in `internal/flow/merge.go` keep
  their bodies; the reviewer of the PR checks that the `internal/flow/merge.go` diff touches only
  `MergeSettings`, `PartialMergeSettings`, `MergeWith` and the new method.
- AS13 (pinned refuse): a pinned `refuse` is stored as `"classic_protection": ""` in a workstream's own settings
  and in canonical `workstream_defaults`; the resolved settings omit the key. The docs say so.

## Repository: playlist-tech/metronome

Default branch `main` (head `897215e` at investigation). Go module; CI is GitHub Actions
`.github/workflows/ci.yml` (jobs `test`: `gofmt -l .`, `go vet ./...`, `go test -race ./...`; `windows`; `postgres`;
`helm`; `browser`). Local checks from CONTRIBUTING.md "Before you push".

### Change

1. Setting (`internal/flow/merge.go`, `internal/flow/settings.go`): add `ClassicProtection string`
   `json:"classic_protection,omitempty"` to `MergeSettings`, and `ClassicProtection *string`
   `json:"classic_protection,omitempty"` to `PartialMergeSettings`. `PartialMergeSettings.MergeWith` accepts
   `refuse` and the empty value (both stored as empty, since replay restores an owned pin from the stored
   empty value through `replaySettings` in `internal/flow/settings.go`) and `evaluate`, and records `invalid classic_protection` at path
   `classic_protection` otherwise. Add `scalarSetting("merge.classic_protection", ...)` to `mergeFields` so it
   inherits from `workstream_defaults.merge`, can be pinned and can be cleared with
   `--inherit merge.classic_protection`, and appears in `Sources`. Add a `MergeSettings` method (for example
   `EvaluatesClassicProtection() bool`) used by the callers.
2. CLI (`internal/cli/cli.go`): `workstream set NAME --classic-protection refuse|evaluate` through the
   `mergeValues` map (`internal/cli/cli.go:2497`), and a usage line next to `--land-before-dependents`
   (`internal/cli/cli.go:123`). The API endpoint `POST /v1/workstreams/{name}/merge` and the instance config pick it
   up from `PartialMergeSettings` JSON with no further change.
3. Target (`internal/github/merge_pr.go`, `internal/cli/mcp_merge.go`, `internal/github/poll_auto_merge.go`):
   `MergeTarget.ClassicProtection` set at both construction sites, and compared in `sameMergeTarget` (AS7).
4. Policy (`internal/github/merge_pr.go` `readMergePolicy`): when `protection.enabled` is true and the target does
   not evaluate, return today's refusal unchanged. When it evaluates, call
   `api --hostname H repos/R/branches/B/protection` and decode strictly (unknown fields refuse). Then:
   - `required_pull_request_reviews` present: `required_approving_review_count` (required, at least 0) raises
     `policy.Approvals` to the max of the rulesets' and the classic counts. `dismiss_stale_reviews` true is
     accepted because `manualMergeReviews` counts only approvals whose `CommitSHA == snap.HeadSHA`
     (`internal/github/merge_pr.go:186`, `:196`). `require_code_owner_reviews` true refuses naming it.
     `require_last_push_approval` true refuses naming it.
   - `required_status_checks` present: contexts and checks append to `policy.Checks` (AS5); `strict` per AS3;
     neither `contexts` nor `checks` present is incomplete and refuses.
   - `required_conversation_resolution.enabled` true is accepted because `manualMergeReviews` refuses any
     unresolved thread (`internal/github/merge_pr.go:164-168`).
   - `required_linear_history.enabled` true removes `merge` from the candidate methods, so the method falls to
     squash then rebase, or to the existing `no merge method is allowed ...` refusal.
   - `required_signatures.enabled` true, `lock_branch.enabled` true, or a non-null `restrictions` refuse, each
     naming the rule.
   - Any unrecognised field (AS4) refuses naming it.
   - Every refusal is `ErrMergeRefused` with a message of the form
     `classic branch protection requires <rule>; use GitHub` (or `... has unrecognised field <name>; use GitHub`).
   Ruleset handling before the classic read is untouched: no ruleset check is relaxed or skipped.
5. Tests: see Acceptance checks.
6. Docs: `docs/configuration.md` merge section (the setting, values, default, inheritance, omitted-while-refuse,
   example), `docs/runners.md` around line 1667 (what `evaluate` reads and proves, what still refuses), the
   settings list at `docs/runners.md:31-33` and the merge flags list near `docs/runners.md:543`, and the one-line
   refusals in `SPEC.md:3252` and `README.md:142` qualified by "unless `merge.classic_protection` is `evaluate`".
   The docs name the permission `evaluate` needs and which identity needs it (AS10).

### Files

`internal/flow/merge.go`, `internal/flow/settings.go`, `internal/flow/rename_internal_test.go`,
`internal/flow/merge_dependents_test.go` or a new `internal/flow/classic_protection_test.go`,
`internal/cli/cli.go`, `internal/cli/cli_test.go`, `internal/cli/serve_config_test.go`, `internal/cli/mcp_merge.go`,
`internal/github/merge_pr.go`, `internal/github/merge_pr_test.go`, `internal/github/poll_auto_merge.go`,
`internal/github/testdata/merge/` (new fixture `branch_protection.json`), `docs/configuration.md`,
`docs/runners.md`, `SPEC.md`, `README.md`.

### Depends on

Nothing. Single repository.

## Order between repositories

One repository; no ordering.

## Requirements

- R1 (playlist-tech/metronome): `merge.classic_protection` exists with values `refuse` (default) and `evaluate`,
  validates other values as `invalid classic_protection`, inherits from `workstream_defaults.merge`, can be
  pinned and inherited (`--inherit merge.classic_protection`), and reports its source in `Sources`.
- R2 (playlist-tech/metronome): while `refuse`, the key is omitted from settings JSON, events and recorded
  policy, so replay of existing logs and `DefaultMergeSettings()` are byte-identical to `main`.
- R3 (playlist-tech/metronome): `metronome workstream set NAME --classic-protection refuse|evaluate` sets it,
  rejects other values with a usage error, and is listed in the CLI usage text.
- R4 (playlist-tech/metronome): both the manual merge tool (`internal/cli/mcp_merge.go`) and the auto-merge pass
  (`internal/github/poll_auto_merge.go`) pass the workstream's setting to `MergePreview` through
  `MergeTarget.ClassicProtection`, and `sameMergeTarget` compares it, so a setting change between the manual
  tool's preview and confirm refuses the confirm.
- R5 (playlist-tech/metronome): with `refuse` (or empty), `readMergePolicy` behaves exactly as `main`: same calls,
  same refusal text `classic branch protection is enabled; use GitHub`, and `/protection` is never read.
- R6 (playlist-tech/metronome): with `evaluate` and classic protection enabled, readable protection whose rules
  Metronome can prove maps onto `mergePolicy` (approvals as max with rulesets, checks appended, linear history
  removes `merge`, strict honoured via `CLEAN`, stale-review dismissal and conversation resolution accepted) and
  the PR merges.
- R7 (playlist-tech/metronome): with `evaluate`, each of `require_code_owner_reviews`,
  `require_last_push_approval`, `required_signatures`, `lock_branch`, push `restrictions` and any unrecognised
  field refuses with `ErrMergeRefused` naming it; an unmet mapped rule (too few approvals, a missing required
  check, an unresolved thread, a `BEHIND` head under strict) refuses through the existing gates.
- R8 (playlist-tech/metronome): with `evaluate`, unreadable protection (403 non-rate-limit, 404, undecodable or
  incomplete body) refuses with today's text as `ErrMergeRefused`; rate-limit 403 and other transient errors
  return a retryable error that is not `ErrMergeRefused`.
- R9 (playlist-tech/metronome): classic protection combines with rulesets: ruleset approvals, checks, methods,
  merge-queue and unsupported-rule refusals still apply unchanged.
- R10 (playlist-tech/metronome): the hold-start path, hold expiry, the manual-head mark and ask wording are
  unchanged (no edits to `internal/flow/merge_hold.go`, `internal/flow/auto_merge.go`,
  `internal/flow/auto_merge_attempt.go` or `internal/flow/merge.go` `mergeReadiness`).
- R11 (playlist-tech/metronome): `docs/configuration.md`, `docs/runners.md` (around line 1667, the settings list
  and the merge flags list), `SPEC.md:3252` and `README.md:142` describe the setting, what is evaluated, what
  still refuses, and the admin (Administration read) access `evaluate` needs for each merging identity; `TestRenameTypeInventory` and the settings lists in tests classify the new fields.
- R12 (playlist-tech/metronome): one draft PR from `code-generator/cg-668ad712-metronome` to `main`, under 1000
  changed lines (aim: a few hundred; measured with `git diff --stat origin/main` before the first push; over 1000
  stops and proposes a split), with a body containing `AB#1604819`; a heading exactly `## Security Impact` followed
  by exactly `- [ ] No security impact` and `- [x] The security impact is documented below` (ticked) and a
  description of the impact (it changes when Metronome may merge under classic branch protection) with any
  "user confirms at review" line under the heading; what stays off and how to turn it on
  (`metronome workstream set NAME --classic-protection evaluate` or `"merge": {"classic_protection": "evaluate"}`);
  Decisions and Open questions headings; no Slack links; nothing organisation-specific (AGENTS.md "Keep it
  generic"). The PR stays a draft; nothing re-applies draft state at the end.

## Acceptance checks

- A1 — R1 — playlist-tech/metronome — level 1 — `go test ./internal/flow -run 'TestClassicProtectionSettingAndInherit'`
  (new test: set `evaluate`, see `Sources["merge.classic_protection"] == workstream`; inherit, see built-in and
  `refuse`; `"other"` rejected with `invalid classic_protection`; defaults layer inherited) — passes.
- A2 — R2 — playlist-tech/metronome — level 1 — `go test ./internal/flow -run 'TestClassicProtectionOmittedWhileRefuse|TestOlderMergeSettingsInheritanceAndReplay|TestPreAccessRequestLogReplaysUnchanged|TestAutoMergeHoldLifecycleAndReplay'`
  (new test asserts: `json.Marshal(DefaultMergeSettings())` contains no `classic_protection`; after pinning
  `refuse`, the `workstream_merge_set` event's `settings` object contains no `classic_protection` key while its
  `own` list contains `merge.classic_protection`; the resolved setting is `refuse`; and `identicalReplay` replays
  the log to the same state) — passes.
- A3 — R3 — playlist-tech/metronome — level 1 — `go test ./internal/cli -run 'TestWorkstreamClassicProtectionFlag|TestWorkstreamLandBeforeDependentsFlag'`
  (new test mirrors `TestWorkstreamLandBeforeDependentsFlag` at `internal/cli/cli_test.go:1426`) — passes.
- A4 — R4 — playlist-tech/metronome — level 1 — `go test ./internal/cli ./internal/github -run 'ClassicProtection'`
  including: the target built by `mergeTarget` and by the auto-merge pass carries `ClassicProtection: "evaluate"`
  for an `evaluate` workstream and empty otherwise; and a manual `merge_pr` whose workstream switches from
  `evaluate` to `refuse` between preview and confirm returns `the confirmed merge ask or PR changed` with no PUT — passes.
- A5 — R5 — playlist-tech/metronome — level 1 — `go test ./internal/github -run 'TestMergePRLiveGate|TestAutoMergePreviewReviewDecision|TestAutoMergePreviewStrictReads'`
  with the existing rows `classic protection`, `missing classic protection`, `unreadable classic protection`
  (`internal/github/merge_pr_test.go:58-60`) unchanged and a new `refuse` row asserting no `/protection` call — passes.
- A6 — R6 — playlist-tech/metronome — level 1 — `go test ./internal/github -run 'TestMergeClassicProtection'`
  (new table test; rows: approvals met, checks met incl. app source, linear history picks squash, strict with
  `CLEAN`, stale dismissal and conversation resolution accepted, neutral fields from AS4 accepted) — each row merges
  with the expected method and one PUT.
- A7 — R7 — playlist-tech/metronome — level 1 — same `TestMergeClassicProtection` table; rows for
  code owners, last push approval, signatures, lock branch, restrictions, an unknown top-level field, an unknown
  nested field, too few approvals, missing check, unresolved thread, strict with `BEHIND` — each refuses with
  `ErrMergeRefused` (or the existing gate's error) whose text names the rule, and no PUT.
- A8 — R8 — playlist-tech/metronome — level 1 — same table; rows for 403, 404, malformed body, missing
  `required_approving_review_count`, status checks with neither contexts nor checks — refuse with
  `classic branch protection is enabled; use GitHub` and `errors.Is(err, ErrMergeRefused)`; rows for rate-limit 403
  and a 500 — error is not `ErrMergeRefused`.
- A9 — R9 — playlist-tech/metronome — level 1 — same table; rows combining a ruleset `pull_request` rule
  (2 approvals) with classic count 1 (refuses not enough approvals), classic count 2 with ruleset 1 (refuses),
  ruleset required check plus classic required check (both must be green), ruleset `merge_queue` with classic
  protection evaluate (still refuses merge queue) — pass.
- A10 — R10 — playlist-tech/metronome — level 1 — `git diff --stat origin/main -- internal/flow/merge_hold.go internal/flow/auto_merge.go internal/flow/auto_merge_attempt.go`
  shows no change, and `go test ./internal/flow ./internal/github` passes — expected: empty diff, tests pass.
- A11 — R11 — playlist-tech/metronome — level 1 — `go test ./internal/flow -run 'TestRenameTypeInventory'` and
  `go test ./internal/cli -run 'TestServeRestartWithChangedDefaultsWritesNoEvents'` (field list at `internal/cli/serve_config_test.go:309` gains `merge.classic_protection`) pass; `go test ./internal/flow -run 'TestRunnerGuideAutoMergeLifecycleIsCurrent|TestMergeDecisionDocsDistinguishSnapshotAndActivityNull'` still passes; `grep -n classic_protection docs/configuration.md docs/runners.md`
  finds the setting in both, and each names the admin access `evaluate` needs — passes.
- A12 — R1-R11 — playlist-tech/metronome — level 2 — CI mirror: `test -z "$(gofmt -l .)" && go vet ./... && go build ./... && go test -race ./...`,
  then the PR's GitHub Actions `ci.yml` jobs (`test`, `windows`, `postgres`, `helm`, `browser`) — all green.
- A13 — R12 — playlist-tech/metronome — level 2 — `git diff --stat origin/main | tail -1` before the first push
  reports under 1000 changed lines; the PR is open, draft, base `main`, and its body contains `AB#1604819`, a line
  exactly `## Security Impact`, the two checkbox lines with the second ticked, the enable instructions, and no
  `slack.com` link — all true.

## Out of scope

- Hold-start path, hold expiry, the manual-head mark and merge-ask wording (a later PR).
- Enabling the setting on any workstream (the user's config step).
- Any UI change.
- Relaxing any ruleset check, merge queues, or evaluating classic protection when `refuse`.
- Changes to B2's (`cg-69ea514d`) slice release work.
