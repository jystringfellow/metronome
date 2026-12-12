import { Alert, Box, CircularProgress, Paper, Stack, Typography } from '@mui/material';
import { useMemo, useState } from 'react';
import type { Board } from './api';
import { duration, type Lookup } from './derive';
import { eventPlacement, type BoardEvent } from './events';
import { useHistory } from './history';
import { median, percentile, phaseEnd, phaseLabel, phases, timeline, type Phase, type Timeline } from './phases';
import { BoardLink } from './Rail';
import type { Selection } from './route';

const day = 86_400_000;
const windowDays = 28;
const width = 760;
const height = 260;
const bandOrder: Phase[] = ['done', 'release', 'review', 'execute', 'plan', 'ready'];
const bandColor: Record<Phase, string> = {
  done: '#2f6f55', release: '#3f8f8f', review: '#c9893a', execute: '#7b68c8', plan: '#5a668a', ready: '#3a4260',
};

type SortKey = 'name' | 'week' | 'month' | 'cycle' | 'wip';

type Flow = {
  throughput: number[]; cycleMedian?: number; cycleP90?: number; done: number; stageMedian: Record<string, number | undefined>;
  bottleneck?: Phase; bands: number[][]; peak: number; items: number;
};

function buildLines(events: BoardEvent[], lookup: Lookup): Map<string, Timeline[]> {
  const byItem = new Map<string, { workstream: string; events: BoardEvent[] }>();
  for (const event of events) {
    const item = eventPlacement(event, lookup).item;
    if (!item || item.status === 'dropped' || item.status === 'shelved') continue;
    const entry = byItem.get(item.id);
    if (entry) entry.events.push(event);
    else byItem.set(item.id, { workstream: item.workstream, events: [event] });
  }
  const byWorkstream = new Map<string, Timeline[]>();
  for (const { workstream, events: list } of byItem.values()) {
    const line = timeline(list);
    if (line.ready === undefined) continue;
    const lines = byWorkstream.get(workstream);
    if (lines) lines.push(line);
    else byWorkstream.set(workstream, [line]);
  }
  return byWorkstream;
}

function compute(lines: Timeline[], now: number): Flow {
  const start = now - windowDays * day;
  const throughput = [0, 0, 0, 0];
  const cycles: number[] = [];
  const spans: Record<string, number[]> = { ready: [], plan: [], execute: [], review: [], release: [] };
  for (const line of lines) {
    if (line.done !== undefined && line.done >= start) {
      const week = Math.max(0, Math.min(3, Math.floor((now - line.done) / (7 * day))));
      throughput[3 - week]++;
      cycles.push((line.done - line.ready!) / day);
    }
    for (const phase of phases.slice(0, 5)) {
      const from = line[phase];
      const to = phaseEnd(line, phase);
      if (from === undefined || to === undefined || to < start) continue;
      spans[phase].push((to - from) / 3_600_000);
    }
  }
  const stageMedian: Record<string, number | undefined> = {};
  for (const phase of phases.slice(0, 5)) stageMedian[phase] = median(spans[phase]);
  const ranked = (phases.slice(0, 5) as Phase[]).filter(phase => stageMedian[phase] !== undefined)
    .sort((a, b) => stageMedian[b]! - stageMedian[a]!);
  const bands: number[][] = [];
  let peak = 1;
  for (let index = 0; index < windowDays; index++) {
    const at = start + (index + 1) * day;
    const counts: Record<Phase, number> = { ready: 0, plan: 0, execute: 0, review: 0, release: 0, done: 0 };
    for (const line of lines) {
      if (line.ready! > at) continue;
      let stage: Phase = 'ready';
      for (const phase of phases) if (line[phase] !== undefined && line[phase]! <= at) stage = phase;
      counts[stage]++;
    }
    let total = 0;
    const row = bandOrder.map(phase => (total += counts[phase]));
    bands.push(row);
    peak = Math.max(peak, total);
  }
  return {
    throughput, done: cycles.length, cycleMedian: median(cycles), cycleP90: percentile(cycles, 0.9), stageMedian,
    bottleneck: ranked[0], bands, peak, items: lines.length,
  };
}

