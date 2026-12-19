# Frontend Design Overhaul

Design spec for the lioctad frontend redesign. Goal: a minimal, out-of-the-way,
cross-platform (desktop / tablet / mobile) design language that makes octad fun
to play and that we are proud to ship to production. Built on TailwindCSS, with
the existing `view/` templ components as the markup source.

Status: **Complete — Phases 0–5 shipped.** Whole site migrated to TailwindCSS + tokens.

Phase 4 (pre-game + secondary): creator/joiner rebuilt on `.card`/`.btn` with a
token invite field + copy button (`#copyInviteButton`/`#gameInviteLink`/`.copied`
hooks preserved), `gameInfo` retiled, about/db/404 moved onto `.page`/`.card`/
`.prose`/`.code`/`.about-table`; all per-component inline `<style>` blocks removed.
Phase 5 (cleanup/polish): **`legacy.css` deleted** and the page wrapper relocated
to `.page` in `app.css`; the 30 legacy Noto font files removed (only Inter/Poppins/
JetBrains woff2 remain); content text made selectable; a11y (global focus-visible,
reduced-motion, aria-labels) and motion already in place. `go build`/`vet`/`test` green.

Phase 2 follow-ups applied: desktop board shrunk ~25% (`--bs` cap 34rem→25.5rem at
`lg`) with a tighter grid width; the redundant title above the board removed (time
control + mode now only in the rail, highlighted in accent + larger); game grid
wrapped in a `.game-room` container as an extension point for future surrounding UI.

Phase 3: home rebuilt on a `.card` with two quick-game buttons + a primary
"Create a custom game" button; create-game modal restyled to tokens (`.modal-*`,
`.tc-*` time-control chips with `:has()`-gated submit, `.submit-btn` color picks),
inline `<style>` removed → `app.css @layer components`; modal open/close script
uses a `.open` class + Escape-to-close. Reusable `.card` / `.btn(-primary/-ghost/
-block)` components added. `go build`/`vet`/`test` green. Next: Phase 4
(pregame creator/joiner + about/db/404).

Done so far: standalone Tailwind v4 CLI (`bin/tailwindcss`, gitignored) → tokens +
dark plumbing in `view/app.css` → `cmd/lio/static/app.css`; self-hosted Inter /
Poppins / JetBrains Mono (woff2); no-flash theme script + `data-theme` toggle in
`head`; old inline `<style>` extracted to transitional `cmd/lio/static/legacy.css`;
`header`/`footer` rebuilt on utilities with a theme toggle. Game room (Phase 2):
board-centric grid + side rail via `grid-template-areas` (stacks on mobile), the
board made **fluid** off a `--bs` var (`octadground.base.css`), clocks/result
overlay/promo/thinking restyled to tokens in an `app.css @layer components` block
(state classes still toggled by `lio-game.js`; low-time `<10s` emphasis wired),
board overlays re-tinted in `green.css` (emerald targets, amber last-move; later
generalized to 8 selectable board themes — see §9.2). All JS
hook ids/classes preserved. `go build`/`vet`/`test` green. Next: Phase 3 (home +
create-game modal).

---

## 1. Decisions locked (from design Q&A)

| Axis | Decision |
| --- | --- |
| Canvas | Modern-minimal **warm** neutrals (stone family) |
| Color mode | Light + dark, **system-aware default** + persistent manual toggle |
| Accent | **Emerald** (`#10b981`, scale `#34d399` / `#059669`) — the default; **retints per board theme** (see §2 accent note) |
| Type | **Inter** (UI/body) · **Poppins** (logo/display) · **JetBrains Mono** (clocks) |
| Motion | **Subtle & snappy** (120–180ms), `prefers-reduced-motion` aware |
| Layout | Board-centric + **side rail** on desktop, stacks on mobile |
| Scope | Whole site; **game room is the anchor** (most polish) |
| Build | **Standalone Tailwind CLI** (no Node) → one embedded, cache-busted CSS |

---

## 2. Design tokens

Authored once as CSS variables so dark mode is a token swap, not a rewrite.
With Tailwind v4 these live in an `@theme` block + a `dark` custom-variant; the
values below are the source of truth.

### Neutrals — warm (stone)

