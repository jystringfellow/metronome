# Working on Metronome

Metronome is a control plane for AI-driven delivery work: claims, leases, WIP limits, human asks and gate
evidence. SPEC.md is the design. DECISIONS.md is a frozen history of earlier decisions: read it for context, but
do not add to it.

## How to work

- If Metronome handed you work through a claim or `metronome run`, follow [docs/runners.md](docs/runners.md).
- Run the local checks in [Before you push](CONTRIBUTING.md#before-you-push).
- Do not guess at anything SPEC.md marks Open or Unverified. Ask the maintainer.
- When a decision changes how Metronome behaves, update SPEC.md and the docs where that behaviour is described,
  in the same PR.
- Write every PR description from the [pull request template](.github/PULL_REQUEST_TEMPLATE.md), keeping all its
  headings, and tick exactly one Security Impact option, documenting the impact when it is not "no impact".
- Record the PR's other decisions in its description under a Decisions heading, and its open questions under an
  Open questions heading. Ask the maintainer about any question that blocks the work.
- Keep the principles in SPEC.md section 1 intact: agents propose and the tracker decides, rules decide approvals,
  authored beats generated, and incomplete is never clean.

## Code comments

Write code that communicates its behavior through clear naming, structure, types, and tests. Do not add code
comments by default.

- Use a test to document surprising or non-obvious behavior whenever practical.
- Add a code comment only when the code cannot reasonably make an essential constraint or behavior clear on its own.
- Keep necessary comments brief, precise, and limited to the code they directly describe.
- Comments must describe the code as it exists now.
- Never use comments to discuss previous implementations, removed behavior, migrations from an older approach,
  anticipated changes, or future states.
- Do not add narrative comments that merely restate the code.
- Do not add comments to explain a change made in the current task or PR.
- Avoid TODO/FIXME comments; track future work outside the code instead.
- Treat docstrings and documentation comments as code comments for these purposes, except where they are required for
  a public API, generated documentation, or tooling.
- Build constraints (`//go:build`) and compiler directives are not comments for this rule.

## Keep it generic

This repository is public, and anything in it, including its history, PR descriptions and review comments, stays
public. Write about the people and organisations who use Metronome only in general terms.

- Never name a user's or employer's company or team, or a private repository, internal host, internal service or
  internal tool, in code, tests, docs, examples, commit messages, PR descriptions, review comments or branch names.
  Public products and projects, such as GitHub, kapellmeister or scoring-stage, are fine to name.
- Describe an integration by its role, such as "a rules-gated approver" or "a context service", not by a private
  product's name. Organisation-specific adapters belong in a private repository.
- In tests and examples, use neutral names: `acme`, `example`, `team`, and hosts under `example.com`.
