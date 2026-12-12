import { Box, Button, Chip, Stack, Typography } from '@mui/material';
import { useState, type ReactNode } from 'react';
import { stages, type Board } from './api';
import { workstreamLoops } from './Health';
import { BoardLink, Star, type StreamCount } from './Rail';
import type { Selection } from './route';
import type { Preferences } from './storage';

export type PortfolioSection = { name: string; label: string; streams: StreamCount[] };
type View = 'rows' | 'cards';
const viewKey = 'metronome.overview.view';

function readView(): View {
  try { return localStorage.getItem(viewKey) === 'cards' ? 'cards' : 'rows'; } catch { return 'rows'; }
}

function needsAttention(board: Board, entry: StreamCount) {
  return entry.asks > 0 || workstreamLoops(board, entry.ws.name).length > 0;
}

function LoadBar({ entry }: { entry: StreamCount }) {
  return <Stack direction="row" gap="3px" aria-hidden="true" sx={{ flex: 'none' }}>
    {stages.map(stage => {
      const key = stage.toLowerCase() as Lowercase<typeof stage>;
      const used = entry.ws.usage[key];
      const limit = entry.ws.limits[key];
      const load = limit > 0 ? used / limit : 0;
      return <Box key={stage} title={`${stage}: ${used} of ${limit}`} sx={{
        width: 26, height: 10, borderRadius: '2px',
        bgcolor: load >= 1 ? 'var(--warn)' : load > 0.66 ? '#8d79d6' : load > 0.2 ? '#6b5aa8' : load > 0 ? '#4a4378' : 'var(--surface-2)',
        border: '1px solid var(--border)',
      }} />;
    })}
  </Stack>;
}

function Row({ entry, board, selection, preferences, identity, activity, dataKey }: {
  entry: StreamCount; board: Board; selection: Selection; preferences: Preferences; identity: string; activity: ReactNode; dataKey: string;
}) {
  const { ws, asks, runs, mineCount } = entry;
  const loops = workstreamLoops(board, ws.name).length;
  const tone = loops > 0 ? 'var(--warn)' : asks > 0 ? 'var(--focus)' : runs > 0 ? 'var(--ok)' : 'var(--muted)';
  return <Stack direction="row" alignItems="center" gap={1.5} data-workstream={ws.name} className="overview-row" sx={{
    px: 1.5, py: 0.75, minHeight: 44, borderTop: '1px solid var(--border)', flexWrap: 'wrap',
  }}>
    <Star name={ws.name} preferences={preferences} compact />
    <Box component="span" aria-hidden="true" sx={{ width: 9, height: 9, borderRadius: '50%', flex: 'none', bgcolor: tone }} />
    <Typography component="span" className="mono" sx={{ flex: '0 1 220px', minWidth: 140, fontWeight: 600, fontSize: '0.875rem' }}>
      <BoardLink underline="hover" data-key={dataKey} selection={{ ...selection, workstream: ws.name, group: undefined, item: undefined }}>{ws.name}</BoardLink>
    </Typography>
    <LoadBar entry={entry} />
    <Typography variant="body2" color="text.secondary" sx={{ flex: '1 1 200px', fontVariantNumeric: 'tabular-nums' }}>
      {ws.usage.ready} ready · {runs} running{identity ? ` · ${mineCount} mine` : ''}
      {loops > 0 && ' · needs a runner'}
    </Typography>
    {asks > 0 && <Chip size="small" data-tone="warn" label={`${asks} ${asks === 1 ? 'ask' : 'asks'}`} />}
    <Box sx={{ flex: '0 1 440px', minWidth: 0, textAlign: 'right', '& .last-activity': { whiteSpace: 'nowrap', overflow: 'hidden', textOverflow: 'ellipsis', fontSize: '0.8125rem' } }}>{activity}</Box>
  </Stack>;
}

export function useOverviewView(): [View, (next: View) => void] {
  const [view, setViewState] = useState<View>(readView);
  return [view, (next: View) => {
    setViewState(next);
    try { localStorage.setItem(viewKey, next); } catch { return; }
  }];
}

export function streamNeeds(board: Board, entry: StreamCount, flagged: Set<string>) {
  return needsAttention(board, entry) || flagged.has(entry.ws.name);
}

