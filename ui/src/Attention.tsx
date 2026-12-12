import { Box, Button, Chip, Paper, Stack, Typography } from '@mui/material';
import { useState } from 'react';
import { criteriaAskText } from './criteria';
import type { Board, Item } from './api';
import { canVetoAutoMerge, leaseState, subjectItem, type Lookup } from './derive';
import { BoardLink } from './Rail';
import type { Selection } from './route';
import { autoMergeHoldText } from './nextStep';

export type AttentionKind = 'ask' | 'lease' | 'slice' | 'reviewer';
export type AttentionRow = { item?: Item; key: string; kind: AttentionKind; text: string };

export function attentionRows(board: Board, lookup: Lookup, now: number, actor?: string): AttentionRow[] {
  const rows: AttentionRow[] = [];
  function add(item: Item | undefined, key: string, kind: AttentionKind, text: string) {
    if (item) rows.push({ item, key, kind, text });
  }
  for (const ask of board.flags) {
    const slice = lookup.slices.get(ask.subject.id);
    if (slice && ['dropped', 'merged'].includes(slice.status) || ask.ask === 'merge' && slice?.merge_hold) continue;
    const item = subjectItem(ask.subject, lookup);
    if (ask.ask === 'auto_merge_hold' && slice?.auto_merge_hold) {
      add(item, `flag:${ask.id}`, 'ask', `${slice.id} · ${autoMergeHoldText(slice.auto_merge_hold, now)}${item && canVetoAutoMerge(item, slice, lookup.workstreams.get(item.workstream), actor) ? ' · Veto available' : ''}`);
      continue;
    }
    const pr = (ask.ask === 'merge' || ask.ask === 'review' || ask.ask === 'reply') && slice?.pr;
    const readiness = ask.ask === 'merge' ? (ask.criteria_out_of_date ? criteriaAskText(ask) : 'ready to merge') :
      ask.ask === 'review' ? 'ready for human review' : 'has unanswered review threads on';
    const action = item?.release_signoff === ask.id ? 'sign-off' : ask.ask === 'approve' ? 'approval' : 'an answer';
    add(item, `flag:${ask.id}`, 'ask', pr ? `${ask.owner} · ${ask.subject.id} ${readiness} ${pr.repo}#${pr.number}` : `${ask.owner} · ${ask.id} needs ${action}`);
  }
  for (const run of [...board.runs, ...(board.plan_runs ?? []), ...(board.release_runs ?? [])]) {
    if (lookup.slices.get(run.slice_id)?.status === 'dropped') continue;
    const { state } = leaseState(run, now, board.lease_seconds);
    if (state) add(lookup.items.get(run.item_id || lookup.slices.get(run.slice_id)?.item_id), `lease:${run.id}`, 'lease',
      `${run.id} · ${state === 'lease-expired' ? 'stale lease' : 'lease expiring soon'}`);
  }
  for (const slice of board.slices.filter(slice => !['merged', 'dropped'].includes(slice.status))) {
    if (slice.auto_merge_veto || slice.status === 'stalled' || slice.rework || slice.pr?.checks_recorded && !slice.pr.checks_green) {
      add(lookup.items.get(slice.item_id), `slice:${slice.id}`, 'slice', `${slice.id} · ${slice.auto_merge_veto ? `Auto-merge vetoed: ${slice.auto_merge_veto.reason}` : slice.status === 'stalled' ? 'stalled' : slice.rework ? 'rework' : 'checks failed'}`);
    }
  }
  for (const [name, used] of Object.entries(board.usage?.per_approver ?? {})) {
    const limit = board.limits?.per_approver ?? 0;
    if (used > limit) rows.push({ key: `reviewer:${name}`, kind: 'reviewer', text: `${name} · over reviewer cap (${used}/${limit})` });
  }
  return rows;
}

