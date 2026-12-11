<h1><picture><source media="(prefers-color-scheme: dark)" srcset="./docs/brand/metronome-wordmark-dark.svg"><img alt="Metronome" src="./docs/brand/metronome-wordmark-light.svg"></picture></h1>

Set the pace for cloud and local agents to discover, refine, and execute work.

**Explore the suite**

<p>
<a href="https://github.com/jystringfellow/kapellmeister"><picture><source media="(prefers-color-scheme: dark)" srcset="./docs/brand/kapellmeister-badge-dark.svg"><img alt="Kapellmeister" src="./docs/brand/kapellmeister-badge-light.svg"></picture></a>
<a href="https://github.com/jystringfellow/scoring-stage"><picture><source media="(prefers-color-scheme: dark)" srcset="./docs/brand/scoring-stage-badge-dark.svg"><img alt="Scoring Stage" src="./docs/brand/scoring-stage-badge-light.svg"></picture></a>
<a href="https://github.com/jystringfellow/metronome"><picture><source media="(prefers-color-scheme: dark)" srcset="./docs/brand/metronome-badge-dark.svg"><img alt="Metronome" src="./docs/brand/metronome-badge-light.svg"></picture></a>
</p>

A control plane for AI-driven delivery work. Agents, local or cloud, pull work through one claim protocol, and
WIP limits keep planning and execution within what a team can review and release. People set the pace through a
flag and an inbox, and deterministic rules owned by each repository decide approvals.

Metronome is a design and an early proof of concept.

Contributors can configure a fork as their branch push repository while keeping PRs, checks and review
against the upstream repository. See [instance configuration](docs/configuration.md) and [runner briefs](docs/runners.md).

- [SPEC.md](SPEC.md): the full design.
- [DECISIONS.md](DECISIONS.md): a frozen history of earlier decisions and design-review findings. New decisions
  go into SPEC.md, the docs and PR descriptions.
- [docs/runners.md](docs/runners.md): how agents take work and hand it back.
- [docs/backlog.md](docs/backlog.md): the backlog JSON contract.
- [docs/intake.md](docs/intake.md): writing source commands for scheduled intake and publishing.
- [docs/manager.md](docs/manager.md): writing and running a scheduled backlog manager.
- [docs/notify.md](docs/notify.md): notifying people about open asks and PR review waits.
- [docs/slack.md](docs/slack.md): verified Slack ask and proposal notices, with optional Socket Mode decisions.
- [docs/team-notify.md](docs/team-notify.md): telling the repository's owning team about recorded PRs.
- [docs/github-app.md](docs/github-app.md): using an installation identity for GitHub integrations.
- [docs/authentication.md](docs/authentication.md): OIDC for hosted APIs, CLI sign-in and run-scoped tokens.
- [docs/proposals.md](docs/proposals.md): propose an answer or plan approval and let the addressee confirm it.
- [docs/operations.md](docs/operations.md): health checks, database backups and restore.
- [docs/configuration.md](docs/configuration.md): declare workstreams and supervised loops in one file.
- [docs/container.md](docs/container.md): running and extending the container image.
- [docs/kubernetes.md](docs/kubernetes.md): deploying the Helm chart with PostgreSQL or SQLite.
- [docs/releasing.md](docs/releasing.md): publishing and signing releases.

## Install

