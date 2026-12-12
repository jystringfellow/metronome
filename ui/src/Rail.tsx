import { Accordion, AccordionDetails, AccordionSummary, Box, Button, Chip, Drawer, IconButton, Link, Stack, TextField, Typography } from '@mui/material';
import { createContext, useContext, useEffect, useState, type ComponentProps, type MouseEvent, type ReactNode } from 'react';
import type { Board, Item, Workstream } from './api';
import { active, groupStreams } from './derive';
import { FinderHealth, workstreamLoops } from './Health';
import { boardURL, type Filter, type Selection } from './route';
import type { Preferences } from './storage';

export type Open = (event: MouseEvent<HTMLAnchorElement>, url: string, key?: string) => void;
export const Navigation = createContext<Open>(() => {});
export function BoardLink({ selection, ...props }: { selection: Selection } & ComponentProps<typeof Link>) {
  const open = useContext(Navigation);
  const url = boardURL(selection);
  return <Link {...props} href={url} onClick={event => open(event, url, selection.item ? event.currentTarget.dataset.key : undefined)} />;
}

export function Star({ name, preferences, compact }: { name: string; preferences: Preferences; compact?: boolean }) {
  const selected = preferences.favorites.has(name);
  return <IconButton aria-label={`Favorite ${name}`} aria-pressed={selected} onClick={() => preferences.toggleFavorite(name)}
    size={compact ? 'small' : 'medium'} sx={compact ? { p: 0.5, color: selected ? 'var(--warn)' : 'var(--muted)', '& span': { fontSize: '0.9375rem', lineHeight: 1 } } : undefined}>
    <span aria-hidden="true">{selected ? '★' : '☆'}</span>
  </IconButton>;
}

export type StreamCount = { ws: Workstream; activeCount: number; mineCount: number; runs: number; asks: number };
export const hasIdentity = (value: string) => value.split(',').some(name => name.trim());
function identityTokens(value: string) {
  return value.split(',').map(name => name.trim()).filter(Boolean);
}
export function EmptyFinder({ filter, identity, query, focusMe, surface }: {
  filter?: Filter; identity: string; query: string; focusMe: () => void; surface: string;
}) {
  if (filter === 'mine' && !hasIdentity(identity)) return <Button data-key={`${surface}:set-me`} onClick={focusMe}>
    Set who you are in the Me field to see your work
  </Button>;
  return <Typography color="text.secondary">{query ? `No workstream matches “${query}”` :
    filter === 'favorites' ? 'No favorites yet. Star a workstream to keep it here.' :
    filter === 'mine' ? 'No matching work for your identity.' : 'No workstreams'}</Typography>;
}

const recentKey = 'metronome.recent';
function readRecent(): string[] {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem(recentKey) ?? '[]');
    return Array.isArray(parsed) ? parsed.filter((value): value is string => typeof value === 'string').slice(0, 5) : [];
  } catch {
    return [];
  }
}

