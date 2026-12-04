import { Box, Chip, Link, Paper, Stack, Typography } from '@mui/material';
import type { Board, Item } from './api';
import { leaseState, subjectItem, type Lookup } from './derive';
import { BoardLink } from './Rail';
import type { Selection } from './route';

export type AttentionRow = { item?: Item; key: string; text: string };

export function attentionRows(board: Board, lookup: Lookup, now: number): AttentionRow[] {
  const rows: AttentionRow[] = [];
  function add(item: Item | undefined, key: string, text: string) {
    if (item) rows.push({ item, key, text });
  }
  for (const ask of board.flags) {
    const item = subjectItem(ask.subject, lookup);
    const pr = (ask.ask === 'merge' || ask.ask === 'review') && lookup.slices.get(ask.subject.id)?.pr;
    const readiness = ask.ask === 'merge' ? 'ready to merge' : 'ready for human review';
    const action = item?.release_signoff === ask.id ? 'sign-off' : ask.ask === 'approve' ? 'approval' : 'an answer';
    add(item, `flag:${ask.id}`, pr ? `${ask.owner} · ${ask.subject.id} ${readiness} ${pr.repo}#${pr.number}` : `${ask.owner} · ${ask.id} needs ${action}`);
  }
  for (const run of [...board.runs, ...(board.plan_runs ?? []), ...(board.release_runs ?? [])]) {
    const { state } = leaseState(run, now, board.lease_seconds);
    if (state) add(lookup.items.get(run.item_id || lookup.slices.get(run.slice_id)?.item_id), `lease:${run.id}`,
      `${run.id} · ${state === 'lease-expired' ? 'stale lease' : 'lease expiring soon'}`);
  }
  for (const slice of board.slices.filter(slice => slice.status !== 'merged')) {
    if (slice.status === 'stalled' || slice.rework || slice.pr?.checks_recorded && !slice.pr.checks_green) {
      add(lookup.items.get(slice.item_id), `slice:${slice.id}`, `${slice.id} · ${slice.status === 'stalled' ? 'stalled' : slice.rework ? 'rework' : 'checks failed'}`);
    }
  }
  for (const [name, used] of Object.entries(board.usage?.per_approver ?? {})) {
    const limit = board.limits?.per_approver ?? 0;
    if (used > limit) rows.push({ key: `reviewer:${name}`, text: `${name} · over reviewer cap (${used}/${limit})` });
  }
  return rows;
}

export function Attention({ board, lookup, selection, now }: { board: Board; lookup: Lookup; selection: Selection; now: number }) {
  const rows = attentionRows(board, lookup, now);
  return <Box id="attention">{!!rows.length && <Paper component="section" variant="outlined"
    sx={{ p: 2, borderColor: 'var(--focus)', bgcolor: 'var(--surface)' }}>
    <Stack direction="row" alignItems="center" justifyContent="space-between" gap={1} mb={1}>
      <Typography component="h2" variant="h6" sx={{ textTransform: 'uppercase', fontSize: '0.75rem', letterSpacing: '0.06em', color: 'var(--accent-text)' }}>
        Needs attention · {rows.length}
      </Typography>
      <Chip size="small" data-tone="warn" label={`${rows.length} waiting`} />
    </Stack>
    <Box component="ul" sx={{ m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: 0.75 }}>
      {rows.map(({ item, key, text }) => <Box component="li" key={key} sx={{
        display: 'flex', alignItems: 'center', gap: 1, pt: 0.75, borderTop: '1px solid var(--border)',
        '&:first-of-type': { pt: 0, borderTop: 0 },
      }}>
        <Box component="span" aria-hidden="true" sx={{ width: 8, height: 8, borderRadius: '50%', bgcolor: 'var(--focus)', flex: 'none' }} />
        {item ? <BoardLink data-key={`attention:${key}`} underline="hover"
          selection={{ ...selection, workstream: item.workstream, item: item.id }}>{text}</BoardLink> :
          <Link href="#reviewers" underline="hover">{text}</Link>}
      </Box>)}
    </Box>
  </Paper>}</Box>;
}
