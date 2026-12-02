import { useEffect, useState } from 'react';

const boardPath = '/ui-v2/';
const itemPath = `${boardPath}items/`;

export function boardURL(workstream?: string, item?: string) {
  const path = item ? itemPath + encodeURIComponent(item) : boardPath;
  return workstream ? `${path}?${new URLSearchParams({ workstream })}` : path;
}

function readRoute() {
  return {
    item: location.pathname.startsWith(itemPath) ? decodeURIComponent(location.pathname.slice(itemPath.length)) : '',
    workstream: new URLSearchParams(location.search).get('workstream') || undefined,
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
