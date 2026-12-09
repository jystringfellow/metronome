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
- Record the PR's other decisions in its description under a Decisions heading, and its open questions under an
  Open questions heading. Ask the maintainer about any question that blocks the work.
- Keep the principles in SPEC.md section 1 intact: agents propose and the tracker decides, rules decide approvals,
  authored beats generated, and incomplete is never clean.

## Keep it generic

This repository is public, and anything in it, including its history, PR descriptions and review comments, stays
public. Write about the people and organisations who use Metronome only in general terms.

- Never name a user's or employer's company or team, or a private repository, internal host, internal service or
  internal tool, in code, tests, docs, examples, commit messages, PR descriptions, review comments or branch names.
  Public products and projects, such as GitHub, kapellmeister or scoring-stage, are fine to name.
- Describe an integration by its role, such as "a rules-gated approver" or "a context service", not by a private
  product's name. Organisation-specific adapters belong in a private repository.
- In tests and examples, use neutral names: `acme`, `example`, `team`, and hosts under `example.com`.
