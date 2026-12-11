import { criteriaAskText } from './criteria';
import type { Ask, Item, MergeHold, PR, Slice } from './api';
import { active, canAnswerAsk, canVetoAutoMerge, capacity, duration, leaseState, stageFull, validRepo, type Lookup, type Stage } from './derive';

export function shellArg(value: string) {
  return /^[A-Za-z0-9._@/:+-]+$/.test(value) && !value.endsWith('\n') ? value : `'${value.replaceAll("'", "'\\''")}'`;
}

export function autoMergeHoldText(hold: import('./api').AutoMergeHold, now: number) {
 const seconds = (Date.parse(hold.expires_at) - now) / 1000;
 return `Auto-merge hold · ${seconds > 0 ? `${duration(Math.ceil(seconds))} left` : 'due; awaiting poller for manual merge'} · ${(hold.approvals ?? []).map(approval => `${approval.by} (${approval.kind})`).join(', ')} · auto tiers ${(hold.policy?.auto_tiers ?? []).join(', ')}`;
}

export function mergeHoldText(hold: MergeHold) {
  return `Merge held: waits on #${hold.waits_on_pr}`;
}

export function proposalText(item: Item) {
  const author = item.proposal_runner ? ` · proposed by runner ${item.proposal_runner}, launched by ${item.proposed_by}` : '';
  return `${item.proposal?.length} proposed slices${author} · awaiting ${item.approver || 'approval'}`;
}

export function amendActions(item: Item, actor?: string) {
  const amend = item.amend;
  const namedApprover = amend?.source === 'hand' ? amend.approver : undefined;
  const approver = namedApprover ?? item.owner;
  const selfProposed = !!actor && amend?.source !== 'run' && amend?.proposed_by === actor;
  return {
    approver,
    approve: !!amend?.revision && !!actor && !selfProposed && actor === approver,
    decline: !!amend?.revision && !!actor && !selfProposed && (actor === item.owner || actor === namedApprover),
    needsRecovery: !!amend?.revision && amend.source !== 'run' && amend.proposed_by === item.owner && approver === item.owner,
  };
}

export function nextStep(item: Item, slices: Slice[], flags: Ask[], lookup: Lookup, now: number, actor?: string): [string, string, (string | false)?, PR?, Ask?] {
  const result = nextStepAction(item, slices, flags, lookup, now, actor);
  const vetoed = slices.find(slice => !['merged', 'dropped'].includes(slice.status) && slice.auto_merge_veto);
  if (vetoed?.auto_merge_veto) result[1] = `Auto-merge vetoed: ${vetoed.auto_merge_veto.reason} · ${result[1]}`;
  return result;
}

