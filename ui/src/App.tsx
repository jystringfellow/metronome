import { Alert, AppBar, Box, Button, Chip, CircularProgress, IconButton, Paper, Stack, Toolbar, Typography, useMediaQuery } from '@mui/material';
import { useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type MouseEvent } from 'react';
import { stages, useBoard, type Board, type Item, type Workstream } from './api';
import { Attention, attentionRows, attentionSummary } from './Attention';
import { ClockContext } from './clock';
import { CapacityChip, Columns, RelativeTime } from './Columns';
import { active, groupStreams, groupWorkstreams, lookupBoard, mineItems, planGateText, scopedBoard, sessionMine, type Lookup } from './derive';
import { eventSentence, type BoardEvent } from './events';
import { HeaderAccess, NewWorkstream, PeopleSummary } from './WorkstreamControls';
import { useToast } from './Toast';
import { ActionScope } from './BoardActions';
import { WorkstreamHealth } from './Health';
import { ActivityDrawer, scopedEvents } from './ActivityPanel';
import { resetHistory } from './history';
import { ItemDialog } from './ItemDialog';
import { BoardLink, EmptyFinder, hasIdentity, Navigation, Rail, Star, type Open, type StreamCount } from './Rail';
import { boardURL, useRoute, type Selection } from './route';
import { boardPost, requestID, responseMessage } from './session';
import { SignIn } from './SignIn';
import { FlowView } from './Flow';
import { MyWork } from './MyWork';
import { OverviewControls, Portfolio, streamNeeds, useOverviewView } from './Portfolio';
import { ProposalPanel } from './ProposalPanel';
import { usePreferences } from './storage';
import { ThemeModeContext } from './theme';

const instanceName = document.querySelector<HTMLMetaElement>('meta[name="application-name"]')?.content || 'Metronome';

function plainClick(event: MouseEvent) {
  return event.button === 0 && !event.altKey && !event.ctrlKey && !event.metaKey && !event.shiftKey;
}

function Brand({ home }: { home: () => void }) {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const template = document.querySelector<HTMLTemplateElement>('#brand')!;
    ref.current!.replaceChildren(template.content.cloneNode(true));
  }, []);
  return <Stack ref={ref} direction="row" gap={2} alignItems="center" flexWrap="wrap" onClick={event => {
    if (!plainClick(event) || !(event.target instanceof Element) || !event.target.closest('.brand-link')) return;
    event.preventDefault();
    home();
  }} />;
}

function SidebarIcon() {
  return <svg width="18" height="18" viewBox="0 0 18 18" fill="none" stroke="currentColor" strokeWidth="1.6" aria-hidden="true" focusable="false">
    <rect x="2" y="3" width="14" height="12" rx="2" /><path d="M7 3v12" />
  </svg>;
}

function SunIcon() {
  return <svg width="18" height="18" viewBox="0 0 18 18" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round" aria-hidden="true" focusable="false">
    <circle cx="9" cy="9" r="3.25" /><path d="M9 1.5v2M9 14.5v2M1.5 9h2M14.5 9h2M3.7 3.7l1.4 1.4M12.9 12.9l1.4 1.4M3.7 14.3l1.4-1.4M12.9 5.1l1.4-1.4" />
  </svg>;
}

function MoonIcon() {
  return <svg width="18" height="18" viewBox="0 0 18 18" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinejoin="round" aria-hidden="true" focusable="false">
    <path d="M15 10.6A6.5 6.5 0 0 1 7.4 3 6.5 6.5 0 1 0 15 10.6Z" />
  </svg>;
}

function Capacity({ stream }: { stream: Workstream }) {
  return <Stack direction="row" gap={1} flexWrap="wrap" aria-label="Capacity">
    {stages.map(stage => <CapacityChip key={stage} stream={stream} stage={stage} named />)}
  </Stack>;
}

function SummaryTile({ label, value, note, highlight }: { label: string; value: string | number; note: string; highlight?: boolean }) {
  return <Paper variant="outlined" className={highlight ? 'tile needs' : 'tile'} sx={{
    flex: '1 1 180px',
    display: 'flex',
    flexDirection: 'column',
    gap: 0.25,
    px: 2,
    py: 1.25,
    bgcolor: 'var(--surface)',
    borderColor: highlight ? 'var(--focus)' : 'var(--border)',
  }}>
    <Typography component="span" sx={{ color: 'var(--muted)', fontSize: '0.75rem', textTransform: 'uppercase', letterSpacing: '0.06em', fontWeight: 600 }}>
      {label}
    </Typography>
    <Typography component="span" sx={{
      fontSize: '1.5rem', lineHeight: 1.2, fontWeight: 700, fontVariantNumeric: 'tabular-nums',
      color: highlight ? 'var(--accent-text)' : 'var(--text)',
    }}>
      {value}
    </Typography>
    <Typography component="span" sx={{ color: 'var(--muted)', fontSize: '0.8125rem' }}>{note}</Typography>
  </Paper>;
}

function visible(root: ParentNode, selector: string) {
  return [...root.querySelectorAll<HTMLElement>(selector)].filter(node => node.getClientRects().length);
}

