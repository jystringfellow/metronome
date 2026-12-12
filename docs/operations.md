# Running Metronome as a service

## Board polling and reverse proxies

`GET /v1/board` and `HEAD /v1/board` share a bounded, in-memory cache of up to 64 normalized
query variants (`archived`, `workstream`, `group`, `label`) per generation. Flow events, effective
loop-health changes (including expired gaps), and effective review-read changes invalidate the
generation. Duplicate/no-op review-read writes and unchanged health reports do not invalidate it.
Any loop run changes the board's health version, including a healthy run finding no new work,
because its reported timestamps change. A `304` happens only when no loop ran during the poll
interval and no other tracked state changed. Concurrent misses for the same retained
variant share one projection and JSON serialization; gzip is generated once when first requested.
The oldest completed entry is evicted first. If all 64 entries are still building, additional variants
are built without being retained or coalesced.

Clients may send `If-None-Match` with the last strong `ETag` to receive an empty `304` when unchanged.
GET and HEAD accept weak validators, validator lists and `*`; HEAD never sends a body. Authentication
and query validation happen first, including unknown-workstream checks. Validators distinguish readers,
encodings, normalized queries and service incarnations. Equally entitled readers share identical JSON;
there is no per-reader redaction. Every flow event changes the validator even when filtered JSON is
unchanged. Service/log replacement changes validators at the same log position, including when health
start times or in-memory review-read notes differ.

Responses use gzip when `Accept-Encoding` permits it at positive quality; absent encoding or explicit
`gzip;q=0` uses identity (even with a positive wildcard). gzip and identity have distinct strong ETags.
Both `200` and `304` carry `Vary: Accept-Encoding`, plus `Cookie` with browser sessions and
`Authorization` with OIDC. OIDC deployments retain `Cache-Control: no-store`; auth-off uses `no-cache`.
The browser sends its last successfully reconciled validator on each visible five-second poll. A `304`
skips event reads and preserves Last updated. Its first unchanged poll clears card highlights and the
changes-since banner; subsequent unchanged polls leave board DOM untouched, apart from clock ticks.
A `200` reconciles events, including detecting a replaced log, before installing the new validator.
Every successful refresh, including a `304`, still reloads open proposal details for the current reader
through their independently authorized endpoint. A board validator covers only the board: proposal
state or access can change separately, updating the detail view without changing Last updated.

Forward request `Accept-Encoding` and `If-None-Match` unchanged through a reverse proxy, and preserve
response `ETag`, `Vary`, `Cache-Control`, `Content-Encoding` and `304` status. Disable proxy recompression
and representation transforms for this endpoint: changing bytes without changing the strong ETag breaks
validation. Disable proxy response caching so every poll reaches authentication. For nginx, put
`proxy_cache off; gzip off; gunzip off;` in the `/v1/board` location; do not clear the upstream
`Accept-Encoding` request header, hide the response headers above, or enable filters such as `sub_filter`
on this route. Apply equivalent route-scoped settings with other proxies.

To measure the endpoint locally, run `go test -bench=BenchmarkBoard -benchmem ./internal/api`.
The fixture contains 150 items and 450 slices. It measures cold builds, warm responses and empty
conditional responses separately for identity and gzip, reporting time, bytes allocated and allocations
per request. Cold measurements include resetting the cache; warm measurements prime the representation
before timing. These are in-process handler measurements, without network or reverse-proxy overhead.

## Upgrading to read-only child tokens

