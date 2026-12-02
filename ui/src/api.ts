import { useEffect, useState } from 'react';

export const stages = ['Ready', 'Plan', 'Execute', 'Review', 'Release'] as const;
type Counts = Record<Lowercase<typeof stages[number]>, number>;
export type Workstream = { name: string; usage: Counts; limits: Counts };
export type Item = {
  id: string; workstream: string; ref: string; title: string; owner: string;
  status: string; intent?: string; rank: number; front?: boolean; holds_release?: boolean;
};
export type Slice = {
  id: string; item_id: string; title: string; status: string; holds_execute?: boolean;
  rework?: boolean; rework_reason?: string; stalled_at?: string; merge_ask?: Ask;
  pr?: { checks_recorded: boolean; checks_green: boolean };
};
export type Run = { id: string; runner_id: string; lease_until: string; item_id?: string; slice_id: string };
export type Ask = { id: string; owner: string; question: string; subject: { kind: string; id: string } };
export type Board = {
  workstreams: Workstream[]; items: Item[]; slices: Slice[]; flags: Ask[]; runs: Run[];
  plan_runs?: Run[]; release_runs?: Run[];
};

export function useBoard() {
  const [snapshot, setSnapshot] = useState<{ board: Board; updated: Date; now: number }>();
  const [error, setError] = useState('');
  useEffect(() => {
    const stop = new AbortController();
    let pending = false;
    async function refresh() {
      if (pending || document.hidden) return;
      pending = true;
      try {
        const response = await fetch('/v1/board', {
          cache: 'no-store',
          signal: AbortSignal.any([stop.signal, AbortSignal.timeout(15000)]),
        });
        if (!response.ok) throw new Error(`Board could not be loaded (${response.status}).`);
        const board: Board = await response.json();
        const updated = new Date();
        const serverTime = Date.parse(response.headers.get('Date') ?? '');
        if (!stop.signal.aborted) {
          setSnapshot({ board, updated, now: Number.isNaN(serverTime) ? +updated : serverTime });
          setError('');
        }
      } catch (failure) {
        if (!stop.signal.aborted) setError(failure instanceof Error ? failure.message : 'Board could not be loaded.');
      } finally {
        pending = false;
      }
    }
    void refresh();
    const interval = window.setInterval(refresh, 5000);
    document.addEventListener('visibilitychange', refresh);
    return () => {
      stop.abort();
      window.clearInterval(interval);
      document.removeEventListener('visibilitychange', refresh);
    };
  }, []);
  return { snapshot, error };
}
