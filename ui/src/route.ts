import { useEffect, useState } from 'react';

const boardPath = '/';
const itemPath = '/items/';

export type Filter = 'all' | 'favorites' | 'mine';
export type Selection = { workstream?: string; group?: string; item?: string; label?: string; filter?: Filter };

export function boardURL({ workstream, group, item, label, filter }: Selection = {}) {
  const path = item ? itemPath + encodeURIComponent(item) : boardPath;
  const params = new URLSearchParams();
  if (workstream) params.set('workstream', workstream);
  else if (group !== undefined) params.set('group', group);
  if (label) params.set('label', label);
  if (filter && filter !== 'all') params.set('filter', filter);
  return params.size ? `${path}?${params}` : path;
}

function readRoute() {
  const params = new URLSearchParams(location.search);
  const filter = params.get('filter');
  let item = params.get('item') || '';
  if (location.pathname.startsWith(itemPath)) {
    const path = location.pathname.slice(itemPath.length);
    try { item = decodeURIComponent(path); } catch { item = path; }
  }
  const workstream = params.get('workstream') || undefined;
  const group = !workstream && params.has('group') ? params.get('group')!.trim().toLowerCase() : undefined;
  return {
    item, workstream, group,
    proposal: params.get('proposal') ?? undefined,
    label: params.get('label')?.trim().replace(/\s+/g, ' ').toLowerCase(),
    filter: (filter === 'favorites' || filter === 'mine' ? filter : 'all') as Filter,
    fromCard: history.state?.fromCard as string | undefined,
  };
}

export function useRoute() {
  const [route, setRoute] = useState(readRoute);
  useEffect(() => {
    const update = () => setRoute(readRoute());
    window.addEventListener('popstate', update);
    return () => window.removeEventListener('popstate', update);
  }, []);
  return {
    route,
    navigate(url: string, fromCard?: string, replace = false) {
      if (replace) history.replaceState(null, '', url);
      else history.pushState(fromCard ? { fromCard } : null, '', url);
      setRoute(readRoute());
    },
  };
}
