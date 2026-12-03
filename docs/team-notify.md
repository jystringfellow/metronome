# Tell a team about recorded pull requests

Configure `team_notify` with `teams`, a `route_command`, or both in the
[instance file](configuration.md#file-contract). Each routed repo has one owning team, which supplies
a channel, a mention, and a `since` timestamp.
The instance loop works without `github_poll`; it only considers identities Metronome has already
recorded in `pr_opened` or `pr_adopted`. It never reads unmapped repos or PRs first recorded before
the team's `since`. The cutoff is inclusive and uses Metronome's first recording time, not GitHub's
creation time. Recording a PR again does not reset that time.

Each round reads candidate PRs from GitHub and issues only open, non-draft PRs, even with failing or
missing checks. Drafts, including PRs that turn back into drafts, are held until a later read finds
them ready. A replaced PR can still be told if it remains open. A PR observed closed or merged is
recorded as ended; a merge recorded by Metronome also ends the slice's current PR. Ended is final:
an ended PR is never issued, even if it is later reopened. Missing or unreadable PRs are skipped
without adding them to carry; a round in which every candidate read fails reports a failure.

## Limit to workstreams

Set `team_notify.workstreams` to a nonempty list of unique workstream names, for example `["default"]`.
Names need not be declared in the instance file. Omit the field to consider every workstream. The same
filter applies to all teams and routes.

Scope follows the workstream recorded when the PR was last registered (`pr_opened`) or adopted
(`pr_adopted`), so recording the PR again can move it into or out of scope. The filter applies to repo
pages, carried PRs, and new candidates before sorting and limits. A PR outside scope does not trigger
an owning-team lookup, a GitHub read, a notice, or an ended or delivered record from this loop.

## Look up the owning team

Set `team_notify.route_command` to the argv of an operator-provided lookup command and
`team_notify.route_since` to a nonzero RFC 3339 timestamp. Both are required for command lookup.
The command can supply all routes without a `teams` list. If it returns a route for a repo, that
route overrides the file's team, channel and mention. Its cutoff is the later of `route_since`
and the route's optional `since`. A repo omitted from a successful report uses its file team and
that team's own cutoff, or is skipped if the file has no mapping.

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
or stored in events. Only repo and cutoff are sent for candidate filtering; the winning team name
is recorded on successful delivery, but its channel and mention stay local.

## Command input and report

`METRONOME_TEAM_NOTICES` names a JSON file with mode `0600` in a private temporary directory, removed
after the command exits. It contains a `notices` array, with one entry per issued PR:

```json
{
  "notices": [
    {
      "id": "t-3ae97e381354d5f78123dde8cabd22df927c0923e89c80ff693010f965eec631",
      "pr": "acme/app#42",
      "repo": "acme/app",
      "number": 42,
      "url": "https://github.com/acme/app/pull/42",
      "team": "example",
      "channel": "#example",
      "mention": "@example",
      "observed_at": "2026-12-03T08:00:00Z",
      "workstream": "default",
      "item_id": "I1",
      "ref": "ACME-1",
      "item_title": "Example work",
      "slice_id": "I1.1",
      "slice_title": "Example change"
    }
  ]
}
```

`pr` is `owner/name#number` with a lowercase repo; `id` is `t-` plus the SHA-256 hex of `pr`.
`url` is from GitHub and `observed_at` is when Metronome read that PR. The workstream, item and
slice fields identify the work associated with the PR. Channel and mention stay local to the
trusted command and never go into API requests, events, health or logs. Metronome strips inherited
credentials as it does for the [wait notifier](notify.md), discards stderr, and never logs stdout.

After delivery, exit successfully and write exactly one JSON object to stdout, with only the
`delivered` field. The array must name every issued `id` exactly once, in any order. Stdout over
1 MiB kills the command's process group. The loop does not record delivery if the command, report,
or record request fails. **Deduplicate by `id` in the adapter**, including when it sent a message but
Metronome did not record the acknowledgment. Report already-delivered IDs as delivered on retries.

The handoff boundary is each PR's own final GitHub read before the command starts, not the time
the command sends a message. The PR can become a draft or close after that read, so delivery may
still tell the team about a just-closed PR.

## Rotation and replay

The loop pages fresh eligible PRs by repo and PR number. Its cursor advances past fresh reads even
when they fail or the PR is a draft. A count- or byte-truncated page resumes at the next entry; the
cursor wraps only at exhaustion. Failed deliveries are carried first and re-read with the same IDs;
carry does not move the fresh cursor. After three failed carry retries, the loop drops carry so the
fresh scan can progress. Dropped PRs remain eligible for a later rotation if they are still pending.

Replay restores the registry, end states and acknowledgments, including for replaced PRs and PRs
whose slices were removed. Cursor and carry are in-memory; restart scans again but does not reissue
recorded notices. `pr_ended` and `pr_notices_recorded` are forward-only: an older binary cannot replay
these events. For rollback, [restore a pre-upgrade backup](operations.md).
