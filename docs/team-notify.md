# Tell a team about recorded pull requests

Configure `team_notify` with `teams`, a `route_command`, or both in the
[instance file](configuration.md#file-contract). Each routed repo has one owning team, which supplies
a channel, a mention, and a `since` timestamp.
The instance loop works without `github_poll`; it only considers identities Metronome has already
recorded in `pr_opened` or `pr_adopted`. It never reads unmapped repos or PRs first recorded before
the team's `since`. The cutoff is inclusive and uses Metronome's first recording time, not GitHub's
creation time. Recording a PR again does not reset that time.

By default (legacy mode), each round reads candidate PRs from GitHub and issues only open, non-draft PRs, even with failing or
missing checks. Drafts, including PRs that turn back into drafts, are held until a later read finds
them ready. A replaced PR can still be told if it remains open. A PR observed closed or merged is
recorded as ended; a merge recorded by Metronome also ends the slice's current PR. Ended is final:
an ended PR is never issued, even if it is later reopened. Missing or unreadable PRs are skipped
without adding them to carry; a round in which every candidate read fails reports a failure.

## Stages

Setting `team_notify.stages`, `per_head`, `stages_since`, `report_version: 2`, `route_paths: true`, or any
`teams[].stages` opts into staged mode. The winning team's entry by name overrides the default
`team_notify.stages`, which defaults to `["ready"]`. With a `route_command`, add a stage-only entry such as
`{"name":"example","stages":["checks_green","merged"]}`. It supplies no repo mapping, destination,
or cutoff and shares the name space with repo teams.

- To ping when a PR is opened for review, set `"stages":["ready"]`.
- To ping when ready for human review, set `"stages":["review_ready"]` and configure the workstream's
  `review.required_ai_reviewers`.
- To send both, in thread, set `"stages":["ready","review_ready"]` and `"report_version":2`.
- To tell the team when checks go green and again when the PR merges, set
  `"stages":["checks_green","merged"]`. Add `"per_head":true` to allow another checks notice on a new head.

Lists must be nonempty, without duplicates, with non-terminal stages in the order shown and
optional `merged` and `closed` after them (in either order):

| Stage | Reached when | Reach time |
| --- | --- | --- |
| `ready` | The live PR is open and not a draft | Unknown |
| `checks_green` | Ready and the live head's check rollup succeeds | Latest completion among the latest rollup runs; unknown if any time is missing |
| `in_review` | Current open non-draft PR and head admitted by the poller's ready-for-review hold, with live required checks green | Qualifying `pr_ready_for_review` event (`InReviewAt`) |
| `review_ready` | Green live rollup and the [human-review readiness gate](runners.md#human-review-readiness) is Ready for the current tracked PR and head | Latest of checks green, qualifying required-review submissions on the head, and all review thread comments, including replies and resolved threads |
| `approved` | Ready and Metronome's current slice PR is approved on the live head | The `pr_approved` event for that approval |
| `merge_ready` | Approved, with an open merge ask, green live checks, not conflicting, and neither dirty nor behind | When the merge ask was raised |
| `merged`, `closed` | The live non-draft PR is merged or closed | GitHub's `mergedAt` or `closedAt` |

Approval is Metronome's decision, not GitHub's review decision. The GitHub poller normally raises
the merge ask after the engine's merge gates pass. The notice loop checks that the ask is still
open, the live rollup is green and GitHub does not report a conflict, dirty state or behind state;
it does not run the merge gate itself.
The rollup uses `completedAt` for check runs and the reported timestamp for status contexts.
`review_ready` never reaches with an empty required AI reviewer list or unknown review evidence. It does
not depend on an existing review ask or on who could receive one. The notifier reads activity without
recording poll commands, replies, or asks. When `checks_green` and `review_ready` first reach together,
only `review_ready` is told if both are configured. If `review_ready` is unknown, a configured lower
stage can still be told unless the workstream's activity policy holds it.

Use `in_review` to tell the team when the slice actually enters review, even with no required AI reviewers.
Unlike `ready`, it waits for green checks and the hold: complete activity, no unanswered trusted thread
and posted pending replies. The built-in poller submits `review_hold_gen` after the hold clears; the
generation fence is a caller contract, not authentication or an independent activity check. A fenced
`pr_ready_for_review` records optional `after_hold: true`. Unfenced operator `ready-for-review`, synthetic
merge catch-up, unheld `rework-fixed` and direct pushes already in review do not qualify.
Admission persists through same-head approval, review rework and red-then-green reruns. This includes
admission followed immediately by review rework in the same poll, before the notifier runs. The notifier
still requires an open non-draft PR, matching head and live green checks, using a cached `RequiredChecks`
read per snapshot (shared across path-routed teams and fresh on confirmation), falling back to the full
rollup on unavailable or failed reads. Passing required checks permit optional failures.
`review_ready` still requires a green full rollup. With default `review.ready_requires: checks`, admission
does not require notifier activity or board reads.

The registered workstream's `review.ready_requires` applies to all non-terminal notices in both modes.
The default `checks` adds no activity requirement and does not make `ready` wait for green checks.
`complete_activity` holds until GitHub returns complete review activity on the live head with a known
viewer. `no_open_threads` additionally holds for applicable pending replies and trusted unanswered review
threads under the same rules as review admission, including outdated threads. Answered and resolved threads
do not hold a notice. Neither option enables staged mode or delays `merged` and `closed` notices.

The loop considers only the highest configured non-terminal stage that has been reached. It must
not be passed, and the loop never fills in stages below the highest stage already told to that team.
With `per_head`, the loop can repeat `checks_green`, `in_review` and `review_ready` on a new head, but a receipt
still blocks all lower stages on every head. Each terminal stage can be told once per PR and team, independently
of the non-terminal floor. A terminal live read never yields a non-terminal notice.
For `in_review`, a new head must pass the hold again, such as after runner rework submission or approval
withdrawal on a new head. Closed current PRs remain watched for eligible reopen notices and per-head repeats.
The same head is not told twice; a higher-stage receipt blocks later `in_review` notices across heads.

Use the nonzero RFC 3339 `stages_since` cutoff to skip stages reached before it. When the reach
time is unknown, the fallback is the PR's first recording time. `review_ready` time is a lower bound,
not the time it became ready: a thread resolution or a base change can make the PR ready later. If any
required timestamp is missing, use the first-recording fallback; having no threads is not missing a
timestamp. A pre-cutoff PR's `ready` stage is treated as passed even if it leaves draft after the cutoff. Passed stages do not
raise the floor. This is separate from the route's `since` cutoff, which still filters identities.
For `in_review`, the qualifying admission event time (`InReviewAt`) is inclusive at the cutoff.

The loop reads each candidate once per visit. It revisits open PRs while a configured receipt may
still be owed (including for terminal stages or per-head notices). A closed PR stays in rotation while
a receipt is owed; stages other than `closed` require that the slice still names the PR, the slice
hasn't merged, and the item hasn't been dropped. Closed drafts are never told `closed`. A live open
read clears a closed end, including on the same head, and notices resume above the previous floor.
Recorded PR updates don't reopen a PR. A live or recorded merge can upgrade a closed end; merged
ends are final and are eligible only for an outstanding `merged` receipt within the cutoff.
A recorded merge reach takes precedence over the first end observation. Outside path mode, if
there is no merge reach timestamp, an observation that the PR had already merged before the cutoff
is enough to skip a live read. Use the merge event's time if available, not an earlier close.
An observation at or after the cutoff does not prove when the PR merged: read GitHub's `mergedAt`,
falling back to first registration if the read has no reach time. Staged discovery also recognizes
recorded merges after legacy closes without changing legacy eligibility or replay of the legacy notice fields.
Repo lookup can return a conservative superset before the winning team is known. It may rerun the
route command for fully told repos, but it does not trigger GitHub PR reads when no receipt is owed.

## Limit to workstreams

Set `team_notify.workstreams` to a nonempty list of unique workstream names, for example `["default"]`.
Names need not be declared in the instance file. Omit the field to consider every workstream. The same
filter applies to all teams and routes. Setting `workstreams` alone does not switch to staged mode.

Scope follows the workstream recorded when the PR was last registered (`pr_opened`) or adopted
(`pr_adopted`), so recording the PR again can move it into or out of scope. The filter applies to repo
pages, carried PRs, and new candidates before sorting and limits. A PR outside scope does not trigger
an owning-team lookup, a GitHub read, or a new notice or end record from this loop.
In staged mode the scope also governs revisits of closed PRs: a PR outside scope is not revisited for
reopen or terminal stages; receipts already delivered are still recorded.

## Look up the owning team

Set `team_notify.route_command` to the argv of an operator-provided lookup command and
`team_notify.route_since` to a nonzero RFC 3339 timestamp. Both are required for command lookup.
The command can supply all routes without a `teams` list. If it returns a route for a repo, that
route overrides the file's team, channel and mention. Its cutoff is the later of `route_since`
and the route's optional `since`. A repo omitted from a successful report uses its file team and
that team's own cutoff, or is skipped if the file has no mapping, subject to active gaps
described below.

`METRONOME_REPOS` names a JSON file containing `{"repos":["acme/app"]}`. The repo list is sorted,
deduplicated and lowercase. It includes the current page's repos and any carried PRs' repos.
The file has mode `0600` in a private temporary directory removed after lookup. Metronome strips
inherited credentials and discards stderr, as for the notice command.

Exit successfully and write exactly one UTF-8 JSON object to stdout, under 1 MiB:

```json
{"routes":[{"repo":"acme/app","team":"example","channel":"#example","mention":"@example","since":"2026-12-03T07:00:00Z"}]}
```

`routes` must be an array, which may be empty. Each asked repo may appear at most once, regardless
of case. `repo`, `team`, `channel` and `mention` are required and follow the instance file's repo,
name and destination rules. `since`, if present, must be a nonzero RFC 3339 string. Unknown and
duplicate fields are invalid; overflow kills the command's process group.

Each round looks up at most 200 fresh repos, sorted by repo, with pending PRs first recorded at
or after the earliest of `route_since` and any file team's `since`. The loop checks those PRs against
their winning routes' cutoffs. It re-fetches the same repo page and resumes after its PR cursor
until that page is consumed, then advances the repo cursor. An unmapped page costs one round;
the scan wraps after the last page. Carry alone does not advance the PR cursor.

A failed command or invalid report fails the round closed: no PRs are issued or recorded, no
file fallback is used, and carry and both cursors stay unchanged. Route stdout is never logged
or stored in events. Legacy candidate filtering sends only repo and cutoff. Staged filtering also
sends the winning team and its stages. The winning team name is recorded on delivery, but its
channel and mention stay local.

### Route by changed paths

Set `team_notify.route_paths: true` to route individual PRs, for example using CODEOWNERS-style
prefix rules. It requires `route_command` and opts into staged mode (default stage: `ready`).
Omission or `false` keeps the repo-only input and report. For example, a router can use these owner rules:

```text
/services/ @acme/services-owners
/ui/       @acme/ui-owners
```

Map each owner to a configured destination: `@acme/services-owners` to `services` in `#services`
and `@acme/ui-owners` to `frontend` in `#frontend`. Match the rules against each repository-relative
path and collect the distinct destination teams. Multiple matches for the same team produce one entry;
a PR touching both directories produces two. If `paths_truncated` is true, an unmatched rule may still
match a path beyond the supplied prefix.

```json
{
  "repos": ["acme/app"],
  "prs": [{
    "pr": "acme/app#42",
    "repo": "acme/app",
    "number": 42,
    "head_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
    "base_sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
    "base_ref": "main",
    "workstream": "default",
    "item": "I42",
    "ref": "acme/app#12",
    "owner": "team",
    "source_owner": "pat",
    "paths": ["services/catalog.go", "ui/catalog.ts"],
    "paths_truncated": false
  }]
}
```

`base_ref` names the base branch; it must be nonempty and unchanged on confirmation.
The keys `workstream`, `item`, `ref`, `owner`, and `source_owner` carry the registered workstream,
linked item ID, ref, effective owner and last source-reported owner. All six metadata keys are always
present, including `base_ref`. A defaulted owner has an empty `source_owner`; unlinked PRs have
empty `ref`, `owner`, and `source_owner` (and no linked `item`). Manual reassignment changes
`owner` independently of `source_owner`.

The private `METRONOME_REPOS` file includes only successfully read PRs that need routing, sorted
by repo and PR number. The repo list also permits repo defaults for the requested repos. The
router returns one complete report, for example:

```json
{
  "routes": [{"repo":"acme/app","team":"example","channel":"#example","mention":"@example"}],
  "pr_routes": [{
    "pr": "acme/app#42",
    "teams": [
      {"team":"services","channel":"#services","mention":"@services"},
      {"team":"frontend","channel":"#frontend","mention":"@frontend","since":"2026-12-03T07:00:00Z"}
    ]
  }]
}
```

`routes` remains required. `pr_routes` may be omitted or empty, but not null. Each canonical PR in
the input's `prs` list can appear once, with either 1–10 unique team names or an explicit
`"unroutable": {"reason": "No owner"}` entry instead of `teams`, or a temporary gap or retry
[described below](#per-entry-gaps-and-retries). An explicit unroutable entry
suppresses both repo and file fallback. Reasons must be 1–256 UTF-8 bytes without surrounding
whitespace, control characters, Unicode line separators or run tokens. The reason is stored verbatim
in `pr_routed`, readable through `/v1/events` without board redaction; never include secrets,
filenames or private destinations. A route for a PR whose read
failed confirmation invalidates the whole report, even if the PR's repo is in `repos`.
Each team entry uses the repo route's destination,
name and optional cutoff rules, without a `repo` field. Neither stages nor workstreams belong in
the report. An explicit PR entry replaces the whole fallback list; an omitted PR uses the reported
repo route, then any stored repo gap, then the file team if neither was reported or stored.
A stored repo gap blocks file fallback even when later reports omit that repo; an explicit
PR route still wins. A fresh successful repo route also precedes a stored repo gap. The later of `route_since` and each
reported entry's optional `since` filters first registration; the file team uses its own cutoff.
Each selected team uses its named `teams[]` stage override, or the instance's stages. Malformed
reports leave end/reopen state, markers, notices, carry and both cursors untouched.

GitHub's [list-files endpoint](https://docs.github.com/en/rest/pulls/pulls#list-pull-requests-files)
allows up to 100 files per page and returns up to 3,000 files total. Metronome requests 100 per page,
reads at most three pages and keeps at most 300 filenames or 64 KiB for the encoded `paths` JSON array,
including escaping and separators. Paths are kept in GitHub's order without splitting a filename.
`paths_truncated` is set when a limit excludes filenames. A complete list that fits exactly is not
truncated. If a short final page fits exactly but lists fewer files than `changedFiles`, the read
fails: no filename was excluded by the cap. A failed or malformed page
(including a duplicated filename), missing revision metadata, or an uncapped list shorter than
GitHub's `changedFiles` on either read skips that PR without carry or fallback. A second PR
read must agree on both head and base, including when the list is empty or capped; its state and
checks drive the notice. Metronome does not log or persist paths, route stdout or destinations.

The loop stores a `pr_routed` marker with `{pr,head,base,teams:[names]}` after a valid lookup,
adding `unroutable:{reason:...}` only for explicit unroutable outcomes with zero teams.
The board shows active unroutable PRs and the head/base SHAs of their last successful routing.
If a newer revision fails routing, the loop fails and the previous marker and its provenance stay
visible until successful replacement or observed close/merge. Retargeting to another branch at
the same base SHA may not trigger routing because markers are keyed on the SHA pair.
The bounded health preview shows up to 20 reasons; use web **Show more**,
`metronome board --all-unroutable`, or `GET /v1/team-notify/unroutable` (`limit` and `after` cursor)
to page through all active reasons, including after restart. The endpoint accepts signed-in bearer
identities and board sessions, rejects run tokens, and permits anonymous reads only when enabled.
Reasons are visible on board and health surfaces, including to those anonymous readers.

A CODEOWNERS router can select the rules from the PR's `base_ref` at `base_sha`, match changed
paths against those rules, and return distinct owning teams. If `paths_truncated` is true,
do not conclude no owner from the prefix alone. For a complete list without an owner, return
the following complete report rather than including filenames:

```json
{"routes":[],"pr_routes":[{"pr":"acme/app#42","unroutable":{"reason":"No owning team"}}]}
```

The router must keep `routes` even when only reporting unroutable PRs. An empty `teams` list is
valid in the durable marker, meaning evaluated with no eligible destination; it is invalid in an
explicit router entry. The marker is not a receipt;
it records all eligible teams, including teams whose notices have not fit in the batch. A visit
with unchanged head and base and no reached stage owed for any marked team skips files and the
router for that PR. Routing adds up to three file pages and one confirmation PR read to the normal
visit. All PRs that need routing share one router invocation per round.
If stage evaluation needs review evidence, teams share that evidence for the same snapshot; the
confirmation read after files starts a new evaluation. Mapping edits alone are not picked up on a settled
revision; a new eligible stage or a revision change triggers lookup on a later visit.

Discovery uses the earliest of `route_since` and the file teams' cutoffs, including for repos with
no known route. The local candidates request uses a `repos` allowlist instead of `routes`; the
two fields cannot appear together. Carried PRs outside the fresh repo page must be explicitly
allowed by `carry_repos`, which cannot add fresh work or move the fresh cursor. The same discovery
cutoff applies to both. Open PRs remain candidates, even after notices are complete.
An ended PR needs a live read until its end revision has been routed and each marked team's
matching terminal stage is told, passed or not configured. The cutoff uses the live end timestamp,
falling back to first registration, never the time Metronome observed the end. A `closed` notice does not
satisfy `merged`. After `closed` is settled, the loop watches a current PR only if a team in the
marker can still receive a later stage on reopen, repeat `checks_green`, `in_review` or `review_ready` on a new head with
`per_head`, or receive `merged`. An unrelated team's configuration does not keep the PR in the
scan. A same-revision reopen with no stage owed needs only the normal PR read. A final settled
merge leaves the scan, including after restart.

A round issues at most `min(batch, 100)` `(PR, team, stage)` tuples: carry first, then fresh PRs,
ordered within each group by repo, PR number and team name. Unissued tuples spill into carry without
using the three failed-delivery retries. A carry page that stops early preserves its unvisited tail,
not entries skipped before the last returned candidate. Once the page reaches fresh work or is
exhausted, skipped entries are dropped. If the receipt write fails after delivery, the next round
only retries the exact receipts without replacing spill. Restart reconstructs remaining work from
the registry, markers and receipts. If a restart occurs before receipt recovery, the loop may
reissue the same notice IDs; adapters must deduplicate by ID and acknowledge already delivered IDs.

## Command input and report

`METRONOME_TEAM_NOTICES` names a JSON file with mode `0600` in a private temporary directory, removed
after the command exits. It contains a `notices` array, with one entry per issued notice:

```json
{
  "notices": [
    {
      "id": "t-3ae97e381354d5f78123dde8cabd22df927c0923e89c80ff693010f965eec631",
      "pr": "acme/app#42",
      "repo": "acme/app",
      "number": 42,
      "url": "https://github.com/acme/app/pull/42",
      "title": "Example PR",
      "author": "app/example-bot",
      "author_is_bot": true,
      "team": "example",
      "channel": "#example",
      "mention": "@example",
      "observed_at": "2026-12-03T08:00:00Z",
      "workstream": "default",
      "item_id": "I1",
      "ref": "ACME-1",
      "item_title": "Example work",
      "item_owner": "pat",
      "source_owner": "team",
      "slice_id": "I1.1",
      "slice_title": "Example change",
      "head_sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    }
  ]
}
```

`pr` is `owner/name#number` with a lowercase repo; the legacy `id` is `t-` plus the SHA-256 hex of `pr`.
Stage notices add `stage` and optionally `thread`. Their `id` hashes `pr|team|stage|key_head` with the same
prefix; `key_head` is the live head for per-head `checks_green`, `in_review` and `review_ready` and empty otherwise.
`url` is from GitHub and `observed_at` is when Metronome read that PR. The workstream, item and
slice fields identify the work associated with the PR. Channel and mention stay local to the
trusted command and never go into API requests, events, health or logs. Metronome strips inherited
credentials as it does for the [wait notifier](notify.md), discards stderr, and never logs stdout.

Both legacy and staged notices always include `title` (PR title), `author` (GitHub login),
`author_is_bot` (the `gh` bot flag or a `[bot]` login suffix), `item_owner` (current tracker owner),
`source_owner` (last source-reported owner), and `head_sha` (observed PR head). Unknown values are
empty strings or `false`. Real `gh` bot logins such as `app/example-bot` stay verbatim; the missing-author
export `app/` becomes an empty author with a false bot flag. Legacy heads pass through without validation;
staged heads must be valid. Owner metadata shares the existing candidate budget, so oversized candidates
are skipped rather than returning partial metadata.

After delivery, exit successfully and write exactly one JSON object to stdout, with only the
`delivered` field. With `report_version: 1` (the default), delivered entries are ID strings.
Either version also accepts explicit gap and retry objects described below.
With `report_version: 2`, it contains objects with a required `id` and an optional `thread`:
`{"delivered":[{"id":"…","thread":"…"},{"id":"…"}]}`. Either version must name every issued
ID exactly once, in any order. A thread is an opaque, nonempty UTF-8 string, at most 512 bytes,
with no control characters. An invalid report (including unknown fields in v2) records no
receipts and leaves the PRs in carry for retry. Stdout over 1 MiB kills the command's process group.

The first thread recorded for a PR and team wins, survives reopen, and is passed as `thread` in
later staged notices for that PR and team. With `route_paths` and v2 reports combined, each team
on the PR gets only its own thread; thread handles never go to `route_command` or into `pr_routed`.
Later reported handles are ignored; if no thread is
stored, the input field is omitted. The field is available to the trusted command and in the
in-process candidates response, but is redacted from the events feed and record response and
never appears in Metronome's logs, summaries or health output.

For example, configure `"stages":["ready","checks_green"]` and `"report_version":2`. When
`ready` is issued before checks go green, the adapter posts a top-level message and reports:

```json
{"delivered":[{"id":"t-bd6e0cc3b6be69b12897cb7eed62a4eff4319b0d168d9a7dd320d4cfb59264d3","thread":"example-thread-42"}]}
```

After checks go green, the adapter receives a notice like this (showing only the relevant fields)
and posts in the existing thread:

```json
{"notices":[{"id":"t-3a5c103706073b72b1270614ae3cc8320668cf8e30c1fee35d24c2382c652cdf","pr":"acme/app#42","stage":"checks_green","thread":"example-thread-42"}]}
```

If a staged record request fails, the loop retries those receipts, including their threads,
before looking up routes or issuing anything new. A staged receipt remains valid if the PR ends
or changes after the live read; it stores both the receipt's key and the head told on. Pending
receipts live in memory. If Metronome restarts before the receipt is durably recorded, it loses
the pending thread. If the PR has moved to a later stage, the next notice arrives without that
thread; the adapter can start a new thread or post a top-level message. Legacy mode retries
delivery as before. **Deduplicate by `id` in the adapter**, including when it sent a message but
Metronome did not record the acknowledgment. Report already-delivered IDs as delivered on retries.

The handoff boundary is each PR's own final GitHub read before the command starts, not the time
the command sends a message. The PR can become a draft or close after that read, so delivery may
still tell the team about a just-closed PR.

## Per-entry gaps and retries

A successfully validated route or delivery report may mark individual entries instead of
failing the whole round. Other entries continue normally. For repo routing:

```json
{"routes":[{"repo":"acme/app","gap":{"reason":"No owning team configured"}},{"repo":"acme/other","retry":{"reason":"Lookup temporarily unavailable"}}]}
```

With `route_paths`, the same forms apply to confirmed PR identities in `pr_routes`:

```json
{"routes":[],"pr_routes":[{"pr":"acme/app#42","gap":{"reason":"Ownership needs review"}},{"pr":"acme/app#43","retry":{"reason":"Lookup temporarily unavailable"}}]}
```

These entries contain exactly `repo` or `pr` and one of `gap` or `retry`. They cannot include
teams, destinations, cutoffs or `unroutable`, or both outcomes. A PR entry chooses exactly one
of `teams`, durable `unroutable`, temporary `gap`, or `retry`; different entries can use different
kinds in the same report. Unlike durable `unroutable`, temporary gaps and retries are not stored
in `pr_routed` and do not survive restart. The durable unroutable preview and temporary gap list
remain independent health surfaces. An explicit outcome suppresses fallback for
that entry. Gapped and retryable PR routes produce neither a `pr_routed` marker nor an empty
route observation. An all-gap or all-retry page is a successful round and consumes fresh scan
progress. Omissions remain intentional fallback requests, rather than gaps. Unknown repos,
unasked or unconfirmed PRs, duplicate identities (including across outcome kinds), malformed
JSON and oversized output still invalidate the entire report. No new route outcomes, gaps,
retries, receipts, carry or cursors are applied from an invalid route report. Previously
pending receipt recovery and clock-driven expiry still run before lookup.

Delivery reports keep the single `delivered` array. Every issued ID must appear exactly once
across delivery, gap and retry entries. For version 1:

```json
{"delivered":["t-delivered",{"id":"t-gap","gap":{"reason":"Destination needs review"}},{"id":"t-retry","retry":{"reason":"Delivery temporarily unavailable"}}]}
```

For version 2, use a receipt object for successful deliveries:

```json
{"delivered":[{"id":"t-delivered","thread":"example-thread"},{"id":"t-gap","gap":{"reason":"Destination needs review"}},{"id":"t-retry","retry":{"reason":"Delivery temporarily unavailable"}}]}
```

Version 1 objects must be gap or retry outcomes and cannot include threads. Version 2 requires
objects and allows optional threads only on successful receipts. Unknown, duplicate or missing
IDs, extra fields and malformed reasons invalidate the whole delivery report: no partial receipts
or explicit gaps are recorded, and ordinary failure carry is retained. Only successfully delivered
receipts go to `/v1/team-notify/record`; zero delivered entries cause no record call. On a staged
record failure, pending recovery replays only those exact delivered receipts and their threads.
Retryable notices retain their counters and issue on their next eligible delivery round, without
reissuing recovered deliveries. Wait and personal-rule reports retain their existing contracts.

Each `gap` or `retry` value is exactly `{"reason":"…"}`. Reasons must be nonempty, trimmed,
valid UTF-8, 1–256 bytes, with no Unicode control characters. Duplicate or unknown fields, null,
wrong types and malformed surrogate escapes are invalid. Trusted adapters **must supply safe-to-display
reasons**: use a short explanation, never raw stdout/stderr, credentials, destinations, thread handles
or changed paths. Health masks captured configured connector bearers, including short bearers
and values loaded from secret files, in both structured gap reasons and summaries. Full tokens
and longer secrets are masked before short bearers; existing redaction markers remain intact. Known-token
redaction and control stripping in health are defense in depth, not permission to include sensitive
adapter data.

A repo route gap suppresses the repo for 24 hours, using TTL only; a new PR head cannot clear it.
A PR route gap suppresses that PR; a delivery gap suppresses only that notice ID, leaving another
eligible team or stage on the same PR/head eligible. PR and delivery gaps expire after 24 hours,
or earlier when a valid live PR read proves a different nonempty valid head SHA. Failed or invalid
reads, an empty head and a base-only change cannot clear a gap. The loop continues minimal live
reads for head expiry. Legacy notice payloads keep their existing `head_sha` pass-through contract;
gap lifecycle tracks the live head internally, independently of serialized notice metadata. Expiry
makes routing or delivery eligible again, including on an unchanged head after the TTL.

Explicit retries get three retry opportunities after their initial outcome. Only issuing the
entry spends an opportunity. A still-retryable entry is then promoted to an active gap of the
same scope, with its last reason and normal expiry. Ordinary unmarked failures keep the existing
bounded carry behavior. Repo retries are included in the same atomic lookup as fresh and carried
repos, even behind the cursor or outside the fresh page. Once resolved, their PRs drain through
candidate exhaustion with a separate cursor. Delivery retries preserve their entries and counters
while a repo temporarily has no route, including all-excluded rounds. Retained keys are validated
in `/repos` requests of at most 100 keys, then filtered to routed repos before the candidates
request is capped, so an unrouted prefix cannot hide eligible retries behind the cursor. Ordinary
failure carry keeps its per-PR attempt count while another repo drains; unvisited keys do not
spend attempts. Resolved route retries are cleared on intentional omission without a mapping,
and path-route retries survive transient read skips. Deferred explicit delivery retries retire on
registry eligibility loss or after 24 hours; merged carry requests never exceed 100 PR keys.

Gaps, retry bookkeeping, carry and cursors live in memory and clear on serve restart. No new flow
events store temporary gap or retry reasons. The authoritative visibility is `GET /v1/board`'s structured
`LoopStatus.Gaps` (`gaps` in JSON, also available through `metronome board --json`), across healthy,
failing and stopped loops. Entries contain kind (`repo_route`, `pr_route`, `delivery`), target,
reason, optional head, recorded time and expiry. The health snapshot filters expired entries using
the live clock, even when a stopped loop never runs another round. Empty gaps are omitted; the
published list is deterministically sorted and capped at 100 without limiting internal suppression.
Healthy `LoopStatus.Summary` adds a bounded target/reason preview after the normal count. Summary
is a last-round display and can be stale; use structured gaps for current expiry. No UI rebuild is
needed to consume the JSON surface.

## Rotation and replay

The notice command (not the route command) receives `METRONOME_NOTICE_STATE`, a private 0600
file in its 0700 input directory. It starts empty and holds the exact UTF-8 text from the last
committed state update, shared across all team notice modes. State may contain tabs and newlines,
but not NUL bytes, and is capped at 256 KiB. Replace the file atomically with a regular file in
the same directory, or truncate it to clear the durable state. Missing files, symlinks, non-regular
files and invalid or oversized text are refused. The runner reads the original directory even if
its pathname has been replaced. A pathname swap alone is not a refusal: valid unchanged state in
that original directory is accepted without a state update. Missing or invalid state there is refused,
even if the replacement directory contains valid state; replacement-directory contents are never read.

State commits alongside receipts only after a successful command and valid report, with no known
round or record failure. In a mixed delivered/gap/retry report, only delivered entries produce
receipts; valid gap/retry entries do not prevent that state update. Zero delivered entries skip
`/record` entirely and cannot commit state. Invalid reports retain previous state and apply no
explicit delivery outcomes. Unchanged state produces no state event. Refused state preserves the previous
value, records valid receipts and marks loop health failing without exposing the state. A transient
record failure leaves staged receipts pending in process memory; retry records receipts without state.
Restart loses uncommitted pending receipts. State can therefore lag actual deliveries: deduplicate by
notice ID even when state is stale. If a commit succeeded but its acknowledgment was lost, replay
restores both committed receipts and state; an uncertain acknowledgment is not a known pre-commit failure.
Never put credentials in state. HTTP event and record responses redact state updates, but the local-only
state endpoint returns the value and raw events, backups and migrations retain it. The
`team_notice_state_updated` event is forward-only, and is written only when changed state commits.

The loop pages fresh eligible PRs by repo and PR number. Its cursor advances past fresh reads even
when they fail or the PR is a draft. A count- or byte-truncated page resumes at the next entry; the
cursor wraps only at exhaustion. Failed deliveries are carried first and re-read with the same IDs;
carry does not move the fresh cursor. After three failed carry retries, the loop drops carry so the
fresh scan can progress. Dropped PRs remain eligible for a later rotation if they are still pending.

Replay restores the registry, end states, acknowledgments and recorded threads, including for
replaced PRs and PRs whose slices were removed. Cursor and carry are in-memory; restart scans again but does not reissue
recorded notices. A legacy receipt counts as `ready` for the team in the event; switching back to
legacy mode does not reissue a PR with a staged receipt. Turning `per_head` off counts any checks
receipt; turning it on counts an old empty-key receipt only for its recorded head. `pr_ended`,
`pr_notices_recorded`, `pr_stage_notices_recorded`, `pr_reopened` and `pr_routed` are forward-only, as are the
staged fields on `pr_ended` and `thread` on `pr_stage_notices_recorded`. Older binaries that
predate v2 reports reject receipts containing `thread` on replay. For rollback,
[restore a pre-upgrade backup](operations.md).
Older `pr_ready_for_review` events without `after_hold` replay without qualifying admission evidence;
they do not trigger retrospective notices. `pr_stage_notices_recorded` receipts for `in_review` are
forward-only for binaries that do not recognize the stage. Existing v2 thread and per-head receipt
toggle rules apply to `in_review` as to the other per-head stages.
