# Contributing to Metronome

Metronome is built with Metronome. Work starts as a GitHub issue in the upstream repository. Maintainers may run
a shared instance, and contributors can run their own instances with runners of their choice. The shared instance
is one instance among many: each has a distinct instance name and coordinates claims with the others through
issue labels or opt-in claim comments. Periodic intake snapshots are not a distributed lock.

```
open labelled issue ─▶ intake (optional project rank) ─▶ plan ─▶ execute ─▶ PR ─▶ review ─▶ merge ─▶ release
```

Read [AGENTS.md](AGENTS.md) first. It applies to people and agents alike: [SPEC.md](SPEC.md) is the design, and
everything in this public repository stays public and generic.

## 1. File an issue

Every change starts as an issue, so it can enter the backlog and be planned.

- **Lead with the essentials.** Intake uses the first prose paragraph as the item's intent, condensed to one line
  and capped at 500 characters. Put the whole request in that paragraph. Follow it with Problem and Proposal sections
  as needed.
- **Acceptance criteria:** list them under an `## Acceptance criteria` heading. Planners and reviewers check the
  work against them.
- **Labels:** `metronome` (the default intake label), and `tier:0` to `tier:3` for the risk you expect. Higher tiers
  get more scrutiny: the workstream's plan gate decides which plans need a person's approval, and tier 2 and 3
  releases need a sign-off.
- **Dependencies:** add a standalone `After: #N` line for each issue that must finish first, and a `PR: OWNER/NAME#N`
  line for an existing PR that this work should adopt.
- **Refs:** the item's ref is the issue itself (`playlist-tech/metronome#N`). Don't add a `Metronome:` line to new
  issues. Older issues carry `Metronome: MET-NN` lines, which stay because other items refer to them.

