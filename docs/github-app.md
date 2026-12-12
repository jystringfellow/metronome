# GitHub App authentication

For a shared service, use a GitHub App installation rather than a person's `gh` login. Create an App in
GitHub, choose only the permissions needed for the features below, install it on the repositories it needs,
and generate a private key. Use the App ID (or client ID), not the ID of a person.

Configure Metronome through its environment (not the instance configuration or command arguments):

| Variable | Purpose |
| --- | --- |
| `METRONOME_GITHUB_APP_ID` | App ID or client ID. |
| `METRONOME_GITHUB_APP_INSTALLATION_ID` | Optional positive installation ID, limiting all calls to that installation. |
| `METRONOME_GITHUB_APP_PRIVATE_KEY_FILE` | Path to a protected RSA private key. |
| `METRONOME_GITHUB_APP_PRIVATE_KEY` | Alternatively, the key contents supplied by a secret store. |
| `METRONOME_GITHUB_API_URL` | Optional API base URL, default `https://api.github.com`. |

Give exactly one of the key file and key contents. Both PKCS#1 and PKCS#8 RSA keys work.

For a protected key file:

```sh
export METRONOME_GITHUB_APP_ID=123
export METRONOME_GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/github-app-key
metronome serve --config instance.json
```

Alternatively, have your secret store set `METRONOME_GITHUB_APP_PRIVATE_KEY` in the service environment
instead of setting the file variable. Do not print the key or put its contents in a command or values file.
Prefer a file for containers so the key is not in PID 1's environment. The native key path still works,
including with `serve --secret-files-only`. You can also declare `--secret-file METRONOME_GITHUB_APP_PRIVATE_KEY`
to read the same path through serve's bounded startup reader; unset the direct key variable entirely.
Neither form passes the key to children. Restart `serve` after rotating the file.