function area(bands: number[][], low: number, high: number, peak: number) {
  const x = (index: number) => (index / (windowDays - 1)) * width;
  const y = (value: number) => height - (value / peak) * (height - 6);
  let top = '';
  let bottom = '';
  for (let index = 0; index < windowDays; index++) {
    top += `${index ? ' L ' : 'M '}${x(index).toFixed(1)} ${y(bands[index][high]).toFixed(1)}`;
  }
  for (let index = windowDays - 1; index >= 0; index--) {
    bottom += ` L ${x(index).toFixed(1)} ${low < 0 ? height : y(bands[index][low]).toFixed(1)}`;
  }
  return `${top}${bottom} Z`;
}

function Tile({ label, value, note, hot }: { label: string; value: string; note: string; hot?: boolean }) {
  return <Paper variant="outlined" sx={{ flex: '1 1 180px', px: 2, py: 1.5, bgcolor: 'var(--surface)', borderColor: hot ? 'var(--warn)' : 'var(--border)' }}>
    <Typography component="span" sx={{ display: 'block', color: 'var(--muted)', fontSize: '0.75rem', textTransform: 'uppercase', letterSpacing: '0.06em', fontWeight: 600 }}>{label}</Typography>
    <Typography component="span" sx={{ display: 'block', fontSize: '1.5rem', fontWeight: 700, lineHeight: 1.25, color: hot ? 'var(--warn)' : 'var(--text)' }}>{value}</Typography>
    <Typography component="span" sx={{ display: 'block', color: 'var(--muted)', fontSize: '0.8125rem' }}>{note}</Typography>
  </Paper>;
}