export function App() {
  const { snapshot, refreshRevision, error, auth, connection, controls } = useBoard();
  const updatedText = useMemo(() => snapshot?.updated.toLocaleTimeString(), [snapshot?.updated]);
  const { route, navigate } = useRoute();
  const preferences = usePreferences();
  const { railHidden, setRailHidden } = preferences;
  const narrow = useMediaQuery('(max-width: 767px)');
  const [railOpen, setRailOpen] = useState(false);
  const [query, setQuery] = useState('');
  const focusTarget = useRef('');
  const previousItem = useRef<{ id: string; card?: string }>(null);
  const board = snapshot?.board;
  const lookup = board && lookupBoard(board, snapshot.events);
  const candidateItem = lookup?.items.get(route.item);
  const candidate = !route.workstream || route.workstream === candidateItem?.workstream ? candidateItem : undefined;
  const archiveKey = `${route.item}\0${route.workstream ?? ''}\0${auth.state}\0${auth.state === 'session' ? auth.actor : ''}`;
  const [archiveRead, setArchiveRead] = useState<{ key: string; board?: Board; error?: string; pending?: boolean }>();
  const hasBoard = !!board;
  useEffect(() => {
    setArchiveRead(undefined);
    if (!route.item || candidate || !hasBoard || auth.state === 'sign-in-required') return;
    const controller = new AbortController();
    const key = archiveKey;
    setArchiveRead({ key, pending: true });
    void (async () => {
      try {
        const response = await fetch('/v1/board?archived=true', {
          credentials: 'same-origin', cache: 'no-store', signal: controller.signal,
        });
        if (!response.ok) throw new Error(await responseMessage(response, `Item read failed (${response.status}).`));
        const inclusive = await response.json() as Board;
        if (!controller.signal.aborted) setArchiveRead({ key, board: inclusive });
      } catch (failure) {
        if (!controller.signal.aborted) setArchiveRead({ key, error: failure instanceof Error ? failure.message : 'Item read failed.' });
      }
    })();
    return () => controller.abort();
  }, [archiveKey, candidate?.id, hasBoard]);
  const archiveLookup = archiveRead?.key === archiveKey && archiveRead.board && snapshot ? lookupBoard(archiveRead.board, snapshot.events) : undefined;
  const archivedItem = archiveLookup?.items.get(route.item);
  const dialogLookup = candidate ? lookup : archiveLookup;
  const dialogItem = candidate ?? ((!route.workstream || route.workstream === archivedItem?.workstream) ? archivedItem : undefined);
  const item = !route.workstream || route.workstream === candidate?.workstream ? candidate : undefined;
  const workstream = route.workstream ?? (route.group !== undefined ? undefined : item?.workstream);
  const activeGroup = workstream ? undefined : route.group;
  const selection = { ...route, workstream, group: activeGroup };
  const selected = board?.workstreams.find(stream => stream.name === workstream);
  const signedOut = auth.state === 'sign-in-required';
  const actor = auth.state === 'session' ? auth.actor : undefined;
  const identity = actor ?? preferences.identity;
  const [signOutError, setSignOutError] = useState('');
  const [signingOut, setSigningOut] = useState(false);
  const signOutRequest = useRef<AbortController>(null);

  useEffect(() => () => signOutRequest.current?.abort(), []);

  async function signOut() {
    if (signOutRequest.current) return;
    const controller = new AbortController();
    signOutRequest.current = controller;
    controls.current?.beginSignOut();
    setSigningOut(true);
    setSignOutError('');
    try {
      const response = await boardPost('/v1/session/sign-out', undefined, requestID(), controller.signal);
      if (!response.ok) throw new Error(await responseMessage(response, `Sign-out failed (${response.status}).`));
    } catch (failure) {
      if (controller.signal.aborted) return;
      setSignOutError(failure instanceof Error ? `Could not confirm server sign-out: ${failure.message}` : 'Could not confirm server sign-out.');
    } finally {
      signOutRequest.current = null;
      if (!controller.signal.aborted) {
        controls.current?.resume('signed-out');
        setSigningOut(false);
      }
    }
  }

  useLayoutEffect(() => {
    if (route.item) previousItem.current = { id: route.item, card: route.fromCard };
    document.title = route.item ? `${item ? `${item.ref} ${item.title}` : route.item} · ${instanceName}` :
      selected ? `${selected.name} · ${instanceName}` :
      activeGroup !== undefined ? `${activeGroup || 'Unknown group'} · ${instanceName}` : instanceName;
  }, [route.item, route.fromCard, item?.ref, item?.title, selected?.name, activeGroup]);

  const focusRail = useCallback((selector: string) => {
    const target = visible(document, selector)[0];
    if (target) target.focus();
    else {
      focusTarget.current = selector;
      if (narrow) setRailOpen(true);
      else if (railHidden) setRailHidden(false);
    }
  }, [narrow, railHidden, setRailHidden]);
  useLayoutEffect(() => {
    if (narrow || railHidden || !focusTarget.current) return;
    const target = document.querySelector<HTMLElement>(focusTarget.current);
    if (!target) return;
    target.focus();
    focusTarget.current = '';
  });
  useLayoutEffect(() => {
    if (!narrow) setRailOpen(false);
  }, [narrow]);
  function railOpened() {
    document.querySelector<HTMLElement>(focusTarget.current || '#search')?.focus();
    focusTarget.current = '';
  }
  useEffect(() => {
    function keyboard(event: KeyboardEvent) {
      if (route.item || event.ctrlKey || event.metaKey || event.altKey || !(event.target instanceof HTMLElement)) return;
      const target = event.target;
      const finder = visible(document, '.finder-link');
      if (event.key === '/' && !target.matches('input, [contenteditable]')) {
        event.preventDefault();
        focusRail('#search');
        return;
      }
      if (target.id === 'search') {
        if (event.key === 'ArrowDown' && finder.length) {
          event.preventDefault();
          finder[0].focus();
        } else if (event.key === 'Enter') {
          const workstreams = visible(document, '#workstreams [data-key^="ws:"].finder-link');
          const unique = new Set(workstreams.map(link => link.getAttribute('href')));
          if (unique.size === 1) workstreams[0].click();
        }
        return;
      }
      const finderIndex = finder.indexOf(target);
      if (finderIndex >= 0 && ['ArrowUp', 'ArrowDown'].includes(event.key)) {
        event.preventDefault();
        finder[Math.max(0, Math.min(finder.length - 1, finderIndex + (event.key === 'ArrowUp' ? -1 : 1)))].focus();
        return;
      }
      const column = target.closest('[data-stage]');
      if (!column || !target.matches('[data-card]')) return;
      const cards = visible(column, '[data-card]');
      const index = cards.indexOf(target);
      let destination;
      switch (event.key) {
        case 'Home': destination = cards[0]; break;
        case 'End': destination = cards.at(-1); break;
        case 'ArrowUp': destination = cards[Math.max(0, index - 1)]; break;
        case 'ArrowDown': destination = cards[Math.min(cards.length - 1, index + 1)]; break;
        case 'ArrowLeft': case 'ArrowRight': {
          let sibling = event.key === 'ArrowLeft' ? column.previousElementSibling : column.nextElementSibling;
          while (sibling) {
            const other = visible(sibling, '[data-card]');
            if (other.length) { destination = other[Math.min(index, other.length - 1)]; break; }
            sibling = event.key === 'ArrowLeft' ? sibling.previousElementSibling : sibling.nextElementSibling;
          }
          break;
        }
        default: return;
      }
      event.preventDefault();
      destination?.focus();
    }
    document.addEventListener('keydown', keyboard);
    return () => document.removeEventListener('keydown', keyboard);
  }, [route.item, focusRail]);

  const open: Open = (event, url, key) => {
    if (!plainClick(event)) return;
    event.preventDefault();
    navigate(url, key);
    if (event.currentTarget.matches('.finder-link, .group-link')) {
      setQuery('');
      if (!key && !narrow) document.getElementById('view-title')?.focus({ preventScroll: true });
    }
    setRailOpen(false);
  };
  function home() {
    navigate('/');
    setQuery('');
    setRailOpen(false);
    document.getElementById('view-title')?.focus({ preventScroll: true });
  }
  function close() {
    if (route.fromCard) history.back();
    else navigate(boardURL({ ...selection, item: undefined }), undefined, true);
  }
  function restoreFocus() {
    const target = previousItem.current;
    if (!target) return;
    const cards = visible(document, '[data-card]').filter(card => card.dataset.card === target.id);
    const source = visible(document, '[data-key]').find(link => link.dataset.key === target.card);
    (source ?? cards.find(card => card.id === target.card) ?? cards.find(card => card.dataset.kind === 'item') ?? cards[0] ??
      document.getElementById('view-title'))?.focus();
    previousItem.current = null;
  }

  const mine = lookup ? actor === undefined ? mineItems(lookup, identity) : sessionMine(lookup, actor) : new Set<string>();
  const counts = new Map<string, StreamCount>(board?.workstreams.map(ws => [ws.name, { ws, activeCount: 0, mineCount: 0, runs: 0, asks: 0 }]));
  if (board && lookup) {
    for (const entry of board.items.filter(active)) {
      const stream = counts.get(entry.workstream);
      if (!stream) continue;
      stream.activeCount++;
      if (mine.has(entry.id)) stream.mineCount++;
      stream.asks += lookup.itemFlags.get(entry.id)?.length ?? 0;
    }
    for (const run of [...board.runs, ...(board.plan_runs ?? []), ...(board.release_runs ?? [])]) {
      const stream = counts.get(lookup.items.get(run.item_id || lookup.slices.get(run.slice_id)?.item_id)?.workstream ?? '');
      if (stream) stream.runs++;
    }
  }
  const normalized = query.trim().toLowerCase();
  const matchesItem = (entry: Item) => `${entry.ref} ${entry.title}`.toLowerCase().includes(normalized);
  const visibleStream = (stream?: StreamCount) => {
    if (!stream) return false;
    if (route.filter === 'favorites') return preferences.favorites.has(stream.ws.name);
    return route.filter === 'all' || stream.mineCount > 0 ||
      (actor !== undefined && stream.ws.owners?.includes(actor));
  };
  const streams = [...counts.values()].filter(stream => visibleStream(stream) &&
    (stream.ws.name.toLowerCase().includes(normalized) || (stream.ws.groups ?? []).some(group => group.includes(normalized))));
  const hasGroups = !!board?.workstreams.some(ws => (ws.groups?.length ?? 0) > 0);
  const groupStreamsSet = activeGroup !== undefined && board ? groupWorkstreams(board.workstreams, activeGroup) : undefined;
  const overviewStreams = activeGroup !== undefined ? streams.filter(stream => activeGroup !== '' && stream.ws.groups?.includes(activeGroup)) : streams;
  const groupTotalWorkstreams = activeGroup !== undefined && board ? board.workstreams.filter(ws => activeGroup !== '' && ws.groups?.includes(activeGroup)).length : board?.workstreams.length ?? 0;
  const groupedOverview = hasGroups && activeGroup === undefined ? groupStreams(overviewStreams) : [];
  const manyWorkstreams = (board?.workstreams.length ?? 0) > 6;
  const portfolioMode = !workstream && (hasGroups || manyWorkstreams);
  const [overviewView, setOverviewView] = useOverviewView();
  const [activityOpen, setActivityOpen] = useState(false);
  const historyOwner = auth.state === 'session' ? auth.actor : auth.state;
  useEffect(() => resetHistory, [historyOwner]);
  const [seenSeq, setSeenSeq] = useState<number>();
  const matches = normalized ? board?.items.filter(entry => active(entry) && visibleStream(counts.get(entry.workstream)) &&
    (route.filter !== 'mine' || mine.has(entry.id)) && matchesItem(entry)).slice(0, 8) ?? [] : [];
  const full = board && lookup && scopedBoard(board, { workstream, group: activeGroup }, lookup, mine, preferences.favorites);
  const scoped = board && lookup && scopedBoard(board, selection, lookup, mine, preferences.favorites);
  const myWork = !workstream && route.filter === 'mine' ? scoped?.items.filter(entry => active(entry) &&
    (matchesItem(entry) || entry.workstream.toLowerCase().includes(normalized) ||
      (lookup?.workstreams.get(entry.workstream)?.groups ?? []).some(group => group.includes(normalized)))) ?? [] : [];
  const focusMe = () => focusRail('#me');
  const empty = { filter: route.filter, identity, query: query.trim(), focusMe };
  const now = snapshot?.now ?? Date.now();
  const changes = snapshot?.changes;

  const activity = snapshot && lookup ? scopedEvents({ events: snapshot.events.recent, lookup, selection, mine, favorites: preferences.favorites, groupStreamsSet }) : undefined;
  const hasActivity = !!activity && (activity.entries.length > 0 || activity.unplaced > 0);
  const latestSeq = snapshot?.events.recent.at(-1)?.seq;
  useEffect(() => {
    if (latestSeq !== undefined && (seenSeq === undefined || activityOpen)) setSeenSeq(latestSeq);
  }, [latestSeq, activityOpen]);
  const newActivity = latestSeq !== undefined && seenSeq !== undefined && latestSeq > seenSeq && !activityOpen;
  const scopeLabel = selected?.name ?? (activeGroup !== undefined ? activeGroup || 'Unknown group' : route.filter === 'mine' ? 'My work' : route.filter === 'favorites' ? 'Favorites' : 'All workstreams');
  const { mode, toggle: toggleTheme } = useContext(ThemeModeContext);
  const toast = useToast();
  const nextMode = mode === 'dark' ? 'light' : 'dark';
  const attention = board && scoped && lookup ? attentionRows(scoped, lookup, now, actor) : [];
  const totalRuns = overviewStreams.reduce((sum, entry) => sum + entry.runs, 0);
  const totalReady = overviewStreams.reduce((sum, entry) => sum + entry.ws.usage.ready, 0);
  const visibleStreams = new Set(overviewStreams.map(entry => entry.ws.name));
  const totalReview = scoped?.slices.filter(slice => slice.status === 'in_review' &&
    visibleStreams.has(lookup?.items.get(slice.item_id)?.workstream ?? '')).length ?? 0;
  const approverCap = board?.limits?.per_approver ?? 0;
  const formatApprovers = (usage?: Record<string, number>) => {
    const entries = Object.entries(usage ?? {}).sort();
    return {
      anyOverCap: entries.some(([, used]) => used > approverCap),
      line: entries.map(([name, used]) => `${name} ${used}/${approverCap}${used > approverCap ? ' over cap' : ''}`).join(' · '),
    };
  };
  const globalApprovers = formatApprovers(board?.usage?.per_approver);
  const workstreamActions = actor === undefined || signingOut ? undefined : {
    actor, operator: auth.state === 'session' && auth.operator,
    refresh: () => { void controls.current?.refresh(true); },
    expired: () => controls.current?.requireSignIn('expired', true),
    checkSession: async () => { await controls.current?.checkSession(); },
  };
  const revision = snapshot?.events.recent.at(-1)?.seq;
  const framed = !narrow && !!board && !signedOut && route.proposal === undefined;
  const lanesFill = framed && !!selected && route.view !== 'flow';
  const newWorkstream = workstreamActions && auth.state === 'session' && auth.can_create_workstream ? <NewWorkstream actions={workstreamActions}
    created={name => { setRailOpen(false); history.pushState(null, '', boardURL({ workstream: name })); window.dispatchEvent(new PopStateEvent('popstate')); }} /> : undefined;

  return <ClockContext.Provider value={snapshot ? snapshot.now - +snapshot.updated : 0}><Navigation.Provider value={open}>
    <Box sx={framed ? { height: '100vh', display: 'flex', flexDirection: 'column', overflow: 'hidden' } : undefined}>
    <AppBar position="static" color="default" elevation={0} sx={framed ? { flex: 'none' } : undefined}>
      <Toolbar sx={{ gap: 1.5, flexWrap: 'wrap', py: 1.25, px: { xs: 2, md: 3 }, justifyContent: 'space-between' }}>
        <Stack direction="row" gap={1.5} alignItems="center" flexWrap="wrap">
          {route.proposal === undefined && !narrow && board && !signedOut && <IconButton id="rail-toggle" aria-expanded={!railHidden}
            aria-label={railHidden ? 'Show workstreams' : 'Hide workstreams'} title={railHidden ? 'Show workstreams' : 'Hide workstreams'}
            onClick={() => setRailHidden(!railHidden)} sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', color: 'var(--text)' }}>
            <SidebarIcon />
          </IconButton>}
          <Brand home={home} />
          <Typography id="host" variant="caption" color="text.secondary" className="mono" sx={{ overflowWrap: 'anywhere' }}>{location.host}</Typography>
        </Stack>
        <Stack direction="row" gap={1} alignItems="center" flexWrap="wrap">
          {connection && <Stack direction="row" alignItems="center" gap={0.75} sx={{
            px: 1.5, py: 0.5, border: '1px solid var(--border)', borderRadius: '999px', bgcolor: 'var(--surface)',
          }}>
            <Box component="span" aria-hidden="true" sx={{
              width: 8, height: 8, borderRadius: '50%',
              bgcolor: connection === 'Live' ? 'var(--ok)' : 'var(--warn)',
            }} />
            <Typography id="live" data-live={connection === 'Live' || undefined} variant="body2" color="text.secondary">{connection}</Typography>
          </Stack>}
          {auth.state === 'signed-in' && <Chip size="small" data-auth="signed-in" label={`Signed in as ${auth.actor}`} />}
          {auth.state === 'session' && <><Chip size="small" data-auth="session" label={`Signed in as ${auth.actor}`} />
            <Button onClick={signOut} disabled={signingOut}>Sign out</Button></>}
          {auth.state === 'anonymous' && <Chip size="small" data-auth="anonymous" label="Anonymous · read-only" />}
          {(auth.state === 'anonymous' || signedOut) && auth.browserSessions &&
            <SignIn complete={session => { setSignOutError(''); controls.current?.resume(session); }} disabled={signingOut}
              start={() => controls.current?.cancelRestart()} mode={auth.boardSignIn} ensureConfig={() => controls.current?.ensureConfig() ?? Promise.resolve(undefined)} />}
          {board && !signedOut && route.proposal === undefined && <Button id="activity-toggle" aria-haspopup="dialog" aria-expanded={activityOpen && hasActivity} disabled={!hasActivity} onClick={() => setActivityOpen(true)}>
            Activity{newActivity && <Box component="span" role="status" aria-label="New activity" sx={{ width: 8, height: 8, borderRadius: '50%', bgcolor: 'var(--focus)', ml: 0.75 }} />}
          </Button>}
          <IconButton id="mode" onClick={toggleTheme} aria-label={`Switch to ${nextMode} mode`} title={`Switch to ${nextMode} mode`}
            sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', color: 'var(--text)' }}>
            {nextMode === 'light' ? <SunIcon /> : <MoonIcon />}
          </IconButton>
        </Stack>
      </Toolbar>
    </AppBar>
    <Stack direction="row" alignItems={framed ? 'stretch' : 'flex-start'} sx={framed ? { flex: 1, minHeight: 0 } : undefined}>
      {route.proposal === undefined && !signedOut && board && (narrow || !railHidden) && <Rail {...{ board, selection, streams, matches, preferences, query, setQuery, narrow, focusMe, actor, newWorkstream }}
        explicitWorkstream={route.workstream} shown={railOpen} opened={railOpened} close={() => setRailOpen(false)} labelsFrom={full?.items ?? []} />}
      <Stack component="main" spacing={2} sx={{ flex: 1, minWidth: 0, p: { xs: 2, md: 3 }, overflowWrap: 'anywhere',
        ...(framed ? { minHeight: 0, overflowY: 'auto', pb: 0 } : undefined) }}>
        {route.proposal === undefined && narrow && board && !signedOut && <Button id="rail-toggle" aria-expanded={railOpen} aria-label={railOpen ? 'Hide workstreams' : 'Show workstreams'} onClick={() => setRailOpen(!railOpen)}
          sx={{ alignSelf: 'flex-start' }}>Workstreams</Button>}
        {signOutError && <Alert severity="warning">{signOutError}</Alert>}
        {route.proposal !== undefined && <ProposalPanel key={`${route.proposal}:${actor ?? ''}:${signingOut}`} id={route.proposal}
          actor={actor} active={!signingOut} refreshRevision={refreshRevision} refresh={() => { void controls.current?.refresh(true); }}
          expired={() => controls.current?.requireSignIn('expired', true)} />}
        {signedOut ? <Alert severity="warning" data-auth="sign-in-required">
          Sign-in required. {auth.browserSessions ? auth.reason === 'expired' ? 'Your board session expired.' :
            auth.reason === 'revoked' ? 'Your board session is no longer authorized.' : 'Sign in to continue.' :
            'This board needs an authenticating proxy that adds a bearer; reload after signing in.'}
        </Alert> : route.proposal === undefined && <>
          <ActionScope workstream statusAtEnd scope={selected?.name} actions={selected && board ? workstreamActions : undefined} toast={toast}>
          <Stack direction="row" alignItems="center" justifyContent="space-between" gap={1.5} flexWrap="wrap">
            <Stack direction="row" alignItems="center" gap={1} flexWrap="wrap">
              <Typography id="view-title" tabIndex={-1} component="h1" variant="h4" fontWeight={700} className={selected || activeGroup ? 'mono' : undefined}>
                {selected?.name ?? (activeGroup !== undefined ? activeGroup || 'Unknown group' : 'Workstream overview')}
              </Typography>
              {selected && <Star name={selected.name} preferences={preferences} compact />}
              {board && <ViewSwitch selection={selection} overview={!selected} />}
              {selected && !!selected.groups?.length && <Stack direction="row" gap={0.5} flexWrap="wrap" aria-label="Workstream groups">
                {selected.groups.map(group => <BoardLink key={group} underline="none" data-key={`header-group:${group}`}
                  selection={{ ...selection, workstream: undefined, group, item: undefined }}
                  sx={{
                    px: 1, py: 0.25, borderRadius: '999px', fontSize: '0.75rem', fontWeight: 600,
                    border: '1px solid var(--border)', bgcolor: 'var(--surface)', color: 'var(--muted)',
                    '&:hover': { borderColor: 'var(--focus)', color: 'var(--text)' },
                  }}
                  className="mono">{group}</BoardLink>)}
              </Stack>}
              {selected && <PeopleSummary key={`people:${selected.name}`} workstream={selected} actions={selected && board ? workstreamActions : undefined} revision={revision} />}
              {selected && board && <HeaderAccess key={selected.name} workstream={selected} actions={workstreamActions} revision={revision} />}
              {!selected && activeGroup !== undefined && <>
                <Chip size="small" data-tone="info" label="Group" />
                <BoardLink underline="hover" data-key="clear-group" selection={{ ...selection, group: undefined, item: undefined }}
                  sx={{ fontSize: '0.875rem' }}>All workstreams</BoardLink>
              </>}
            </Stack>
            {selected && board && full && <Stack direction="row" alignItems="center" gap={1.5} flexWrap="wrap">
              <Typography variant="body2" color="text.secondary">
                Plan gate: {planGateText(selected.plan_gate)}{selected.plan_auto_start ? ' · Plan auto-start: on' : ''} · {full.items.filter(entry => entry.status === 'done').length} done · {full.items.filter(entry => entry.status === 'dropped').length} dropped items · {full.slices.filter(slice => slice.status === 'merged').length} merged slices · {full.slices.filter(slice => slice.status === 'dropped').length} dropped slices not shown
              </Typography>
              <ApprovalChecks workstream={selected} />
              <LastActivity event={snapshot?.events.activity.get(selected.name)} lookup={lookup!} />
            </Stack>}
          </Stack>
          </ActionScope>
          {preferences.failed && <Alert severity="warning">Board preferences are not saved in this browser.</Alert>}
          {!board && !error && <CircularProgress aria-label="Loading board" />}
          {error && <Alert role="status" severity="warning">{snapshot ? `Not updated since ${snapshot.updated.toLocaleTimeString()}` : 'Not yet updated'}: {error}</Alert>}
          {portfolioMode && board && lookup && (() => {
            const flagged = new Set(attention.map(row => row.item?.workstream ?? ''));
            const needing = new Set(overviewStreams.filter(entry => streamNeeds(board, entry, flagged)).map(entry => entry.ws.name)).size;
            return <OverviewControls selection={selection} view={overviewView} setView={setOverviewView} showLayout={route.view !== 'flow'}
              counts={{ all: board.workstreams.length, mine: [...counts.values()].filter(entry => entry.mineCount > 0).length,
                favorites: board.workstreams.filter(ws => preferences.favorites.has(ws.name)).length, attention: needing }}
              summary={`${overviewStreams.length === board.workstreams.length ? '' : `${overviewStreams.length} of `}${board.workstreams.length} workstreams · ${needing} need attention · ${totalRuns} running · ${totalReady} ready · ${totalReview} in review${globalApprovers.anyOverCap ? ` · approver over cap: ${globalApprovers.line}` : ''}`} />;
          })()}
          {board && full && scoped && lookup && <Box sx={{ display: 'flex', flexDirection: 'column', gap: 2,
            ...(lanesFill ? { flex: 1, minHeight: 420 } : framed && !selected ? { flex: 1, minHeight: 0, overflowY: 'auto', pr: 0.5 } : undefined) }}>
            {route.view === 'flow' && (selected || !workstream) ? <FlowView board={board} lookup={lookup} refreshKey={revision} selection={selection}
              scopeNames={selected ? [selected.name] : overviewStreams.map(entry => entry.ws.name)}
              title={selected?.name ?? (activeGroup !== undefined ? activeGroup || 'Unknown group' : 'All workstreams')} /> : <>
            {!workstream && !portfolioMode && <Stack id="tiles" component="section" aria-label="Summary" direction="row" flexWrap="wrap" gap={1.5}>
              <SummaryTile label="Workstreams" value={overviewStreams.length}
                note={activeGroup !== undefined ? `of ${groupTotalWorkstreams} in group` : `of ${board.workstreams.length} total`} />
              <SummaryTile label="Needs attention" value={attention.length} highlight={attention.length > 0}
                note={attentionSummary(attention)} />
              <SummaryTile label="Running" value={totalRuns}
                note={`${totalReady} ready across view`} />
              <SummaryTile label="In review" value={totalReview} highlight={globalApprovers.anyOverCap}
                note={globalApprovers.line ? `Instance-wide approver load: ${globalApprovers.line}` : `Instance-wide approver cap: ${approverCap}`} />
            </Stack>}
            {route.label && !full.items.some(entry => entry.labels?.includes(route.label!)) && <Alert severity="warning">
              No items labelled {route.label}. <BoardLink data-key="unknown-label" selection={{ ...selection, item: undefined, label: undefined }}>Clear label</BoardLink>
            </Alert>}
            <Attention board={scoped} {...{ lookup, selection, now, actor }} />
            <Box id="lanes" sx={lanesFill ? { flex: 1, minHeight: 0, display: 'flex', flexDirection: 'column' } : undefined}>
              {selected ? <Stack key={selected.name} spacing={1.5} sx={lanesFill ? { flex: 1, minHeight: 0 } : undefined}>
                {route.filter === 'mine' && !hasIdentity(identity) && <EmptyFinder {...empty} surface="board" />}
                <WorkstreamHealth board={board} name={selected.name} />
                <Columns board={scoped} workstream={selected} framed={lanesFill} {...{ full, lookup, selection, changes }} />
              </Stack> : workstream ? <Alert severity="warning">No workstream named {workstream}. <BoardLink
                selection={{ ...selection, workstream: undefined, item: undefined }}>Show workstreams</BoardLink></Alert> : <Stack spacing={2}>
                {myWork.length > 0 && <MyWork items={myWork} {...{ lookup, selection }} />}
                {activeGroup !== undefined && groupTotalWorkstreams === 0 ? <Alert severity="warning">{activeGroup ? `No workstreams in group ${activeGroup}.` : 'No group specified.'} <BoardLink
                  data-key="empty-group" selection={{ ...selection, group: undefined, item: undefined }}>Show all workstreams</BoardLink></Alert> :
                overviewStreams.length ? hasGroups || manyWorkstreams ? <Portfolio board={board} selection={selection}
                  preferences={preferences} identity={identity}
                  view={overviewView}
                  attentionStreams={[...new Set(attention.map(row => row.item?.workstream ?? ''))].filter(Boolean)}
                  sections={hasGroups && activeGroup === undefined ? groupedOverview : [{ name: '', label: activeGroup || 'All workstreams', streams: overviewStreams }]}
                  activityFor={name => <LastActivity event={snapshot.events.activity.get(name)} lookup={lookup} />}
                  renderCard={(entry, heading, dataKey) => <OverviewCard key={dataKey} entry={entry} heading={heading} dataKey={dataKey}
                    activity={snapshot.events.activity.get(entry.ws.name)} {...{ selection, preferences, identity, lookup }} />} />
                  : <Box className="overview" sx={{ display: 'grid', gap: 2, gridTemplateColumns: 'repeat(auto-fit, minmax(min(280px, 100%), 1fr))' }}>
                  {overviewStreams.map(entry => <OverviewCard key={entry.ws.name} entry={entry} heading="h2"
                    dataKey={`overview:${entry.ws.name}`} activity={snapshot.events.activity.get(entry.ws.name)}
                    {...{ selection, preferences, identity, lookup }} />)}
                </Box> : <EmptyFinder {...empty} surface="overview" />}
              </Stack>}
            </Box>
            </>}
          </Box>}
        </>}
        {!error && !signedOut && !!changes?.size && <Typography role="status" color="text.secondary">
          {changes.size} changes since {snapshot?.previous?.toLocaleTimeString()}
        </Typography>}
        <Stack direction="row" alignItems="center" justifyContent="space-between" gap={2} flexWrap="wrap" sx={{ pt: 1, borderTop: '1px solid var(--border)',
          ...(framed ? { position: 'sticky', bottom: 0, bgcolor: 'var(--bg)', py: 0.5, mt: 'auto !important', flex: 'none', zIndex: 1 } : undefined) }}>
          <Typography id="updated" variant="caption" color="text.secondary">
            {snapshot ? `Last updated ${updatedText}` : signedOut ? 'Not yet updated' : ''}
          </Typography>
          {activity && route.proposal === undefined && !signedOut && <Stack component="section" id="events" direction="row" alignItems="center" gap={1.25}
            onClick={activity.entries.length || activity.unplaced ? event => {
              if (event.target instanceof Element && event.target.closest('a, button')) return;
              setActivityOpen(!activityOpen);
            } : undefined} sx={activity.entries.length || activity.unplaced ? { cursor: 'pointer' } : undefined}>
            <Typography component="h2" variant="caption" sx={{ fontWeight: 700 }}>Recent activity</Typography>
            <Typography variant="caption" color="text.secondary" sx={{ fontVariantNumeric: 'tabular-nums' }}>
              {activity.matching ? <>{activity.matching} {activity.matching === 1 ? 'event' : 'events'} · latest <RelativeTime at={activity.entries[0].event.at} /></> : 'No matching events'}
            </Typography>
            {(activity.entries.length > 0 || activity.unplaced > 0) && <Button size="small" data-key="events:toggle" aria-expanded={activityOpen} aria-controls="events-list"
              aria-label={activityOpen ? 'Hide recent activity' : 'Show recent activity'} onClick={() => setActivityOpen(!activityOpen)}
              sx={{ minHeight: 24, py: 0, fontSize: '0.75rem' }}>{activityOpen ? 'Hide' : 'Show'}</Button>}
            <ActivityDrawer open={activityOpen && hasActivity} onClose={() => setActivityOpen(false)} scopeLabel={scopeLabel} activity={activity} lookup={lookup} />
          </Stack>}
        </Stack>
      </Stack>
    </Stack>
    {route.proposal === undefined && !signedOut && <ItemDialog {...{ selection, close, restoreFocus }} item={dialogItem} lookup={dialogLookup}
      readError={archiveRead?.key === archiveKey ? archiveRead.error : undefined}
      pending={(!board && !error) || (!!route.item && !candidate && !!board && (archiveRead?.key !== archiveKey || !!archiveRead.pending))}
      events={snapshot?.events.recent ?? []} actions={actor === undefined || signingOut || !candidate ? undefined : {
        actor, operator: auth.state === 'session' && auth.operator, proposal: item && board?.proposals?.[item.id], refresh: () => { void controls.current?.refresh(true); },
        expired: () => controls.current?.requireSignIn('expired', true), checkSession: async () => { await controls.current?.checkSession(); },
      }} />}
    </Box>
  </Navigation.Provider></ClockContext.Provider>;
}

