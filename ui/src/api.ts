import { useEffect, useState } from 'react';
import { boardChanges, type Stage } from './derive';
import { emptyEvents, readEvents, type EventState } from './events';

export { stages } from './derive';
type Counts = Record<Lowercase<Stage>, number>;
export type Gate = { approval?: string; human_from_tier?: number };
export type Workstream = { name: string; usage: Counts; limits: Counts; plan_gate?: Gate };
export type Loop = { workstream?: string; kind: string; target?: string; stage?: string; state: string;
  running?: boolean; last_run_at?: string; last_error?: string; summary?: string; failing_since?: string; stopped_at?: string };
export type ItemDependency = { ref: string; status: string; waiting: boolean; reason?: string };
export type ReleaseWait = { kind: string; run_id?: string; runner?: string; flag_id?: string; owner?: string; text: string };
export type Item = {
  id: string; workstream: string; ref: string; title: string; owner: string;
  status: string; intent?: string; rank: number; front?: boolean; holds_release?: boolean;
  labels?: string[]; assignment?: { runner: string; by?: string; at?: string }; claimed_by?: string; approver?: string;
  previous_owner?: string; added_at?: string; predicted_tier?: number; confirmed_tier?: number;
  dependencies?: ItemDependency[]; shelved_reason?: string; plan_resume?: string;
  proposal?: { title: string }[]; proposed_by?: string; proposal_runner?: string;
  planned_slices?: { title: string }[]; plan_approved_by?: string; started?: string;
  auto_approval?: { notice_id: string; gate: Gate; tier: number }; prs?: string[];
  earlier_work?: boolean; prs_complete?: boolean; pr_check?: number;
  pr_observed?: { ref: string; state: string; updated_at: string }[];
  release_signoff?: string; criteria?: string[]; last_plan_run_id?: string; release_attempts?: number;
  release_wait?: ReleaseWait;
  last_release?: { outcome: string; reason?: string; summary?: string; evidence?: string };
};
export type PR = { repo: string; number: number; checks_recorded: boolean; checks_green: boolean };
export type Slice = {
  id: string; item_id: string; title: string; status: string; holds_execute?: boolean;
  rework?: boolean; rework_reason?: string; stalled_at?: string; merge_ask?: Ask;
  last_review_ask_id?: string; review_asks?: Ask[]; review_ask_head?: string;
  pr?: PR; adopted?: { repo: string; number: number }; repo?: string; workstream?: string; approvers?: string[]; holds_review?: boolean;
  waits_on?: string[]; waits_on_items?: string[]; hold_asks?: Ask[]; last_run_id?: string;
  item_dependencies?: ItemDependency[];
};
export type Run = { id: string; runner_id: string; lease_until: string; item_id?: string; slice_id: string;
  started_at?: string; last_note?: string };
export type Subject = { kind: string; id: string };
export type Ask = { id: string; owner: string; question: string; subject: Subject; ask?: string; raised_at?: string };
export type Board = {
  workstreams: Workstream[]; items: Item[]; slices: Slice[]; flags: Ask[]; runs: Run[];
  plan_runs?: Run[]; release_runs?: Run[];
  loops?: Loop[]; loops_since?: string; lease_seconds?: number;
  limits?: { per_approver: number }; usage?: { per_approver: Record<string, number> };
};

type Auth = { state: 'none' | 'anonymous' | 'sign-in-required' } | { state: 'signed-in'; actor: string };
type Snapshot = { board: Board; updated: Date; now: number; events: EventState; changes: Set<string>; previous?: Date };

export function useBoard() {
  const [snapshot, setSnapshot] = useState<Snapshot>();
  const [error, setError] = useState('');
  const [auth, setAuth] = useState<Auth>({ state: 'none' });
  const [hidden, setHidden] = useState(document.hidden);
  useEffect(() => {
    const stop = new AbortController();
    let pending = false;
    let stopped = false;
    let current: Snapshot | undefined;
    let whoamiUnauthorized = false;
    let first = true;
    const get = (path: string) => fetch(path, {
      cache: 'no-store', signal: AbortSignal.any([stop.signal, AbortSignal.timeout(15000)]),
    });
    function requireSignIn() {
      stopped = true;
      window.clearInterval(interval);
      document.removeEventListener('visibilitychange', onVisibility);
      if (!stop.signal.aborted) setAuth({ state: 'sign-in-required' });
    }
    async function refresh() {
      if (stopped || pending || (document.hidden && !first)) return;
      pending = true;
      try {
        if (first) {
          first = false;
          try {
            const response = await get('/v1/whoami');
            whoamiUnauthorized = response.status === 401;
            if (response.ok) {
              const who = await response.json();
              if (who.authenticated && !stop.signal.aborted) setAuth({ state: 'signed-in', actor: who.actor });
            }
          } catch {}
        }
        if (stop.signal.aborted) return;
        const response = await get('/v1/board');
        if (response.status === 401) return requireSignIn();
        if (!response.ok) throw new Error(`Board could not be loaded (${response.status}).`);
        const board: Board = await response.json();
        board.flags ??= [];
        board.runs ??= [];
        board.slices ??= [];
        board.items ??= [];
        board.workstreams ??= [];
        if (whoamiUnauthorized && !stop.signal.aborted) setAuth({ state: 'anonymous' });
        const nextEvents = await readEvents(board, current?.events ?? emptyEvents(), async (after, limit) => {
          const feed = await get(`/v1/events?after=${after}&limit=${limit}`);
          if (feed.status === 401) requireSignIn();
          if (!feed.ok) throw new Error(`Events could not be loaded (${feed.status}).`);
          return feed.json();
        });
        const updated = new Date();
        const serverTime = Date.parse(response.headers.get('Date') ?? '');
        if (!stop.signal.aborted) {
          const changes = current ? boardChanges(current.board, board, current.events.recent, nextEvents.recent) : new Set<string>();
          current = { board, updated, now: Number.isNaN(serverTime) ? +updated : serverTime, events: nextEvents, changes, previous: current?.updated };
          setSnapshot(current);
          setError('');
        }
      } catch (failure) {
        if (!stopped && !stop.signal.aborted) setError(failure instanceof Error ? failure.message : 'Board could not be loaded.');
      } finally {
        pending = false;
      }
    }
    function onVisibility() {
      setHidden(document.hidden);
      void refresh();
    }
    const interval = window.setInterval(refresh, 5000);
    document.addEventListener('visibilitychange', onVisibility);
    void refresh();
    return () => {
      stop.abort();
      window.clearInterval(interval);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, []);
  const connection = auth.state === 'sign-in-required' ? undefined : hidden ? 'Paused' : error ? 'Retrying' : 'Live';
  return { snapshot, error, auth, connection };
}
