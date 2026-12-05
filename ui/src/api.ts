import { useEffect, useRef, useState } from 'react';
import { boardChanges, type Stage } from './derive';
import { emptyEvents, readEvents, type EventState } from './events';

export { stages } from './derive';
type Counts = Record<Lowercase<Stage>, number>;
export type Gate = { approval?: string; human_from_tier?: number };
export type Member = { actor: string; file: boolean; runtime: boolean; active: boolean; reason: string };
export type Workstream = { name: string; groups?: string[]; usage: Counts; limits: Counts; plan_gate?: Gate; members?: Member[] };
export type Loop = { workstream?: string; kind: string; target?: string; stage?: string; state: string;
  running?: boolean; last_run_at?: string; last_error?: string; summary?: string; failing_since?: string; stopped_at?: string; merge_holds?: number };

export type MergeHold = { repo: string; pr_number: number; head_sha: string; waits_on_pr: number;
  waits_on_slice: string; reason: string; held_at: string; expires_at: string };
export type ItemDependency = { ref: string; status: string; waiting: boolean; reason?: string };
export type ReleaseWait = { kind: string; run_id?: string; runner?: string; flag_id?: string; owner?: string; text: string };
type ProposedSlice = { title: string; repo?: string; notes?: string; criteria?: string[]; approvers?: string[]; after?: number[]; after_items?: string[]; replaces?: number };
export type PlanDecision = { question: string; options?: string[]; assumed: string; affects?: number[] };
export type DecisionAnswer = { question: string; assumed: string; answer: string; answered_by: string; answered_at: string; affects?: number[] };
export type Item = {
  id: string; workstream: string; ref: string; title: string; owner: string;
  status: string; intent?: string; details?: string; rank: number; front?: boolean; holds_release?: boolean;
  labels?: string[]; assignment?: { runner: string; by?: string; at?: string }; claimed_by?: string; approver?: string;
  previous_owner?: string; added_at?: string; predicted_tier?: number; confirmed_tier?: number;
  dependencies?: ItemDependency[]; shelved_reason?: string; plan_resume?: string;
  send_back_reason?: string; send_back_reason_stale?: boolean;
  proposal?: ProposedSlice[]; proposed_by?: string; proposal_runner?: string; proposal_revision?: number;
  proposal_decisions?: PlanDecision[]; decisions?: DecisionAnswer[]; decision_revision?: number;
  holds_plan?: boolean; amend?: { affected: number[]; phase: string; revision?: number; patch?: ProposedSlice[]; source?: string; approver?: string; proposed_by?: string };
  planned_slices?: { title: string }[]; plan_approved_by?: string; started?: string;
  auto_approval?: { notice_id: string; gate: Gate; tier: number }; prs?: string[];
  earlier_work?: boolean; prs_complete?: boolean; pr_check?: number;
  pr_observed?: { ref: string; state: string; updated_at: string }[];
  release_signoff?: string; criteria?: string[]; last_plan_run_id?: string; release_attempts?: number;
  release_wait?: ReleaseWait;
  last_release?: { outcome: string; reason?: string; summary?: string; evidence?: string };
};
export type ApprovalEvidence = { slice_id: string; review_id: string; by: string; kind: string; author_type: string; head_sha: string; can_write: boolean };
export type AutoMergeHold = { repo: string; number: number; head_sha: string; generation: number; started_at: string; expires_at: string;
 policy: { auto_tiers: number[]; approvers: string[]; auto_merge_delay: string }; approvals: ApprovalEvidence[] };
export type AutoMergeVeto = { by: string; reason: string; at: string; repo: string; number: number; head_sha: string };
export type PR = { approved_by?: string; approved_kind?: string; repo: string; number: number; checks_recorded: boolean; checks_green: boolean };
export type HeldThread = { id: string; url: string; path: string; line: number };
export type ReviewHold = {
  repo: string; number: number; head: string; kind: 'threads' | 'pending' | 'unknown'; reason: string;
  threads?: HeldThread[]; threads_current: boolean; since: string; threads_since?: string;
};
export type Slice = {
 auto_merge_hold?: AutoMergeHold; auto_merge_hold_ask?: Ask; auto_merge_hold_gen?: number; auto_merge_veto?: AutoMergeVeto; auto_merge_manual_head?: string;
  id: string; item_id: string; title: string; status: string; holds_execute?: boolean;
  rework?: boolean; rework_reason?: string; stalled_at?: string; merge_ask?: Ask; merge_hold?: MergeHold;
  last_review_ask_id?: string; review_asks?: Ask[]; review_ask_head?: string;
  last_reply_ask_id?: string; reply_asks?: Ask[];
  pr?: PR; adopted?: { repo: string; number: number }; repo?: string; workstream?: string; approvers?: string[]; holds_review?: boolean;
  waits_on?: string[]; waits_on_items?: string[]; hold_asks?: Ask[]; last_run_id?: string;
  item_dependencies?: ItemDependency[]; amend_hold?: boolean;
  review_hold?: ReviewHold;
};
export type Run = { id: string; runner_id: string; lease_until: string; item_id?: string; slice_id: string;
  started_at?: string; last_note?: string };
