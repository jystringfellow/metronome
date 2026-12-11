import type { Board, CriteriaChange, Gate, SkillPin, Subject } from './api';
import { lookupBoard, planGateText, skillRef, stages, subjectItem, type Lookup } from './derive';

type EventData = Partial<CriteriaChange> & {
  actor?: string; requester?: string; collaborators?: string[]; dropped_items?: string[]; handoff_id?: string; previous_assignment?: { runner: string; by: string } | null;
 hold?: import('./api').AutoMergeHold; veto?: import('./api').AutoMergeVeto; approved_by?: string; approved_kind?: string;
  restored?: { runner: string; by: string } | null;
  answer?: string; approver?: string; ask?: string; branch?: string; by?: string; claimed_by?: string;
  flag_id?: string; head_sha?: string; item_id?: string; note?: string; notice_id?: string; outcome?: string;
  owner?: string; previous?: string; publisher?: string; question?: string; reason?: string; repo?: string;
  run_id?: string; runner?: string; runner_id?: string; signoff?: boolean; slice_id?: string; source?: string;
  summary?: string; trigger?: string; workstream?: string;
  subject?: Subject; flags?: string[]; groups?: string[]; slices?: unknown[]; slice_ids?: string[];
  gate?: Gate; limits?: Record<string, number>; success?: boolean; number?: number;
  tier?: number; confirmed_tier?: number; dropped_slices?: string[];
  name?: string; pin?: SkillPin; skill_pin?: SkillPin; old_commit?: string; new_commit?: string;
};
export type BoardEvent = { id: string; seq: number; at: string; actor?: string; type: string; data?: EventData };
export type EventState = {
  recent: BoardEvent[]; pending: BoardEvent[]; activity: Map<string, BoardEvent>;
  index: { runs: Map<string | undefined, string | undefined>; planRuns: Map<string | undefined, string | undefined>;
    releaseRuns: Map<string | undefined, string | undefined>; flags: Map<string | undefined, { subject?: Subject; ask?: string }> };
};
const pageSize = 500;
export const eventLimit = 300;
export function emptyEvents(): EventState {
  return { recent: [], pending: [], activity: new Map(),
    index: { runs: new Map(), planRuns: new Map(), releaseRuns: new Map(), flags: new Map() } };
}

export function eventPlacement(event: BoardEvent, lookup: Lookup) {
  const data = event.data || {};
  const subject = (event.type === 'criteria_revised' ? data.target : undefined) || data.subject || lookup.flags.get(data.flag_id)?.subject;
  const sliceID = data.slice_id || lookup.runs.get(data.run_id) || (subject?.kind === 'slice' ? subject.id : undefined);
  const item = lookup.items.get(data.item_id) || lookup.items.get(lookup.planRuns.get(data.run_id)) || lookup.items.get(lookup.releaseRuns.get(data.run_id)) || lookup.items.get(lookup.slices.get(sliceID)?.item_id) || subjectItem(subject, lookup);
  return {workstream: data.workstream || item?.workstream || lookup.slices.get(sliceID)?.workstream, item};
}

