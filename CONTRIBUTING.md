# Contributing to Metronome

Metronome is built with Metronome. Work starts as a GitHub issue in the backlog project. Whoever picks it up runs
it through their own local Metronome instance and a runner of their choice. There is no shared hosted board: each
contributor's instance reads the backlog, claims what it takes, and coordinates with other instances through the
issue.

```
issue ─▶ backlog project (Ready, ranked) ─▶ your instance: intake ─▶ plan ─▶ execute ─▶ PR ─▶ review ─▶ merge ─▶ release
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
- **Labels:** `metronome`, and `tier:0` to `tier:3` for the risk you expect. Higher tiers get more scrutiny: the
  workstream's plan gate decides which plans need a person's approval, and tier 2 and 3 releases need a sign-off.
- **Dependencies:** add a standalone `After: #N` line for each issue that must finish first, and a `PR: OWNER/NAME#N`
  line for an existing PR that this work should adopt.
- **Refs:** the item's ref is the issue itself (`jystringfellow/metronome#N`). Don't add a `Metronome:` line to new
  issues. Older issues carry `Metronome: MET-NN` lines, which stay because other items refer to them.

See [GitHub Issues intake](docs/intake.md#built-in-github-issues) for exactly how an issue maps to a backlog item.

## 2. Ready

The maintainer adds the issue to the [backlog project](https://github.com/users/jystringfellow/projects/1), sets its
Status to Ready and gives it a Rank: lower ranks are worked sooner. Only Ready issues are picked up. Ask in the issue
if you think one should be Ready or ranked differently.

## 3. Run your instance

Build Metronome and run an instance with your own instance name, here `laptop-pat`. The `--instance` name marks your
claims, so pick one that is unique among contributors.

```sh
go build -o metronome ./cmd/metronome
./metronome serve --db metronome.db &
./metronome workstream create default
./metronome intake --workstream default --every 10m -- \
  ./metronome github issues --repo jystringfellow/metronome --project jystringfellow/1 --rank-field Rank \
  --owner YOUR_LOGIN --instance laptop-pat --plan
./metronome publish --workstream default --name github --every 1m -- \
  ./metronome github publish --project jystringfellow/1 --instance laptop-pat
./metronome --as github github poll --every 1m
```

When your instance starts work on an issue, the publisher labels it `metronome:claimed:laptop-pat`, and other
instances skip issues claimed by someone else. Claims are read on each intake round, not held as a lock, so two
instances can occasionally start the same issue in the same window. If you find another PR for your issue, the
second one to open drops its run and says so on the issue.

Set the workstream's limits to what your machine and attention can carry, for example
`./metronome workstream set default --execute 2 --review 4`. See [docs/configuration.md](docs/configuration.md) and
[docs/intake.md](docs/intake.md) for the rest.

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

- **Branches live in this repository.** Metronome opens PRs from branches in `jystringfellow/metronome` and does not
  adopt PRs from forks yet, so contributing through Metronome currently needs write access.
  [#248](https://github.com/jystringfellow/metronome/issues/248) tracks working from a fork.
- **PR descriptions:** record the PR's decisions under a Decisions heading and its open questions under an Open
  questions heading, as [AGENTS.md](AGENTS.md) asks. If behaviour changes, update SPEC.md and the docs in the same PR.
- **Checks:** CI must pass on every job. Format with the Go version in `go.mod`, and run `go vet ./...` and the
  tests for what you changed. [README.md](README.md#developing) covers the board UI and browser tests.
- **Rework:** to send a slice back to its runner, request changes or put `/metronome fix` on the first line of a
  review or comment. Plain comments do not start rework.
- **Merging:** the maintainer reviews, approves and merges.

### Hand-written PRs

Changes written by hand are welcome too. Open an issue first. Then push a branch to this repository, open the PR
and link it to the issue with a closing reference (`Fixes #N`) or a `PR:` line in the issue. Metronome adopts the
PR and tracks it through review like any other slice. PRs from forks are reviewed by hand until #248 lands.

## 6. Release

Tier 0 and 1 items are done when they merge. Tier 2 and 3 items wait in Release until a release runner reports
that a deployment contains their merges, and the owner signs off. The maintainer's instance runs releases. Your
instance can treat a merged slice as finished.
