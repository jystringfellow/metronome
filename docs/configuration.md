# Running an instance from one file

Declare workstreams, dispatchers, repository-owning teams, and schedules for intake, manager, notify,
team_notify, publish and GitHub polling in a JSON file. Start the service with
`metronome serve --db metronome.db --config instance.json`.

The database is chosen by `serve --db` or `--db-env`, not by the configuration file. For hosted PostgreSQL
instances use `metronome serve --db-env METRONOME_DB --config instance.json` with a URL supplied securely.

Database environment names cannot use reserved process/runtime variables. In particular,
`METRONOME_PUBLISH_ROUND`, `METRONOME_PUBLISHER_ADOPTED_AWAY`, `METRONOME_PUBLISHER_CONFIG` and
`METRONOME_BOARD_URL`, `METRONOME_BOARD_SESSION_KEY` and `METRONOME_BOARD_SESSION_KEY_FILE` are reserved,
as are `METRONOME_GITHUB_TOKEN` and names starting with
`METRONOME_GITHUB_TOKEN_`, including case variants. Custom names such as `METRONOME_DB` remain valid.

For PostgreSQL handoff use `--standby`, optionally `--standby-hold 25s` and `--drain-delay 3s`.
Durations must be nonnegative; standby is not supported with SQLite. During `taking_over`, the
candidate replays the log and applies the instance file and owner seeds locally while external
requests wait. After configuration and owner seeding, stored loops are reconciled, registered in
health and started before the single Ready transition; the stored source reader is also registered
before Ready, so held source-adoption requests use the complete handler when they wake. Bootstrap
exposes only local management calls and no source reader. Configured loops start after Ready. A
failed startup wakes held requests with 503 (`Retry-After: 1`) and releases the writer lock. `/readyz`
intentionally reports 200 `standby` after compatibility/holder checks and 200 `taking_over` through
config application and owner seeding. A request's hold is measured once from arrival across both
states, before sign-in checks; local startup calls use the trusted local transport and retain their normal authorization
rules. A positive drain advertises handoff capability even without `--standby`; zero drain disables
that advertisement and is unsuitable as an incumbent for overlap. Parent cancellation skips the
signal drain. See [operations](operations.md) for shutdown budgets and rollout prerequisites.

```json
{
  "version": 1,
  "actor": "metronome",
  "operators": ["ops"],
  "workstreams": [
    {
      "name": "example",
      "limits": {"ready": 10, "plan": 3, "execute": 2, "review": 6, "release": 2},
      "adopt_label": "metronome:adopt",
      "run_as": "svc-example",
      "review": {"changes_requested": true, "fix_command": "/metronome fix", "quiet_period": "10m", "hold_ask_after": "30m", "trust": "auto", "trusted_bots": [], "required_ai_reviewers": [], "fallback_approvers": [], "reply_footer": "Written by an automated agent.", "pr_footer": "Prepared for the example project."},
      "merge": {"on_conflict": "rework", "on_behind": "update", "on_red_after_approval": "rerun_then_rework", "update_behind": "approved",
        "land_older_first": false, "hold_timeout": "4h", "land_before_dependents": false, "classic_protection": "refuse"},
      "intake": {
        "every": "10m",
        "command": ["metronome", "github", "issues", "--repo", "acme/app", "--project", "acme/3", "--instance", "hosted", "--owner", "pat"]
      },
      "manager": {
        "every": "30m",
        "command": ["./manage-example.sh"],
        "github_owner": "acme"
      },
      "publish": [
        {"name": "board", "every": "1m", "batch": 100,
         "command": ["metronome", "github", "publish", "--project", "acme/3", "--instance", "hosted"]}
      ],
      "dispatch": [
        {"name": "build", "runner": "builder", "concurrency": 2, "open_pr": true, "command": ["./run-agent"]}
      ]
    }
  ],
  "github_poll": {"every": "1m", "actor": "github", "adopt_repos": ["acme/app"]},
  "teams": [
    {"name": "example", "repos": ["acme/app"], "channel": "#example", "mention": "@example", "since": "2026-12-03T07:00:00Z"},
    {"name": "platform", "stages": ["checks_green", "merged"]}
  ],
  "team_notify": {
    "every": "1m", "command": ["./notify-team.sh"], "batch": 50,
    "workstreams": ["default"],
    "route_command": ["./route-team.sh"], "route_since": "2026-12-03T07:00:00Z", "stages": ["ready"]
  }
}
```

## Pinned skill registry

Declare sources and immutable skill pins in the instance file:

```json
{
  "skill_sources": [
    {"repo": "acme/skills", "path_prefix": "skills", "token_env": "EXAMPLE_SOURCE"}
  ],
  "skills": [
    {"name": "review", "kind": "skill", "repo": "acme/skills", "path": "skills/review",
     "commit": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
     "digest": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
     "scripts": "none"}
  ],
  "skill_max_bytes": 26214400,
  "skill_retention": "720h"
}
```

Use the actual full 40-hex commit and canonical SHA-256 tree digest; the example pins are placeholders.
`skill_sources` allowlists exact `owner/repo` values. An optional `path_prefix` restricts entries to
that relative subtree, including the subtree itself, at path-component boundaries. An omitted prefix
allows the repository root. Paths must be safe relative Git tree paths: no leading slash, parent or
dot components, backslashes or ambiguous names; empty or `.` selects the root. Names must be unique.
`kind` defaults to `skill` and also accepts `plugin`; any other value is refused. `scripts` defaults to
`none` and also accepts `sandboxed`.

A `kind: plugin` entry is pinned, verified, delivered, retained and shown in provenance exactly like a
skill, and a dispatcher binds it with the same `skill: NAME`. `config check` stays offline and only
checks the kind. At startup, hydration (for freshly fetched and already stored trees alike) also
requires `.claude-plugin/plugin.json` to exist and parse as a JSON object, and refuses the entry,
naming `skills.<index>`, if it does not. Every path the manifest declares in `skills`, `commands`,
`agents`, `outputStyles`, `hooks`, `mcpServers` or `lspServers`, and every `${CLAUDE_PLUGIN_ROOT}/…`
path inside inline hook or tool server definitions, must be relative and stay inside the pinned tree,
including through symlinks. A plugin that declares hooks or tool servers (or ships `hooks/hooks.json`,
`.mcp.json` or `.lsp.json`) is refused at `skills.<index>.scripts` unless registered
`"scripts": "sandboxed"`, which binds only to a dispatcher with `sandboxed: true`.

A source's optional `url` defaults to `https://github.com/<owner>/<repo>.git`. HTTPS and credential-free
HTTP or local `file:///absolute/path` sources are supported. URLs cannot contain credentials, query
strings or fragments. `token_env` names the server's read credential and requires HTTPS, even when
unset. Startup captures these values through the secret handoff, strips their variables from child
environments and redacts diagnostics, including quoted or escaped credential values in early
configuration decode errors. `--secret-file` treats them as private credentials;
`--secret-files-only` refuses direct values. They cannot double as `--db-env`.
`METRONOME_SKILL_DIR`, `METRONOME_SKILL_KIND`, `METRONOME_SKILL_REF`, `METRONOME_SKILL_ARCHIVE` and
`METRONOME_SKILL_QUERY` are reserved runtime names and cannot be database or source credential names.

`skill_max_bytes` defaults to 25 MiB (26,214,400 compressed bytes); it must be positive. Expanded
payload is capped at four times that limit, with at most 10,000 entries. `skill_retention` defaults
to `720h` (30 days) and must be a positive duration. Nothing is truncated to fit.

