import type { Ask, Board, Gate, Item, Run, SkillPin, Slice, Subject, Workstream } from './api';
import type { BoardEvent, EventState } from './events';
import type { Selection } from './route';
import type { Tone } from './theme';

export const stages = ['Ready', 'Plan', 'Execute', 'Review', 'Release'] as const;
export type Stage = typeof stages[number];
export function groupBy<Value, Key>(values: Value[], keyOf: (value: Value) => Key) {
  const groups = new Map<Key, Value[]>();
  for (const value of values) {
    const key = keyOf(value);
    const group = groups.get(key);
    if (group) group.push(value);
    else groups.set(key, [value]);
  }
  return groups;
}

export function skillRef(pin: SkillPin) {
  let host = '';
  try {
    const url = new URL(pin.source_url);
    if (url.hostname && url.host.toLowerCase() !== 'github.com') host = `${url.host}/`;
  } catch {
    host = '';
  }
  return `${host}${pin.repo}@${pin.commit.slice(0, 12)}`;
}

export function skillText(pin: SkillPin) {
  return `skill ${pin.name} · ${skillRef(pin)}${pin.scripts === 'sandboxed' ? ' · sandboxed' : ''}`;
}

export function lookupBoard(board: Board, events: EventState) {
  const items = new Map<string | undefined, Item>(board.items.map(item => [item.id, item]));
  const slices = new Map(board.slices.map(slice => [slice.id as string | undefined, slice]));
  const bySubject = { items, slices };
  return { ...bySubject, ...events.index, automaticApprovals: automaticPlanApprovals(events.recent),
    workstreams: new Map(board.workstreams.map(stream => [stream.name, stream])),
    itemSlices: groupBy(board.slices, slice => slice.item_id),
    reviewReads: new Map(Object.entries(board.review_reads ?? {})),
    itemFlags: groupBy(board.flags, flag => subjectItem(flag.subject, bySubject)?.id),
    leaseSeconds: board.lease_seconds ?? 0,
    openRuns: new Map(board.runs.map(run => [run.slice_id, run])),
    openPlans: new Map((board.plan_runs ?? []).map(run => [run.item_id, run])),
    openReleases: new Map((board.release_runs ?? []).filter(run => !run.release_slice).map(run => [run.item_id, run])),
    openSliceReleases: new Map((board.release_runs ?? []).filter(run => run.release_slice).map(run => [run.release_slice, run])),
  };
}

export type Lookup = ReturnType<typeof lookupBoard>;
export function subjectItem(subject: Subject | undefined, lookup: {
  items: Map<string | undefined, Item>; slices: Map<string | undefined, Slice>;
}): Item | undefined {
  if (!subject) return;
  return subject.kind === 'item' ? lookup.items.get(subject.id) : lookup.items.get(lookup.slices.get(subject.id)?.item_id);
}

export const active = (item: Item) => !['done', 'dropped'].includes(item.status);
export function canVetoAutoMerge(item: Item, slice: Slice, workstream: Workstream | undefined, actor?: string) {
  return !!actor && active(item) && slice.status === 'approved' && !workstream?.archived &&
    (actor === item.owner || actor === item.approver || !!slice.approvers?.includes(actor) || !!workstream?.owners?.includes(actor));
}

export function canAnswerAsk(ask: Ask) {
  return ask.ask !== 'auto_merge_hold' && ask.ask !== 'merge' && ask.ask !== 'review' && ask.ask !== 'reply' && (ask.ask !== 'approve' || ask.subject.kind !== 'item');
}