export type Subject = { kind: string; id: string };
export type Ask = { id: string; owner: string; question: string; subject: Subject; ask?: string; raised_at?: string };
export type Proposal = { source: string; hand_proposer?: string; revision: number };
export type ReviewReadPart = {
  part: string; complete: boolean; read?: number; total?: number; threads?: number; reason?: string; observed_at: string;
};
export type ReviewRead = { repo: string; number: number; head_sha: string; parts: ReviewReadPart[] };
export type Board = {
  workstreams: Workstream[]; items: Item[]; slices: Slice[]; flags: Ask[]; runs: Run[];
  proposals?: Record<string, Proposal>;
  review_reads?: Record<string, ReviewRead>;
  plan_runs?: Run[]; release_runs?: Run[];
  loops?: Loop[]; loops_since?: string; lease_seconds?: number;
  limits?: { per_approver: number }; usage?: { per_approver: Record<string, number> };
};

export type Session = { session: true; actor: string; session_expires: string };
export type PendingAction = {
  id: string; kind: 'answer' | 'plan_approve'; flag_id: string; item_id: string; addressee: string;
  status: string; stale_reason?: string; redacted?: boolean; plan_seq?: number; note?: string;
  args?: { answer?: string; tier?: number };
  target?: { question: string; slices?: { title: string; repo: string; criteria?: string[]; notes?: string; approvers?: string[]; after?: number[]; after_items?: string[] }[]; decisions?: PlanDecision[] };
};
type SignInReason = 'expired' | 'revoked' | 'signed-out';
type Auth = { state: 'none' } | { state: 'anonymous'; browserSessions: boolean } |
  { state: 'sign-in-required'; browserSessions: boolean; reason?: SignInReason } |
  { state: 'signed-in'; actor: string } | { state: 'session'; actor: string; expires: string };
type Snapshot = { board: Board; updated: Date; now: number; events: EventState; changes: Set<string>; previous?: Date };
type Controls = {
  refresh: (immediate?: boolean) => Promise<void>;
  resume: (next: Session | 'signed-out') => void;
  requireSignIn: (reason?: SignInReason) => void;
  checkSession: () => Promise<void>;
};

