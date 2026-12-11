# Writing intake and publish commands

The source owns the backlog. Metronome holds the Ready queue and the record of work in progress.
Run a command that reads the source using its own credentials:

```sh
metronome intake --workstream example -- ./backlog-from-source.sh
metronome intake --workstream example --every 10m -- ./backlog-from-source.sh
```

With [GitHub App discovery](github-app.md), intake and publish each give their child one owner's token.
The owner is inferred from the child's `--repo` or `--project`, or explicitly selected with the parent's
`--github-owner OWNER` flag. Split commands that need multiple owners, or set `github_owner: repo` for one
token per repository owner (see [per-repository owner mode](github-app.md#per-repository-owner-mode)).

Intake children receive read-only App tokens by default, including organisation Projects read access
(`organization_projects`) when the installation has that grant. To use the full grant, set
`github_permissions: write` on a workstream or registered intake command, or pass `--github-permissions write`
to `metronome intake`. There is no write opt-in on a connector's intake.

The workstream must already exist. With a positive `--every`, intake runs immediately, then periodically,
one round at a time, until interrupted (Ctrl-C or SIGTERM). Without it, or with `--every 0`, it runs once.
Do not use `--request-id`: each round is idempotent by content rather than by reusing a request ID.

To run these loops under `serve`, see [instance configuration](configuration.md). Standalone
`intake --every` and `publish --every` processes do not appear in the board's loop health.

## Command contract

Print exactly one [backlog JSON object](backlog.md) on stdout, with a non-null `items` array in rank order.
The optional `workstream` must match the flag when supplied. An empty array means the source has no items;
missing or null `items`, unknown fields, duplicate refs, and invalid items are refused. Use stderr for logs
and exit non-zero if the source could not be read completely. Never print a partial list as a successful
result: incomplete is never clean.

Intake command stdout must be valid UTF-8 for every source, including commands run without redaction.
Invalid byte sequences fail the round before JSON decoding, and nothing is synced; they are not replaced
with U+FFFD.

A source may additionally emit `"ignored":["AB#12"]`. Each ref must be nonempty, already trimmed,
valid UTF-8, free of control characters, unique, and absent from `items`. This generic source contract
is not limited to ADO refs. Matching tracked items remain in place, with their rank, metadata, status,
Ready capacity and item-level and planned-slice dependency edges retained. Intake does not shelve,
restore, unlist or report missing-from-source notes for ignored items. Unknown ignored refs create
nothing; exclusions do not change source, target or workstream ownership. `items` is still required,
even when empty. Exclusions apply to this snapshot only: a later missing ref without `ignored` follows
normal reconciliation.

For rolling upgrades, upgrade both the server and every `metronome intake` consumer before a producer
emits nonempty `ignored`. Older versions of both strict decoders reject unknown fields. Omitting an
empty `ignored` preserves the old JSON shape.

Before a producer emits `details`, upgrade both the server and every `metronome intake` binary that
reads its output. Older versions of both reject unknown fields.

The same holds for `criteria_withheld`, which `metronome ado items` emits for an item with more than 50
acceptance criteria.

Set `owner_defaulted` when filling `owner` from a fallback rather than a source assignment. A reader
paired with a publisher must not report the publisher's own assignment as the source owner.

The command inherits the caller's environment and receives:

- `METRONOME_WORKSTREAM`: the target workstream name.
- `METRONOME_ITEMS`: path to a temporary JSON file listing every recorded item in that workstream, ordered
  by ID. It is removed after the round. The command can use this snapshot to recognise and publish claims.

```json
{
  "workstream": "example",
  "items": [
    {"ref": "ACME-1", "id": "I1", "status": "planning"},
    {"ref": "ACME-2", "id": "I2", "status": "ready"}
  ]
}
```

Failures starting or running the command, invalid output, and rejected syncs are reported. Command stderr
passes through. No backlog changes are made for failed command runs or invalid output. A single failed
round exits nonzero; periodic intake continues after errors. Interrupting periodic intake exits zero.

## Stored intake sources

An owner can use `metronome source add WS NAME --command REGISTRY_NAME --param KEY=VALUE --every 5m`,
`source set WS NAME`, `source list WS --json`, and `source remove WS NAME`. `set` accepts `--command`,
`--every`, or a replacement `--param` set (`--no-params` clears it). The registry and process credentials
stay under operator control. Changes take effect without restarting `serve --config`.

`source list WS --json` and `GET /v1/workstreams/{name}/sources` show the current effective `state_map`
for paired GitHub, Notion and Azure Boards sources, and `type_state_maps` when an Azure Boards profile sets
per-type replacements. An explicit empty map is shown as `{}`. Unpaired sources and pairs that no longer
resolve to both stored targets omit these fields. A map-only configuration change is visible after restart
without re-pairing. The table output is unchanged.

To deliver a stored HTTP or Notion bearer by file, keep the configured `token_envs` or `token_env` name
(for example `EXAMPLE_BACKLOG_BEARER`), set `EXAMPLE_BACKLOG_BEARER_FILE` to the file path, and pass
`serve --secret-file EXAMPLE_BACKLOG_BEARER --secret-files-only`. The bearer goes only to the matching
connector child, not into the server's or container's initial environment, and the child does not get
the path variable. It can still read files its UID can access. Credentials are read once per startup;
restart to rotate them. See [serve credentials](configuration.md#serve-credentials) for guard limits.

Each stored source sees and reconciles only its own items. Legacy intake is a separate source, including
for items imported before this feature. A ref that belongs to another source or workstream is not taken
over. Ref uniqueness, Ready capacity and WIP limits remain shared. Failed, invalid or superseded rounds
sync nothing. Removing a source leaves its items and provenance intact.

### Migrate open items to a stored source

An instance operator can explicitly adopt listed refs from legacy intake, another stored source, or an old
target of the same stored source. Create or update the destination source first. Quiesce the old paired
publisher and wait for any in-flight writes before moving items: adoption does not cancel those writes.
Stop standalone legacy publish streams for the workstream as well; they still see the unfiltered history.

```sh
metronome source adopt example incoming --dry-run 'acme/app#7' 'acme/app#8'
metronome source adopt example incoming 'acme/app#7' 'acme/app#8'
```

Both commands run the destination's live query once. Every exact ref must be open in the workstream and
present in a valid query result, even if the query reports a foreign claim or the ref already belongs to the
destination. Adoption is all-or-nothing. Dry-run shows the moves without writing any Metronome events or
advancing cursors. An unchanged repeat still checks the live query but writes nothing. Workstream ownership
alone and run tokens do not authorize adoption; `--request-id` and `Idempotency-Key` are not accepted.
Use `--json` for the ordered moves, the preview indicator, and any committed event receipts (target IDs
are shown instead of connector configuration). The API is
`POST /v1/workstreams/{name}/sources/{loop}/adopt`
with `{"refs":["acme/app#7"],"dry_run":true}`; omit `dry_run` to apply the moves.

The item keeps its identity, history, dependencies and held work. The destination's next sync uses the
usual Ready/shelved reconciliation and held-item notes. It can apply an explicit source owner change even
while an item is held; a defaulted owner does not change ownership. The pair publishes only transitions
after adoption, establishing a fresh live status baseline for that ref without resetting other refs. An old
Azure takeover snapshot stays on the item but does not carry to the new pair. A fresh allow-listed takeover
(for example on restore) still protects assignment and claim-time State; later mapped State writes start
from live State rather than the takeover snapshot.

On its next nonempty publish batch, a Notion pair retires a pending status write for a departed page when
the write's sequence is strictly older than the departure. This precedes processing any record, including
when the page has already returned to the same pair and the next transition is for an unrelated page. The
publisher does not read or patch the departed page to retire the write. Pending writes not superseded by a
departure still use the ordinary recovery and halt rules.

### Built-in sources

Select an operator-approved [connector profile](configuration.md#built-in-source-profiles) with the
same `source` commands:

```sh
metronome source add example issues --command example-issues --param repo=acme/app --param project=acme/3 --param owner=team
metronome source add example boards --command example-boards --param project=Team --param query=12345678-1234-1234-1234-123456789abc --param owner=team
metronome source add example feed --command example-feed --param url=https://example.com/api/items --param token_env=EXAMPLE_BACKLOG_BEARER
```

GitHub needs `repo`; `label` defaults to `metronome`. Choosing a `project` enables publishing and
allows `rank_field` (defaults to `Rank`), `status_field` (defaults to `Status`) and comma-separated
`ready_statuses`, which filters intake by the project's `status_field`; see
[ready statuses](#ready-statuses). Without `ready_statuses`, `status_field` affects only publishing. Without a project,
it is intake only unless the operator authorizes `comment_claims=write`, which pairs a comment-only
publisher; see [claim comments](#github-claim-comments). Set the connector's `assignee` when using a
GitHub App so intake can read its own claimed issues without looking up a signed-in user, even without
a project. GitHub also accepts `plan=true` (default `false`), which passes `--plan` so each issue is offered
for planning rather than arriving as one authored slice; see [planning](#built-in-github-issues). Any value
other than `true` or `false` is refused when the source is added. Azure requires
`project` and exactly one `query` GUID or profile `wiql` name; it
also accepts `ready_states` and `take_assigned` (the comma-separated `--take-assigned` list, passed to both
intake and publish). Both accept a fallback `owner`.

A pair is one stored source and two supervised loops. They share the claim instance and only that
source and intake target's items appear in its intake snapshot and publisher batch. Intake
uses the profile's assignee (or the signed-in GitHub CLI login if none is set) to avoid reporting the
publisher's own assignment as the source owner. The connector actor can apply source owner changes
for items from its current source and target. A failed
publish does not advance the batch cursor. Completed effects may be recorded so the retry can safely
finish a partially applied batch. Changing a source stops its old loops before starting replacements.
GitHub intake selects issues by repository and label and identifies them by repository and claim
instance. Adding, changing or removing the GitHub Project keeps Ready items. The publisher starts
with an empty cursor for a new project and resumes its own cursor when returning to the same one.
Changing an intake target (the GitHub repository or claim instance, or the Azure organization,
project or claim instance) shelves its prior Ready items; held items stay held, and the new target never
publishes them or restores their refs. Removing a pair stops both loops but does not remove external
markers or clear the cursor. Re-add the same name and target to resume. A different target uses its
own cursor and state, and never uses state from the old target. Coordinate cleanup with the operator
before removing or retargeting a source that still has claims.

An explicit `metronome drop RUN` on an execution run clears the pair's own marker and any assignment
the publisher made, unless another slice still holds the item's claim. It does not finish the item,
change its external status, or free local slots: the slice stays stalled and a resumed run publishes
a new claim. Lease expiry alone does not clear a marker. Legacy publishers still receive `stalled`
on run drop; only the matching pair receives `claim_released`. A drop already acknowledged by a
publisher before this behavior was introduced is not replayed.

HTTP is intake-only and has no claim target or publisher cursor. It fetches exactly one backlog
document via GET with a 30-second timeout and a 16 MiB limit. It requires a successful non-partial
JSON response; invalid or failed reads sync nothing and report a redacted health error. Redirects
must stay within the profile's URL policy, cannot downgrade HTTPS, and do not forward the bearer to
a different origin. Save-time and fetch-time policies both apply; after the operator changes a profile,
only still-allowed sources run. An HTTP URL edit retains the same intake identity.

Stored pairs do **not** change the distributed-claim race described below.

## Shared sources and claims

The publisher command uses its own credentials to mark claims and clear its own markers when work finishes.
For Azure Boards, use the same `--instance` with `ado items` and `ado publish` to distinguish local and foreign claims.
Metronome's core never writes to the source itself. When reading the source, set `claimed_by` to a nonempty claimant name for items claimed
by somebody else, and leave it empty or absent for unclaimed items and this instance's own markers.

```json
{"items":[{"ref":"ACME-3","title":"Export records","owner":"pat","claimed_by":"laptop-b"}]}
```

Both local and hosted instances apply the same claim rule. Intake skips foreign claims and reports them;
it shelves already-Ready items claimed elsewhere. An item in Plan or later remains held locally and a
person must resolve a conflicting claim. A periodic snapshot is not a distributed lock: two instances can
take an unmarked item before either publishes its marker. Resolving that race remains open.

For GitHub, give each installation a distinct `--instance` name, and use that same name with both
`github issues` and `github publish`. The publisher adds `metronome:claimed:INSTANCE` on the first slice
claim. Intake treats every such label except its own as a foreign claim (without `--instance`, all are
foreign). Assignees alone do not indicate a claim. The publisher removes its label on done or dropped,
and removes the assignee only if it added that assignment itself. This works for several local instances,
or local and hosted instances sharing one source; it does not eliminate the race before a marker appears.

### GitHub claim comments

Comment claims are opt-in. Add `--claim-comments` to `github issues` and use
`github publish --claim=comment --instance NAME` to coordinate without upstream issue write access.
Without the intake flag no comments are requested and label claims behave as before. Stored GitHub
sources select `comment_claims=read` to read comments with their existing publisher choice, or
`comment_claims=write` to pair intake with a comment-only publisher. Write mode requires the
operator's connector profile to set `publish: true`; workstream owners cannot grant that capability.
A project is optional. With a project, intake still reads its rank field; publishing never changes Status.

Post an exact command as the first nonblank line of an issue comment:

```text
/metronome claim laptop-pat
/metronome unclaim laptop-pat
```

These are two separate commands/comments. Keywords are case-insensitive; the instance must match
`[a-z0-9][a-z0-9._-]{0,31}`. Extra tokens, quoted commands and commands following prose are ignored.
The latest command in creation order wins separately for each author and instance. Editing an old
comment does not move it after newer comments. Another author's unclaim cannot clear a held claim.
Intake reads only issues with a nonzero comment count and pages past 100 comments. Failed or
incomplete comment reads fail the round rather than importing an uncertain claim snapshot.

An own claim requires both the same instance and the same author (GitHub logins compare without case).
Identity is `--claim-login`, then `--assignee`, then the signed-in `gh api user` login; intake resolves
that last fallback only when necessary. With a person's GitHub token, `assignee` may name that person.
With a GitHub App installation token, comments are authored by the App's `SLUG[bot]` account, not the
assignee. Set the operator-bound GitHub profile `claim_login` to that exact bot login; App-backed
`comment_claims=read` and `write` sources refuse to run without it. The profile passes it as
`--claim-login` to comment intake and publishing, so neither uses `api user` for claim identity.
For standalone commands using App credentials, give the same bot login with `--claim-login` on both
commands. Keep the App profile's required `assignee` for legacy label/assignment behavior.
A foreign instance is reported as `claimed_by: a`; another author's same-instance claim is
`a@AUTHOR`. These merge with label claims into a sorted, de-duplicated list. When comment claims
participate, `claimed_by` shows at most five names followed by `,+N more` for omitted distinct names,
within 512 bytes (long displayed names are truncated at a UTF-8 boundary with `…`). Every held claim
still participates in deciding whether the issue is foreign. Label-only output is unchanged.
Comment claims do not assign issues, and an existing human assignee remains the owner.

Any GitHub account able to comment can advertise a claim. This cooperative convention grants no
permission or approval and can be abused to suppress intake. To clear a held claim, the original author
posts `/metronome unclaim INSTANCE`. A maintainer can delete an offending held claim comment;
hiding or minimizing it is not enough because the API still returns hidden comments. Re-run intake
to observe the resulting history. Removing only an unclaim can expose an older claim.
A person's unclaim cannot release an App's claim: run the publisher with that App's credentials and bot
claim login, or have a maintainer remove the held command.

Comment publishing reads live comments on every invocation, posts no duplicate held claim, and
releases only its own author's claim on `done`, `dropped` or paired `claim_released`. It makes no
label, assignment, project Status or close calls, and preserves distinct PR-link comments. Failed
reads or writes leave the transition pending. A claim/unclaim POST must return a nonempty `user.login`
matching the resolved claim identity, ignoring case. An unexpected or unreadable author fails the
transition before success is recorded and stops the automatic publisher, including standalone
`publish --every`. The transition stays pending and earlier completed state is retained. This limits
an author-verification failure to one POST per publisher loop lifetime. The comment may already exist:
correct publishing credentials or `--claim-login`/`--assignee`, clear any wrongly authored held claim,
and deliberately restart the stopped publisher. Restarting without correction may post once more.
Ordinary read/write failures keep their existing retry behavior.
If a comment was posted before a later failure, the retry reads live history and does not post that
held claim again. Direct `OWNER/NAME#N` refs work
without a project. Stored pairs also resolve legacy `Metronome: REF` lines only among issues carrying
the intake label (`--label`, default `metronome`), including closed labelled issues for release. A stored
comment pair forwards its configured label to the publisher. The paginated issue list is read once per
invocation and reused for that round. Acquisition and release use the same preference for a unique
open match over closed duplicates; multiple open matches remain ambiguous. Without an open match,
all open and closed matches count. Missing or ambiguous legacy refs are skipped
with a note and acknowledged so later records continue; an unresolved release leaves its external claim held and may
need manual cleanup by the author or a maintainer. Real lookup/read/write failures, malformed data and
cross-repository direct refs still fail the round. Standalone opaque refs require a project or a
repository-scoped stored pair; project-only lookup uses project issues, without requiring Status.
Explicit `--map` and `--status-field` flags are refused in comment mode because it never writes Status.
Explicit `--label` is refused in default or explicit `--claim=label` mode; it only scopes comment-mode lookup.
Directly adopted PR refs without a backing issue are skipped with a note and do not block the cursor.

An explicit `metronome drop RUN` produces `claim_released` only for the stored pair and only when
no sibling slice still holds the item. The next round posts an unclaim; resuming posts a new claim.
Legacy publishers receive `stalled` on drop and do not release; lease expiry also keeps the claim.
Source removal or retargeting needs explicit external-claim cleanup before stopping the old publisher.
The snapshot race between instances is unchanged: both can take an issue before either comment is
visible. If duplicate PRs appear, the second opener drops its run and explains on the issue.

## Mirror rules

| Local item status | Intake behaviour |
| --- | --- |
| Unknown | Add unclaimed items in source order when Ready has room and their item dependency refs are known. |
| Ready | Update rank, title, intent, details, criteria, labels, PR references and `prs_complete`, `after` and `started`; apply owner changes on listed items; shelve items missing from the list or claimed elsewhere. |
| Shelved | Apply owner changes on listed items, even if they stay shelved. Restore the same item ID when listed unclaimed, dependencies are known and Ready has room; record `item_unlisted` if a claimed shelved item disappears. |
| Idle Planning | Refresh title, intent, details, criteria and labels on listed unclaimed items, including assigned or held items, without changing rank, PR references, `after`, `started` or `takeover`. Apply owner changes and report a disappearance, foreign claim or changed PR references or `after`. |
| Planning with an open run, proposal, approved plan or open item ask; executing, awaiting release, releasing | Apply owner changes on listed items without changing their text or runs; report a disappearance, foreign claim or changed PR references or `after`. |
| Done or dropped | Ignore. |
| In another workstream | Report and skip. |

An owner revision takes precedence over source criteria. `metronome criteria revise ITEM --revision N
--reason TEXT --criterion TEXT` revises an Executing item's criteria. Later intake reports a criteria
divergence and keeps that revision, including after send-back into Ready, planning and restore. Other
permitted source updates still apply. The divergence notice is returned on each disagreeing intake round;
it writes no event and does not suppress notices for later callers. A slice revision changes only its
criteria; an amend changes the slice plan, including notes and dependencies. See [criteria revisions](runners.md#criteria-revisions).

Refreshing intent or unprotected criteria on a Ready, restored or idle Planning item marks any existing send-back
reason stale (`send_back_reason_stale`). Other text changes do not. The reason stays recorded, and the
marker stays set until a new send-back. A rejected source criteria difference does not mark the reason stale.

Intake captures `takeover` on add or on the first Ready update that supplies it. Once captured, the assignee
and state stay frozen until a restore, which replaces the snapshot or clears it if the source omits it.

Rank is the item's 1-based position in the full source list, including skipped items. Previously parked
items retain their front-of-queue priority. Shelving frees Ready room before refill. Adds and restores
occur only when Ready is below the workstream's refill threshold. For a Ready limit of 10 or less,
the threshold is `limits.ready_refill_below` (default 6). Above 10, the configured value is ignored:
the threshold is 60% of the Ready limit, rounded down to a minimum of 1 (12 for a limit of 20).
Refill stops at the Ready limit. A workstream at or above its Ready limit does not refill, even if
the threshold is higher than the limit. New items never displace existing Ready items.
Only the instance actor, a configured intake loop actor, a registered
intake command actor or an operator can apply a source owner change. For other callers, intake keeps
the current owner and reports a note; other updates still apply. The fallback and the publisher's
own assignment are not source changes.
Intake compares a source assignment with the last one reported, so both `metronome owner ITEM WHO` and a
transfer under `owner_on_claim: driver` survive repeated reports of the same owner or a defaulted owner.
A new explicit source owner still wins; it does not reset the one-time driver transfer. The manual command
notes a difference from the last source owner once,
when changing the owner, not on each poll. An owner change moves open asks and plan approvals addressed
to the old owner without resetting ask timeouts or interrupting claims.

Azure Boards and Notion normalize only provider-derived owners. A bare email-shaped value has exactly
one `@`, no double quote or backslash, and parses with `mail.ParseAddress` without a display name or
any change to the address. Only ASCII `A`–`Z` become `a`–`z`; non-ASCII characters such as `K` (U+212A)
are preserved. Explicit `--owner` values and non-email identities remain unchanged. OIDC applies the
same normalization to email-shaped actor claims before optional domain stripping; tracker comparisons
remain exact. Domains are never stripped by intake.

There is no blanket migration of existing mixed-case owners, including for Notion. Authorized intake
updates a changed explicit source owner on any listed open item: Ready, Shelved, Planning, Executing,
AwaitingRelease or Releasing. It moves the approver and eligible open asks addressed to the old owner
under the existing owner-change rules while ownership still comes from the source. After a manual or
driver transfer, while the current owner differs from the exact current source spelling, a report
equal to the normalized last source owner updates only `SourceOwner` through
`item_source_owner_normalised`, preserving the owner, ownership flags, approver, asks and active work.
Intake adds a note naming the source spellings and preserved owner; scheduled intake reports
`normalized source owner of N` even when that is its only change. A genuinely different source
owner still wins.
Incoming still-defaulted reports and unlisted items do not migrate ownership; unauthorized intake
keeps the existing owner. A previously defaulted item can
still acquire a later explicit source owner. Historical logs replay unchanged. A lowercase signed-in
caller who does not exactly match a stored mixed-case owner cannot self-transfer by case similarity;
an instance operator must run `metronome owner ITEM WHO`, or authorized intake must report the changed
explicit source owner. See [authentication](authentication.md) for actor format requirements.

If an operator transfers an item back to the exact current mixed-case `SourceOwner` spelling
before intake normalizes it, `SetOwner` retains that exact input. The next authorized lowercase
source report uses `item_owner_changed`: it updates `Owner`, `SourceOwner`, the old-owner approver
and eligible open asks, restores `OwnerFromSource=true`, and preserves `OwnerDriven`. After a manual
transfer with `OwnerDriven=false`, this allows a later eligible `owner_on_claim: driver` transfer;
a prior driver transfer remains consumed. A different explicit spelling is preserved. Once
`SourceOwner` is already lowercase, a later manual transfer to the old mixed-case spelling is left
alone by an unchanged source report. This boundary uses the current `SourceOwner`, not its history.

Changes to value, tier or slices on existing Ready or restored items are reported rather than applied.
Shelved items retain the reason and claimant recorded when shelved,
unless `item_unlisted` changes a claim to missing and clears the claimant;
they are visible through `board --json`, but not the text board or planning queue.

Items created directly by PR adoption do not disappear from a source they never belonged to. A newly
named PR already followed by the same item is not a PR-reference change requiring a decision.

Running the same complete source output twice against unchanged tracker state emits no new events on the
second round. Notes may repeat. `POST /v1/backlog/intake` offers the same mirror rules to API callers and
requires both `workstream` and `items`. The older `backlog sync` remains add-only, skipping foreign claims.
Both commands carry item dependencies and defer new items whose predecessors have not entered Metronome.
Intake also defers new or restored successors until a returning, unclaimed, previously missing predecessor
has itself been restored. Cycle checks ignore edits to held items and unapplied pre-planned slices.
On a Ready or restored item, removing a link to a still-listed predecessor clears that `after` ref.
If the predecessor itself disappears, intake keeps the stored ref while the predecessor is held in Plan,
Execute or Release, unless the successor now names PRs, in which case the ref is omitted
with a note. An omitted ref to an absent Ready or claimed-shelved predecessor is cleared in the same
round. Cycle checks ignore the old item-level `after` of Ready items being shelved in that round.
On held items, neither an omitted link to an absent predecessor nor a ref
intake could not store is reported as a dependency edit.
See [backlog dependencies](backlog.md#dependencies-between-items) for validation and release rules.

## Built in: GitHub Issues

```sh
metronome github issues --repo acme/app --owner pat
metronome intake --workstream metronome --every 10m -- metronome github issues --repo OWNER/NAME --project OWNER/N --rank-field Rank
metronome intake --workstream metronome -- metronome github issues --repo acme/app --owner pat --plan
metronome intake --workstream metronome --every 10m -- metronome github issues --repo OWNER/NAME --project OWNER/N --ready-statuses Ready
```

Use `--plan` instead of piping the output through `jq 'del(.items[].slices)'` to let Metronome plan
items that are eligible for planning. The flag carries acceptance criteria on the item instead of in a slice.
For an existing Ready item with an authored slice, intake updates item details and criteria but keeps the
authored slice unchanged.

A stored GitHub source opts into the same behaviour with `--param plan=true`, which passes `--plan` to the
intake command. Without `plan`, or with `plan=false`, each issue arrives with one authored slice as before.
Only GitHub sources accept `plan`; the other built-in sources do not, because their intake commands have no
`--plan` flag.

Create the workstream before running intake. The command reads all open issues with `--label` (default
`metronome`) through `gh`, using whoever `gh` is signed in as. With `--project OWNER/NUMBER`, it reads
the project's numeric `--rank-field` (default `Rank`); project access requires the `read:project` scope
(`gh auth refresh -s read:project`). Ranked issues come first in ascending rank order; unranked issues
come last. Ties and issues without a project are ordered oldest first, then by issue number.
With a [GitHub App](github-app.md), grant the corresponding installation permissions instead of refreshing
a person's login. Projects must be organisation-owned.

### Ready statuses

Without `--ready-statuses`, every open labelled issue is eligible, as above. `--ready-statuses LIST`
(comma-separated, requires `--project`) lets the project's Status column decide what this instance imports.
The same project query that reads `--rank-field` also reads the single-select `--status-field` (default
`Status`), so the filter adds no API calls. `--status-field` requires `--ready-statuses`; without a project
the command refuses `--ready-statuses` with a usage error.

- An issue is listed only when its Status matches one of the listed values, ignoring case and surrounding
  spaces. Issues missing from the project, or without a Status, are left out. Each left-out issue is noted
  on stderr.
- A Ready item whose issue leaves the listed statuses is absent from the output, so intake shelves it
  (`missing`) under the usual [mirror rules](#mirror-rules), and restores it when its Status returns.
- The filter never touches claimed or in-flight work. An issue carrying any claim (this instance's
  `metronome:claimed:` label, another instance's label or a comment claim) stays listed whatever its Status,
  so the existing claim rules still apply to it. An issue whose ref the `METRONOME_ITEMS` snapshot shows as
  planning, executing, awaiting release or releasing also stays listed. An unreadable snapshot fails the
  round without printing JSON.
- `After:` lines that name a left-out issue keep resolving to its ref, including a `Metronome:` override.

| Backlog field | Issue mapping |
| --- | --- |
| `ref` | `OWNER/NAME#N`, or the token in a standalone `Metronome: REF` line outside fenced code. Use the original ref to migrate existing backlog items. |
| `title` | Issue title. |
| `intent` | First prose paragraph, condensed to one line and capped at 500 characters; empty for no body. |
| `details` | Issue body without HTML comments, directives outside fences, or the Acceptance criteria section. Preserves headings, list markers, indentation, paragraph breaks (collapsing blank-line runs outside fences), and fenced blocks outside that section. Capped at 4000 runes, ending in `…` when truncated. Empty for unedited filed follow-up and flake issues. |
| `owner` | First assignee's login after excluding this instance's publisher assignment, otherwise `--owner` with `owner_defaulted: true`. |
| `claimed_by` | Sorted, de-duplicated foreign label and opt-in comment claims; another author using this instance is `INSTANCE@AUTHOR`. With comment claims, display at most five names plus `,+N more` (all claims still decide ownership); label-only output is unchanged. |
| `predicted_tier` | A `tier:N` label (0–3), omitted when absent. |
| `prs` | Standalone `PR: <url or OWNER/NAME#N>` lines outside fences, plus open PRs linked to the issue through closing references. |
| `after` | Repeatable standalone `After: TOKEN` lines outside fences (case-insensitive key); `#N`, `OWNER/NAME#N` in this repository or an item's ref in the result. Unresolved local issue numbers use `OWNER/NAME#N`; self-references are skipped. |
| `slices` | By default, one slice with the same title and repository, no dependencies or named approvers. Omitted with `--plan`. |
| `criteria` | List items in an Acceptance criteria heading's section, otherwise markdown task-list items. Wrapped text is joined, including checked tasks. On the slice by default; on the item with `--plan`, omitted when empty. |

Pull requests, non-issue or unreadable project items, and project items from other repositories are skipped.
Missing owners, invalid or conflicting tier labels, duplicate refs, missing or nonnumeric project fields,
and failed reads exit nonzero without printing backlog JSON. With no matching issues, `items` is empty.
With `--plan`, an issue with more than 50 acceptance criteria also exits nonzero, naming the issue and
printing no JSON. The default path keeps all criteria in the authored slice.
The built-in intake command is read-only, reads claims written by `github publish`, and does not contact the Metronome service.
Use the same `--instance` and `--assignee` as `github publish`. On issues marked by that instance, the
reader ignores that assignee (case-insensitively) and keeps other assignees. Without `--assignee`, the
reader looks up the signed-in login when it first needs it. With a GitHub App, pass `--assignee LOGIN`
explicitly. `--assignee` requires `--instance`.
Only an `After:` line with exactly one token declares a dependency and is excluded from intent and criteria;
empty or multi-token lines remain ordinary prose. Issue numbers
resolve to the ref of the target issue, including any `Metronome:` override. Duplicate targets are carried
once. Local issue numbers outside the open labelled result are carried by their default `OWNER/NAME#N`
ref, so a closed predecessor still releasing in Metronome blocks even successors entering later.
Metronome reports and drops unknown refs. A closed issue whose ref came from a `Metronome:` line cannot
be resolved by issue number. Other unresolved tokens and self-references are reported on stderr and not
carried. If an issue names an explicit or linked PR for adoption, its predecessors are reported and
not carried. Native GitHub issue dependencies are not read; the body convention does not require additional
API calls or permissions.

When `github poll` adopts a PR linked to a Ready item without a pre-planned slice, the adopted slice takes
the item's title and criteria, with no named approvers. This fallback applies to items from any source.

## Built in: Azure DevOps

```sh
metronome ado items --org https://dev.azure.com/example --project acme --wiql ready.wiql --owner pat
metronome ado items --org https://dev.azure.com/example --project acme --query 12345678-1234-1234-1234-123456789abc --owner pat
metronome intake --workstream default -- metronome ado items --org https://dev.azure.com/example --project acme --wiql ready.wiql --owner pat
```

Item-level intake accepts whatever work item types the query returns: Features, Product Backlog Items,
Tasks or other types use the same claim, takeover and PR-link rules. Publishing needs valid State maps
for those types; intake does not restrict the query to a particular work item type.

Every `ado items` source skips work items with an active `metronome:slice:` or retired
`metronome:slice-retired:` tag prefix, case-insensitively, when the suffix is nonempty. Markers from any
instance qualify, regardless of `--instance`, work item type or slice configuration. Bare prefixes do
not qualify. Each exclusion produces a stderr note and an `AB#N` ref in the optional stdout `ignored`
array, which is omitted when empty. Excluded children are removed before predecessor mapping, so
offered items do not acquire dependencies on them. A query returning both Features and their mirrored
Product Backlog Items therefore imports only the Features; previously tracked children remain undisturbed
through the ignored-ref contract above. Unmarked work items retain their existing behavior.

### Child work items as pre-planned slices

With `--slice-type TYPE` (a stored source passes it when it sets `slice_type`), `ado items` also reads
the Hierarchy-Forward children of every work item the query returns, in further `workitemsbatch`
requests, and turns each item's open children of exactly that type (case-insensitively) into its
pre-planned slices. Children of other types, children in another project, and `Done`, `Closed` or
`Removed` children are ignored. Without `--slice-type`, intake is unchanged and children are never read.

| Slice field | Child mapping |
| --- | --- |
| `title` | `System.Title`. |
| `repo` | `Repo: OWNER/NAME` in the child's Description or Acceptance Criteria, then the repository of its first PR, then the parent's own `Repo:` line. |
| `criteria` | The child's Acceptance Criteria, read like an item's. |
| `notes` | The child's Description without `Repo:` and `PR:` lines, capped at 8192 bytes. |
| `prs` | `PR:` lines plus GitHub pull request Hyperlinks on the child (Metronome's own `Metronome slice` links excluded). They stay on the slice; the item's `prs` are unchanged. |
| `after` | Predecessor links to open siblings of the slice type, as slice positions. Other predecessors are noted and not carried. |
| `source_ref` | The child's `AB#N` ref. |

Open children are ordered by rank, then ID, and replace the single slice the parent's own `Repo:` line
would describe. An open child in the same query result is reported in `ignored` rather than offered as
an item of its own.

- **Markers.** A child carrying this instance's active `metronome:slice:INSTANCE:…` marker or retired
  `metronome:slice-retired:INSTANCE:…` marker, of any generation, is read like an unmarked child. When
  the plan is approved, the publisher binds each imported slice to its child by replacing this
  instance's earlier markers with the slice's active marker, so a prior generation's child is rebound and
  no second child is created. A child carrying another instance's *active* marker holds the parent with
  a note naming the child; other instances' retired markers are ignored.
- **Holds.** These hold the parent (`claimed_by` plus a stderr note) without failing the read: another
  instance's active marker on a child, a child that cannot be parsed (no title, no repository, an invalid
  `Repo:` or `PR:` line), and a parent that names its own PRs while it has open children. A held parent's
  open children are still kept out of the item list.
- **Children already tracked as items.** Intake does not import a new item's children while one of them
  is already a tracked item that is not Done or Dropped. The parent is held with a note naming that item,
  and the tracked item keeps running.

An imported plan goes through the plan gate like any other human-approved plan: `plan start` offers it as
a proposal whose source is `imported`, and the gate never approves it automatically. Unlike slices
authored in the backlog, it can be declined or sent back. **Imported children are offered once.** A
send-back or decline does not reinstall the same children as the plan: the next plan comes from a
planner. If the children change while the item is Ready, intake replaces the item's imported plan and
offers the new one at the next `plan start`. Once a plan is in flight, edits to a child, new children
and closed children are reported in intake notes, saying whether the child's slice has started, and
never applied; amend the plan to apply them. An amend can neither change a slice's `source_ref` or
`prs` nor append a slice that names them.

Supply a flat WIQL query in a file or the GUID of a saved flat query, not both. Install the Azure DevOps
extension for `az` and sign in via `az login` or `az devops login`; credentials stay with the CLI.
The command uses these read-only requests (the POST bodies are in private temporary files):

```sh
az devops invoke --org ORG --area wit --resource wiql --route-parameters project=P --http-method POST --in-file TMP --api-version 7.1 --detect false --output json --debug
az devops invoke --org ORG --area wit --resource queries --route-parameters project=P query=GUID --query-parameters $expand=wiql --http-method GET --api-version 7.1 --detect false --output json --debug
az devops invoke --org ORG --area wit --resource workitemsbatch --route-parameters project=P --http-method POST --in-file TMP --api-version 7.1 --detect false --output json --debug
```

The first body is `{"query":"<WIQL text>"}`. A saved query is read first with the `queries` request, and its WIQL is then
sent in that body. The batch body is
`{"ids":[1,2],"$expand":"relations","errorPolicy":"fail"}`. Details are read in batches of at most 200 IDs.
`--debug` makes az log the HTTP status line; its stderr is read only from a 64 KiB tail to classify failures.
Ranked items come first, lowest rank first, with ties broken by ID; unranked items come last.

| Backlog field | Work item mapping |
| --- | --- |
| `ref` | `AB#ID` from `id`. |
| `title` | `System.Title`. |
| `intent` | First prose paragraph of `System.Description`, converted from HTML to plain text and capped at 500 runes. |
| `details` | `System.Description` without `Repo:` and `PR:` directives. Headings, paragraphs and list items (prefixed with `- `) stay in order, separated by blank lines. Control characters other than newlines and tabs are dropped. Capped at 4000 runes, ending in `…` when truncated. |
| `owner` | `System.AssignedTo.uniqueName`, then `displayName`, unless it is this instance's publisher assignment. Bare email-shaped values have ASCII letters lowercased; non-email identities pass through. Taken items keep this normalized assignee as owner, even if it equals `--assignee`. When unassigned, use `--owner` unchanged with `owner_defaulted: true`. |
| rank | `Microsoft.VSTS.Common.BacklogPriority`, falling back to `Microsoft.VSTS.Common.StackRank`. |
| `predicted_tier`, `labels` | Semicolon-separated `System.Tags`: `tier:N` (0–3) sets tier, other distinct tags are labels. |
| `slices` | One slice if a repository is named by `Repo: OWNER/NAME` in Description or Acceptance Criteria, or inferred from `prs`; otherwise no pre-planned slices. The slice takes the item's title and a copy of the item's `criteria` (an empty list when there are none). |
| `prs` | Standalone `PR: <url or OWNER/NAME#N>` lines in Description or Acceptance Criteria, plus GitHub PR Hyperlinks and resolved Development-panel GitHub PR ArtifactLinks on taken items. |
| `after` | Refs of predecessors in the query result, finished or not, in link order without duplicates. |
| `criteria` | HTML list items from `Microsoft.VSTS.Common.AcceptanceCriteria`, in order, or its paragraphs if it has no list items. Set on the item whether or not it has a pre-planned slice; omitted when the field is empty. With more than 50, the item carries none with `criteria_withheld: true` and a note names it; the read still succeeds, any pre-planned slice keeps all of them, and intake keeps an existing item's stored criteria rather than clearing them. Later intake refreshes them like other source criteria, and an owner revision takes precedence. |
| `claimed_by` | Foreign `metronome:claimed:INSTANCE` tags (sorted, comma-separated); otherwise assignee or `state STATE` for non-ready, unfinished `System.State`, unless the item is taken or this instance's tag is present. PR holds can still apply. |

PR lines are excluded from intent and criteria. On taken items, intake attempts to resolve GitHub PR
Development-panel ArtifactLinks as documented below. PR ArtifactLinks on untaken items, non-GitHub PR
ArtifactLinks, and unresolved or failed lookups are still reported. Without another usable PR reference,
the item carries `claimed_by: "linked pull request"` if otherwise unclaimed, keeping it out of planning
until a person supplies a `PR:` line or, for taken items, a PR Hyperlink. The existing Ready and foreign-claim
rules still apply. For both sources, invalid PR lines fail intake, and `github poll`
adopts the selected open PR rather than planning fresh work. Source
items keep their owner; the PR author is recorded on the adopted slice.

HTML entities are decoded after tag removal, so escaped angle brackets stay literal text. Repository
markers are excluded from intent and criteria. Value stays zero and approvers are empty.

By default only unassigned items in `New`, `Approved`, `To Do` or `Proposed` are offered. Override the
ready-state list with `--ready-states 'New,Ready'` (case-insensitive). Assigned and other unfinished
items, including `Committed`, remain in the result with claims so intake skips them. `Done`, `Closed`
and `Removed` are always omitted and noted on stderr, even if named in the ready-state list.
Use `--instance NAME` with the same name as `ado publish` to ignore this instance's own claim tag.
Give `--assignee WHO` the same value as the publisher. On a work item with this instance's claim tag,
the reader ignores a matching assignee (case-insensitively). An assigned item with this instance's tag
makes the read fail if `--assignee` is missing. `--assignee` requires `--instance`.
Without it, every claim tag with a nonempty instance is foreign. Empty claim-tag suffixes are ignored;
claim tags never become backlog labels.

Use `--take-assigned pat@example.com,lee@example.com` to offer unfinished work assigned to named people,
including work already in progress. Use sign-in emails: entries match `Assigned To` exactly, ignoring case,
against `uniqueName` (or `displayName` when `uniqueName` is absent). A taken item keeps its assignee
as owner, with email-shaped owners lowercased as above, without defaulting, even with this instance's
claim tag and no `--assignee`. Foreign tags still hold the item.
The reader records `takeover` with the original assignee and State; owner lowercasing does not change
`claimed_by` or `takeover.assignee`. It also records `started` with the cleaned State
only when the item is outside the ready states, unclaimed, and has no PR. If no unfinished item matches,
stderr reports `take_assigned matches no Assigned To in the query result`. Finished items are noted separately
and do not count as matches.

Only for taken items, GitHub pull request Hyperlinks (including `/files`, `/commits` and `/checks` URLs)
join the `PR:` refs. Links whose comment starts with `Metronome slice ` are ignored. This baseline is
normalized and deduplicated. If it exceeds 10 distinct PRs, the reader keeps only the `PR:` refs, notes
the overflow, and holds the item without failing the round.

Development-panel links are optional additions. When a usable baseline exists, only duplicates of its
refs are admitted: other artifact refs stay unresolved. This conservative precedence protects adoption
of an authored PR from both overflow and new ambiguity, even when preview states appear harmless.
Add a desired additional PR explicitly as a `PR:` line or canonical Hyperlink. With no baseline, an
artifact set exceeding ten distinct refs or naming multiple preview-open PRs is discarded in full and
stays unresolved. Preview state is only an admission hint; GitHub polling still decides adoption.

For Development-panel links, intake uses the lookup recorded in the owner-supplied live evidence
([fixtures and method](../internal/ado/testdata/github_artifact_README.md)). After resolving the selected
project name to its ID with `az devops project show`, it sends a read-only lookup via `az rest`:

```text
POST https://dev.azure.com/{org}/_apis/Contribution/HierarchyQuery/project/{projectId}?api-version=7.1-preview.1
resource: 499b84ac-1321-427f-aa17-267ca6975798
```

```json
{"contributionIds":["ms.vss-work-web.github-link-data-provider"],"dataProviderContext":{"properties":{"identifiers":[{"itemType":1,"repoInternalId":"11111111-2222-4333-8444-555555555555","numberOrSHA":"42"}],"urls":[],"workItemId":101}}}
```

The GUID in `vstfs:///GitHub/PullRequest/GUID%2f42` identifies a repository inside the GitHub connection.
Results are matched by item type, repository ID and number, independently of response order. Only a
matching result with a non-null, nonempty state, `providerKey == "github.com"`, and valid
`repoNameWithOwner#numberOrSHA` supplies a ref. Its canonical github.com PR URL must match that ref;
enterprise hosts, missing providers and mismatched URLs stay unresolved.
Commits, missing results, null-state constructed URLs and conflicting duplicate results supply none.
GitHub polling still reads the PR itself and applies all normal adoption and review gates; the preview
response's state and checks are not gate evidence.

This internal web-UI contribution uses a preview API and can change. Optional project and contribution
calls time out after 10 seconds each. There are at most ten optional az calls per round, including
project resolution (skipped for project GUIDs), and eleven unique identifiers per item. After any az
process error, including authentication, transport or timeout failures, no further optional calls run
in that round. Invalid response shapes remain item-local; a failed project lookup is cached. Budgets
and the failure circuit reset next round. Lookup destinations must use HTTPS on `dev.azure.com` with
an organisation path or an organisation subdomain of `visualstudio.com` (optionally `/DefaultCollection`),
without credentials, explicit ports, query, fragment or encoded path components. Any lookup error,
denied access, missing provider, malformed response or unresolved identifier retains unresolved coverage
without failing the intake round. An artifact-only
item stays held as `linked pull request`, with guidance to add a `PR: OWNER/NAME#N` line or a canonical
GitHub PR Hyperlink. Existing usable refs remain available for adoption of an open sibling. Untaken items,
finished items, slice-marked items and items without PR ArtifactLinks make no optional lookup calls.

When the workstream's `repos` is nonempty, only artifact refs in those repositories are admitted
(case-insensitive exact matching); other refs remain unresolved with a note. The intake child receives
this policy in its private workstream snapshot. A malformed supplied policy discards optional refs.
Unset or empty `repos`, including standalone `ado items` without a snapshot, trusts any connected
GitHub repository. Anyone able to create a PR mentioning the work item's `AB#N` in an admitted repository
can create a Development-panel link. Restrict `repos` or author explicit PR refs to narrow that trust.
The lookup cannot establish that the assignee authored or endorsed a linked PR.

`az rest` requires Azure CLI sign-in for the Azure DevOps resource audience above; a PAT accepted by
`az devops` alone does not guarantee this route works. The caller needs access to the selected project,
work item and organisation's GitHub-linked data. Minimum preview-specific scopes have not been verified;
no write or administrator permission is required by this reader. Unavailable access safely retains the
hold. GitHub polling credentials and permissions apply separately.

The reader sets `prs_complete` only for a currently taken item with at least one PR ref, no overflow,
complete resolution of every PR ArtifactLink, and no unreadable PR-shaped Hyperlink. An unresolved
artifact keeps the list incomplete even when another usable ref exists, preventing a planning offer
based solely on closed or merged siblings.
Publisher links and unrelated Hyperlinks do not count. For an unreadable link, intake reports:
“AB#N has a Hyperlink that looks like a pull request but Metronome cannot read it; add a PR: OWNER/NAME#N
line or a canonical GitHub pull request URL”. Unparseable URLs and unsupported URLs with a `pull` or
`pulls` path segment count as unreadable. A Ready item with a complete list is offered for planning when
every PR is observed merged or closed; see [planning work](runners.md#planning-work).

For combined intake of ready work and work assigned to named people, use a flat query such as:

```sql
SELECT [System.Id], [System.Title], [System.State], [System.AssignedTo]
FROM WorkItems
WHERE [System.TeamProject] = 'acme'
  AND [System.AreaPath] UNDER 'acme\Delivery'
  AND [System.WorkItemType] IN ('User Story', 'Bug')
```

Do not filter by State or Assigned To: that keeps predecessors (including finished ones) in the result
as long as they match the project, area and type filters. Items assigned to unlisted people remain claimed
by their assignee under the normal rules. WIQL's `@Me` cannot express the list of named people.

Predecessor relations (`System.LinkTypes.Dependency-Reverse`) to work items in the query result,
including finished predecessors, are carried as `after` refs. Metronome waits on known predecessors
until done, subject to its dependency release rules, and reports and drops unknown refs outside the
offered items. Predecessors outside the query result are reported on stderr and not
carried. Predecessors of items naming PRs for adoption are also reported rather than carried so the
whole query can still be imported. Successor links are ignored since Azure DevOps records the reciprocal
predecessor link.

Failed reads, link queries, missing or duplicate IDs, invalid fields, missing owners, conflicting tier
or repo markers fail without printing backlog JSON. A complete empty flat result prints `{"items":[]}`.
The source is read-only and does not contact the Metronome service; use `ado publish` to publish claims.
Failures report the operation and exit status, plus the HTTP status or failure kind when az logged one.
A failure with neither adds az's own error line, bounded and redacted as described under opt-in slice
children below; failed stdout and logged bodies are never included. The required az invoke
resource names and response shapes remain fixture-tested; the optional Development-panel lookup is based
on the owner-supplied live recording cited above.

## Built in: Notion

To schedule intake with an operator-bound credential and database allowlist, use the
[`notion` source profile](configuration.md#built-in-source-profiles).

Use one standalone feed per Notion data source. This connector writes no claim marker and does not
coordinate shared intake across instances. Share the source with the integration and put its token in
an environment variable such as `NOTION_TOKEN`. Both Notion commands pin API version `2025-09-03`
and refuse redirects. `--database` takes a data source ID or a database with exactly one data source.

Start read-only by running `notion items` on its own and checking the output before wiring it to
`metronome intake`. Set `--ready-statuses` to the comma-separated names the tracker may offer.
List all completed statuses in `--done-statuses` to exclude them. Without it, the query has no status
filter, so Done pages count toward the 500-row cutoff and non-ready Done pages can appear as foreign claims.
`--status-property` defaults to `Status` (status or select) and `--title-property` to `Name`.
Optional `--intent-property` and `--criteria-property` read rich
text; each nonblank criteria line is one criterion (maximum 50). An empty title becomes `Untitled`.
Without `--intent-property`, intent comes only from nonempty top-level paragraphs, joined with blank lines.
Details include top-level paragraphs, headings (`heading_1`, `heading_2`, `heading_3`), bulleted and numbered
list items (`- `), and to-dos (`- [ ] ` or `- [x] `), in order and separated by blank lines. Invalid payloads
for those types fail intake. Other types and nested blocks are ignored.

Reading stops once intent has passed 500 runes and cleaned details have passed 4000 runes, at the end of the
children, or after 200 returned blocks. That is up to two block requests per row with full 100-block pages.
Shorter returned pages need more requests to reach the block bound. The scan can now read further than before:
it no longer stops at the intent bound or after two requests. Intent is capped at 500 runes; details are
redacted before being capped at 4000 runes. Each ends in `…` when truncated by its cap or when the block
bound cuts it short. Setting `--intent-property` skips block reads and leaves details empty.
`--rank-property` reads a number (unranked last, then creation time and page ID break ties), and
`--labels-property` reads multi-select labels. `tier:N` supplies the predicted tier; other labels are
normalised, deduplicated, and limited to 20.

`--owner-property` reads and trims the email of the first person, skipping bots, then lowercases
ASCII letters in bare email-shaped values. Non-email identities pass through unchanged. The integration
needs the **Read user information including email addresses** capability. With no person, `--owner` supplies
the fallback unchanged, including mixed-case emails; without a people property it is required. The owner
is not a claim: a page in a Ready status stays Ready even if it has a person assigned. An unset status, or another open status that
does not correspond to an active local item, is emitted as a foreign claim. Notion refs are
`notion:<lowercase dashed page ID>`.

`--after-property NAME` must name a relation to the same data source. It adds paginated property-item
requests per row and carries related pages as `after` refs in link order, without duplicates or
self-references. Related pages outside the query result (including Done pages excluded by
`--done-statuses`) are reported on stderr and not carried.

`--context-properties NAME,...` (off by default) names relation properties whose linked pages carry an
item's detail, for backlogs whose rows keep their real description on a linked page. Each name must be a
relation in the row data source; it may relate to any data source. Unknown names, other property types and
empty entries fail before the query. For every row, Metronome reads each named property in the order given,
then follows its links in link order, reading each linked page once (repeated links and self-links are
ignored). Each linked page's title and body text (the same top-level blocks as details) is appended to the
item's details after the row's own details, separated by a blank line, as `[<Property>] <Title>` followed,
when the body is nonempty, by a blank line and the body. An empty title becomes `Untitled`. Linked text is
never used for the title, intent or criteria, relations are not followed recursively, and with
`--intent-property` the details hold only the linked sections.

Linked titles and bodies are redacted before any cut. Each linked body is capped at 1500 runes and ends in
`…` when cut. At most 5 linked pages are read per item, and reading stops before the next linked page once
details already exceed 4000 runes; the printed details keep the 4000-rune cap. Unread links are reported on
stderr, at most once per cause per item:
`notion:<row> context: <n> linked pages not read; limit is 5 pages` or
`notion:<row> context: <n> linked pages not read; details reached 4000 runes`. A linked page the
integration cannot read (HTTP 403 or 404) or that is in the trash is skipped with
`notion:<row> context notion:<page> via "<Property>" skipped: HTTP <code>` or `... skipped: in trash`, and
counts toward the 5-page limit. Any other failure, including invalid relation items and incomplete reads,
fails intake as usual. Share the linked databases with the integration for their text to arrive.

Each named property costs one relation read per row, even when the row has no links, and each linked page
costs about four more requests (the page, its title and up to two block pages), so up to about 20 per row
plus the relation reads. At the worst case of 499 rows with 5 links each that is about 10,000 extra Notion
requests per sync, which at Notion's average limit of about 3 requests per second, with the existing 429 retry, can
take close to an hour. Without the setting no extra requests are made and output is unchanged.

To guard against truncated reads, the query uses at most 99 open status options plus the empty
status condition when done statuses are excluded. At **500 rows or more** intake fails even if the
last response says there is no next page and omits the completeness marker. Any response with a
`request_status` marker must say `complete`, including the final response. Broken cursors, partial
or trashed pages, invalid inline properties and incomplete block or property-item reads also fail with no
backlog JSON. A complete empty result prints `{"items":[]}` and can shelf missing Ready items.
The [synthetic fixture checks](../internal/notion/testdata/2025-09-03/README.md) cover the 499/500
boundary and incomplete markers separately. The query shape, PATCH property key and
`filter_properties` encoding, and block and relation response shapes are checked against the pinned SDK,
not a live workspace. Live captures
and a live run are deferred until a test Notion integration exists.

## Example: writing another source command

This Bash command reads issues in the `ready` list. It assumes `pat` is responsible for the work and that
any assignee other than `pat` denotes a foreign claim. Adapt that convention to your source; a shared
account needs instance-specific markers instead. The example is read-only; publishing claims is the
source adapter's responsibility. Fail closed if the configured limit may truncate the source list.

```bash
#!/usr/bin/env bash
set -euo pipefail
gh issue list --repo acme/app --label ready --limit 1000 --json number,title,body,assignees |
  jq 'if length >= 1000 then error("source may be truncated") else
        {items: map({ref: ("ACME-" + (.number | tostring)), title, intent: .body,
                     owner: "pat", claimed_by: ([.assignees[].login | select(. != "pat")] | join(","))})}
      end'
```

If more issues exist than the command can read, treat that as a failure or paginate to completion rather
than returning a truncated list.

### Example: a Beads source

[Beads](https://github.com/gastownhall/beads) is an agent-facing task graph. Treat it as a source, like any
other: it supplies ranked, unblocked work and Metronome decides what runs. This command reads `bd ready`,
which already excludes in-progress, blocked and deferred issues, and does not write back to Beads.

```bash
#!/usr/bin/env bash
set -euo pipefail
limit=500
bd ready --json --limit "$limit" --label ready |
  jq --argjson limit "$limit" 'if length >= $limit then error("source may be truncated") else
        {items: (sort_by(.priority) | map({
           ref: .id, title, intent: (.description // ""),
           criteria: [(.acceptance_criteria // "") | split("\n")[] | select(length > 0)],
           owner: (.assignee // .owner // "team"), owner_defaulted: ((.assignee // "") == ""),
           labels: (.labels // [])}))}
      end'
```

Notes:

- The `ready` label is an example opt-in convention: it keeps agents' scratch beads out of the backlog.
- Beads priority 0 is highest, so ascending priority gives Metronome's rank order.
- `ready` hides blocked beads, so a blocked bead appears only after its blockers close. To keep a blocked bead
  visible and ordered, map its `blocks` dependencies to `after` and read all open beads instead.
- A bead's status is not Metronome's status. Do not mirror Metronome's progress into Beads; a runner may use
  Beads privately inside a slice.

## Publishing back to the source

```sh
metronome publish --workstream example --name board --every 1m -- ./publish-to-source.sh
```

The named workstream must exist. Each name has a durable cursor scoped to that workstream. A new name
starts at the beginning of the log. Use one running command per name; a concurrent cursor advance is
rejected, but commands may already have made external changes. The service hands the publisher transitions
in batches of at most `--batch` (default 100, range 1–1000), except that transitions from one event are never
split across batches. One round drains available batches. Ordinary empty batches do not invoke a command; publishers
with stored health can request the idle housekeeping described below.
Without `--every`, or with `--every 0`, it runs once. A positive interval runs immediately and periodically
until interrupted. Do not use `--request-id`.

The command reads one JSON object per line on stdin. Its stdout and stderr pass through. Only a successful
exit with valid publisher state advances the cursor. Failure leaves the cursor unchanged, and the next round
offers the same transitions again (at-least-once delivery). Periodic runs continue after failures; one-shot
runs exit nonzero. Commands must make repeated delivery safe.

Along with the caller's environment, the command receives:

- `METRONOME_WORKSTREAM`: the workstream name.
- `METRONOME_PUBLISHER`: the publisher name.
- `METRONOME_PUBLISHER_STATE`: a private temporary file containing the publisher's opaque JSON state, initially
  `null`. Write a replacement JSON value (at most 256 KiB) here, preferably by atomic rename. The service commits
  valid changed state even when the command fails or is interrupted, without advancing the cursor in that case.
  Saving state has a separate five-second timeout so an interrupted round can finish recording its progress. The file is removed
  after the round. Never put credentials in it: state is stored in the event log.

### Stored publishers

A publisher declared in the instance file needs a configuration change and a restart. An owner or
operator can instead run a publisher the operator registered once, without restarting `serve --config`:

```json
"commands": [{"name": "chat", "kind": "publish", "command": ["./publish-to-chat.sh"],
  "params": [{"name": "channel", "pattern": "[a-z-]+"}]}]
```

```sh
metronome publisher add WORKSTREAM NAME --command REGISTERED [--every DURATION] [--batch N] [--github-owner OWNER] [--param KEY=VALUE ...]
metronome publisher set WORKSTREAM NAME [--command REGISTERED] [--every DURATION] [--batch N] [--github-owner OWNER] [--param KEY=VALUE ... | --no-params]
metronome publisher pause|resume|remove WORKSTREAM NAME
metronome publisher list WORKSTREAM [--json]
```

The same operations are `GET` and `POST /v1/workstreams/{name}/publishers`,
`POST /v1/workstreams/{name}/publishers/{publisher}` (set, changing only the fields given),
`POST .../publishers/{publisher}/remove`, `.../pause` and `.../resume`, and the MCP tools
`list_publishers`, `add_publisher`, `set_publisher`, `remove_publisher`, `pause_publisher` and
`resume_publisher` (see [MCP](runners.md#managing-publishers-from-mcp)). Each surface gives the same result.

- **Registered commands only.** `--command` names a `commands` entry of kind `publish`. A raw command line,
  an unregistered name, or an intake or dispatch command is refused and nothing changes. Parameters must be
  declared by the command and reach it as `METRONOME_PARAM_<NAME>`, as for stored sources.
- **Authority.** Workstream owners and instance operators can add, set, remove, pause and resume;
  collaborators, other people and run tokens are refused, as for `workstream set` and stored dispatchers.
  Anyone who can read the workstream can list its stored publishers; run tokens cannot.
- **Names.** A stored publisher shares its workstream's loop namespace: a name used by a file-declared
  publisher or dispatcher, or by a stored source, dispatcher or publisher, is refused. File-declared
  publishers are not managed at runtime and run exactly as before. If a later file change declares a
  publisher with the same name, the file loop runs and the stored one shows as stopped in loop health.
- **Position in the stream.** A new stored publisher starts at the beginning of the workstream's
  transition stream, as a new file publisher does, even if a publisher of the same name ran before.
  Pause stops its loop until resume; resume continues from where it stopped. `set` restarts the loop with
  the new definition and keeps its cursor and state. A round in flight when the publisher is paused,
  changed or removed cannot advance its cursor, so those transitions are offered again.
- **Defaults.** `--every` defaults to `5m` and `--batch` to 100 (1 to 1000).
- **GitHub credentials.** The registered command's `github_owner` and `github_permissions` choose the GitHub
  App token exactly as a file publisher's do, so which installation a stored publisher can reach stays under
  operator control. A stored publisher's `--github-owner` may only repeat the owner the operator set on the
  command; any other value, or any value when the command sets none, is refused. If an operator later
  changes or removes the command's `github_owner`, a stored publisher naming the old owner does not start
  after restart and shows as stopped in loop health until an owner or operator sets it again. Tokens and other
  credentials are never written to publisher state, events, errors, loop health, logs or the list output.

`workstream_publisher_set`, `workstream_publisher_removed`, `workstream_publisher_paused` and
`workstream_publisher_resumed` are new, forward-only events: replaying a log written before them gives the
same state as before, and an older binary cannot replay a log that contains them. Archiving a workstream
requires removing its stored publishers first.

## Transition contract

The stream is additive-only: ignore unknown fields and transition names. Names describe state changes, not
internal events. Ready items added, shelved or restored by intake do not produce transitions. Sort by emission
order, not timestamp; sequence values can repeat for several transitions caused by one event. Deduplicate
using `(seq, transition, slice_id)` within a workstream's stream. Slice changes precede item changes for the
same event; ask changes follow them.

```json
{"seq":42,"at":"2026-11-27T10:00:00Z","workstream":"example","item_id":"I3","ref":"acme/app#7","slice_id":"I3.1","transition":"pr_open","from":"submitted","pr":{"repo":"acme/app","number":12,"head":"abc123"},"actor":"github"}
```

For example, dropping one slice acknowledges that slice without releasing the parent claim. If the
remaining work later finishes, a separate item-level `done` transition completes the item:

```json
{"seq":43,"item_id":"I3","ref":"acme/app#7","slice_id":"I3.1","transition":"slice_dropped"}
{"seq":51,"item_id":"I3","ref":"acme/app#7","transition":"done","dropped_slices":["I3.1"]}
```

For compatibility, `"transition":"dropped"` with a nonempty `slice_id` is also a slice drop. An absent
or empty `slice_id` makes `dropped` an item drop, which retains the publisher's normal status and claim
release behaviour, even when it shares a sequence with a slice drop. `done.dropped_slices` records the
explicitly abandoned work; it does not say that those slices merged.

| Field | Meaning |
| --- | --- |
| `seq`, `at` | Log sequence and event time (RFC 3339). |
| `workstream`, `item_id`, `ref` | Workstream, local item ID and source reference. |
| `transition`, `from` | Transition name; previous status (omitted for asks). |
| `actor` | Who recorded the change. |
| `slice_id` | Present for slices and asks about slices. |
| `dropped_slices` | Optional on `done`: IDs of explicitly dropped work, not merged or completed slices. |
| `pr` | When known for a slice: `repo`, `number`, `head`. |
| `runner`, `branch` | Runner on claim; branch on submission. |
| `ask` | On ask transitions: `id`, `type`, `question`, `owner`, and `answer` when answered. |
| `takeover` | When captured, the frozen source `assignee` and `state` for the item at the time of the transition. |
| `adopted_seq` | For adopted refs in paired batches, the latest adoption event's sequence. Older takeover snapshots are omitted. |

| Transition | Meaning |
| --- | --- |
| `planning`, `ready` | Plan started or returned to Ready. |
| `executing` | Plan approved or release approval withdrawn. |
| `awaiting_release`, `releasing` | Waiting for or holding a Release slot. |
| `done`, `dropped` | Item finished or abandoned. |
| `slice_dropped` | Slice abandoned; publishers acknowledge progress without changing parent status, claim, PR links or stored baseline. A `dropped` record with `slice_id` is treated the same way. Item-level `dropped` has no `slice_id` and retains normal claim release behaviour. |
| `claimed`, `submitted` | Slice claimed or submitted. |
| `plan_claimed`, `plan_proposed`, `plan_stalled`, `plan_superseded`, `plan_flagged` | Planning run activity at item level; ignored by the built-in publishers. |
| `adopted` | An existing PR is adopted into a slice with its branch and head. |
| `pr_open`, `in_review`, `approved`, `merged` | PR stages, including return to PR open on approval withdrawal and return to review after a fix outside a run. |
| `rework` | Failed checks, requested changes, a trusted command, new review comments after the quiet period, conflicts, a behind branch requiring rework, a failed branch update or failed checks after approval. |
| `stalled`, `parked`, `flagged` | Slice waiting, returned to queue, or flagged. |
| `asked`, `answered`, `ask_timed_out` | Human ask raised, resolved or timed out. |

See [review comments](runners.md#review-comments) for per-workstream trigger, trust and reply footer settings, including
the visibility-based `auto` default and explicit bot allowlist. If review activity is incomplete or a
required permission lookup fails, the poller reports the error rather than publishing an approval or
review-driven rework transition for that slice.
Merge-related rework that withdraws an approval publishes `pr_open` followed by `rework`.

## Writing a publisher

A publisher owns the source workflow and credentials. For example, this command consumes the stream and
prints the source reference and transition for another integration to handle:

```bash
#!/usr/bin/env bash
set -euo pipefail
while IFS= read -r transition; do
  printf '%s\n' "$transition" | jq -er '[.ref, .transition] | @tsv'
done
```

An actual source adapter should exit nonzero on a failed write, keep its own last-written values in the state
file, and use repeat-safe source operations. Do not acknowledge partial work as complete.
Custom paired publishers should reset only the matching entity's baseline when its nonzero `adopted_seq`
changes. The publisher batch can include `adopted_away`, a map of ref to last departure sequence for that
pair's intake target, restricted to departures after the pair's cursor. The child receives the same map as
a JSON file at `METRONOME_PUBLISHER_ADOPTED_AWAY` (empty when absent). Before processing the batch, use the
map to retire only matching obsolete pending targets whose recorded sequences precede the departure. Use the
same entity identity as normal transition handling and persist cleanup even if a later transition fails.
Stored source metadata records `slice_mirror_since` when a nonempty `slice_type` is first recorded or
when that type or either target changes. Unrelated edits preserve it; removing the type clears it.
Publishers opt into slice lifecycle records with `--slice-lifecycle` on standalone `metronome publish`,
or `?slice_lifecycle=1` on either batch route:

- `/v1/workstreams/{name}/publishers/{publisher}/batch`
- `/v1/workstreams/{name}/sources/{loop}/publisher/batch` (in-process loops only)

An absent or empty query value keeps legacy behavior; other nonempty values are invalid. Without opt-in,
lifecycle records are filtered before pagination and all new metadata is omitted. Page sizes, `more`,
cursors and original records stay unchanged. Records sharing an event sequence are never split.

Approval emits `slice_created` in slice order before `executing`. Adoption emits `slice_created`,
`adopted`, then `executing`. Amendments emit all appended creations before `slice_updated` for replaced
slices whose title or predecessors changed; notes-only edits emit no update. Withdrawal emits
`slice_superseded` in withdrawn slice order before the item's `planning` or `ready` transition.
Every slice record carries `plan_gen` and `slice_created_seq`. Replacements preserve both; appended slices
use the current generation and amend sequence. Replanning increments the generation even when IDs are reused.
Creations and updates also carry `slice_title`, `slice_after` (predecessor IDs) and `slice_after_seq`
(predecessor ID to original creation sequence); empty values are omitted. `superseded: true` marks
any slice record for a missing slice or an older generation.

Paired batches with a positive stored mirror cutover report `slice_cutover`, the maximum of
`slice_mirror_since` and the item's source adoption sequence. Standalone batches leave it zero (omitted).
Only slices with `slice_created_seq > slice_cutover` qualify for paired child mirroring;
older slices remain pre-cutover and keep routing to the parent. Standalone `ado publish` supports child
mirroring through `--slice-type`; a stored ADO source enables it with the `slice_type` parameter (see
[Azure slice children](configuration.md#azure-slice-children)).
Changing or removing mirroring configuration does not change intake/publish
targets or Ready items. Children already created under
an old configuration remain open with their active markers; they are not automatically retired.

Every publisher invocation in a round receives the same fresh `METRONOME_PUBLISH_ROUND`; the next round
gets a new value. Config-aware loops also provide `METRONOME_PUBLISHER_CONFIG`, including an explicitly
empty desired config. Inherited values cannot override these variables. The optional `metronome_health`
object in opaque publisher state has this shape:

```json
{"metronome_health":{"has_pending":true,"config":"example-config","tracked_refs":{"ACME-1":42},"issues":[{"key":"I1.1","code":"pending","summary":"Waiting for a dependency"}],"issues_overflow":0}}
```

An empty first page permits at most one invocation with empty stdin when `has_pending` is true,
a checked nonempty stored `config` differs from the desired config, or an `adopted_away` departure
strictly exceeds the same ref's `tracked_refs` sequence. Equal, older and untracked departures do not
trigger cleanup. Missing or malformed health requests no work. A round processing nonempty pages does
not add an idle drain. Housekeeping can save valid state but never advances the cursor; clearing pending
work, config or tracked refs stops subsequent invocations for that cause.

Persisted `issues` and `issues_overflow` appear in the same successful round's loop summary and stay visible
on later clean rounds until the publisher clears them. Summaries preview up to three retained issues
with their codes and slice IDs, sharing a bounded text budget; remaining issues and overflow are counted
separately. Overflow without an issue is visible too.
Publishers clear issues when resolved, including successful create/link, merge, withdrawal, item completion
or drop, departure, and configuration change/removal as applicable. Fixed-format stderr warnings
`slice <id>: ...` and `AB#<id>: slice <id>: ...` are captured alongside invalid-State warnings.
Summaries redact secrets before truncating and retain bounded Unicode text. Invalid state, command failure,
interruption and optimistic cursor conflicts retain the existing failure and partial-state rules.

The publisher state limit remains 256 KiB and built-in completed-record bookkeeping is unchanged.
ADO child mirroring uses a 240 KiB active-plan/state budget. Queue saturation can drain automatically when holds lift;
multi-item budget recovery can prune departed bindings while holding the cursor and preserving completed
progress. If a single sequence or irreducible active set exceeds that budget, removing `slice_type` is a
destructive escape hatch: it clears mirroring state and discards unprocessed mirroring on the blocked page
so the cursor can advance. This recovery does not retire remote children.

Custom publishers using a GitHub App get read-only tokens by default; publishers that write must set
`github_permissions: write` or pass `--github-permissions write`.

## Built in: GitHub Project publisher

```sh
metronome publish --workstream example --name board --every 1m -- metronome github publish --project acme/3 --instance laptop-a
```

The command uses `gh` and requires project write access (`gh auth refresh -s project`) and issue write access.
For a [GitHub App](github-app.md), grant the publisher permissions and give `--assignee LOGIN` explicitly.
This direct built-in invocation gets the full installation token automatically when `metronome` resolves to
the running binary. A shell wrapper or a different binary needs an explicit write opt-in.
It resolves issues by `OWNER/NAME#N` or by a unique `Metronome: REF` line in a project issue's body. Unmatched
or ambiguous body refs are reported and skipped. An issue addressed directly outside the project can still
receive claims, PR comments and closure, but its Status is skipped. Failed reads or writes and missing project
fields or options fail the round. `--status-field` names the single-select field (default `Status`).
The GitHub Project publisher ignores `takeover`.

| Default Status | Transitions |
| --- | --- |
| Ready | `planning`, `ready` |
| In progress | `claimed`, `adopted`, `submitted`, `pr_open`, `rework` |
| In review | `in_review`, `approved` |
| Done | `done` |

All others leave Status alone. Use repeatable `--map TRANSITION=OPTION` to override the mapping, or
`--map TRANSITION=` to unmap one. For items with several slices, the latest mapped transition wins.
The publisher reads the board at the start of each invocation. It stores the last Status it wrote (or adopted
when already equal) next to the cursor, not in a GitHub field or a machine-local file. If the board differs
from that value, it leaves the human edit alone, even if it happens to match the next mapped target. On the
first observation a matching target can be adopted without a write. This protects
edits between runs; a human edit racing a write within the same round is not an atomic compare-and-set.

The first record carrying a distinct PR adds a comment linking it, with a marker to prevent duplicate comments
on retries. `claimed` adds the instance label and assigns the issue to `--assignee` (default the `gh` login).
`adopted` adds the instance label without assigning the issue.
Records referring directly to a PR rather than a source issue are skipped with a note, including subsequent
transitions for that item.
On `done` the issue is closed as completed; item-level `done` and `dropped` clear this instance's claim.
Slice drops leave the issue unchanged, including its claim and PR links. Completed
transition keys are kept in publisher state to avoid replaying successful operations in a partially failed batch.
Running `github publish` directly without the state file is supported but warns that last-written values will
not persist; use `metronome publish` for normal operation.

## Built in: Azure DevOps publisher

```sh
metronome publish --workstream example --name board --every 1m -- metronome ado publish --org https://dev.azure.com/example --project acme --instance laptop-a --assignee pat@example.com
```

Give the intake and publisher the same `--instance` and `--assignee`. Credentials stay with `az` (an az login or
`AZURE_DEVOPS_EXT_PAT`); the publisher needs permission to edit work items. `--assignee` is required and
normally contains the identity's unique name or sign-in email. Only `AB#ID` references from ADO intake
in the selected project are addressed; other refs and project mismatches are noted and skipped. Without
`--slice-type`, publishing keeps the parent-only behavior described below. Removing the flag clears any
previous mirroring state once, including on empty stdin, without ADO calls for that cleanup.

| `--process` | `claimed`, `adopted` | `done` |
| --- | --- | --- |
| scrum (default) | Committed | Done |
| agile | Active | Closed |
| basic | Doing | Done |
| cmmi | Active | Closed |

Other transitions leave state alone. Repeatable `--map TRANSITION=STATE` overrides the preset regardless
of flag order; `--map TRANSITION=` unmaps a transition. `--no-default-map` starts with no preset entries.
`--map 'TYPE:TRANSITION=STATE'` defines a replacement for a case-insensitive work item type match, and
`--map 'TYPE:='` disables State writes for that type. An unlisted or missing type uses the fallback map.
In an `ado` connector profile, flat `state_map` entries replace the preset rather than overlaying it,
and `{}` disables all State writes. A type-only map keeps the preset as the fallback; a mixed map uses
its flat entries as the fallback. State names must be valid for the work item type.
The latest mapped transition wins. As with GitHub, the last state written or already equal to the target
is kept with the cursor. If the current state differs from that value, even if equal to the next target,
the publisher leaves it alone.

`claimed` adds `metronome:claimed:INSTANCE` to the semicolon-separated tags and assigns only an unassigned
item whose assignment has not been changed since the publisher last set it. `adopted` tags without assigning.
Item-level `done` and `dropped` remove only this instance's tag and clear only an assignee the publisher added and
which remains unchanged. Each distinct PR is linked once using a Hyperlink to its GitHub URL; this is not
an ArtifactLink and does not require a GitHub connection ID or count as an intake PR claim.
Mirrored child retirement also preserves existing Development-panel PR ArtifactLinks and unrelated
relations while swapping the active marker and applying the mapped dropped State.
Slice drops do not change the work item, its claim or its links.

Give `ado publish` the same `--take-assigned` list as intake; `--instance` and `--assignee` are still required.
If the transition's `takeover` names a listed person and the publisher does not already hold the assignment,
`claimed` and `adopted` add the claim tag without writing State or Assigned To. PR linking still works as
usual. The initial baseline is `takeover.state`, not the live State at first publish. Later mapped
transitions, including `done` and custom maps, leave a human-edited State alone and report the change.
When live State still matches the baseline, the publisher writes the mapped State only if it differs.
`done` never unassigns a taken item.

The publisher state file records the source of the State baseline in `baseline`. For taken items, the
conflict note says `changed since takeover (S)` while the takeover baseline is in use, even if live State
already matched a mapped target. After the publisher writes State, the note says
`changed since Metronome set S`. For older state files without `baseline`, it says
`changed since Metronome recorded S` until the publisher writes State.

With a publisher state file, takeovers stay protected across rounds, even after removing `--take-assigned`,
until `done` or `dropped`. Without a state file, the flag and the takeover snapshot must be present in each
round to protect the item.

The publisher batch-reads work items with relations, then applies a JSON Patch for each transition that needs writes:

```sh
az devops invoke --org ORG --area wit --resource workitems --route-parameters project=P id=N type=/../N --http-method PATCH --in-file TMP --media-type application/json-patch+json --api-version 7.1 --detect false --output json --debug
```

Each patch begins with a `test /rev` operation to reject intervening edits. When a PATCH response omits
relations, the publisher retains previously read hyperlinks and successful additions for the rest of the round.
It also retains the work item type if omitted. The private request file is removed after the call, and failed
commands disclose neither az stdout nor stderr.

Only an az exit failure on a PATCH containing State triggers a lazy `GET wit/workitemtypes` check for a known
work item type. The publisher caches metadata by project and type within the batch and ignores the empty
source key for initial creation when checking update transitions. If the target is absent
from the State list, or explicitly disallowed from the current State, the publisher leaves State and its
baseline alone. For a State-only patch with an explicitly forbidden transition, it also rereads the item to
confirm revision, project and State still match. Any other operations can retry once under the original
`test /rev` guard. If isolation succeeds, the publisher reports `AB#<id>` on stderr, completes the record and
continues. A failed fallback, inconclusive metadata or other write failure fails the round and holds the
cursor. Completed transition keys and last-written fields are saved in publisher state for retries; without
the state file those values do not persist. PATCH and metadata handling are tested with recorded-shape
fixtures; behavior against a live Azure DevOps organization is unverified.

Supervised publishing includes acknowledged invalid-State warnings in healthy round summaries, even across
multiple pages. If a later page fails, the loop still reports the failure and surfaces the pending warning
on clean recovery. Idle rounds retain the warning until a later clean non-empty round.

### Opt-in slice children

To mirror slices one level below a parent, opt the feed into lifecycle records and choose a child type:

```sh
metronome publish --workstream example --name board --slice-lifecycle --every 1m -- metronome ado publish --org https://dev.azure.com/example --project acme --instance laptop-a --assignee pat@example.com --slice-type Task --slice-since 42 --map 'Task:claimed=Doing' --map 'Task:done=Done'
```

Use `--slice-type 'Product Backlog Item'` for Feature parents or `--slice-type Task` for Product Backlog
Item parents, with States valid for that type. The publisher requires `METRONOME_PUBLISHER_STATE` and
exactly one of `--slice-since SEQ` (standalone; explicitly supplied zero is allowed) and `--server-cutover`
(use each record's positive `slice_cutover`). Cutover flags and an explicitly supplied
`--max-children-per-item` require `--slice-type`. All slice identities must have the form `I1.1` with
positive components, positive `plan_gen` and positive `slice_created_seq`; missing lifecycle metadata
reports `--slice-lifecycle`. The whole batch is validated before any `az` invocation.

Slices created at or before cutover keep routing execution transitions and PRs to the parent, including
claimed, pr_open and merged. A later `slice_created` creates a child, with a Hierarchy-Reverse parent
relation and title truncated to 255 UTF-16 code units. `--board-url` overrides `METRONOME_BOARD_URL`; a safe
absolute HTTP(S) URL adds a Hyperlink to `<board-url>/items/<item_id>`. Omission needs no board link.
The child carries `metronome:slice:INSTANCE:SLICE_ID:gN`. Before each create POST, project-scoped WIQL
uses `[System.TeamProject] = @project` to look up both active and retired markers, followed by exact
client-side tag matching. A valid active match binds; a retired match prevents recreation on empty-state
replay. Multiple matches report `ambiguous_marker`; wrong type or parent reports `marker_elsewhere`.
Neither conflict permits a create or a write to the matching work items.

Post-cutover slice States use the selected per-type map. `merged` falls back to `done` only if `merged`
is absent; explicit empty transition or type maps disable that write. PR Hyperlinks go only to the child.
Parent claims, assignment, takeover protection, claim release and parent-level State effects stay on the
parent. Releasing a run clears its parent's claim and Metronome assignment; child State changes only when
`claim_released` is mapped. An unbound transition without pending creation reports `child_missing`, with
no parent fallback. Invalid child States are isolated through metadata checks and reported as `invalid_state`.

`--max-children-per-item` defaults to 10 and must be positive. It limits create attempts per parent per
round across pages sharing `METRONOME_PUBLISH_ROUND`, or per invocation when unset. Deferred creates
coalesce later State, title and PR updates, including adopted PRs. HTTP 403 (`create_forbidden`) and
429 (`create_rate_limited`) hold all remaining child calls in the round. Parent records can continue
until queue saturation.
Definite create rejection reports `create_failed`; an uncertain POST reports `create_ambiguous` and leaves
a durable lookup-only fence. No absent lookup authorizes another POST for an uncertain generation.
Once its marker becomes visible it binds and clears the fence. Other retry codes include `lookup_failed`,
`child_update_failed` and `retire_failed`. These fixed codes and slice IDs appear in stderr and persistent
`metronome_health.issues`, and therefore in `LoopStatus.Summary`, until resolved or cleaned up.

`slice_updated` edits the bound child's title or a deferred title. `slice_superseded` cancels never-attempted
creates before draining: after reading the entire page and configuration and pruning adopted-away work,
the publisher cancels every matching pending generation before any create. Supersession on a later page
cannot undo a completed create: bound children retire, while uncertain POSTs retain the same bounded
lookup-only fence.
Unbound superseded or pre-drain-canceled history has no child effects and does not report `child_missing`;
parent ownership effects still apply. Execution records matching a retired marker are also no-ops for
the child, and a visible retired marker clears stale lookup and missing-child issues while retaining
rejected-State evidence from a tag-only retirement. Bound and ambiguous work drains normally before
retirement runs in current-page record order.
Retirement moves to mapped `dropped` State when mapped and swaps the active tag for
`metronome:slice-retired:INSTANCE:SLICE_ID:gN`, preserving unrelated tags and never deleting a child.
Failed retirement stays pending. An uncertain invisible create remains lookup-only retirement work with
`has_pending=true` until visibility or exhaustion of the retire limit after the create age floor,
even when the same slice ID is reapproved in generation N+1. Exhaustion leaves terminal evidence and
may leave a late-visible child open remotely; inspect it separately.
A rejected mapped retirement State is isolated with a tag-only PATCH; its `invalid_state` issue remains
visible after retirement until item cleanup or a configuration reset. Lookup-only retirement with no
attempted create finishes when a clean marker lookup finds nothing.
Both active and retired tags accumulate in ADO; remote children and their tags are not garbage collected.
Without `--slice-type`, even isolated empty or null mirroring fields are removed once on empty stdin,
with zero ADO calls and no changes to parent bookkeeping or replay progress.

Local bindings, pending work, ambiguous entries and issues are pruned on item done/dropped, completed
retirement, adopted-away departures newer than their adoption watermark, and slice type/configuration changes
or removal. Departure and configuration cleanup also works on empty stdin without provider calls for that
cleanup. Changing or removing `slice_type`/`--slice-type`, on a stored source as on a standalone publisher,
leaves previously mirrored children open with active markers. `metronome_health.config` uses
`METRONOME_PUBLISHER_CONFIG` when supplied (including explicit empty), otherwise the slice type;
`tracked_refs`, local pruning and record filtering all use the same adoption sequence (zero for the original
source), not the slice creation sequence. Equal or older departures leave retained work in place without
repeatedly requesting idle housekeeping. Departed records are acknowledged without reading their ADO parents;
deleted or inaccessible departed items cannot block live items. Deferred lookup retries preserve retirement
`invalid_state` evidence when a retired marker appears.

Pending and ambiguous operations plus retained issues share a 100-operation cap. At most 20 informational
issues are stored; excess issues count in `issues_overflow`, and issues yield operation/byte space to durable
work. Informational reports alone cannot cause `queue_full`. Every complete candidate state, including
parent bookkeeping, completion keys and health, must fit 240 KiB before admitting external work.
String reservations compare their JSON-escaped byte lengths, including parent State and takeover baselines.
A durable pre-POST fence reserves either a binding or ambiguity outcome. The remaining 16 KiB under the 256 KiB
server limit is reserved for saturation diagnostics and completed progress. `queue_full` and `state_budget`
are deliberate failure-isolation exceptions: the publisher saves completed progress, exits nonzero and
holds the cursor, without dropping deferred creates or POSTing an overflowing create. A compact `failure`
field retains the saturation code even when all 100 operation slots contain durable work; the diagnostic
also appears as a health issue when an issue slot is available. Transient saturation diagnostics are
removed before the next drain and recreated only if that run saturates again. Deferred work drains with
previously acknowledged updates; current-page records then apply or coalesce in chronological order,
so later States and titles are never applied ahead of earlier records. Bound retries preserve all
coalesced links, titles and States. Non-destructive
recovery drains queues once a hold lifts, or prunes departed items through
`METRONOME_PUBLISHER_ADOPTED_AWAY` to release space before replay. A single sequence or irreducible active
set can still exceed 240 KiB. Removing slice type is a **destructive escape hatch** that discards mirroring
for the blocked page; it is not equivalent to draining or pruning.

#### Predecessor links

`slice_created` and `slice_updated` carry the slice's sibling predecessors in `slice_after` and their
creation sequences in `slice_after_seq`. Each predecessor created after cutover (`slice_after_seq` above
the cutover) becomes a `System.LinkTypes.Dependency-Reverse` relation on the successor child pointing to the
predecessor child's work item URL. A predecessor created at or before cutover, or with a missing or zero
sequence, is pre-cutover: no link is added or queued for it.

- **Ownership.** The successor's binding records the predecessor child IDs Metronome added
  (`predecessors`). Only those links are ever removed. A matching Dependency-Reverse link a person added
  is left alone and never recorded, and links to other work items are never touched. IDs are recorded
  only after a successful add PATCH. A recorded desired ID absent on a live read is durably cleared
  before replacement. If ADO accepts an add but the response is lost or the process crashes before
  ownership is committed, the link remains unowned and is left alone on amendment.
- **Deferral.** If a predecessor child is still queued for creation or lookup, the successor keeps
  link-only work in Pending (counted toward the 100-operation and 240 KiB caps like other work) and adds
  the link once both children are bound: later in the same run when the predecessor binds then, otherwise in
  a later round. A predecessor whose `slice_created` record is still unprocessed in the batch, including on
  a replay after `queue_full`, is waited on. A predecessor that can no longer bind, such as
  a rejected create or a retired slice, is dropped rather than waited on.
- **Ordering.** Link changes are fenced in Pending before each PATCH, so a crash leaves them to the next
  drain. Obsolete recorded links are removed first,
  in one PATCH of `remove /relations/<index>` operations in descending index order after a fresh
  `$expand=relations` read. Across every `slice_updated` record of one sequence, and across the startup
  drain, all removals run before any add, so an amend that reverses an edge never adds the new edge
  while the old one remains. A removal left pending for retry pauses adds only for that item's generation
  until a later run; terminal failures do not pause adds. Global round holds still apply.
  Each add is its own PATCH guarded by `test /rev`.
- **Failures.** 401/403/407/429 hold the round and 404 reports `child_missing`. A child the fresh read shows
  in another project, of another type or under another parent ends as `marker_elsewhere` and keeps its
  relations. Timeouts, 409/412 revision conflicts, 5xx and unclassified failures keep the link work pending as
  `child_update_failed`. Any other rejection, such as an opposite link someone added by hand, reports
  `link_failed` on that slice in `metronome_health.issues` without failing the batch or holding the cursor;
  the run does not retry that link. `link_failed` clears on a later link sync for the slice without
  rejections, on `merged`, supersession or retirement, on item done/dropped, and on a slice type or
  configuration change.
- Item completion (done/dropped) sends final States only and does not change links.

**Unverified:** live create POST, WIQL marker indexing and exact Azure response behavior are covered by
recorded-shape fixtures only. So are live Dependency-Reverse adds and index-based removes (including a
`remove` operation that carries a null `value`), the status ADO returns for a cycle or opposite-link rejection
and for a `test /rev` conflict, and whether link PATCH responses include relations. WIQL itself uses POST but
is a lookup, not a create attempt. The durable fence protects retries after uncertainty; a process crash
between provider acceptance and an externally durable publisher checkpoint combined with WIQL indexing lag
remains an unverified residual window.

Child-create preflight lazily reads project/type and required-field metadata once per invocation,
before an eligible POST. Missing types and discoverable required caller fields without defaults report
`create_config`; unavailable or malformed metadata reports retryable `preflight_failed`. All `System.*`
fields are exempt from caller-required preflight checks; the server supplies them. Metadata cannot
prove all process rules; live POST, WIQL and metadata behavior remain **Unverified**. Empty or blank titles report terminal `create_failed`.
Titles are truncated to 255 UTF-16 code units without splitting a Unicode character. A definite 400 rejection of a
create, such as a title ADO still refuses, reports terminal `create_failed`, not `retry_exhausted`.
Supplementary characters count as two units; truncation keeps whole Unicode characters. The live ADO limit remains Unverified.

Definite create HTTP 4xx other than 401/403/407/408/429, marker conflicts (`marker_elsewhere`,
`ambiguous_marker`), and confirmed deleted children (`child_missing`) are terminal per-slice issues.
They remain in health and stderr notes and normally leave Pending/Ambiguous without idle retries.
An active item's uncertain POST with a marker conflict retains its lookup-only fence and
requests reconciliation.
While the item is active, a later explicit transition can look up a repaired marker. Incomplete
reads remain retryable; queued uncertain POSTs remain lookup-only and never authorize another POST.
Item-level `done`/`dropped` reconciles fences before pruning local tracking, retaining unresolved evidence.
Children require a matching per-type State map; without one only titles and links are updated.
Slice drops (`slice_dropped`, or historical `dropped` with a SliceID) never change parent State,
claim, assignment, takeover or publisher baseline, and never attach PR links. Pre-cutover drops
make no ADO calls when no other work is due and are durably acknowledged. Before draining,
current-page drops cancel queued uncreated children, including definitely-rejected 401/407/403/429
holds, and suppress creation for that generation in the batch. Uncertain POST fences remain
lookup-only. A later-page drop cannot undo an earlier successful POST. Bound or uncertain children still
reconcile and receive only child State updates: explicit per-type `slice_dropped` wins, otherwise
`dropped` applies; explicit empty disables the write. A drop retains the active marker and binding;
item-level completion remains separate. Exact-generation rejection evidence suppresses `child_missing`;
compacted ref-level scopes cannot prove rejection for another slice or generation.

Retry limits are per work type. Each counts charged failures, at most one per named publish round
(per invocation otherwise): `--create-retry-limit` (default 5) for creates, including uncertain POST
fences; `--update-retry-limit` (default 10) for bound child reads and updates; `--retire-retry-limit`
(default 5) for retirements, including the lookup-only retirement of an uncertain POST; and
`--lookup-retry-limit` (default 10) for lookup-only reconciliation that never POSTed. Limits must be
positive, and they and `--create-min-age` require `--slice-type`. A create, and the retirement of an
uncertain POST, also never gives up before `--create-min-age` (default `24h`, zero allowed) has passed
since the POST, or since the first charged failure of a never-POSTed create. State written before the
age floor existed starts the age at its first charged failure. Uncertain POST fences remain lookup-only
and never authorize another POST. The POST reservation counts no lookup failure. Payload changes restart
the count for bound and never-POSTed work; supersession and payload changes preserve an uncertain
POST's count and age. A marker found on the final lookup binds before exhaustion. Exhaustion leaves a
durable `retry_exhausted` issue naming the failing code and the active marker, and may leave an
invisible child open remotely. An exhausted update keeps its binding for later retirement or item
completion; an exhausted item-completion effect leaves `completion_unresolved`.
When a superseded generation has an unresolved uncertain POST, its retirement obligation stays in
Pending as lookup-only retirement work. Later supersessions, later generations of the same slice,
replayed pages and restarts keep it. The first marker lookup that finds the child retires it, and it
gives up only under the retire limit and the create age floor, with `retry_exhausted` naming the marker.
Definite non-hold 4xx rejections of active child reads, updates or retirements (except PATCH 409/412) are isolated as
`child_update_failed` or `retire_failed` without further idle retries; confirmed 404 remains
`child_missing`. An isolated non-final update retains the child ID for later retirement or item
completion, while discarding the rejected title, State and PR payload without idle retries.
Metadata may establish an invalid State after an unclassified az exit; remaining title, link or
retirement-tag effects must still succeed. HTTP holds, 408 and 5xx failures stay queued.
Transient and unclassified failures otherwise retain their queued work.
Never-POSTed creates and pending PATCHes keep their coalesced title, State, PR links and retirement
intent queued through unclassified, transient, 5xx and incomplete-response failures until their type's
limit, and for creates the age floor, is reached.
A prolonged outage may cause `queue_full`, holding the cursor until recovery drains the queue.
Backoff remains deferred to I162.

Caps and held work do not increment failures.
HTTP 401/407
(`create_auth_required`), 403 (`create_forbidden`) and 429 (`create_rate_limited`) from any child
call hold the round losslessly: WIQL, marker batch reads, GET, PATCH, create POST, metadata, and
subsidiary State-validation reads. No fallback PATCH follows a credential hold. Holds persist through
named-round pages (one invocation without a round ID). Parent read/PATCH failures leave current-page
records unacknowledged while preserving checkpointed child progress.
Credential holds never become `create_config` or uncertain POST fences for definitely rejected creates.
Persistent holds can reach `queue_full`; drain after fixing the hold. Explicit HTTP outcomes
from the transport drive these codes. The az process classifies explicit HTTP diagnostics from a
bounded 64 KiB stderr tail, reading only the HTTP status lines in az's `--debug` log (urllib3's request
line and `Response status:`) or az's final `ERROR:` line, never logged request or response bodies. A
failure with an HTTP status or a classified pre-HTTP kind returns status or kind only, never diagnostic
text or failed stdout. A failure with neither also returns az's own final error or exception line, at most
300 characters with control characters removed, after replacing the `AZURE_DEVOPS_EXT_PAT` value, URL
userinfo, `Authorization`/`Basic`/`Bearer` values, `pat`/`token`/`password`/`secret`/`sig` parameter
values and runs of 32+ letters and digits with `***`. That line can still carry an org URL, a field name
or a work item field value.
Failures before any HTTP response are classified apart from HTTP 4xx/5xx, from the same bounded stderr
and only when it names no HTTP status: a missing az binary (`az_unavailable`), a network, proxy or DNS
failure (`az_network`), and a login or token error (`az_login_required`). Login errors cover no login,
an expired login, no usable subscription and a rejected PAT. ADO answers a rejected PAT with
`TF400813`, which az prints without a status. Each holds the round like a credential hold. No pre-HTTP
failure counts toward any retry limit, and pending, ambiguous and fenced work stays queued unchanged.
Each kind is one `metronome_health` issue, not one per slice, and it clears on the next successful az
call. A login refusal or missing binary on a create POST means nothing was created, so the create stays
queued rather than becoming an uncertain POST. A network failure on a POST remains uncertain and uses
the lookup-only fence. Held and fenced work still counts toward the 100-operation cap and the 240 KiB
state budget, so a long outage can reach `queue_full`.
Conflicting statuses, bare process errors and other unrecognized text remain unclassified.
An unknown error after a create attempt remains an uncertain POST and uses the lookup-only fence.
Classification tests use stderr captured from real az runs (`internal/ado/testdata/az_stderr_*`);
other az versions remain **Unverified**.
Synthetic fixtures supply HTTP statuses; live az HTTP-status reporting, POST and WIQL behavior
remain **Unverified**.

Item-level `done`/`dropped` prunes the item's Slices, Pending, Ambiguous, issues, attributable overflow,
parent bookkeeping and tracked ref when its terminal record is acknowledged, preserving other items.
Completion performs one marker lookup for each uncertain POST or deferred lookup-only entry,
including never-attempted unbound slices and lookup-only retirement fences, even if the named-round
drain was already marked complete. A found child binds and receives final effects; retired matches
clear tracking. A miss, marker conflict or classified non-hold terminal lookup rejection leaves
`completion_unresolved` in `metronome_health.issues` (or bounded `omitted` overflow), never another POST.
Expired uncertain-POST fences (`retry_exhausted`), including identity and ref/adoption/code scope
omissions, convert to `completion_unresolved` without any ADO lookup or retry.

A bound child's final GET, update PATCH or retirement PATCH that receives a classified non-hold
terminal 4xx leaves `completion_unresolved` with the slice ID, child ID (`AB#<id>`) and HTTP status.
A bound `marker_elsewhere` identity mismatch leaves those IDs and that fixed reason without an HTTP
status. Health never includes raw az diagnostics. Completion stderr notes use `completion_unresolved`
instead of the active-work `child_update_failed`/`retire_failed` codes. Confirmed 404 remains
`child_missing` and prunes cleanly; State validation/stripping runs before terminal rejection.
401/403/407/429 holds, 408, transient, 5xx and unclassified read/PATCH or lookup failures retain
completion and parent ownership. Ordinary terminal diagnostics prune; unrelated evidence stays intact.
On item done, children named in DroppedSlices keep their dropped State rather than receiving done.
Acknowledged completion makes no later child lookup or retry and retains no active tracked ref.

PATCH 409/412 conflicts (including named Conflict and Precondition Failed diagnostics) skip invalid-State
handling: re-read the child, recheck project/type/parent identity, recompute effects against its fresh
revision, and retry once in the same round. Already-satisfied effects need no PATCH. A repeated conflict
keeps work queued and completion/parent ownership held for a later round. Fresh reads use the same
missing-child, hold, transient and terminal rejection handling as initial reads. State already stripped
as invalid stays stripped during the retry. Other terminal 4xx do not retry; preflight 409/412
classification remains `create_config`.
Parent-item PATCH 409/412 conflicts also skip invalid-State stripping, but fail the current round
for replay with a fresh read on the next invocation; they do not retry within the round.

Completion warnings survive pruning and clean rounds, then expire after 20 distinct **active**
`ado publish` rounds. `METRONOME_PUBLISH_ROUND` deduplicates pages; without it each invocation counts.
Creation, conversion and merging rounds do not count; merged scopes restart at age zero. Visible issues,
omitted identities/scopes and `unresolved_overflow` (completion evidence that lost attribution) age
consistently. Expiry subtracts only their own counts from `issues_overflow`, clamped at zero, and an empty
mirror envelope clears. Scope-cap/budget drops and evictions preserve their full unresolved counts.
Legacy counter-only overflow from other saturation remains conservatively counted and never expires.
Expiry deletes warning evidence without a durable trace and can happen quickly in a busy loop.
Warnings alone keep HasPending false and TrackedRefs empty: idle ticks do not invoke the publisher,
so warnings persist indefinitely while idle. Changing/removing slice_type/config also clears warnings
and destructively discards active mirroring; automatic departure housekeeping normally leaves warnings.

A successful lookup or terminal outcome clears resolved read/PATCH holds. A rejected create's
credential/permission/rate-limit diagnostic persists through marker binding, child updates and clean
rounds until a later create succeeds, or retirement/completion/departure/config cleanup removes its generation.
This distinction also survives issue overflow compaction.

Pending drains once per `METRONOME_PUBLISH_ROUND` (per invocation when unset), in creation-sequence
then natural numeric slice order. A 401/403/407/429 hold lasts through the round's later pages; held ordinary
creates defer before WIQL/batch reads. Supersession cancellation still runs on every page.
Item done/dropped attempts known children's mapped terminal State and coalesced title/PR effects before
pruning. It creates no new children and leaves active markers intact. Definite non-hold 4xx update rejections
are isolated and do not survive acknowledgment as retry work. Transient failures and holds leave
completion unacknowledged, preserving known-child updates and parent ownership for a later round.
Completion checkpoints children in deterministic order one at a time before acknowledging the item
or releasing its parent; saturation preserves unfinished bindings and leaves completion unacknowledged. Idle children with no mapped terminal State or staged
effects need no reads. Known pending retirements retain their dropped-State and retired-marker behavior
during this final attempt; unbound retirement fences receive marker reconciliation.
Omitted health issues retain at most 256 compact generation identities, then at most 20 additional
ref/adoption/code scopes. Individual resolution and retirement remove attributed identities; departure
or whole-code resolution clears aggregate scopes while other items remain tracked. Attribution yields
byte space to durable work. Unattributed counts remain
conservative until their tracking envelope is cleaned up.

## Built in: Notion publisher

For stored sources, opt in with `publish: true` on the
[`notion` source profile](configuration.md#built-in-source-profiles).

Run `metronome publish --workstream example --name notion -- metronome notion publish ...`, using
the same data source as intake. Keep `--name` stable: the parent commits the cursor and publisher
state under that name, including state from a failed round. Running the child on its own does not
persist state. The integration needs update permissions only when enabling writes. For a read-only
publisher smoke test, use a Notion integration without update capability and run the child with no
transition input to validate the schema and mapping before scheduling any writes.

The default mapping sets `In progress` for `claimed`, `adopted`, `submitted`, `pr_open`, `rework`,
`in_review`, and `approved`, and `Done` for `done`. Slice drops never change page status, links or
the publisher's stored page state. Repeat `--map TRANSITION=STATUS` to override;
`--map TRANSITION=` disables a mapping. Use `--no-default-map` to start with an empty mapping,
regardless of flag order; with no `--map` flags, only PR links can be written. Targets must already
be options. Mapping `planning` also
requires mapping `ready` so a return to Ready restores a status that intake recognises as ready.
For example, use `--map 'planning=In progress' --map ready=Ready` and configure `Ready` in the intake
command's `--ready-statuses`. The publisher only writes status/select by property and option ID and
never changes the people property.

A full page belonging to another data source is noted and acknowledged without writes. Unexpected
pages, invalid status properties or failed reads and writes halt the round. Inspect the named page
or fix access before retrying; `--skip-page ID` explicitly acknowledges the page without requesting
it, logs the skip and allows the cursor to advance. Use it only for the retry after a halt, then
remove it. Left in a scheduled command, it skips every later transition for that page, preventing
status and links writes. Repeat the flag for multiple pages. Pending writes for skipped pages are
converted into a recorded target so later human edits remain protected. The publisher notes malformed
`notion:` refs and advances past them without requesting a page.

On replay of a committed pending write, a live value equal to the target is adopted without
another write; a live value equal to the saved base retries the write. Any third value is treated
as a human edit and left alone, including on later mapped transitions while the baseline is retained.
Otherwise a recorded baseline differing from live always wins the guard check, even when live
already equals the requested target. If a write was lost from state but an older baseline remains,
the live value is left alone. With no committed baseline, live already equal to the target is
adopted and a different live value is written. These safeguards apply to retained state, not
concurrent edits between GET and PATCH; the state retains at most 1,000 pages.

`--links-property` names an optional rich-text property for PR links. An exact existing URL is
not appended again. Otherwise the publisher preserves existing text, links and annotations and
adds a newline when needed, then the link. A non-text element such as a mention, or 99 or more
existing elements, leaves links unchanged with a note without preventing the status write. A links
error fails the round; when status was already saved, a retry does not write status again.
