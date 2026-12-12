import { useEffect, useState } from 'react';
import type { BoardEvent } from './events';

const pageSize = 500;
const maxPages = 120;
let cache: BoardEvent[] = [];
let truncated = false;
let flight: Promise<BoardEvent[]> | undefined;
let generation = 0;
let reread = false;

export function resetHistory() {
  cache = [];
  truncated = false;
  flight = undefined;
  reread = false;
  generation++;
}

async function readPages(started: number) {
  let after = cache.at(-1)?.seq ?? 0;
  truncated = false;
  for (let page = 0; page < maxPages; page++) {
    const response = await fetch(`/v1/events?after=${after}&limit=${pageSize}`, { credentials: 'same-origin', cache: 'no-store' });
    if (!response.ok) throw new Error(`Event history could not be loaded (${response.status}).`);
    const batch: BoardEvent[] = await response.json();
    if (generation !== started) return;
    if (!batch.length) break;
    cache = cache.concat(batch);
    after = batch[batch.length - 1].seq;
    if (batch.length < pageSize) break;
    if (page === maxPages - 1) truncated = true;
  }
}

export function loadHistory(): Promise<BoardEvent[]> {
  if (flight) {
    reread = true;
    return flight;
  }
  const started = generation;
  const current = (async () => {
    do {
      reread = false;
      await readPages(started);
    } while (reread && generation === started);
    return cache;
  })().finally(() => { if (flight === current) flight = undefined; });
  flight = current;
  return current;
}

export function useHistory(refreshKey: unknown) {
  const [state, setState] = useState<{ events: BoardEvent[]; loading: boolean; error?: string; truncated?: boolean }>({ events: cache, loading: true });
  useEffect(() => {
    let live = true;
    setState(previous => ({ ...previous, loading: true }));
    loadHistory().then(events => { if (live) setState({ events, loading: false, truncated }); },
      failure => { if (live) setState(previous => ({ ...previous, loading: false, error: failure instanceof Error ? failure.message : 'Event history could not be loaded.' })); });
    return () => { live = false; };
  }, [refreshKey]);
  return state;
}
