import { createTheme } from '@mui/material/styles';

declare module '@mui/material/styles' {
  interface Palette { surface2: string }
  interface PaletteOptions { surface2: string }
}

export const colorScheme = matchMedia('(prefers-color-scheme: dark)');
export const tones = ['ok', 'warn', 'danger', 'info'] as const;
export type Tone = typeof tones[number];

export function boardTheme() {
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
  const theme = createTheme({
    palette: {
      mode: colorScheme.matches ? 'dark' : 'light',
      background: { default: color('bg'), paper: color('surface') },
      surface2: color('surface-2'),
      text: { primary: color('text'), secondary: color('muted') },
      divider: color('border'),
      primary: { main: color('accent-text') },
    },
    shape: { borderRadius: radius },
    typography: { fontFamily: value('font') || 'system-ui, sans-serif' },
    components: {
      MuiAppBar: { styleOverrides: { root: { backgroundImage: 'none' } } },
      MuiPaper: { styleOverrides: { root: { backgroundImage: 'none' } } },
      MuiCard: { styleOverrides: { root: { borderRadius: radius, borderColor: color('border') } } },
      MuiButtonBase: { styleOverrides: { root: { '&.Mui-focusVisible, &:focus-visible': focus } } },
      MuiTab: { styleOverrides: { root: { '&.Mui-selected': {
        color: color('accent-text'), backgroundColor: color('accent'),
      } } } },
      MuiDialog: { styleOverrides: { paper: { borderRadius: value('radius-l') } } },
      MuiChip: { styleOverrides: { root: {
        borderRadius: value('radius-s'),
        ...Object.fromEntries(tones.map(tone => [`&[data-tone="${tone}"]`, badgeColors[tone]])),
      } } },
    },
  });
  probe.remove();
  return theme;
}