export function validRepo(repo?: string) {
  const match = /^([A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)\/([A-Za-z0-9._-]+)$/.exec(repo ?? '');
  return !!match && match[0] === repo && !['.', '..'].includes(match[2]);
}

export function mineItems(lookup: Lookup, identity: string) {
  const names = new Set(identity.toLowerCase().split(',').map(name => name.trim()).filter(Boolean));
  const matches = (name?: string) => !!name && names.has(name.toLowerCase());
  return new Set([...lookup.items.values()].filter(item => {
    const slices = lookup.itemSlices.get(item.id) ?? [];
    return [item.owner, item.assignment?.runner, item.claimed_by, item.approver,
      lookup.openPlans.get(item.id)?.runner_id, lookup.openReleases.get(item.id)?.runner_id].some(matches) ||
      slices.some(slice => matches(lookup.openRuns.get(slice.id)?.runner_id) || matches(lookup.openSliceReleases.get(slice.id)?.runner_id) || slice.approvers?.some(matches)) ||
      lookup.itemFlags.get(item.id)?.some(flag => matches(flag.owner));
  }).map(item => item.id));
}

export function sessionMine(lookup: Lookup, actor: string) {
  return new Set([...lookup.items.values()].filter(item => item.owner === actor || item.assignment?.runner === actor).map(item => item.id));
}

export function groupWorkstreams(workstreams: Workstream[], group?: string) {
  if (group === undefined) return undefined;
  if (!group) return new Set<string>();
  return new Set(workstreams.filter(ws => ws.groups?.includes(group)).map(ws => ws.name));
}

export function groupStreams<T extends { ws: Workstream }>(streams: T[]) {
  const byGroup = new Map<string, T[]>();
  const ungrouped: T[] = [];
  for (const stream of streams) {
    const groups = stream.ws.groups;
    if (!groups?.length) {
      ungrouped.push(stream);
      continue;
    }
    for (const group of groups) {
      const list = byGroup.get(group);
      if (list) list.push(stream);
      else byGroup.set(group, [stream]);
    }
  }
  const sections = [...byGroup.entries()]
    .sort(([left], [right]) => left.localeCompare(right))
    .map(([name, list]) => ({ name, label: name, streams: list }));
  if (ungrouped.length) sections.push({ name: '', label: 'Ungrouped', streams: ungrouped });
  return sections;
}

export function scopedBoard(board: Board, selection: Selection, lookup: Lookup, mine: Set<string>, favorites: Set<string>) {
  const groupSet = !selection.workstream && selection.group !== undefined ? groupWorkstreams(board.workstreams, selection.group) : undefined;
  const items = board.items.filter(item => (!selection.workstream || item.workstream === selection.workstream) &&
    (!groupSet || groupSet.has(item.workstream)) &&
    (!selection.label || item.labels?.includes(selection.label)) && (selection.filter !== 'mine' || mine.has(item.id)) &&
    (selection.workstream || selection.filter !== 'favorites' || favorites.has(item.workstream)));
  const ids = new Set(items.map(item => item.id));
  const slices = board.slices.filter(slice => ids.has(slice.item_id));
  const sliceIDs = new Set(slices.map(slice => slice.id));
  let usage = board.usage;
  if (groupSet && board.usage?.per_approver) {
    const activeApprovers = new Set<string>();
    for (const slice of slices) {
      if (slice.status === 'in_review') {
        for (const approver of slice.approvers ?? []) activeApprovers.add(approver);
      }
    }
    const perApprover: Record<string, number> = {};
    for (const [name, used] of Object.entries(board.usage.per_approver)) {
      if (activeApprovers.has(name)) perApprover[name] = used;
    }
    usage = { ...board.usage, per_approver: perApprover };
  }
  return { ...board, usage, items, slices, runs: board.runs.filter(run => sliceIDs.has(run.slice_id)),
    plan_runs: (board.plan_runs ?? []).filter(run => run.item_id && ids.has(run.item_id)),
    release_runs: (board.release_runs ?? []).filter(run => run.item_id && ids.has(run.item_id)),
    flags: board.flags.filter(flag => ids.has(subjectItem(flag.subject, lookup)?.id ?? '')) };
}

export function sliceColumn(slice: Slice): 'execute' | 'up-next' | 'review' | undefined {
  if (['running', 'flagged', 'stalled'].includes(slice.status)) return 'execute';
  if (slice.status === 'queued') return slice.holds_execute ? 'execute' : 'up-next';
  if (['submitted', 'pr_open', 'in_review', 'approved'].includes(slice.status)) return 'review';
}

export function slotHolders(full: Board, board: Board, stage: 'execute' | 'review') {
  const shown = new Set(board.slices.map(slice => slice.id));
  const holders = [];
  let uncounted = 0;
  let hiddenUncounted = false;
  for (const slice of full.slices) {
    if (slice.status === 'dropped') continue;
    const column = sliceColumn(slice);
    const hidden = !shown.has(slice.id);
    if (stage === 'execute' ? slice.holds_execute : slice.holds_review) {
      holders.push({ slice, column, hidden });
    } else if (column === stage) {
      uncounted++;
      hiddenUncounted ||= hidden;
    }
  }
  return { holders, uncounted, hiddenUncounted };
}

export function capacity(stream: Workstream | undefined, stage: Stage) {
  const key = stage.toLowerCase() as Lowercase<Stage>;
  return `${stream?.usage[key] ?? 0}/${stream?.limits[key] ?? 0}`;
}

export function capacityState(stream: Workstream | undefined, stage: Stage): { state: '' | 'Over limit' | 'No capacity' | 'Full'; tone: Tone } {
  const key = stage.toLowerCase() as Lowercase<Stage>;
  const used = stream?.usage[key] ?? 0;
  const limit = stream?.limits[key] ?? 0;
  if (used > limit) return { state: 'Over limit', tone: 'danger' };
  if (limit === 0) return { state: 'No capacity', tone: 'warn' };
  if (used === limit) return { state: 'Full', tone: 'warn' };
  return { state: '', tone: 'info' };
}

export function stageFull(stream: Workstream | undefined, stage: Stage) {
  const key = stage.toLowerCase() as Lowercase<Stage>;
  return !!stream && stream.usage[key] >= stream.limits[key];
}

export function planGateText(gate?: Gate) {
  switch (gate?.approval) {
    case 'never': return 'no person approves plans';
    case 'human_from_tier': return `a person approves tier ${gate.human_from_tier} and above`;
    default: return 'a person approves every plan';
  }
}

export function duration(seconds: number) {
  const whole = Math.max(0, Math.floor(seconds));
  return whole >= 3600 ? `${Math.floor(whole / 3600)}h ${Math.floor(whole % 3600 / 60)}m` : `${Math.floor(whole / 60)}m ${whole % 60}s`;
}

export function leaseState(run: Run, now: number, leaseSeconds = 0) {
  const left = (Date.parse(run.lease_until) - now) / 1000;
  return { left, state: left <= 0 ? 'lease-expired' : left <= Math.max(60, leaseSeconds * 0.2) ? 'lease-expiring' : '' };
}

function automaticPlanApprovals(events: BoardEvent[]) {
  const approvals = new Set<string>();
  for (let index = 2; index < events.length; index++) {
    const marker = events[index], notice = events[index - 1], approval = events[index - 2];
    if (marker.type === 'plan_auto_approved' && notice.type === 'flag_raised' && approval.type === 'plan_approved' &&
        notice.data?.ask === 'verify' && marker.data?.notice_id && marker.data.notice_id === notice.data.flag_id &&
        notice.data.subject?.kind === 'item' && marker.data.item_id === notice.data.subject.id &&
        marker.data.item_id === approval.data?.item_id && marker.data.tier === approval.data?.confirmed_tier) {
      approvals.add(approval.id);
    }
  }
  return approvals;
}

function signatures(board: Board) {
  const result = new Map<string, string>();
  const add = (key: string, value: unknown) => result.set(key, JSON.stringify(value));
  for (const item of board.items) add(`item:${item.id}`, item);
  for (const slice of board.slices) add(`slice:${slice.id}`, slice);
  for (const run of [...board.runs, ...(board.plan_runs ?? []), ...(board.release_runs ?? [])]) add(`run:${run.id}`, run);
  for (const flag of board.flags) add(`flag:${flag.id}`, flag);
  for (const stream of board.workstreams) add(`ws:${stream.name}`, stream);
  return result;
}

export function boardChanges(before: Board, after: Board, previous: BoardEvent[], recent: BoardEvent[]) {
  const changes = new Set<string>();
  const old = signatures(before), next = signatures(after);
  for (const [key, value] of next) if (old.get(key) !== value) changes.add(key);
  for (const key of old.keys()) if (!next.has(key)) changes.add(key);
  const seen = new Set(previous.map(event => event.id));
  for (const event of recent) if (!seen.has(event.id)) changes.add(`event:${event.id}`);
  return changes;
}
