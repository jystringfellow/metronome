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
App installation in discovery mode. `max_failures` is a positive integer and defaults to 3.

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
metronome manage --workstream NAME [--github-owner OWNER] [--force] -- CMD [ARGS...]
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
  for one owner as with intake.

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
`METRONOME_CONTEXT`. For example, set the workstream's `manager.command` to:

```json
["metronome", "github", "follow-ups", "--repo", "acme/app", "--project", "acme/3", "--assignee", "pat"]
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
