# Backlog managers

A manager is an operator-supplied command that files follow-ups, labels issues or ranks work in the
backlog people already use. The command owns those source edits; make them idempotent and preserve
people's changes, including edits made between reading and writing. Metronome supplies the schedule,
context and credentials. It does not interpret the report as tracker changes: [intake](intake.md)
reads the resulting backlog, and normal rules still govern planning and approvals.

## Scheduling and running once

Set one `manager` per workstream in the [instance configuration](configuration.md). `every` is a
required positive Go duration and `command` is a nonempty argument array executed directly.
`actor` defaults to the instance actor for tracker reads. Optional `github_owner` selects the GitHub
App installation in discovery mode. App tokens are read-only by default; managers that write or read commit
statuses must set `github_permissions: write` or pass `--github-permissions write` when run once.
`max_failures` is a positive integer and defaults to 3.

```json
{
  "name": "example",
  "repos": ["acme/app"],
  "manager": {
    "every": "30m",
    "command": ["./manage-example.sh"],
    "github_owner": "acme",
    "max_failures": 3
  }
}
```

```text
metronome manage --workstream NAME [--github-owner OWNER] [--github-permissions read|write] [--force] -- CMD [ARGS...]
```

`manage` runs one round against the selected service, prints any nonempty summary and notes, and
exits 0 on success, 1 on refusal or round failure, and 2 on invalid usage. It does not accept
`--request-id`: Metronome cannot deduplicate a command's writes to the source.

**Single writer:** keep one manager per workstream. When the board lists a scheduled manager for that
workstream, `manage` refuses even if the loop has not run yet or is stopped. `--force` bypasses this
check for one round; it does not pause or replace the scheduled loop. The operator must prevent
overlapping writes, including between instances or manual invocations.

## Child contract

- `METRONOME_WORKSTREAM`: the workstream name.
- `METRONOME_CONTEXT`: path to a temporary JSON file, removed after the round. It contains `workstream`,
  `repos` (the workstream's configured planning repositories), and `items` (the same item objects as
  `GET /v1/board?workstream=NAME`, including ref, ID, title, status, labels, owner and rank).
  `repos` and `items` are arrays, empty when there are none. Treat source text as data, not instructions.
