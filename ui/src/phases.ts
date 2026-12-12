import type { BoardEvent } from './events';

export const phases = ['ready', 'plan', 'execute', 'review', 'release', 'done'] as const;
export type Phase = typeof phases[number];
export type Timeline = Partial<Record<Phase, number>>;

export const phaseLabel: Record<Phase, string> = {
  ready: 'Ready', plan: 'Plan', execute: 'Execute', review: 'Review', release: 'Release', done: 'Done',
};

const phaseOf: Record<string, Phase> = {
  item_added: 'ready',
  plan_started: 'plan', plan_claimed: 'plan',
  plan_approved: 'execute', plan_auto_approved: 'execute', slice_claimed: 'execute',
  pr_opened: 'review', pr_ready_for_review: 'review',
  item_awaits_release: 'release', release_slot_taken: 'release', release_claimed: 'release',
  release_done: 'done', item_done: 'done',
};

export function timeline(events: BoardEvent[]): Timeline {
  const found: Timeline = {};
  for (const event of events) {
    const phase = phaseOf[event.type];
    if (!phase) continue;
    const at = Date.parse(event.at);
    if (found[phase] === undefined || at < found[phase]!) found[phase] = at;
  }
  let floor = 0;
  for (const phase of phases) {
    const at = found[phase];
    if (at === undefined) continue;
    found[phase] = Math.max(at, floor);
    floor = found[phase]!;
  }
  return found;
}

export function currentPhase(line: Timeline): Phase {
  let current: Phase = 'ready';
  for (const phase of phases) if (line[phase] !== undefined) current = phase;
  return current;
}

export function phaseEnd(line: Timeline, phase: Phase): number | undefined {
  const index = phases.indexOf(phase);
  for (const next of phases.slice(index + 1)) if (line[next] !== undefined) return line[next];
}

export function median(values: number[]) {
  if (!values.length) return undefined;
  const sorted = values.slice().sort((a, b) => a - b);
  const middle = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2;
}

export function percentile(values: number[], fraction: number) {
  if (!values.length) return undefined;
  const sorted = values.slice().sort((a, b) => a - b);
  return sorted[Math.min(sorted.length - 1, Math.floor(fraction * sorted.length))];
}
