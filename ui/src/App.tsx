import { Alert, AppBar, Box, Button, Chip, CircularProgress, Paper, Stack, Toolbar, Typography, useMediaQuery } from '@mui/material';
import { useEffect, useLayoutEffect, useRef, useState, type MouseEvent } from 'react';
import { stages, useBoard, type Item, type Workstream } from './api';
import { Attention } from './Attention';
import { ClockContext } from './clock';
import { CapacityChip, Columns, ItemCard, RelativeTime } from './Columns';
import { active, lookupBoard, mineItems, planGateText, scopedBoard, sessionMine, type Lookup } from './derive';
import { eventPlacement, eventSentence, type BoardEvent } from './events';
import { WorkstreamHealth } from './Health';
import { EventRow, ItemDialog } from './ItemDialog';
import { BoardLink, EmptyFinder, hasIdentity, Navigation, Rail, Star, type Open, type StreamCount } from './Rail';
import { boardURL, useRoute, type Selection } from './route';
import { boardPost, requestID, responseMessage } from './session';
import { SignIn } from './SignIn';
import { ProposalPanel } from './ProposalPanel';
import { usePreferences } from './storage';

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

function Capacity({ stream }: { stream: Workstream }) {
  return <Stack direction="row" gap={1} flexWrap="wrap" aria-label="Capacity">
    {stages.map(stage => <CapacityChip key={stage} stream={stream} stage={stage} named />)}
  </Stack>;
}

function Activity({ events, lookup, selection, mine, favorites }: {
  events: BoardEvent[]; lookup: Lookup; selection: Selection; mine: Set<string>; favorites: Set<string>;
}) {
  let unplaced = 0;
  const entries = [];
  for (const event of events.slice().reverse()) {
    const { item, workstream } = eventPlacement(event, lookup);
    if (selection.workstream && workstream && workstream !== selection.workstream) continue;
    if (selection.workstream && !workstream || (selection.label || selection.filter === 'mine') && !item) {
      unplaced++;
      continue;
    }
    if (selection.label && !item?.labels?.includes(selection.label)) continue;
    if (selection.filter === 'mine' && !mine.has(item?.id ?? '')) continue;
    if (selection.filter === 'favorites' && !selection.workstream && !favorites.has(workstream ?? '')) continue;
    if (entries.length < 30) entries.push({ event, prefix: !selection.workstream && workstream ? `${workstream} · ` : '' });
  }
  return <Box component="section" id="events">
    <Typography component="h2" variant="h6">Recent activity</Typography>
    {entries.length ? <ol>{entries.map(({ event, prefix }) => <EventRow key={event.id} {...{ event, prefix, lookup }} />)}</ol> :
      <Typography color="text.secondary">No matching events</Typography>}
    {!!unplaced && <Typography color="text.secondary">{unplaced} recent events could not be placed in this view</Typography>}
  </Box>;
}

function visible(root: ParentNode, selector: string) {
  return [...root.querySelectorAll<HTMLElement>(selector)].filter(node => node.getClientRects().length);
}