With a GitHub App configured, intake, manager and custom publisher children now default to read-only
installation tokens. Before upgrading, set `github_permissions: write` on managers that file, label or
rank issues, including the built-in follow-ups and flakes managers, and on custom publishers that write.
Commands that read commit statuses also need `write`, because statuses are not included in the read set.
Use `--github-permissions write` on standalone loops. For enterprise-account installations, any child that
needs a token must opt into `write` per command: scoped minting accepts only `Organization` or `User`
installation targets. See [GitHub App permissions](github-app.md#app-permissions) for the scope and limits.

Paired-source GitHub publishers and direct `github publish` invocations of the running Metronome binary
keep their write access by default. A shell wrapper or another copy of the binary needs the explicit opt-in.
Metronome's own GitHub operations and setups without a GitHub App are unchanged.

## Staging and rolling back runtime loop management

Before upgrading an instance, take a database backup (for PostgreSQL, use the operator's backup
procedure). On a staging copy, configure harmless registered intake and dispatch commands and initial
owners. Add, list, set and remove one source and dispatcher using the CLI and API while `serve` stays up.
Confirm the imported refs, dispatched runs and board health match each revision, and that unauthorized
actors and run tokens cannot change definitions. Rehearse on the storage backend used in production.

Logs containing new owner, source, dispatcher or publisher events cannot be replayed by an older binary.
The stored publisher events (`workstream_publisher_set`, `workstream_publisher_removed`,
`workstream_publisher_paused` and `workstream_publisher_resumed`) are forward-only like the others.
Rehearse rollback by taking a backup before the upgrade, making management writes after upgrading,
and confirming the old binary rejects a disposable copy of the newer log. Stop the new service and
restore the pre-upgrade backup before starting the old binary; this discards writes after that backup.
Verify readiness and board state before reopening traffic. Never point both versions at the same live log.

Even a template-only dispatcher update requires a pre-upgrade backup for rollback. Older binaries
can replay that dispatcher-set event but bump the dispatcher revision, so they stop resuming recorded
remote runs. Reverting the template does not remove the event. Restore the pre-upgrade backup before
starting the older binary; this discards subsequent writes.

The `waits_notified`, `pr_ended`, `pr_notices_recorded`, `pr_stage_notices_recorded`, `pr_reopened` and
`team_notice_state_updated` events are also forward-only, including the staged fields on `pr_ended`.
Older binaries cannot replay these events, including once changed team notice state has committed.
To roll back after a notify loop has recorded delivery or a team notice loop has ended a PR, recorded
delivery or committed changed state, stop the upgraded service and restore a pre-event backup (such as
the pre-upgrade backup) before starting the older binary. Removing
the loop from configuration does not remove events already written.

`slack_ask_message` approval receipts are also forward-only. Actionable posts add
`recipient_id`, `action`, `plan_revision` or `amend_revision`, and a presence-aware `tier`
(including explicit zero). Button removal from an open but ineligible ask records `op: disable`.
Binaries that predate these fields or operations cannot replay the newer receipts; the previous
strict field decoder fails startup with `invalid Slack receipt payload fields` after the first
unsupported actionable post.

Answer receipts extend this forward-only boundary: an actionable `slack_ask_message` post with
`action: "answer"` and `recipient_id` has zero/omitted plan and amend revisions and no `tier` field.
The I144.1 binary rejects this post during replay with `invalid Slack ask action receipt`.
The boundary is crossed when the Answer button is posted, before anyone submits an answer.
An `op: "disable"` receipt for an answer-owner span is also forward-only: I144.1 does not
support disabling that span. Disable records carry no action metadata and follow ownership-span
validation, rather than producing the action-validation error themselves.
Disabling Slack, removing buttons or replacing the executable does not make an existing log compatible.

New ask post receipts also include presence-aware `posted_ref` and `posted_title`; eligible buttonless
approval posts can carry a revision without action metadata. Older strict decoders reject these fields
or revision-only combinations, so the forward-only boundary includes buttonless posts.

Back up before upgrading and before the first new receipt. Rehearse the new receipt and
rollback boundary on a disposable database copy using the actual older binary. To roll back,
stop the upgraded service and all writers, restore a compatible backup from before the unsupported
receipts, then start the older binary. This loses all writes after the backup. Verify readiness and board
state before reopening traffic. Never rewrite receipt events or run both versions against the
same live log. See [Slack decision recovery](slack.md#decisions-in-slack) for a temporary write
pause following an uncertain approval or answer. The next write automatically reconciles the stored batch
and resumes once history can be read and validated; no Slack re-click or restart is required.
Failed reads or unexpected history keep writes fenced.

An older binary that predates `remote_task_recorded` cannot replay that event, written by resumable
hosted remote execute, planning, and release dispatchers. To roll back across that event boundary, restore a
pre-upgrade backup before starting the older binary. A binary that does not support recovery for a stage
will not adopt its recorded runs; drain those runs before rolling back if their results must be collected.
Older binaries ignore the optional `dispatcher` on claims and `note` on run closures.

`workstream_dispatcher_paused` and `workstream_dispatcher_resumed` are also forward-only. To roll back
after either event has been written, restore a pre-upgrade backup before starting the older binary.
Resuming or removing a dispatcher does not remove its earlier pause events from the log.

Skill registry events written by `dispatcher set --skill OWNER/REPO//PATH@REF` carry
`by_reference: true`, which is also forward-only. An older binary ignores the field, so its startup
reconciliation removes every reference-registered skill the instance file does not declare and records
`skill_removed`; rolling forward again replays that removal. To roll back across this boundary, restore
a pre-upgrade backup before starting the older binary, or after rolling forward re-register each removed
skill with `skill add` or by binding it again with `dispatcher set --skill`. Bound dispatchers keep
their pins, but editing one is refused as an unknown skill until its name is registered again.

`workstream_groups_set` is also forward-only: an older binary fails replay with an "unknown event type"
error once any workstream has groups set or cleared. To roll back across that event boundary, stop the
upgraded service and restore a pre-upgrade backup before starting the older binary. Workstream groups are
returned on `GET /v1/workstreams` and `GET /v1/board`, so when `anonymous_reads` is enabled, group names
and memberships are visible to unauthenticated readers alongside workstream names.

A `workstream_release_set` event that owns `release.slice_gate` is also forward-only: an older binary
fails replay with an "invalid owned setting" error once any instance sets that setting to `false`,
inherits it, or pins it in the instance file. To roll back across that event boundary, stop the upgraded
service and restore a pre-upgrade backup before starting the older binary.

`workstream_plan_auto_start_set` is also forward-only: an older binary fails replay with an "unknown event
type" error once any workstream has `plan_auto_start` turned on or off, and an older standby reader cannot
take over a log containing it. Take a backup and upgrade standby readers before changing the setting. To roll
back across that event boundary, stop the upgraded service and restore a pre-upgrade backup before starting
the older binary, losing subsequent writes.

`slice_release_pending`, `release_slot_held` and `release_slot_freed` are also forward-only: an older
binary fails replay with an "unknown event type" error once any of them is recorded. They are written only
while `release.slice_gate` is on. To roll back across that event boundary, stop the upgraded service and
restore a pre-upgrade backup before starting the older binary.

Dropping a slice records `slice_dropped` and, when no non-dropped slices remain, `item_dropped`.
An active slice lease is closed first in the same transaction. These events are forward-only: an
older standby reader that does not recognize either event cannot take over a log containing it.
Rollback requires restoring a pre-upgrade backup, not just starting an older binary.
Dropped slices retain their PR identity and block dependent siblings until a person changes the plan;
done item records include the dropped slice IDs rather than implying that their work merged.
The slice transition is `slice_dropped`; only an item drop publishes `dropped`.
Retained dropped PRs do not participate in older-first merge holds. The drop route is live on the default
service. Take a backup, upgrade standby readers to a build that replays both new events, and upgrade all
runner/dispatcher binaries first. Upgrade the active service **last**: there is no switch, and it starts
accepting authorized slice drops immediately on startup. Do not let
an older standby take over after the first drop; rollback across this boundary needs the pre-upgrade backup.
Older runners without `slice_dropped` stop recognition may keep local commands running and count the close
as a failure, though the tracker refuses late submits, heartbeats and other mutations. Updated local runners
stop the command on confirmed closure. Remote polling stops without guaranteeing platform-task cancellation;
remote drops count toward dispatcher `--max-failures`. Operators must inspect and cancel uncollected tasks separately.
Dropping neither closes nor merges the retained external PR, nor changes its comments, labels or approvals.
CLI/API results and MCP confirmation name its recorded open state and warn that it can still be merged;
the drop operation does not check live GitHub state. Close the PR on GitHub if it should not ship.
If a submitted slice has no recorded PR, CLI/API drop results (including exact retries) and the MCP
confirmation name its branch and warn that any PR opened from it is not tracked. Inspect GitHub and
close any such PR if it should not ship.
The poller reads that exact retained repository/number even after the item is done or all-dropped. A
confirmed merge raises one persistent item decide flag naming the slice and PR. The owner must reconcile
shipped code and any replacement work. The slice view retains `dropped_pr_merged` from event replay.
The flag holds both automatic and explicit-item Release claims and queued amend claims until a person
answers it. Run tokens cannot answer it. Release completion, amend parking, plan withdrawal and other
bulk cleanup close ordinary asks but leave this reconciliation flag open, including on terminal items.
Once that merge is recorded, polling stops GitHub reads and observation POSTs for the PR; duplicate
acknowledgements emit no additional poll note. Authorized operators and the configured poller can replay
the same observation across observer changes. Retries and restarts do not recreate an answered flag.
Open and closed-unmerged PRs raise no merge flag; failed, missing or mismatched reads and ownerless work
produce diagnostics and retry later.
Closed-unmerged retained PRs use exponential back-off from 5 minutes, doubling to at most 24 hours,
with the next read capped at the inactivity window end. Per-instance
`github_poll.dropped_pr_closed_window` defaults to `168h` (7 days); standalone `metronome github poll`
accepts `--dropped-pr-closed-window`, also defaulting to `168h`. Both accept positive whole-second Go
durations. The baseline is the later of GitHub's closed and updated timestamps, clamped to observation
time if in the future, or the first closed observation when timestamps are absent. Advancing timestamps
restart the window and back-off; a reopen observed before retirement resets tracking. Only a successful
still-closed read at or after the deadline retires the PR; lookup errors never retire it. This bound is
process-local, not preserved across separate one-shot `metronome github poll` runs. A reopen and merge
after retirement can be missed. Operators can raise the window or restart the poller to permit a fresh
read; an already-stale closed PR can retire immediately again, so restart does not guarantee continued
observation after retirement.
This observation never undoes the drop, satisfies prerequisites,
changes completion accounting or resumes review/rework. Archived workstream write restrictions still apply.

Use `metronome slice drop ID [--reason TEXT]` or confirmed person-only MCP `drop_slice` to drop a slice.
The board provides read-only audit visibility in the item dialog (actor, timestamp, optional reason and
dropped IDs on done items) and history/activity. It removes dropped slices from active work and attention,
but preserves dropped-prerequisite warnings on dependent siblings. A retained PR appears as a historical
link, excluded from review/rework, with “merged on GitHub after the drop” when a merge observation is
recorded and “no merge observed” otherwise. The latter does not assert that polling is still active.

Run one `metronome serve` instance with PostgreSQL or a SQLite database on persistent storage. Enable
[OIDC](authentication.md) or keep the board and API behind an authenticating proxy; probes can reach the service directly.

PostgreSQL is recommended for hosted instances. SQLite remains the fully supported default for a laptop
or single small host; no PostgreSQL installation is required. Select the store using `--db` or `--db-env`.

For Kubernetes installations, see the [Helm chart guide](kubernetes.md).

## Auditing proposed actions

Use `metronome proposal list --all` or `GET /v1/proposals?all=1` with an operator's verified bearer.
Non-party operators can inspect proposal status, proposer identity, the pinned ask and result event IDs,
but not arguments, notes or reasons. `/v1/events` sends `Cache-Control: no-store` and redacts proposal
data and the linked result fields for readers who are not verified parties. This is an API view; backups
and the event store contain the complete events and should be protected accordingly. See the
[proposal audit schema](proposals.md#audit-events).

An older binary cannot replay `action_proposed`, `action_confirmed` or `action_closed`. To roll back after
recording them, follow the pre-upgrade backup and restore process above.

## Moving open slices onto the any-time feedback rule

On the first start of `metronome serve` after an upgrade that adds the any-time feedback rule, the server
appends one `feedback_any_time_enabled` event for each open slice (submitted, `pr_open`, `in_review`,
`approved`) whose PR was recorded before the rule, and prints `metronome moved N open slice(s) onto the any-time
feedback rule: ...`. Restarts and a second start append nothing more; merged, dropped and reworking slices are
not touched. No poller change is needed.

`feedback_any_time_enabled` is a forward-only event: an older binary cannot replay it. Because the first
upgraded start appends it, take and verify a **pre-upgrade backup** before that start if rollback may be
needed. To roll back, stop the upgraded service and restore a compatible pre-event backup (such as the
pre-upgrade backup) before starting the older binary, losing subsequent writes.

To see which slices are still on the old time floor, read `feedback_rule` on each slice in `metronome board
--json` or `GET /v1/board`, in the `list_work` MCP tool, or in the slice detail on the board. `time_floor` on an
open slice means it has not been moved (for example the server has not been restarted on the new build); on a
merged or dropped slice it is expected and stays.

## Upgrading GitHub pollers

Upgrade the server before upgrading `metronome github poll` clients. Newer pollers send
`merge_commit` and `merged_at` to `/v1/github/merged`, and older servers reject them as unknown fields.
Newer pollers also send `ready` to `/v1/github/checks` and `held` to `/v1/github/review-commands-tracked`,
which older servers also reject as unknown fields.

If `GET /v1/board` has no `review_reads` field, the poller skips posting incomplete-review notes and keeps
reporting review-read errors as before. An older poller never sends these notes, even to an upgraded server.

## Pre-checking a deployment

Run `metronome config check FILE` before starting `serve`. Pass the deployment's `--db` or `--db-env`,
repeatable `--secret-file`, `--secret-files-only` and `--auth-*` flags. Exit `0` means the local check
passed; `1` means the target `FILE` was unreadable; `2` means command or flag syntax was invalid;
`3` means validation failed, including missing referenced branding, WIQL or secret/key files.
It reports one decode error or, after decoding, all independent errors with their paths.

Use the pod flags, environment and mounts where possible. With no file `actor`, the fallback is
`--as`, `METRONOME_ACTOR`, then `$USER`; a CI runner with `$USER` can pass where a container without
it fails. The check evaluates the invoking environment's `METRONOME_GITHUB_APP_*` settings when
activated, required Slack bot token (when configured), connector secret env vars (presence is stricter
than `serve`), declared secret mounts, explicit `--db-env` and `--secret-files-only` policy. For an
offline pre-check use `metronome --as example config check FILE` with nonblank placeholders where only
presence is checked; App keys must still be valid and files-only delivery must obey the guard.

Continue with normal deployment validation. The offline check validates file members but cannot
detect clashes involving stored or runtime identities. It doesn't open a DB, replay events or
acquire a lock, or check post-replay `applyInstance` limits or release settings, stored
`adopt_label` collisions, owner seeding, stored-loop clashes or target drift, or live provider access
(`metronome slack check`, for example).
The check rejects configured Notion bearers shorter than eight bytes, with a fixed diagnostic
that stays readable even when the bearer overlaps its words.
See [instance configuration](configuration.md#check-an-instance-before-startup) for examples.

## Startup secret handling

On Linux and macOS, `serve` captures the `--db-env` value, the four GitHub App settings (ID,
installation ID, private key and key-file path), `GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`,
`GITHUB_ENTERPRISE_TOKEN`, both Slack tokens, and the configured HTTP and Notion bearer variables. With any nonempty
captured value it replaces its image in place, keeping its PID, and hands the already-read configuration
and values to the new image through a private pipe. Process tests on both platforms check that the
captured names and values are gone from the serving image's initial environment (`/proc/<pid>/environ`
on Linux, `ps eww -p <pid>` on macOS). The internal handoff marker is not a secret and is not inherited
by children. A FIFO configuration only needs one writer; `serve` does not reopen it after replacement.

The database URL and HTTP bearers no longer go to unrelated children. A `--db-env` name cannot be
a reserved process, GitHub, App or Metronome setting, or a configured HTTP or Notion token name.
Before upgrading, check custom `--db-env` names: prefixes `GO`, `LD_`, `SSH_`, `XDG_`, `LC_` and `GIT_`
and the suffix `_PROXY` are now rejected. For example, move `GOOGLE_SQL_URL` to `METRONOME_DB`.
An invalid name is a usage error (exit 2). If the handoff cannot start or the new
image rejects it, startup fails before listening (exit 1) with `startup secret handoff failed` or
`invalid startup secret handoff`, respectively. Neither message includes secret values. If the handoff exceeds
64 KiB, startup reports only its byte size and the limit. This is a combined limit for the config,
captured values, declared file values and protocol fields. Reduce configuration or credential sizes, or
switch to supported file delivery and remove direct captured values so no handoff is needed. Without a
handoff there is no 64 KiB config limit, and `--secret-file` retains its 1 MiB per-file limit. A declared
name that is also set directly (even to an empty value) and a nonempty direct secret refused by
`--secret-files-only` both produce usage errors (exit 2), before replacement.

This is not a same-UID security boundary. It does not prevent reads before the exec, same-user
ptrace or debuggers, or access to process memory through `/proc/<pid>/mem`. On macOS the executable
path is checked for replacement before exec, and a participating replacement checks the build identity;
a nonparticipating binary swapped in between the check and exec is outside the guarantee. The
container's `tini` PID 1 can retain injected secrets in `/proc/1/environ`: account for that in the
same-UID threat model or mount credentials as files where supported. Standalone `intake`, `poll` and
`publish` do not perform the `serve` handoff.

## Skill hydration and retention

The instance registry's `skill_sources` allowlists exact repositories, optional relative `path_prefix`
values and optional source `url`/HTTPS `token_env` credentials. `skills` supplies named full-commit and
digest pins with `scripts: none` (default) or `sandboxed`. `skill_max_bytes` defaults to 25 MiB and
`skill_retention` to `720h`; both must be positive. See [configuration](configuration.md#pinned-skill-registry)
for the complete schema and dispatcher `skill`/`sandboxed` settings. `sandboxed: true` is an unverified
operator statement, not sandbox provisioning. Skill-bound dispatchers currently refuse claims until
delivery is implemented.

An owner entry in `skill_sources` (`{"repo": "acme", "resolver_trusted": true, ...}`) lets the resolver
return any repository under that owner, read with that owner's `token_env` or, with `github_app: true`,
with a per-fetch installation token limited to `contents: read` on the one repository, fetched from
the App's own host (GitHub Enterprise Apps fetch from their GHE host, never github.com). Operators must
install the GitHub App on each such owner: an owner without an installation is refused, naming the
owner, at hydration and at `skill add`, before anything is fetched. Pins remain exact full commits with
digests, so cached trees hydrate without contacting the owner. See
[configuration](configuration.md#owner-scoped-sources).

Offline `config check` validates only configuration and referenced credential presence. At active
startup, before admitting traffic or starting loops, serve hydrates the entire configured registry.
New or unverified `(source URL, path, commit, digest)` tuples require Git access using only the
server's captured source credential. Exact verified tuples may reuse a stored blob only after its
archive, digest, size and script classification verify under the configured limits. A digest-only
cache hit never substitutes for source verification. Cached script-bearing content still cannot be
registered `scripts: none`. A path-bearing error, including `skills.0.scripts`, fails startup; restore
source access or correct the reviewed configuration before retrying. Standby/takeover probe statuses
remain as described above; they do not indicate that active hydration has finished.

**Pre-stage new pins before deploying.** Run `metronome skill add` or `skill update` against the
running server (see [configuration](configuration.md#manage-pins-with-the-cli)). The server fetches,
verifies and stores the archive and its exact verified tuple at that point, and retention keeps it for
`skill_retention`. When the reviewed instance file is deployed, startup hydration finds the verified
tuple and stored blob and starts without contacting Git, so a Git outage at deploy time cannot block
startup. A pin that was not pre-staged, or whose blob was collected or no longer verifies, still needs
Git at startup. Run `metronome skill verify` before a deploy, after restoring a backup, or when
investigating `skill_fetch_failed`: it re-verifies every stored blob and reports any registry entry,
stored dispatcher binding, open run or in-window closed run whose blob is missing or tampered, exiting
`1` if it finds any. Repair by restoring the database backup or re-running `skill add`/`update` for
that pin (a valid fetch replaces a corrupt row).

Successful file reconciliation records replayable `skill_registered`, `skill_updated` and
`skill_removed` events under the resolved instance actor. Updates record old/new commits and digests.
An unchanged restart emits nothing. Starting without `--config` preserves the persisted registry; an
explicit configuration with no skills removes its entries. Registry writes require a valid instance actor.
Removing or updating an entry does not erase historical dispatcher
or run pins. Source credentials are private under startup handoff and secret-file delivery and never
pass to runner children.

Blob GC runs under the engine mutex after successful file-driven startup reconciliation and explicit
`Tick`/`TickRequest` housekeeping (including the scheduled service tick), never during ordinary commands'
implicit housekeeping. A periodic GC failure is logged separately and adds a generic result note; it
cannot turn a committed tick into a command failure. Collection retries on the next explicit tick.
It retains active registry pins, all stored dispatcher pins, **every open run's pin regardless of
age or lease expiry**, and closed runs for `skill_retention` after `ClosedAt`. Missing closure times
are retained conservatively. It also retains every blob younger than the retention window, allowing
staged content time for review. Only expired unreferenced blobs are deleted; their exact verified-pin
rows are deleted in the same transaction. PostgreSQL's writer role needs `DELETE` on both
`skill_verified_pins` and `skill_blobs` in addition to its existing read/write privileges. Back up
both skill tables together with the event log. PostgreSQL schema v3 prevents rollback to v2 binaries;
restore a compatible pre-upgrade backup with all writers stopped for that rollback.

## PostgreSQL

This version upgrades PostgreSQL schemas from empty v0, v1 or v2 to v3 under the writer lock,
preserving events and adding `board_sessions`, `skill_blobs` and `skill_verified_pins`. A v1
upgrade also adds optional authenticated attribution to events. Board sessions stay in process memory
unless the instance file sets `auth.board_durable_sessions: true`. With it on, each session is a row in
`board_sessions` sealed with AES-256-GCM under the board session key, and it survives a restart and a
standby takeover until its sign-in token expires or `auth.board_session_max_lifetime` passes. With it
off, `serve` deletes any stored rows at startup. See
[durable sessions](authentication.md#durable-sessions) for the key, rotation and rollback.

Back up before upgrading. **Stop all v2 writers**, then start a v3 writer **without `--standby`**
to migrate. Start v3 standbys only after migration: a v3 standby never migrates v2 (or v1).
A current-v3 ordinary writer performs no session-column inspection. It refuses any missing
required table, except that it creates both skill tables on an earlier session-only v3 shape; a
standby does the same when it takes the writer lock (see [Schema migrations](#schema-migrations)).
A skill-only or otherwise partial v3 shape is refused. Restore a compatible backup rather than
editing version rows.
Standby checks reject missing or altered auxiliary tables under ACCESS SHARE relation locks
without DDL.

**Schema v3 blocks rollback to v2 binaries**, even before any skills or sessions are stored.
Older binaries refuse v3 through the checks they already ship: `setupPostgres` rejects
`version > postgresVersion`, and `checkStandby` rejects `*version != postgresVersion`.
Current-source tests do not execute previous-release code. As a one-time manual release rehearsal,
restore a pre-upgrade backup into an isolated database, migrate it with the v3 writer, then run
the previous release binary against it both normally and with `--standby`. Confirm each refuses
startup without changing the database. Keep that evidence with the release.
Rollback requires stopping all writers and restoring the pre-upgrade backup, losing subsequent
writes. Do not lower schema-version rows to attempt a downgrade.

### Schema migrations

Every PostgreSQL schema change gets a new schema version. A change is any table, column, index or
constraint that an existing database lacks. Each version after v3 is one ordered, forward-only
migration step. A writer started without `--standby` runs every pending step in one transaction under
the schema gate, inside its writer lock, and prints one line per step it applies, for example
`PostgreSQL schema migrated v3 -> v4: <step name> (minimum reader v3)`. A start with nothing pending,
or a second start, changes nothing and prints nothing. If two writers race, one wins the writer lock
and applies the steps once; the other refuses with the usual writer-lock error. There is no
down-migration. Rollback means restoring a backup, unless the change was additive as described below.

Each step records a **minimum reader version** in `metronome_schema.min_reader`. This is the oldest
schema version a binary can support and still run against the migrated database:

- An additive step keeps the previous minimum. Additive means a new table, a new nullable or
  defaulted column, or a new index. A binary built for an older version that still meets the minimum
  keeps starting, as a writer or with `--standby`, so you can roll back to it without a restore.
- Any other step raises the minimum to its own version. An older binary then refuses to start with
  `schema version N is newer than this metronome supports (M) and needs one that supports at least vK;
  upgrade metronome`, or the matching `standby:` error, and changes nothing.

A standby migrates only when it takes the writer lock. A standby started against a schema that is
behind it (version v3 up to one below its own, or a session-only v3 schema missing both skill tables)
starts, reports `/readyz` 200 `standby`, holds requests and writes nothing. Its checks run in a
read-only transaction under ACCESS SHARE locks with no DDL. When it acquires the lock it runs the
pending steps once, inside its takeover transaction under the exclusive schema gate, prints the same
`PostgreSQL schema migrated ...` lines a writer does, and then serves. A second standby that loses the
race keeps waiting and later finds the current schema with nothing to apply. A behind standby still
checks everything its stored version already had; only what its own pending steps add may be missing.
It still refuses, before trying the lock and without changing anything, a schema ahead of its minimum
reader, an empty version table, a version below v3, a missing `events` table, altered columns, a
partial set of skill tables, foreign tables or unknown stored event types. A standby creates the full
current schema when the target schema is empty.

Upgrade order for a schema change with standby on:

1. Take a backup, as for any upgrade.
2. Roll out the new image with `--standby`. The old writer keeps serving; the new pod reports ready as
   a standby without touching the schema.
3. When the old writer drains and releases the lock, the new pod migrates, replays and serves. Check
   its log for the `PostgreSQL schema migrated` lines and `/readyz` for `ready`.

Without standby, start one new writer without `--standby`, which migrates at startup.

Rolling back after a standby has migrated is the same as after a writer has: the earlier binary
starts, as a writer or with `--standby`, only if it meets the new version's minimum reader. After an
additive step it does, and reads the migrated schema unchanged. After any other step it refuses with
the `standby: incompatible schema version N needs a metronome that supports at least vK` error, or the
writer equivalent, and the rollout stalls rather than rolling back; restore the pre-upgrade backup
with all writers stopped. `TestPostgresStandbyRollingUpgrade` and
`TestServePostgresStandbyBehindSchema` in `internal/store` exercise this sequence against PostgreSQL.

**Binaries built before versioned migrations refuse any schema version above 3.** They do not read
the minimum reader version. Once the first schema version above v3 ships, you cannot roll back to
those binaries, even after an additive step. Rollback then needs a pre-upgrade backup restored with
all writers stopped. Later binaries read the minimum, so additive steps stay rollback-safe between them.

The store tests guard the rule (they live in `internal/store/postgres_migrations_test.go`).
`internal/store/testdata/postgres` keeps a frozen DDL snapshot of every released schema shape: v1,
v2, the session-only v3, v3, and one `vN.sql` for each later version. With
`METRONOME_TEST_POSTGRES_URL` set, the tests build each snapshot and seed events. They then start a
current writer against it and check that the events are intact, a second start changes nothing, and
the resulting catalog matches a freshly created database and a standby-created one. A recorded digest
of the fresh-schema DDL fails the suite, even without PostgreSQL, when the DDL changes without a new
version. Digests of the frozen files fail it when a frozen shape is edited.

To add a schema change:

1. Append a step to `postgresMigrations` in `internal/store/postgres.go`. Give it the next version, a
   short name and schema-qualified DDL. Keep the previous minimum reader for an additive change;
   otherwise set it to the new version. Never edit or reorder a released step.
2. Add the new shape to the standby checks in `internal/store/standby.go` (its expected columns and
   tables).
3. Add `internal/store/testdata/postgres/vN.sql` with the complete fresh schema at the new version.
   Record its digest in `frozenPostgresShapes` and the new fresh-schema DDL digest in
   `postgresSchemaDigests`. The failing tests print both values.
4. Run the store tests against PostgreSQL. State the new version, its minimum reader and the
   rollback consequence in the release notes.

Set `METRONOME_DB` to the connection URL using your secret store, and start Metronome with:

```sh
metronome serve --db-env METRONOME_DB --config instance.json
```

Using `--db-env` keeps the URL out of process arguments; Metronome does not print the PostgreSQL URL or its
credentials. Give the instance its own database or an existing dedicated schema (set `search_path` in the URL).
Use a `postgres://` or `postgresql://` URL; keyword/value connection strings and malformed URL schemes
are rejected rather than interpreted as file paths.
The database role needs schema USAGE/CREATE and SELECT/INSERT on events and schema metadata,
and SELECT/INSERT/UPDATE on skill tables. SELECT on `board_sessions` is always needed, including
standby inspection and clearing an empty table. Clear checks SELECT EXISTS first, then DELETE
only when nonempty, never TRUNCATE. Session writes need SELECT/INSERT/UPDATE/DELETE.
Standby holder/marker checks work with those schema-only rights; no monitoring role is required. Use a direct or
session-preserving connection, not transaction pooling. Schema setup is automatic and versioned. Configure
TLS according to your database provider, for example with `sslmode=verify-full`.

Schema setup and event append transactions acquire an exclusive transaction advisory gate, keyed by
FNV-1a over `metronome-gate-v1:<schema>`. The gate serialises these operations with cooperating database
sessions that take its shared counterpart; it is not a substitute for the exclusive writer lock.

Only one writer may hold the database/schema's advisory lock. Ordinary startup still refuses a second
writer. For overlapping PostgreSQL rollouts, `serve --standby` waits behind a handoff-capable writer:
positive `--drain-delay` (default 3s) advertises a shared marker on the writer's lock session. The
candidate takes the shared gate before checking the target schema, event types and holder marker,
then tries the writer lock. After acquisition it rechecks compatibility and cold-replays before
applying configuration and starting loops. Rollback requires a compatible schema and handoff-capable
incumbent; use Recreate for legacy binaries. The candidate resolves the target schema once and
checks its own relations, even with same-named tables later in `search_path`. Every attempt scans
all stored event types and checks the current main holder's marker before trying main. Under main,
a fresh exclusive-gated transaction checks compatibility before create-only setup; it never migrates
v1/v2 or repairs incompatible tables. The checks retain relation locks through setup. This catches
ungated changes committed before the final check; arbitrary concurrent SQL outside the protocol
after validation is outside the guarantee.

Complete type scans are intentional: an unchanged max(seq) cannot prove that old rows still contain
known types, including after ungated edits or table replacement. Each attempt holds the shared gate
during its full scan, blocking cooperating appends that need the exclusive gate. Attempts retry after
100ms plus check time, so scan cost grows with the log and can delay incumbent writes throughout a
long standby wait. The 2,000-event rehearsal provides evidence at that scale, not a general throughput
bound; account for this cost when sizing a rollout.

The main key is FNV-1a(`metronome:<schema>`), the shared session marker is
FNV-1a(`metronome-handoff-v1:<schema>`), and the gate key is described above. The marker is taken
before main on initial connection and reconnect when drain is positive. Gate snapshots begin only
after the candidate has obtained the shared session gate, which it releases between attempts.
A marker advertises handoff capability, not compatibility: cold replay may still reject payloads.
The event-type check uses the replay dispatcher, so every type this binary can replay is recognized;
payload validation still happens during cold replay.

On SIGTERM readiness immediately reports draining and traffic continues for the drain delay. After
drain, HTTP admission stops, HTTP shuts down, admitted handlers finish and loops cancel and join
against a shared 15s graceful shutdown deadline (HTTP gets at most 5s). At expiry, store admission
closes immediately, outside the append mutex: queued operations fail with `ErrReleased`, while an
already admitted append may finish within its existing 30s transaction bound. The 15s deadline is
not an absolute exit limit. Loop joins stop at the graceful deadline and report overdue loops.
Stop/join the watchdog, then let lock release wait on the store mutex for admitted transactions
to finish; it never closes the connection beneath a transaction. Explicitly unlock main (requiring
true), unlock the shared marker, and close the session. Allow termination grace for the drain, admitted-write exception and bounded cleanup.
A fenced writer cuts off new requests, wakes held requests, cancels loops and exits nonzero with `ErrFenced`,
including during drain. An idle writer checks its session every 2s. Parent cancellation adds no drain.
For routing requirements see [Kubernetes](kubernetes.md).

For an executable rehearsal, set `METRONOME_TEST_POSTGRES_URL` using your secret delivery and run:

```sh
go test -count=1 -run TestServePostgresStandbyRehearsal -v ./cmd/metronome
```

It tests two successive handoffs, routing failure controls, acknowledged-write durability after
SIGKILL and cold replay. By default its restart uses the same binary: this is same-format restart
evidence, not historical version rollback evidence. Set `METRONOME_TEST_ROLLBACK_BINARY` to an
absolute path to a designated earlier compatible handoff-capable executable to exercise that
version with the unchanged config and resulting v3 database (it must accept schema v3); it is never
downloaded by the test.

For an actual version rollback, retain the previous image digest and config, verify that both
versions implement this marker/gate protocol and accept the stored schema and event types, then
start the earlier version with `--standby`. Observe 200 standby/taking_over, drain the incumbent,
and verify 200 ready plus persisted reads/writes on the earlier version before completing the
rollout. If compatibility fails, keep the incumbent and use Recreate for a compatible legacy
binary; an incompatible older schema requires restoring its pre-upgrade backup with all writers
stopped. Same-binary rehearsals do not replace staged version rollback and release-gate evidence.

Use your database provider's backups and point-in-time restore, or PostgreSQL's `pg_dump` and `pg_restore`.
Stop the instance and its writers before restoring and verify `/readyz` afterwards. The `metronome backup`
command is for SQLite only. Whole-database backups include skills and stored board sessions;
while durable sessions are on, restoring a backup revives the sessions it holds until they expire or the
board session key is rotated. Treat backups as session credentials as well as event and skill data.

## Moving from SQLite

Stop the SQLite service and all its writers, including intake, publish and poll loops. Set `METRONOME_DB`
to the destination PostgreSQL URL. The destination must be empty or contain an exact prefix of the source log.

```sh
metronome migrate-store --from metronome.db --to-env METRONOME_DB
metronome serve --db-env METRONOME_DB
```

Migration preserves the event sequence, timestamps and payloads and verifies the copied events and replayed
state. It also copies and verifies both optional skill tables, including when retrying a matching
prefix or full event log. It excludes `board_sessions`; existing destination sessions survive and
source sessions remain unchanged. With durable sessions on, users must sign in again on the
destination. Keep the original SQLite file as a backup.
Check `/readyz` and ensure `last_seq` equals the sequence reported by the migration before resuming the loops.

## Permanent standby and finding the writer

With two replicas (`standby.replicas: 2`), one process is the writer and the other waits as a permanent
standby. The standby forwards board, API, CLI and MCP requests to the writer, so a client may use either pod.
To find the writer, call `/readyz` on each pod. The writer reports `ready`. A standby reports `standby` with
a `writer` field holding the address it forwards to. A standby takes over when the writer receives `SIGTERM` or
loses its database connection; requests wait up to `--standby-hold` and then get `503` with `Retry-After: 1`.
Only requests the standby could buffer (a `Content-Length` body of at most 1 MiB, while fewer than 32 others are
buffered) are held and replayed. If the writer goes away after it may have received a write, the standby replays
it only when it carries `Idempotency-Key`; otherwise the client gets `502` `bad_gateway` saying the write may
have been applied, and should check before retrying. Send `Idempotency-Key` on writes that should survive a
takeover. A standby that loses its own database connection reconnects and keeps waiting, still forwarding to the
writer it last saw. Without `auth.board_durable_sessions`,
a takeover signs board users out. See [Kubernetes](kubernetes.md#two-replicas-with-a-permanent-standby).

## Probes

For a hosted instance, use `metronome serve --config instance.json` with a database on persistent storage
and an authenticating proxy in front of the service. See [instance configuration](configuration.md).

The probes use the service address and return JSON with `Cache-Control: no-store`.

```sh
curl -i http://127.0.0.1:7340/healthz
curl -i http://127.0.0.1:7340/readyz
```

- `/healthz` returns HTTP 200 with `status: "ok"` and the running build's `version`, `commit`, and
  `modified`, without accessing the database. Use it for liveness and startup. An empty `commit`
  means the revision is unknown. `modified: null` means the source's state is unknown, not clean;
  `false` means clean and `true` means modified. A status-only body is compatible with older Metronome versions.
- `/readyz` returns 503 `{"status":"starting"}` during replay. After replay it checks that the event table
  is readable and returns 200 `{"status":"ready","last_seq":0}` (the sequence is zero for an empty log).
  A failed database check returns 503 `{"status":"unavailable","error":"..."}`. Use this for readiness.
- In standby mode `/readyz` reports 200 `standby` after compatibility and 200 `taking_over` during
  cold replay and configuration. External requests wait up to `--standby-hold` (default 25s), then
  return 503 with `Retry-After: 1` if startup is not complete. Shutdown or startup failure wakes
  waiters with 503. Readiness reports 503 `draining` or `fenced` on those transitions. Without standby,
  other routes return 503 with `Retry-After: 1` until replay completes.

Readiness deliberately allows bounded waiting traffic before an engine exists:

| State | `/readyz` | External application requests |
| --- | --- | --- |
| starting | 503 | Held in standby mode; otherwise startup 503 |
| standby | 200 | Held, before authentication |
| taking_over | 200 | Held through check, replay, config and owner seeding |
| ready | 200 with `last_seq` | Served |
| draining | 503 | Served until drain ends |
| fenced or stopped | 503 | Immediate 503; all waiters wake |

A request gets one arrival-based hold deadline across standby and takeover, not a fresh timeout
per state. GET/HEAD probes remain accessible; `/healthz` never requires a database check. Local
configuration calls bypass only the hold, using the existing trusted local transport. External
callers cannot opt into that bypass. Terminal states cannot be reopened by a late Ready callback.

Supervised loop health is on the board. `/healthz` also includes aggregate [Slack ask counts](slack.md#ask-dms)
after the first configured Slack pass; those counts do not change its liveness status.

`metronome --server URL version [--json]` shows both the CLI build and the server's `/healthz` build.
It sends no Metronome credentials, refuses URLs containing userinfo, and does not follow redirects.
The probe times out after 10 seconds. If it cannot read the server build, the command still exits zero
and reports why (`server: null` and a non-empty `server_error` in JSON). A status-only response reports
the server version as `unknown`.

## SQLite backup

Team notice adapters may persist `METRONOME_NOTICE_STATE`: private UTF-8 text up to 256 KiB with no NUL,
supporting atomic regular-file replacement and truncate-to-clear. State commits only on successful rounds;
refused writes retain old state and valid receipts while loop health fails. State can lag deliveries after
refusal or transient record failure (pending receipts retry without state), so adapters must deduplicate by ID.
A lost commit acknowledgment may still replay committed state and receipts. HTTP event/record responses redact
state, but the local-only state endpoint, raw event store, backups and migrations retain it. Do not store
credentials. Once an adapter writes changed state and `team_notice_state_updated` commits, older binaries
cannot replay the forward-only event; rollback requires restoring a compatible pre-event backup, losing
subsequent events. See [team notices](team-notify.md).

Run the backup command where the database is mounted, even while `serve` runs:

```sh
mkdir -p backups
metronome backup --db metronome.db --to backups/metronome-$(date -u +%Y%m%dT%H%M%SZ).db
```

It produces a verified, consistent SQLite snapshot including committed WAL writes, reports the event count
and last sequence, and refuses an existing destination. The destination filesystem must support hard links.
There is no HTTP backup endpoint. Arrange retention and off-volume copies in the operator's infrastructure.

## SQLite restore

Stop the service and its writers before restoring. Restoring discards events after the backup. Never copy a
backup over a running service's database. Move the old database and any WAL and SHM files into a new directory
so the restored database cannot encounter stale sidecars. Preserve them for inspection: a WAL after a crash
may contain committed events.

```sh
mkdir replaced
mv metronome.db replaced/
for sidecar in metronome.db-wal metronome.db-shm; do
  if [ -e "$sidecar" ]; then mv "$sidecar" replaced/; fi
done
cp backups/metronome-YYYYMMDDTHHMMSSZ.db metronome.db
metronome serve --db metronome.db
```

Use the actual backup filename and choose a fresh replacement directory if `replaced` already exists.
In a separate terminal, check `curl -s http://127.0.0.1:7340/readyz` once replay finishes. The returned
`last_seq` should match the sequence reported by the backup command. Resume the intake, publish and poll
loops after verifying the restore.

For a configuration-managed instance, verify the restore without `--config` first, then stop and restart
with `--config` to resume the loops.

## ADO child publisher permission holds

A 403 on one child's area path holds all child operations for that publish round, including later
pages. It can repeat every round and fill the durable queue (`queue_full`), holding the cursor and
parent publishing on the blocked page. Correct the access or area-path rule, then let pending work
drain and replay the page. Holds consume no failed rounds. Uncertain active creates use bounded
marker-only reconciliation, including invisible superseded-child retirement. Five unsuccessful
lookup rounds release capacity with `retry_exhausted`; there is no minimum age. Supersession preserves
the remaining lookup allowance while the item is active.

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

Never-POSTed creates and pending PATCHes stay queued through ordinary outages without exhausting.
Persistent opaque POST errors use the lookup-only fence; more than 100 unresolved operations can
saturate the queue and hold the cursor. Fixing a rule alone does not authorize uncertain reposts.
The `az` process classifies explicit HTTP diagnostics from a bounded 64 KiB stderr tail, reading only
the HTTP status lines in az's `--debug` log (urllib3's request line and `Response status:`) or az's
final `ERROR:` line, never logged request or response bodies. A failure with an HTTP status or a
classified pre-HTTP kind returns status or kind only, never diagnostic text or failed stdout. A failure
with neither also returns az's own final error or exception line, at most 300 characters with control
characters removed, after replacing the `AZURE_DEVOPS_EXT_PAT` value, URL userinfo,
`Authorization`/`Basic`/`Bearer` values, `pat`/`token`/`password`/`secret`/`sig` parameter values and
runs of 32+ letters and digits with `***`. That line can still carry an org URL, a field name or a work
item field value. Startup failures, arbitrary login text and conflicting statuses remain unclassified.
Live POST/WIQL behavior remains **Unverified**.

For non-destructive recovery, drain `queue_full` after fixing access; for `state_budget`, prune multiple
items through AdoptedAway housekeeping before replay. The irreducible active-state ceiling is 240 KiB.
Removing slice type is a destructive escape hatch: it discards local mirroring work on the blocked
page and leaves existing remote children open with active markers. Inspect those children separately.

## Retiring a workstream and rollback

Leave a workstream idle when you expect to resume its existing queue. Archive it when it is retired:
`metronome workstream archive example --json` drops Ready/shelved work, releases its refs permanently,
and hides it from default reads. Only an instance operator without a run token can archive/unarchive;
board-session writes are forbidden. Open work (including Review and Release), asks, pending proposals,
stored sources/dispatchers and instance declarations block archive. Remove the declaration and restart
before archiving; remove stored loops too. The implicit `default` cannot be archived.

Complete publisher handoff before another workstream imports the released refs. First finish open work
and drain paired publication, including claim releases, while the stored source is still present. Remove
the source/dispatcher and instance declaration, then archive. Use the old standalone publisher's
batch/advance cursor to drain remaining terminal publication work, and stop the old publisher before
reimporting. Standalone cursors are separate from paired source cursors; preserve their existing identities
and tolerate replayed delivery using the publisher's normal deduplication. Archive itself emits no dropped-item transitions. Standalone publisher batch/advance
remain available after archive. There is no external-write fence between two publishers sharing a ref;
archive is not a substitute for draining and stopping the old publisher.

Take and verify a **pre-upgrade backup** before deploying this version if rollback may be needed.
Collaborators introduce three forward-only events: `workstream_collaborator_added`,
`workstream_collaborator_removed` and `workstream_collaborators_seeded`. Seeding can append the last
event at startup, including an explicit empty seed. Older binaries cannot replay these events.
Removing collaborators or deleting the config field does not restore compatibility: stop the service
and restore a compatible pre-event backup before running an older binary, losing subsequent writes.
Active collaborators have contribution and driver powers on their workstream in sign-in mode.
The centralized permission matrix changes existing command permissions; explicitly setting `workstream_creation: operators` restricts creation.

`workstream_archived` and `workstream_unarchived` are forward-only events: a pre-change binary fails
replay with `unknown event type "workstream_archived"` after an archive. Unarchive leaves the archive
event in the log and does not restore compatibility. To roll back, stop the new service and restore a
compatible pre-event backup with the previous binary and config, losing subsequent writes. Rehearse
on disposable database copies; never open the same SQLite store with both binaries concurrently.

`metronome workstream unarchive example` restores default visibility and writability, but neither
revives dropped items nor reclaims released refs. If another active workstream took its adopt label,
resolve that collision first. A fresh repeat archive/unarchive returns 409; an exact Idempotency-Key
retry returns `duplicate=true` and the original `dropped_items`.

Use `board --archived`, `workstream list --archived`, `GET /v1/board?archived=true` or
`GET /v1/workstreams?archived=true` to include archived entries alongside active ones. MCP `list_work`
accepts `archived: true`; `get_item` reads old IDs. `/items/ID` opens preserved details, slices and recent
history read-only, while the overview and rail remain filtered. Full retained events and authorized
run/release history remain on their existing API routes. When `anonymous_reads` is enabled, archive
metadata and history are visible to unauthenticated readers too. With `auth.board_sign_in: roles`, an actor whose
only entitlement was ownership of the archived stream loses session eligibility; an operator or owner
of another active stream remains eligible. Default `anyone` sessions retain verified read access. Archiving grants no extra cookie permissions on run/release
history routes and is not an access-control boundary.

## Email owner and OIDC upgrade

Azure Boards and Notion now lowercase ASCII letters in provider-derived bare email owners. OIDC
mapping applies the same rule to email-shaped actor claims before optional `actor_domain` stripping,
including `preferred_username`. Non-ASCII characters, non-email identities and explicit intake
`--owner` fallbacks remain unchanged. Stored identities and authorization comparisons remain exact.

Before upgrading, align mixed-case configured owners, operators, members, collaborators, approvers
and `run_as` with the mapped actor using supported configuration and management commands. Keep an
instance operator able to perform recovery. These values are not migrated automatically. With auth
off, use the intended lowercase `METRONOME_ACTOR` or `--as` for newly normalized owners. A nonempty
`actor_domain` still produces short actors while intake emits full emails; configure matching formats.

Authorized intake migrates source-owned mixed-case owners on listed open items, including Notion
items, moving eligible approvers and open asks. After a manual or driver transfer, a case-only
normalization of the last source owner changes only `SourceOwner`, preserving the transfer,
ownership flags and asks, while the current owner differs from the exact current source spelling.
Ready, Shelved, Planning, Executing, AwaitingRelease and Releasing are eligible. Incoming defaulted
reports, unlisted items and unauthorized intake do not migrate owners. There is no blanket rewrite
of old logs or identities. A lowercase caller unable to match a stored mixed-case owner needs an
instance operator to run `metronome owner ITEM WHO`.

If an operator transfers an item back to the exact current mixed-case `SourceOwner` spelling
before intake normalizes it, `SetOwner` retains that exact input. The next authorized lowercase
source report uses `item_owner_changed`: it updates `Owner`, `SourceOwner`, the old-owner approver
and eligible open asks, restores `OwnerFromSource=true`, and preserves `OwnerDriven`. After a manual
transfer with `OwnerDriven=false`, this allows a later eligible `owner_on_claim: driver` transfer;
a prior driver transfer remains consumed. A different explicit spelling is preserved. Once
`SourceOwner` is already lowercase, a later manual transfer to the old mixed-case spelling is left
alone by an unchanged source report. This boundary uses the current `SourceOwner`, not its history.

When `run_as` represents a signed-in identity, it must exactly match the lowercased sign-in after
optional domain stripping. Per-person state does not automatically follow a changed mixed-case
identity: notification rules, person settings, handoffs and assignments remain tied to the old
spelling. Review and recreate or reassign that state through supported commands where needed.
Moving asks closes other people's pending proposals on those asks as stale; they must propose again
for the new addressee.

External `team_notify` routing must account for lowercase provider-derived `item_owner` and
`source_owner` payload values. A transferred `item_owner` retains its explicit spelling.

The new `item_source_owner_normalised` event is a forward-only log boundary: older binaries cannot
replay it. Back up before upgrading. To roll back after this event is written, stop the writer and
restore a pre-upgrade database backup using the existing restore procedure; do not run an older
binary against the upgraded log.

## Repository transfer or rename

Back up before recording a rename. `repo_renamed {from,to}` is a **forward-only** event:
older binaries fail replay with an unknown event type. Upgrade every reader before using it.
The command records a move already made on GitHub; it does not transfer a repository or change
operator configuration or permissions. Follow these seven steps:

1. Pause dispatch and wait until no slice is submitted without a recorded PR. Take and verify a
   pre-rename database backup and save the instance configuration and stored source selections.
   Keep dispatch paused through every maintenance restart, including file-declared and external
   dispatchers; do not restore their schedules until step 7.
2. Stop all intake, publisher, manager and poller writers **before** transferring, while keeping the
   API available for step 4:
   - For external CLI loops, stop their terminal processes or process-supervisor units, disable
     automatic restart, and wait for children and in-flight provider calls to exit. These loops
     do not appear in service loop health; confirm exit in their terminals or supervisor.
   - For service-hosted loops, gracefully stop the service and wait for its children to exit.
     Restart the same database/API with a temporary maintenance configuration: omit `github_poll`,
     affected workstream `intake` and `publish` declarations, and any manager accessing the moving
     repository. Temporarily remove affected connector profiles and any registered intake commands
     used by affected stored sources. Preserve workstreams, stored sources, cursors, authentication
     and operators. There is no stored-source pause command; `source remove` is unnecessary.
     Do not just empty a GitHub profile's `repos`: validation requires a nonempty allowlist.
   - Inspect `metronome board --json` or `GET /v1/board` after restart. Each affected
     `stored source WS/NAME` and paired `stored publish WS/NAME` must show `state: stopped`
     with a command-not-registered error. Omitted file intake/publish, manager and
     `github_poll` entries must be absent from this new process's health, not healthy or running.
     Health is process-local; it does not prove that an external process has exited.

   Apply and confirm the maintenance configuration on **every replica and standby**, including
   every potential writer, before step 3. Wait for these checks and require `/readyz` on the
   active writer to return HTTP 200 with JSON containing `"status":"ready"`. Standbys also
   return HTTP 200 with `"status":"standby"` or `"status":"taking_over"`; HTTP success alone
   is insufficient. Prevent manual source runs and other intake/publisher/manager/poller writes
   throughout this window.

   If moving or recreating a project, export a complete pre-transfer inventory **now**, using
   the export phase of the example below: all moving-repository issue identities and numbers,
   numeric Rank (including fractional/zero values and explicit null for unranked items), and
   optional Status names. Include closed issues and items outside Ready. Save the pre-transfer
   Ready order with `metronome board --workstream WS --json` and record the active writer's
   current `last_seq` from `/readyz`. Keep these artifacts with the backup. Do not wait until
   after transfer to query the old repository filter.
3. Transfer or rename the repository on GitHub only after shutdown is confirmed.
4. As an instance operator, record the move:
   `metronome --request-id transfer-example repo rename acme/app beta/newapp`.
   Add `--json` for the result as JSON. The HTTP equivalent is
   `POST /v1/repos/rename` with `{"from":"acme/app","to":"beta/newapp"}` and an
   `Idempotency-Key` header. Exact retries return the original result with
   `duplicate: true`; reusing the key for different arguments or an actor returns 409.
   If intake already recorded destination-named linked PR refs before this command, it returns
   409 `destination repository is already followed`, without partially renaming or merging
   identities. This is why step 2 must finish before the transfer: intake can learn GitHub's
   new PR name immediately, and project ranks can disappear while using the old repo filter.
   If this happens, stop writers and restore the verified pre-transfer backup and compatible
   configuration, keeping loops disabled; reconcile GitHub's completed transfer separately and
   retry step 4 on the restored tracker. Do not force the rename, delete events or reverse it.
5. Before restarting, update configuration **by hand**: connector `repos` allowlists,
   `github_owner`, `github_poll.adopt_repos`, `forks` mappings and team routes. Update
   file-declared workstream repos, teams and loop flags wherever applicable. When the owner
   changes, install/authorize the GitHub App on the new owner and select that owner; in limit
   mode also update `METRONOME_GITHUB_APP_INSTALLATION_ID` to the new installation.
   A repository transfer does not move its project. With GitHub App tokens, move or recreate
   the project under the new owner, authorize it in the App installation, update connector
   `projects` allowlists and re-point the stored source. Otherwise remove the project selection
   and accept loss of project pairing, ranking and Status integration. Only a user token with
   access to both owners can retain the old-owner project; explicit `github_owner` does not
   grant cross-owner access.

   For cross-owner migration, the operator's user token needs project access to both owners
   (`gh auth refresh -s project`); repository access alone is insufficient. Add the transferred
   issues from the saved inventory to the destination project, copy numeric Rank values, leave
   unranked items unranked, and optionally map Status names to destination option IDs. Compare
   a complete destination export with the saved inventory **before** `source set --param project=`.
   Missing, extra, duplicate or mismatched issues/fields/options must stop the move.

   The illustrative Bash example below uses `acme/app` → `beta/newapp` and `acme/3` → `beta/3`.
   It requires `gh`, `jq` and Python 3. Test a small subset in a trial project first; the final
   comparison must cover the full inventory. `gh project copy` skips repository issues and field
   values; `gh project item-list` defaults to only 30 items. Use paginated GraphQL instead,
   checking the total item count and unique item IDs/cursors as well as the terminal page.
   Set `COPY_STATUS=0` to omit Status migration, or `1` to require it. Run the export phase in
   step 2, retaining the functions and validator for step 5. Never resume after a failed command.

   ```sh
   set -euo pipefail
   COPY_STATUS=1
   # Save this validator beside the inventory; do not modify it between exports.
   cat > validate-project.py <<'PY'
   import json, math, sys
   repo, copy_status = sys.argv[1], sys.argv[2] == "1"
   pages = json.load(sys.stdin)
   assert isinstance(pages, list) and pages, "no pages"
   items, cursors, item_ids, metadata = [], set(), set(), None
   total, seen = None, 0
   for index, page in enumerate(pages):
       assert not page.get("errors"), "GraphQL errors"
       project = page["data"]["repositoryOwner"]["projectV2"]
       assert project and project["id"], "missing project"
       rank, status = project["rank"], project["status"]
       assert rank and rank["id"] and rank["dataType"] == "NUMBER", "missing Rank"
       options = {}
       if copy_status:
           assert status and status["id"], "missing Status"
           for option in status["options"]:
               assert option["name"] and option["id"], "missing Status option"
               assert option["name"] not in options, "ambiguous Status name"
               assert option["id"] not in options.values(), "duplicate option ID"
               options[option["name"]] = option["id"]
       meta = dict(project=project["id"], rank=rank["id"],
                   status=status["id"] if copy_status else None, options=options)
       assert metadata is None or metadata == meta, "fields changed during export"
       metadata = meta
       connection = project["items"]
       count = connection["totalCount"]
       assert type(count) is int and count >= 0, "missing item count"
       assert total is None or total == count, "item count changed during export"
       total = count
       nodes = connection["nodes"]
       assert isinstance(nodes, list), "missing items"
       seen += len(nodes)
       info = connection["pageInfo"]
       more = info["hasNextPage"]
       assert type(more) is bool and more == (index < len(pages)-1), "incomplete pages"
       cursor = info["endCursor"]
       if more or nodes or cursor is not None:
           assert cursor and cursor not in cursors, "missing/repeated cursor"
           cursors.add(cursor)
       for item in nodes:
           assert item and item["id"], "missing item"
           assert item["id"] not in item_ids, "duplicate project item"
           item_ids.add(item["id"])
           content = item["content"]
           assert content and content["__typename"], "inaccessible content"
           if content["__typename"] != "Issue":
               continue
           assert content["id"] and content["number"] > 0, "missing issue identity"
           if content["repository"]["nameWithOwner"].lower() != repo.lower():
               continue
           value = item["rankValue"]
           number = None
           if value is not None:
               assert value["__typename"] == "ProjectV2ItemFieldNumberValue"
               number = value["number"]
               assert type(number) in (int, float) and math.isfinite(number), "bad Rank"
           name = None
           if copy_status and item["statusValue"] is not None:
               value = item["statusValue"]
               assert value["__typename"] == "ProjectV2ItemFieldSingleSelectValue"
               name = value["name"]
               assert name in options and options[name] == value["optionId"], "bad Status"
           items.append(dict(id=content["id"], number=content["number"],
                             rank=number, status=name))
   assert seen == total, "incomplete item inventory"
   assert len({i["id"] for i in items}) == len(items), "duplicate issue"
   assert len({i["number"] for i in items}) == len(items), "duplicate number"
   json.dump(dict(metadata=metadata, items=sorted(items, key=lambda i: i["id"])), sys.stdout)
   PY
   query='query($owner: String!, $number: Int!, $endCursor: String) {
     repositoryOwner(login: $owner) { ... on ProjectV2Owner { projectV2(number: $number) {
       id
       rank: field(name: "Rank") { ... on ProjectV2Field { id dataType } }
       status: field(name: "Status") {
         ... on ProjectV2SingleSelectField { id options { id name } }
       }
       items(first: 100, after: $endCursor) {
         totalCount
         pageInfo { hasNextPage endCursor }
         nodes {
           id
           content { __typename ... on Issue { id number repository { nameWithOwner } } }
           rankValue: fieldValueByName(name: "Rank") {
             __typename ... on ProjectV2ItemFieldNumberValue { number }
           }
           statusValue: fieldValueByName(name: "Status") {
             __typename ... on ProjectV2ItemFieldSingleSelectValue { name optionId }
           }
         }
       }
     } } }
   }'
   export_project() {
     local owner=$1 number=$2 repo=$3 output=$4
     gh api graphql --paginate --slurp -f query="$query" \
       -f owner="$owner" -F number="$number" > "$output.pages"
     python3 -I validate-project.py "$repo" "$COPY_STATUS" \
       < "$output.pages" > "$output.tmp"
     mv "$output.tmp" "$output"
   }
   # STEP 2: before transferring acme/app or changing its project acme/3.
   export_project acme 3 acme/app before.json
   # Also save board --workstream WS --json and /readyz last_seq as described above.
   # STOP HERE until steps 3 and 4 are complete. Retain before.json unchanged.
   ```

   After steps 3 and 4, continue in the same Bash session with the saved inventory:

   ```sh
   # STEP 5: beta/newapp has transferred; beta/3 exists with Rank and optional Status.
   export_project beta 3 beta/newapp destination.json
   project=$(jq -er '.metadata.project' destination.json)
   rank_field=$(jq -er '.metadata.rank' destination.json)
   # Preflight ALL identities/options before writing ANY item.
   jq -e --slurpfile old before.json '
     . as $dest | all($old[0].items[];
       .status == null or $dest.metadata.options[.status] != null)
   ' destination.json >/dev/null
   jq -c '.items[]' before.json > inventory.ndjson
   while IFS= read -r item; do
     number=$(jq -er '.number' <<< "$item")
     identity=$(jq -er '.id' <<< "$item")
     gh api "repos/beta/newapp/issues/$number" > issue.json
     jq -e --arg id "$identity" --argjson number "$number" '
       .node_id == $id and .number == $number and .pull_request == null
     ' issue.json >/dev/null
   done < inventory.ndjson
   while IFS= read -r item; do
     number=$(jq -er '.number' <<< "$item")
     gh project item-add 3 --owner beta \
       --url "https://github.com/beta/newapp/issues/$number" --format json > added.json
     item_id=$(jq -er '.id | select(type == "string" and length > 0)' added.json)
     if jq -e '.rank != null' <<< "$item" >/dev/null; then
       rank=$(jq -r '.rank' <<< "$item")
       gh project item-edit --project-id "$project" --id "$item_id" \
         --field-id "$rank_field" --number "$rank"
     else
       # Also clears a stale value if item-add returned an already-present item.
       gh project item-edit --project-id "$project" --id "$item_id" \
         --field-id "$rank_field" --clear
     fi
     if [ "$COPY_STATUS" = 1 ]; then
       status_field=$(jq -er '.metadata.status' destination.json)
       if jq -e '.status != null' <<< "$item" >/dev/null; then
         name=$(jq -r '.status' <<< "$item")
         option=$(jq -er --arg name "$name" '.metadata.options[$name]' destination.json)
         gh project item-edit --project-id "$project" --id "$item_id" \
           --field-id "$status_field" --single-select-option-id "$option"
       else
         gh project item-edit --project-id "$project" --id "$item_id" \
           --field-id "$status_field" --clear
       fi
     fi
   done < inventory.ndjson
   export_project beta 3 beta/newapp after.json
   # Global issue IDs and issue numbers survive transfer. Project/item/field IDs may differ.
   jq -e --slurpfile old before.json '.items == $old[0].items' after.json >/dev/null
   # Only now proceed to source set and restoring affected writers.
   ```

   Copying Status values does not migrate the publisher's off-log last-written Status state.
   The publisher normally leaves Status alone when it differs from its last write
   (`internal/github/publish.go`, `GH.publishRecord`); step 6's one-time redo caveat still applies.
   Unchanged connector allowlists refuse the destination and disable renamed stored loops with
   a visible loop-health error; rename never broadens authorization.

   Restore updated profiles on every replica and standby and restart while old-project source
   selections remain refused. Only after inventory verification, update each affected source.
   `source set --param` replaces the entire params map: include all intended selections:

   ```sh
   metronome source set default incoming \
     --param repo=beta/newapp --param owner=pat \
     --param project=beta/3 --param rank_field=Rank --param comment_claims=write
   ```

   Omit `comment_claims` for ordinary project Status publishing. GitHub intake identity survives
   a project change, but the publisher target/cursor can change. Restore file `intake`, `publish`,
   `manager` and `github_poll` declarations with updated flags on every replica and standby, then
   restart again; keep dispatch paused until step 7. Restart external loops with updated repo,
   adoption and project flags. Update runner Git remotes.
6. Check one complete intake, publisher and poller round and inspect loop health and poll errors.
   Compare post-rename Ready item order from `metronome board --workstream WS --json` against the
   saved pre-transfer baseline, mapping old refs to new refs and retaining stable item IDs.
   Investigate unexplained membership/order differences. Inspect `metronome events --after SEQ`
   using the saved `last_seq` for unexpected `item_updated` rank changes or duplicate `item_added`
   events. Intake assigns positional 1..N ranks, so checking board ranks without a baseline can
   miss lost project Rank values. Optionally inspect source order with this read-only command:

   ```sh
   metronome github issues --repo beta/newapp --project beta/3 --rank-field Rank --owner pat
   ```

   Check missing Project Status updates too. The GitHub publisher's off-log state is keyed by
   ref and is not migrated: it may post one duplicate PR-link comment per linked issue and redo
   assign or status work once after a rename. Later rounds deduplicate normally under the new
   ref. Comment-claim publishers intentionally do not update Project Status.
7. Resume dispatch after those checks succeed.

Old repository names remain case-insensitive aliases, including through forward chains
(`acme/app` to `beta/newapp` to `example/app`). Stale old-name intake and poll facts, and
alternate-case destination facts, resolve to the new identities without replacing PRs or
clearing approvals and holds. Reverse renames (`A` to `B` to `A`) are unsupported: earlier
names stay reserved to keep stale facts unambiguous. A followed destination also conflicts.
The operation is available only to instance operators through HTTP/CLI, never through MCP,
run tokens or board sessions. With OIDC enabled, unauthenticated writes return 401;
non-operators and the refused credential types return 403.

To roll back, stop all writers and restore the pre-rename backup with its compatible binary
and configuration. This loses tracker events recorded after the backup. Reconcile the GitHub
repository, App installation, configuration and runner remotes separately. Do not delete the
rename event or start an older binary against the renamed log; another rename cannot restore
old-binary compatibility.

## Central permission checks rollout

Before upgrading, audit automation against the [permission matrix](authentication.md#permission-matrix).
File `workstreams[].members` and runtime-added RuntimeMembers no longer grant driver eligibility; migrate
eligible people to collaborators. Remote standalone GitHub pollers need an operator, and owner-only `tick`
callers need operator authority. GitHub review-approvals, approval-withdrawn, triage-ask, triage-ask-cleared, automated merge start and
result reports (including timed unknown-outcome recovery) also require an operator or trusted in-process
loop, including retries. Run tokens cannot authorize these reports; unauthorized starts make no live approval reads. Supervised in-process loops retain their explicit service exceptions.
Ordinary flag answers and hand-proposed plan approval now require the documented addressed/role authority.
Recover items with unroled intake owners through a workstream owner/operator assigning an eligible owner.
Failed-release `release fix`, `answer --choice fix-forward|release-done|drop`, MCP `fix_forward_release`
and Slack choices require an active item owner, distinct recorded item approver or operator. An unroled
ask addressee can still answer normally or choose `run-again`. Audit these callers before upgrading;
local-loop context grants no extra authority, and revoked-authority retries return 403 without events.

Service identity and runtime `run_as` collisions suspend collaborators without deleting records. This is
recomputed immediately and on restart. An unseeded configured collaborator colliding with a persisted runtime
`run_as` seeds inactive; clear the collision or remove the record. Poll, publisher, manager, notify, team-notify
and Slack receipt service identities are reserved. Back up before upgrade: collaborator events remain a
forward-only rollback boundary; restore a compatible backup and binary instead of editing the event log.
