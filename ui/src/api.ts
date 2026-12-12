import { useEffect, useRef, useState } from 'react';
import { boardChanges, type Stage } from './derive';
import { emptyEvents, readEvents, type EventState } from './events';
import { autoSignInSuppressed, boardPost, requestID, suppressAutoSignIn, verificationLink,
  clearSessionInstance, explicitlySignedOut, markSignedOut, markRestartRetry, readSessionInstance, restartRetryUsed,
  storeSessionInstance, validSessionInstance, type SessionInstance } from './session';

export { stages } from './derive';
type Counts = Record<Lowercase<Stage>, number>;
export type Gate = { approval?: string; human_from_tier?: number };
export type Member = { actor: string; file: boolean; runtime: boolean; active: boolean; reason: string };
export type Workstream = { owners?: string[]; collaborators?: string[]; review?: { command?: string; approval_checks?: string[] }; archived?: boolean; archived_at?: string; name: string; groups?: string[]; usage: Counts; limits: Counts; plan_gate?: Gate; members?: Member[]; access_requesters?: string[]; access_pending?: number };
export type AccessRequest = { id: string; workstream: string; requester: string; message?: string; addressees: string[];
  status: 'pending' | 'approved' | 'declined' | 'withdrawn'; requested_at: string; decided_by?: string; decided_at?: string; reason?: string };
export type AccessRequests = { requests: AccessRequest[]; can_decide: boolean };

export async function readAccess(workstream: string, signal: AbortSignal): Promise<AccessRequests> {
  const response = await fetch(`/v1/workstreams/${encodeURIComponent(workstream)}/access`, { credentials: 'same-origin', cache: 'no-store', signal });
  if (!response.ok) throw new Error('Could not load access requests');
  return response.json();
}
export async function readPeopleSuggestions(workstream: string, query: string, signal: AbortSignal): Promise<string[]> {
  const response = await fetch(`/v1/workstreams/${encodeURIComponent(workstream)}/people/suggestions?${new URLSearchParams({ q: query })}`,
    { credentials: 'same-origin', cache: 'no-store', signal });
  if (!response.ok) throw new Error('Could not load people suggestions');
  return (await response.json()).people ?? [];
}
export type UnroutablePR = { pr: string; head: string; base: string; reason: string };
export type TeamNotifyUnroutable = { count: number; prs: UnroutablePR[]; next?: { repo: string; number: number }; exhausted: boolean };
export type SkillPin = { name: string; repo: string; source_url: string; path: string; commit: string; digest: string; scripts?: string };
export type Loop = { workstream?: string; kind: string; target?: string; stage?: string; state: string; skill?: string; sandboxed?: boolean;
  running?: boolean; last_run_at?: string; last_error?: string; summary?: string; failing_since?: string; stopped_at?: string; merge_holds?: number; unroutable?: TeamNotifyUnroutable };

export async function readUnroutable(after: NonNullable<TeamNotifyUnroutable['next']>, signal: AbortSignal): Promise<TeamNotifyUnroutable> {
  const query = new URLSearchParams({ after: `${after.repo}#${after.number}` });
  const response = await fetch(`/v1/team-notify/unroutable?${query}`, { credentials: 'same-origin', cache: 'no-store', signal });
  if (!response.ok) throw new Error('Could not load unroutable PRs');
  return response.json();
}

export type MergeHold = { repo: string; pr_number: number; head_sha: string; waits_on_pr: number;
  waits_on_slice: string; reason: string; held_at: string; expires_at: string };