function nextStepAction(item: Item, slices: Slice[], flags: Ask[], lookup: Lookup, now: number, actor?: string): [string, string, (string | false)?, PR?, Ask?] {
  slices = slices.filter(slice => slice.status !== 'dropped');
  const raised = flags;
  flags = flags.filter(flag => !['dropped', 'merged'].includes(lookup.slices.get(flag.subject.id)?.status ?? ''));
  const id = shellArg(item.id), ws = shellArg(item.workstream), runner = shellArg(item.assignment?.runner || 'NAME');
  const workstream = lookup.workstreams.get(item.workstream);
  const planRun = lookup.openPlans.get(item.id);
  const answerable = flags.find(flag => flag.id !== item.auto_approval?.notice_id && canAnswerAsk(flag));
  const pending = ['executing', 'releasing'].includes(item.status) ? slices.find(slice => slice.release_pending) : undefined;
  if (pending) {
    const run = lookup.openSliceReleases.get(pending.id);
    if (run) return ['', `Release run ${run.id} of slice ${pending.id} is claimed by ${run.runner_id}.`];
    const ask = raised.find(flag => flag.subject.id === pending.id && canAnswerAsk(flag)) ?? answerable;
    if (ask) return [`metronome answer ${shellArg(ask.id)} "ANSWER"`, `Waiting for ${ask.owner} to answer ${ask.id}.`];
    return [`metronome next --stage release --runner ${runner} --item ${id}`, `Claim the release of slice ${pending.id}; its dependents wait on it.`];
  }
  if (item.holds_release && slices.length > 0 && slices.every(slice => slice.status === 'merged')) {
    const manual = `metronome release-done ${id}`;
    const wait = item.release_wait;
    const run = lookup.openReleases.get(item.id);
    if (run) return [manual, wait?.kind === 'run' ? wait.text : `Release run ${run.id} is claimed by ${run.runner_id}.`];
    if (item.release_signoff) return [`metronome answer ${shellArg(item.release_signoff)} "Signed off"`,
      wait?.kind === 'verify' ? wait.text : `Waiting for ${item.owner} to sign off ${item.release_signoff}.`, manual];
    if (answerable && item.last_release?.outcome === 'failed' && answerable.ask === 'decide') {
      return [`metronome answer --choice fix-forward ${shellArg(answerable.id)} "REASON"`,
        `Release failed: ${item.last_release.reason ?? 'no reason given'}. Waiting for ${answerable.owner} to choose on ${answerable.id}: run-again (the default), fix-forward, release-done or drop (metronome answer --choice CHOICE ${shellArg(answerable.id)} "TEXT").`, manual];
    }
    if (answerable) return [`metronome answer ${shellArg(answerable.id)} "ANSWER"`, `Waiting for ${answerable.owner} to answer ${answerable.id}.`, manual];
    return [`metronome next --stage release --runner ${runner} --item ${id}`,
      wait?.kind === 'unclaimed' ? wait.text : 'Waiting for a release runner.', manual];
  }
  slices = slices.filter(slice => slice.status !== 'merged');
  if (answerable) return [`metronome answer ${shellArg(answerable.id)} "ANSWER"`, `Waiting for ${answerable.owner} to respond.`];
  const auto = slices.find(slice => slice.auto_merge_hold);
  if (auto?.auto_merge_hold) return [canVetoAutoMerge(item, auto, workstream, actor) ? `metronome merge veto ${shellArg(auto.id)} --reason TEXT` : '', autoMergeHoldText(auto.auto_merge_hold, now)];
  const ready = slices.find(slice => !slice.merge_hold && slice.merge_ask && slice.pr);
  if (ready?.merge_ask && ready.pr) {
    const ask = ready.merge_ask;
    if (ask.criteria_out_of_date) return ['', `${criteriaAskText(ask)} · Review current criteria for ${ready.pr.repo}#${ready.pr.number}; ${ask.owner} is responsible.`,
      '', ready.pr, ask];
    return ['', `Merge ${ready.pr.repo}#${ready.pr.number}; ready since ${new Date(ask.raised_at ?? 0).toLocaleString()}; ${ask.owner} is responsible.`,
      '', ready.pr, ask];
  }
  const reviewReady = slices.find(slice => slice.review_asks?.length && slice.pr);
  if (reviewReady?.review_asks?.length && reviewReady.pr) {
    const owners = [...new Set(reviewReady.review_asks.map(ask => ask.owner))];
    return ['', `Review ${reviewReady.pr.repo}#${reviewReady.pr.number} on GitHub · ${owners.join(', ')}`, '', reviewReady.pr, reviewReady.review_asks[0]];
  }
  const held = slices.find(slice => slice.merge_hold);
  if (held?.merge_hold) return ['', mergeHoldText(held.merge_hold)];
  if (item.status === 'ready') {
    if (item.prs?.length && !item.earlier_work) return ['', `Waiting for GitHub PR adoption: ${item.prs.join(', ')}.`];
    if (stageFull(workstream, 'Plan')) return ['', `Waiting for Plan capacity (${capacity(workstream, 'Plan')}).`];
    return [`metronome plan start --workstream ${ws} ${id}`, item.earlier_work
      ? 'Start planning this item; its PRs are merged or closed (earlier work).' : 'Start planning this item.',
      !item.assignment && `metronome assign ${id} --runner NAME`];
  }
  if (item.status === 'planning' && item.proposal?.length) return [`metronome plan approve ${id}`, `Plan awaiting ${item.approver || 'its approver'}.`];
  if (item.status === 'planning' && !planRun) return [`metronome next --stage plan --runner ${runner} --item ${id}`, 'Claim the item for planning.'];
  const blockedStages = new Set<Stage>();
  const claimable = slices.find(slice => {
    if (slice.amend_hold || !['queued', 'stalled'].includes(slice.status) || slice.waits_on?.length ||
        slice.waits_on_items?.length || slice.hold_asks?.length || lookup.openRuns.has(slice.id)) return false;
    const executeFull = !slice.holds_execute && stageFull(workstream, 'Execute');
    const reviewFull = !slice.holds_review && stageFull(workstream, 'Review');
    if (executeFull) blockedStages.add('Execute');
    if (reviewFull) blockedStages.add('Review');
    return !executeFull && !reviewFull;
  });
  if (claimable) return [`metronome next --runner ${runner} --slice ${shellArg(claimable.id)}`, 'Claim the next available slice.'];
  if (item.amend?.revision) {
    const amend = amendActions(item, actor);
    const approve = `metronome plan approve ${id} --revision ${item.amend.revision}`;
    const waiting = `Affected slices are held while the amend awaits approval from ${amend.approver}.`;
    if (amend.needsRecovery) {
      const recover = `metronome plan propose ${id} --approver OTHER --slices FILE`;
      if (actor === item.owner) return [recover, 'You proposed this amend without a run token. Replace the proposal and name another approver.'];
      return [actor ? '' : recover, `Affected slices are held until ${item.owner}, the owner, replaces the proposal and names another approver.`];
    }
    if (!actor) return [approve, `${waiting} Only the eligible approver who did not propose without a token can use this command.`];
    return [amend.approve ? approve : '', waiting];
  }
  if (item.amend?.phase === 'queued') {
    if (!item.holds_plan && stageFull(workstream, 'Plan')) return ['', `Amend waiting for Plan capacity (${capacity(workstream, 'Plan')}).`];
    return [`metronome next --stage plan --runner ${runner} --item ${id}`, 'Claim the amend; affected slices are held.'];
  }
  const submitted = slices.find(slice => slice.status === 'submitted' && !slice.pr);
  if (submitted) return [`metronome github pr-opened --slice ${shellArg(submitted.id)} --repo ${validRepo(submitted.repo) ? submitted.repo : 'OWNER/NAME'} --number N --head SHA`, 'Record the opened pull request.'];
  if (blockedStages.size) return ['', `Waiting for capacity: ${[...blockedStages].map(stage => `${stage} (${capacity(workstream, stage)})`).join(', ')}.`];
  const review = slices.find(slice => slice.review_hold) ?? slices.find(slice => ['pr_open', 'in_review', 'approved'].includes(slice.status));
  if (review) {
    const hold = review.review_hold;
    if (hold) {
      const text = hold.kind === 'threads' && hold.threads_current ? `${hold.reason}. ${reviewHoldReleaseHint(workstream?.review?.command)}` :
        hold.kind === 'pending' ? 'Waiting for pending review replies to be posted.' : `Waiting for complete review evidence: ${hold.reason}.`;
      return ['', text, '', review.pr];
    }
    const reviewers = review.approvers?.join(', ');
    const unapproved = slices.filter(slice => slice.id !== review.id && slice.status !== 'approved');
    const dependents = review.status === 'approved' && unapproved.length > 0 && unapproved.every(slice => waitsBehind(slice, review.id, lookup)) ? unapproved.map(slice => slice.id) : [];
    if (review.pr?.checks_green && dependents.length) {
      return ['', `Waiting for the PR to merge; no merge ask while ${dependents.join(', ')} ${dependents.length === 1 ? 'waits' : 'wait'} on it to merge first.`, '', review.pr];
    }
    return ['', !review.pr?.checks_green ? 'Waiting on green checks.' : review.status === 'approved' ? 'Waiting for the PR to merge.' :
      `Waiting on review${reviewers ? ` by ${reviewers}` : ''}.`, '', review.pr];
  }
  if (item.status === 'awaiting_release') return ['', 'Waiting for a Release slot.'];
  const run = planRun || slices.map(slice => lookup.openRuns.get(slice.id)).find(Boolean);
  if (run) {
    const {left} = leaseState(run, now);
    return [`metronome board --workstream ${ws}`, left <= 0 ? `${run.runner_id}'s lease has expired.` :
      `${run.runner_id} is working on it (lease: ${duration(Math.ceil(left))} left).`];
  }
  const droppedWait = slices.find(slice => slice.waits_on?.some(id => lookup.slices.get(id)?.status === 'dropped'));
  if (droppedWait) return ['', `${droppedWait.id} waits on ${droppedWait.waits_on?.map(id => `${id} (${lookup.slices.get(id)?.status ?? 'unknown'})`).join(', ')}; a person must decide how to change the plan.`];
  if (!active(item) || item.status === 'shelved') return ['', `This item is ${item.status}.`];
  return ['', 'Waiting for the remaining dependencies or stage capacity.'];
}

function waitsBehind(slice: Slice, target: string, lookup: Lookup) {
  const seen = new Set<string>();
  const pending = [...(slice.waits_on ?? [])];
  while (pending.length) {
    const id = pending.pop()!;
    if (id === target) return true;
    if (seen.has(id)) continue;
    seen.add(id);
    const dependency = lookup.slices.get(id);
    if (dependency && !['merged', 'dropped'].includes(dependency.status)) pending.push(...(dependency.waits_on ?? []));
  }
  return false;
}

export function reviewHoldReleaseHint(command?: string) {
  return `Reply to or resolve each unanswered review thread on GitHub${command ? `, or post ${command} on the PR` : ''}.`;
}