`config check` and pre-database load validation are strictly offline: they check the registry,
source allowlist, paths, full commits, digest syntax and dispatcher bindings, without opening a
database, inspecting Git trees, running commands or contacting providers. Config check also requires
nonblank values for source `token_env` references. Content checks happen during **serve startup
hydration before active readiness**, not during config check. The server fetches new or unverified
pins from Git, verifies their digest and stores their archive. It skips Git only for a previously
verified exact `(source URL, path, commit, digest)` tuple whose stored blob still verifies. A blob
with a matching digest alone is insufficient. Both fresh and cached trees are refused at
`skills.0.scripts` (using the entry's zero-based index) if script-bearing content is declared `none`.
Hydration failure stops startup before traffic or loops start; Git availability is therefore a
startup dependency for new pins unless they were pre-staged with `skill add` (below). Standby readiness
retains its documented standby/takeover semantics.

### Manage pins with the CLI

Registry entries are reviewed configuration, so the `skill` commands edit the instance file (or print a
patch) rather than changing the running registry. They talk to a running server, which does all Git
access with its own allowlist and source credentials; the CLI never needs a source credential.
`add`, `update` and `verify` require an instance operator when authentication is enabled; run tokens
are always refused. `list` is a read.

- `metronome skill add NAME OWNER/REPO//PATH@REF --config FILE [--scripts none|sandboxed] [--print]`
  has the server resolve `REF` (branch, tag, `HEAD` or full SHA) to its full 40-character commit, fetch
  and verify the tree, and store its archive and verified `(source URL, path, commit, digest)` tuple.
  It prints the file list with script-bearing files marked `[script]`, the digest, the archive size
  and any authoring-guidance warnings (these never refuse), then writes the pinned entry into the
  `skills` list of `FILE`, leaving the rest of the file's bytes unchanged. `--print` prints the patch
  instead. A script-bearing tree is refused unless `--scripts sandboxed` is given, and nothing is
  written. `OWNER/REPO` must already be in the running server's `skill_sources` and in `FILE`.
- `metronome skill update NAME [@REF] --config FILE [--scripts none|sandboxed] [--print]` prints the
  server's `git diff --stat --patch` between the pinned commit and `REF` (default `HEAD`), restricted
  to the entry's path, before re-pinning and rewriting the entry. Diffs over 1 MiB are cut and marked.
- `metronome skill verify [--json]` asks the server to re-verify every stored blob and to check that
  every referenced pin has a present, valid blob: active registry entries, stored dispatcher bindings
  (active and pending), open runs and runs closed within `skill_retention`. It prints each tampered
  and missing digest with what references it and exits `1` if there are any.
- `metronome skill list [--json]` prints the server's active registry: name, `repo@short-sha`
  (prefixed with the source host when it is not github.com), path, digest and scripts policy.

`skill add` stores the archive before the reviewed file is deployed, and retention keeps every blob
younger than `skill_retention`. Deploying the reviewed file within that window therefore hydrates
the new pin from the database without contacting Git; see [operations](operations.md#skill-hydration-and-retention).

### Owner-scoped sources

An organisation with many repositories can allowlist an owner instead of listing each repository:

```json
{
  "skill_resolver": {"command": ["./resolve-skill.sh"]},
  "skill_sources": [
    {"repo": "acme", "resolver_trusted": true, "github_app": true},
    {"repo": "example", "resolver_trusted": true, "token_env": "EXAMPLE_READ"},
    {"repo": "acme/private-skills", "token_env": "EXAMPLE_PRIVATE_READ"}
  ]
}
```

An entry whose `repo` has no slash names an owner. `resolver_trusted: true` is required on it and needs
a configured `skill_resolver`. The resolver, and any pin, may then name any repository under that owner
and no repository under another owner; such a repository is refused before anything is fetched and the
error names the owner. Each owner entry names exactly one read credential: `token_env` (a static read
token, HTTPS only) or `github_app: true`, which uses the instance's GitHub App
(`METRONOME_GITHUB_APP_*`). With the app, every fetch mints a short-lived installation token for that
owner with `contents: read` only, limited to the one repository. An owner with no installation of the
app is refused, naming the owner, at startup hydration and at `skill add`. A fetch never uses another
owner's credential or an ambient token. `path_prefix` applies to every repository under the owner and an
optional `url` is an HTTPS base host for `token_env` entries. A `github_app` owner entry fetches from the
App's own host, derived from `METRONOME_GITHUB_API_URL` (github.com, or the GitHub Enterprise host),
so the installation token goes only to the host that minted it; `url` is refused alongside
`github_app` because that host comes from the App. Pins and their `source_url` keep the
`https://github.com/<owner>/<repo>.git` form either way, so replay is unaffected. An exact `owner/repo` entry keeps its own settings and wins over
an owner entry; `resolver_trusted` and `github_app` are refused on exact entries. Pins are unchanged:
every pin is a full commit and content digest, and the resolver cannot choose a credential, a host or a
path outside the pinned tree. `config check` validates owner entries, `resolver_trusted`, `token_env`
names and `github_app` without contacting the resolver or any host; with `github_app` it also requires
the app settings to be present in the environment.

### Skill resolver hook

```json
{"skill_resolver": {"command": ["./resolve-skill.sh"]}}
```

`skill_resolver` optionally maps a catalog name to a repository reference. When the second argument
of `skill add` is not shaped like `OWNER/REPO//PATH@REF`, the CLI runs the command with the catalog
name in `METRONOME_SKILL_QUERY`, no standard input and a 30-second timeout. It must print exactly one
`OWNER/REPO//PATH@REF` line (at most 4 KiB). The output is checked like any other input: a source
that is not in `skill_sources`, or a path outside its `path_prefix`, is refused before the server is
called, and the server checks its own allowlist again. The hook runs on the operator's machine
without Metronome, GitHub or source credentials. Only `skill add` and `dispatcher set --skill
CATALOG-NAME --config FILE` run it: claims, startup hydration,
dispatchers and runners never invoke it, and always use the stored pinned tree. `command` must be a
nonempty argument list whose first element is not blank; `config check` validates it offline.

File dispatchers and stored dispatchers accept `skill` (a registry name) and `sandboxed` (default
`false`). A skill declared `scripts: sandboxed` requires `sandboxed: true`, regardless of whether its
current content contains scripts. **`sandboxed: true` is an unverified operator statement** that the
runner is isolated; Metronome does not provision or verify a sandbox. Stored changes require a
workstream owner or instance operator; run tokens cannot change either setting. CLI examples are
`dispatcher set default build --skill review --sandboxed` and
`dispatcher set default build --skill= --sandboxed=false` to clear a binding. Dispatcher audit events
retain the resolved pin and sandbox flag; board loop status includes `skill` and `sandboxed`.
Changing skill, sandboxed or the resolved pin is an execution change: remote dispatchers with open
runs drain through a pending update, retaining the active pin until promotion. Pending records its
validated desired pin, and promotion uses it even if the registry changes. Both pins remain retained
by skill collection during the drain. Scheduling-only tuning preserves the active pin and revision.

### Bind a stored dispatcher to a skill by reference

A stored dispatcher can be bound to a skill in one step, without editing the registry first:

```sh
metronome dispatcher set default build --skill acme/skills//review@main
metronome dispatcher set default build --skill catalog-review --config instance.json
```

The server checks the reference against `skill_sources` and its `path_prefix`, resolves the ref to
its full 40-character commit and looks the `(repository, path)` up in the running registry:

- **Not registered:** it fetches and verifies the tree, stores the archive and verified tuple like
  `skill add`, then records the registry entry and the dispatcher binding in one batch. The entry is
  named after the last path component (`review` above); a different skill already holding that name is
  refused. A script-bearing tree registers `scripts: sandboxed` and binds only a `sandboxed: true`
  dispatcher. The command prints the pin: name, source, full commit, digest and scripts policy.
- **Registered at the same commit:** it only binds the dispatcher. The registry is unchanged and the
  command says so; if the dispatcher was already bound to that pin, nothing at all is written.
- **Registered at a different commit (the ref moved):** it prints the subtree diff, as `skill update`
  does, and re-pins only after you confirm at the prompt, or with `--yes`. Declining, or running
  without a terminal and without `--yes`, changes nothing. An entry declared in the instance file is
  never re-pinned this way; re-pin it with `skill update`.

A source that is not allowlisted, a path outside the prefix, a ref that cannot be found, or a skill the
dispatcher's sandbox setting cannot use is refused with a message, and neither the registry nor the
dispatcher changes. A value that is not `OWNER/REPO//PATH@REF` and is not a registered name is a
catalog name: with `--config FILE`, the CLI runs that file's `skill_resolver` and checks its output
against the file's `skill_sources` before calling the server, so nothing is fetched for a refused
source. Without `--config` it is refused.

The authority is the same as `skill add` plus `dispatcher set`: a workstream owner of that workstream
or an instance operator, checked before any Git access. Run tokens and board sessions are refused.
`POST /v1/workstreams/{name}/dispatchers/{dispatcher}` accepts `skill_ref` and `skill_commit` (the
commit the caller reviewed; required when the ref moved, and refused if the ref now resolves elsewhere),
and `POST .../skill-preview` with `{"skill_ref": ...}` reports `status` (`new`, `registered` or
`moved`), the name, the full commit and, for a moved ref, the old commit (the dispatcher's own commit
when it is already bound to that skill) and diff without changing anything. The MCP `set_dispatcher` tool accepts `skill_ref` and shows the pin, and the diff for a
moved ref, in its confirmation.

Entries registered this way live in the event log, not the instance file. Startup reconciliation keeps
them, and they appear in `skill list`. If the instance file later declares the same name, the file
takes the entry over. After that, removing the name from the file removes the entry.
A registry entry is shared by name across workstreams, but each dispatcher keeps the commit it was
bound to: editing another setting such as `--concurrency`, or passing the registered name to `--skill`,
never moves it, and another workstream re-pinning the same name leaves it alone. Re-bind the
dispatcher with `--skill OWNER/REPO//PATH@REF` to move it; when that commit differs from the one the
dispatcher holds, the preview reports `moved` with the dispatcher's own commit and diff, and the bind
needs confirmation even if the registry is already at the new commit. Because an entry registered
this way was chosen by a workstream owner rather than an operator, a dispatcher not already bound to
it cannot take it by name (`--skill NAME`, `skill: NAME`); that is refused, and the dispatcher binds by
reference so it resolves and reviews its own commit under `skill_sources`.
With `--json`, the resolver line and a moved ref's diff go to stderr and stdout carries only the JSON
result. `by_reference` registrations are forward-only; see
[operations](operations.md) before rolling back.

Selected Plan, Execute and Release claims verify the bound archive in the database before
allocating a run or token. Missing or changed bytes refuse the claim and record a deduplicated
`skill_fetch_failed`; the work remains claimable. Idle polls do not read archives. Runners download
through Metronome without source Git credentials; see [skill runners](runners.md#pinned-skill-runners).

## Check an instance before startup

Run `metronome config check FILE` to run the pre-database checks without opening a store, starting
loops, running commands, contacting providers, or changing the environment. It accepts `--db PATH`,
`--db-env NAME`, repeatable `--secret-file NAME`, `--secret-files-only` and the same `--auth-*`
overrides listed for `serve` in `metronome help`. Use the global `--as WHO` before `config check`.

| Exit | Meaning |
| --- | --- |
| `0` | Valid; prints `configuration ok`. |
| `1` | Could not open or read the target `FILE` itself. |
| `2` | Invalid command or flag syntax, including the wrong number of arguments. |
| `3` | A validation refusal, including unreadable referenced branding, WIQL, App key or secret files. Conflicting `--db` and `--db-env` exit `3` here, `2` in `serve`. |

Failures go to stderr. Decoding stops at the first issue; after a successful decode the command
reports independent errors together, with dotted field paths and zero-based list indices. The
check requires nonblank values for every referenced connector `token_envs` or `token_env` and skill source `token_env` (stricter
than `serve`), the Slack bot token when Slack is configured, declared secret mounts and explicit
`--db-env`. The Slack app token is optional. When any of the four `METRONOME_GITHUB_APP_*` trigger
settings activates the App, the check requires an App ID and exactly one valid local key source;
the installation ID is optional. The API URL is checked locally only when the App is activated.

Results reflect this invocation's environment and flags, not a target pod's. In particular, omitting
`actor` falls back to `--as`, then `METRONOME_ACTOR`, then `$USER`: a file can pass on CI with `$USER`
set and fail in a container without it. Use the pod's flags, environment (including App, Slack and
connector credentials), file mounts and `--secret-files-only` setting for a faithful pre-check:

```sh
metronome config check --db-env METRONOME_DB --secret-file METRONOME_DB --secret-files-only instance.json
```

That example assumes `METRONOME_DB_FILE` points to the mounted URL and `METRONOME_DB` is unset.
For an offline fixture, use `--as example` and dummy nonblank values for presence-only checks, for
example `EXAMPLE_BEARER=placeholder metronome --as example config check instance.json`. An activated
GitHub App still needs a valid local key and files-only mode still requires allowed delivery.

A pass says nothing about DB connection, replay or locks. It checks file member identities for
invalid, repeated or credential-bearing values, but not clashes with stored or runtime identities.
It cannot check `applyInstance` against stored state (limits, release settings, `adopt_label`
collisions), owner seeding, stored-loop clashes or target drift, or live provider checks such as
`metronome slack check`. See [Operations](operations.md#pre-checking-a-deployment).

## Serve credentials

Give `serve` a repeatable `--secret-file NAME` and set `NAME_FILE` to the mounted file's path, leaving
`NAME` unset. This works for the GitHub CLI tokens, `METRONOME_DB`, the GitHub App private key, the
board session key `METRONOME_BOARD_SESSION_KEY`, and non-reserved uppercase identifier names such as `EXAMPLE_BEARER`. Names ending in `_FILE` and reserved
process settings such as `PATH` are not valid declarations. Files are read once, without trimming;
unreadable, empty, over-1-MiB or NUL-containing files fail startup. Setting `NAME` directly, even to an
empty value, is also an error. Restart after rotation. If a directly supplied credential requires a
handoff, the file values count toward the same 64 KiB limit; a file-only start without any captured
direct values keeps the per-file limit instead.

For PostgreSQL use `--db-env METRONOME_DB --secret-file METRONOME_DB` with `METRONOME_DB_FILE` set.
For stored HTTP and Notion connectors keep the base `token_envs` or `token_env` names in configuration,
not the path variables. A generated path may not also be a connector credential name. The file-delivered
DB, App key and board session key are not sent to children, and neither `METRONOME_BOARD_SESSION_KEY`
nor `METRONOME_BOARD_SESSION_KEY_FILE` is passed to any child; a declared connector token goes only to matching connector children.

Add `--secret-files-only` to refuse nonempty direct environment values under known credential names,
the selected `--db-env` name, configured connector names or names that look secret. It accepts the
declared path variables and the native GitHub App and board session key paths, not arbitrary secret-looking `_FILE` names.
Slack's required `METRONOME_SLACK_BOT_TOKEN` and optional `METRONOME_SLACK_APP_TOKEN` are supplied directly
in the environment, not through `--secret-file`. Do not use `config.slack` with `--secret-files-only`.
The guard checks the original environment before any handoff. It does not find every credential under a
neutral name. See [Kubernetes file mode](kubernetes.md#secret-file-mode-and-upgrades)
for chart checks and image upgrades.

## File contract

- `forks`: optional map from upstream `OWNER/NAME` to a distinct fork `OWNER/NAME`, for example
  `{"acme/app":"example/app"}`. At most 50 mappings are allowed; names are validated and lowercased,
  identity mappings and duplicate upstream names ignoring case are refused. Both repositories must be
  complete `OWNER/NAME` names. The first execute claim or PR adoption pins the push repository for that slice,
  including upstream when no fork is configured. Changing or removing the map does not redirect existing
  claims or rework. Historical claim and adoption events without a push target mean upstream on replay.
  Scheduled and standalone GitHub pollers read the map from `/v1/board`; its optional `forks` key is omitted
  when there are no mappings.
  Fork contributors without upstream write access should configure workstream `review.trust` with an array
  of explicit trusted reviewer logins, for example `"review":{"trust":["pat","sam"]}` (the `logins` trust mode),
  instead of requiring collaborator permission reads. The fork map grants no GitHub permissions and does not
  enable issue comment claims.
- `version`: required, currently `1`. Version 1 evolves by adding optional fields with defaults that preserve
  existing meaning; incompatible changes require a new version. Unknown fields and trailing JSON values are refused.
- `teams`: requires `team_notify`; optional when `team_notify.route_command` is set. Team names are unique and use
  the workstream-name format. A repo team has a nonempty list of `repos` in `OWNER/NAME` format (lowercased on load)
  and required `channel`, `mention` and RFC 3339 `since` values. Each repo can appear only once and
  there are at most 1000 repos across all teams. `channel` and `mention` must each be 1–256 UTF-8
  bytes without control characters or surrounding whitespace. Only PRs first recorded at or after
  their team's `since` are eligible. A team may override `stages`. A stage-only team has exactly `name`
  and `stages`; it requires `route_command` and does not supply a repo mapping, destinations, or cutoff.
- `team_notify`: optional instance-wide [team notice command](team-notify.md) with a positive duration
  `every`, nonempty `command` argv, optional `actor` (defaults to the instance actor), and optional
  `batch` from 1 to 100 (default 50). Optional `workstreams` is a nonempty list of unique names in
  workstream-name format. Names need not be declared in the file. When omitted, all workstreams are
  eligible; when set, scope follows the workstream recorded at PR registration or adoption.
  Requires at least one file team or a nonempty `route_command`
  argv, not `github_poll`. A nonzero RFC 3339 `route_since` is required with `route_command` and
  refused without it. Command routes override the file and use the later of `route_since` and their
  own optional `since`. Lookups page through up to 200 repos per round; failure stops the round
  without falling back to the file or moving the cursors. Optional `route_paths` (default false)
  requires `route_command` when true, permits multiple teams per PR based on changed paths, and
  opts into staged mode. Router input always includes `base_ref`, `workstream`, `item`, `ref`,
  `owner`, and `source_owner`; defaulted owners have empty `source_owner`, and unlinked PRs have
  empty `ref`, `owner`, and `source_owner`. An explicit `unroutable: {"reason":"No owning team"}`
  PR entry suppresses repo and file fallback; omission preserves fallback. `routes` stays required,
  even when empty. Reasons require 1–256 UTF-8 bytes without padding, controls, Unicode line
  separators or run tokens. They are stored verbatim in `pr_routed` and `/v1/events`, and shown
  on board/health surfaces including anonymous reads: never include secrets, paths or private
  destinations. The 20-entry preview identifies the last successfully routed head/base pair;
  failed reroutes retain it until a valid replacement or observed close/merge. Page overflow via
  `metronome board --all-unroutable`, `GET /v1/team-notify/unroutable`, or web **Show more**.
  See [path routing](team-notify.md#route-by-changed-paths). Optional `stages`
  is a nonempty ordered, duplicate-free subset of `ready`, `checks_green`, `in_review`, `review_ready`, `approved`,
  `merge_ready`, then `merged` and/or `closed`. It defaults to `["ready"]`. `per_head` is a boolean
  (default false) for repeated `checks_green`, `in_review` and `review_ready` notices on new heads.
  `in_review` requires recorded poller admission after the ready-for-review hold and live green required
  checks, not required AI reviewers. Unlike `ready`, it waits for that admission; unlike `review_ready`,
  it does not require AI review readiness. The built-in poller supplies `review_hold_gen` after settled
  activity; the API forwards this caller-supplied generation fence rather than independently checking
  hold completion. A fenced `pr_ready_for_review` records optional `after_hold: true`; its event time
  (`InReviewAt`) is the stage's reach time. Unfenced operator `ready-for-review`, synthetic merge catch-up,
  unheld `rework-fixed`, direct pushes already in review and pre-upgrade events without the marker do not
  qualify. Same-head approval, rework (even immediately after admission in the same poll) and red-then-green
  reruns preserve admission, subject to live open, non-draft, matching-head checks. A cached `RequiredChecks`
  read per snapshot, refreshed on confirmation and shared across path-routed teams, permits optional failures
  when required checks pass; failed or unavailable reads fall back to the full rollup. `review_ready` keeps
  its requirement for a green full rollup, and `review.ready_requires` is unchanged. New heads repeat only after
  passing the hold again, through runner rework submission or approval withdrawal; higher-stage receipts
  still block lower stages across heads. Closed current PRs remain watched for eligible reopen/per-head
  notices. `pr_stage_notices_recorded` receipts for this stage are forward-only for older binaries;
  replay of unmarked historical admission events does not trigger retrospective notices.
  See [team notice stages](team-notify.md) for delivery, thread and replay rules.
  Nonzero RFC 3339 `stages_since` skips stages reached before the cutoff, falling back
  to first recording if the reach time is unknown (always the case for `ready`). Any stage setting
  opts into staged mode. Optional integer `report_version` is `1` (default, array of ID strings) or
  `2` (also opts into staged mode, array of receipt objects with optional thread handles).
  With `route_paths` and `report_version: 2`, thread handles are tracked independently per PR and team.
  Without any staged setting, delivery keeps legacy behavior. See [team notices](team-notify.md#stages).
- `actor`: defaults to the CLI's global `--as`, `METRONOME_ACTOR` or `$USER`. Each loop can override it.
  The resolved instance actor applies the file's workstream settings at startup. That does not make it
  an owner or operator for later changes.
- `workstream_creation`: `anyone` (default) or `operators`; unknown values fail config check and serve.
  `operators` explicitly restricts `POST /v1/workstreams` and CLI creation to instance operators, including
  with auth off. Startup file declarations remain allowed. Auth-off actor headers are self-asserted, so
  this policy is not a security control there. The default changes no existing command's permissions.
- `operators`: optional list of distinct, nonempty, case-sensitive actor identities with no surrounding
  spaces. The file grants operator access, not the database. Operators can manage workstream owners,
  settings and stored loops in any workstream, including recovery when no owner remains, and change any
  open item's owner with `metronome owner ITEM WHO`. The instance `actor` is not an operator unless listed.
  Changing a workstream's settings at runtime (`metronome workstream set` or
  `POST /v1/workstreams/{name}/...`) requires one of its owners or an operator, never a run token. With
  sign-in off and no operators, a workstream without owners, such as `default` unless `owners` seeds it,
  refuses these changes from everyone; add an `operators` entry to allow them. Intake
  applies source owner changes only for the resolved instance actor, configured intake loop actors,
  registered intake command actors and operators. With authentication off, actors are self-asserted;
  use [OIDC](authentication.md) to verify their identities.
- `commands`: optional registry of executable argument arrays. Each entry has a unique `name`, `kind`
  (`intake`, `dispatch` or `publish`), and `command` (argv). Optional `actor` defaults to the instance actor;
  `github_owner` and `github_permissions` apply only to intake and publish, and behave for a stored
  publisher as they do for a `publish` entry in the file, including `github_owner: repo`; a stored publisher
  cannot choose another owner. In GitHub App discovery mode, a stored
  registered intake command needs an explicit or inferred owner to receive a token. Limit mode uses the
  configured installation even when no owner is named. A `publish` command is what a
  [stored publisher](intake.md#stored-publishers) names; a stored publisher can name nothing else.
  Optional `params` entries have a lowercase `name`, a Go regex
  `pattern` matched against the entire value, and `required` (default false). Values must be UTF-8,
  at most 256 bytes, without controls or credentials. Pass them as `METRONOME_PARAM_<UPPERCASE_NAME>`,
  replacing the inherited parameter namespace; never substitute them into argv. Treat values as data
  in your command and don't put secrets in them: they are persisted with the stored definition.
  Optional `cancel` (dispatch only) is an argv that cancels one remote task. It is rejected for intake
  commands and when it is empty or its executable is empty. Loop health and loop logs redact its
  arguments like `command`. When a remote stored dispatcher using this command stages a pending update,
  `serve` runs `cancel` once for each held run whose task reference is known, with the definition being
  replaced: see [cancelling held tasks](runners.md#cancel-held-tasks-during-a-pending-update) for the
  execution and environment contract. Without `cancel`, pending updates only drain.
- `connectors`: optional operator-bound profiles for built-in source adapters (see below). Their names
  share the `commands` namespace. They cannot be used as dispatchers.
- `branding`: optional board `name`, `logo`, `logo_dark`, `favicon`, `theme` and `show_metronome_mark`
  (defaults to true). Omitted assets use the built-in appearance; `logo_dark` requires `logo`. Relative
  paths resolve against the instance file's directory. Files are read and validated once before
  startup; invalid files prevent the instance from starting. See [theming](theming.md).
- `auth`: optional OIDC authentication. Set `issuer` (HTTPS, or loopback HTTP), `audience`, and `actor_claim`.
  Optional fields are `actor_domain`, `client_id` (required for CLI and device board sign-in), `cli_token` (`access_token`
  by default, or `id_token`), `scopes` (defaults to `["openid", "profile", "email", "offline_access"]`),
  and `anonymous_reads` (defaults to false). The corresponding `--auth-*` serve flags override file
  fields; `--auth-scopes` accepts comma-separated values.
  Instance-file-only `cli_sign_in` accepts `device` or `code`; `cli_code_client_id` selects a
  separate public code client. Either setting requires `client_id` for device fallback.
  Client-ID-only configs select device; a code client without an explicit flow selects code;
  explicit code without a separate client reuses `client_id`. Explicit device with a code client
  is invalid. Code flow requires `openid` in effective scopes. The code client must contain no
  spaces or controls and must differ from `board_client_id` (it may equal `client_id` or `audience`).
  Use a public standard-flow client with PKCE S256 required and loopback redirects on any port;
  enable the device authorization grant on `client_id` for fallback and `--no-browser`.
  `idp_hint` and `idp_hint_param` are also instance-file only. Hints cannot be blank or contain
  controls; parameter names must be non-reserved query names and require a hint. Reserved names
  include OAuth/OIDC controls such as `request`, `request_uri`, `id_token_hint`, `login_hint` and `claims`.
  Keycloak issuer paths ending `/realms/<realm>` default to `kc_idp_hint`; other issuers require an explicit name
  such as `domain_hint`. Both CLI code flow and board redirects forward the hint when set.
  `/v1/auth/config` exposes CLI flow, effective code client and resolved hints, but no board client.
  Cached login refresh uses either configured CLI client regardless of the fresh-login flow.
  Invalid server hint settings permit device-page launch on fallback; unsafe authorization URLs do not.
  See [CLI sign-in](authentication.md) for fallback triggers, launch boundaries and client setup.
  `board_sign_in` accepts exactly `anyone` (default) or `roles`; any nonempty value requires
  `board_origin`. Unknown, padded or differently cased values fail validation. Open admission widens board
  reads to verified people in `actor_domain`; `roles` admits only operators/current active-workstream owners.
  Combine `roles` with `workstream_creation: operators` for restricted admission and creation. This
  instance-file policy differs from `/v1/auth/config`’s `board_sign_in: device|redirect` flow selector.
  `board_origin` enables board sign-in and
  requires `client_id` unless `board_client_id` is set. It must be the exact external HTTPS origin (HTTP only on loopback), with a
  lowercase host and no path, even `/`, query, fragment or user info. Omit default ports (HTTPS 443,
  HTTP 80); other ports must be decimal from 1 to 65535 with no leading zeros. Omit an empty port's
  trailing colon. `board_sign_in_timeout` limits pending device sign-in from registration; it defaults
  to `15m` and accepts whole-second durations from `1m` through `1h`. `trusted_proxies` is an optional
  list of CIDR networks used only for client bucket selection on board sign-in. It defaults to no trusted
  peers. Use network addresses without host bits, no duplicates and no IPv4-mapped IPv6 prefixes. A
  supplied timeout or non-empty proxy list requires `board_origin`. All three settings are instance-file
  only, with no serve flags. `board_client_id` (instance-file only) switches board
  sign-in to a same-tab authorization code flow with PKCE for that public client. It requires
  `board_origin` and `openid` in the effective `scopes`, must differ from `audience` and from a non-empty
  `client_id`, and lets `board_origin` work without `client_id`. It also makes API bearers whose `aud`
  names the board client invalid. `board_auto_sign_in` (instance-file only, default `false`) requires
  `board_client_id` and makes the board try one silent `prompt=none` sign-in when a tab opens it signed
  out; each tab stops trying after one attempt, a sign-out, an expiry or a revocation. Board Sign out
  leaves the issuer session alive, so a new tab can sign in again silently: do not enable it on shared
  devices. With `cli_token: id_token`, board sessions end when the ID token does. Redirect flows live
  in one replica's memory, and so do sessions unless `board_durable_sessions` is on. A forwarding standby
  (Kubernetes `standby.replicas: 2`) forwards `/v1/session/start` and the callback to the writer, so a
  browser reaches the same process. To roll back, remove `board_auto_sign_in` and `board_client_id`
  (keeping `client_id`), or also remove `board_origin` if there is no `client_id`. See
  [redirect sign-in](authentication.md#redirect-sign-in). Forward `Cookie`, `Origin`, `X-Metronome-Board` and `Authorization` on `/v1/` unchanged.
  Proxy identity headers are not credentials. Without `board_durable_sessions`, board sessions live in the
  memory of the pod that signed the user in, so a pod restart or a standby takeover signs board users out
  and they must sign in again. `board_durable_sessions` (instance-file only,
  default `false`) requires `board_origin` and keeps board sessions, encrypted, in the event store's
  database so they survive restarts and PostgreSQL standby takeovers; it requires a 32-byte base64 key in
  `METRONOME_BOARD_SESSION_KEY`, `METRONOME_BOARD_SESSION_KEY_FILE` or
  `--secret-file METRONOME_BOARD_SESSION_KEY`. `board_session_max_lifetime` (instance-file only, default
  `24h`) bounds each durable session from sign-in (a session with a refresh token ends at exactly that bound, so set it to at least the provider's SSO session length), accepts whole-second durations from `1m` through
  `720h`, and requires `board_durable_sessions: true`. See
  [durable sessions](authentication.md#durable-sessions). `require_email_verified` (default `false`, instance-file only) rejects tokens
  that do not contain the literal boolean `email_verified: true`. See [authentication](authentication.md#board-sign-in).
- `board_url`: optional external URL to the board, including its path. Use HTTPS (HTTP only on loopback),
  with no query, fragment or user info. This is distinct from `auth.board_origin`, which enables sessions.
  Paired Azure publishers receive it as `METRONOME_BOARD_URL` for child board links.
- `slack`: optional settings for [Slack proposal delivery](slack.md). Set `email_domains` to a
  nonempty list of unique bare lowercase domains. If `auth.actor_domain` is set, the list must contain only
  that domain, compared case-insensitively. `every` is a positive duration (default `1m`) between passes.
  The block requires `board_url`, effective OIDC auth with `actor_claim: "email"`,
  and `require_email_verified: true`. An auth-disabling override rejects the config. No token belongs in
  this block; `serve` requires `METRONOME_SLACK_BOT_TOKEN` when Slack is configured. The optional
  `METRONOME_SLACK_APP_TOKEN` enables Socket Mode and buttons on eligible new DMs after the first `hello`.
- `workstream_defaults`: optional object with `review`, `merge`, `release`, `plan_gate` and `limits`, using
  the same fields and validation as workstream entries. Unknown fields are refused, including inside
  `review` and other nested settings. Workstream-only fields such as `name`, `owners`, `members`, `collaborators`, `run_as`,
  `adopt_label`, `owner_on_claim`, `repos` and `groups` are not allowed. Each field resolves from the workstream's own
  value, then the instance default, then the built-in value. This applies to file-declared and runtime-created
  workstreams, including `default`. The service loads canonical values (for example, it lowercases,
  sorts and deduplicates bot logins and strips their `[bot]` suffix). For example:

  ```json
  {"version": 1, "workstream_defaults": {"review": {"trusted_bots": ["example-bot"]}}}
  ```

- `workstreams`: defaults to an empty array. Each `name` is unique and follows the workstream naming rule
  (1–64 lowercase letters, digits, dots, underscores or hyphens, starting with a letter or digit).
- `collaborators`: optional initial identities, applied once like owners. An explicit `[]` records the
  empty seed; omitted or null leaves seeding available. Seeds merge with runtime records. Changing the
  seed or restarting never restores removed entries or reapplies it. Invalid, duplicate, secret-bearing,
  configured service-actor and any file `run_as` identities fail validation before the database opens.
  Runtime adds also refuse current service-actor and any workstream `run_as` collisions. Active lists
  dynamically filter recorded identities against current validation, redaction safety and collisions;
  inactive records remain stored and become active again when a collision clears. Owners and operators
  can remove a collided record. Use `metronome workstream collaborators list|add|remove NAME [ACTOR]`
  or `workstream show NAME [--json]`. The API returns active collaborators on `/v1/workstreams`, `/v1/board`
  and `GET /v1/workstreams/{name}/collaborators`, with owners' read visibility. POST `/collaborators/add`
  and `/collaborators/remove` under that workstream path accept `{"actor":"sam"}`; only owners and
  operators may write, never run tokens. Active collaborators can contribute and qualify as drivers in sign-in mode;
  see the [permission matrix](authentication.md#permission-matrix).
- `owners`: optional initial actors for a workstream, including `default`. Applied once, even if the
  list is empty; a later restart does not undo owner changes. A workstream creator becomes an owner.
- `members`: optional per-workstream list of identities, for example `["pat@example.com"]`. Entries
  must be unique, nonempty, valid UTF-8 of at most 200 bytes, without surrounding whitespace or
  control characters. Credentials, including run tokens, GitHub tokens and configured connector
  secrets, are not identities and are rejected. Startup checks file members against the effective
  connector secrets (including secret files) before opening the store. Runtime adds and removes
  use the same check.
  The visible list is the union of this file and persistent runtime entries. Owners and operators
  can use `metronome workstream members list|add|remove NAME [ACTOR]`. Adding a file entry at runtime
  gives it both sources; runtime removal clears only the runtime entry and reports if the file
  still keeps it. To remove a file-only entry, edit the instance file and restart. A collision with
  an instance, intake, connector, registered-command or file-dispatcher actor, or any workstream's
  `run_as`, blocks runtime adds. Existing entries with those collisions stay listed as inactive
  until the collision clears; they do not prevent startup. `metronome workstream show NAME [--json]`
  and the board show the union and mark inactive entries. With `anonymous_reads`, this list is
  visible on the board and workstream reads. File `workstreams[].members`, runtime-added RuntimeMembers and `/members` routes
  grant no permissions or driver eligibility. `config check` warns on non-empty file members and exits 0.
  Migrate eligible people to collaborators; replay and member CRUD remain supported.
- `limits`: optional nonnegative integers, including zero. The built-in defaults are Ready 10, Plan 3,
  Execute 5, Review 8 and Release 2. Omitted limits leave existing overrides alone.
- `adopt_label`: omitted leaves the label alone; an empty string clears it. Nonempty labels must be unique,
  ignoring case and surrounding whitespace, at most 50 characters, with no comma.
- `run_as`: opaque team-owned identity for new claims. Omit it to leave the setting alone; `""` clears
  it. Workstreams can share an identity. Use at most 256 UTF-8 bytes, without control characters or
  surrounding whitespace. When representing a signed-in identity, `run_as` must exactly match the
  lowercased sign-in after optional `actor_domain` stripping. It is not normalized automatically.
  See [the remote runner contract](runners.md#run-on-a-remote-execution-platform).
- `owner_on_claim`: `keep` (default) or `driver`. Omit it to keep the stored setting; specify `keep` to turn
  off a stored `driver`. Set it at runtime with `metronome workstream set NAME --owner-on-claim driver|keep`
  or `POST /v1/workstreams/{name}/owner-on-claim` with `{"owner_on_claim":"driver"}`. It is workstream-only,
  so `--inherit` does not apply. `workstream list --json`, `/v1/workstreams` and `/v1/board` show the effective
  value. Only a workstream owner or an operator can set it at runtime, never a run token. In addition
  to eligible owners and operators, active collaborators of the item's workstream can become the driver on
  `plan start` or an unassigned planning claim with their own verified sign-in. Header-only callers
  with auth off, run tokens and recorded assignments do not qualify through collaborator status. See
  [who can become the driver](authentication.md#ownership-on-claim).
- `repos`: optional list of planning repositories (`OWNER/NAME`, case-insensitive, at most 50).
  Omit to leave unchanged; an empty array clears the restriction.
- `groups`: optional list of group names a workstream belongs to (many-to-many; each name follows
  the workstream naming rule, lowercased, deduplicated, sorted, at most 50). Omit to leave unchanged;
  an empty array clears groups. Set at runtime with `metronome workstream set NAME --groups g1,g2`
  (or `--groups ""` to clear) or `POST /v1/workstreams/{name}/groups` with `{"groups":["pat","platform"]}`.
  Filter with `workstream list --group NAME`, `board --group NAME`, `GET /v1/workstreams?group=NAME`,
  `GET /v1/board?group=NAME`, or `/?group=NAME` on the web board. Only a workstream owner or an operator
  can change groups at runtime, never a run token. Workstream groups are returned on `/v1/workstreams`
  and `/v1/board`, so when `anonymous_reads` is enabled, group names and memberships are visible to
  unauthenticated readers alongside workstream names.
- `review`: optional partial settings for reviews and rework. `changes_requested` defaults to true, `fix_command`
  to `/metronome fix` (empty disables), `quiet_period` to `10m` (`0` disables automatic triage; whole seconds up to seven
  days). `trust` accepts `auto`, `all`, `write`, `approvers` or an array of logins. `auto` counts people on
  private/internal repositories and writers on public repositories. `trusted_bots` is an array of logins,
  empty by default; bots can quote someone else's text, so they require explicit trust on any repository.
  The same trust rule decides which review threads and `/metronome fix` commands count and what gates merge: trusted
  feedback counts whenever it was posted, a fix command counts once by its comment ID, and an approved slice with
  unresolved trusted threads or an unhandled fix command is triaged instead of merged
  (see [review comments](runners.md#what-counts-as-trusted-feedback-and-when-it-is-picked-up)).
  `required_ai_reviewers` lists GitHub logins expected to review the current head. Like `trusted_bots`, it
  trims whitespace, lowercases logins, and strips `[bot]`. It grants no rework trust: add a login to
  `trusted_bots` for that. Reviews from either list do not approve a slice unless the identity also qualifies as a
  `merge.approvers` delegate on a plan-confirmed `merge.auto_tiers` tier. The empty default turns the
  human-review readiness signal off. See [human review readiness](runners.md#human-review-readiness).
  `ai_reviewer_aliases` (off by default) maps a `required_ai_reviewers` login to other logins that count as that
  reviewer, such as `{"acme-reviewer": ["reviewer-bot"]}`. Logins are normalised like `required_ai_reviewers`; empty
  logins, an alias equal to its key, an alias under two keys and an alias that is itself a key are rejected. A key not in
  the effective `required_ai_reviewers` has no effect, and a listed alias counts only as itself. An alias's reviews,
  threads and approval summaries count as its reviewer's, including at merge time, and an alias approves only as a
  `merge.approvers` delegate, like a listed login. When set, a manual merge ask for an auto-tier, plan-confirmed slice
  ends with "Not held for auto-merge: REASON." describing the state when the ask was raised. Changing aliases closes
  open review asks. Set it with `workstream set NAME --ai-reviewer-aliases "acme-reviewer=reviewer-bot,other;b=c"`
  (empty clears) or `--inherit review.ai_reviewer_aliases`.
  `approval_checks` (empty by default) names status contexts and check runs that are approval gates rather than
  CI. For example, a repository whose ruleset requires the commit statuses `Approval count` and `Required review`,
  which stay pending until a person approves the PR, sets `"approval_checks": ["Approval count", "Required review"]`.
  Names match a status context or check-run name exactly, including case. The poller leaves listed checks out when
  it decides whether the head's checks are green, so the slice records green checks and moves to review once the
  other checks pass, or at once when the head reports only listed checks. A failing check that is not listed still makes the head red. Merge decisions still count the
  listed checks: the merge ask, auto-merge and `merge_pr` wait while one is not green, and the merge ask names them
  in its reason. Each name must be non-empty, at most 255 bytes, without surrounding whitespace or control
  characters, and listed once, with at most 20 names. Set it with
  `workstream set NAME --approval-checks "Approval count,Required review"` (names cannot contain commas there;
  `""` clears) or restore inheritance with `workstream set NAME --inherit review.approval_checks`. `workstream list`
  shows it as `approval-checks:Approval count/Required review`, and the web board shows it on the workstream's
  overview card and header. See [approval-gate checks](review.md#approval-gate-checks).
  `approval_covers_bot_summaries` (default `false`) stops an approving summary from starting rework. When it is
  `true` and no latest review at the current head requests changes, the newest approval at that head by a
  `required_ai_reviewers` login or by an approver Metronome records sets a cover time. A trusted bot's or required
  AI reviewer's conversation comment posted at or before that time, and the approval body of either kind of login,
  no longer count toward the quiet period or post-approval triage. Comment and review logins are not paired, so an
  earlier summary from any trusted bot is covered too. Fix commands, review threads, change requests and comments
  after the cover time still start rework. Set it with `workstream set NAME --approval-covers-bot-summaries on|off`
  or restore inheritance with `workstream set NAME --inherit review.approval_covers_bot_summaries`.
  `ready_requires` governs non-terminal [team notices](team-notify.md) for this workstream. `checks`
  (default) adds no activity requirement; `complete_activity` requires a complete read of current-head
  review activity; `no_open_threads` also requires no trusted unanswered threads or applicable pending
  replies under the review admission rules. The setting applies in both delivery modes and never holds
  terminal notices. Set it with `workstream set NAME --ready-requires VALUE` or restore inheritance with
  `workstream set NAME --inherit review.ready_requires`.
  `promote_drafts` lets the GitHub poller mark a slice's draft PR ready for review. `off` (default) never
  moves a draft into review; `checks_green` marks the slice's recorded, open draft PR ready once checks are
  green at the recorded head, the slice is `pr_open` with no run in flight and no review, merge or auto-merge
  hold, ask or veto, and the PR's timeline has no convert-to-draft event. A PR a person moved back to draft is
  never promoted again. A failed attempt is a poll note, retried on a later round. Promotion uses the existing
  GitHub identity and needs pull-request write. See [draft promotion](runners.md#draft-promotion). Set it with
  `workstream set NAME --promote-drafts VALUE` or restore inheritance with
  `workstream set NAME --inherit review.promote_drafts`.
  `hold_ask_after` is the legacy delayed reply-ask duration (`"30m"` by default; whole seconds up to
  seven days). Held-thread triage below supersedes that poller path. A per-workstream `"0"`
  explicitly disables it even when `workstream_defaults` enables it. Use `workstream set NAME
  --hold-ask-after 0` to disable it or `workstream set NAME --inherit review.hold_ask_after` to restore
  inheritance. Disabling closes any open reply asks; it does not change review admission or open asks
  for triage or fallback approvers. See [review comments](runners.md#review-comments).
  `fallback_approvers` lists Metronome identities for review-ready notices on items with no owner. It
  defaults to empty, preserves case and suffixes, rejects surrounding whitespace, and sorts and deduplicates
  exact identities. Each fallback approver gets a separate ask when an ownerless item's PR is ready for human review.
  `reply_footer` lets a project identify automated replies when the poller uses a person's GitHub token.
  `pr_footer` is optional PR attribution with the same validation. `run --open-pr` reads it at PR opening
  time and appends it verbatim; the reply footer is captured on submission instead. Both are supplied by
  the operator, default to empty, and can be cleared with `""`.
  Use valid UTF-8 up to 1000 bytes, no surrounding whitespace,
  no controls except newline, no Unicode format characters, and no HTML comment delimiters (`<!--`, `-->`).
  Lines starting with three backticks or three tildes after up to three spaces are also refused to keep
  the reply marker hidden.
  The quiet period also governs held `pr_open` and post-approval triage. Existing `quiet_period: 0`
  workstreams now receive one durable owner `decide` ask for eligible feedback. Routing falls back from
  item owner to `fallback_approvers`, workstream owners, instance operators and finally poller actor
  (with a warning note). This supersedes `hold_ask_after` reply asks for the same episode. Inline-thread
  asks require a GitHub reply/resolution or fix command; conversation/review-only asks can be answered
  in Metronome or Slack, recording their IDs handled and clearing the tracked ask. Complete observations refresh thread membership and
  comment IDs on the same ask, so a conversation-only remainder can be answered once threads clear.
  Cleared blockers or changed PR/head/status auto-close asks without marking comment IDs handled.
  Triage briefs use `review_trigger: triage` and `rework_reason: review_triage`: a reasoned reply or a fix
  is sufficient. Standing approval and Release capacity survive clean unchanged-head reply-only work;
  pushes, failed checks, parking or unaddressed replies withdraw approval. Routine `APPROVED` review
  bodies without the fix command do not trigger triage. Pending feedback blocks `update_behind: approved`
  and merge readiness during the quiet period and owner-ask/rework episode. Automatic merge repeats
  this guard when verifying approvals, before the initial hold and before and after recording an attempt,
  including feedback on sibling slices. Complete current-head
  comment and thread pages can establish definite trusted feedback and close stale merge asks even
  when reviews alone are incomplete; partial evidence cannot start triage or restore readiness.
  Incomplete evidence fails closed. The feedback boundary survives head updates and standing restores
  so earlier and in-flight
  comments are retained; other rework boundaries reset it. Unanswered inline threads remain eligible
  even when they predate approval or an earlier rework. New change requests or uncarried commands
  withdraw standing approval and proceed into normal review/rework. Standing restoration also requires
  a satisfied GitHub review decision: `REVIEW_REQUIRED` withdraws approval, unknown or inconsistent
  evidence holds admission, and an empty decision remains compatible with PRs without review requirements.
  Omitted fields leave existing settings unmanaged. See [review comments](runners.md#review-comments).
- `merge`: optional partial settings for PR merge readiness. `on_conflict` is `rework` (default) or `ignore`;
  `on_behind` is `update` (default), `rework` or `ignore`; `on_red_after_approval` is `rerun_then_rework`
  (default) or `rework`. `update_behind` is `approved` (default, wait for approval before updating) or `always`
  (can update before approval). With `on_behind: update` and `update_behind: approved`, a mergeable BEHIND PR
  can be ready for human review but not for merge. Omitted fields leave existing settings unmanaged. A permission
  403 queues rework at most once per observed base head, and a timeout respects that cap.
  `land_older_first` is a boolean (default `false`). When enabled, `conflicts_with_base` rework runs first
  within that workstream, oldest by first PR observation, then by PR number. `hold_timeout` is a Go duration
  string (default `4h0m0s`), from `1s` through `168h` in whole seconds, stored in canonical form.
  Within the same workstream and repo, newer PRs wait when their changed paths overlap an older GitHub
  `DIRTY`/conflicting PR or one in tracker `conflicts_with_base` rework. The poller checks both heads
  before and after reading their files, including both names of renames. Missing sources or incomplete
  evidence create visible timed holds, including uncertain older PR observations. The timeout starts with
  the first hold and survives same-PR head updates and blocker changes. Age is Metronome's first sighting
  (including adoption); replacement PR identities restart age and the clock.
  Timeout re-grants a head-pinned bypass after updates; `metronome merge-hold release SLICE_ID` bypasses
  the current head, preserving the deadline for later heads. Path-only failures do not defeat a bypass;
  failed validation of the target head still blocks readiness.
  A workstream owner or operator can also release through `POST /v1/slices/{id}/merge-hold/release`, never
  with a run token. The poller lifts holds on a confirmed merge, closure, conflict resolution or path
  disjointness, or when the setting turns off; observed Dropped or Done blockers are terminal defensively.
  Holds close open merge asks. If a hold cannot be recorded, the poller sends a fallback withdrawal;
  if neither write succeeds, tracker state remains unchanged. The board API, CLI and UI show the blocker
  and polling health counts active holds.
  Both keys inherit independently from `workstream_defaults.merge` or the built-ins. Set either key to pin
  it (including explicit `false`), or use `workstream set NAME --inherit merge.land_older_first,merge.hold_timeout`
  to clear both pins.
  `land_before_dependents` is a boolean (default `false`). Normally no slice gets a merge ask or an
  auto-merge hold until every slice of its item is approved, merged or dropped, so a slice whose sibling
  has `after` on it waits forever: the sibling cannot start until the slice merges. When enabled, an
  unapproved sibling whose unmerged `waits_on` chain leads back to the slice no longer counts against the
  slice's readiness or auto-merge eligibility, so each slice gets its ask or hold in dependency order.
  Other unapproved siblings still block. Items that need a Release slot keep waiting for every slice.
  Whatever the setting, closing a merge ask for this reason records `waiting on a sibling that depends on
  this slice`, and the board names the waiting siblings on the approved slice. It inherits like the other
  keys; clear a pin with `--inherit merge.land_before_dependents`. The key is omitted from settings JSON
  and recorded policy while it is `false`.
  `classic_protection` is `refuse` (default) or `evaluate`; any other value fails with
  `invalid classic_protection`. It decides what the manual `merge_pr` tool and automatic merges do when the
  base branch has classic branch protection (`protection.enabled` on `repos/R/branches/B`). With `refuse`,
  they refuse with `classic branch protection is enabled; use GitHub` and never read the protection rules.
  With `evaluate`, they read `repos/R/branches/B/protection` and merge only when Metronome can prove every
  rule: required approvals (the larger of the rulesets' and the classic count), required status checks and
  their app sources, stale-review dismissal and conversation resolution (only current-head approvals count
  and unresolved threads refuse anyway), `strict` (GitHub must report `CLEAN`, so a head behind its base is
  refused) and linear history (merge commits are skipped; squash, then rebase). Code owner reviews, last
  push approval, signed commits, a locked branch, push restrictions and any field Metronome does not
  recognise refuse with a message naming the rule. Ruleset checks are unchanged. Reading the protection
  needs repository admin access (the Administration read permission for a GitHub App) for each merging
  identity: the person's cached `gh` login for `merge_pr`, and the poller's integration identity for
  automatic merges. Without it GitHub answers 403 and the merge is refused as if the setting were `refuse`.
  It inherits like the other keys; clear a pin with `--inherit merge.classic_protection`. `refuse` is stored
  as an empty value, so the key is omitted from resolved settings JSON, events and recorded policy while it
  is `refuse`; a pinned `refuse` appears as `"classic_protection": ""` in a workstream's own settings and in
  canonical `workstream_defaults`. For example, `"merge": {"classic_protection": "evaluate"}` or
  `metronome workstream set NAME --classic-protection evaluate`.
  `auto_tiers` is a sorted unique list of integer tiers 0..3, default `[]`; tier 3 requires explicit opt-in too.
  `approvers` is a list of GitHub logins, default `[]`, trimmed, lowercased, stripped of terminal `[bot]`,
  sorted and deduplicated. Validation is offline syntax-only using the same login syntax as review
  settings: after bot-suffix removal, 1–39 characters consisting of ASCII letters, digits and single
  hyphens between alphanumeric groups (no leading, trailing or consecutive hyphens). There is no GitHub account-existence
  lookup. A syntactically valid misspelling simply never matches.
  `auto_merge_delay` is a positive whole-second Go duration from `1s` through `168h`, default `10m0s`,
  stored canonically. It is separate from the conflict `hold_timeout` above.
  All three keys inherit independently from `workstream_defaults.merge`. Explicit `[]` pins empty lists;
  omitted keys inherit. Use `--inherit merge.auto_tiers,merge.approvers,merge.auto_merge_delay` to clear pins.
  Only workstream owners and instance operators may change them; run tokens are refused.
  For example, `metronome workstream set team --auto-tiers 0,1 --merge-approvers 'example[bot]'
  --auto-merge-delay 10m` corresponds to `POST /v1/workstreams/team/merge` with
  `{"auto_tiers":[0,1],"approvers":["example[bot]"],"auto_merge_delay":"10m"}`.
  Empty CLI list arguments (`--auto-tiers '' --merge-approvers ''`) pin empty lists.

  Delegation requires a plan-confirmed tier: both human plan approval and `plan_gate` automatic approval
  count, send-back clears confirmation, and adopted PRs remain unconfirmed and manual. Thus a plan gate
  with `human_from_tier: 2` composes with `auto_tiers: [0,1]`. Configured approvers may overlap trusted bots
  and required AI reviewers; they override `CanApprove` only for approval eligibility on these tiers.
  Rework trust and required-review gating remain intact: before recording delegate approval or raising
  a merge ask, the poller requires complete current-head required AI reviews and no unresolved threads
  opened by those reviewers. Missing, stale or unread evidence cannot satisfy that gate.
  Slice named approvers still restrict eligibility.
  Human evidence requires a GitHub User with verified repository write, maintain or admin access;
  delegate evidence requires an eligible configured identity. Other accepted approvals are unverified.
  On non-auto or unconfirmed tiers a listed User must pass `CanApprove` and the write permission check;
  listed bots or unverified listed Users cannot delegate there.

  With empty `merge.approvers`, `merge.auto_tiers` still requires a write-access human approval and only
  skips the manual merge click after the veto hold. Unset settings preserve current manual
  `AskMerge` behavior on all tiers, including tier 0, distinct from SPEC §6's tier-0 design.
  Approval lookup outages are retryable and record no events at hold start or veto override.
  A missing approval verifier also returns a retryable error: existing holds, vetoes and kept human
  approvals remain unchanged until verification is available.
  A recorded repository rename preserves hold deadlines, approval evidence, vetoes and manual-head
  pins. Old-name and alternate-case poll facts use the canonical repository for verification and expiry.
  Recording a PR merge clears its veto. Archived workstreams refuse explicit veto clear.
  Board Veto controls require the signed-in item owner, item/slice approver or workstream owner;
  veto reasons accompany the actual next step, and merged slices show no active hold or veto.
  Eligible items now enter `auto_merge_hold` for `auto_merge_delay` after all readiness gates and live
  GitHub approval verification for every unmerged sibling pass. Adopted, unverified and multi-repository
  items stay manual. Required AI reviews must pass for human-approved holds as well as delegate holds.
  Only unmerged PRs count for the single-repository gate; already merged PRs in
  another repository do not block a hold. With `land_before_dependents` on, siblings that wait on the
  slice are not checked for a hold or attempt either; an unmerged PR in another repository still forces
  a manual merge. Holds release Execute/Review slots; they have no ask timeout
  and cannot be answered. Cancellation or expiry restores the slice's pre-hold Review reservation,
  never Execute. Releasing items and siblings without a pre-hold reservation do not reclaim Review.
  Usage can exceed the Review limit when another claim used the freed capacity; further allocations wait for capacity without revoking existing holders.
  Structural eligibility for all unmerged siblings is checked before live GitHub reads. Failed checks
  on any sibling prevent a new hold until its rerun is green, even if approval is preserved.
  Same-head green recovery re-evaluates kept approvals under current policy and requires fresh review and
  write-access evidence before restoring a kept human approval.
  Review settings changes cancel holds; losing effective auto-tier/delegate eligibility cancels them too,
  including through inheritance. A cancelled hold can restart on the same head with a fresh delay.
  Ready polls reconsider existing manual asks on opted-in confirmed tiers when live sibling reviews or
  repository scope improve. This never extends an active hold or removes a head's manual-expiry fallback.
  Clean no-event denials back off live approval rechecks on unchanged inputs from one minute to one
  hour. Changed inputs allow immediate reconsideration, and periodic checks recover permission grants.
  Review readiness checks and unready ask withdrawal continue; verifier errors retry without backoff.
  The board shows the countdown, provenance and signed-in Veto reason action. Veto queues branch-bound
  rework and survives new heads. Only an authorized explicit clear or a live verified write-access human
  approval clears it; a human override keeps that head manual. Due holds now execute a fenced,
  SHA-pinned merge using the poller integration identity after fresh live PR/check/review/approval reads
  for every unmerged sibling, repeated immediately before PUT. Human permission revocation or read
  errors and deterministic refusals pin manual recovery. This includes non-rate-limit HTTP 403 reads
  of branch rules, classic protection or repository merge methods; restoring access on the same head
  does not resume automation. Missing or dismissed counted reviews on any
  unmerged sibling cancel readiness without raising a merge ask in the expiry round.
  After an item has entered a hold on an opted-in confirmed tier, later polls keep manual asks
  withdrawn while any unmerged sibling's counted approval or required AI reviews are missing.
  Attempted-head manual recovery keeps this check after settings changes. Restored live evidence
  allows an ask or a fresh unattempted hold; it never permits a second automatic attempt on that head.
  A null or omitted PR snapshot review decision is unknown, even when GraphQL activity explicitly
  reports null for no required reviews. Activity evidence cannot fill in an unknown snapshot decision.
  Generic transient reads retry without a PUT.
  An attempt is persisted first; duplicate responses, races and restarts never authorize a second PUT.
  Unknown outcomes require observation/manual recovery. Settings changes retain in-flight provenance;
  removed delegates are reconciled on failed/unknown results. Unset settings remain manual.
  Automatic merge events record identity, kind, tier, policy and approval evidence; manual PRs retain
  approved_kind/approved_by. Back up before enabling: older binaries cannot replay these forward-only
  events; rollback requires restoring a pre-upgrade backup and loses subsequent events.
  See [merge readiness](runners.md#merge-readiness) for update outcomes and recovery.
- `release`: optional settings for release claims. `"claim_tiers": "2_and_3"` is the default;
  `"claim_tiers": "all"` also sends tier 0 and 1 items through Release, and `"claim_tiers": "none"`
  finishes every tier at its last merge. The setting is evaluated at final PR approval and does not
  reroute items already in Release. `slice_gate` (default `false`) is reserved for a per-slice release gate
  for slices planned with `"release": true`; that gate is not yet implemented, so `"slice_gate": true` is
  refused for now, and a later change enables it. `claim_tiers` and `slice_gate` are separate settings
  (`release.claim_tiers`, `release.slice_gate`): either key may be given alone, each inherits on its own, and
  `slice_gate` is omitted from settings JSON and recorded policy while it is `false`. Omitting `release`
  leaves the existing settings unmanaged. Recording `release.slice_gate` is forward-only: once it is set to
  `false`, inherited, or pinned as `"slice_gate": false` in the instance file, the `workstream_release_set`
  event names it, and older binaries fail replay with `invalid owned setting`. Rolling back the image alone
  then fails; restore the pre-upgrade backup before starting the older binary. What the gate records once
  it is on is described in [slice releases](runners.md#slice-releases).
- `plan_gate`: optional plan approval policy, for example `{"approval":"human_from_tier","human_from_tier":2}`.
  `approval` can also be `always` or `never`; omit `human_from_tier` for those modes. With
  `human_from_tier` approval, the tier must be 1–3. Omitting `plan_gate` leaves the existing override alone.
  Automatic approval establishes `PlanConfirmedTier` for `merge.auto_tiers` just like human approval;
  `human_from_tier: 2` can compose with `merge.auto_tiers: [0,1]`. Send-back clears confirmation and
  adoption never establishes it. The other execution, review and release gates still apply.
  The gate applies to backlog-authored plans as well as run-token proposals: when `plan start` or
  `plan_auto_start` proposes an item's authored slices, a tier below the gate's threshold is approved
  automatically, with the plan gate recorded as the actor and a verify notice sent to the owner. Imported
  plans and hand proposals always wait for a person.
- `plan_auto_start` is not an instance-file field. It is a runtime workstream setting, off by default, that an
  owner or operator changes with `metronome workstream set NAME --plan-auto-start on|off` or
  `POST /v1/workstreams/{name}/plan-auto-start` with `{"plan_auto_start":true}`; a run token cannot change it.
  It is workstream-only, so `--inherit` and `workstream_defaults` do not apply. `workstream list --json`,
  `/v1/workstreams` and `/v1/board` show it as `plan_auto_start`, and the board shows
  `Plan auto-start: on` beside the plan gate. While it is on, whenever Plan has room Metronome starts the
  highest-ranked Ready item whose backlog entry lists slices, exactly as `plan start` would, and repeats
  until Plan is full or no item qualifies. What it starts and never starts, and how it composes with the
  plan gate and planner dispatchers, is described in [starting authored items automatically](runners.md#start-authored-items-automatically).
  Changing it records the forward-only `workstream_plan_auto_start_set` event; back up and upgrade standby
  readers first, and see [operations](operations.md#staging-and-rolling-back-runtime-loop-management) before rolling back.
- `intake`: optional single command. `every` is a required positive Go duration (e.g. `10m`), `command` is a
  required nonempty argument array, and `actor` and `github_owner` are optional. `github_owner` selects
  the GitHub App installation for the child in discovery mode (see [GitHub App authentication](github-app.md)).
  `github_owner: repo` instead gives the child one token per repository owner in the round, through
  `GH_TOKEN_<OWNER>` variables listed by `METRONOME_GITHUB_OWNERS`; it requires discovery mode and is refused
  when `METRONOME_GITHUB_APP_INSTALLATION_ID` is set. Each owner's repositories are covered only once the App is
  installed in that organisation with the permissions the command needs; repositories of an owner without an
  installation are reported in loop health and their work is not served (see
  [per-repository owner mode](github-app.md#per-repository-owner-mode)).
  `github_permissions` accepts `read`, `write`, or an empty string (the same as omitting it) and defaults to
  read-only. Use `write` to pass the full installation grant.
- `manager`: optional single backlog manager, with `every`, `command`, `actor`, `github_owner` and `github_permissions` as for
  intake. `max_failures` is positive and defaults to 3. See the [manager contract](manager.md).
- `notify`: optional single [wait notification command](notify.md) per workstream. Set `every` to a positive
  Go duration and `command` to an argument array. Optional `actor` inherits the instance actor and `batch`
  defaults to 100 (range 1–1000). Optional `rules` (default `false`) starts a separate loop using the
  same command for [personal rule matches](notify.md#personal-rules). Only operators who control the
  instance file can configure or disable delivery; there is no HTTP management or suppression route.
  `github_owner` and `github_permissions` are not accepted.
- `publish`: optional list of publishers, each with `every`, `command` and optional `actor`, `github_owner` and `github_permissions` as for intake,
  a unique `name` within its workstream (same naming rule), and `batch` (default 100, range 1–1000).
  With `github_permissions` unset, a recognized built-in GitHub publisher gets the full grant; explicit `read` overrides it.
- `github_poll`: optional, with required positive `every`, optional `actor` and optional `adopt_repos`
  (an array of repositories in `OWNER/NAME` form, default empty). Optional `review_page_budget` defaults
  to 50 and must be at least 1. The engine approval verifier and service live-review reader use this
  same budget, defaulting to 50 when `github_poll` is absent. Incomplete verification cannot start
  a hold or restore a kept human approval. It caps GraphQL calls per PR activity read and separately
  per bounded snapshot review read, including each read's first page. The per-round required-check read does not count
  against this budget. PR opening, checks and conflict or behind rework do not wait for follow-up pages.
  On tracked PRs, first-page commands precede those events and later-page commands follow them. Review
  entry waits for complete, settled activity; incomplete review data holds review verdicts and is reported
  as a poll error. Optional `github_poll.dropped_pr_closed_window` is a per-instance positive
  whole-second Go duration, default `168h` (7 days); standalone `metronome github poll` uses
  `--dropped-pr-closed-window` with the same validation and default. Closed-unmerged retained PRs
  back off from 5 minutes, doubling to at most 24 hours with each next read capped at the window end.
  The inactivity window starts at the later of GitHub's closed and updated timestamps (future values
  clamped to observation time), or the first closed observation when both are absent. A newer timestamp
  restarts the window and back-off; a reopen observed before retirement resets tracking. Retirement
  requires a successful still-closed read at or after the deadline; failed reads retry without retirement.
  Tracking lasts within one poller process, not across separate one-shot `metronome github poll` runs.
  A reopen and merge after retirement can be missed. Raise the window to delay retirement. Restarting
  permits a fresh read, but an already-stale closed PR can retire immediately again; restart does not
  guarantee continued observation after retirement.
- `dispatch`: optional array scoped to this workstream. Each entry needs a unique `name`, `runner` and
  `command` argument array. `actor` inherits the instance actor. `stage` defaults to `execute` (or use `plan` or `release`);
  `"assigned": true` limits the dispatcher to items assigned to its exact runner name. Otherwise it can
  also claim unassigned items, but never another runner's assignments.
  `concurrency` defaults to 1 (maximum 64). `every` is the lease renewal interval (5m), not a dispatch schedule.
  Set `remote: true` to enable polling for execute, plan, or release (`poll` defaults to 30s). A release
  status adapter writes `METRONOME_RELEASE_FILE` before returning `succeeded`. `idle`, `max_idle` and `max_failures` default
  to `30s`, `5m` and 3. `open_pr: true` enables execute PRs; `pr_base` and `draft` override their defaults.
  Dispatchers run continuously and stay stopped after the failure limit until restart. Children receive the
  real listening URL and the dispatcher's actor. See [Dispatch](runners.md#dispatch) for workspace and signal rules.

## Secrets and commands

Supply credentials such as `GH_TOKEN` through the environment of `serve` using the operator's secret store.
Alternatively configure a [GitHub App](github-app.md): intake, manager and publish commands receive refreshed installation
tokens through `GH_TOKEN`, or one `GH_TOKEN_<OWNER>` per repository owner with `github_owner: repo`. `github_permissions` is not a dispatch, notify or connector setting. GitHub
connectors use read-only tokens for intake and full tokens for their built-in publisher. Dispatch runner
commands do not receive App private key settings. They receive scoped tokens only with
`github_token` (see [Dispatch GitHub tokens](#dispatch-github-tokens)); the host uses the installation for `open_pr`.
Never put secret values in the file or command arguments. There is no general `env` or secret-value field.
Commands inherit the service environment **minus captured startup values** and get their
[intake and publish](intake.md) or [manager](manager.md) variables. They no longer incidentally receive the
`--db-env` value or HTTP bearers. If a custom command relied on those values, configure a separate,
least-privilege credential for that command, for example through a mounted secret file. Without an App,
GitHub consumers, registered commands and runners still receive the ambient GitHub tokens where allowed;
notify commands do not. See [startup secret handling](operations.md#startup-secret-handling) for which
variables are captured, the 64 KiB handoff limit and what this does not protect. Arguments are passed
directly to the executable, without shell expansion. An explicit `sh -c` is the operator's choice.
Commands must not print secrets or include them in output.
`serve` removes `METRONOME_SLACK_BOT_TOKEN` and `METRONOME_SLACK_APP_TOKEN` before starting work, even
without a Slack block, and retains their values in memory for operation and redaction. Child launchers
also filter both for standalone commands.
Treat the configuration as trusted operator input, not a file supplied by an untrusted user.

## Startup and supervision

The file is validated before opening the database or listening. After replay, the service creates missing
workstreams and applies their declared settings through normal tracker commands. Undeclared workstreams
and publisher cursors are not removed. Workstream changes use existing events; restarting unchanged adds
no workstream events. Release slots are not taken while the file is being applied. Waiting items can
take slots at the first tick after startup completes: a scheduled tick, an explicit `metronome tick`,
or the implicit tick before a command such as a Release claim.
If applying a setting fails, the service exits without starting any loops. Earlier settings may have been
applied; the next start can converge after the configuration is corrected.

Instance defaults take effect on restart. They have no runtime API or events, and changing only defaults
does not write events during startup application. Use `metronome workstream set NAME --inherit FIELD` to
clear a workstream's override and fall back to the instance default or built-in value. A field still
declared in the file becomes the workstream's own value again on restart, even after `--inherit`.
To keep inheriting, remove the field from the file and clear the override with `--inherit`.
An explicit `"trusted_bots": []` on a workstream owns the empty list and blocks the instance default.
`metronome workstream list --json` is the complete view of effective settings and their `sources`;
the text line `NAME from defaults: review.trusted_bots` is a summary of fields inherited from the instance.

Each loop runs immediately and independently, with no overlapping rounds of that loop. On success the
next round waits the configured interval minus the elapsed round time (at least zero). Errors and panics
retry after one second, doubling on consecutive failures and capped at the configured interval, except for
[manager loops](manager.md) and `notify-rules` loops, which retry at the next scheduled round. Success resets the backoff. Logs include
the loop name, round number, elapsed time, status and retry delay if applicable; command output is prefixed
with its loop name, except that `notify`, `notify-rules`, `team_notify` and `route_command` output is never logged. Metronome does
not log command arguments or environment, or a team's channel or mention.

**Loop health.** The web board, `GET /v1/board` (`loops` and `loops_since`) and `metronome board` show
whether supervised loops are not run yet, healthy, failing or stopped. They show the last round,
success or redacted failure since this service started, with no history across restarts. GitHub polling
is instance-wide; it appears with every workstream on the web board. Standalone intake, `manage`, publish,
GitHub polling and dispatch processes are not reported. If anonymous board reads are enabled, health
is visible to those readers too.

The `github_poll` loop includes a short `held:` summary of review-entry holds, even when no new hold
event was needed. On a failing round it reports the holds, including the fixed reason for `unknown`,
before the first error. Holds do not change failure counts or retry timing.

For dispatched runs, loop health can show the last non-blank stderr line of a real nonzero exit or the
remote `failed`/`cancelled` reason. Redaction checks the whole line before shortening it: if it contains a
secret, the line is omitted, not masked. The diagnostic is at most 160 runes, including any remote state
prefix and truncation ellipsis. If lease loss stops polling first, no remote diagnostic is shown. If the
tracker read fails, loop health keeps the ordinary failure message. Command stderr does not reach the event log.

Owners manage [stored sources](intake.md#stored-intake-sources), [stored dispatchers](runners.md#dispatch)
and [stored publishers](intake.md#stored-publishers) without restarting. Health includes `origin` (`config` or `stored`) and the revision for a stored loop.
Names of configured publishers and dispatchers are reserved within their workstream. If a later file
change introduces a clash, that file loop runs on restart and the stored loop shows as stopped. For a
pair, a clash with its single source name disables both intake and publishing; the file publisher keeps
its own cursor.

A file dispatcher can set `"link_template": "https://runner.example.com/tasks/{task}?run={run}"`.
Stored dispatchers expose the same field through `dispatcher add/set --link-template URL`;
`--link-template ''` clears it. These writes require a workstream owner or instance operator,
and refuse run tokens. Omitting the flag preserves the current template.

Dispatchers accept an optional `link_template`, for example
`https://runner.example.com/tasks/{task}?run={run}`. It is allowed with or without remote mode;
a link requires a recorded remote task. Templates support `{task}`, `{run}` and `{slice}` only
in the path or query, never in the scheme, host or port. HTTPS is required except for loopback
HTTP (localhost or a loopback IP). Userinfo, fragments (even a trailing `#`), raw whitespace,
invalid UTF-8 (including raw bytes in instance files), control characters, malformed or unknown
placeholders and unsafe static paths are refused.
Static paths cannot contain traversal segments, encoded slashes or percent signs, double slashes,
backslashes, question marks, hashes or semicolons.

Stored non-empty templates are limited to 2048 bytes and screened before saving for run tokens,
credential redaction, the configured identity checker and temporary run directory paths. Unsafe or
oversized writes are refused as invalid input without exposing the value.

Placeholder values use path escaping in the path and query percent-encoding in the query, including
`&`, `=`, `+`, `/`, `?`, `#` and `%`, with spaces encoded as `%20`. Values cannot change the host
or introduce query parameters. Missing tasks or templates omit the link; `{slice}` also omits it
for item-scoped plan and release runs. Links containing run tokens, redacted secrets or temporary
run directory paths are omitted, including credentials assembled during expansion. The private
status command is never used in a link. The supervised dispatcher also declines resumable recording
if task references or status arguments contain a `metronome-run-` path under the native temporary
directory or `/tmp`, even when it differs from the current run directory. It continues polling
without recording the task and hides unsafe task references in diagnostics.
A link is also omitted if any expanded path segment decodes once to `.` or `..`, including encoded
dots assembled with placeholder values.

`GET /v1/board` returns output-only `remote_url` on open runs in `runs`, `plan_runs` and
`release_runs`. Ordinary `GET /v1/runs/{id}` responses and remote task event schemas are unchanged.
Anyone allowed to read the board, including anonymous readers when `anonymous_reads` is enabled,
can see the destination link. The destination must enforce its own access control; templates and
task references must contain no credentials.

Template-only stored dispatcher updates emit `workstream_dispatcher_set` for audit while keeping
the execution Revision across replay. They do not release recorded runs or restart active or stopped
dispatchers, and board links change immediately. Template edits during a pending drain preserve its
execution change and claim fence, updating both the active and desired template. Scheduling changes
(concurrency, idle, max_idle, max_failures, poll and every) tune in place and restart stopped loops after
their held runs drain. Execution changes apply immediately to local dispatchers; remote dispatchers
with open attributed runs wait for those runs to close before promotion. Unconfirmed nonterminal
closures during that drain raise durable verification holds. See [dispatcher updates](runners.md#dispatch)
for outcomes, recovery and operator escape hatches. File template edits take effect on service restart.

`metronome dispatcher pause WS NAME` persists a pause for a file or stored dispatcher across restarts.
The tracker allows only replays of the dispatcher's matching open claims with live leases until
`metronome dispatcher resume WS NAME`. Manual `metronome run` is not fenced. Pause does not cancel runs
or prevent adoption, and loop health reports the open run count even at capacity. A dispatcher is
`drained` only while paused and when no attributed runs of any revision are open with a live lease.
Older binaries cannot replay pause and resume events; restore a pre-upgrade backup before rollback.

`metronome publisher add|set|remove|pause|resume WS NAME` manages a workstream's stored publishers
through the CLI, `POST /v1/workstreams/{name}/publishers[/{publisher}[/remove|/pause|/resume]]` and the
MCP publisher tools, with the same results on each. Only workstream owners and instance operators can
write, never run tokens. A stored publisher names a registered `publish` command; a name that matches a
file-declared publisher or dispatcher in the same workstream is refused, and file publishers keep running
and keep their cursors exactly as before. Pausing stops the stored publisher's loop; resuming and changing
it keep its position in the stream. See [stored publishers](intake.md#stored-publishers).

SIGINT and SIGTERM stop scheduling rounds, cancel running commands and wait for loops to exit before closing
the database. Hosted remote execute, planning, and release runs whose submit output includes the JSON
boolean `"resumable":true` can [stay open across restart](runners.md#run-on-a-remote-execution-platform).
A matching dispatcher of the same stage adopts recorded runs with live leases, without another claim,
submit, or run token. The recovered status adapter gets a fresh brief and stage-specific output path.
File changes take effect on restart; file loops do not live-reload. Removing a file loop stops it
on restart without resetting its cursor. Running without `--config` leaves the loops to the operator as before.

## Built-in source profiles

Add `connectors` alongside `commands` and `workstreams` in the instance file. Each profile has a
unique `name`, a `kind`, and an optional `actor` (defaults to the instance actor). The resolved
connector actor counts as a configured intake actor for applying source owner changes. For example:

```json
{
  "version": 1,
  "connectors": [
    {"name":"example-issues","kind":"github","instance":"hosted","repos":["acme/app"],"projects":["acme/3"],"assignee":"team"},
    {"name":"example-boards","kind":"ado","instance":"hosted","org":"https://dev.azure.com/acme","projects":["Team"],"assignee":"team@example.com","process":"scrum"},
    {"name":"example-feed","kind":"http","allowed_prefixes":["https://example.com/api/"],"token_envs":["EXAMPLE_BACKLOG_BEARER"]},
    {"name":"example-notion","kind":"notion","databases":["00000000-0000-0000-0000-000000000001"],"token_env":"ACME_NOTION_BEARER","publish":true,"status_map":{"claimed":"Doing"}}
  ]
}
```

- `github`: `instance` is the claim marker name. Allow at least one `repos` entry (`OWNER/NAME`), and
  list any allowed `projects` (`OWNER/NUMBER`). `assignee` is required for publishing with a GitHub
  App and should also be set for App intake, even without a project; otherwise claim-owner detection
  can fall back to the authenticated login. Optional operator-bound `claim_login` identifies the
  comment author and is required when an App-backed source selects either comment mode; use the
  App's actual `SLUG[bot]` login, not its assignee. `github_owner` optionally selects an App
  installation owner; the per-repository value `repo` is not accepted for connectors. Without it, paired comment publishers infer the owner from their scoped
  repository, even when a selected project has another owner; label publishers retain project inference.
- `ado`: bind the organization URL (`org`), the claim `instance`, an `assignee` and the allowed
  `projects`. `process` defaults to `scrum`; `agile`, `basic` and `cmmi` also work. `wiql` optionally
  maps names to readable nonempty **absolute** query files. Workstream owners can select a name, not
  supply a local path.
  An optional `state_map` object with flat transition-to-State entries replaces the process preset;
  `{}` disables State writes without disabling tags, assignments or PR links. A work item type key
  can instead (or also) supply its own full replacement, for example
  `"state_map":{"Feature":{"claimed":"In Progress","done":"Done"},"Task":{}}`.
  Type lookup is case-insensitive. `Task` gets no State writes, and an unlisted or missing type uses
  the flat entries if present or the process preset otherwise. Use known transitions and existing
  State names. Type keys cannot contain `:` or `=` or match a transition name or another type key
  case-insensitively. State and type names must be nonempty, trimmed and safe to display.
  Optional `slice_types`, for example `["Product Backlog Item","Task"]`, declares the child types a stored
  source may mirror slices as. It is allowed only on `ado` connectors; omission or an empty list allows none.
  Names must be nonempty, trimmed, valid UTF-8, at most 256 bytes, free of controls, safe to display,
  and cannot start with `-`, contain `:` or `=`, match a transition name, or duplicate another name
  case-insensitively. A source enables mirroring with the `slice_type` parameter (see
  [Azure slice children](#azure-slice-children)).
  See [Azure publishing](intake.md#built-in-azure-devops-publisher) for flags and failure handling.
- `http`: intake only. At least one `allowed_prefixes` entry is required. Use an HTTPS URL (HTTP only
  on loopback) with a path ending in `/`, without user info, a query, a fragment or ambiguous path
  segments. `token_envs` optionally lists uppercase environment variable names the source may use as
  bearer credentials. Reserved process (for example `PATH` or `LD_PRELOAD`), Metronome and GitHub
  variables are not allowed. `serve` captures these values and passes only the selected, nonempty bearer to
  its stored HTTP child. Even short bearers are masked in loop diagnostics and in stderr from intake commands
  hosted by `serve`, including unrelated registered commands. An unset or empty bearer is a loop failure.
  Standalone `http items --token-env` is unchanged. Use separate profiles for unrelated feeds.
- `notion`: bind at least one ID in `databases` and an uppercase `token_env`. Dashed and 32-hex
  IDs are normalized. The token name cannot be a reserved process environment variable, an HTTP
  profile's token name, or the name passed to `serve --db-env`. On startup, `serve` captures the variable,
  removes it from its startup environment, passes it only to the stored Notion children for that token, and redacts
  its value from runtime diagnostics. Both `serve` and `config check` reject loop policy values containing a
  configured nonblank Notion bearer, even if it is shorter than eight bytes. A token that is unset, blank, or
  shorter than eight bytes still disables the loop at runtime before any child starts or any Notion request is made.
  `config check` also rejects a configured bearer shorter than eight bytes; its fixed length diagnostic
  stays readable without interpolating the bearer.
  The profile is intake-only unless `publish` is `true`. A publishing profile uses the default
  status mapping when `status_map` is absent; an explicit object **replaces**, rather than overlays,
  the defaults. `{}` schedules no new status writes but still permits PR link appends. Use known transitions
  and existing status names; mapping `planning` requires mapping `ready`.

GitHub source parameters include `repo`, `label`, `project`, `rank_field`, `status_field`,
`ready_statuses`, `owner`, optional `comment_claims=read|write` and optional `plan=true|false`. `ready_statuses` is a comma-separated
list without empty entries and requires `project`; it passes `--ready-statuses` (and `--status-field` when
set) to intake, which then imports only issues whose project Status matches, ignoring case. Claimed issues
and items already planning or later are never filtered out, and Ready items that leave the listed statuses
are shelved; see [ready statuses](intake.md#ready-statuses). Without `ready_statuses` the intake command
is unchanged. Both comment modes enable intake's `--claim-comments`.
`read` keeps the existing publisher choice (label publishing with a project, otherwise intake only).
`write` requires an operator-owned GitHub profile with `publish: true` and creates exactly one
`github publish --claim=comment` publisher, with or without a project. This permission cannot be
selected through a source parameter. GitHub App profiles with either projects or `publish: true`
require an explicit `assignee`, passed to both children; intake still receives read-only credentials
and the publisher uses the write-token path. Both App comment modes also require the profile's
`claim_login` to match the App's bot author. It is forwarded as `--claim-login` to comment intake
and publishing, overriding the assignee for claim identity; source parameters cannot override it.
Without comment mode the field has no effect on commands or targets. Repository and project allowlists
still apply.

In comment write mode a selected project/rank field still ranks intake, while publishing only
coordinates comments and PR links. Its effective Status map is `{}`; a configured `status_field`
is accepted with a project for compatibility and has no write effect. Intake identity is unchanged.
The publishing target retains any project component and adds ` claims=comment` so it has its own
cursor and state. Without `comment_claims`, existing commands, targets and maps are unchanged.
See [claim comments](intake.md#github-claim-comments) for identity, trust, cleanup and race semantics.

`plan=true` passes `--plan` to `github issues`, so each issue arrives as an item offered for planning, with
its acceptance criteria on the item and no authored slice, instead of one authored slice. A planner can
then split it; see [planning intake](intake.md#built-in-github-issues). `plan` accepts exactly `true` or
`false` (default `false`); any other value is refused when the source is added or changed. Without `plan`, or
with `plan=false`, the intake command is unchanged. `plan` is accepted only on GitHub sources.

### Azure CLI commands

The connector shells out to `az` and authenticates with `AZURE_DEVOPS_EXT_PAT` or `az devops login`. Every
call is `az devops invoke --org ORG --area wit --resource RESOURCE --route-parameters project=P ...
--api-version 7.1 --detect false --output json --debug`, with a JSON body passed through `--in-file`:

| Purpose | Resource | Method | Request reached |
| --- | --- | --- | --- |
| Create a work item | `workitems` with `type=$TYPE` | POST | `{project}/_apis/wit/workItems/$TYPE` |
| Update a work item | `workitems` with `id=N type=/../N` | PATCH, JSON Patch with a leading `test /rev` | `{project}/_apis/wit/workItems/N` |
| Read one work item with relations | `workitems` with `id=N type=/../N`, `$expand=relations` | GET | `{project}/_apis/wit/workItems/N?$expand=relations` |
| Batch read | `workitemsbatch` | POST | `{project}/_apis/wit/workitemsbatch` |
| Query | `wiql` | POST | `{project}/_apis/wit/wiql` |
| Work item type states | `workitemtypes` with `type=T` | GET | `{project}/_apis/wit/workitemtypes/T` |

`az devops invoke` resolves the resource `workitems` to the create location, whose route needs `{type}`;
sending only `id=N` makes az crash with `KeyError: 'type'` before any request. The connector therefore also
passes `type=/../N`, which collapses the create route's `$type` segment so the request lands on the by-id
route. `--debug` is required so az logs the HTTP status line: without it a failed request and a crash
before any request both end in a bare `ERROR:` line. Debug output is read only to classify the failure;
an az failure with no HTTP status is reported with az's own error text instead of the stale-revision
wording. A revision mismatch (HTTP 409 or 412) is still reported as a conflict and retried, and an invalid
State is still dropped with the `invalid State ... left alone` note.

The tested versions are pinned in `internal/ado/az.go` as `AzureCLIVersion` (`2.93.0`) and
`AzureDevOpsExtensionVersion` (`1.0.12`); tests and CI read them from there.

### Azure slice children

Azure source parameters include `project`, exactly one of `query` (a saved query GUID) and `wiql` (a
registered name), `ready_states`, `owner`, `take_assigned` and optional `slice_type`. `slice_type`
mirrors each post-cutover slice as a child work item of that type one level below its item, for
example `slice_type=Product Backlog Item` under Features or `slice_type=Task` under Product Backlog Items:

```sh
metronome source add example board --command boards --param project=acme --param query=00000000-0000-0000-0000-000000000001 --param 'slice_type=Product Backlog Item'
```

- The value must exactly match (case-sensitively) an entry of the profile's `slice_types`; otherwise the
  source is rejected.
- Metronome appends `--slice-type=<type>` to the `ado items` intake command, which then reads each item's
  open children of that type as its pre-planned slices (see
  [child work items](intake.md#child-work-items-as-pre-planned-slices)).
- Metronome appends `--slice-type=<type>` and `--server-cutover` to the paired `ado publish` command and
  requests slice lifecycle batches. Mirroring starts at the source event that set the type
  (`slice_mirror_since`), so slices created before it keep routing to the parent.
- The instance `board_url`, when set, reaches paired Azure publishers as `METRONOME_BOARD_URL`, so each
  child gets a Hyperlink to its item on the board.
- Paired Azure publishers always check their health config: `slice_type=<type>;since=<slice_mirror_since>`
  with `slice_type`, and empty without it.
- Children carry the slice's State from the child type's `state_map` entry, its PR links, and
  Dependency-Reverse links to the children of its post-cutover predecessor slices. See
  [predecessor links](intake.md#predecessor-links).
- `slice_type` is not part of either target. Changing or removing it neither shelves Ready items nor
  resets the publisher cursor. The next idle round discards the local mirror state with the cursor
  unchanged, and setting the same type again starts a new, clean mirror. Children created earlier stay
  open in ADO with their active markers; Metronome does not retire or recreate them.
- Live ADO behaviour for Dependency-Reverse link adds and removes remains **Unverified**; the
  [intake guide](intake.md#opt-in-slice-children) lists what fixtures cover.

Use `metronome source list WS --json` to see effective maps for paired connectors. It shows the
current profile's mapping only while both targets still match the stored pair.

For Notion, owners select an allowed `database`, supply comma-separated `ready_statuses`, and set
at least one of `owner` (a fallback owner) and `owner_property`. Optional parameters are `done_statuses`,
`status_property`, `title_property`, `intent_property`, `criteria_property`, `rank_property`,
`labels_property`, `after_property`, and `context_properties` (comma-separated relation names, passed as
`--context-properties`; empty entries are rejected). `links_property` is allowed only with publishing enabled.
See [Notion intake and publishing](intake.md#built-in-notion) for what each property does.

Owners select a profile with `source add ... --command NAME`; they cannot override the executable,
actor, credentials, or operator-bound target fields. A file change takes effect on restart. If the
saved selection no longer validates, or its resolved intake or publishing target changes, both halves of a
stored pair stop before making provider requests. Restore the configuration or save the source again
with `source set` to apply the new target.

When replacing a stored GitHub or Azure source, Metronome signals the old command group with `SIGTERM`.
The built-in commands cancel and wait for their `gh` or `az` calls rather than exiting before those calls
stop. A canceled publish round does not advance its cursor.

GitHub intake reads the configured repository and label under the profile's claim instance. The
GitHub Project is not part of its intake identity: adding, changing or removing it preserves Ready
items. Each publishing target has its own cursor and state. Changing the intake repository,
Azure organization or project, or claim instance still shelves Ready items for the old target.
Older paired GitHub logs are normalized on replay: existing items keep their intake provenance,
and the original Project cursor and state are reused. No source re-save is needed.

### Standalone Azure slice publishing

`ado publish --slice-type TYPE` mirrors post-cutover slices one level below their parent; it requires a
persistent publisher state file and a `publish --slice-lifecycle` feed. Choose exactly one of
`--slice-since SEQ` (including explicit zero) and `--server-cutover` (positive per-record cutover).
Creation must strictly follow cutover; older slices retain parent routing. `--max-children-per-item`
defaults to 10, must be positive and counts across pages using `METRONOME_PUBLISH_ROUND`.
`--board-url` (fallback `METRONOME_BOARD_URL`) optionally supplies a safe HTTP(S) board Hyperlink.
`--create-retry-limit` (5), `--update-retry-limit` (10), `--retire-retry-limit` (5), `--lookup-retry-limit`
(10) and `--create-min-age` (`24h`) set when failed child work gives up; see
[slice children](intake.md#opt-in-slice-children). Stored sources do not pass them, so they use the defaults.
State overrides use the existing per-type `--map`; explicit empty maps suppress child State writes,
while absent `merged` falls back to `done`. PR links belong to the child; parent ownership effects stay
on the parent. A stored source sets these flags itself through its `slice_type` parameter
([Azure slice children](#azure-slice-children)).

Active tags are `metronome:slice:INSTANCE:SLICE_ID:gN`; retirement swaps them to
`metronome:slice-retired:INSTANCE:SLICE_ID:gN` without deleting children. Tags and children accumulate in
ADO. Changing or removing slice type or `METRONOME_PUBLISHER_CONFIG` clears local mirroring, leaving
previous children open with active markers. `METRONOME_PUBLISHER_ADOPTED_AWAY` names a JSON ref-to-sequence
file for local departure pruning, including empty-input housekeeping. Tracked refs, pruning and record
filtering share the adoption sequence watermark (zero for original-source work), preserving equality
without requesting housekeeping forever. Departed records are acknowledged without fetching their ADO
parents, so unavailable departed items do not block live items. Retired-marker lookups preserve rejected
retirement-State evidence during deferred drains as well as direct lookups. Health persists configuration,
tracked refs, pending work and fixed failures (`create_failed`, `create_ambiguous`, `create_forbidden`,
`create_rate_limited`, `invalid_state`, `child_missing`, `ambiguous_marker`, `marker_elsewhere`,
`lookup_failed`, `child_update_failed`, `retire_failed`) in loop summaries.

Never-attempted creates superseded in the current page are canceled before draining; later-page
supersession retires any attempted child. Unbound superseded or canceled history and retired-marker
execution do not report `child_missing`; a visible retired marker also clears stale lookup and missing-child
issues while preserving rejected-State evidence from tag-only retirement. Parent ownership effects still
apply. Ambiguous creates remain lookup-only, including after send-back, and drain normally before
current-page retirement runs in record order.
A 100-operation cap counts pending, ambiguous and retained issues, with at most 20 issues and overflow
counted separately. Loop summaries preview up to three retained issues with codes and slice IDs within
a shared, redacted text budget, and count the remaining issues and overflow. Disabling mirroring also
clears isolated empty or null mirroring fields once without ADO calls or parent/replay changes.
Informational issues yield space rather than causing queue saturation. A 240 KiB
active-plan/state ceiling reserves headroom below 256 KiB for `queue_full`/`state_budget` diagnostics and
completed progress; saturation holds the cursor. Parent writes reserve both intermediate ownership
checkpoints with prior completion keys and final completion state before PATCHing, using JSON-escaped
string sizes for the byte budget. Transient diagnostics are cleared before retrying a
drain. Deferred work drains acknowledged updates before current-page records apply chronologically,
and bound retries retain earlier PR links and titles alongside the latest State. A rejected dropped
State can complete retirement through a tag-only PATCH while retaining its `invalid_state` health issue. Recover non-destructively by draining after a hold or
pruning multiple items through AdoptedAway before replay. Removing slice type is a destructive escape
hatch that discards mirroring for the blocked page, leaves remote children open and does not solve the
single-sequence 240 KiB ceiling. Live POST/WIQL behavior and the crash-plus-WIQL-lag residual are
**Unverified**. See [slice children](intake.md#opt-in-slice-children) for routing, retries and recovery details.

Retirement changes the generation tag and mapped State while preserving existing hierarchy,
Hyperlinks and Development-panel PR ArtifactLinks. Mirrored PR publication adds Hyperlinks.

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

Only uncertain POST fences consume a fixed allowance of five unsuccessful marker lookups,
with no minimum age or per-type limits. They remain lookup-only and never authorize another POST.
The POST reservation counts no lookup failure. Pages charge at most once per named publish round
(per invocation otherwise); supersession and payload changes preserve the remaining allowance.
Retirement fences have no exemption. A marker found on the final lookup binds before exhaustion.
Exhaustion leaves a durable `retry_exhausted` issue and may leave an invisible child open remotely.
Definite non-hold 4xx rejections of active child reads, updates or retirements (except PATCH 409/412) are isolated as
`child_update_failed` or `retire_failed` without further idle retries; confirmed 404 remains
`child_missing`. An isolated non-final update retains the child ID for later retirement or item
completion, while discarding the rejected title, State and PR payload without idle retries.
Metadata may establish an invalid State after an unclassified az exit; remaining title, link or
retirement-tag effects must still succeed. HTTP holds, 408 and 5xx failures stay queued.
Transient and unclassified failures otherwise retain their queued work.
Never-POSTed creates and pending PATCHes survive unclassified, transient, 5xx and incomplete-response
failures without exhausting. Their coalesced title, State, PR links and retirement intent stay queued.
A prolonged outage may cause `queue_full`, holding the cursor until recovery drains the queue.
Backoff and final give-up policy are deferred to I162.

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
bounded 64 KiB stderr tail. In az's `--debug` log only the logged HTTP status lines (urllib3's request
line and `Response status:`) or az's final `ERROR:` line are read, never logged request or response
bodies. A failure with an HTTP status or a classified pre-HTTP kind returns status or kind only, never
diagnostic text or failed stdout. A failure with neither also returns az's own final error or exception
line, at most 300 characters with control characters removed; before it is returned, the
`AZURE_DEVOPS_EXT_PAT` value, URL userinfo, `Authorization`/`Basic`/`Bearer` values, `pat`/`token`/
`password`/`secret`/`sig` parameter values and runs of 32+ letters and digits are replaced with `***`.
That line can still carry other text az or the server put in it, such as an org URL, a field name or a
work item field value.
Conflicting statuses, bare process errors, startup errors and arbitrary login text remain unclassified.
An unknown error after a create attempt remains an uncertain POST and uses the lookup-only fence.
Synthetic fixtures supply most HTTP statuses. Update PATCH and single-item GET, including HTTP status
reporting, run against the real pinned az in `internal/ado/az_real_test.go`; live POST and WIQL behavior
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

## Archived workstreams

Removing a workstream from the file leaves its stored work intact and idle. To retire it, remove its
file declaration, restart, remove stored sources and dispatchers, finish open work and asks/proposals,
and run `metronome workstream archive NAME` as an instance operator. The implicit `default` is protected.
See [operations](operations.md#retiring-a-workstream-and-rollback) for publisher handoff and backups.

Declaring an archived stream is a serve startup error naming the offending streams, even if the entry
has no settings. Serve checks all declarations before applying any configuration writes. Offline
`config check` does not open the database and cannot detect this conflict. Unarchive with
`metronome workstream unarchive NAME` before declaring it again. An adopt-label collision with an active
stream blocks unarchive. Archived streams accept no new items, sources, dispatchers, owners, members,
groups, asks, unassignments, rules or settings (409 Conflict).

`workstream list --archived` and `board --archived` include archived and active streams; the corresponding
API reads use `?archived=true` and MCP `list_work` uses `archived: true`. Ordinary lists hide archived
entries. `workstream show NAME` can inspect one regardless of archive state. JSON archive metadata is
`archived`/`archived_at`; text lists mark archived entries. Archive and unarchive use empty-object POSTs
to `/v1/workstreams/{name}/archive` and `/unarchive`, require an operator (403 otherwise), and accept
Idempotency-Key. Fresh repeats conflict; matching retries retain original dropped IDs.

## Dispatch GitHub tokens

With a configured GitHub App, registered dispatch commands and file-declared dispatchers may
request scoped, read-only tokens:

```json
{
  "commands": [{
    "name": "release-reader",
    "kind": "dispatch",
    "command": ["./release-reader"],
    "github_token": {"permissions": {"actions": "read", "contents": "read"}}
  }],
  "workstreams": [{
    "name": "example",
    "dispatch": [{
      "name": "build",
      "runner": "example",
      "command": ["./build-reader"],
      "github_token": {"permissions": {"checks": "read"}}
    }]
  }]
}
```

`permissions` must be a nonempty subset of `actions`, `contents`, `checks`, `deployments`,
`statuses` and `metadata`, with every value exactly `read`. Unknown fields, duplicate permission
keys and all other permission levels are rejected. `github_token` is forbidden on intake
commands and runner profile stages. `config check` and `serve` reject it without an App, after
local App loading; configuration checks do not mint tokens or contact GitHub.

The declaration supplies fresh tokens per invocation, including remote submit and every status
poll, only for the run's repositories. It removes ambient `GH_TOKEN`, `GITHUB_TOKEN` and their
enterprise variants. Commands without a declaration retain ambient-token behavior. See
[runner variables and failures](runners.md#dispatch-github-tokens) and
[App scope enforcement](github-app.md#scoped-dispatch-tokens).

Opting into dispatch tokens also commits private token fingerprints for restart-safe output and
artifact protection. Fingerprint storage failures use the token-error path. Back up before enabling
the feature and upgrade readers before the service: `dispatch_tokens_recorded` is a forward-only
event. Drain older opted-in remote tasks; unprotected historical runs cannot be resumed. During a pending
dispatcher update, their lease expiry raises a durable verification ask before any claimant can retry
that work; see [pending drains and recovery](runners.md#dispatch). Rollback
to an older binary requires the pre-upgrade backup. See [scope and recovery enforcement](github-app.md#scoped-dispatch-tokens).