export function eventSentence(event: BoardEvent, lookup: Lookup) {
  const data = event.data || {};
  const actor = event.actor || (event.type === 'criteria_revised' ? data.actor : undefined) || 'Metronome';
  const item = lookup.items.get(data.item_id);
  const name = item ? `${item.ref} “${item.title}”` : data.item_id;
  const slice = data.slice_id;
  const run = data.run_id;
  const ws = data.workstream || item?.workstream;
  const flag = data.flag_id;
  let text;
  if (name) {
    switch (event.type) {
      case 'item_added': text = `${actor} added ${name}${ws ? ` to ${ws}` : ''}`; break;
      case 'item_updated': text = `${name} was updated from the source`; break;
      case 'item_owner_changed':
        text = data.owner === data.previous
          ? `the source now names ${data.owner} as owner of ${name}`
          : `${data.source ? 'the source' : actor} changed the owner of ${name} from ${data.previous} to ${data.owner}`;
        if (data.flags?.length) text += `; moved ${data.flags.length} ${data.flags.length === 1 ? 'ask' : 'asks'}`;
        break;
      case 'item_assigned': text = `${actor} assigned ${name} to runner ${data.runner}`; break;
      case 'item_unassigned': text = `${actor} unassigned ${name}`; break;
      case 'item_handed_off': text = `${actor} handed off ${name} to runner ${data.runner} as ${data.handoff_id}`; break;
      case 'item_handoff_taken_back': text = `${actor} took back handoff ${data.handoff_id} for ${name}`; break;
      case 'item_shelved': text = `${name} was shelved${data.reason ? `: ${data.claimed_by ? `claimed by ${data.claimed_by} in the source` : data.reason === 'missing' ? 'no longer in the source' : data.reason.replaceAll('_', ' ')}` : ''}`; break;
      case 'item_restored': text = `${name} returned to Ready`; break;
      case 'plan_started': text = `${actor} started planning ${name}`; break;
      case 'plan_claimed': text = `${data.runner_id} claimed ${name} for planning as run ${run}`; break;
      case 'plan_proposed': if (Array.isArray(data.slices) && data.approver) text = data.runner_id
        ? `${data.slices.length} slices for ${name} proposed by runner ${data.runner_id}, launched by ${actor}, under run ${run} for ${data.approver} to approve`
        : `${actor} proposed ${data.slices.length} slices for ${name}${run ? ` under run ${run}` : ''} for ${data.approver} to approve`; break;
      case 'plan_approved': if (Array.isArray(data.slice_ids) && Number.isInteger(data.confirmed_tier)) text = lookup.automaticApprovals.has(event.id) ?
        `The plan for ${name} was approved automatically by the workstream's plan gate at tier ${data.confirmed_tier}: ${data.slice_ids.join(', ')}` :
        `${actor} approved the plan for ${name} at tier ${data.confirmed_tier}: ${data.slice_ids.join(', ')}`; break;
      case 'plan_auto_approved': text = `Plan for ${name} approved automatically by the workstream's plan gate (${planGateText(data.gate)}) at tier ${data.tier}`; break;
      case 'plan_sent_back': text = `${actor} sent the plan for ${name} back to planning: “${data.reason}”`; break;
      case 'plan_declined': text = `${actor} declined the plan for ${name}: “${data.reason}”`; break;
      case 'plan_decided': text = `${actor} recorded decision answers for ${name}`; break;
      case 'amend_queued': text = `An amend was queued for ${name}`; break;
      case 'amend_started': text = `${actor} started an amend for ${name}`; break;
      case 'amend_proposed': text = `${actor} proposed an amend for ${name}`; break;
      case 'amend_approved': text = `${actor} approved the amend for ${name}`; break;
      case 'amend_declined': text = `${actor} declined the amend for ${name}: “${data.reason}”`; break;
      case 'amend_parked': text = `The amend for ${name} was parked: “${data.reason}”`; break;
      case 'amend_cancelled': text = `The amend for ${name} was cancelled`; break;
      case 'plan_dropped': text = `${actor} dropped the plan for ${name}`; break;
      case 'item_parked': text = `${name} went back to the front of Ready`; break;
      case 'item_awaits_release': text = `${name} is awaiting release`; break;
      case 'release_slot_taken': text = `${name} took a Release slot`; break;
      case 'release_claimed': text = `${data.runner_id} claimed ${name} for release as run ${run}`; break;
      case 'release_reported': text = data.outcome === 'failed' ? `Release of ${name} failed: ${data.reason}` : `${actor} reported release of ${name}: ${data.summary}`; break;
      case 'item_dropped': text = `${actor} dropped ${name}${data.dropped_slices?.length ? `; dropped slices: ${data.dropped_slices.join(', ')}` : ''}`; break;
      case 'item_done': text = `${name} is done`; break;
      case 'release_done': text = `${actor} ${data.signoff ? 'signed off on' : 'completed'} release for ${name}`; break;
    }
  }
  if (slice) {
    switch (event.type) {
      case 'auto_merge_hold_started': text = `${slice} started an auto-merge hold until ${data.hold?.expires_at}${data.hold?.approvals?.length ? `; approved by ${data.hold.approvals.map(a => `${a.by} (${a.kind})`).join(', ')}` : ''}`; break;
      case 'auto_merge_hold_cancelled': text = `${slice} cancelled its auto-merge hold: ${data.reason}`; break;
      case 'auto_merge_hold_expired': text = `${slice} auto-merge hold expired; merge manually`; break;
      case 'auto_merge_vetoed': text = `${actor} vetoed auto-merge for ${slice}: ${data.veto?.reason}`; break;
      case 'auto_merge_veto_cleared': text = `${actor} cleared the auto-merge veto for ${slice}`; break;
      case 'auto_merge_attempted': text = `${slice} attempted auto-merge${data.approved_by ? ` approved by ${data.approved_by} (${data.approved_kind})` : ''}`; break;
      case 'auto_merge_merged':
      case 'auto_merge_completed': text = `${slice} merged automatically${data.approved_by ? ` approved by ${data.approved_by} (${data.approved_kind})` : ''}`; break;
      case 'slice_dropped': text = `${actor} dropped ${slice}${data.reason ? `: ${data.reason}` : ''}`; break;
      case 'slice_claimed': if (run && data.runner_id) text = `${data.runner_id} claimed ${slice} as run ${run}`; break;
      case 'slice_parked': text = `${slice} was parked`; break;
      case 'pr_opened': if (data.repo && data.number) text = `${actor} recorded PR ${data.repo}#${data.number} for ${slice}`; break;
      case 'checks_completed': if (typeof data.success === 'boolean' && data.head_sha) text = `Checks ${data.success ? 'passed' : 'failed'} for ${slice} at ${data.head_sha.slice(0, 7)}`; break;
      case 'pr_ready_for_review': text = `${slice} is ready for review`; break;
      case 'rework_fixed': if (data.head_sha) text = `${slice} is back in review at ${data.head_sha.slice(0, 7)}${data.by ? `, pushed by ${data.by}` : ''}`; break;
      case 'rework_merged': if (data.head_sha) text = `${slice} is back in review at ${data.head_sha.slice(0, 7)}${data.by ? `, merged by ${data.by}` : ''}`; break;
      case 'pr_approved': if (data.by && data.head_sha) text = `${data.by} approved ${slice} at ${data.head_sha.slice(0, 7)}`; break;
      case 'approval_withdrawn': text = `Approval was withdrawn for ${slice}`; break;
      case 'pr_changes_requested': if (data.by) text = `${data.by} requested changes on ${slice}`; break;
      case 'review_rework_requested': text = `${slice} needs review rework (${data.trigger})`; break;
      case 'review_replies_submitted': text = `Review replies submitted for ${slice}`; break;
      case 'review_replies_posted': text = `Review replies posted for ${slice}`; break;
      case 'pr_merged': text = `${slice} was merged${data.approved_by ? ` automatically; approved by ${data.approved_by} (${data.approved_kind})` : ''}`; break;
    }
  }
  switch (event.type) {
    case 'criteria_revised': if (data.target?.id && data.revision !== undefined) text = `${actor} revised criteria for ${data.target.id} to revision ${data.revision}${data.reason ? `: ${data.reason}` : ''}`; break;
    case 'workstream_archived': text = `${actor} archived workstream ${data.workstream}; dropped items: ${data.dropped_items?.join(', ') || 'none'}`; break;
    case 'workstream_unarchived': text = `${actor} unarchived workstream ${data.workstream}`; break;
    case 'workstream_owner_added': text = `${actor} added ${data.actor} as an owner of ${ws}`; break;
    case 'workstream_owner_removed': text = `${actor} removed ${data.actor} as an owner of ${ws}`; break;
    case 'workstream_collaborator_added': text = `${actor} added ${data.actor} as a collaborator of ${ws}`; break;
    case 'workstream_collaborator_removed': text = `${actor} removed ${data.actor} as a collaborator of ${ws}`; break;
    case 'workstream_collaborators_seeded': text = `${actor} seeded collaborators of ${ws}: ${(data.collaborators ?? []).join(', ') || 'none'}`; break;
    case 'workstream_access_requested': text = `${data.requester} requested collaborator access to ${ws}`; break;
    case 'workstream_access_approved': text = `${actor} approved ${data.requester} as a collaborator of ${ws}`; break;
    case 'workstream_access_declined': text = `${actor} declined ${data.requester}'s access request for ${ws}`; break;
    case 'workstream_access_withdrawn': text = `${data.requester} withdrew their access request for ${ws}`; break;
    case 'workstream_created': if (ws) text = `${actor} created workstream ${ws}`; break;
    case 'workstream_groups_set': if (ws) text = data.groups?.length ? `${actor} set groups for ${ws}: ${data.groups.join(', ')}` : `${actor} cleared groups for ${ws}`; break;
    case 'workstream_review_set': if (ws) text = `${actor} set review triggers for ${ws}`; break;
    case 'workstream_plan_gate_set': if (ws) text = `${actor} set the plan gate for ${ws} to ${planGateText(data.gate)}`; break;
    case 'workstream_limits_set': if (ws && data.limits) text = `${actor} set ${ws} limits: ${stages.map(stage => `${stage.toLowerCase()} ${data.limits?.[stage.toLowerCase()]}`).join(', ')}`; break;
    case 'flag_raised': if (data.subject?.id && data.owner && data.question) text = data.ask === 'auto_merge_hold' ? `${data.subject.id} entered an auto-merge hold; ${data.owner} may veto` : data.ask === 'merge' ?
      `${data.subject.id} ready to merge, asked ${data.owner}` : data.ask === 'review' ? `${data.subject.id} ready for human review, asked ${data.owner}` :
      `${actor} asked ${data.owner} to ${data.ask || 'answer'} on ${data.subject.id}: “${data.question}”`; break;
    case 'flag_resolved': if (flag && data.answer !== undefined) {
      const raised = lookup.flags.get(flag);
      text = raised?.ask === 'auto_merge_hold' || raised?.ask === 'merge' || raised?.ask === 'review' || raised?.ask === 'reply' ? `${raised.subject?.id} ${raised.ask} ask closed: ${data.answer}` : `${actor} answered ${flag}: “${data.answer}”`;
    } break;
    case 'flag_timed_out': if (flag) text = `${flag} timed out`; break;
    case 'heartbeat': if (run) text = data.note ? `${run} checked in: ${data.note}` : `${run} renewed its lease`; break;
    case 'run_closed': if (run) {
      const reasons = {flagged: 'paused for an ask', submitted: `was submitted${data.branch ? ` on branch ${data.branch}` : ''}`, released: 'was dropped', lease_expired: 'lease expired', proposed: 'proposed a plan', reported: 'reported a release outcome', superseded: 'was superseded', slice_dropped: 'stopped because its slice was dropped'};
      const reason = reasons[data.reason as keyof typeof reasons];
      if (reason) text = `${run} ${reason}`;
    } break;
    case 'skill_registered': if (data.name && data.pin?.commit) text = `${actor} registered skill ${data.name} at ${skillRef(data.pin)}`; break;
    case 'skill_updated': if (data.name && data.pin?.commit) text = `${actor} updated skill ${data.name}${data.old_commit ? ` from ${data.old_commit.slice(0, 12)}` : ''} to ${skillRef(data.pin)}`; break;
    case 'skill_removed': if (data.name) text = `${actor} removed skill ${data.name}${data.pin?.commit ? ` (was ${skillRef(data.pin)})` : ''}`; break;
    case 'skill_fetch_failed': if (data.skill_pin?.commit) text = `Skill ${data.skill_pin.name} at ${skillRef(data.skill_pin)} could not be delivered${data.reason ? `: ${data.reason}` : ''}`; break;
    case 'publisher_advanced': if (ws && data.publisher) text = `${actor} advanced publisher ${data.publisher} in ${ws}`; break;
  }
  if (text && ['item_done', 'release_done'].includes(event.type) && data.dropped_slices?.length) text += `; dropped slices: ${data.dropped_slices.join(', ')}`;
  text = text || `${actor} recorded ${event.type.replaceAll('_', ' ')}`;
  return text.length > 140 ? `${text.slice(0, 139)}…` : text;
}

