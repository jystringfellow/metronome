import { Box, Button, Chip, Stack, Typography } from '@mui/material';
import { useState } from 'react';
import type { Item } from './api';
import { PRLink, prChips, RunView, statusText } from './Columns';
import { criteriaAskRevisions } from './criteria';
import { useNow } from './clock';
import type { Lookup } from './derive';
import { BoardLink } from './Rail';
import type { Selection } from './route';

export function MyWork({ items, lookup, selection }: { items: Item[]; lookup: Lookup; selection: Selection }) {
  const now = useNow();
  const byWorkstream = new Map<string, Item[]>();
  for (const item of items) {
    const list = byWorkstream.get(item.workstream);
    if (list) list.push(item);
    else byWorkstream.set(item.workstream, [item]);
  }
  const [collapsed, setCollapsed] = useState<Set<string>>(() => items.length > 12 ? new Set(byWorkstream.keys()) : new Set());
  const groups = [...byWorkstream.entries()].sort(([left], [right]) => left.localeCompare(right));
  const toggle = (name: string) => setCollapsed(current => {
    const next = new Set(current);
    if (next.has(name)) next.delete(name);
    else next.add(name);
    return next;
  });
  return <Box component="section" className="my-work" sx={{ border: '1px solid var(--border)', borderRadius: 'var(--radius-m)', bgcolor: 'var(--surface)', overflow: 'hidden' }}>
    <Stack direction="row" alignItems="baseline" justifyContent="space-between" sx={{ px: 1.5, py: 1 }}>
      <Typography component="h2" variant="h6">My work</Typography>
      <Typography variant="body2" color="text.secondary">{items.length} {items.length === 1 ? 'item' : 'items'} in {groups.length} {groups.length === 1 ? 'workstream' : 'workstreams'}</Typography>
    </Stack>
    {groups.map(([name, entries]) => {
      const open = !collapsed.has(name);
      return <Box key={name} data-my-work-group={name}>
        <Stack direction="row" alignItems="center" gap={1} sx={{ px: 1, py: 0.25, borderTop: '1px solid var(--border)', bgcolor: 'var(--surface-2)' }}>
          <Button size="small" aria-expanded={open} aria-label={`${open ? 'Collapse' : 'Expand'} ${name}`} onClick={() => toggle(name)} sx={{ minWidth: 32, px: 0.5, border: 0 }}>
            <span aria-hidden="true">{open ? '▾' : '▸'}</span>
          </Button>
          <Typography component="span" className="mono" sx={{ fontWeight: 700, fontSize: '0.875rem' }}>{name}</Typography>
          <Typography component="span" variant="caption" color="text.secondary">{entries.length}</Typography>
        </Stack>
        {open && entries.map(item => {
          const asks = lookup.itemFlags.get(item.id)?.length ?? 0;
          const tier = ['ready', 'shelved', 'planning'].includes(item.status) ? item.predicted_tier : item.confirmed_tier;
          const parts = (lookup.itemSlices.get(item.id) ?? []).filter(part => part.status !== 'dropped');
          const runs = [
            ...(item.status === 'planning' && lookup.openPlans.get(item.id) ? [{ run: lookup.openPlans.get(item.id)!, state: 'planning' }] : []),
            ...(lookup.openReleases.get(item.id) ? [{ run: lookup.openReleases.get(item.id)!, state: 'release' }] : []),
            ...parts.flatMap(part => { const run = lookup.openRuns.get(part.id); return run ? [{ run, state: statusText(part.status) }] : []; }),
          ];
          const prParts = parts.filter(part => part.pr);
          return <Box key={item.id} component="article" data-id={item.id} data-kind="item" className="my-work-row"
            sx={{ px: 1.5, py: 0.5, minHeight: 40, borderTop: '1px solid var(--border)' }}>
            <Stack direction="row" alignItems="center" gap={1.5} data-card={item.id} sx={{ flexWrap: 'wrap' }}>
            <Typography component="span" className="mono" variant="caption" color="text.secondary" sx={{ width: 150, flex: 'none', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>{item.ref}</Typography>
            <BoardLink underline="hover" data-key={`my-work:${item.id}`} selection={{ ...selection, workstream: item.workstream, item: item.id }}
              sx={{ flex: '1 1 320px', minWidth: 0, fontWeight: 600, fontSize: '0.875rem', color: 'var(--text)' }}>{item.title}</BoardLink>
            <Chip size="small" data-tone={item.status === 'executing' || item.status === 'releasing' ? 'info' : undefined} label={statusText(item.status)} />
            {!!tier && <Typography variant="caption" color="text.secondary" sx={{ width: 40, flex: 'none' }}>Tier {tier}</Typography>}
            {asks > 0 && <Chip size="small" data-tone="warn" label={`${asks} ${asks === 1 ? 'ask' : 'asks'}`} />}
            </Stack>
            {runs.map(({ run, state }) => <RunView key={run.id} {...{ run, state, now }} leaseSeconds={lookup.leaseSeconds} />)}
            {prParts.length > 0 && <Stack gap={0.5} sx={{ py: 0.5 }}>
              {prParts.map(part => <Stack key={part.id} direction="row" gap={0.75} alignItems="center" flexWrap="wrap">
                <PRLink pr={part.pr!} ask={part.merge_hold ? undefined : part.merge_ask} />
                {part.merge_ask?.criteria_out_of_date && <Typography variant="body2" component="span" data-criteria-ask>{criteriaAskRevisions(part.merge_ask)}</Typography>}
                {prChips(part.pr!, part).map(({ label, tone }) => <Chip key={label} label={label} size="small" data-tone={tone} />)}
                {part.merge_ask && !part.merge_hold && <Typography variant="body2" component="span">for @{part.merge_ask.owner}</Typography>}
              </Stack>)}
            </Stack>}
          </Box>;
        })}
      </Box>;
    })}
  </Box>;
}
