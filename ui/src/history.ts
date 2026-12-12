import { useEffect, useState } from 'react';
import type { BoardEvent } from './events';

const pageSize = 500;
const maxPages = 120;
let cache: BoardEvent[] = [];
let truncated = false;
let flight: Promise<BoardEvent[]> | undefined;

export function resetHistory() {
  cache = [];
  truncated = false;
}

export function loadHistory(): Promise<BoardEvent[]> {
  if (flight) return flight;
  flight = (async () => {
    let after = cache.at(-1)?.seq ?? 0;
    truncated = false;
    for (let page = 0; page < maxPages; page++) {
      const response = await fetch(`/v1/events?after=${after}&limit=${pageSize}`, { credentials: 'same-origin', cache: 'no-store' });
      if (!response.ok) throw new Error(`Event history could not be loaded (${response.status}).`);
      const batch: BoardEvent[] = await response.json();
      if (!batch.length) break;
      cache = cache.concat(batch);
      after = batch[batch.length - 1].seq;
      if (batch.length < pageSize) break;
      if (page === maxPages - 1) truncated = true;
    }
    return cache;
  })().finally(() => { flight = undefined; });
  return flight;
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
