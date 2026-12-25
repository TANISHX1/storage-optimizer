# 08. Frontend Design Deep Audit & Fyne UI Blueprint

> **Purpose**: Full design & UX audit of the legacy Wails/web frontend ([`gui/`](file:///home/blazex/Documents/git/storage-optimizer/gui)) to guide visual and interaction upgrades in the native **Fyne v2** desktop app ([`desktop/`](file:///home/blazex/Documents/git/storage-optimizer/desktop)).  
> **Scope scanned**: `main.go` (51 LOC), `app.go` (67 LOC), `wails.json`, `README.md`, `frontend/index.html` (749 LOC), `frontend/style.css` (2,054 LOC), `frontend/app.js` (1,520 LOC), `frontend/logo.svg` (35 LOC).  
> **Target comparison**: `desktop/main.go` (884 LOC), `desktop/theme.go` (63 LOC), `desktop/client.go`.

---

## 1. Executive Summary

The legacy `gui/` frontend achieves a **strong dark-mode visual aesthetic** modeled on Apple macOS HIG (pure black canvas, crisp neutral surfaces, tabular monospace sizes, circular radial extension breakdowns, multi-segment storage hero bar, and contextual action bars). However, it suffers from **serious UX, layout, consistency, accessibility, and engineering flaws** — dead DOM hooks, hardcoded/fabricated metrics, inconsistent semantic colors across views, inline HTML injection (XSS), missing empty/loading/error states, and zero responsive breakpoints.

**Key takeaway for Fyne (`desktop/`)**: **Port the *visual language and information hierarchy*, NOT the HTML quirks.** Keep the segmented storage hero bar, sidebar source-list navigation, radial/donut category charts, quick-location chips, and crisp duplicate-cluster cards — while fixing color consistency, real data fidelity, keyboard shortcuts, and scroll/selection ergonomics natively in Fyne.

---

## 2. Inventory of Legacy `gui/` Visual System

### 2.1 Color Palette (`style.css:23-62`)

| Token | Value | Role in `gui/` | Verdict for Fyne |
| :--- | :--- | :--- | :--- |
| `--sys-bg-base` | `#000000` | Window base canvas | Too harsh next to pure `#ffffff` text; `desktop/theme.go` already uses softer `#101216` — **keep `#101216`**. |
| `--sys-bg-sidebar` | `#111113` (hardcoded line 127) vs `--sys-bg-sidebar: #1c1c1e` (line 26) | Sidebar | **Token drift!** Actual sidebar overrides the variable. Standardize on `#14161c`. |
| `--sys-bg-card` | `#1c1c1e` | Cards & panels | Good elevation step over `#101216`. Use `#1a1d24` in Fyne. |
| `--sys-bg-elevated` | `#2c2c2e` | Hero card & hover | Good secondary elevation (`#242833`). |
| `--border-hairline` | `rgba(84, 84, 88, 0.65)` | 1px separators | Subtle hairline borders (`#2e3440`) look cleaner than Fyne's heavy default `widget.Card` borders. |
| `--text-primary` | `#ffffff` | Titles & values | Use `#ecf0f6` (less halation on dark panels). |
| `--text-secondary` | `rgba(235, 235, 245, 0.60)` | Labels & metadata | Strong hierarchy; map to `#9aa3b2`. |
| `--text-tertiary` | `rgba(235, 235, 245, 0.30)` | Eyebrows & hints | **Low contrast (≈2.4:1 on `#1c1c1e`) — fails WCAG AA.** Raise to `#6f788a` (≥4.5:1 for body text). |
| `--apple-blue` | `#0a84ff` | Primary CTA, active nav | Good focal accent (`#308cff`). |
| `--apple-green` | `#30d158` | Reclaimable, Original, Online | Keep semantic meaning strictly consistent. |
| `--apple-yellow` | `#ffd60a` | Duplicate copies (hero bar/cards) | See §3.1 — **inconsistent with purple elsewhere!** |
| `--apple-orange` | `#ff9f0a` | Stale, Cache, Warnings | Keep for stale/temp/warning tiers. |
| `--apple-red` | `#ff453a` | Destructive actions, high staleness | Never reuse for neutral "User Data" (see §3.1). |
| `--apple-purple` | `#bf5af2` | Hardlinks, Forecast, Duplicate clusters | Great accent for ML/forecast & hardlink badges. |
| `--apple-cyan` | `#64d2ff` | Historical chart curve, scan spinner | Good contrast on `#14171d`. |

### 2.2 Typography (`index.html:9-11`, `style.css:64-67`)

- Uses **Outfit** (display/KPI numbers), **Inter** (UI body), and **JetBrains Mono** (paths, SHA-256 hashes, byte counts, timestamps, kbd badges) with `font-variant-numeric: tabular-nums` on numeric cells (`style.css:782, 1397`).
- **Issue**: Loads all 3 fonts from `https://fonts.googleapis.com` at startup — breaks offline and adds external requests to a local privacy tool.
- **Fyne improvement**: Bundle lightweight TTFs (`Inter` / `JetBrains Mono`) via `go:embed` inside `desktop/` (or fall back to Fyne's embedded Noto Sans + monospace) so typography stays crisp and tabular across Ubuntu, Fedora, Arch, and offline setups.

### 2.3 Layout & Navigation Shell (`index.html:16-160`, `style.css:122-390`)

- **Left collapsible source-list sidebar** (`236px` wide) with:
  - Brand mark + workspace name (`logo.svg` + `Dentry`)
  - Quick filter input (`⌘K` / `Ctrl+K`)
  - 4 grouped sections: **Overview** (`Dashboard`), **Optimization** (`Scan & Index`, `Duplicates`, `Stale Files`, `Browse Tree`), **Intelligence** (`AI Forecast (ML)`), **Safety & Logs** (`Trash & Audit`)
  - **Live count badges** right-aligned on nav items (`Duplicates`, `Stale Files`, `Trash & Audit`)
  - Footer status pill with pulsing green dot (`Go Core Active` / socket status)
- **What `gui/` got wrong**:
  - **Fake macOS traffic-light dots** (red/yellow/green) on a **Linux** desktop app feel alien on GNOME/KDE/XFCE and duplicate the OS window frame.
  - **Toolbar mismatch**: `style.css` defines a rich `64px` sticky `.toolbar` (lines 419–456) and `app.js:161-162` writes to `#page-title` and `#page-subtitle` — **but `index.html` deleted the `<header class="toolbar">` element**, leaving users without a persistent page title or refresh/quick-scan button.
  - **Missing responsive rules**: Zero `@media` queries anywhere in 2,054 lines of CSS! At `MinWidth: 960px` (`gui/main.go:24`), `.metrics-grid` (4 cols) + `236px` sidebar + `.dashboard-grid` (2 cols) + `.ai-recommendations-grid` (3 cols) squeeze cards and overflow tables.
  - **Dead CSS bloat**: Large duplicated/overridden styles (`.btn-sm` defined twice at lines 540 and 2021; `backdrop-filter` placed on opaque `#1c1c1e` cards; `!important` used 14+ times).

### 2.4 Brand Asset Audit (`gui/frontend/logo.svg`)

- `logo.svg` is a **310×281 multi-path auto-traced vector** (35 long `<path>` strings with 20+ muted brown/tan/sage/green fills) — looks like a raster-to-SVG trace of a folder + magnifying glass.
- **Fyne improvement**: Replace with a clean **geometric 3–5 primitive vector icon** (64×64 / 256×256 PNG via `go:embed` for window icon + `.desktop` icon) using Dentry's core palette (`#0a84ff` / `#30d158` on dark slate). It will scale cleanly in system trays, Dolphin/Nautilus context menus, and GNOME app grids.

---

## 3. Critical Design & UX Flaws Found in `gui/`

### 3.1 Broken Semantic Color Coding
`gui/` assigns **conflicting colors to the exact same concepts** across adjacent widgets on the *Dashboard*:

| Concept | Hero Bar (`style.css:674-677`) | Donut Chart (`app.js:763-770`) | Metric Card / Badges | Tab View |
| :--- | :--- | :--- | :--- | :--- |
| **User Data** | **Red** (`#ff453a`) | **Red** (`#ff453a`) | Gray badge (`badge-secondary`) | Neutral |
| **Duplicates** | **Yellow** (`#ffd60a`) | *(not shown)* | Yellow card | **Purple** (`#bf5af2`) rings & badge |
| **Stale / Cache** | **Orange** (`#ff9f0a`) | **Orange** (`#ff9f0a`) | Orange card & badge | **Amber** (`#ff9f0a`) rings |
| **System Protected** | **Gray** (`#98989d`) | **Gray** (`#98989d`) | **Purple** badge (`badge-purple`) | Disabled checkbox |
| **Hardlink Twin** | *(not shown)* | *(not shown)* | **Purple** (`badge-hardlink`) | Purple |

**Fix for Fyne**: Lock **one** semantic map across every chart, badge, and card:
- `User Data`: **Blue** (`#308cff`) — neutral, calm, non-alarming.
- `Duplicates`: **Purple** (`#bf5af2`) — distinct from warnings & errors.
- `Stale / Cache / Temp / Logs`: **Amber/Orange** (`#ff9f0a`).
- `System Protected`: **Slate Gray** (`#6f788a`).
- `Reclaimable / Original (Keep) / Online`: **Green** (`#30d158`).
- `Permanent Delete / Critical / Crash Dump`: **Red** (`#ff453a`).

### 3.2 Tab-by-Tab UX Review

1. **Dashboard**
   - *Good*: "About This Mac"-style **multi-segment storage bar** above 4 KPI cards gives instant spatial comprehension. Category donut + actionable recommendations sit cleanly side by side.
   - *Bad*: Hero bar labels "Internal NVMe / System Volume" even when only a subfolder (`~/Downloads`) is indexed; percentages use `Math.max(Math.round(...), 1)` so segments can sum to `>100%`; Dashboard recommendations are static hardcoded strings instead of live engine recommendations.
2. **Scan & Index**
   - *Good*: Quick-location preset chips (`Documents`, `Downloads`, `Home`, `/tmp`), worker slider with live numeric badge, indeterminate progress strip, and snapshot history table directly below.
   - *Bad*: `<input type="file" webkitdirectory>` browser fallback rarely exposes real absolute paths; no **Cancel Scan** button; no **live ETA / dirs-scanned / errors-skipped** counters; no post-scan summary banner ("Indexed X files in Ys — Jump to Duplicates →").
3. **Duplicates Explorer**
   - *Good*: **Circular radial extension breakdown** (top wasted extensions with hover tooltips showing count, wasted bytes, share %), cluster cards showing truncated SHA-256 + copy count + wasted bytes, **hardlink twins auto-unchecked** with clear `0 B Wasted` explanation, and "Select Redundant Copies" one-click helper.
   - *Bad*: No search/filter by extension or minimum size; no "Open Containing Folder" / "Preview" action; no pagination jump/page-size selector; breakdown ring tooltips break cleanly only on exact first/last 2 nodes (`style.css:1098-1122`).
4. **Stale & Junk Files**
   - *Good*: Crisp **segmented age control** (`30d / 60d / 90d / 180d / 1y`), inline staleness **progress meter** next to numeric score, protected files locked (`disabled`), and circular extension breakdown matching Duplicates.
   - *Bad*: Table lacks **column sorting** (by size, score, age, category) and **category filter pills** (e.g., show only logs/temp/crash dumps); "Select Safe Candidates" selects *all* non-protected user documents too (dangerous default!).
5. **Browse Tree** *(missing in current Fyne `desktop/`!)*
   - *Good*: Breadcrumb path bar, "Up Directory" button, visual distinction between **Indexed** (full contrast, sizes, file counts) and **Not Indexed** (faded + dashed badge) physical subdirectories, duplicate/category indicators.
   - *Bad*: No inline "Scan this unscanned folder" action button right on the row! Adding that in Fyne would make lazy browsing awesome.
6. **AI Forecast (ML)**
   - *Good*: 3 summary KPI cards (`Daily Growth`, `Days Until Full`, `Confidence`), area-gradient historical curve transitioning to a **dashed projection line**, and 3 side-by-side recommendation cards.
   - *Bad*: No root directory selector (blended 13 different folders); **no Y-axis ticks or X-axis date labels** on future horizon; fabricated minimum growth floor (`58 MB/day`) and fake `120 GB` disk capacity; static `"High / variance < 4.2%"` confidence badge regardless of actual model error!
7. **Trash & Audit**
   - *Good*: One-click **Restore** button per trashed row, clear `TRASH` vs `PERM` pill badges.
   - *Bad*: No **status column** (`completed` vs `restored`), no search/filter, no "Empty Trash" or "Open in File Manager" button, and toast previously printed `undefined` due to `resp.restored_path` mismatch.

### 3.3 Accessibility & Polish Gaps in `gui/`
- **Keyboard navigation**: Only `⌘K`/`Ctrl+K` (sidebar search) and `Escape` (close modal). No `Tab` focus rings on custom buttons/rows, no `j/k` or arrow navigation, no `Enter` to confirm, and `user-select: none` on `body` (`style.css:109`) **prevents copying file paths**!
- **Color contrast**: `--text-tertiary` (`30%` white) and unscanned directory opacity (`0.35`) are unreadable on dark backgrounds/high-glare monitors.
- **No `title` / ARIA labels** on icon-only controls (`window-controls`, sidebar toggle).
- **Zero light-theme support**: Pure dark-only design (acceptable default, but Fyne easily supports toggling Dark/Light).
- **Modal confirmation safety**: Permanent delete preview truncates visually in a tiny `120px` box with no total-bytes highlight, and doesn't require typing/checking confirmation for large (>1 GiB) destructive batches.

---

## 4. Gap Analysis: Legacy `gui/` vs. Current Fyne `desktop/`

| Feature / Visual Element | Legacy `gui/` | Current Fyne `desktop/` | Priority |
| :--- | :---: | :---: | :---: |
| Collapsible left sidebar + section groups + live count badges | ✅ | ❌ (uses top `AppTabs`) | **High** |
| Persistent status pill (daemon UDS health dot) | ✅ | Plain text label | **Medium** |
| Multi-segment storage hero bar ("About This Mac" style) | ✅ | Simple single `ProgressBar` | **High** |
| Donut / pie category breakdown chart | ✅ | Vertical progress bars | **Medium** |
| Radial extension breakdown rings (Duplicates & Stale) | ✅ | ❌ Missing | **High** |
| Quick-location chips (`Documents`, `Downloads`, `Home`, `/tmp`) | ✅ | ❌ Missing | **Low** |
| Select Redundant Copies / Auto-select safe junk | ✅ | ❌ Manual check only | **High** |
| Inline staleness meter + category badges (colored pills) | ✅ | Text-only `[0.82 \| user]` | **Medium** |
| Sortable & filterable Stale table (category filter + sort) | ❌ | ❌ Missing | **High** |
| Browse Tree tab (with "Scan folder" action) | ✅ (no scan button) | ❌ Missing | **Medium** |
| Forecast chart with axes, gridlines, date ticks, CI band & hover | Partial (no X-axis) | Basic raw lines (fixed 760×200) | **High** |
| Real `statfs` disk capacity + per-root selector | ❌ (fabricated) | ✅ **Already better!** | Done |
| Live Go ML model metrics (MAE/RMSE/MAPE) | ❌ (hardcoded "High") | ✅ **Already better!** | Done |
| Audit log preserving `status='restored'` | ❌ | ✅ **Already better!** | Done |
| Copyable paths + file-manager "Reveal in Folder" button | ❌ | ❌ Missing | **Medium** |
| Confirmation modal showing file list + total bytes | ✅ | Basic `ShowConfirm` count only | **High** |
| Custom geometric app icon (PNG/SVG) | Auto-traced SVG | Default Fyne icon | **Low** |
| Virtualized lists (`widget.List`) for large pages | Plain DOM | Plain `VBox` (lags on large sets) | **Medium** |
| Toast / non-blocking notification bar | ✅ | Blocking `ShowInformation` dialog | **Medium** |

---

## 5. Concrete Fyne v2 Improvement Blueprint

Use this exact checklist when iterating on [`desktop/`](file:///home/blazex/Documents/git/storage-optimizer/desktop):

### Phase A — Shell, Theme & Tokens (`desktop/theme.go` + `layout.go`)
1. **Unify semantic colors** in `desktop/theme.go` (using the fixed map from §3.1 — Blue for User, Purple for Duplicates, Amber for Stale/Cache/Temp, Slate for System Protected, Green for Reclaimable/Keep, Red for Destructive).
2. **Raise contrast** of muted/placeholder text to `#8b95a7` (`≥4.5:1` on `#1a1d24`).
3. **Replace top `AppTabs` with a left sidebar (`container.NewHSplit` or fixed `220px` Border left rail)** grouped into:
   - *Overview*: Dashboard
   - *Optimize*: Scan, Duplicates, Stale, Browse
   - *Intelligence*: Forecast (ML)
   - *Safety*: Trash & Audit
   - Include live count badges (rendered as small rounded `canvas.Rectangle` + `canvas.Text` pills) and a footer green/red UDS status dot.
4. **Add a clean `go:embed` geometric icon + bundled monospace font** for aligned byte counts, hashes, and paths.

### Phase B — Custom Fyne Data Visualizations (`desktop/charts.go`)
Implement 3 small, responsive `fyne.Widget` components using `canvas.Raster` or `fyne.WidgetRenderer` (so they resize cleanly with the window instead of fixed `760×200`!):
1. **`SegmentedBar`**: Multi-segment rounded horizontal bar showing `User / Duplicates / Stale+Cache / Protected / Free` across real `statfs` capacity, with legend dots below (never exceeding 100%).
2. **`RingGauge`**: Reusable radial ring widget (for both **Category Donut** and **Top Extension Breakdown** rows in Duplicates & Stale). Clicking an extension ring filters the list below!
3. **`ForecastChart`**: Responsive canvas plot with:
   - Subtle horizontal gridlines & Y-axis byte labels
   - X-axis start/today/+30d date ticks
   - Blue solid line for actual history, purple line for Go ML forecast, translucent purple band for 95% CI (`LowerBound`–`UpperBound` already returned by `internal/ml/forecast.go`!)
   - Clear empty / `warming_up` progress bar (`snapshots_used / snapshots_required`)

### Phase C — High-Impact UX Upgrades
1. **Rich confirmation sheet** (`dialog.NewCustomConfirm`): Scrollable list of target paths + total reclaimable bytes + bold warning banner for `permanent` mode (plus an extra safety checkbox when deleting `>1 GiB`).
2. **One-click smart selection**:
   - Duplicates: `Select Redundant Copies` (auto-skips index 0 original AND all `IsHardlink` twins).
   - Stale: `Select Safe Junk Only` (selects only `temp`, `system_cache`, `system_log`, `crash_dump` — never blindly selects user documents!).
3. **Add `Browse` tab** calling `/api/v1/files/browse`, showing Indexed vs Not Indexed folders, with an inline **"Scan"** button on unscanned rows and **"Open Folder"** (`xdg-open`) on indexed rows.
4. **Non-blocking toast banner** (auto-dismissing overlay at bottom-right) instead of modal `ShowInformation` popups after every delete/restore.
5. **Keyboard shortcuts**: `Ctrl+R` refresh, `Ctrl+1..7` switch views, `Ctrl+K` focus search/filter box.
6. **Copyable paths**: Use `widget.Label` with selection or a compact `Copy` icon button on duplicate/stale rows plus `Reveal` (`xdg-open <parentDir>`).
7. **Responsive `Resize` handling & `widget.List` virtualization**: Keep scrolling smooth even with 100+ items per page and shrink grids gracefully down to `960×640`.

---

## 6. Reference Files Audited

- [`gui/main.go`](file:///home/blazex/Documents/git/storage-optimizer/gui/main.go) — Wails window setup (`1280×820`, min `960×640`, `"Dentry — Intelligent Dentry"` typo)
- [`gui/app.go`](file:///home/blazex/Documents/git/storage-optimizer/gui/app.go) — Native folder picker & notification event bridge
- [`gui/wails.json`](file:///home/blazex/Documents/git/storage-optimizer/gui/wails.json) — Build metadata (`"Dentryimizer"` typo)
- [`gui/frontend/index.html`](file:///home/blazex/Documents/git/storage-optimizer/gui/frontend/index.html) — 749 LOC markup across 7 tabs + sheet modal + toast container
- [`gui/frontend/style.css`](file:///home/blazex/Documents/git/storage-optimizer/gui/frontend/style.css) — 2,054 LOC design system, tokens, animations, tables, radial rings
- [`gui/frontend/app.js`](file:///home/blazex/Documents/git/storage-optimizer/gui/frontend/app.js) — 1,520 LOC state, rendering, API integration, Canvas forecasting
- [`gui/frontend/logo.svg`](file:///home/blazex/Documents/git/storage-optimizer/gui/frontend/logo.svg) — Auto-traced multi-path logo asset

Once these patterns are ported to `desktop/`, the legacy `gui/` directory can be deleted safely (zero active code references remain).
