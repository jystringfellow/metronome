import { Box, Button, Drawer, Stack, Typography } from '@mui/material';
import { useEffect } from 'react';
import type { Lookup } from './derive';
import { eventPlacement, roleChangeFeed, type BoardEvent } from './events';
import { EventRow } from './ItemDialog';
import type { Selection } from './route';

export type ScopedEvents = { entries: { event: BoardEvent; prefix: string; text?: string }[]; matching: number; unplaced: number };

export function scopedEvents({ events, lookup, selection, mine, favorites, groupStreamsSet }: {
  events: BoardEvent[]; lookup: Lookup; selection: Selection; mine: Set<string>; favorites: Set<string>; groupStreamsSet?: Set<string>;
}): ScopedEvents {
  const { hide, text } = roleChangeFeed(events);
  let unplaced = 0;
  let matching = 0;
  const entries: ScopedEvents['entries'] = [];
  for (const event of events.slice().reverse()) {
    if (hide.has(event.id)) continue;
    const { item, workstream } = eventPlacement(event, lookup);
    if (selection.workstream && workstream && workstream !== selection.workstream) continue;
    if (groupStreamsSet && workstream && !groupStreamsSet.has(workstream)) continue;
    if ((selection.workstream || groupStreamsSet) && !workstream || (selection.label || selection.filter === 'mine') && !item) {
      unplaced++;
      continue;
    }
    if (selection.label && !item?.labels?.includes(selection.label)) continue;
    if (selection.filter === 'mine' && !mine.has(item?.id ?? '')) continue;
    if (selection.filter === 'favorites' && !selection.workstream && !favorites.has(workstream ?? '')) continue;
    matching++;
    if (entries.length < 30) entries.push({ event, prefix: !selection.workstream && workstream ? `${workstream} · ` : '', text: text.get(event.id) });
  }
  return { entries, matching, unplaced };
}

export function ActivityDrawer({ open, onClose, scopeLabel, activity, lookup }: {
  open: boolean; onClose: () => void; scopeLabel: string; activity?: ScopedEvents; lookup?: Lookup;
}) {
  useEffect(() => {
    if (!open) return;
    function closeOnEscape(event: KeyboardEvent) {
      if (event.key === 'Escape' && !event.defaultPrevented && !document.querySelector('.MuiDialog-root')) onClose();
    }
    document.addEventListener('keydown', closeOnEscape);
    return () => document.removeEventListener('keydown', closeOnEscape);
  }, [open, onClose]);
  if (!open) return null;
  return <Drawer anchor="right" variant="persistent" open onClose={onClose} aria-labelledby="activity-title" disablePortal
    slotProps={{ root: { onClick: (event: { stopPropagation: () => void }) => event.stopPropagation() }, paper: { sx: { width: 'min(440px, 100vw)', height: 'calc(100% - 48px)', bgcolor: 'var(--surface)', borderLeft: '1px solid var(--border)' } } }}>
    <Stack direction="row" alignItems="center" justifyContent="space-between" gap={1.5} sx={{ px: 2.5, py: 1.5, borderBottom: '1px solid var(--border)', flex: 'none' }}>
      <Stack>
        <Typography id="activity-title" component="h2" variant="h6">Recent activity</Typography>
        <Typography variant="caption" color="text.secondary">{scopeLabel}{activity ? ` · ${activity.matching} ${activity.matching === 1 ? 'event' : 'events'}` : ''}</Typography>
      </Stack>
      <Button onClick={onClose} data-key="activity:close" autoFocus>Close</Button>
    </Stack>
    <Box id="events-list" sx={{ flex: 1, minHeight: 0, overflowY: 'auto', px: 2.5, py: 1.5, scrollbarWidth: 'thin' }}>
      {activity && lookup && activity.entries.length ? <Box component="ol" sx={{
        m: 0, p: 0, listStyle: 'none', display: 'flex', flexDirection: 'column', gap: 0.75, fontSize: '0.8125rem', overflowWrap: 'anywhere',
        '& > li': { pt: 0.75, borderTop: '1px solid var(--border)' }, '& > li:first-of-type': { pt: 0, borderTop: 0 },
      }}>{activity.entries.map(({ event, prefix, text }) => <EventRow key={event.id} {...{ event, prefix, lookup, text }} />)}</Box> :
        <Typography color="text.secondary">No matching events</Typography>}
      {!!activity?.unplaced && <Typography variant="caption" color="text.secondary" sx={{ display: 'block', mt: 1.5 }}>
        {activity.unplaced} recent events could not be placed in this view
      </Typography>}
    </Box>
  </Drawer>;
}