type PeopleRole = 'owner' | 'collaborator';
const addedRole: Record<string, PeopleRole> = { workstream_owner_added: 'owner', workstream_collaborator_added: 'collaborator' };
const removedRole: Record<string, PeopleRole> = { workstream_owner_removed: 'owner', workstream_collaborator_removed: 'collaborator' };

// A role change is two events (add the new role, remove the old); collapse an adjacent pair by the same actor on the
// same person into one "changed NAME from X to Y". hide marks the removal to drop; text keys the line by the add.
export function roleChangeFeed(events: BoardEvent[]): { hide: Set<string>; text: Map<string, string> } {
  const hide = new Set<string>();
  const text = new Map<string, string>();
  for (let i = 0; i + 1 < events.length; i++) {
    const add = events[i];
    const remove = events[i + 1];
    const to = addedRole[add.type];
    const from = removedRole[remove.type];
    if (!to || !from || to === from) continue;
    const person = add.data?.actor;
    if (!person || person !== remove.data?.actor) continue;
    if (add.data?.workstream !== remove.data?.workstream) continue;
    if (add.actor !== remove.actor) continue;
    hide.add(remove.id);
    text.set(add.id, `${add.actor || 'Metronome'} changed ${person} from ${from} to ${to}`);
  }
  return { hide, text };
}