export function attentionSummary(rows: AttentionRow[]): string {
  if (!rows.length) return 'nothing waiting';
  const counts: Record<AttentionKind, number> = { ask: 0, lease: 0, slice: 0, reviewer: 0 };
  for (const row of rows) counts[row.kind]++;
  const parts: string[] = [];
  if (counts.ask) parts.push(`${counts.ask} ${counts.ask === 1 ? 'ask' : 'asks'}`);
  if (counts.lease) parts.push(`${counts.lease} ${counts.lease === 1 ? 'lease' : 'leases'}`);
  if (counts.slice) parts.push(`${counts.slice} ${counts.slice === 1 ? 'blocked slice' : 'blocked slices'}`);
  if (counts.reviewer) parts.push(`${counts.reviewer} over cap`);
  return parts.join(' · ');
}

function AttentionLink({ row, selection, keyPrefix }: { row: AttentionRow; selection: Selection; keyPrefix: string }) {
  return row.item ? <>
    <Typography component="span" variant="caption" className="mono" sx={{ flex: 'none', color: 'var(--muted)', border: '1px solid var(--border)', borderRadius: 'var(--radius-s)', px: 0.75 }}>{row.item.workstream}</Typography>
    <BoardLink data-key={`${keyPrefix}:${row.key}`} underline="hover"
      sx={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
      selection={{ ...selection, workstream: row.item.workstream, item: row.item.id }}>{row.text}</BoardLink></> :
    <Typography component="span" variant="body2" sx={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{row.text}</Typography>;
}

export function Attention({ board, lookup, selection, now, actor }: { board: Board; lookup: Lookup; selection: Selection; now: number; actor?: string }) {
  const [open, setOpen] = useState(false);
  const rows = attentionRows(board, lookup, now, actor);
  return <Box id="attention">{!!rows.length && <Paper component="section" variant="outlined"
    sx={{ px: 2, py: 1.25, borderColor: 'var(--focus)', bgcolor: 'var(--surface)' }}>
    <Stack direction="row" alignItems="center" justifyContent="space-between" gap={1.5} flexWrap="wrap"
      sx={{ cursor: 'pointer' }}
      onClick={event => {
        if (event.target instanceof Element && event.target.closest('a, button')) return;
        setOpen(!open);
      }}>
      <Stack direction="row" alignItems="center" gap={1} minWidth={0} flex={1}>
        <Box component="span" aria-hidden="true" sx={{ width: 8, height: 8, borderRadius: '50%', bgcolor: 'var(--focus)', flex: 'none' }} />
        <Typography component="h2" variant="h6" sx={{ textTransform: 'uppercase', fontSize: '0.75rem', letterSpacing: '0.06em', color: 'var(--accent-text)', flex: 'none' }}>
          Needs attention
        </Typography>
        {!open && <Stack direction="row" alignItems="center" gap={0.75} minWidth={0} flex={1} sx={{ fontSize: '0.8125rem' }}>
          <AttentionLink row={rows[0]} selection={selection} keyPrefix="attention-preview" />
          {rows.length > 1 && <Typography variant="body2" color="text.secondary" sx={{ flex: 'none' }}>
            (+{rows.length - 1} more)
          </Typography>}
        </Stack>}
      </Stack>
      <Stack direction="row" alignItems="center" gap={1}>
        <Chip size="small" data-tone="warn" label={`${rows.length} waiting`} />
        <Button data-key="attention:toggle" aria-expanded={open} aria-controls="attention-list"
          aria-label={open ? 'Hide needs attention' : 'Show needs attention'} onClick={() => setOpen(!open)}>
          {open ? 'Hide' : 'Show'}
        </Button>
      </Stack>
    </Stack>
    {open && <Box component="ul" id="attention-list" sx={{ m: 0, mt: 1.25, p: 0, pt: 1, listStyle: 'none', borderTop: '1px solid var(--border)', display: 'flex', flexDirection: 'column', gap: 0.75, maxHeight: '30vh', overflowY: 'auto' }}>
      {rows.map(row => <Box component="li" key={row.key} sx={{
        display: 'flex', alignItems: 'center', gap: 1, pt: 0.75, borderTop: '1px solid var(--border)',
        '&:first-of-type': { pt: 0, borderTop: 0 },
      }}>
        <Box component="span" aria-hidden="true" sx={{ width: 8, height: 8, borderRadius: '50%', bgcolor: 'var(--focus)', flex: 'none' }} />
        <AttentionLink row={row} selection={selection} keyPrefix="attention" />
      </Box>)}
    </Box>}
  </Paper>}</Box>;
}