`serve` captures the App ID, installation ID and key or key-file setting, plus all four ambient GitHub
token variables, before replacing its startup environment. Use the protected key file to avoid carrying
the key contents in the 64 KiB handoff or retaining them in a container's PID 1 environment. See
[startup secret handling](operations.md#startup-secret-handling) for failure messages and limitations.

Metronome validates configuration before serving and mints installation tokens on demand. It caches and
refreshes the full and read-only tokens independently for each installation. Tokens normally last an hour;
Metronome refreshes about ten minutes early (half the lifetime for shorter tokens). Transient request failures
are retried with backoff. If refreshing fails, only a cached token of the same kind with more than a minute
remaining can be used. Metronome's own `gh` calls use the full installation grant; intake, manager and
publisher children default to read-only, with the publisher exception below. They receive the selected token
through `GH_TOKEN`, replacing inherited GitHub tokens, and never receive App key settings.
Manager children also receive the same installation token as `GITHUB_TOKEN`.
Runner commands do not receive App settings. With no App configured, existing `gh` authentication works
as before. Token endpoint failures only report safe categories and HTTP statuses; known issued tokens and
recognizable credentials are redacted from diagnostic output. Intake output, manager reports and publisher
state containing known issued tokens are refused. Each successful mint forgets expired token values;
recognizable token formats are still redacted from diagnostics. Commands must never print or persist credentials.

## Installation discovery and limits

By default Metronome discovers installations with the App JWT, looking up the repository installation or,
for a Project owner, the organisation installation followed by the user installation on HTTP 404. Successful
lookups are cached by case-insensitive owner.
A missing installation lookup is remembered for five minutes for that repository or owner. A successful
owner lookup supersedes earlier missing entries. If the installation GET used for a read-only refresh or any
token mint returns 404, Metronome evicts both token kinds for the installation, clears the resolving owner
lookup, and tries discovery again once. Neither kind can reuse a token cached before that 404. A mint already
in flight may still return a newly minted token, and tokens already passed to children are not revoked.
In limit mode a 404 is an ordinary refresh failure and may use the same-kind fallback. A repository
without an installation is reported by name once per poll round; other repositories continue. A round
with errors is still reported as incomplete.
For an installation limited to selected repositories, an uncovered repository is reported as not installed
until another repository has cached the owner's installation, after which it fails in `gh` as an ordinary per-slice error.

Set `METRONOME_GITHUB_APP_INSTALLATION_ID` to opt into limit mode. All calls then use only the configured
installation, without discovery, even when commands name different owners.

In discovery mode each in-process GitHub call selects its repository or Project owner's installation.
An intake, manager or publish child receives only one owner's token. Metronome infers that owner from the child's
`--repo OWNER/NAME` and `--project OWNER/N` arguments (including `--flag=value`). For custom commands,
or to override inference, set `github_owner` in instance configuration or `--github-owner OWNER` on
`metronome intake`, `metronome manage` or `metronome publish`. A child that names no owner, such as an intake that reads
Azure DevOps or another HTTP source, runs without a GitHub token: the App settings and any `GH_TOKEN`,
`GITHUB_TOKEN` or enterprise token are removed from its environment, so a command that does need GitHub
fails with its own authentication error. Without an explicit owner, conflicting owners fail
the round before the child starts. Split commands that need multiple owners or use the
[per-repository owner mode](#per-repository-owner-mode); with a fixed or inferred owner a child cannot use
multiple installations, including for a Project with issues outside its installation.
Setting `github_permissions` does not supply an owner. In discovery mode, a stored registered intake
command gets no GitHub token unless it sets `github_owner` or names an owner in its arguments.
In limit mode it gets the configured installation's token even without an owner. Authentication without
an App does not require an owner.

### Per-repository owner mode

Set `github_owner: repo` on an intake, manager or publish loop or on a registered `intake` or `publish`
command (CLI: `--github-owner repo`) when one command serves repositories in several organisations. The
token then follows the repository the work is in instead of one fixed owner. Each round, Metronome collects
the repositories the child handles: for a publisher, the item repository of every `OWNER/NAME#N` ref and
every PR repository in the batch; for an intake or manager, its `--repo` and `--project` arguments and the
workstream's configured repositories. A `--repo OWNER/NAME` is looked up through that repository's
installation; a `--project OWNER/N` names a Project, not a repository, so it is looked up through the owner's
organisation or user installation, as for a fixed owner. It looks up each distinct owner's installation as in discovery mode and
mints one token per owner with the command's `github_permissions` (read-only when unset, with the
same built-in publisher exception as above). Owners absent from the round get no token and cause no request.
Tokens are cached per installation as above; they are not narrowed to the round's repositories.

The child receives:

| Variable | Contents |
| --- | --- |
| `METRONOME_GITHUB_OWNERS` | Comma-separated lowercase owners that received a token, in sorted order; empty when none did. |
| `GH_TOKEN_<OWNER>` | That owner's installation token. `<OWNER>` is the owner uppercased with `-` replaced by `_`, for example `GH_TOKEN_MY_ORG` for `my-org`. |

`GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN` and `GITHUB_ENTERPRISE_TOKEN` are not set, inherited
`GH_TOKEN_*` and `METRONOME_GITHUB_OWNERS` values are removed, and the child never receives App key
settings. A child selects the token for the repository it is about to call:

```sh
owner=$(printf '%s' "${repo%%/*}" | tr 'A-Z' 'a-z')
var=GH_TOKEN_$(printf '%s' "$owner" | tr 'a-z-' 'A-Z_')
GH_TOKEN=$(printenv "$var") gh api "repos/$repo/pulls"
```

An organisation's repositories are covered only after the App is installed in that organisation (or on
those repositories) with the permissions the command needs; see [App permissions](#app-permissions).
Each round looks up the owner's installation once, and when the owner has one, checks that it covers each
repository the round names, with at most 20 repository lookups per owner per round. Results are remembered
for five minutes, so repositories past the bound are checked in later rounds. An owner without an installation
is not installed for any of its repositories; for an owner with one, only the repositories its installation does
not cover (a selected-repositories installation, or a deleted, renamed or transferred repository, which
GitHub answers with 404 or a redirect) are treated as not installed, so covered repositories still get the
owner's token. Any other lookup failure fails the round.
When a repository's owner has no installation, the round still runs for every other owner. Each such
repository is reported once per round, for example
`owner acme: the GitHub App is not installed (install it in the org to publish for acme/app)`, on the loop's
standard error, in loop health (`notes` and the board's loop summary or last error) and, for a stored
publisher, in `metronome publisher list`. Standard error names every such repository; loop health keeps
the first three notes plus one `the GitHub App is not installed for N more target(s)` note, and the loop
summary leads with only the first note and a `(+N more in notes)` count, so the round's own summary is not
truncated away. Notes describe the latest round only: a round with no uncovered repository, or one that
fails before it resolves owners, clears them. A publisher stops the batch at the first transition from such a
repository: the child receives only the transitions before it, and the cursor and publisher state advance
only through those. The withheld transition and every one after it, whatever their owner, stay pending and
are offered again under the usual retry rules, in order, never dropped and never posted without a token.
A child that skips sequence numbers at or below the last one it handled therefore still receives the
withheld transition once the App is installed. The round reports the withheld count and fails,
and keeps doing so until the App is installed or the repository leaves the workstream. The failure reads
`N transition(s) stay pending; cursor at M` first, then the bounded notes, so the count and cursor survive the
300-character cut of loop health's last error however many repositories are uncovered. A repository the owner's
installation does not cover is reported as `the GitHub App installation does not cover <repo>`. A repository
past the round's 20-lookup bound is held for that round too, but reported as
`<repo> is not yet checked against the GitHub App installation (it is checked in a later round; no action needed)`.

`github_owner: repo` is accepted only in discovery mode. With `METRONOME_GITHUB_APP_INSTALLATION_ID` set,
`serve` and `config check` refuse it with
`github_owner repo requires GitHub App installation discovery`, and a one-off `--github-owner repo` fails
before the child starts. Connectors do not accept it. Without an App, the setting has no effect and children
keep the existing `gh` authentication. A stored publisher follows the usual owner rule: it may repeat `repo`
only when its registered command sets `github_owner: repo`. The literal owner name `repo` cannot be selected.
Only an explicit `github_owner: repo` (in configuration or `--github-owner repo`) selects this mode: a
stored publisher whose repository owner is inferred and happens to be named `repo` gets that owner's fixed
token as usual.

For GitHub Enterprise Server, configure `METRONOME_GITHUB_API_URL=https://github.example.com/api/v3`
and `GH_HOST=github.example.com`. Metronome also sets `GH_ENTERPRISE_TOKEN` for non-public API hosts;
this configuration has not been verified against a live GHES installation.

## App permissions

Grant the union of the applicable permissions, restricted to the repositories the installation needs.
The following permissions are inferred from the API operations used by Metronome; live permission checks
are still unverified.

Read-only tokens request Contents, Pull requests, Issues, Checks, Actions, Metadata and organisation Projects
(`organization_projects`) at read, intersected with the installation's grant on each refresh. Metronome
rejects tokens whose response does not confirm read-only permissions from that set. It never retries a
scoped mint as a full mint. Read-only minting requires `target_type` to be `Organization` or `User`; other
account types, including enterprise-account installations, cannot get a read-only token. The exact value
GitHub returns for enterprise installations is unverified. Commands that need a token for those installations
must opt in per command with `github_permissions: write` or `--github-permissions write`. There is no
instance-wide opt-in or connector intake override; use a configurable intake command if it needs write.

Set `github_permissions: write` (CLI: `--github-permissions write`) for writing managers, including
`github follow-ups` and `github flakes`, and for custom publishers that write. Commands that read commit
statuses also need `write`: Commit statuses is not in the read set. `write` uses the full installation grant;
it does not add permissions the installation lacks.

When the setting is unset, a paired-source GitHub publisher or a direct invocation of Metronome's own
`github publish` automatically gets the full grant. Direct invocations may use global flags before
`github publish`. A bare `metronome` on `PATH` qualifies only if it resolves to the same file as the running
binary; a different copy or a shell wrapper does not qualify. Explicit `read` disables this exception for a
configured publisher. Paired-source GitHub intake remains read-only.

| Feature | Repository permissions | Organisation permissions |
| --- | --- | --- |
| PR poll and adoption | Pull requests, Checks, Commit statuses, Contents, Metadata: read | None |
| Automated merges (Unverified) | Contents: write; Pull requests, Checks, Commit statuses, Metadata: read; collaborator permission read | None |
| Branch updates (Unverified) | Contents: read/write (documented); Workflows: write when the base changes workflow files | None |
| Check reruns (Unverified) | Actions: read/write | None |
| Review comments and replies (Unverified) | Pull requests: read/write; Issues: write; Metadata: read (collaborator permissions) | None |
| Eyes reaction on picked-up feedback (Unverified) | Pull requests: write (review comments, review bodies); Issues: write (conversation comments) | None |
| Issues intake | Issues, Pull requests, Metadata: read | Projects: read if using `--project` |
| Project publisher | Issues: read/write; Metadata: read | Projects: read/write; Members: read where needed for assignees |
| Follow-up filing | Contents: read; Issues: read/write; Metadata: read | Projects: read/write |
| Flake filing | Actions: read; Issues: read/write; Metadata: read | Projects: read/write if using --project |

The poller adds an "eyes" reaction to feedback it picks up for triage or rework (see
[what counts as trusted feedback](runners.md#what-counts-as-trusted-feedback-and-when-it-is-picked-up)). It uses
the GraphQL `addReaction` mutation with `content: EYES` on the comment's node ID: an inline review comment, a review
body, or a conversation comment. Reacting needs Pull requests: write for review comments and review bodies, and Issues:
write for conversation comments, so an installation that already has the Review comments and replies permissions needs
nothing more. The exact permission GitHub checks for the GraphQL mutation, and its behaviour when the App's reaction
already exists (for example after the poller restarts), are **Unverified**. A refused reaction is reported once as a
poll note and does not block rework. Comments by untrusted authors, by the claiming run, and comments covered by an
approval never get a reaction.

Do not grant ruleset bypass to enable automated merges. The poller uses its integration identity;
GitHub must enforce branch rules and the SHA precondition. Live installation merge permission requirements
are **Unverified**; tests simulate PUT outcomes. Automatic merging requires readable current-head
required checks and never uses the poller's unavailable-required-checks fallback.

Reading mergeability requires no additional permissions. Reading `isRequired(pullRequestNumber:)` with an
installation token on a repository with required status checks is **Unverified**. If the read is unavailable,
the poller counts all checks and reports the fallback in poll health.

The poller uses its own installation credentials for branch updates and failed-job reruns. Reruns are limited
to runs of failing required checks, or all failed runs when there are no required checks or the read is
unavailable. A failing non-Actions check that counts toward the head state cannot be rerun and causes rework.

The publisher needs `--assignee LOGIN` with an installation token, because there is no signed-in person.
A GitHub App cannot reach a Project owned by a user account. Use an organisation-owned Project or run that
intake, publisher, follow-ups manager or flakes manager without App configuration, using a person's token with Project access.

## Running on Kubernetes

With the [Helm chart](kubernetes.md), replace the `GH_TOKEN` mapping with these values. The existing Secret
contains the private key, not an installation token. For PostgreSQL also set `database.postgres.asFile: true`.
Use a supporting `image.tag` or `image.digest` (the digest takes precedence).

```yaml
extraEnv:
  - name: METRONOME_GITHUB_APP_ID
    value: "123"
secretFiles:
  - name: METRONOME_GITHUB_APP_PRIVATE_KEY
    secretName: metronome-github
    key: app-key
```

Metronome refreshes installation tokens for the loops. Give an App publisher `--assignee pat`.
Optionally add `METRONOME_GITHUB_APP_INSTALLATION_ID` to `extraEnv` to limit the instance to one installation.

## Criteria revision synchronization

Owner-only `criteria revise` records criteria and pending PR work in Metronome; the API never calls GitHub.
`metronome github poll` syncs pending revisions asynchronously against the recorded repository and PR number.
Configured-fork PRs must first match the recorded upstream repository, PR number and pinned fork head.
It waits for complete activity and a known viewer before modifying anything. An intact Metronome-generated
criteria block is rewritten; adopted PRs and hand-edited bodies remain untouched. Each revision receives
one viewer-marker-idempotent comment with its criteria and fenced actor and reason. Rendered source text
is bounded, including for historical oversized revisions, so it fits GitHub comments without sending
mentions. Source marker text is escaped, and these comments are excluded from rework. Failed tracker acknowledgements reuse existing comments;
newer revisions arriving during synchronization remain pending. Merge/drop clear pending work.

PR body updates require Pull requests: write; revision comments use the same documented permissions as
review conversation replies. Live installation permission behavior remains **Unverified**. Missing reads,
capabilities or failed writes leave work pending and appear in poll diagnostics. Revision comments are
still delivered when a body read/write fails or the editor is unavailable. After recovery the poller
reuses the comment, retries body synchronization and acknowledges; it never records a failed body
operation as synchronized. Adopted bodies and successfully read hand-edited bodies can complete with
comments alone. Exact generated-section matching preserves bytes: GitHub web edits that introduce CRLF
line endings can cause comment-only synchronization without editing the body.

`POST /v1/github/criteria-synced` requires a configured instance operator or the resolved `github_poll`
actor; other service actors, item/workstream owners without that role, and run tokens cannot acknowledge.
A standalone poller must use an operator identity when no `github_poll` actor is configured. Existing
signed-in actor-header checks still apply, including on retries. A revision changes only
criteria, unlike a plan amend; it preserves slice status and approval. Merge asks show when their raised
revision is out of date, and prepared MCP merge confirmations must be renewed after an edit.

## Scoped dispatch tokens

Hosted dispatch commands can opt into `github_token.permissions` (see
[configuration](configuration.md#dispatch-github-tokens)). This is separate from
`github_permissions` and the cached intake/manager/publisher read set. Dispatch allows only
`actions`, `contents`, `checks`, `deployments`, `statuses` and `metadata`, each at `read`.
Every local invocation, remote submit and remote status poll, including polling resumed after
restart, mints a fresh token. Dispatch never uses or changes the full/read-only token cache.

The request contains exactly the declared permissions and the run's owner-local bare repository
names. Responses must confirm the declared read permissions, with only optional implicit
`metadata: read`, and `repository_selection: selected` with the complete requested repository
set. Missing, empty, broader, malformed or wrong-owner scope fails closed.
Ambiguous JSON, including duplicate installation-owner or grant fields, is refused.
In installation-limit mode, dispatch first verifies `account.login` from the configured
installation against the requested owner; it never falls back to another installation. These
checks also prevent an identically named repository under another owner from receiving a token.
Other GitHub consumers retain their existing installation-limit behavior.

Minting has a ten-second total budget per invocation across all owners. Each owner gets at most
two token POST attempts, including one possible 404 rediscovery in discovery mode. Transient
transport, 429 and 5xx failures have one retry after one second; 422 has no retry. Discovery's
existing bounded retries share the invocation deadline. Poll pacing and lease renewal remain
independent of minting. No permission escalation or cached-token fallback is attempted.

Tokens arrive only through the [runner environment](runners.md#dispatch-github-tokens), never
in the brief or task record. Delivery is atomic across owners: any failure runs the command
without tokens and sets `METRONOME_GITHUB_TOKEN_ERROR` to a one-line, secret-free reason.
Known tokens are redacted from output and refused in submitted artifacts; the runner retains
protection for expired invocation tokens until its output and artifacts have been handled.
Commands must never print or persist credentials. Live GHES behavior remains unverified.

Hosted dispatch commits only SHA-256 fingerprints and token byte lengths to private run state
before delivering each credential. Recovery reloads those fingerprints before status polling, so
opaque tokens from earlier submit or poll invocations remain redacted and cannot be submitted as
artifacts, even after expiry. Raw credentials are never persisted. Fingerprints are omitted from
public run, board and event responses; recording and recovery are in-process dispatcher operations.
If fingerprint recording fails, token delivery fails atomically through `METRONOME_GITHUB_TOKEN_ERROR`.
If protection could not be initialized, the remote task cannot be recorded as resumable.

The new `dispatch_tokens_recorded` event is forward-only: back up before enabling this feature,
upgrade readers before the active service, and restore the pre-upgrade backup for rollback to an
older binary. Drain older opted-in remote runs first. Recovery refuses opted-in historical runs
without the protection marker; stop their remote task and drop/reclaim the run.