| Token | Light | Dark | Use |
| --- | --- | --- | --- |
| `--surface`     | `#faf8f5` | `#1c1917` | page background |
| `--surface-2`   | `#f0ebe4` | `#292524` | panels / cards / rail |
| `--surface-3`   | `#fdfbf8` | `#322d29` | elevated (modal, popovers) |
| `--border`      | `#e7e1d8` | `#3a3531` | hairline dividers |
| `--border-strong` | `#d6cdbf` | `#4a443e` | inputs, emphasis edges |
| `--text`        | `#1c1917` | `#f5f5f4` | primary text |
| `--text-muted`  | `#78716c` | `#a8a29e` | secondary text |
| `--text-subtle` | `#a8a29e` | `#78716c` | tertiary / units |

### Accent — emerald (default; themeable per board)

| Token | Light | Dark | Use |
| --- | --- | --- | --- |
| `--accent`        | `#10b981` | `#34d399` | primary buttons, links, active clock |
| `--accent-hover`  | `#059669`* | `#10b981`* | hover |
| `--accent-press`  | `#047857`* | `#059669`* | active/press |
| `--accent-contrast` | `#ffffff` | `#06251c` | text/icons on accent |
| `--focus-ring`    | `rgba(16,185,129,.45)` | `rgba(52,211,153,.45)` | focus-visible ring |

Accent brightens one step in dark mode for vibrancy against the dark surface.

\* `--accent-hover` / `--accent-press` / `--focus-ring` are **derived** from
`--accent` via `color-mix` (defined once in `:root` — hover `84%`+black, press
`68%`+black, focus `45%`→transparent), so the values above are the emerald
defaults only, and any accent hue gets a consistent hover/press/focus for free.

**Accent is themeable per board.** Selecting a board theme (`data-board` on
`<html>` — see §9.2) also retints the whole-site accent to that theme's hue via a
one-line `[data-board="<name>"]{--accent:…}` override (+ a brighter
`[data-theme="dark"]…` variant) in `app.css`. Board accent hues (light → dark):
blue `#3b82f6`→`#60a5fa`, brown `#b45309`→`#d97706`, purple `#8b5cf6`→`#a78bfa`,
red `#ef4444`→`#f87171`, pink `#ec4899`→`#f472b6`, yellow `#eab308`→`#facc15`
(dark text `--accent-contrast:#422006`), mono (b/w) slate `#64748b`→`#94a3b8`.
The semantic colors below deliberately do **not** track the accent (a win stays
green on a red board).

### Semantic (state)

| Token | Value (light / dark) | Use |
| --- | --- | --- |
| `--win`     | `#10b981` / `#34d399` | victory, success |
| `--loss`    | `#ef4444` / `#f87171` | defeat, resign, danger |
| `--draw`    | `#a8a29e` / `#a8a29e` | draw, neutral |
| `--warn`    | `#f59e0b` / `#fbbf24` | low clock, last-move highlight |

### Radius / shadow / motion

```
--radius-sm: 6px;   --radius: 10px;   --radius-lg: 14px;   --radius-full: 9999px;
--shadow-sm: 0 1px 2px rgba(28,25,23,.06);
--shadow:    0 4px 12px rgba(28,25,23,.10);
--shadow-lg: 0 10px 28px rgba(28,25,23,.16);
/* dark mode leans on --border + subtle ring rather than heavy shadow */

--ease: cubic-bezier(.2, 0, 0, 1);
--dur-fast: 120ms;  /* color / opacity */
--dur:      160ms;  /* lift / press */
--dur-slow: 240ms;  /* overlays */
```

---

## 3. Typography

- **Inter** — all UI/body. `font-feature-settings: "cv05","ss01"` optional; use
  `tabular-nums` for clocks/scores/ratings.
- **Poppins** — logo + large display headings only.
- **JetBrains Mono** — clock time, scores, OFEN/code blocks.
- Loading: **woff2 only**, `font-display: swap`, self-hosted. Drop the legacy
  eot/svg/ttf faces in the current `head.templ` block (kills ~15 `@font-face`
  rules and several formats).

### Scale (Inter unless noted)