export function useBoard() {
  const [snapshot, setSnapshot] = useState<Snapshot>();
  const [error, setError] = useState('');
  const [auth, setAuth] = useState<Auth>({ state: 'none' });
  const [hidden, setHidden] = useState(document.hidden);
  const controls = useRef<Controls>(null);
  useEffect(() => {
    const stop = new AbortController();
    let pending: number | undefined;
    let queued = false;
    let paused = false;
    let generation = 0;
    let current: Snapshot | undefined;
    let whoamiUnauthorized = false;
    let first = true;
    let signedOut = false;
    let configRead = false;
    let browserSessions = false;
    let session: Session | undefined;
    let expiry: number | undefined;
    let skew = 0;
    const get = (path: string) => fetch(path, {
      cache: 'no-store', signal: AbortSignal.any([stop.signal, AbortSignal.timeout(15000)]),
    });
    async function readConfig() {
      if (browserSessions || configRead) return;
      configRead = true;
      try {
        const config = await get('/v1/auth/config');
        if (config.ok) browserSessions = (await config.json()).browser_sessions === true;
      } catch {}
    }
    function requireSignIn(reason?: SignInReason) {
      if (stop.signal.aborted) return;
      generation++;
      paused = true;
      session = undefined;
      window.clearTimeout(expiry);
      setAuth({ state: 'sign-in-required', browserSessions, reason });
    }
    function scheduleExpiry() {
      window.clearTimeout(expiry);
      if (!session) return;
      const remaining = Date.parse(session.session_expires) - Date.now() - skew;
      if (remaining <= 0) requireSignIn('expired');
      else if (Number.isFinite(remaining)) expiry = window.setTimeout(scheduleExpiry, Math.min(remaining, 2147483647));
    }
    function enterSession(identity: Session) {
      session = identity;
      whoamiUnauthorized = false;
      browserSessions = true;
      setAuth({ state: 'session', actor: identity.actor, expires: identity.session_expires });
      scheduleExpiry();
    }
    function resume(next: Session | 'signed-out') {
      if (stop.signal.aborted) return;
      generation++;
      paused = false;
      queued = false;
      first = true;
      current = undefined;
      setSnapshot(undefined);
      setError('');
      signedOut = next === 'signed-out';
      if (next === 'signed-out') {
        session = undefined;
        window.clearTimeout(expiry);
        setAuth({ state: 'sign-in-required', browserSessions, reason: 'signed-out' });
      } else enterSession(next);
      void refresh(true);
    }
    async function checkSession() {
      if (!session || paused) return;
      const epoch = generation;
      try {
        const response = await get('/v1/whoami');
        const who = response.ok ? await response.json() : undefined;
        if (epoch === generation && who?.session !== true) requireSignIn('revoked');
      } catch {
        if (epoch === generation) requireSignIn('revoked');
      }
    }
    async function refresh(immediate = false) {
      if (paused || stop.signal.aborted || (document.hidden && !first && !immediate)) return;
      const epoch = generation;
      if (pending === epoch) {
        queued ||= immediate;
        return;
      }
      const stale = () => epoch !== generation || stop.signal.aborted;
      const needsSignIn = (status: number) => {
        if (stale()) return true;
        if (status === 401 || (status === 403 && session)) {
          requireSignIn(status === 403 ? 'revoked' : session ? 'expired' : undefined);
          return true;
        }
        return false;
      };
      pending = epoch;
      try {
        if (first) {
          first = false;
          try {
            const response = await get('/v1/whoami');
            if (stale()) return;
            whoamiUnauthorized = response.status === 401;
            if (response.ok) {
              const who = await response.json();
              if (stale()) return;
              if (who.session === true) {
                if (signedOut) return requireSignIn('signed-out');
                enterSession(who);
              }
              else {
                session = undefined;
                window.clearTimeout(expiry);
                setAuth(who.authenticated ? { state: 'signed-in', actor: who.actor } : { state: 'none' });
              }
            } else if (whoamiUnauthorized) {
              await readConfig();
              if (stale()) return;
              if (session) return requireSignIn('expired');
            } else if (response.status === 403) {
              if (session) return requireSignIn('revoked');
              const retry = await get('/v1/whoami');
              if (stale()) return;
              if (retry.status === 401) await readConfig();
              if (!stale()) return requireSignIn('revoked');
            } else if (signedOut) {
              return requireSignIn('signed-out');
            }
          } catch {
            if (!stale() && signedOut) return requireSignIn('signed-out');
          }
        }
        if (stale()) return;
        const response = await get('/v1/board');
        if (needsSignIn(response.status)) return;
        if (!response.ok) throw new Error(`Board could not be loaded (${response.status}).`);
        const serverTime = Date.parse(response.headers.get('Date') ?? '');
        if (Number.isFinite(serverTime)) skew = serverTime - Date.now();
        scheduleExpiry();
        const board: Board = await response.json();
        if (stale()) return;
        board.flags ??= [];
        board.runs ??= [];
        board.slices ??= [];
        board.items ??= [];
        board.workstreams ??= [];
        if (whoamiUnauthorized) setAuth({ state: 'anonymous', browserSessions });
        const nextEvents = await readEvents(board, current?.events ?? emptyEvents(), async (after, limit) => {
          if (stale()) throw new Error('Board refresh superseded.');
          const feed = await get(`/v1/events?after=${after}&limit=${limit}`);
          if (needsSignIn(feed.status) || !feed.ok) throw new Error(`Events could not be loaded (${feed.status}).`);
          return feed.json();
        });
        const updated = new Date();
        if (!stale()) {
          const changes = current ? boardChanges(current.board, board, current.events.recent, nextEvents.recent) : new Set<string>();
          current = { board, updated, now: Number.isNaN(serverTime) ? +updated : serverTime, events: nextEvents, changes, previous: current?.updated };
          setSnapshot(current);
          setError('');
        }
      } catch (failure) {
        if (!stale()) setError(failure instanceof Error ? failure.message : 'Board could not be loaded.');
      } finally {
        if (pending === epoch) pending = undefined;
        if (!stale() && queued) {
          queued = false;
          void refresh(true);
        }
      }
    }
    function onVisibility() {
      setHidden(document.hidden);
      void refresh();
    }
    controls.current = { refresh, resume, requireSignIn, checkSession };
    const interval = window.setInterval(() => void refresh(), 5000);
    document.addEventListener('visibilitychange', onVisibility);
    void refresh();
    return () => {
      stop.abort();
      controls.current = null;
      window.clearTimeout(expiry);
      window.clearInterval(interval);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, []);
  const connection = auth.state === 'sign-in-required' ? undefined : hidden ? 'Paused' : error ? 'Retrying' : 'Live';
  return { snapshot, error, auth, connection, controls };
}
