import { CacheProvider } from '@emotion/react';
import createCache from '@emotion/cache';
import { CssBaseline, ThemeProvider } from '@mui/material';
import { useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { ToastProvider } from './Toast';
import { applyThemeMode, boardTheme, colorScheme, currentThemeMode, readStoredTheme, saveStoredTheme, ThemeModeContext, themeStorageKey, type ThemeMode } from './theme';
import './theme-defaults.css';

const nonce = document.querySelector<HTMLMetaElement>('meta[name="csp-nonce"]')!.content;
const cache = createCache({ key: 'mui', nonce });

applyThemeMode(readStoredTheme());

function BoardRoot() {
  const [theme, setTheme] = useState(boardTheme);
  const [mode, setMode] = useState<ThemeMode>(currentThemeMode);

  function refresh() {
    setMode(currentThemeMode());
    setTheme(boardTheme());
  }

  function toggle() {
    const next: ThemeMode = currentThemeMode() === 'dark' ? 'light' : 'dark';
    saveStoredTheme(next);
    applyThemeMode(next);
    refresh();
  }

  useEffect(() => {
    const syncStorage = (event: StorageEvent) => {
      if (event.key !== null && event.key !== themeStorageKey) return;
      applyThemeMode(readStoredTheme());
      refresh();
    };
    window.addEventListener('load', refresh);
    window.addEventListener('storage', syncStorage);
    colorScheme.addEventListener('change', refresh);
    refresh();
    return () => {
      window.removeEventListener('load', refresh);
      window.removeEventListener('storage', syncStorage);
      colorScheme.removeEventListener('change', refresh);
    };
  }, []);
  return <CacheProvider value={cache}>
    <ThemeModeContext.Provider value={{ mode, toggle }}>
      <ThemeProvider theme={theme}>
        <CssBaseline />
        <ToastProvider><App /></ToastProvider>
      </ThemeProvider>
    </ThemeModeContext.Provider>
  </CacheProvider>;
}

createRoot(document.getElementById('root')!).render(<BoardRoot />);