export function OverviewControls({ selection, counts, summary, view, setView, showLayout }: {
  selection: Selection; counts: { all: number; mine: number; favorites: number; attention: number }; summary: string;
  view: View; setView: (next: View) => void; showLayout: boolean;
}) {
  const chip = {
    px: 1.5, py: 0.625, borderRadius: 'var(--radius-s)', fontSize: '0.8125rem', fontWeight: 600, border: '1px solid var(--border)', color: 'var(--text)',
    '&:hover': { borderColor: 'var(--muted)' },
    '&[aria-current="page"]': { bgcolor: 'var(--accent)', color: 'var(--accent-text)', borderColor: 'var(--focus)' },
  } as const;
  return <Stack direction="row" alignItems="center" justifyContent="space-between" gap={1.5} flexWrap="wrap" className="overview-controls" sx={{ flex: 'none' }}>
    <Stack direction="row" gap={1} flexWrap="wrap" role="group" aria-label="Show workstreams">
      {([['all', 'All', counts.all], ['mine', 'Mine', counts.mine], ['favorites', 'Favorites', counts.favorites]] as const).map(([filter, label, count]) => <BoardLink
        key={filter} underline="none" data-key={`overview-filter:${filter}`} selection={{ ...selection, filter, item: undefined }}
        aria-current={(selection.filter ?? 'all') === filter ? 'page' : undefined} sx={chip}>{label} {count}</BoardLink>)}
      <BoardLink underline="none" data-key="overview-filter:attention" selection={{ ...selection, attention: selection.attention ? undefined : true, item: undefined }}
        aria-current={selection.attention ? 'page' : undefined} sx={chip}>Needs attention {counts.attention}</BoardLink>
    </Stack>
    <Stack direction="row" alignItems="center" gap={1.5} flexWrap="wrap">
      <Typography variant="body2" color="text.secondary">{summary}</Typography>
      {showLayout && <Stack direction="row" gap={0.5} role="group" aria-label="Overview layout">
        {(['rows', 'cards'] as const).map(option => <Button key={option} size="small" data-key={`overview-view:${option}`} aria-pressed={view === option}
          variant="outlined" sx={view === option ? { bgcolor: 'var(--accent)', color: 'var(--accent-text)', borderColor: 'var(--focus)', fontWeight: 700 } : undefined}
          onClick={() => setView(option)}>{option === 'rows' ? 'Rows' : 'Cards'}</Button>)}
      </Stack>}
    </Stack>
  </Stack>;
}

export function Portfolio({ sections: allSections, board, selection, preferences, identity, activityFor, renderCard, view, attentionStreams }: {
  sections: PortfolioSection[]; board: Board; selection: Selection; preferences: Preferences; identity: string; view: View; attentionStreams: string[];
  activityFor: (name: string) => ReactNode;
  renderCard: (entry: StreamCount, heading: 'h2' | 'h3', dataKey: string) => ReactNode;
}) {
  const [toggled, setToggled] = useState<Record<string, boolean>>({});
  const onlyAttention = !!selection.attention;
  const flagged = new Set(attentionStreams);
  const needs = (entry: StreamCount) => streamNeeds(board, entry, flagged);
  const sections = onlyAttention ? allSections.map(section => ({ ...section, streams: section.streams.filter(entry => needs(entry)) })).filter(section => section.streams.length) : allSections;
  const all = sections.flatMap(section => section.streams);
  const total = new Set(all.map(entry => entry.ws.name)).size;
  const defaultOpen = () => total <= 8 || allSections.length === 1;
  const isOpen = (key: string) => toggled[key] ?? defaultOpen();
  const rows = (entries: StreamCount[], prefix: string) => entries.map(entry => <Row key={`${prefix}:${entry.ws.name}`} entry={entry}
    {...{ board, selection, preferences, identity }} dataKey={`overview:${prefix}:${entry.ws.name}`} activity={activityFor(entry.ws.name)} />);
  const cards = (entries: StreamCount[], prefix: string, heading: 'h2' | 'h3') => <Box className="overview" sx={{
    display: 'grid', gap: 2, p: 1.5, gridTemplateColumns: 'repeat(auto-fit, minmax(min(280px, 100%), 1fr))',
  }}>{entries.map(entry => renderCard(entry, heading, `overview:${prefix}:${entry.ws.name}`))}</Box>;
  if (!sections.length) return <Typography color="text.secondary" data-overview-empty>No workstreams need attention.</Typography>;
  return <Stack spacing={2} className="overview-groups">
    {sections.map(section => {
      const key = section.name ? `group:${section.name}` : 'ungrouped';
      const open = isOpen(key);
      const waiting = section.streams.filter(entry => entry.asks > 0).length;
      const idle = section.streams.filter(entry => !needs(entry)).length;
      return <Box key={key} component="section" className="overview-group" data-group={section.name}
        sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-m)', bgcolor: 'var(--surface)', overflow: 'hidden' }}>
        <Stack direction="row" alignItems="center" gap={1.25} flexWrap="wrap" sx={{ px: 1.5, py: 0.75, minHeight: 48 }}>
          <Button size="small" data-key={`overview-fold:${key}`} aria-expanded={open} aria-controls={`overview-list:${key}`}
            aria-label={`${open ? 'Collapse' : 'Expand'} group ${section.label}`}
            onClick={() => setToggled(current => ({ ...current, [key]: !open }))} sx={{ minWidth: 32, px: 0.5 }}>
            <span aria-hidden="true">{open ? '▾' : '▸'}</span>
          </Button>
          <Typography component="h2" variant="h6" className={section.name ? 'mono' : undefined} sx={{ fontWeight: 700, fontSize: '1.1875rem', letterSpacing: '-0.005em' }}>
            {section.name ? <BoardLink underline="hover" data-key={`overview-group:${section.name}`}
              selection={{ ...selection, workstream: undefined, group: section.name, item: undefined }}>{section.label}</BoardLink> : section.label}
          </Typography>
          <Typography variant="body2" color="text.secondary">{section.streams.length} {section.streams.length === 1 ? 'workstream' : 'workstreams'}</Typography>
          <Box sx={{ flex: 1 }} />
          <Chip size="small" data-tone="ok" label={`${idle} healthy`} />
          {waiting > 0 && <Chip size="small" data-tone="warn" label={`${waiting} waiting`} />}
        </Stack>
        {open && <Box id={`overview-list:${key}`}>
          {view === 'rows' ? rows(section.streams, key) : cards(section.streams, key, 'h3')}
        </Box>}
      </Box>;
    })}
  </Stack>;
}
