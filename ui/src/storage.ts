import { useCallback, useEffect, useState } from 'react';

const meKey = 'metronome.me';
const favoriteKey = 'metronome.favorites';
const railKey = 'metronome.rail';

function readStorage() {
  try {
    const identity = localStorage.getItem(meKey) ?? '';
    const raw = localStorage.getItem(favoriteKey);
    let parsed: unknown;
    try { parsed = JSON.parse(raw ?? '[]'); } catch { parsed = []; }
    return { identity, favorites: new Set<string>(Array.isArray(parsed) ? parsed.filter(value => typeof value === 'string') : []),
      railHidden: localStorage.getItem(railKey) === 'hidden', failed: false };
  } catch {
    return { identity: '', favorites: new Set<string>(), railHidden: false, failed: true };
  }
}

export function usePreferences() {
  const [preferences, setPreferences] = useState(readStorage);
  useEffect(() => {
    const sync = () => setPreferences(readStorage());
    window.addEventListener('storage', sync);
    return () => window.removeEventListener('storage', sync);
  }, []);
  const save = useCallback((key: string, value: string, next: Partial<typeof preferences>) => {
    let failed = false;
    try {
      if (value) localStorage.setItem(key, value);
      else localStorage.removeItem(key);
    } catch { failed = true; }
    setPreferences(previous => ({ ...previous, ...next, failed: previous.failed || failed }));
  }, []);
  const setRailHidden = useCallback((railHidden: boolean) => {
    save(railKey, railHidden ? 'hidden' : 'open', { railHidden });
  }, [save]);
  return { ...preferences, setRailHidden,
    setIdentity(input: string) {
      const identity = input.trim();
      save(meKey, identity, { identity });
    },
    toggleFavorite(name: string) {
      const favorites = new Set(preferences.favorites);
      if (favorites.has(name)) favorites.delete(name);
      else favorites.add(name);
      save(favoriteKey, JSON.stringify([...favorites]), { favorites });
    },
  };
}

export type Preferences = ReturnType<typeof usePreferences>;