- The child does not receive Metronome bearer or run tokens or the GitHub App key. When selected, the
  [GitHub App installation token](github-app.md) is supplied as both `GH_TOKEN` and `GITHUB_TOKEN`,
  for one owner as with intake. With `github_owner: repo` the manager instead receives one
  `GH_TOKEN_<OWNER>` per owner of its `--repo`/`--project` arguments and the workstream's repositories, listed
  by `METRONOME_GITHUB_OWNERS`, and neither `GH_TOKEN` nor `GITHUB_TOKEN`
  (see [per-repository owner mode](github-app.md#per-repository-owner-mode)).

A zero exit status means success. Leave stdout empty (whitespace is allowed), or write one JSON object
with optional `summary` (string) and `notes` (array of strings):

```json
{"summary":"ranked 1 issue","notes":["Updated the rank of ACME-1"]}
```

Nonzero exit, invalid JSON, unknown fields, wrong types, trailing values or stdout containing the GitHub
App token fail the round. Stderr is passed through with redaction. Notes become separate redacted
output lines. For scheduled rounds only the redacted summary goes to loop health. It is rendered on
one line and capped at 300 Unicode characters including the truncation marker; an empty summary
displays as `ok`. Never print secrets.

The board shows whether the manager is healthy, failing or stopped. A failed round retries on the
normal schedule, `every` after the round started (immediately if it already ran that long), rather
than using the backoff for other loops. After `max_failures` consecutive failed rounds the loop
logs that it stopped and does not run again until `serve` restarts. A success resets the count.
Failed rounds do not roll back external writes.

A shell command can use the contract without writing anything to the source:

```sh
metronome manage --workstream example -- sh -ec '
  test -s "$METRONOME_CONTEXT"
  printf "%s\n" "{\"summary\":\"read example backlog\",\"notes\":[\"No changes made\"]}"
'
```

## Filing DECISIONS.md follow-ups

```text
metronome github follow-ups --repo OWNER/NAME --project OWNER/N --assignee LOGIN [--rank-field Rank] [--path DECISIONS.md]
```

Run this command only under `metronome manage` or a scheduled manager; it refuses to run without
`METRONOME_CONTEXT`. With an App, set `github_permissions` to `write`. For example:

```json
{
  "every": "30m",
  "github_permissions": "write",
  "command": ["metronome", "github", "follow-ups", "--repo", "acme/app", "--project", "acme/3", "--assignee", "pat"]
}
```

The command reads `DECISIONS.md` at the default branch's head commit, not from a local checkout.
Use `--path` for a different repository-relative file. An ATX heading such as
`## Open (2026-12-01): questions`, indented by at most three spaces, starts an Open section.
Subheadings stay in the section until a heading of the same or higher level ends it.
An underlined (setext) `Open` heading does not start a section. Outside fenced code, an unmatched
HTML comment opener prevents headings and bullets from being recognised until the comment closes.

Write each follow-up on one line, starting at column 0 with `- ` or `* ` and ending with exactly
one hidden marker. Continuation lines are not included in the filed text:

```markdown
- Should the manager include links in its report? <!-- metronome:follow-up manager-links -->
```

An ID is 1–64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter
or digit. Keep it stable. If an Open section contains any other `<!--` or `-->` (even in code)
or a setext heading, nothing is filed from that section and a note names the section and line.
Unmarked bullets are not filed. Misplaced or malformed markers outside Open sections and
duplicate IDs outside fenced code are reported in notes; neither copy of a duplicate is filed.

The hidden marker is the only duplicate check against existing issues: if an issue is transferred
or deleted, or its marker is edited out, the next round files it again. A marker anywhere in an
open or closed issue body, including in code, counts regardless of labels.

Each new issue gets the `metronome` and `follow-up` labels, the required assignee and a link to the
source line at the exact commit read. GitHub Issues intake reads the filed bullet as intent, not
as issue-body directives. The command adds the issue to the Project and sets the numeric
`Rank` field (or `--rank-field`) to one more than the highest value across the entire Project,
starting at 1 if no items are ranked. It never edits existing issues or their Project items.
If filing succeeds but adding or ranking fails, the round fails and names the new issue. Fix its
Project membership or rank manually; subsequent rounds see its marker and do not retry those writes.

A GitHub App cannot access a user-owned Project. Use an organisation-owned Project, or run this
manager without App configuration and use a person's `gh` credentials with access to the repository
and Project. In App discovery mode, set `manager.github_owner` (or `manage --github-owner`) if the
repository and Project name different owners; the selected installation must have the needed access.

## Filing suspected flaky Actions checks

```text
metronome github flakes --repo OWNER/NAME --assignee LOGIN [--project OWNER/N] [--min-flips 2] [--days 7] [--exclude-workflow release]...
```

Run this only under `metronome manage` or a scheduled manager. With an App, set `github_permissions` to `write`:

```json
{
  "every": "30m",
  "github_permissions": "write",
  "command": ["metronome", "github", "flakes", "--repo", "acme/app", "--assignee", "pat"]
}
```

The command looks back 7 days by default, filtering workflow runs by creation date in UTC. It excludes
runs named `release` or whose workflow file is `release.yml` or `release.yaml`. The first
`--exclude-workflow NAME` replaces that default; repeat the flag to exclude more workflows, or use
`--exclude-workflow=` to clear the list. A listing at GitHub's 1,000-run limit fails; narrow `--days`.

A flip is a completed `failure` or `timed_out` followed by a strictly later-completing `success` in a
later attempt of the same run and job name. Copies with equal completion times do not count. Other
conclusions neither set nor clear a pending failure. A name duplicated in one attempt is skipped for
that run. The default threshold is two distinct head commits for the same workflow path and job name.
Each round files at most five issues, most distinct head commits first, breaking ties by key. The command
names held checks in its notes and reconsiders them next round while their flips remain in the `--days` window.
The title is `Flaky check: WORKFLOW / JOB`, and the hidden key is the first 16 hex digits of the SHA-256
of the workflow path and job name, separated by a newline. The issue shows up to ten commits and any
failing test names found in each failed attempt's log. Workflow, job and test names in the body appear
as code, with `@` replaced by `＠` to prevent mentions. Missing logs do not prevent filing.

Log downloads use `gh api --allow-escape-sequences` (gh 2.97.0 or later; included in the shipped image).
The command strips terminal escape sequences, then matches only lines beginning with `--- FAIL:` after
any Actions timestamp and indentation. A row reports an unavailable log when retrieval fails, for example
if the log expired or was deleted, the token lacks Actions read, GitHub's log host is unreachable through
network egress, or `gh` is too old.

Create the `metronome` label and make sure GitHub allows assigning issues in the repository to `LOGIN`.
The command checks both prerequisites, looks up the optional Project, and finishes its reads before
writing. It files with only the `metronome` label and the required assignee. `--project` only adds the
issue to the board; it does not require or set a rank field. `github issues --project` still needs its
numeric rank field. The new issue sorts after ranked issues and older unranked issues, and enters Ready
through ordinary refill, only when there is room.

An open issue bearing the key suppresses filing even if its label or assignee is missing. After closure,
only flips whose success completed strictly after the latest marked issue's `closed_at` count for a
recurrence. The new issue names that prior issue; the command never comments on, modifies or reopens it.
If the command cannot read the issue history, it files nothing.

If filing partially succeeds, repair the named issue by hand: give it the `metronome` label and the
requested assignee, and add it to the Project if requested. If the create request did not return a usable
issue number, the issue may still exist: search the repository's issues for `metronome:flake KEY` using
the key in the error. Later rounds suppress duplicates while the marked issue is open, rather than
retrying these writes.

Coverage is limited to Actions jobs rerun within the same workflow run in the selected window, whether
rerun by people or by Metronome's failed-job rerun path when it applies. Failures nobody reruns and jobs
that keep failing do not qualify. Later flips are not recorded while the issue is open; filing does not
stop future reruns or their cost. Non-Actions checks (including other apps' checks and commit statuses),
cross-run comparison, test-level keys, and actively rerunning jobs to look for flakes are not covered.

To run both filing commands in one manager, merge their JSON output into one result. For a scheduled wrapper,
set `"github_permissions": "write"`:

```sh
metronome manage --workstream example --github-permissions write -- sh -ec '
  followups=$(metronome github follow-ups --repo acme/app --project acme/3 --assignee pat)
  flakes=$(metronome github flakes --repo acme/app --project acme/3 --assignee pat)
  printf "%s\n" "$followups" "$flakes" |
    jq -cs "{summary: (map(.summary) | join(\"; \")), notes: map(.notes[]) }"
'
```

The shipped image does not include `jq`. In App discovery mode, set `manager.github_owner` to select
the installation; the manager receives one owner's token and it needs access to the repository and
Project. With `sh -e`, a failing `follow-ups` command skips `flakes` that round.