function ViewSwitch({ selection, overview }: { selection: Selection; overview: boolean }) {
  const base = { ...selection, item: undefined };
  const link = (view: Selection['view'], label: string) => <BoardLink key={label} underline="none" data-key={`view:${label.toLowerCase()}`}
    aria-current={selection.view === view ? 'page' : undefined} selection={{ ...base, view }}
    sx={{
      px: 1.25, py: 0.375, fontSize: '0.8125rem', fontWeight: 600, color: 'var(--muted)',
      '&:hover': { color: 'var(--text)' },
      '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)' },
    }}>{label}</BoardLink>;
  return <Stack direction="row" role="group" aria-label="View" sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', overflow: 'hidden' }}>
    {link(undefined, overview ? 'Overview' : 'Board')}{link('flow', 'Flow')}
  </Stack>;
}

function OverviewCard({ entry, selection, preferences, identity, activity, lookup, heading, dataKey }: {
  entry: StreamCount; selection: Selection; preferences: ReturnType<typeof usePreferences>;
  identity: string; activity?: BoardEvent; lookup: Lookup; heading: 'h2' | 'h3'; dataKey: string;
}) {
  const { ws, asks, runs, mineCount } = entry;
  return <Paper component="section" variant="outlined" className="overview-card" data-workstream={ws.name}
    sx={{ p: 2, bgcolor: 'var(--surface)', borderColor: asks > 0 ? 'var(--focus)' : 'var(--border)', display: 'flex', flexDirection: 'column', gap: 1.25 }}>
    <Stack direction="row" alignItems="center" justifyContent="space-between" gap={1}>
      <Stack direction="row" alignItems="center" gap={1} minWidth={0}>
        <Box component="span" aria-hidden="true" sx={{
          width: 9, height: 9, borderRadius: '50%', flex: 'none',
          bgcolor: runs > 0 ? 'var(--ok)' : asks > 0 ? 'var(--focus)' : 'var(--muted)',
        }} />
        <Typography component={heading} variant="h6" className="mono">
          <BoardLink underline="hover" selection={{ ...selection, workstream: ws.name, group: undefined, item: undefined }} data-key={dataKey}>{ws.name}</BoardLink>
        </Typography>
      </Stack>
      <Star name={ws.name} preferences={preferences} compact />
    </Stack>
    <Capacity stream={ws} />
    <Typography variant="body2" color="text.secondary">Plan gate: {planGateText(ws.plan_gate)}{ws.plan_auto_start ? ' · Plan auto-start: on' : ''}</Typography>
    <ApprovalChecks workstream={ws} />
    <Typography variant="body2" color="text.secondary" sx={{ fontVariantNumeric: 'tabular-nums' }}>
      {ws.usage.ready} ready · {runs} running · {asks} {asks === 1 ? 'ask' : 'asks'}{identity ? ` · ${mineCount} mine` : ''}
    </Typography>
    <Box sx={{ pt: 1, borderTop: '1px solid var(--border)' }}>
      <LastActivity event={activity} lookup={lookup} />
    </Box>
  </Paper>;
}

function ApprovalChecks({ workstream }: { workstream: Workstream }) {
  const checks = workstream.review?.approval_checks ?? [];
  return checks.length > 0 && <Typography variant="body2" color="text.secondary" data-approval-checks={workstream.name}>
    Approval checks (left out of green checks, still needed to merge): {checks.join(', ')}
  </Typography>;
}

function LastActivity({ event, lookup }: { event?: BoardEvent; lookup: Lookup }) {
  return <Typography className="last-activity" color="text.secondary">
    {event ? <><RelativeTime at={event.at} /> · {eventSentence(event, lookup)}</> : 'No activity recorded'}
  </Typography>;
}
