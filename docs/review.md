# Review

Review behaviour is described in [runners.md](runners.md#review-comments), and every `review` setting is listed
in [configuration.md](configuration.md#file-contract). This page covers checks that gate a PR on a person's
approval.

## Approval-gate checks

A slice moves from `pr_open` into review only when the checks on its PR head are green. Metronome reads
GitHub's required-check flags for the head. When at least one check is required, only required checks decide
whether the head is green.

Some repositories also make human-approval gates required status checks. For example, a repository's ruleset
might require two commit statuses, `Approval count` and `Required review`, that stay pending until a person
approves the PR. GitHub correctly reports both as required, so the head never turns green before approval, even
when every CI check has passed. The slice stays `pr_open` and never reaches review, and so never reaches the
person whose approval would turn those statuses green.

To fix this, list the gates in the workstream's `review.approval_checks`:

```json
{"name": "example", "review": {"approval_checks": ["Approval count", "Required review"]}}
```

or at runtime:

```sh
metronome workstream set example --approval-checks "Approval count,Required review"
```

Names match a status context or check-run name exactly, including case.

### When the head is green

When the poller decides whether the head is green, it leaves listed checks out:

- If the other required checks are green and the listed checks are pending, the head is green.
  Metronome records `checks_completed` as a success and the slice moves to review, just as it would on a
  repository without approval statuses.
- A failing check that is not listed still makes the head red, with the usual rerun and rework handling.
  A failing listed check does not make the head red and does not start rework.
- If the only required checks are listed ones, the poller counts the remaining checks as it would on a
  repository with no required checks. If the head reports no checks other than listed ones, the head is
  green: Metronome records `checks_completed` as a success and the slice moves to review, rather than waiting
  with "no checks reported". A head that reports no checks at all still waits as before.
- If the required-check read is unavailable, the poller falls back to the full rollup for that round, as it
  always does. Listed checks then count, and a pending gate keeps the head pending until a later round reads
  the required checks.
- Team notices read the head's checks the same way. A team's `in_review` and `review_ready` notices go out
  while listed checks are pending, so they reach the person whose approval clears the gates. `checks_green`
  and `merge_ready` still wait for the full rollup.

### When a merge waits

Merge decisions still count the listed checks, so merging respects the repository's rules:

- **Merge ask and merge readiness:** while a listed check that GitHub requires is not green, the slice is not
  ready to merge. When no check is required, any listed check that is not green counts. The reason names the
  gates, for example `no longer ready: waiting on approval checks: Approval count, Required review`.
- **Auto-merge:** the live checks read just before a merge never leaves listed checks out, so a pending gate
  keeps the merge waiting.
- **`merge_pr`:** the manual merge reads the head's required checks without the setting, so a pending gate
  refuses the merge with `required checks are not green`.

On the human-review path, GitHub reports a PR with pending required statuses as `BLOCKED`. When the poller has
recorded pending approval gates, it treats that block as explained by the gates rather than refusing the review ask,
unless the PR also has an unresolved review conversation and its review decision does not ask for review, in which
case it still refuses with `PR is blocked for a reason other than required review`. The PR reaches `review_ready`
for team notices when its other checks turned green, read from the required-check data with the gates left out.

### Validation and display

Each name must be non-empty, at most 255 bytes, without surrounding whitespace or control characters, and listed
once, with at most 20 names. The CLI flag splits on commas, so it cannot set a name that contains a comma; use the
instance file for that. `--approval-checks ""` clears the list and `--inherit review.approval_checks` restores the
inherited value. With no `approval_checks`, every required check counts exactly as before.

`metronome workstream list` shows the setting in the review column as
`approval-checks:Approval count/Required review`. The web board shows it on the workstream's overview card and in
the workstream header, and `/v1/board` and `/v1/workstreams` return it as `review.approval_checks`.