export function Rail({ board, selection, explicitWorkstream, streams, matches, labelsFrom, preferences, query, setQuery, narrow, shown, close, opened, focusMe, actor, newWorkstream }: {
  board: Board; selection: Selection; streams: StreamCount[]; matches: Item[]; labelsFrom: Item[]; preferences: Preferences;
  query: string; setQuery: (value: string) => void; narrow: boolean; shown: boolean; close: () => void; opened: () => void; focusMe: () => void;
  explicitWorkstream?: string; actor?: string; newWorkstream?: ReactNode;
}) {
  const [identity, setIdentity] = useState(preferences.identity);
  useEffect(() => setIdentity(preferences.identity), [preferences.identity]);
  function save(nextValue = identity) {
    if (actor !== undefined) return;
    const trimmed = nextValue.trim();
    setIdentity(trimmed);
    if (trimmed !== preferences.identity) preferences.setIdentity(trimmed);
  }
  function removeIdentity(index: number) {
    if (actor !== undefined) return;
    const remaining = identityTokens(identity).filter((_, position) => position !== index).join(', ');
    setIdentity(remaining);
    preferences.setIdentity(remaining);
  }
  const meTokens = identityTokens(actor ?? identity);
  const counts = new Map<string, number>();
  for (const item of labelsFrom.filter(active)) {
    for (const label of item.labels ?? []) counts.set(label, (counts.get(label) ?? 0) + 1);
  }
  const labels = [...counts].sort(([left, count], [right, other]) => other - count || left.localeCompare(right));
  if (selection.label && !counts.has(selection.label)) labels.unshift([selection.label, 0]);
  const labelLink = ([label, count]: [string, number]) => <BoardLink key={label} data-key={`label:${label}`}
    underline="none"
    sx={{
      px: 1, py: 0.375, borderRadius: 'var(--radius-s)', fontSize: '0.8125rem', color: 'var(--muted)',
      fontVariantNumeric: 'tabular-nums',
      '&:hover': { bgcolor: 'var(--surface-2)', color: 'var(--text)' },
      '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)', fontWeight: 600 },
    }}
    selection={{ ...selection, item: undefined, label }} aria-current={selection.label === label ? 'page' : undefined}>{label} · {count}</BoardLink>;
  const [collapsedGroups, setCollapsedGroups] = useState<Set<string>>(() => new Set());
  const [openGroups, setOpenGroups] = useState<Set<string>>(() => new Set());
  const [recent, setRecent] = useState<string[]>(readRecent);
  const visitedWorkstream = selection.workstream;
  useEffect(() => {
    if (!visitedWorkstream) return;
    const groups = board.workstreams.find(ws => ws.name === visitedWorkstream)?.groups;
    const owning = groups?.length ? groups : ['ungrouped'];
    setOpenGroups(current => owning.every(group => current.has(group)) ? current : new Set([...current, ...owning]));
    setRecent(current => {
      const next = [visitedWorkstream, ...current.filter(name => name !== visitedWorkstream)].slice(0, 5);
      try { localStorage.setItem(recentKey, JSON.stringify(next)); } catch { return next; }
      return next;
    });
  }, [visitedWorkstream]);
  function toggleGroup(sectionKey: string) {
    setCollapsedGroups(current => {
      const next = new Set(current);
      if (next.has(sectionKey)) next.delete(sectionKey);
      else next.add(sectionKey);
      return next;
    });
  }
  const hasGroups = board.workstreams.some(ws => (ws.groups?.length ?? 0) > 0);
  const grouped = hasGroups ? groupStreams(streams) : [];
  const compactRail = hasGroups && board.workstreams.length > 12 && !query.trim();
  const renderStreamRow = ({ ws, activeCount, mineCount }: StreamCount, sectionKey?: string) => {
    const loops = workstreamLoops(board, ws.name);
    const healthId = sectionKey ? `finder-health:${sectionKey}:${ws.name}` : `finder-health-${ws.name}`;
    return <Box key={sectionKey ? `${sectionKey}:${ws.name}` : ws.name}>
      <Stack direction="row" alignItems="center" gap={0.75}>
        <BoardLink data-key={sectionKey ? `ws:${sectionKey}:${ws.name}` : `ws:${ws.name}`} className="finder-link mono" underline="none"
          selection={{ ...selection, workstream: ws.name, group: undefined, item: undefined }}
          sx={{
            flex: 1, minWidth: 0, px: 1, py: 0.375, borderRadius: '8px', fontSize: '0.8125rem', fontWeight: 600,
            color: 'var(--text)',
            '&:hover': { bgcolor: 'var(--surface-2)' },
            '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)' },
          }}
          aria-current={selection.workstream === ws.name ? 'page' : undefined}
          aria-describedby={loops.length ? healthId : undefined}>{ws.name}</BoardLink>
        <Typography variant="caption" color="text.secondary" sx={{ fontVariantNumeric: 'tabular-nums' }}>
          {selection.filter === 'mine' ? `${mineCount} mine` : activeCount}
        </Typography>
        <Star name={ws.name} preferences={preferences} compact />
      </Stack>
      <FinderHealth name={ws.name} loops={loops} id={healthId} />
    </Box>;
  };
  const sectionLabel = { px: 1, fontSize: '0.6875rem', fontWeight: 700, textTransform: 'uppercase', letterSpacing: '0.06em', color: 'var(--muted)' } as const;
  return <Drawer variant={narrow ? 'temporary' : 'permanent'} open={!narrow || shown} onClose={close}
    slotProps={{ transition: { onEnter: opened } }}
    ModalProps={{ disableAutoFocus: true }} sx={{ flex: '0 0 264px', '& .MuiDrawer-paper': {
      width: 264, position: narrow ? 'fixed' : 'relative', overflowWrap: 'anywhere',
      bgcolor: 'var(--surface)', borderRight: '1px solid var(--border)',
    } }}>
    <Stack component="nav" aria-label="Workstream finder" id="rail" spacing={2} p={2}>
      <TextField id="search" label="Search" size="small" value={query} onChange={event => setQuery(event.target.value)}
        slotProps={{ htmlInput: { 'aria-label': 'Find a workstream or item' } }} />
      {!compactRail && <Stack direction="row" gap={0.75} id="tabs">
        {(['all', 'favorites', 'mine'] as const).map(filter => <BoardLink key={filter} data-key={`tab:${filter}`}
          underline="none"
          sx={{
            px: 1.25, py: 0.5, borderRadius: '8px', fontSize: '0.8125rem', fontWeight: 600,
            border: '1px solid var(--border)', color: 'var(--muted)',
            '&:hover': { borderColor: 'var(--text)', color: 'var(--text)' },
            '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)', borderColor: 'var(--focus)' },
          }}
          selection={{ ...selection, workstream: explicitWorkstream, filter, item: undefined }}
          aria-current={(selection.filter ?? 'all') === filter ? 'page' : undefined}>{filter[0].toUpperCase() + filter.slice(1)}</BoardLink>)}
      </Stack>}
      {compactRail && selection.filter && selection.filter !== 'all' && <BoardLink data-key="clear-filter" underline="hover" sx={{ fontSize: '0.8125rem' }}
        selection={{ ...selection, workstream: explicitWorkstream, filter: 'all', item: undefined }}>Showing {selection.filter} only. Show all</BoardLink>}
      {newWorkstream}
      <Stack spacing={0.25} id="workstreams" aria-label="Workstreams">
        {hasGroups && <BoardLink data-key="group:" className="group-link" underline="none"
          selection={{ ...selection, workstream: undefined, group: undefined, item: undefined }}
          sx={{
            px: 1, py: 0.5, borderRadius: '8px', fontSize: '0.8125rem', fontWeight: 600, color: 'var(--muted)',
            '&:hover': { bgcolor: 'var(--surface-2)', color: 'var(--text)' },
            '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)' },
          }}
          aria-current={!selection.workstream && selection.group === undefined ? 'page' : undefined}>All workstreams</BoardLink>}
        {compactRail ? <>
          <Typography sx={sectionLabel}>Favorites</Typography>
          {streams.filter(entry => preferences.favorites.has(entry.ws.name)).map(entry => renderStreamRow(entry, 'favorites'))}
          {!streams.some(entry => preferences.favorites.has(entry.ws.name)) && <Typography variant="body2" color="text.secondary" sx={{ px: 1 }}>Star a workstream to keep it here.</Typography>}
          {(() => {
            const recents = recent.filter(name => !preferences.favorites.has(name)).map(name => streams.find(entry => entry.ws.name === name)).filter((entry): entry is StreamCount => !!entry);
            return recents.length > 0 && <>
              <Typography sx={{ ...sectionLabel, pt: 1 }}>Recent</Typography>
              {recents.map(entry => renderStreamRow(entry, 'recent'))}
            </>;
          })()}
          <Typography sx={{ ...sectionLabel, pt: 1 }}>Groups</Typography>
          {grouped.map(group => {
            const key = group.name || 'ungrouped';
            const expanded = openGroups.has(key);
            const listId = `rail-group-members:${key}`;
            return <Box key={key} className="rail-group" data-group={group.name}>
              <Stack direction="row" alignItems="center" gap={0.25}>
                <IconButton size="small" aria-expanded={expanded} aria-controls={listId} data-group-toggle={key}
                  aria-label={`${expanded ? 'Collapse' : 'Expand'} group ${group.label}`}
                  onClick={() => setOpenGroups(current => {
                    const next = new Set(current);
                    if (next.has(key)) next.delete(key);
                    else next.add(key);
                    return next;
                  })} sx={{ width: 24, height: 24, fontSize: '0.75rem', color: 'var(--muted)' }}>
                  <span aria-hidden="true">{expanded ? '▾' : '▸'}</span>
                </IconButton>
                {group.name ? <BoardLink data-key={`group:${group.name}`} className="group-link" underline="none"
                  selection={{ ...selection, workstream: undefined, group: group.name, item: undefined }}
                  sx={{
                    display: 'flex', flex: 1, minWidth: 0, justifyContent: 'space-between', px: 0.75, py: 0.5, borderRadius: '8px', fontSize: '0.8125rem', fontWeight: 700, color: 'var(--text)',
                    '&:hover': { bgcolor: 'var(--surface-2)' }, '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)' },
                  }}
                  aria-current={!selection.workstream && selection.group === group.name ? 'page' : undefined}>
                  <span>{group.label}</span><Typography component="span" variant="caption" color="text.secondary">{group.streams.length}</Typography>
                </BoardLink> : <Typography component="span" sx={{ flex: 1, px: 0.75, py: 0.5, fontSize: '0.8125rem', fontWeight: 700 }}>{group.label}
                  <Typography component="span" variant="caption" color="text.secondary" sx={{ ml: 1 }}>{group.streams.length}</Typography></Typography>}
              </Stack>
              {expanded && <Stack id={listId} spacing={0.125} sx={{ pl: 2.5, pt: 0.25 }}>
                {group.streams.map(entry => renderStreamRow(entry, `members:${key}`))}
              </Stack>}
            </Box>;
          })}
        </> : hasGroups ? grouped.map(group => {
          const sectionKey = group.name ? `group:${group.name}` : 'ungrouped';
          const listId = `rail-group-list:${sectionKey}`;
          const expanded = Boolean(query.trim()) || !collapsedGroups.has(sectionKey);
          return <Box key={sectionKey} className="rail-group" data-group={group.name}>
            <Stack direction="row" alignItems="center" gap={0.25}>
              <IconButton size="small" data-group-toggle={sectionKey} aria-expanded={expanded} aria-controls={listId}
                aria-label={`${expanded ? 'Collapse' : 'Expand'} group ${group.label}`}
                onClick={() => toggleGroup(sectionKey)}
                sx={{ width: 24, height: 24, fontSize: '0.75rem', color: 'var(--muted)' }}>
                <span aria-hidden="true">{expanded ? '▾' : '▸'}</span>
              </IconButton>
              {group.name ? <BoardLink data-key={`group:${group.name}`} className="group-link mono" underline="none"
                selection={{ ...selection, workstream: undefined, group: group.name, item: undefined }}
                sx={{
                  flex: 1, minWidth: 0, px: 0.75, py: 0.375, borderRadius: '6px', fontSize: '0.8125rem', fontWeight: 700,
                  color: 'var(--muted)',
                  '&:hover': { bgcolor: 'var(--surface-2)', color: 'var(--text)' },
                  '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)' },
                }}
                aria-current={!selection.workstream && selection.group === group.name ? 'page' : undefined}>{group.label}</BoardLink> :
                <Typography component="span" sx={{
                  flex: 1, minWidth: 0, px: 0.75, py: 0.375, fontSize: '0.75rem', fontWeight: 700,
                  textTransform: 'uppercase', letterSpacing: '0.06em', color: 'var(--muted)',
                }}>{group.label}</Typography>}
              <Typography variant="caption" color="text.secondary" sx={{ pr: 0.5, fontVariantNumeric: 'tabular-nums' }}>
                {group.streams.length}
              </Typography>
            </Stack>
            {expanded && <Stack id={listId} spacing={0.125} sx={{ pl: 1.5, pt: 0.25 }}>
              {group.streams.map(entry => renderStreamRow(entry, sectionKey))}
            </Stack>}
          </Box>;
        }) : streams.map(entry => renderStreamRow(entry))}
        {!streams.length && <EmptyFinder filter={selection.filter} identity={actor ?? preferences.identity}
          query={query} focusMe={focusMe} surface="finder" />}
        {!!matches.length && <Stack className="search-results" spacing={0.5} sx={{ pt: 1, borderTop: '1px solid var(--border)' }}>
          <Typography component="h3" variant="subtitle2" sx={{ fontSize: '0.75rem', textTransform: 'uppercase', letterSpacing: '0.06em', color: 'var(--muted)' }}>
            Matching items
          </Typography>
          {matches.map(item => <BoardLink key={item.id} className="finder-link" data-key={`search:${item.id}`} underline="hover"
            selection={{ ...selection, workstream: item.workstream, item: item.id }}>{item.ref} {item.title}</BoardLink>)}
        </Stack>}
      </Stack>
      <Stack spacing={0.75}>
        <TextField id="me" label="Me" size="small" value={actor ?? identity} helperText={actor !== undefined ?
          'Signed-in board identity. Mine includes items you own or are assigned to.' : 'Your names: login, email or runner names, separated by commas. Kept in this browser.'}
          autoComplete="off" slotProps={{ htmlInput: { spellCheck: false, readOnly: actor !== undefined } }}
          onChange={event => setIdentity(event.target.value)} onBlur={() => save()}
          onKeyDown={event => { if (event.key === 'Enter') save(); }} />
        {meTokens.length > 0 && <Stack id="me-chips" direction="row" flexWrap="wrap" gap={0.5}>
          {meTokens.map((token, index) => <Chip key={`${token}:${index}`} size="small" data-tone="info" label={token}
            onDelete={actor === undefined ? () => removeIdentity(index) : undefined} />)}
        </Stack>}
      </Stack>
      {!!labels.length && <Stack id="labels" spacing={0.5} sx={{ pt: 1, borderTop: '1px solid var(--border)' }}>
        <BoardLink data-key="label:" underline="none"
          sx={{
            px: 1, py: 0.375, borderRadius: 'var(--radius-s)', fontSize: '0.8125rem', color: 'var(--muted)',
            '&:hover': { bgcolor: 'var(--surface-2)', color: 'var(--text)' },
            '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)', fontWeight: 600 },
          }}
          selection={{ ...selection, item: undefined, label: undefined }}
          aria-current={!selection.label ? 'page' : undefined}>Any label</BoardLink>
        {labels.slice(0, 12).map(labelLink)}
        {labels.length > 12 && <Accordion disableGutters elevation={0} defaultExpanded={labels.slice(12).some(([label]) => label === selection.label)}
          sx={{ bgcolor: 'transparent', border: '1px dashed var(--border)', borderRadius: '8px', '&::before': { display: 'none' } }}>
          <AccordionSummary sx={{ minHeight: 36, fontSize: '0.8125rem', color: 'var(--muted)' }}>{labels.length - 12} more labels</AccordionSummary>
          <AccordionDetails sx={{ pt: 0 }}><Stack spacing={0.5}>{labels.slice(12).map(labelLink)}</Stack></AccordionDetails>
        </Accordion>}
      </Stack>}
    </Stack>
  </Drawer>;
}
