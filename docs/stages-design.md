# Stages, rollout and watchers: design

Status: proposal for discussion. Nothing here is implemented. It extends the stage list in [SPEC.md](../SPEC.md) and the runner contract in [runners.md](runners.md).

## The line

Work moves through a fixed vocabulary of stages. Each workstream chooses which stages are on.

```
Backlog -> Refine -> Plan -> Execute -> Test -> Review -> Deploy -> Release
                                                                     |
Watchers (always on) -> findings, rollout results, flag cleanups -> back to Backlog
```

| Stage | Question it answers | Actor | Exit gate |
|---|---|---|---|
| Backlog | What could we do, in what order? | intake connectors, watchers, a prioritizer | ranked item with a recorded reason |
| Refine | Should we do this, and in what shape? | agent, then a person above a tier | go, no-go or not yet; testable acceptance criteria; owner and tier |
| Plan | How, in which slices? | planner agent | approved plan (auto below the plan-gate tier) |
| Execute | Build it, with its own tests | builder agents | slices submitted with evidence |
| Test | Does it meet the criteria, checked blind? | a verifier that sees only the criteria and the running change | each criterion has evidence, or a failure with a reason |
| Review | Is it good and approved to merge? | PR review, then a person above a tier | approved and merged |
| Deploy | Is the merged change healthy in production? | a deploy watcher | verdict on the build that carries the change |
| Release | Is it exposed to customers safely? | rollout steps | fully rolled out, flag cleanup filed |

Monitoring is not a stage. See Watchers.

## Which stages run

- Plan, Execute and Review are on in every workstream. Deploy is on for anything that ships.
- Refine, Test and Release are optional per workstream. A workstream lists the stages it uses; a stage that is not listed does not exist for it, so it holds no slot and creates no run.
- An item can also skip an optional stage by rule: for example Test only for items with user-facing criteria, Refine only above a tier, Release only when the plan has a rollout. A skipped stage is recorded on the item as `skipped` with the rule that skipped it.
- Review still needs evidence for each acceptance criterion, whether it came from Test, CI or the builder.
- Today's board is the preset `plan, execute, review, release`. A fuller preset adds `refine`, `test` and `deploy`.

## Refine

Refine produces a decision, not a plan. It does four things:

1. Decides go, no-go or not yet. It catches duplicates, work already shipped and work that is blocked.
2. Turns a vague item into testable acceptance criteria with an owner and a tier.
3. Records scope and risk at a high level: size, services touched, dependencies, whether a design or human decision is needed. The planner starts from that shape.
4. Feeds ranking with cheap signals such as usage, incident links and age.

Below a tier, Refine accepts automatically. Above it, a person agrees the intent.

## Test and Review

Builders run tests as part of Execute; that is not a stage. Test is a separate, blind verification. A fresh agent receives the acceptance criteria and the running change and none of the implementer's reasoning, tries to break the work, and records evidence for each criterion. It adds latency and cost, and it overlaps CI, so it is optional and aimed at user-facing or risky work. Review remains the human-facing gate: code review, acceptance and the merge decision.

## Deploy and Release

Deploy covers one build reaching production: pipeline stages, canary, rollback and health. One deploy usually carries several merged items, so the deploy watcher reports a verdict for the build, and every item in that build records the same evidence.

Release is exposure to customers: flags, audiences and stages. It is a separate event from deploy, because code can ship dark and be turned on later.

### Rollout plans

A rollout is not a slice. Slices are code changes that go through Execute and Review; a rollout changes no code. The plan for an item with a flag includes a rollout plan:

- the flag or switch,
- the audiences in order, for example internal, 5%, 25%, everyone,
- a health check and an observation window at each step,
- what rollback means.

Release runs the plan step by step. Each step advances automatically when its health check holds, or waits for a person at higher tiers, and records evidence. A rollout can last days, so an item that is rolling out does not hold a Release slot while it waits; a timer or event wakes it.

### Several items, one release

When several items ship one feature, the rollout belongs to the feature, not to the last item to merge. The planner creates a rollout item with those items as predecessors. It becomes ready when every predecessor is deployed and verified. The predecessors are done at Deploy; the rollout item is done when exposure reaches 100%. A single item with its own flag gets the same rollout item, with one predecessor, so there is one model.

### Flag cleanup

When a rollout reaches 100% and a soak period passes, Metronome files a follow-up item to remove the flag and the old code path. It is ordinary code work and goes through the normal line. An item is complete when it is fully rolled out; the cleanup is tracked separately so flags do not accumulate.

## Watchers

A watcher is a long-running observer of one component or signal. It learns what normal looks like and reports when something is off, including things a threshold alert cannot express. Watchers are intake sources, not a stage:

- A finding enters Backlog as an item with evidence attached, or as an alert to a person, or both.
- Backlog clusters findings about the same component so many findings become one item.
- A pluggable prioritizer ranks Backlog and records a reason. It can be a person, a rule script or a model-backed runner. A person confirms above a tier.
- Rollout results and deploy verdicts can be given to the relevant watcher as context.

## Adapter contract

An adapter connects an existing tool or skill to a stage. It is a runner command plus a small contract.

| Direction | Content |
|---|---|
| Input | the stage brief: item, criteria, repository, pull request, merge commit, rollout plan, links |
| Output | a structured result: verdict (done, failed, needs a person), evidence links, optional ask for the owner, optional follow-up items |
| Waiting | an adapter that must wait returns `waiting` with a wake condition and releases its lease; it does not hold a slot |
| Notifications | the adapter posts nothing itself; Metronome's notifier and publishers post from the result, so every adapter is observable the same way |
| Credentials | declared by the adapter and supplied through stored publishers, not baked in |

The deploy watcher, the blind verifier, the prioritizer and the rollout runner are all adapters of this shape.

## Line view

A view of the line next to the board: sources on one side, stages as stations with queue, work in progress against the limit and average time, a highlighted bottleneck, rollouts that are waiting, and the loop back to Backlog. A failed canary stops the line for that workstream until a person resumes it. A mockup exists; it is worth building only if it proves useful in a pilot.

## Open questions

- Is Test its own stage for every workstream that has a test environment, or only where acceptance is scripted?
- Does Refine replace the planner's research step, or run before it?
- Which tiers auto-accept Refine, and which auto-advance rollout steps?
- Should a stopped line pause claims only for later stations, or for the whole workstream?

## Rollout of this work

1. Stage presets: a per-workstream stage list, per-item skip rules, and a visible skipped state.
2. Deploy and rollout plans in the release brief, including the rollout item and flag cleanup.
3. Backlog clustering and a pluggable prioritizer.
4. The adapter contract and a first deploy-watcher adapter in one workstream.
5. The line view, if the pilot shows it earns its place.