| Name | Size | Weight | Use |
| --- | --- | --- | --- |
| display | 2rem (32) | Poppins 700 | page/brand display |
| title | 1.5rem (24) | 600 | game title |
| lg | 1.25rem (20) | 600 | section headers |
| md | 1rem (16) | 500/600 | emphasis, buttons |
| base | .875rem (14) | 400/500 | default UI/body |
| sm | .8125rem (13) | 500 | secondary, info bar |
| xs | .75rem (12) | 500/600 | units, ratings, footer |
| clock | 1.75rem (28) | JetBrains 500, tnum | clock time |

---

## 4. Layout & responsive structure

Board-centric. CSS grid, mobile-first, one breakpoint that matters (`lg` ≈ 1024px).

```
DESKTOP  >= lg                          MOBILE / TABLET  < lg
+--------------------------------+      +----------------------+
| header: logo        nav  [D] | |      | header  logo   [D] = |
+------------------+-------------+      +----------------------+
|                  | opponent  t |      |     opponent      t  |
|                  |-------------|      +----------------------+
|     B O A R D    | game info   |      |                      |
|    (hero, fluid) | controls    |      |      B O A R D       |
|                  |-------------|      |     (fluid square)   |
|                  | you       t |      |                      |
+------------------+-------------+      +----------------------+
| footer                         |      |     you           t  |
+--------------------------------+      +----------------------+
                                        | info bar             |
                                        +----------------------+
                                        | footer               |
```

- Grid: `grid lg:grid-cols-[minmax(0,1fr)_clamp(280px,28vw,340px)]`, board in
  col 1, rail in col 2; on mobile a single column with explicit DOM order
  (opponent → board → you → info).
- **Board sizing (the one real refactor):** replace the fixed `320px` in
  `octadground.base.css` with a fluid square — `width:100%`, `aspect-ratio:1`,
  `max-width: clamp(300px, 92vw, 560px)` on the wrapper; inner octadground
  elements are already %-based. The promo selector and result overlay must move
  off hard-coded `320px` to `100%/100%` of the board container, and promo file
  offsets (`fa/fb/fc/fd`) become `0/25%/50%/75%`. Verify drag/coords still align
  after the change.

---

## 5. Component plan

### Shell (all pages)
- **head** — link `/app{CacheKey}.css`; tiny inline no-flash theme script sets
  `documentElement.dataset.theme` from `localStorage.theme` or
  `matchMedia('(prefers-color-scheme: dark)')` before paint. Drop the ~600-line
  `<style>` block.
- **header** — Poppins wordmark `li[octad].org`, nav links, **theme toggle**
  (sun/moon, persists to localStorage). Sticky on desktop, compact on mobile.
- **footer** — muted, low-emphasis; About · DB · version · copyright.

### Home
- Quick-game buttons (vs human 👶 / vs computer 🤖) → real buttons with hover
  lift + accent, large tap targets.
- Create-game button → opens modal.
- **Create-game modal** — `--surface-3`, time-control chips as a selectable grid
  (accent on selected/hover), white/random/black submit using piece glyphs.

### Room — pregame
- **gameInfo** card — variant / color / pool; panel surface, soft border.
- **creator** — invite-link field + copy button (success flip), cancel (loss color).
- **joiner** — game info + join button (accent).

### Room — game (anchor)
- **gameTitle** — title type.
- **clock** ×2 — name (YOU/OPPONENT), tabular mono time, score chip, rating,
  thinking dots; states: idle / **active** (accent tint + accent time) / **low**
  (loss color + 1s pulse). Progress bar uses accent when active.
- **board** — fluid square; emerald move-dest/selected, **amber last-move**
  (contrast vs the green destinations), red check radial (keep).
- **promo selector / shade** — re-themed, sized to board.
- **result overlay** — surface-3 card, win/loss/draw headline color, score,
  rematch (accent) / home, countdown; fade+scale in.
- **info bar** — connection / crowd / latency; muted, small.

### Other
- **about**, **db**, **404** — brought into the token system; lighter polish.

---

## 6. Build & integration

Standalone **Tailwind CLI** (single pinned binary, no Node), wired alongside
`templ generate` → `go build`.

- **Input:** `src/view/app.css` — `@import "tailwindcss";` + `@theme` tokens +
  `@custom-variant dark` (class/attribute strategy) + a small `@layer
  components` for shared widgets (`.btn`, `.card`, `.clock`, …).
- **Output (committed, embedded):** `src/cmd/lio/static/app.css`.
- **Content sources scanned:** `view/**/*.templ`, `cmd/lio/static/*.js` (classes
  toggled by `lio-game.js` etc.). Safelist runtime-concatenated classes (e.g.
  `class={ "gcon " + color }`, board state classes added by JS).
