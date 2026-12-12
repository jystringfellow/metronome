import { createTheme } from '@mui/material/styles';
import { createContext } from 'react';

declare module '@mui/material/styles' {
  interface Palette { surface2: string }
  interface PaletteOptions { surface2: string }
}

export const colorScheme = matchMedia('(prefers-color-scheme: dark)');
export const tones = ['ok', 'warn', 'danger', 'info'] as const;
export type Tone = typeof tones[number];
export type ThemeMode = 'light' | 'dark';

export const themeStorageKey = 'metronome.theme';

export function readStoredTheme(): ThemeMode | '' {
  try {
    const value = localStorage.getItem(themeStorageKey);
    return value === 'dark' || value === 'light' ? value : '';
  } catch {
    return '';
  }
}

export function saveStoredTheme(mode: ThemeMode) {
  try {
    localStorage.setItem(themeStorageKey, mode);
  } catch {}
}

export function applyThemeMode(mode: ThemeMode | '') {
  if (mode === 'dark' || mode === 'light') {
    document.documentElement.setAttribute('data-theme', mode);
  } else {
    document.documentElement.removeAttribute('data-theme');
  }
}

export function currentThemeMode(): ThemeMode {
  const explicit = document.documentElement.getAttribute('data-theme');
  if (explicit === 'dark' || explicit === 'light') return explicit;
  return colorScheme.matches ? 'dark' : 'light';
}

export const ThemeModeContext = createContext<{ mode: ThemeMode; toggle: () => void }>({
  mode: 'light',
  toggle: () => {},
});

export function boardTheme() {
  const mode = currentThemeMode();
  const root = getComputedStyle(document.documentElement);
  const value = (name: string) => root.getPropertyValue(`--${name}`).trim();
  const probe = document.createElement('span');
  probe.hidden = true;
  document.body.append(probe);
  const color = (name: string) => {
    probe.style.color = '';
    probe.style.color = value(name);
    const computed = getComputedStyle(probe).color;
    if (computed.startsWith('rgb')) return computed;
    const context = document.createElement('canvas').getContext('2d')!;
    context.fillStyle = computed;
    context.fillRect(0, 0, 1, 1);
    const [red, green, blue, alpha] = context.getImageData(0, 0, 1, 1).data;
    return `rgba(${red}, ${green}, ${blue}, ${alpha / 255})`;
  };
  const badgeColors = Object.fromEntries(tones.map(tone => [tone, {
    color: color(tone), backgroundColor: color(`${tone}-bg`),
  }]));
  const focus = { outline: `2px solid ${color('focus')}`, outlineOffset: '-2px' };
  const radius = value('radius-m');
  const border = color('border');
  const text = color('text');
  const surface = color('surface');
  const theme = createTheme({
    palette: {
      mode,
      background: { default: color('bg'), paper: surface },
      surface2: color('surface-2'),
      text: { primary: text, secondary: color('muted') },
      divider: border,
      primary: { main: color('accent-text') },
      // MUI's default error red keeps white text at ~3.7:1 for a contained button in dark mode; the danger token is
      // dark in light mode and light in dark mode, so MUI's auto contrastText clears WCAG AA 4.5:1 in both.
      error: { main: color('danger') },
    },
    shape: { borderRadius: radius },
    typography: {
      fontFamily: value('font') || 'system-ui, sans-serif',
      body1: { fontSize: '0.875rem', lineHeight: 1.5 },
      h4: { fontSize: '1.3125rem', lineHeight: 1.25, letterSpacing: '-0.01em', fontWeight: 650 },
      h6: { fontSize: '0.9375rem', fontWeight: 700, letterSpacing: '0.01em' },
      subtitle1: { fontSize: '0.9375rem', lineHeight: 1.4 },
      body2: { fontSize: '0.8125rem', lineHeight: 1.45 },
    },
    components: {
      MuiAppBar: { styleOverrides: { root: {
        backgroundImage: 'none',
        backgroundColor: color('bg'),
        color: text,
        borderBottom: `1px solid ${border}`,
      } } },
      MuiPaper: { styleOverrides: { root: { backgroundImage: 'none' } } },
      MuiCard: { styleOverrides: { root: {
        borderRadius: radius,
        borderColor: border,
        transition: 'border-color 120ms ease-in-out',
      } } },
      MuiButton: {
        defaultProps: { variant: 'outlined', size: 'small' },
        // Only non-contained buttons take --text; a contained fill needs the palette's contrastText to stay legible.
        styleOverrides: { root: ({ ownerState }) => ({
          textTransform: 'none',
          fontWeight: 600,
          borderRadius: '8px',
          minHeight: 32,
          paddingInline: 12,
          fontSize: '0.8125rem',
          ...(ownerState.variant === 'contained' ? {} : {
            borderColor: border,
            color: text,
            '&:hover': { borderColor: text, backgroundColor: 'transparent' },
          }),
        }) },
      },
      MuiButtonBase: { styleOverrides: { root: { '&.Mui-focusVisible, &:focus-visible': focus } } },
      MuiTab: { styleOverrides: { root: { '&.Mui-selected': {
        color: color('accent-text'), backgroundColor: color('accent'),
      } } } },
      // Black over the dark surface barely dims it, so the dark scrim is heavier than the light one.
      // Scope to visible backdrops so Popover/Menu/Select invisible backdrops stay transparent.
      MuiBackdrop: { styleOverrides: { root: { '&:not(.MuiBackdrop-invisible)': {
        backgroundColor: mode === 'dark' ? 'rgba(0, 0, 0, 0.75)' : 'rgba(0, 0, 0, 0.55)',
      } } } },
      MuiDialog: { styleOverrides: { paper: {
        borderRadius: value('radius-l'),
        border: `1px solid ${border}`,
      } } },
      MuiOutlinedInput: { styleOverrides: { root: { borderRadius: '8px' } } },
      MuiChip: { styleOverrides: { root: {
        borderRadius: value('radius-s'),
        fontWeight: 600,
        fontSize: '0.75rem',
        fontVariantNumeric: 'tabular-nums',
        transition: 'background-color 120ms ease-in-out, border-color 120ms ease-in-out',
        ...Object.fromEntries(tones.map(tone => [`&[data-tone="${tone}"]`, badgeColors[tone]])),
      } } },
    },
  });
  probe.remove();
  return theme;
}
