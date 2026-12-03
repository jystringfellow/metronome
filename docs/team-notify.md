# Tell a team about recorded pull requests

Configure `teams` and `team_notify` together in the [instance file](configuration.md#file-contract).
Each routed repo has one owning team, which supplies a channel, a mention, and a `since` timestamp.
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
