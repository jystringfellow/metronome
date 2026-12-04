import { useEffect, useState } from 'react';

const meKey = 'metronome.me';
const favoriteKey = 'metronome.favorites';
const collapsedGroupsKey = 'metronome.collapsedGroups';

function parseStringSet(raw: string | null) {
  let parsed: unknown;
  try { parsed = JSON.parse(raw ?? '[]'); } catch { parsed = []; }
  return new Set<string>(Array.isArray(parsed) ? parsed.filter(value => typeof value === 'string') : []);
}

function readStorage() {
  try {
    const identity = localStorage.getItem(meKey) ?? '';
    return {
      identity,
      favorites: parseStringSet(localStorage.getItem(favoriteKey)),
      collapsedGroups: parseStringSet(localStorage.getItem(collapsedGroupsKey)),
      failed: false,
    };
  } catch {
    return { identity: '', favorites: new Set<string>(), collapsedGroups: new Set<string>(), failed: true };
  }
}

export function usePreferences() {
  const [preferences, setPreferences] = useState(readStorage);
  useEffect(() => {
    const sync = () => setPreferences(readStorage());
    window.addEventListener('storage', sync);
    return () => window.removeEventListener('storage', sync);
  }, []);
  function save(key: string, value: string, next: typeof preferences) {
    try {
      if (value) localStorage.setItem(key, value);
      else localStorage.removeItem(key);
    } catch { next.failed = true; }
    setPreferences(next);
  }
  return { ...preferences,
    setIdentity(input: string) {
      const identity = input.trim();
      save(meKey, identity, { ...preferences, identity });
    },
    toggleFavorite(name: string) {
      const favorites = new Set(preferences.favorites);
      if (favorites.has(name)) favorites.delete(name);
      else favorites.add(name);
      save(favoriteKey, JSON.stringify([...favorites]), { ...preferences, favorites });
    },
    toggleGroup(name: string) {
      const collapsedGroups = new Set(preferences.collapsedGroups);
      if (collapsedGroups.has(name)) collapsedGroups.delete(name);
      else collapsedGroups.add(name);
      save(collapsedGroupsKey, JSON.stringify([...collapsedGroups]), { ...preferences, collapsedGroups });
    },
  };
}

export type Preferences = ReturnType<typeof usePreferences>;
