import { CacheProvider } from '@emotion/react';
import createCache from '@emotion/cache';
import { CssBaseline, ThemeProvider } from '@mui/material';
import { useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { boardTheme, colorScheme } from './theme';
import './theme-defaults.css';

const nonce = document.querySelector<HTMLMetaElement>('meta[name="csp-nonce"]')!.content;
const cache = createCache({ key: 'mui', nonce });

function BoardRoot() {
  const [theme, setTheme] = useState(boardTheme);
  useEffect(() => {
    const refresh = () => setTheme(boardTheme());
    window.addEventListener('load', refresh);
    colorScheme.addEventListener('change', refresh);
    refresh();
    return () => {
      window.removeEventListener('load', refresh);
      colorScheme.removeEventListener('change', refresh);
    };
  }, []);
  return <CacheProvider value={cache}>
    <ThemeProvider theme={theme}>
      <CssBaseline />
      <App />
    </ThemeProvider>
  </CacheProvider>;
}

createRoot(document.getElementById('root')!).render(<BoardRoot />);
