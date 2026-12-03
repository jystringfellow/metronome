import { Box, Link, Typography } from '@mui/material';
import type { Board, Item } from './api';
import { leaseState, subjectItem, type Lookup } from './derive';
import { BoardLink } from './Rail';
import type { Selection } from './route';

export function Attention({ board, lookup, selection, now }: { board: Board; lookup: Lookup; selection: Selection; now: number }) {
  const rows: { item?: Item; key: string; text: string }[] = [];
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
  return <Box id="attention">{!!rows.length && <Box component="section">
    <Typography component="h2" variant="h6">Needs attention · {rows.length}</Typography>
    <ul>{rows.map(({ item, key, text }) => <li key={key}>{item ? <BoardLink data-key={`attention:${key}`}
      selection={{ ...selection, workstream: item.workstream, item: item.id }}>{text}</BoardLink> : <Link href="#reviewers">{text}</Link>}</li>)}</ul>
  </Box>}</Box>;
}