- **Commands:**
  ```bash
  # one-shot (add to build):
  templ generate ./view
  tailwindcss -i view/app.css -o cmd/lio/static/app.css --minify
  go build ./...
  # dev watch:
  tailwindcss -i view/app.css -o cmd/lio/static/app.css --watch
  ```
- **Link:** `<link rel="stylesheet" href={ "/app" + meta.CacheKey + ".css" }/>`
  in `head` — rides the existing `strictFs` cache-bust, zero server changes.

---

## 7. Motion & accessibility

- Hover: `translateY(-1px)` + bg/border shift + shadow grow (`--dur-fast`).
- Press: `translateY(0) scale(.98)` (`--dur`).
- Focus: `:focus-visible` → 2px `--focus-ring` + 2px offset (no animation).
- Board highlights fade `--dur-fast`; clock-low pulse 1s ease-in-out; result
  overlay fade+scale `--dur-slow`.
- **`@media (prefers-reduced-motion: reduce)`** disables transforms/animations
  globally; state still conveyed by color/opacity.
- Contrast: verify text/accent pairs hit WCAG AA in both themes (warm neutrals
  + emerald are close on the light panel — check `--text-muted` on `--surface-2`).
- All interactive controls keyboard-reachable with visible focus.

---

## 8. Phased rollout

Each phase ends with `templ generate ./view && go build ./... && go test ./...`
plus a visual check in light + dark, desktop + mobile widths.

0. **Pipeline** ✅ — Tailwind CLI build, `app.css` input/output, tokens, dark
   plumbing + no-flash script + theme toggle; link CSS. Old styles still load.
1. **Shell** ✅ — head/header/footer on tokens; global inline `<style>` extracted
   to transitional `legacy.css` (strangler migration; not deleted outright so
   unmigrated pages keep working — `app.css` loads first and owns `body`).
2. **Game room (anchor)** ✅ — grid + side rail, fluid board, clocks, overlays,
   promo, info bar, reserved resign/draw/move-history slots. *(Includes the board
   fluid-sizing refactor; needs a real-server pass to confirm octadground piece
   alignment + coords at non-320px sizes.)*
3. **Home** ✅ — quick-game buttons + create-game modal on `.card`/`.btn`/`.modal-*`
   components; inline modal `<style>` removed.
4. **Pregame + secondary** ✅ — creator/joiner/gameInfo, about, db, 404 on
   `.card`/`.btn`/`.prose`/`.code`; inline `<style>` blocks removed.
5. **Polish** ✅ — `legacy.css` + legacy Noto fonts deleted, `.page` wrapper,
   selectable content text, a11y (focus-visible/reduced-motion/aria) + motion.

---

## 9. Decisions (resolved)

1. **Side-rail contents** — clocks + game-info + connection, **plus reserved
   frontend-only placeholder slots** for resign / offer-draw / move-history so
   the layout accommodates them later without a reflow. No backend work implied;
   placeholders are disabled/hidden until wired.
2. **Board & piece theme** — *originally*: keep the green board SVG + alpha
   pieces, re-tinting only the interaction overlays to the emerald/amber tokens
   (move-dest emerald ~40%, selected emerald ~50%, last-move amber ~35%, check
   red radial kept). **Superseded (2026-07-06):** now a full **selectable** theme
   system — 8 board themes (green/blue/purple/pink/red/brown/yellow/mono) + 3
   piece sets (alpha/cburnett/merida), chosen via `data-board`/`data-piece` on
   `<html>` (mirroring `data-theme`), wired to the preferences popover, and each
   board **retints the whole-site accent** (see §2 accent note). Per board: an SVG
   in `res/img/board/<name>.svg` (square colors) + scoped CSS in
   `res/themes/board/<name>.css` (coords + the same overlay tints, now
   `--accent`/`--warn`-driven) + the accent override in `app.css`. The overlay
   recipe from the original decision is unchanged; it just applies across all
   themes.
3. **Last-move hue** — **amber** `rgba(245,158,11,.35)`, distinct from the
   emerald move-destination dots.
4. **Logo** — **keep** the `li[octad].org *alpha` wordmark as-is.
```
