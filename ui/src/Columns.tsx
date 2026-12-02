import { Card, CardActionArea, CardContent, Chip, Paper, Stack, Typography } from '@mui/material';
import type { MouseEvent } from 'react';
import { stages, type Board, type Item, type Run, type Slice, type Workstream } from './api';
import { boardURL } from './route';
import type { Tone } from './theme';

export function statusText(status: string) {
  return status.replaceAll('_', ' ');
}

function groupBy<Value, Key>(values: Value[], keyOf: (value: Value) => Key) {
  const groups = new Map<Key, Value[]>();
  for (const value of values) {
    const key = keyOf(value);
    const group = groups.get(key);
    if (group) group.push(value);
    else groups.set(key, [value]);
  }
  return groups;
}

function badges(slices: Slice[], askCount: number, now: number, slice?: Slice, run?: Run) {
  const chips: { label: string; tone: Tone }[] = [];
  const add = (label: string, tone: Tone) => chips.push({ label, tone });
  if (slices.length) add(`${slices.filter(part => part.status === 'merged').length}/${slices.length} slices merged`, 'info');
  if (askCount) add(`${askCount} ${askCount === 1 ? 'ask' : 'asks'}`, 'warn');
  if (slice?.status === 'stalled') {
    const seconds = Math.max(0, Math.floor((now - Date.parse(slice.stalled_at ?? '')) / 1000));
    const elapsed = seconds >= 3600 ? `${Math.floor(seconds / 3600)}h ${Math.floor(seconds % 3600 / 60)}m` :
      `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
    add(slice.stalled_at ? `Stalled ${elapsed} ago` : 'Stalled', 'warn');
  }
  if (slice?.rework) add(slice.rework_reason ? `Rework: ${statusText(slice.rework_reason)}` : 'Rework', 'warn');
  if (slice?.pr) {
    if (!slice.pr.checks_recorded) add('Checks not recorded', 'info');
    else if (slice.pr.checks_green) add('Checks passed', 'ok');
    else add('Checks failed', 'danger');
    if (slice.merge_ask) add('Ready to merge', 'ok');
  }
  if (run) {
    add(`claimed by ${run.runner_id} · ${run.id}`, 'info');
    if (Date.parse(run.lease_until) <= now) add('Stale lease', 'danger');
  }
  return chips;
}

export function Columns({ board, workstream, now, open }: {
  board: Board; workstream: Workstream; now: number;
  open: (event: MouseEvent<HTMLAnchorElement>, url: string, cardID: string) => void;
}) {
  const items = board.items.filter(item => item.workstream === workstream.name);
  const itemByID = new Map(items.map(item => [item.id, item]));
  const slices = board.slices.filter(slice => itemByID.has(slice.item_id));
  const slicesByItem = groupBy(slices, slice => slice.item_id);
  const itemBySlice = new Map(slices.map(slice => [slice.id, slice.item_id]));
  const asksByItem = groupBy(board.flags, ask => ask.subject.kind === 'item' ? ask.subject.id : itemBySlice.get(ask.subject.id));
  const runBySlice = new Map(board.runs.map(run => [run.slice_id, run]));
  const runByItem = new Map([...(board.plan_runs ?? []), ...(board.release_runs ?? [])].map(run => [run.item_id, run]));
  const renderCard = (item: Item, slice?: Slice) => {
    const id = slice?.id ?? item.id;
    const kind = slice ? 'slice' : 'item';
    const cardID = `card-${kind}-${id}`;
    const url = boardURL(workstream.name, item.id);
    const chips = badges(slicesByItem.get(item.id) ?? [], asksByItem.get(item.id)?.length ?? 0, now,
      slice, slice ? runBySlice.get(slice.id) : runByItem.get(item.id));
    return <Card key={cardID} component="article" variant="outlined">
      <CardActionArea component="a" href={url} onClick={event => open(event, url, cardID)}
        id={cardID} data-card={item.id} data-kind={kind} data-id={id} aria-haspopup="dialog" sx={{ height: '100%' }}>
        <CardContent>
          <Typography className="card-ref" variant="caption" color="text.secondary">{item.ref}</Typography>
          <Typography component="h3" variant="subtitle1" fontWeight={700}>{item.title}</Typography>
          {slice && <Typography variant="body2">{slice.id} · {slice.title}</Typography>}
          <Typography variant="body2" color="text.secondary">{statusText(slice?.status ?? item.status)}</Typography>
          {chips.length > 0 && <Stack direction="row" gap={0.75} flexWrap="wrap" mt={1}>
            {chips.map(({ label, tone }) => <Chip key={label} data-tone={tone} label={label} size="small" />)}
          </Stack>}
        </CardContent>
      </CardActionArea>
    </Card>;
  };
  const renderSlice = (slice: Slice) => renderCard(itemByID.get(slice.item_id)!, slice);
  const renderItem = (item: Item) => renderCard(item);
  const ready = items.filter(item => item.status === 'ready').sort((left, right) =>
    Number(!!right.front) - Number(!!left.front) || left.rank - right.rank || left.id.localeCompare(right.id, undefined, { numeric: true }));
  const groups = [
    [...ready, ...items.filter(item => item.status === 'shelved')].map(renderItem),
    items.filter(item => item.status === 'planning').map(renderItem),
    [...slices.filter(slice => ['running', 'flagged', 'stalled'].includes(slice.status) || slice.status === 'queued' && slice.holds_execute),
      ...slices.filter(slice => slice.status === 'queued' && !slice.holds_execute)].map(renderSlice),
    slices.filter(slice => ['submitted', 'pr_open', 'in_review', 'approved'].includes(slice.status)).map(renderSlice),
    [...items.filter(item => item.holds_release), ...items.filter(item => item.status === 'awaiting_release' && !item.holds_release)].map(renderItem),
  ];
  return <Stack direction="row" spacing={2} sx={{ overflowX: 'auto', pb: 2 }}>
    {stages.map((stage, index) => {
      const key = stage.toLowerCase() as Lowercase<typeof stage>;
      const used = workstream.usage[key];
      const limit = workstream.limits[key];
      const state = used > limit ? 'Over limit' : limit === 0 ? 'No capacity' : used === limit ? 'Full' : '';
      return <Paper key={stage} data-stage={key} role="group" aria-label={`${stage}: ${used} of ${limit} used`}
        elevation={0} sx={{ flex: '1 0 230px', minWidth: 0, p: 1.5, bgcolor: theme => theme.palette.surface2 }}>
        <Stack direction="row" justifyContent="space-between" alignItems="center">
          <Typography component="h2" variant="h6">{stage}</Typography>
          <Typography variant="body2" color="text.secondary">{used}/{limit}</Typography>
        </Stack>
        {state && <Typography variant="body2" color="text.secondary">{state}</Typography>}
        <Stack spacing={1} mt={1}>{groups[index]}</Stack>
      </Paper>;
    })}
  </Stack>;
}