export type ItemDependency = { ref: string; status: string; waiting: boolean; reason?: string };
export type ReleaseWait = { kind: string; run_id?: string; runner?: string; flag_id?: string; owner?: string; text: string };
type ProposedSlice = { title: string; repo?: string; notes?: string; criteria?: string[]; approvers?: string[]; after?: number[]; after_items?: string[]; replaces?: number };
export type PlanDecision = { question: string; options?: string[]; assumed: string; affects?: number[] };
export type DecisionAnswer = { question: string; assumed: string; answer: string; answered_by: string; answered_at: string; affects?: number[] };
export type CriteriaChange = {
  target: Subject; previous_criteria: string[] | null; criteria: string[] | null;
  previous_revision: number; revision: number; actor: string; reason: string; origin: string;
  event_id?: string; at: string;
};
export type CriteriaMetadata = {
  criteria_revision?: number; criteria_revised_by?: string; criteria_revised_at?: string;
  criteria_revised_reason?: string; criteria_history?: CriteriaChange[] | null;
};
export type Item = CriteriaMetadata & {
  id: string; workstream: string; ref: string; title: string; owner: string;
  status: string; intent?: string; details?: string; rank: number; front?: boolean; holds_release?: boolean;
  labels?: string[]; assignment?: { runner: string; by?: string; at?: string }; claimed_by?: string; approver?: string;
  previous_owner?: string; added_at?: string; predicted_tier?: number; confirmed_tier?: number;
  dependencies?: ItemDependency[]; shelved_reason?: string; plan_resume?: string;
  send_back_reason?: string; send_back_reason_stale?: boolean;
  proposal?: ProposedSlice[]; proposal_skill?: SkillPin; proposed_by?: string; proposal_runner?: string; proposal_revision?: number;
  proposal_decisions?: PlanDecision[]; decisions?: DecisionAnswer[]; decision_revision?: number;
  holds_plan?: boolean; amend?: { affected: number[]; phase: string; revision?: number; patch?: ProposedSlice[]; source?: string; approver?: string; proposed_by?: string; skill_pin?: SkillPin };
  planned_slices?: { title: string }[]; plan_approved_by?: string; started?: string;
  auto_approval?: { notice_id: string; gate: Gate; tier: number }; prs?: string[];
  earlier_work?: boolean; prs_complete?: boolean; pr_check?: number;
  pr_observed?: { ref: string; state: string; updated_at: string }[];
  release_signoff?: string; criteria?: string[]; last_plan_run_id?: string; release_attempts?: number;
  dropped_slices?: string[];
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
export type Slice = CriteriaMetadata & {
  criteria?: string[] | null; criteria_pr_body_synced_rev?: number;
  pending_criteria_sync?: (CriteriaChange & { repo: string; number: number })[] | null;
 auto_merge_hold?: AutoMergeHold; auto_merge_hold_ask?: Ask; auto_merge_hold_gen?: number; auto_merge_veto?: AutoMergeVeto; auto_merge_manual_head?: string;
  id: string; item_id: string; title: string; status: string; holds_execute?: boolean;
  rework?: boolean; rework_reason?: string; stalled_at?: string; merge_ask?: Ask; merge_hold?: MergeHold;
  last_review_ask_id?: string; review_asks?: Ask[]; review_ask_head?: string;
  last_reply_ask_id?: string; reply_asks?: Ask[];
  pr?: PR; adopted?: { repo: string; number: number }; repo?: string; workstream?: string; approvers?: string[]; holds_review?: boolean;
  waits_on?: string[]; waits_on_items?: string[]; waits_for?: string[]; hold_asks?: Ask[]; last_run_id?: string;
  release_pending?: boolean;
  item_dependencies?: ItemDependency[]; amend_hold?: boolean;
  dropped_by?: string; dropped_at?: string; dropped_reason?: string;
  dropped_pr_merged?: { slice_id: string; repo: string; number: number };
  review_hold?: ReviewHold; feedback_rule?: 'any_time' | 'time_floor';
};
export type Run = { id: string; runner_id: string; lease_until: string; item_id?: string; slice_id: string; release_slice?: string;
  started_at?: string; last_note?: string; remote_url?: string; skill_pin?: SkillPin };
export type Subject = { kind: string; id: string };
export type Ask = { criteria_revision?: number; current_criteria_revision?: number; criteria_out_of_date?: boolean; id: string; owner: string; question: string; subject: Subject; ask?: string; raised_at?: string };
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

export type Session = { operator: boolean; can_create_workstream: boolean; session: true; actor: string; session_expires: string; instance_id?: string };
export type PendingAction = {
  id: string; kind: 'answer' | 'plan_approve'; flag_id: string; item_id: string; addressee: string;
  status: string; stale_reason?: string; redacted?: boolean; plan_seq?: number; note?: string;
  args?: { answer?: string; tier?: number };
  target?: { question: string; slices?: { title: string; repo: string; criteria?: string[]; notes?: string; approvers?: string[]; after?: number[]; after_items?: string[] }[]; decisions?: PlanDecision[] };
};
type SignInReason = 'expired' | 'revoked' | 'signed-out';
// BoardSignIn is how the Sign in button works; undefined means /v1/auth/config has not been read yet.
export type BoardSignIn = 'device' | 'redirect';
type ConfigResult = { ok: boolean; mode?: BoardSignIn; instanceID?: string; serverTime?: number };
type SignInMode = { browserSessions: boolean; boardSignIn?: BoardSignIn; boardAutoSignIn: boolean };
type Auth = { state: 'none' } | ({ state: 'anonymous' } & SignInMode) |
  ({ state: 'sign-in-required'; reason?: SignInReason } & SignInMode) |
  { state: 'signed-in'; actor: string } | { state: 'session'; actor: string; expires: string; operator: boolean; can_create_workstream: boolean };
type Snapshot = { board: Board; updated: Date; now: number; events: EventState; changes: Set<string>; previous?: Date };
type Controls = {
  refresh: (immediate?: boolean) => Promise<void>;
  resume: (next: Session | 'signed-out') => void;
  requireSignIn: (reason?: SignInReason, restartEligible?: boolean) => void;
  cancelRestart: () => void;
  beginSignOut: () => void;
  checkSession: () => Promise<void>;
  ensureConfig: () => Promise<BoardSignIn | undefined>;
};

export function useBoard() {
  const [snapshot, setSnapshot] = useState<Snapshot>();
  const [refreshRevision, setRefreshRevision] = useState(0);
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
    let boardETag: string | undefined;
    let whoamiUnauthorized = false;
    let first = true;
    let signedOut = false;
    let configRead = false;
    let configFlight: Promise<ConfigResult> | undefined;
    let configForced = false;
    let configGeneration = 0;
    let configResult: ConfigResult = { ok: false };
    let sessionInstance: SessionInstance | undefined;
    let restartGeneration = 0;
    let browserSessions = false;
    let boardSignIn: BoardSignIn | undefined;
    let boardAutoSignIn = false;
    let session: Session | undefined;
    let expiry: number | undefined;
    let skew = 0;
    const get = (path: string, headers?: HeadersInit) => fetch(path, {
      headers,
      cache: 'no-store', signal: AbortSignal.any([stop.signal, AbortSignal.timeout(15000)]),
    });
    const mode = () => ({ browserSessions, boardSignIn, boardAutoSignIn });
    function readConfig(force = false): Promise<ConfigResult> {
      if (configFlight && (!force || configForced)) return configFlight;
      if (configRead && !force) return Promise.resolve(configResult);
      const epoch = ++configGeneration;
      configForced = force;
      configFlight = (async () => {
        try {
          const config = await get('/v1/auth/config');
          if (config.status !== 200) return { ok: false };
          const body = await config.json();
          const sessions = body?.browser_sessions === true;
          const signIn = body?.board_sign_in === 'redirect' ? 'redirect' : sessions ? 'device' : undefined;
          const serverTime = Date.parse(config.headers.get('Date') ?? '');
          const result: ConfigResult = { ok: true, mode: signIn,
            instanceID: typeof body?.instance_id === 'string' && body.instance_id.trim() ? body.instance_id : undefined,
            serverTime: Number.isFinite(serverTime) ? serverTime : undefined };
          if (epoch === configGeneration) {
            browserSessions = sessions;
            boardSignIn = signIn;
            boardAutoSignIn = signIn === 'redirect' && body?.board_auto_sign_in === true;
            configRead = true;
            configResult = result;
            if (!stop.signal.aborted) setAuth(prev => prev.state === 'anonymous' || prev.state === 'sign-in-required' ? { ...prev, ...mode() } : prev);
          }
          return result;
        } catch {
          return { ok: false };
        } finally {
          if (epoch === configGeneration) configFlight = undefined;
        }
      })();
      return configFlight;
    }
    function cancelRestart() { restartGeneration++; }
    function forgetSession() {
      sessionInstance = undefined;
      return clearSessionInstance();
    }
    function beginSignOut() {
      signedOut = true;
      markSignedOut();
      forgetSession();
      cancelRestart();
    }
    function requireSignIn(reason?: SignInReason, restartEligible = false) {
      if (stop.signal.aborted) return;
      const record = sessionInstance;
      const cleared = forgetSession();
      if (paused && !session && reason !== 'signed-out') return;
      const active = !!session;
      cancelRestart();
      boardETag = undefined;
      generation++;
      paused = true;
      session = undefined;
      window.clearTimeout(expiry);
      if (reason) suppressAutoSignIn();
      setAuth({ state: 'sign-in-required', ...mode(), reason });
      if (restartEligible && active && cleared && record) void recoverRestart(record);
      else void readConfig();
    }
    async function recoverRestart(record?: SessionInstance) {
      const epoch = restartGeneration;
      const stale = () => epoch !== restartGeneration || stop.signal.aborted || signedOut || explicitlySignedOut();
      if (!record || stale() || (configRead && !boardAutoSignIn)) {
        await readConfig();
        return false;
      }
      const fresh = await readConfig(true);
      if (stale() || !fresh.ok || !browserSessions || fresh.mode !== 'redirect' || !boardAutoSignIn ||
        !fresh.instanceID || fresh.instanceID === record.id ||
        record.expires <= (fresh.serverTime ?? Date.now() + skew) || restartRetryUsed(fresh.instanceID)) return false;
      if (!suppressAutoSignIn() || !markRestartRetry(fresh.instanceID) || stale()) return false;
      return silentStart(stale);
    }
    async function signInSilently(stale: () => boolean) {
      if (!browserSessions || boardSignIn !== 'redirect' || !boardAutoSignIn || signedOut ||
        explicitlySignedOut() || autoSignInSuppressed() || stale()) return false;
      if (!suppressAutoSignIn()) return false;
      return silentStart(stale);
    }
    async function silentStart(stale: () => boolean) {
      if (stale()) return false;
      try {
        const response = await boardPost('/v1/session/start',
          JSON.stringify({ return_to: location.pathname + location.search, silent: true }), requestID(), stop.signal);
        if (response.status !== 200 || stale()) return false;
        const body = await response.json();
        const target = verificationLink(typeof body?.authorization_url === 'string' ? body.authorization_url : undefined);
        if (!target || stale()) return false;
        generation++;
        paused = true;
        window.location.replace(target);
        return true;
      } catch {
        return false;
      }
    }
    function scheduleExpiry() {
      window.clearTimeout(expiry);
      if (!session) return;
      const remaining = Date.parse(session.session_expires) - Date.now() - skew;
      if (remaining <= 0) requireSignIn('expired');
      else if (Number.isFinite(remaining)) expiry = window.setTimeout(scheduleExpiry, Math.min(remaining, 2147483647));
    }
    function enterSession(identity: Session) {
      forgetSession();
      const record = { id: identity.instance_id, expires: Date.parse(identity.session_expires) };
      if (validSessionInstance(record) && storeSessionInstance(record)) sessionInstance = record;
      else suppressAutoSignIn();
      session = identity;
      whoamiUnauthorized = false;
      browserSessions = true;
      setAuth({ state: 'session', actor: identity.actor, expires: identity.session_expires, operator: identity.operator, can_create_workstream: identity.can_create_workstream });
      scheduleExpiry();
    }
    function resume(next: Session | 'signed-out') {
      if (stop.signal.aborted) return;
      cancelRestart();
      boardETag = undefined;
      generation++;
      paused = false;
      queued = false;
      first = true;
      current = undefined;
      setSnapshot(undefined);
      setError('');
      signedOut = next === 'signed-out';
      if (next === 'signed-out') {
        beginSignOut();
        session = undefined;
        window.clearTimeout(expiry);
        suppressAutoSignIn();
        setAuth({ state: 'sign-in-required', ...mode(), reason: 'signed-out' });
        void readConfig();
      } else enterSession(next);
      void refresh(true);
    }
    async function checkSession() {
      if (!session || paused) return;
      const epoch = generation;
      try {
        const response = await get('/v1/whoami');
        const sessionsTemporarilyUnreadable = response.status === 503;
        if (sessionsTemporarilyUnreadable) return;
        const who = response.ok ? await response.json() : undefined;
        if (epoch === generation) {
          if (who?.session !== true) requireSignIn('revoked', response.status === 401);
          else enterSession(who);
        }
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
          requireSignIn(status === 403 ? 'revoked' : session ? 'expired' : undefined, status === 401);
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
            if (response.status === 503) first = true;
            whoamiUnauthorized = response.status === 401;
            if (response.ok) {
              const who = await response.json();
              if (stale()) return;
              if (who.session === true) {
                if (signedOut) return requireSignIn('signed-out');
                enterSession(who);
              }
              else {
                forgetSession();
                session = undefined;
                window.clearTimeout(expiry);
                setAuth(who.authenticated ? { state: 'signed-in', actor: who.actor } : { state: 'none' });
              }
            } else if (whoamiUnauthorized) {
              if (session) return requireSignIn('expired', true);
              const stored = readSessionInstance();
              const cleared = forgetSession();
              if (stored.present) {
                suppressAutoSignIn();
                setAuth({ state: 'sign-in-required', ...mode(), reason: 'expired' });
                if (!cleared) await readConfig();
                else if (await recoverRestart(stored.record)) return;
                if (stale()) return;
              } else {
                await readConfig();
                if (stale()) return;
                if (await signInSilently(stale) || stale()) return;
              }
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
        const response = await get('/v1/board', current && boardETag ? { 'If-None-Match': boardETag } : undefined);
        if (needsSignIn(response.status)) return;
        if (stale()) return;
        const serverTime = Date.parse(response.headers.get('Date') ?? '');
        if (Number.isFinite(serverTime)) skew = serverTime - Date.now();
        scheduleExpiry();
        if (stale()) return;
        if (response.status === 304 && current) {
          if (current.changes.size > 0) {
            current = { ...current, changes: new Set<string>() };
            setSnapshot(current);
          }
          setError(prev => prev ? '' : prev);
          setRefreshRevision(revision => revision + 1);
          return;
        }
        if (!response.ok) throw new Error(`Board could not be loaded (${response.status}).`);
        const board: Board = await response.json();
        if (stale()) return;
        board.flags ??= [];
        board.runs ??= [];
        board.slices ??= [];
        board.items ??= [];
        board.workstreams ??= [];
        if (whoamiUnauthorized) setAuth({ state: 'anonymous', ...mode() });
        const nextEvents = await readEvents(board, current?.events ?? emptyEvents(), async (after, limit) => {
          if (stale()) throw new Error('Board refresh superseded.');
          const feed = await get(`/v1/events?after=${after}&limit=${limit}`);
          if (needsSignIn(feed.status) || !feed.ok) throw new Error(`Events could not be loaded (${feed.status}).`);
          return feed.json();
        });
        const updated = new Date();
        if (!stale()) {
          boardETag = response.headers.get('ETag') ?? undefined;
          const changes = current ? boardChanges(current.board, board, current.events.recent, nextEvents.recent) : new Set<string>();
          current = { board, updated, now: Number.isNaN(serverTime) ? +updated : serverTime, events: nextEvents, changes, previous: current?.updated };
          setSnapshot(current);
          setError('');
          setRefreshRevision(revision => revision + 1);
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
    controls.current = { refresh, resume, requireSignIn, checkSession, cancelRestart, beginSignOut,
      ensureConfig: async () => (await readConfig()).mode };
    const interval = window.setInterval(() => void refresh(), 5000);
    document.addEventListener('visibilitychange', onVisibility);
    void refresh();
    return () => {
      cancelRestart();
      stop.abort();
      controls.current = null;
      window.clearTimeout(expiry);
      window.clearInterval(interval);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, []);
  const connection = auth.state === 'sign-in-required' ? undefined : hidden ? 'Paused' : error ? 'Retrying' : 'Live';
  return { snapshot, refreshRevision, error, auth, connection, controls };
}
