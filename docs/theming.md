# Brand a hosted board

Set `branding` in the [instance configuration](configuration.md). For example, put `instance.json`
beside a `brand/` directory containing `logo.svg`, `logo-dark.svg`, `icon.png` and `theme.css`:

```json
{
  "version": 1,
  "branding": {
    "name": "Acme Delivery",
    "logo": "brand/logo.svg",
    "logo_dark": "brand/logo-dark.svg",
    "favicon": "brand/icon.png",
    "theme": "brand/theme.css",
    "show_metronome_mark": true
  }
}
```

Run `metronome serve --config instance.json`. Relative paths are relative to that JSON file.
Metronome reads the files once before opening the database and refuses to start if a file is missing,
unreadable, empty, not a regular file, too large or of the wrong type. Restart to pick up changes.
For a ConfigMap-based deployment see [Kubernetes](kubernetes.md#branding).

The display name appears in the browser title and the top bar. Omit it for `Metronome`; when set it
must be 1–64 characters, trimmed and without control or format characters. Omit the favicon to keep
the built-in one. Omit both logos for the Metronome mark, or supply just `logo` to use it in both
schemes. A dark logo requires a light logo. A custom logo replaces the mark in the board link but
keeps a small "Powered by Metronome" label. Set `show_metronome_mark: false` to hide the label or
the built-in header mark without changing the favicon.

Images must be SVG, PNG or WebP, with a matching extension and content, at most 256 KiB each.
SVG must be UTF-8 with a root in the SVG namespace and no DOCTYPE or other XML directives. The
theme must be UTF-8 `.css` without NUL and at most 64 KiB. No `@import` or backslash escapes are
allowed. Use only root-relative, same-origin paths in `url()` (one leading slash, not `//`).
Use system or locally installed font stacks; the board's CSP does not allow web fonts.

The board loads configured files from `/brand/logo`, `/brand/logo-dark`, `/brand/favicon` and
`/brand/theme.css` on the same origin. Unconfigured paths return 404. The files are public to
anyone who can reach the board, even with API authentication enabled. They are served with
`Cache-Control: no-cache`, `X-Content-Type-Options: nosniff` and a sandbox CSP, so a custom SVG
opened directly cannot run scripts. The board's own CSP is unchanged.

## Stable theme properties

Without a saved choice, the board follows `prefers-color-scheme` and leaves `data-theme` unset on the
document root. The header's Light/Dark switch sets `data-theme` to `light` or `dark` and saves the
choice in `localStorage` under `metronome.theme` so it survives reloads.

`theme.css` loads after the board's bundled stylesheet (`/assets/index.css`). Built-in mode selectors
have the same specificity as `:root`, so a base override on `:root` applies in both modes unless your
theme sets a dark value. Omit properties to retain the built-in values.

Put dark rules after the base rules. Use `:root:where([data-theme="dark"])` outside the media query to
apply dark colors when a user selects Dark, even on a light OS. In the dark media query, use
`:root:where(:not([data-theme="light"]))` to keep the light palette when a user selects Light.
An existing unscoped `:root` rule in a dark media query still works, but it applies on a dark OS
even when the user selects Light, which can leave dark-mode text colors on light surfaces.

| Group | Supported custom properties |
| --- | --- |
| Light and dark surfaces and text | `--bg`, `--surface`, `--surface-2`, `--text`, `--muted`, `--border`, `--focus` |
| Light and dark status colors | `--ok`, `--ok-bg`, `--warn`, `--warn-bg`, `--danger`, `--danger-bg`, `--info`, `--info-bg` |
| Light and dark accent colors | `--accent`, `--accent-text` |
| Light and dark Metronome mark colors | `--brand-ink`, `--brand-pendulum` |
| Shape and type | `--radius-s`, `--radius-m`, `--radius-l`, `--font`, `--brand-logo-height` |

These names are stable. Other custom properties, selectors, class names and layout are unsupported
and may change. Check text contrast and focus visibility in both schemes.

Acme's `brand/theme.css`:

```css
:root {
  --accent: #d7f3ed;
  --accent-text: #005648;
  --focus: #00816e;
  --brand-pendulum: #00816e;
  --radius-m: 8px;
  --font: system-ui, sans-serif;
}

:root:where([data-theme="dark"]) {
  --accent: #18433d;
  --accent-text: #adf6e5;
  --focus: #81dec8;
  --brand-pendulum: #81dec8;
}

@media (prefers-color-scheme: dark) {
  :root:where(:not([data-theme="light"])) {
    --accent: #18433d;
    --accent-text: #adf6e5;
    --focus: #81dec8;
    --brand-pendulum: #81dec8;
  }
}
```