export function App() {
  const { snapshot, error, auth, connection, controls } = useBoard();
  const { route, navigate } = useRoute();
  const preferences = usePreferences();
  const narrow = useMediaQuery('(max-width: 767px)');
  const [railOpen, setRailOpen] = useState(false);
  const [query, setQuery] = useState('');
  const focusTarget = useRef('');
  const previousItem = useRef<{ id: string; card?: string }>(null);
  const board = snapshot?.board;
  const lookup = board && lookupBoard(board, snapshot.events);
  const candidate = lookup?.items.get(route.item);
  const item = !route.workstream || route.workstream === candidate?.workstream ? candidate : undefined;
  const workstream = route.workstream ?? item?.workstream;
  const selection = { ...route, workstream };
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
      selected ? `${selected.name} · ${instanceName}` : instanceName;
  }, [route.item, route.fromCard, item?.ref, item?.title, selected?.name]);

  function focusRail(selector: string) {
    const target = visible(document, selector)[0];
    if (target) target.focus();
    else {
      focusTarget.current = selector;
      setRailOpen(true);
    }
  }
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
          if (workstreams.length === 1) workstreams[0].click();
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
  }, [route.item]);

  const open: Open = (event, url, key) => {
    if (!plainClick(event)) return;
    event.preventDefault();
    navigate(url, key);
    if (event.currentTarget.matches('.finder-link')) {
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
  const visibleStream = (stream?: StreamCount) => stream && (route.filter === 'all' ||
    (route.filter === 'favorites' ? preferences.favorites.has(stream.ws.name) : stream.mineCount > 0));
  const streams = [...counts.values()].filter(stream => visibleStream(stream) && stream.ws.name.toLowerCase().includes(normalized));
  const matches = normalized ? board?.items.filter(entry => active(entry) && visibleStream(counts.get(entry.workstream)) &&
    (route.filter !== 'mine' || mine.has(entry.id)) && matchesItem(entry)).slice(0, 8) ?? [] : [];
  const full = board && lookup && scopedBoard(board, { workstream }, lookup, mine, preferences.favorites);
  const scoped = board && lookup && scopedBoard(board, selection, lookup, mine, preferences.favorites);
  const myWork = !workstream && route.filter === 'mine' ? scoped?.items.filter(entry => active(entry) &&
    (matchesItem(entry) || entry.workstream.toLowerCase().includes(normalized))) ?? [] : [];
  const focusMe = () => focusRail('#me');
  const empty = { filter: route.filter, identity, query: query.trim(), focusMe };
  const now = snapshot?.now ?? Date.now();
  const changes = snapshot?.changes;

  return <ClockContext.Provider value={snapshot ? snapshot.now - +snapshot.updated : 0}><Navigation.Provider value={open}>
    <AppBar position="static" color="default" elevation={0}>
      <Toolbar sx={{ gap: 2, flexWrap: 'wrap', py: 1 }}><Brand home={home} />
        <Typography id="host" color="text.secondary" sx={{ overflowWrap: 'anywhere' }}>{location.host}</Typography>
        {auth.state === 'signed-in' && <Chip data-auth="signed-in" label={`Signed in as ${auth.actor}`} />}
        {auth.state === 'session' && <><Chip data-auth="session" label={`Signed in as ${auth.actor}`} />
          <Button onClick={signOut} disabled={signingOut}>Sign out</Button></>}
        {auth.state === 'anonymous' && <Chip data-auth="anonymous" label="Anonymous · read-only" />}
        {(auth.state === 'anonymous' || signedOut) && auth.browserSessions &&
          <SignIn complete={session => { setSignOutError(''); controls.current?.resume(session); }} disabled={signingOut} />}
        {connection && <Typography id="live" data-live={connection === 'Live' || undefined} color="text.secondary">{connection}</Typography>}
      </Toolbar>
    </AppBar>
    <Stack direction="row" alignItems="flex-start">
      {route.proposal === undefined && !signedOut && board && <Rail {...{ board, selection, streams, matches, preferences, query, setQuery, narrow, focusMe, actor }}
        explicitWorkstream={route.workstream} shown={railOpen} opened={railOpened} close={() => setRailOpen(false)} labelsFrom={full?.items ?? []} />}
      <Stack component="main" spacing={2} sx={{ flex: 1, minWidth: 0, p: { xs: 2, md: 3 }, overflowWrap: 'anywhere' }}>
        {route.proposal === undefined && narrow && board && !signedOut && <Button id="rail-toggle" aria-expanded={railOpen} onClick={() => setRailOpen(!railOpen)}
          sx={{ alignSelf: 'flex-start' }}>Workstreams</Button>}
        {signOutError && <Alert severity="warning">{signOutError}</Alert>}
        {route.proposal !== undefined && <ProposalPanel key={`${route.proposal}:${actor ?? ''}:${signingOut}`} id={route.proposal}
          actor={actor} active={!signingOut} updated={snapshot?.updated} refresh={() => { void controls.current?.refresh(true); }}
          expired={() => controls.current?.requireSignIn('expired')} />}
        {signedOut ? <Alert severity="warning" data-auth="sign-in-required">
          Sign-in required. {auth.browserSessions ? auth.reason === 'expired' ? 'Your board session expired.' :
            auth.reason === 'revoked' ? 'Your board session is no longer authorized.' : 'Sign in to continue.' :
            'This board needs an authenticating proxy that adds a bearer; reload after signing in.'}
        </Alert> : route.proposal === undefined && <>
          <Stack direction="row" alignItems="center" gap={1}>
            <Typography id="view-title" tabIndex={-1} component="h1" variant="h4" fontWeight={700}>{selected?.name ?? 'Workstream overview'}</Typography>
            {selected && <Star name={selected.name} preferences={preferences} />}
          </Stack>
          {preferences.failed && <Alert severity="warning">Favorites and identity are not saved in this browser.</Alert>}
          {!board && !error && <CircularProgress aria-label="Loading board" />}
          {error && <Alert role="status" severity="warning">{snapshot ? `Not updated since ${snapshot.updated.toLocaleTimeString()}` : 'Not yet updated'}: {error}</Alert>}
          {board && full && scoped && lookup && <>
            {route.label && !full.items.some(entry => entry.labels?.includes(route.label!)) && <Alert severity="warning">
              No items labelled {route.label}. <BoardLink data-key="unknown-label" selection={{ ...selection, item: undefined, label: undefined }}>Clear label</BoardLink>
            </Alert>}
            <Attention board={scoped} {...{ lookup, selection, now }} />
            <Box id="lanes">
              {selected ? <Stack spacing={2}>
                {route.filter === 'mine' && !hasIdentity(identity) && <EmptyFinder {...empty} surface="board" />}
                <Capacity stream={selected} />
                <Typography color="text.secondary">Plan gate: {planGateText(selected.plan_gate)}</Typography>
                <Typography color="text.secondary">{full.items.filter(entry => entry.status === 'done').length} done · {full.items.filter(entry => entry.status === 'dropped').length} dropped · {full.slices.filter(slice => slice.status === 'merged').length} merged slices not shown</Typography>
                <LastActivity event={snapshot.events.activity.get(selected.name)} lookup={lookup} />
                <WorkstreamHealth board={board} name={selected.name} />
                <Columns board={scoped} workstream={selected} {...{ full, lookup, selection, changes }} />
              </Stack> : workstream ? <Alert severity="warning">No workstream named {workstream}. <BoardLink
                selection={{ ...selection, workstream: undefined, item: undefined }}>Show workstreams</BoardLink></Alert> : <Stack spacing={2}>
                {myWork.length > 0 && <Box component="section" className="my-work">
                  <Typography component="h2" variant="h6">My work</Typography>
                  <Stack spacing={1}>{myWork.map(entry => <ItemCard key={entry.id} item={entry} {...{ lookup, selection, changes }} />)}</Stack>
                </Box>}
                {streams.length ? <Box className="overview" sx={{ display: 'grid', gap: 2, gridTemplateColumns: 'repeat(auto-fit, minmax(min(250px, 100%), 1fr))' }}>
                  {streams.map(({ ws, asks, runs, mineCount }) => <Paper component="section" className="overview-card" data-workstream={ws.name} key={ws.name} sx={{ p: 2 }}>
                    <Stack direction="row" alignItems="center" gap={1}><Typography component="h2" variant="h6"><BoardLink
                      selection={{ ...selection, workstream: ws.name, item: undefined }} data-key={`overview:${ws.name}`}>{ws.name}</BoardLink></Typography>
                      <Star name={ws.name} preferences={preferences} /></Stack>
                    <Capacity stream={ws} />
                    <Typography color="text.secondary">Plan gate: {planGateText(ws.plan_gate)}</Typography>
                    <Typography color="text.secondary">{ws.usage.ready} ready · {runs} running · {asks} {asks === 1 ? 'ask' : 'asks'}{identity ? ` · ${mineCount} mine` : ''}</Typography>
                    <LastActivity event={snapshot.events.activity.get(ws.name)} lookup={lookup} />
                  </Paper>)}
                </Box> : <EmptyFinder {...empty} surface="overview" />}
              </Stack>}
            </Box>
            <Box component="section" id="reviewers">
              <Typography component="h2" variant="h6">Per approver (cap {board.limits?.per_approver ?? 0})</Typography>
              <Typography color="text.secondary">{Object.entries(board.usage?.per_approver ?? {}).sort().map(([name, count]) =>
                `${name} ${count}/${board.limits?.per_approver ?? 0}${count > (board.limits?.per_approver ?? 0) ? ' over cap' : ''}`).join(' · ') || 'No PRs in review'}</Typography>
            </Box>
            <Activity events={snapshot.events.recent} favorites={preferences.favorites} {...{ lookup, selection, mine }} />
          </>}
        </>}
        {!error && !signedOut && !!changes?.size && <Typography role="status" color="text.secondary">
          {changes.size} changes since {snapshot?.previous?.toLocaleTimeString()}
        </Typography>}
        <Typography id="updated" variant="caption" color="text.secondary">{snapshot ? `Last updated ${snapshot.updated.toLocaleTimeString()}` :
          signedOut ? 'Not yet updated' : ''}</Typography>
      </Stack>
    </Stack>
    {route.proposal === undefined && !signedOut && <ItemDialog {...{ selection, item, lookup, close, restoreFocus }} pending={!board && !error}
      events={snapshot?.events.recent ?? []} actions={actor === undefined || signingOut ? undefined : {
        actor, proposal: item && board?.proposals?.[item.id], refresh: () => { void controls.current?.refresh(true); },
        expired: () => controls.current?.requireSignIn('expired'), checkSession: async () => { await controls.current?.checkSession(); },
      }} />}
  </Navigation.Provider></ClockContext.Provider>;
}

function LastActivity({ event, lookup }: { event?: BoardEvent; lookup: Lookup }) {
  return <Typography className="last-activity" color="text.secondary">
    {event ? <><RelativeTime at={event.at} /> · {eventSentence(event, lookup)}</> : 'No activity recorded'}
  </Typography>;
}