export function FlowView({ board, lookup, scopeNames, title, refreshKey, selection }: {
  board: Board; lookup: Lookup; scopeNames?: string[]; title: string; refreshKey: unknown; selection: Selection;
}) {
  const scopeKey = scopeNames?.join('\n');
  const scope = useMemo(() => scopeNames ? new Set(scopeNames) : undefined, [scopeKey]);
  const { events, loading, error, truncated } = useHistory(refreshKey);
  const now = Date.now();
  const byWorkstream = useMemo(() => buildLines(events, lookup), [events, lookup]);
  const lines = useMemo(() => [...byWorkstream.entries()].filter(([name]) => !scope || scope.has(name)).flatMap(([, list]) => list), [byWorkstream, scope]);
  const flow = useMemo(() => compute(lines, Date.now()), [lines]);
  const streams = board.workstreams.filter(stream => !scope || scope.has(stream.name));
  const [sort, setSort] = useState<{ key: SortKey; descending: boolean }>({ key: 'week', descending: true });
  const rows = useMemo(() => streams.map(stream => {
    const metrics = compute(byWorkstream.get(stream.name) ?? [], Date.now());
    const wip = stream.usage.plan + stream.usage.execute + stream.usage.review + stream.usage.release;
    const limit = stream.limits.plan + stream.limits.execute + stream.limits.review + stream.limits.release;
    return { name: stream.name, metrics, wip, limit, week: metrics.throughput[3], month: metrics.throughput.reduce((sum, count) => sum + count, 0) };
  }), [streams.map(stream => stream.name).join('\n'), byWorkstream, board]);
  const sorted = rows.slice().sort((left, right) => {
    const value = (row: typeof rows[number]) => ({
      name: row.name, week: row.week, month: row.month, cycle: row.metrics.cycleMedian ?? Infinity, wip: row.limit ? row.wip / row.limit : 0,
    }[sort.key]);
    const a = value(left);
    const b = value(right);
    const order = typeof a === 'string' ? a.localeCompare(String(b)) : Number(a) - Number(b);
    return (sort.descending ? -order : order) || left.name.localeCompare(right.name);
  });
  const wip = streams.reduce((sum, stream) => sum + stream.usage.plan + stream.usage.execute + stream.usage.review + stream.usage.release, 0);
  const capacity = streams.reduce((sum, stream) => sum + stream.limits.plan + stream.limits.execute + stream.limits.review + stream.limits.release, 0);
  const hours = (value?: number) => value === undefined ? 'no data' : value < 1 ? `${Math.round(value * 60)}m` : value < 48 ? `${value.toFixed(1)}h` : `${(value / 24).toFixed(1)}d`;
  const maxHours = Math.max(1, ...phases.slice(0, 5).map(phase => flow.stageMedian[phase] ?? 0));
  const maxWeek = Math.max(1, ...flow.throughput);
  const labels = [0, 7, 14, 21, 27].map(offset => new Date(now - (windowDays - 1 - offset) * day).toLocaleDateString(undefined, { month: 'short', day: 'numeric' }));
  return <Stack spacing={2} data-flow-view>
    <Typography variant="body2" color="text.secondary">
      {title} · last {windowDays} days · built from the event history ({events.length.toLocaleString()} events, {flow.items} items)
    </Typography>
    {error && <Alert severity="warning">{error}</Alert>}
    {truncated && <Alert severity="warning">The event history is longer than this view reads, so recent work may be missing from these figures.</Alert>}
    {loading && !events.length && <Stack direction="row" gap={1} alignItems="center"><CircularProgress size={18} aria-label="Loading history" />
      <Typography color="text.secondary">Reading the event history</Typography></Stack>}
    <Stack direction="row" flexWrap="wrap" gap={1.5}>
      <Tile label="Throughput" value={`${flow.throughput[3]} this week`} note={`${flow.throughput.join(' · ')} over the last four weeks`} />
      <Tile label="Cycle time (median)" value={hours(flow.cycleMedian === undefined ? undefined : flow.cycleMedian * 24)}
        note={flow.cycleP90 === undefined ? 'Nothing finished in the window' : `added to done · p90 ${hours(flow.cycleP90 * 24)} · ${flow.done} items`} />
      <Tile label="Work in progress" value={String(wip)} note={`of ${capacity} slots across ${streams.length} ${streams.length === 1 ? 'workstream' : 'workstreams'}`} />
      <Tile label="Slowest stage" value={flow.bottleneck ? phaseLabel[flow.bottleneck] : 'none yet'} hot={!!flow.bottleneck}
        note={flow.bottleneck ? `median ${hours(flow.stageMedian[flow.bottleneck])}` : 'No completed stages in the window'} />
    </Stack>
    <Stack direction={{ xs: 'column', lg: 'row' }} gap={1.5} alignItems="stretch">
      <Paper variant="outlined" sx={{ flex: '1.6 1 0', minWidth: 0, p: 2, bgcolor: 'var(--surface)', borderColor: 'var(--border)' }}>
        <Stack direction="row" justifyContent="space-between" alignItems="baseline">
          <Typography component="h2" variant="h6" sx={{ fontSize: '0.9375rem' }}>Cumulative flow</Typography>
          <Typography variant="caption" color="text.secondary">items by stage at the end of each day</Typography>
        </Stack>
        <Box component="svg" viewBox={`0 0 ${width} ${height}`} role="img" sx={{ width: '100%', height: 'auto', display: 'block', mt: 1 }}
          aria-label="Cumulative flow by stage over the last four weeks">
          {bandOrder.map((phase, index) => <path key={phase} d={area(flow.bands, index - 1, index, flow.peak)} fill={bandColor[phase]} />)}
        </Box>
        <Stack direction="row" justifyContent="space-between" sx={{ color: 'var(--muted)', fontSize: '0.75rem', mt: 0.5 }}>
          {labels.map(label => <span key={label}>{label}</span>)}
        </Stack>
        <Stack direction="row" gap={2} flexWrap="wrap" sx={{ mt: 1.25, fontSize: '0.8125rem' }}>
          {bandOrder.map(phase => <Stack key={phase} direction="row" alignItems="center" gap={0.75}>
            <Box component="span" aria-hidden="true" sx={{ width: 10, height: 10, bgcolor: bandColor[phase] }} />{phaseLabel[phase]}
          </Stack>)}
        </Stack>
      </Paper>
      <Stack sx={{ flex: '1 1 0', minWidth: 0 }} gap={1.5}>
        <Paper variant="outlined" sx={{ p: 2, bgcolor: 'var(--surface)', borderColor: 'var(--border)' }}>
          <Typography component="h2" variant="h6" sx={{ fontSize: '0.9375rem', mb: 1 }}>Median time in stage</Typography>
          <Stack spacing={1}>
            {phases.slice(0, 5).map(phase => <Stack key={phase} direction="row" alignItems="center" gap={1.25} sx={{ fontSize: '0.8125rem' }}>
              <Box sx={{ width: 64 }}>{phaseLabel[phase]}</Box>
              <Box sx={{ flex: 1, height: 12, borderRadius: '4px', bgcolor: 'var(--surface-2)' }}>
                <Box sx={{ height: '100%', borderRadius: '4px', width: `${Math.round(((flow.stageMedian[phase] ?? 0) / maxHours) * 100)}%`,
                  bgcolor: flow.bottleneck === phase ? 'var(--warn)' : 'var(--focus)' }} />
              </Box>
              <Box sx={{ width: 56, textAlign: 'right', color: 'var(--muted)' }}>{hours(flow.stageMedian[phase])}</Box>
            </Stack>)}
          </Stack>
        </Paper>
        <Paper variant="outlined" sx={{ p: 2, bgcolor: 'var(--surface)', borderColor: 'var(--border)' }}>
          <Typography component="h2" variant="h6" sx={{ fontSize: '0.9375rem', mb: 1 }}>Items finished per week</Typography>
          <Stack direction="row" alignItems="flex-end" gap={2} sx={{ height: 96 }}>
            {flow.throughput.map((count, index) => <Stack key={index} alignItems="center" justifyContent="flex-end" sx={{ flex: 1, height: '100%' }} gap={0.5}>
              <Typography variant="caption">{count}</Typography>
              <Box sx={{ width: '100%', maxWidth: 56, height: `${Math.max(2, Math.round((count / maxWeek) * 60))}px`, bgcolor: '#2f6f55', borderRadius: '4px 4px 0 0' }} />
              <Typography variant="caption" color="text.secondary">{index === 3 ? 'this week' : `${3 - index}w ago`}</Typography>
            </Stack>)}
          </Stack>
        </Paper>
      </Stack>
    </Stack>
    {rows.length > 1 && <Paper variant="outlined" component="section" aria-label="Compare workstreams" sx={{ bgcolor: 'var(--surface)', borderColor: 'var(--border)', overflow: 'hidden' }}>
      <Typography component="h2" variant="h6" sx={{ fontSize: '0.9375rem', px: 2, py: 1.25 }}>Compare workstreams</Typography>
      <Box component="table" sx={{ width: '100%', borderCollapse: 'collapse', fontSize: '0.8125rem', fontVariantNumeric: 'tabular-nums',
        '& th, & td': { textAlign: 'left', px: 2, py: 0.75, borderTop: '1px solid var(--border)', whiteSpace: 'nowrap' },
        '& th': { color: 'var(--muted)', fontWeight: 600, fontSize: '0.75rem', textTransform: 'uppercase', letterSpacing: '0.05em' },
        '& td.num, & th.num': { textAlign: 'right' } }}>
        <thead><tr>
          {([['name', 'Workstream', false], ['week', 'This week', true], ['month', '4 weeks', true], ['cycle', 'Cycle (median)', true], ['wip', 'WIP / limit', true]] as const).map(([key, label, numeric]) =>
            <Box component="th" key={key} className={numeric ? 'num' : undefined} aria-sort={sort.key === key ? (sort.descending ? 'descending' : 'ascending') : 'none'}>
              <Box component="button" onClick={() => setSort(sort.key === key ? { key, descending: !sort.descending } : { key, descending: key !== 'name' && key !== 'cycle' })}
                sx={{ all: 'unset', cursor: 'pointer', textTransform: 'inherit', letterSpacing: 'inherit', '&:focus-visible': { outline: '2px solid var(--focus)' } }}>
                {label}{sort.key === key ? (sort.descending ? ' ▾' : ' ▴') : ''}
              </Box>
            </Box>)}
          <th>Slowest stage</th>
        </tr></thead>
        <tbody>
          {sorted.map(row => <tr key={row.name} data-compare-row={row.name}>
            <td><BoardLink underline="hover" className="mono" data-key={`compare:${row.name}`}
              selection={{ ...selection, workstream: row.name, group: undefined, item: undefined, view: 'flow' }}>{row.name}</BoardLink></td>
            <td className="num">{row.week}</td>
            <td className="num">{row.month}</td>
            <td className="num">{hours(row.metrics.cycleMedian === undefined ? undefined : row.metrics.cycleMedian * 24)}</td>
            <td className="num" style={{ color: row.limit && row.wip >= row.limit ? 'var(--warn)' : undefined }}>{row.wip} / {row.limit}</td>
            <td>{row.metrics.bottleneck ? `${phaseLabel[row.metrics.bottleneck]} · ${hours(row.metrics.stageMedian[row.metrics.bottleneck])}` : 'no data'}</td>
          </tr>)}
        </tbody>
      </Box>
    </Paper>}
    {flow.bottleneck && flow.stageMedian[flow.bottleneck] !== undefined && <Typography variant="body2" color="text.secondary">
      {phaseLabel[flow.bottleneck]} is the slowest stage at a median of {duration((flow.stageMedian[flow.bottleneck] ?? 0) * 3600)}. Work in that stage is where added capacity or looser gates would help most.
    </Typography>}
  </Stack>;
}
