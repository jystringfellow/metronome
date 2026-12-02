import {
  Alert, AppBar, Box, Button, CircularProgress, Dialog, DialogActions, DialogContent, DialogTitle,
  List, ListItem, ListItemText, Stack, Tab, Tabs, Toolbar, Typography,
} from '@mui/material';
import { useLayoutEffect, useRef, type MouseEvent } from 'react';
import { useBoard, type Ask, type Item, type Slice } from './api';
import { Columns, statusText } from './Columns';
import { boardURL, useRoute } from './route';

function Brand() {
  const ref = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const template = document.querySelector<HTMLTemplateElement>('#brand')!;
    ref.current!.replaceChildren(template.content.cloneNode(true));
  }, []);
  return <Stack ref={ref} direction="row" gap={2} alignItems="center" flexWrap="wrap" />;
}

function ItemDialog({ open, pending, item, slices, asks, close, restoreFocus }: {
  open: boolean; pending: boolean; item?: Item; slices: Slice[]; asks: Ask[];
  close: () => void; restoreFocus: () => void;
}) {
  return <Dialog open={open} onClose={close} disableRestoreFocus aria-labelledby="item-title"
    fullWidth maxWidth="sm" slotProps={{ transition: { onExited: restoreFocus } }}>
    <DialogTitle id="item-title">{item?.title ?? (pending ? 'Loading item' : 'Item unavailable')}</DialogTitle>
    {item && <DialogContent dividers>
      <Typography color="text.secondary">{item.ref} · {item.owner} · {statusText(item.status)}</Typography>
      {item.intent && <Typography mt={1}>{item.intent}</Typography>}
      {slices.length > 0 && <>
        <Typography component="h3" variant="subtitle1" mt={2}>Slices</Typography>
        <List dense disablePadding>{slices.map(slice => <ListItem key={slice.id} disableGutters>
          <ListItemText primary={`${slice.id} · ${slice.title}`} secondary={statusText(slice.status)} />
        </ListItem>)}</List>
      </>}
      {asks.length > 0 && <>
        <Typography component="h3" variant="subtitle1" mt={2}>Asks</Typography>
        <List dense disablePadding>{asks.map(ask => <ListItem key={ask.id} disableGutters>
          <ListItemText primary={ask.question} secondary={ask.owner} />
        </ListItem>)}</List>
      </>}
    </DialogContent>}
    <DialogActions><Button onClick={close} autoFocus>Close</Button></DialogActions>
  </Dialog>;
}

export function App() {
  const { snapshot, error } = useBoard();
  const { route, navigate } = useRoute();
  const previousItem = useRef<{ id: string; card?: string }>(null);
  useLayoutEffect(() => {
    if (route.item) previousItem.current = { id: route.item, card: route.fromCard };
  }, [route.item, route.fromCard]);
  const board = snapshot?.board;
  const item = board?.items.find(candidate => candidate.id === route.item);
  const workstream = route.workstream ?? item?.workstream ?? board?.workstreams[0]?.name;
  const selected = board?.workstreams.find(candidate => candidate.name === workstream);
  const slices = board?.slices.filter(slice => slice.item_id === item?.id) ?? [];
  const sliceIDs = new Set(slices.map(slice => slice.id));
  const asks = board?.flags.filter(ask => ask.subject.kind === 'item' ? ask.subject.id === item?.id : sliceIDs.has(ask.subject.id)) ?? [];
  function open(event: MouseEvent<HTMLAnchorElement>, url: string, cardID: string) {
    if (event.button !== 0 || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
    event.preventDefault();
    navigate(url, cardID);
  }
  function close() {
    if (route.fromCard) history.back();
    else navigate(boardURL(workstream), undefined, true);
  }
  function restoreFocus() {
    const target = previousItem.current;
    if (!target) return;
    const cards = Array.from(document.querySelectorAll<HTMLElement>('[data-card]')).filter(card => card.dataset.card === target.id);
    const card = cards.find(card => card.id === target.card) ?? cards.find(card => card.dataset.kind === 'item') ?? cards[0];
    card?.focus();
    previousItem.current = null;
  }
  return <>
    <AppBar position="static" color="default" elevation={0}>
      <Toolbar><Brand /></Toolbar>
    </AppBar>
    <Box component="main" sx={{ p: { xs: 2, md: 3 } }}>
      <Stack spacing={2}>
        <Typography component="h1" variant="h4" fontWeight={700}>Delivery board</Typography>
        {error && <Alert severity="error">{error}</Alert>}
        {!board && !error && <CircularProgress aria-label="Loading board" />}
        {board && <>
          <Tabs value={selected?.name ?? false} onChange={(_, name: string) => navigate(boardURL(name))}
            variant="scrollable" scrollButtons="auto" aria-label="Workstreams">
            {board.workstreams.map(stream => <Tab key={stream.name} value={stream.name} label={stream.name} />)}
          </Tabs>
          {!selected && <Alert severity="warning">{workstream ? `Unknown workstream: ${workstream}` : 'No workstreams'}</Alert>}
          {selected && <Columns board={board} workstream={selected} now={snapshot.now} open={open} />}
          <Typography id="updated" variant="caption" color="text.secondary">Last updated {snapshot.updated.toLocaleTimeString()}</Typography>
        </>}
      </Stack>
    </Box>
    <ItemDialog open={!!route.item} pending={!board && !error} item={item} slices={slices} asks={asks} close={close} restoreFocus={restoreFocus} />
  </>;
}