See [GitHub Issues intake](docs/intake.md#built-in-github-issues) for exactly how an issue maps to a backlog item.

## 2. Intake eligibility and rank

Open issues in the selected repository with the configured intake label (`metronome` by default, set by `--label`
or the stored source's `label` parameter) are eligible for intake, subject to foreign claims and normal tracker
rules. Project Status is advisory for people: neither project membership nor Status controls eligibility. To keep
an issue out of sources selecting that label, remove the label; this does not cancel work already held.

Maintainers can rank issues in the [backlog project](https://github.com/orgs/playlist-tech/projects/2). When an
instance selects that project, lower numeric Rank comes first and unranked issues (including issues outside the
project) come last. Equal ranks, or intake without a project, are ordered oldest first, then by issue number.
Ask in the issue if you think it should be labelled or ranked differently.

## 3. Run your instance

Fork the upstream repository on GitHub, clone your fork locally and sign `gh` in as your own
account. Build Metronome with the Go version in `go.mod`. Pick a unique instance name, for example
`laptop-pat`, so other contributors can distinguish your claims.

```sh
go build -o metronome ./cmd/metronome
```

Create `instance.json` using your upstream, fork and GitHub login. This neutral example keeps PRs
against `acme/app` and pushes branches to `pat/app`:

```json
{
  "version": 1,
  "actor": "pat",
  "operators": ["pat"],
  "forks": {"acme/app": "pat/app"},
  "connectors": [{
    "name": "upstream", "kind": "github", "instance": "laptop-pat",
    "repos": ["acme/app"], "projects": ["acme/3"], "assignee": "pat", "publish": true
  }],
  "workstreams": [{
    "name": "default", "owners": ["pat"],
    "review": {"trust": ["sam", "maintainer"]}
  }]
}
```

The explicit reviewer list selects `review.trust: logins` (JSON uses a login array). Replace it with
upstream maintainer logins: contributors may lack permission to read collaborators, so the automatic
write-permission trust check is unsuitable. `publish: true` is your operator authorization for comment
writes. With your own `gh` token, `assignee: pat` also supplies your claim author login without an
`api user` lookup. Comment mode does not assign issues. If using a GitHub App instead, add
`"claim_login": "example-app[bot]"` to the GitHub profile, replacing the value with the App's actual
bot login as shown on its comments. App-backed comment sources require this explicit identity and
pass it to both children as `--claim-login`; `assignee` remains a separate required profile setting.
Use credentials belonging to the configured comment author for publishing and releasing claims.
An unverifiable posted author stops the publisher; follow the [recovery steps](docs/intake.md#github-claim-comments)
before deliberately restarting it.

Start the service in a terminal, then add a stored source from another terminal:

```sh
./metronome serve --db metronome.db --config instance.json
```

```sh
./metronome source add default upstream --command upstream --every 10m \
  --param repo=acme/app --param project=acme/3 --param rank_field=Rank \
  --param owner=pat --param comment_claims=write
./metronome --as github github poll --every 1m
```

For this project's backlog, substitute `playlist-tech/metronome` for `acme/app` and `playlist-tech/2` for
`acme/3` in the profile and source parameters, and use your own fork instead of `pat/app`.
Omit the project/rank parameters (and profile project entry) if you cannot read the project; labelled
issues are then ordered by age. A selected project ranks intake but comment
publishing never changes its Status. The stored source starts its paired publisher automatically.

Claims post `/metronome claim laptop-pat` on the upstream issue without upstream write access;
other instances need `--claim-comments` or a comment-enabled source to observe them. Explicitly dropping
the final held run releases the comment on the next publisher round, and finishing releases it too.
For manual cleanup post `/metronome unclaim laptop-pat` as the same author before removing a source.
See [claim comments](docs/intake.md#github-claim-comments) for abuse handling, legacy drops and the
snapshot race. If duplicate PRs appear, the second opener drops its run and explains on the issue.

Set the workstream's limits to what your machine and attention can carry, for example
`./metronome workstream set default --execute 2 --review 4`. See [configuration](docs/configuration.md)
and [intake](docs/intake.md) for the full setup.

## 4. Bring your own runners

Metronome decides what is worked on and when. How the work is done is up to you. Any command that follows the
[stage contracts](docs/runners.md#stage-contracts) can plan, execute or release:

```sh
./metronome dispatch --stage plan --runner my-planner --workstream default -- ./my-plan-runner
./metronome dispatch --runner my-agent --workstream default --concurrency 2 --open-pr -- ./my-execute-runner
```

Use whatever agent, sandbox or process you like. One option is the combination the maintainer uses:
[kapellmeister](https://github.com/jystringfellow/kapellmeister) ensembles inside
[scoring-stage](https://github.com/jystringfellow/scoring-stage) sandboxes. Your runner must push the branch it
reports, keep each run's checkout separate, and never put a credential in a branch name, note or report.
[docs/runners.md](docs/runners.md) has the full contract, including asks, leases and rework.

## 5. Pull requests and review

- **Branches live upstream or in a configured fork.** Metronome can open and adopt PRs from an instance's
  configured fork. Runners push to the brief's pinned `slice.push_repo`; `--open-pr` opens against
  upstream with head `FORK_OWNER:branch`. Polling tracks upstream checks, review, rework and merge.
- **PR descriptions:** record the PR's decisions under a Decisions heading and its open questions under an Open
  questions heading, as [AGENTS.md](AGENTS.md) asks. If behaviour changes, update SPEC.md and the docs in the same PR.
- **Checks:** run the local checks in [Before you push](#before-you-push). CI must pass on every job.
- **Rework:** to send a slice back to its runner, request changes or put `/metronome fix` on the first line of a
  review or comment. Unresolved trusted comments can queue triage after the quiet period, including on held or approved PRs.
  Triage can be completed with a reasoned reply and does not require a code change.
- **Merging:** the maintainer reviews, approves and merges.

### Before you push

Use the Go version in `go.mod` for these minimal local checks:

- `gofmt -l .` reports nothing.
- `go build ./...` and `go vet ./...` pass.
- `go test ./internal/flow ./internal/api ./internal/github ./internal/instance` passes, extended to include
  every package touched by the change.

CI runs the full suite. Leave the Postgres-backed store tests, browser board tests, Windows build and
`internal/cli` race suite to CI. Every CI job must be green before merge.
[README.md](README.md#developing) covers the board UI and browser tests.

### Hand-written PRs

Changes written by hand are welcome too. Open an issue first. Then push a branch to your configured fork or upstream, open the upstream PR
and link it to the issue with a closing reference (`Fixes #N`) or a `PR:` line in the issue. Metronome adopts the
PR and tracks it through review like any other slice. A contributor's instance can adopt PRs from its configured fork.

## 6. Release

Tier 0 and 1 items are done when they merge. Tier 2 and 3 items wait in Release until a release runner reports
that a deployment contains their merges, and the owner signs off. Maintainers can run releases from a shared
instance. Your contributor instance can treat a merged slice as finished.