export type AddedBy = { by: string; at: string };

const otherRole = (role: PeopleRole): PeopleRole => role === 'owner' ? 'collaborator' : 'owner';

// The add that brought the person into the workstream for their current membership, or undefined when the events do
// not record it. A role first seen being removed, or held now with no event for it, was held from before the window.
export function addedBy(events: BoardEvent[], workstream: string, person: { actor: string; owner?: boolean; collaborator?: boolean }): AddedBy | undefined {
  const held: Partial<Record<PeopleRole, boolean>> = {};
  let added: AddedBy | undefined;
  for (const event of events) {
    if (event.data?.workstream !== workstream || event.data?.actor !== person.actor) continue;
    const gained = addedRole[event.type];
    const lost = removedRole[event.type];
    if (gained) {
      if (held[gained]) continue;
      held[gained] = true;
      if (held[otherRole(gained)]) continue;
      added = event.actor ? { by: event.actor, at: event.at } : undefined;
    } else if (lost) {
      const unseen = held[lost] === undefined;
      held[lost] = false;
      if (unseen || !held[otherRole(lost)]) added = undefined;
    }
  }
  if (!!person.owner !== !!held.owner || !!person.collaborator !== !!held.collaborator) return undefined;
  return added;
}

export async function readEvents(board: Board, previous: EventState, eventPage: (after: number, limit: number) => Promise<BoardEvent[]>): Promise<EventState> {
  const { recent, index: eventIndex, activity: lastActivity, pending: pendingEvents } = previous;
  let events = recent.slice();
  let last = events.at(-1);
  let reset = false;
  if (last) {
    const anchor = (await eventPage(last.seq - 1, 1))[0];
    if (!anchor || anchor.seq !== last.seq || anchor.id !== last.id) {
      events = [];
      last = undefined;
      reset = true;
    }
  }
  const index = {runs: new Map(reset ? [] : eventIndex.runs), planRuns: new Map(reset ? [] : eventIndex.planRuns),
    releaseRuns: new Map(reset ? [] : eventIndex.releaseRuns),
    flags: new Map(reset ? [] : eventIndex.flags)};
  for (const run of board.runs) index.runs.set(run.id, run.slice_id);
  for (const run of board.plan_runs || []) index.planRuns.set(run.id, run.item_id);
  for (const run of board.release_runs || []) index.releaseRuns.set(run.id, run.item_id);
  for (const flag of board.flags) index.flags.set(flag.id, flag);
  const lookup = lookupBoard(board, { ...emptyEvents(), index });
  const activity = new Map(reset ? [] : lastActivity);
  let pending: BoardEvent[] = [];
  function place(page: BoardEvent[]) {
    for (const event of page) {
      const data = event.data || {};
      if (event.type === 'slice_claimed') index.runs.set(data.run_id, data.slice_id);
      if (event.type === 'plan_claimed') index.planRuns.set(data.run_id, data.item_id);
      if (event.type === 'release_claimed') index.releaseRuns.set(data.run_id, data.item_id);
      if (event.type === 'flag_raised') index.flags.set(data.flag_id, { subject: data.subject, ask: data.ask });
      const {workstream} = eventPlacement(event, lookup);
      if (workstream) {
        if (!activity.has(workstream) || event.seq > (activity.get(workstream)?.seq ?? 0)) activity.set(workstream, event);
      } else if (data.item_id || data.slice_id || data.run_id || data.subject || (event.type === 'criteria_revised' && data.target) || data.flag_id) pending.push(event);
    }
    pending = pending.slice(-eventLimit);
  }
  if (!reset) place(pendingEvents);
  let after = last ? last.seq : 0;
  while (true) {
    const page = await eventPage(after, pageSize);
    if (page.some((event, index) => event.seq <= (index ? page[index - 1].seq : after))) throw new Error('Event sequence changed; retrying');
    place(page);
    events = events.concat(page).slice(-eventLimit);
    if (page.length < pageSize) return {recent: events, index, activity, pending};
    after = page[page.length - 1].seq;
  }
}
