# kōjō 工場 — brand assets

| File | Use |
|---|---|
| `logo-lockup-light.svg` / `logo-lockup-dark.svg` | README header, docs, site nav (light / dark backgrounds) |
| `logo-mark.svg` / `logo-mark-white.svg` | Mark alone, on light / dark |
| `logo-mark-mono-*.svg` | One-colour print, stickers, embossing |
| `logo-wordmark*.svg` | Text-only placements |
| `app-icon.svg`, `png/icon-*.png`, `png/apple-touch-icon.png` | Dashboard PWA, Slack/GitHub App avatar |
| `favicon.svg`, `favicon.ico`, `png/favicon-*.png` | Browser tab (simplified mark for small sizes) |
| `social-preview.svg` / `png/social-preview.png` | GitHub repo social preview (1280×640) |

Colours: Ink `#111418` · Signal `#FF5A1F` · Steel `#4B5563` · Paper `#F4F4F2`

Rules: keep clear space of one top-bar height around the mark; don't use the 3-block mark below 32 px (use `favicon.svg`); only the middle block is ever orange.

README header:

```html
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-lockup-dark.svg">
  <img alt="kōjō" src="assets/logo-lockup-light.svg" height="72">
</picture>
```
