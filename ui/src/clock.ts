import { createContext, useContext, useSyncExternalStore } from 'react';

export const ClockContext = createContext(0);

const listeners = new Set<() => void>();
let now = Date.now();
let timer: number;

function tick() {
  if (document.hidden) return;
  now = Date.now();
  for (const listener of listeners) listener();
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  if (listeners.size === 1) {
    tick();
    timer = window.setInterval(tick, 1000);
    document.addEventListener('visibilitychange', tick);
  }
  return () => {
    listeners.delete(listener);
    if (!listeners.size) {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', tick);
    }
  };
}

export function useNow() {
  return useSyncExternalStore(subscribe, () => now) + useContext(ClockContext);
}