On macOS or Linux with [Homebrew](https://brew.sh), add the tap and trust it once, then install:

```sh
brew tap playlist-tech/public
brew trust playlist-tech/public
brew install metronome
```

`playlist-tech/public` is a third-party tap, and newer Homebrew refuses to load a formula from a tap that is not
trusted. To trust only this formula instead of the whole tap, run
`brew trust --formula playlist-tech/public/metronome` in place of the `brew trust` line above.

On Windows with [Scoop](https://scoop.sh), add the bucket under the name `playlist-tech` and install from it by the
same name:

```powershell
scoop bucket add playlist-tech https://github.com/playlist-tech/homebrew-public
scoop install playlist-tech/metronome
```

Windows is a lightly tested client platform.

After each release, upgrade with `brew upgrade metronome` or `scoop update metronome`.

A copy installed earlier with `go install` lives in `$GOPATH/bin` (usually `~/go/bin`), which is often earlier on
`PATH` than the package manager's directory, so it shadows the package-manager install. Remove that copy, or
reorder `PATH` so the package manager's directory comes first. `metronome version` shows which one runs: for a
release build its CLI line shows the release tag and commit, for example
`cli:     version v0.0.1 commit 4e4c113296142a338398e1c4928068b9eeb31a82 modified false`.

Each [GitHub release](https://github.com/playlist-tech/metronome/releases) also carries the archives for
macOS and Linux (arm64 and amd64) and Windows (amd64), a `checksums.txt`, and build provenance you can check
with `gh attestation verify FILE --repo playlist-tech/metronome`. Contributors can build from source with the
Go version in `go.mod`: `go install ./cmd/metronome`.

Sign in once and the CLI remembers the server:

```sh
metronome login --server https://metronome.example.com
metronome version
```

`metronome version` prints the CLI's and the server's versions and warns when they differ by a minor version
or more.

## What runs today

Board sign-in defaults to any verified person (`auth.board_sign_in: anyone`), widening read access within
`actor_domain`; `roles` keeps operator/active-owner admission. Pair `roles` with
`workstream_creation: operators` for restricted creation. Sessions grant identity; engine roles decide writes.
The board offers workstream creation, owner/operator collaborator controls and ordinary ask answers for
active collaborators. API `POST /v1/workstreams` takes `{"name":"example"}`; creation makes the caller owner.

Use `metronome workstream collaborators list|add|remove WS [ACTOR]` to manage persistent per-workstream
collaborators as an owner or operator, and `workstream show WS [--json]` to see active collaborators.
API reads `/v1/workstreams`, `/v1/board` and `/v1/workstreams/{name}/collaborators` show active identities
with owners' visibility. POST `/v1/workstreams/{name}/collaborators/add` or `/remove` takes `{"actor":"sam"}`.
MCP `list_collaborators` reads them; person-only `mcp --write` adds form-confirmed `add_collaborator` and
`remove_collaborator`. Active collaborators can contribute and qualify as drivers on their workstream.
Item-owner plan powers require an active role; distinct named approvers retain their plan-specific exception.
File and runtime members grant no permissions or driver eligibility. See the [permission matrix and upgrade notes](docs/authentication.md#permission-matrix). Instance `workstream_creation` defaults
to `anyone`; explicitly setting `operators` restricts runtime creation. See [configuration](docs/configuration.md#file-contract).

Planning runners can claim items with `next --stage plan`, or use `run --stage plan` to renew a lease
and propose slices from a plan file. By default the item owner approves separately; workstreams can opt in to
[automatic plan approval](docs/runners.md#plan-gate). Implementers receive item criteria,
slice notes, dependencies and recorded decisions in their briefs. Owners can record changed answers with
`plan decide`; changes to unclaimed affected slices queue a targeted amend. See [planning work](docs/runners.md#planning-work).

`metronome mcp --runner NAME` serves the same claim, renew, report, ask, submit, drop and plan proposal
steps as typed tools to a local MCP client over stdio, using the CLI's server and credentials. `my_inbox`
lists open asks for the current actor, and `get_item` shows one item, its slices and their open asks in any session.

Start `metronome mcp --write` without a runner, run token or held run to answer asks, approve plans, start
planning a specified ready item without claiming it, drop planning items, sign off releases, or merge ready PRs.
`start_plan` refuses before confirmation if Plan is full (including 0/0) or the item names PRs without earlier work.
After the confirmation re-read, MCP sends `expected_status`, `expected_revision` (last proposal revision, or 0),
and `expected_plan_run` (empty for no open run) to `POST /v1/plan/start` and `POST /v1/items/{id}/plan/drop`.
Start also sends `expected_authored` for the shown proposal scope or lack of one. The tracker checks current state after
housekeeping, not history: an expired intervening claim can restore the same tuple. The tuple does not fence
declines without re-proposal, newly raised independent asks, or metadata-only Ready edits. Supplying any of the
three fields binds retries to the original actor, item and arguments; omission (even with `expected_authored`
alone) keeps legacy replay.
You can also change an item's owner, assign or unassign a runner, ask a question on an item or slice, or finish
a release directly by hand. Owner changes and direct release completion send `expected_owner` and `expected_wait`,
respectively, so the tracker can reject a stale confirmation. Assignment and ask tools re-read before writing.
`hand_off` and `take_back_handoff` use the signed-in `GET /v1/handoffs/preview` and
`GET /v1/handoffs/{id}/take-back/preview` routes. They send the confirmed IDs as `expected`; the tracker
rejects changed sets after housekeeping and binds conditioned handoff retries to the original request.
An owner or named approver can send back a pending plan they did not propose (except backlog-authored plans).
An owner can also send back an auto-approved plan that was not authored in the backlog, before any slice is
claimed or has a PR and while no amend proposal is pending. A pending amend is approved or declined at its own
revision without withdrawing the baseline.
Each action needs confirmation in an MCP client that can show a form; changed details require a fresh confirmation.
With verified sign-in, `--write` also lists and shows proposed actions, drafts, confirms, declines or withdraws
them, and lists, adds, removes, shares, unshares or copies personal rules. Confirming in your own MCP client
grants no new permission: it lets the client send the request, and the tracker decides whether you can act.
Human-confirmed MCP merges use your cached `gh` login. Configured `merge.auto_tiers` merges use the
poller's integration identity after a veto hold and fresh live gates, with one durable attempt per head.
Both refuse merge queues, classic branch protection (unless `merge.classic_protection` is `evaluate`),
and unknown queue status. See
[connect an agent over MCP](docs/runners.md#connect-an-agent-over-mcp).

An item owner, workstream owner or operator can permanently drop an unmerged executing slice with
`metronome slice drop ID [--reason TEXT]`, or confirmed person-only MCP `drop_slice` through `mcp --write`.
A drop returns 409 naming the blocking slice and attempt while any slice of the item has an automated
merge attempt in flight; wait for its result or recovery, including before dropping the last slice.
Unlike `metronome drop RUN`, which leaves a resumable stalled slice, this closes its active run first,
frees its slots and closes its asks. The external PR stays untouched. CLI/API results and MCP confirmation
name the retained PR as recorded open
(the operation does not check live GitHub state), warning that it can still be merged. Close it on GitHub
if it should not ship. The poller watches that exact PR for merge and raises an item decide flag naming
the slice and PR, without undoing the drop or changing completion accounting.
The board's item dialog retains dropped status, actor, time and optional reason, plus dropped IDs on done items;
history and activity show the audit events. Dropped slices leave active columns, slot holders and Needs attention.
Dependent siblings still wait on dropped prerequisites and need a person to decide how to change the plan.
Only surviving slices count toward merge and release completion. Back up and upgrade standby readers and
runner/dispatcher binaries, then upgrade the active service **last**: there is no switch, and it accepts
authorized drops as soon as it starts. Older runners may keep their commands running and count a failure even though late tracker mutations are refused. Remote drops
count toward dispatcher `--max-failures` and do not cancel the platform task. See
[upgrade guidance](docs/operations.md) and [runner stopping](docs/runners.md#wrap-an-agent-with-metronome-run).

Use `metronome assign I1 --runner platform` to route an item's planning and slices to a runner pool.
`metronome dispatch --runner platform --assigned --remote -- ./submit.sh` takes only that pool's
assignments and passes the assigner's identity to the remote adapter. See [assigned work](docs/runners.md#assigned-work).
Use `metronome handoff --from laptop --to cloud` to move your work in one step, and `metronome handoff take-back H1`
to restore its previous assignments. See [runner handoff](docs/runners.md#hand-off-to-another-runner).

Use `metronome owner I1 sam` as the current owner with an active workstream role or an instance operator
to change an item's owner. Workstream owners/operators can recover an item whose current owner has no role;
the new owner must have an active workstream role in sign-in mode.
Open asks and plan approvals addressed to the old owner move to the new one; active runs continue.
Use `metronome workstream set NAME --owner-on-claim driver` to let eligible workstream owners, operators
or verified signed-in active workstream collaborators take item ownership when they drive work out of Ready
into planning. The default is `keep`; a new source owner still wins. See
[workstream settings](docs/configuration.md#file-contract).

Build step 1 of the SPEC: one `metronome` binary holding an HTTP service, a CLI and an append-only
event log in SQLite or PostgreSQL. Items, slices, runs, slots and asks are all derived from the log, so restarting the service
replays it. `metronome github poll` reads each submitted slice's PR through `gh` and records what GitHub shows:
the PR opening, checks on its head, review and merge. Request changes, a `/metronome fix` command and
new unresolved review comments after a quiet period can queue rework. The brief carries quoted feedback;
after the runner submits, the poller replies with the recorded commit and resolves addressed threads.
The poller pages review threads, comments and reviews, with 50 GraphQL calls per read by default
(`--review-page-budget`). On tracked PRs it captures trusted first-page commands before recording PR opening,
checks and conflict or behind rework. Later-page commands follow those events. Review entry waits for complete,
settled activity. Incomplete review data holds verdicts, same-head approval recovery and new review or merge
asks; definite blockers still withdraw existing asks.
The board shows one note per slice with incomplete review data; it raises no ask and is lost on server restart
until the next poll reports it again.
Separately, a recorded review-entry hold survives restart and shows why a slice remains in `pr_open`.
It keeps the Execute slot. Unanswered trusted feedback queues triage after the quiet period, or raises
one owner decision ask when `review.quiet_period: 0`; approved PRs use the same triage path.

For `conflicts_with_base` rework waiting in `queued` or `stalled`, a new mergeable head on the
recorded open, non-draft PR clears the rework into `pr_open`, regardless of checks. The head must differ
from the conflict-causing head. GitHub must report `MERGEABLE`, with neither mergeability field `UNKNOWN`
and merge state other than `DIRTY`; `BLOCKED` is allowed. Unknown or conflicting observations leave the
slice waiting at its recorded head and retry on later polls, even when checks are green. Normal checks,
review-entry holds and behind-base policy then apply. Any held Execute slot stays held until review entry;
Review capacity is kept or restored. Running and flagged rework do not clear this way.

It also returns a slice waiting for other rework to review
when its recorded PR gets a new green head outside a run. A slice waiting for rework after failed checks
(`checks_failed`) also returns to review with no pusher when its failed head turns green on a rerun.
On that head, a manual `metronome github rework-fixed` records a person's assertion that checks are green,
does not fetch checks, and refuses `--by`. For `checks_failed_after_approval`, the same command restores the
recorded approval instead. Use `--rework-event` only for that restore; omit it to target the current
occurrence. Claimed rework still follows the run protocol. The poller also records a merge of the recorded
PR by a named person while the slice is queued, stalled or running for rework. The same events can be
entered by hand with `metronome github rework-fixed` or `metronome github merged` (for a rework merge,
give `--repo`, `--number`, `--head` and `--by`).

SQLite is the default for a laptop or a single small host and remains fully supported. PostgreSQL is the
recommended default for hosted instances. Choose a file path or PostgreSQL URL with `serve --db`, or read the
value from an environment variable with `--db-env NAME`. Run one writer per instance; PostgreSQL enforces
this with an advisory lock. See [operations](docs/operations.md) for migration, backups and restore.

Adopt an existing PR from upstream or your [configured fork](docs/configuration.md#file-contract) with
`metronome github adopt acme/app#12 --workstream default`, or
configure `metronome workstream set default --adopt-label metronome:adopt` and run
`metronome github poll --adopt-repo acme/app`. A Ready source item naming a PR via a `PR:` line or linked
GitHub PR normally goes to adoption. A taken Azure Boards item with a complete PR list is offered for
planning instead once all those PRs are merged or closed; the brief lists them as `earlier_prs`.
Reopening a PR blocks the offer once observed while Ready, not after planning starts. Adoption reserves
Review capacity, follows the PR's own branch, and is idempotent. Signed-in `github adopt` records
the adoption without polling checks or reviews, including for operators; a supervised GitHub poller or
operator-run `github poll` updates those afterward. Other forks are refused. Rework runners
update the shared branch in the pinned push repository first; see [adopted PRs](docs/runners.md#adopted-prs).

Each item belongs to one workstream, with independent Ready, Plan, Execute, Review and Release limits.
The approver cap remains global per person. Existing logs and backlog syncs without a workstream use
`default`. A zero stage limit prevents new slot allocations in that stage; existing slots stay held.
Ranks are local to each workstream. Without a filter, planning and claims choose eligible work across
workstreams, and each workstream has its own board view.
Stage limits and review, merge, release and plan approval settings resolve per field: a workstream's
own value, then the instance default if provided, then the built-in value. Setting a field pins it;
`workstream set NAME --inherit FIELD,...` removes the override. Use `workstream list --json` for the
complete CLI settings view, including `sources` (`workstream`, `defaults` or `built_in`).
Each workstream can configure review triggers and trust with `workstream set`: Request changes is on,
the command is `/metronome fix`, and the quiet period is `10m` by default. Automatic trust counts people on
private and internal repositories, and only people with write access on public repositories. Bots require an
explicit allowlist because they can quote text they did not write. Set `--reply-footer TEXT` to identify
automated replies the poller posts for that workstream. See [review comments](docs/runners.md#review-comments).
The poller watches merge readiness on open PRs, including after approval: by default conflicts queue rework and
mergeable branches GitHub marks as behind are updated only after approval (`merge.update_behind: approved`).
They can still get a human-review ask while behind, but not a merge ask. Set `--update-behind always` to update
before approval too. A refused update can queue rework; permission 403s name the requirements to check and
queue rework at most once per observed base head. Unknown outcomes wait up to 15 minutes for the head to move.
Timeouts at an already capped base record a refusal instead of queuing rework again.
Only required checks count when GitHub reports
any; optional failures are poll notes, not review or merge blockers. If none are required or the read is
unavailable, all checks count. An unavailable read is noted in poll health without itself failing the round.
Metronome reruns failed jobs at most once per head, only in runs with failing required checks when any are
required and the read succeeds, or in all failed runs otherwise. Review and approval need current-head green.
A green rerun after approval restores the recorded approval while rework is waiting, unless mergeability is
unknown or an applicable conflict or behind policy is `rework`. The merge ask returns only when the usual gates pass.
An update that moves the head withdraws approval. When a PR is ready and its trusted review threads are answered,
the poller puts a merge ask in the item approver's inbox (or the owner's inbox if there is no approver) and
highlights it on the board.
A person merges by default; configured `merge.auto_tiers` lets the poller merge after the veto hold
and fresh live checks. See [merge readiness](docs/runners.md#merge-readiness) for the workstream settings.

With required AI reviewers configured, the poller asks the item owner to review on GitHub once the current
head is green under these rules, all required AI reviewers have reviewed it, and no thread they opened remains
unresolved. A mergeable `UNSTABLE` PR qualifies only when a complete read proves that there are required
checks, those checks are green, and at least one optional check is failing or pending.
For ownerless items it asks each configured fallback approver. The ask closes when the PR or head changes,
readiness is lost, review is acted on, the slice is parked, or the reviewer or fallback list changes.
See [human review readiness](docs/runners.md#human-review-readiness).

Release runners use `next`, `run` or `dispatch --stage release` to claim fully merged items holding a
Release slot. They report evidence or a failure; the item owner signs off successful tier 2 and 3
releases. The default `2_and_3` policy lets tiers 0 and 1 finish at merge; `all` sends every tier through
Release and `none` lets every tier finish at its last merge. The policy is set for an item at final PR
approval, so items already in Release keep their path. The `/v1/board` item's `release_wait` line shows
the open release run, the open verify ask, or that no release runner is dispatching for the workstream.
Ticks fill available slots for items awaiting Release in rank order, breaking ties by item ID. Lowering
the limit does not revoke any slots.
See [release work](docs/runners.md#release-work).

A slice may list `after`, the 1-based positions of slices of the same item that must merge first.
Until they do, claims skip it, and `board` shows what it waits on.
Items may also list `after` refs, and slices `after_items` refs, of other items in the same workstream
that must be done first (including release when required). See [backlog](docs/backlog.md) and
[intake](docs/intake.md) for the contract and source mappings.

To hold a queued or stalled slice, use `metronome ask --slice I1.2 --type decide --question 'Ready to start?'`.
Runners skip the slice while a decide, answer, approve or verify ask is open. Use `metronome answer FLAG 'go ahead'`
to release the hold. An answer ask also lifts its hold when it times out; a decide ask does not time out.

Backlog items may carry pre-planned slices. `plan start` proposes them automatically and asks the item's
owner to approve, even in workstreams that opt in to automatic approval for run-backed plans. For items marked
`started`, the planner gets those slices in its brief instead. If the backlog supplies no predicted tier,
tier 1 is proposed for confirmation and the plan always needs a person.

`metronome intake` runs a source command once or on a schedule and mirrors its ranked backlog into a
workstream's Ready queue. The command owns source access and reports claims held by other instances.
Unlike add-only `backlog sync`, intake updates Ready items and shelves those missing or claimed elsewhere;
it never discards work in Plan or later. Closing a source item does not clear a successor's wait for
a release still in progress in Metronome.

Configure a `manager` in `serve` to run a workstream's backlog maintenance command on a schedule,
or run it once with `metronome manage`. The command files, labels or ranks issues at the source without
overwriting human edits. See the [manager contract](docs/manager.md).
The built-in [`metronome github follow-ups`](docs/manager.md#filing-decisionsmd-follow-ups) manager files
explicitly marked Open questions from `DECISIONS.md` as GitHub issues.
With a GitHub App, managers get a read-only token by default. For a manager that writes, set
`github_permissions: write` in its configuration or run it with:

```sh
metronome manage --workstream example --github-permissions write -- ./manage-example.sh
```

`metronome github issues` is a read-only intake source for open labelled GitHub issues. It uses `gh`,
optionally ranks issues by a GitHub Project's numeric field, and supplies one pre-planned slice per issue.
Plans still need their owner's approval. See [intake](docs/intake.md) for the mapping and flags.

`metronome ado items` reads flat Azure Boards queries through `az`, ranks work items, and maps their
owners, HTML descriptions, acceptance criteria, tags and repository markers. Assigned and non-ready
work is skipped by intake unless it carries this instance's claim tag. See [Azure DevOps intake](docs/intake.md#built-in-azure-devops).

On a hosted instance, `metronome source` can manage paired GitHub or Azure DevOps intake and publishing,
or an intake-only HTTP feed using `metronome http items`. Targets and credentials come from
[operator-approved profiles](docs/configuration.md#built-in-source-profiles).

`metronome publish` mirrors workstream transitions back to a source command with a durable cursor.
`metronome github publish` updates a GitHub Project Status without replacing a value changed by a person
between runs, comments with PR links, marks claims and closes done issues. `metronome ado publish` updates
Azure Boards state, assignment, claim tags and PR hyperlinks through revision-guarded patches. See the
[publish contract](docs/intake.md#publishing-back-to-the-source).

For standalone loops, run the two commands (in separate terminals) with the same instance name and
assignee. With the GitHub CLI, you can omit `--assignee` from both commands to use the signed-in login:

```sh
metronome workstream create example
metronome intake --workstream example --every 10m -- metronome github issues --repo acme/app --project acme/3 --instance laptop-a --assignee pat --owner pat
metronome publish --workstream example --name board --every 1m -- metronome github publish --project acme/3 --instance laptop-a --assignee pat
```

With a GitHub App, intake and custom publishers default to read-only tokens. The direct built-in GitHub
publisher above keeps the full grant if `metronome` resolves to the running binary. For a custom publisher
that writes to GitHub, use `metronome publish --workstream example --name board --github-permissions write -- ./publish-example.sh`.

For a shared Azure Boards source, use the same instance name and assignee on both commands:

```sh
metronome intake --workstream example --every 10m -- metronome ado items --org https://dev.azure.com/example --project acme --wiql ready.wiql --owner pat --instance laptop-a --assignee pat@example.com
metronome publish --workstream example --name board --every 1m -- metronome ado publish --org https://dev.azure.com/example --project acme --instance laptop-a --assignee pat@example.com
```

See [Azure DevOps publisher](docs/intake.md#built-in-azure-devops-publisher) for process presets and overrides.

For a standalone Notion source, put the integration token in `NOTION_TOKEN`, set `NOTION_DATABASE`
to the database or data source ID, and try [Notion intake](docs/intake.md#built-in-notion) directly
before scheduling the two loops. Use one feed per data source:

```sh
metronome intake --workstream example --every 10m -- metronome notion items --database "$NOTION_DATABASE" --token-env NOTION_TOKEN --ready-statuses Ready --done-statuses Done --owner pat
metronome publish --workstream example --name notion --every 1m -- metronome notion publish --database "$NOTION_DATABASE" --token-env NOTION_TOKEN
```

See [Notion publisher](docs/intake.md#built-in-notion-publisher) for status mapping, PR links and retries.

```sh
go build -o metronome ./cmd/metronome
export PATH="$PWD:$PATH"
./metronome serve --db metronome.db &

./metronome backlog sync backlog.json        # {"items":[{"ref":"ACME-1","title":"…","intent":"…","owner":"pat"}]} (optional labels, predicted_tier and slices; see docs/backlog.md)
./metronome plan start
 # Alternatively: metronome --as planner-laptop run --stage plan --runner laptop -- ./plan-item.sh
./metronome --as planner plan propose I1 --slices slices.json   # [{"title":"…","repo":"acme/app","criteria":["…"],"approvers":["rev"]},{"title":"…","repo":"acme/app","after":[1]}]
./metronome --as pat plan approve I1

./metronome next --runner laptop             # claims a slice and prints its brief: run R1, lease 15 minutes
./metronome report R1 --note "tests written" # renews the lease
./metronome ask --run R1 --type answer --question "CSV or JSON?"
./metronome inbox pat
./metronome answer F2 "CSV"
./metronome next --runner laptop --json      # resumes the answered slice as JSON: run R2
./metronome submit R2 --branch metronome/I1.1
./metronome --as github github poll --every 1m  # follows the PR on that branch until it merges
./metronome board
./metronome workstream create example --execute 0
./metronome backlog sync --workstream example source.json
./metronome intake --workstream example --every 10m -- ./backlog-from-source.sh
./metronome workstream create metronome
metronome intake --workstream metronome --every 10m -- metronome github issues --repo OWNER/NAME --project OWNER/N --rank-field Rank
metronome intake --workstream default -- metronome ado items --org https://dev.azure.com/example --project acme --wiql ready.wiql --owner pat
./metronome workstream set example --execute 2
./metronome workstream set example --groups pat,platform
./metronome workstream list
./metronome workstream list --group platform
./metronome workstream set example --inherit limits.execute
./metronome workstream list --json
./metronome board --workstream example
./metronome board --group platform
./metronome board --label slow
```

Run `metronome help` for every command.

Set `workstream_defaults` in the [instance file](docs/configuration.md#file-contract) to provide defaults
for every workstream, including those created at runtime and `default`.

A hand proposal needs a different actor to approve it. A token-verified run proposal needs the item owner's
approval in a separate request, even when the owner launched the planner. Without the run token only the
claimant can propose through the run, and a different actor must approve.

While `serve` runs, open <http://127.0.0.1:7340/> for the read-only board. Search for a workstream or item,
check workstream capacity and recent activity, then open a workstream to see cards in Ready, Plan, Execute,
Review and Release. Open a card for its slices, PRs, runs, assignment, asks, recent events and CLI next step.
The overview shows Workstreams, Needs attention, Running and In review tiles; workstream views omit them.
Workstreams counts each visible workstream once, with a group-specific total on group overviews.
Needs attention breaks down waiting asks, lease warnings, slice issues and over-cap reviewers. Running counts all runs
in visible workstreams even when item filters hide their cards. In review counts filtered slices actually in review,
not Review slot reservations. The approver note and reviewer panel show instance-wide load against the cap,
even on group views where attention is group-scoped.
The finder also shows supervised loop health, helping distinguish a quiet workstream from a failing loop.
Each matching Kanban column shows one dot for the worst state among its applicable loops: hover or focus for a summary,
or activate for details on every matching loop. The workstream health pill lists all applicable loops when expanded
and opens when a loop first fails or stops; you can collapse it without the next unhealthy refresh reopening it.
Workstream, group (`/?group=NAME`), item and filter links are shareable; label and Mine filters do not change capacity totals.
When workstreams have `groups` configured, the finder rail organizes them into collapsible group sections and
the overview groups workstream cards by section, with each group link opening a scoped view of its workstreams.
Capacity chips on each overview card and Kanban column header show used/limit, without a repeated strip in the
selected workstream header. Over limit uses the danger
tone, Full and No capacity (0/0) use the warning tone, and below-limit stages show only the counts in the info tone.
Execute and Review chips count slot holders, not cards. Below each chip, the split shows where holders' slice cards
are, including holders with no slice card. Expand it to see the slices and open their items. A card hidden by a filter
keeps its slot and is marked “hidden by filter” rather than counted as here. The header also notes cards that hold
no slot in their own column, using a plain line instead of a list when usage is zero.
Needs attention and Recent activity start collapsed, with a first-item preview and an event count and latest time,
respectively. Show/Hide reveals the lists (up to 30 matching events), and refreshing preserves their open or closed state.
Activity follows the workstream or group and board filters. When there are no matching or unplaced events,
Recent activity shows only the empty summary.
Item cards show PR check results and merge readiness as chips. Long run chips wrap, and item dialogs show label
pills and inset cards for slices and asks.
Star workstreams for Favorites and enter your login, email or runner names in **Me** to see work that needs you.
Each nonempty comma-separated name becomes a removable chip backed by `metronome.me`. Signed-in board sessions
show a read-only identity instead and leave that preference untouched. Use Hide rail / Workstreams to toggle the
desktop rail; `metronome.rail` remembers the choice without affecting the narrow drawer. These preferences stay in
your browser and do not authenticate you.

The board follows the system light or dark theme (with a header Light/Dark switch), stacks columns on small screens and pauses live refreshes
when hidden. It turns off transitions and animations when the browser prefers reduced motion.
Press `/` to open the rail if needed and focus Search, use the arrow keys to move between search results or board cards, and press
Escape to close item details. It ships inside the binary and works with anonymous reads where enabled.
Keep an unauthenticated service on loopback or behind an authenticating proxy.

Hosted instances can set their own [board name, logos, favicon and theme](docs/theming.md).
For a hosted service, enable [OIDC](docs/authentication.md) or keep the board and API behind an authenticating proxy. See
[running as a service](docs/operations.md) for probes and online backups.

Run an instance from one file with `metronome serve --config instance.json`. It applies workstream settings
and supervises intake, managers, publish, GitHub polling and dispatch. The board and `metronome board` show their
health since the service started. See [configuration](docs/configuration.md).
Owners can add, set, list and remove registered loops at runtime with `metronome source` and `metronome dispatcher`.

To wrap a coding agent and keep its lease alive until it finishes:

```sh
./metronome run --runner laptop -- sh -c 'claude -p "Do the work in $METRONOME_BRIEF" && git branch --show-current > "$METRONOME_BRANCH_FILE"'
```

The command receives the claim and service details in `METRONOME_*` environment variables (see
[docs/runners.md](docs/runners.md)). The brief file contains the same JSON as `next --json`. By default the wrapper
renews the lease every five minutes (`--every` overrides this), submits on success with a branch in
`METRONOME_BRANCH_FILE`, and otherwise drops the run, keeping the slice's slots. A command that already closed
its run is left alone. A local command whose renewal reports server closure as `superseded`, `slice_dropped`, `released`
or `lease_expired` receives SIGTERM, then SIGKILL after 30 seconds if needed; the wrapper records no further
result or PR. Standalone run targets the child PID; dispatch tears down the owned child process group.
See [runner stop behavior](docs/runners.md#wrap-an-agent-with-metronome-run) for output bounds and failure accounting.
Metronome prints its own messages to stderr.
A branch file containing a credential drops the run with exit 1 without submitting or printing the branch.

Use `metronome dispatch --runner laptop --concurrency 2 --open-pr -- ./run-agent` to keep two execute
workers busy. The command must isolate their checkouts and push each branch before returning it. After an
accepted submit, Metronome opens or reuses a PR; `--stage plan` dispatches planners instead, without PRs.
See [dispatch and PR opening](docs/runners.md#dispatch) for backoff, failure limits, attribution and shutdown.
Use [`metronome dispatch --profile`](docs/runners.md#runner-profiles) to run planning, execution and release together,
with commands that follow the [stage contracts](docs/runners.md#stage-contracts).

## Container image

The multi-architecture image packages the same binary and `gh` for single-instance hosted shadow mode.
See [running a container](docs/container.md) for persistent storage, adjacent intake and publish loops,
and extending the generic image. Registry publication requires the maintainer-reviewed release workflow.

## Proposed actions

With OIDC enabled, a signed-in agent can draft an answer or approval without acting as the person. The
addressee reviews the draft and confirms it using their own sign-in; Metronome then records the action as
that person. Use `metronome proposal answer` or `approve-plan` to propose, `list` or `show` to review, and
`confirm`, `decline` or `withdraw` to act on a proposal. `confirm` shows the pinned plan or ask and prompts
before posting; use `--yes` to skip the prompt. See [proposed actions](docs/proposals.md) for examples.

With verified sign-in, use `metronome rule add --workstream W --trigger item_done`, `rule list
--workstream W`, or `rule remove --workstream W ID` to manage your own notification rules. Share or
unshare your rule with `rule share ID --workstream W` or `rule unshare ID --workstream W`. Browse
shared rules with `rule list --shared --workstream W` and copy one with `rule copy ID --workstream W`.
Delivery is [enabled by an instance operator](docs/notify.md#personal-rules).

## Developing

```sh
go vet ./...
go test ./...
```

The React + MUI board at `/` ships inside the Go binary. Item links use `/items/<id>`; old `/ui-v2`
board and item links redirect to the new URLs. With [board sign-in](docs/authentication.md#board-sign-in), people
can create workstreams when permitted, manage collaborators as owners/operators, approve and send back plans,
assign and unassign items, and answer asks as themselves. `whoami` and device completion expose
`operator` and `can_create_workstream`; server role refusals keep open-mode sessions signed in. Mine includes
workstreams the signed-in actor owns and workstreams containing items they own or are assigned to. Personal
item cards and counts follow item ownership and assignment. Without a board session, the board stays
read-only and Mine uses local Me.
Go builds and tests do not need Node. To change the React board, use the Node version pinned in
`ui/.nvmrc`, run `(cd ui && npm ci && npm run build)`, and include the generated `internal/api/board/`
files with the source changes. Run `ui/check-bundle.sh` on a clean checkout to check that rebuilding
does not change the bundle.

To run the browser tests locally:

```sh
METRONOME_BROWSER=/path/to/chromium go test -count=1 -run '^TestBoardPage' ./internal/api
```

The `browser` CI job runs both checks.

The seeded board monkey tests are for nightly or on-demand runs, not PR CI. Run them with Chromium:

```sh
METRONOME_MONKEY=1 METRONOME_BROWSER=/path/to/chromium go test -count=1 -v -run '^TestMonkey' ./internal/api
METRONOME_MONKEY=1 METRONOME_BROWSER=/path/to/chromium METRONOME_MONKEY_SEED=42 METRONOME_MONKEY_ACTIONS=120 go test -count=1 -v -run '^TestMonkeyBoard$' ./internal/api
```

`TestMonkeyBoard` logs its seed before opening Chromium and runs 300 actions by default. Set
`METRONOME_MONKEY_SEED` to replay a seed and `METRONOME_MONKEY_ACTIONS` to run at least 100 actions.
This slice does not add a scheduled workflow or file issues automatically.

## License

[Apache-2.0](LICENSE)

## Retire a workstream

Leave a stream idle to keep its queue and refs. An instance operator can retire one with
`metronome workstream archive NAME --json`, which drops Ready/shelved items (returning `dropped_items`),
releases refs permanently and hides it from default lists. Open work, asks/proposals, stored loops
and instance-file declarations block archive; `default` is protected. Archived streams reject writes.
`workstream unarchive NAME` restores visibility and writes, without reviving items or reclaiming refs.

Use `board --archived`, `workstream list --archived`, API `?archived=true` on board/workstream reads,
or MCP `list_work` with `archived: true` to include both archived and active streams. Archive/unarchive
use operator-only empty-object POSTs to `/v1/workstreams/NAME/archive` and `/unarchive`; fresh repeats
conflict and exact request-ID retries return the original result. Old item IDs remain readable through
events, authorized run/release history, MCP `get_item` and read-only browser `/items/ID` links, subject
to existing authentication and recent-history bounds. Board-session writes cannot archive streams.

Take a pre-upgrade backup: both events are forward-only and unarchive cannot make an old binary replay
them. Remove archived declarations before startup; serve names conflicts before configuration writes.
Drain and stop the old publisher before reusing refs. See [operations](docs/operations.md#retiring-a-workstream-and-rollback)
for rollback, publisher handoff and the `anonymous_reads` implications.

## Record a repository move

After a GitHub transfer or rename, an instance operator can run
`metronome --request-id transfer-example repo rename acme/app beta/newapp` (`--json` is available).
The operator-only HTTP equivalent is `POST /v1/repos/rename` with `{"from":"acme/app","to":"beta/newapp"}`;
MCP, run tokens and board sessions cannot rename repositories. The `repo_renamed` event preserves
tracked item/PR identity and canonicalizes stale old-name facts. It is **forward-only**: older
binaries fail replay. **Back up before a rename**; rollback restores the pre-rename backup and
loses subsequent events. Operators must update connector allowlists, owner/App installation,
forks, team routes and loop/runner settings themselves. Forward chains are supported; reverse
renames are unsupported because old names stay reserved aliases. The publisher may repeat one
PR-link comment per linked issue or redo assign/status work once. Follow the
[seven-step transfer runbook](docs/operations.md#repository-transfer-or-rename) before resuming dispatch.
