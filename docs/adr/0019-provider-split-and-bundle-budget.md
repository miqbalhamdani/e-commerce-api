# 0019 — Move the provider stack into `(app)`/`(auth)`; the ≤60 kB budget is the defect

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** findings **L1**, **X1**, **X2**; phase 4 record in `.feature-loop-state.md`; `e-commerce-web/components/providers/app-providers.tsx`; `docs/design/landing-page-design.md` (performance budget)

## Context

L1 reported `/` shipping 101 kB First Load JS against the landing-page design's
**≤60 kB** budget, of which 87.3 kB was the app-wide shared baseline. The
diagnosis was that root `app/layout.tsx` mounts ThemeProvider, QueryProvider,
UpgradeModalProvider, ConfirmProvider and sonner's Toaster on **every** route
including the three public ones. Phase 4 was scoped to exactly that.

Phase 4 did the work and **disproved its own premise**:

- **X1 — the 87.3 kB is not the provider stack.** It is `fd9d1056` (53.6 kB
  react + react-dom) + `2117` (31.7 kB Next app-router runtime) + webpack/main-app
  (2.0 kB): the stock Next 14 App Router **framework floor**. Proven by removing
  all four providers from the root layout and observing both chunk hashes
  **byte-identical** across clean builds.
- **X2 — `next build` under-reports First Load JS.** Next 14 does not count
  root-layout chunks in a page's figure. `/privacy` reported 87.5 kB before and
  after while its real HTML loaded 16 chunks. The 101 kB number this task was
  premised on was never the true figure.

## Decision

**Do the move anyway** — it is a real win on the true numbers. QueryProvider,
UpgradeModalProvider, ConfirmProvider and the Toaster moved into a new
`components/providers/app-providers.tsx`, mounted in the `(app)` and `(auth)`
layouts. Theme stayed **global**: marketing genuinely honours dark mode via
`<ThemeToggle/>` in `site-header.tsx`. `(auth)` gets the **full** stack, not just
the toaster, so the 402 bus still finds the modal on flows like accept-invite.

Measured (gzip, from prerendered HTML, polyfills excluded):

| route | before | after | delta |
|---|---|---|---|
| `/` | 177.7 kB (17 chunks) | **145.9 kB (11)** | **−31.8 kB (−17.9%)** |
| `/privacy`, `/terms`, `/pricing` | 172.5 kB (16) | 140.7 kB (10) | −31.8 kB |
| `/dashboard` | — | 180.7 kB (17) | +1 kB (wrapper moved into the group layout) |

Six chunks left the marketing pages: react-query, sonner, Radix dialog and
alert-dialog. The root layout chunk shrank 3.0 → 1.9 kB.

**And: ≤60 kB is not reachable.** The floor for `/` is 145.9 kB — 87.5 kB
framework (unreachable without leaving Next 14 App Router) plus 58.4 kB of
marketing code. The budget was set **below the framework's own floor**.

## Consequences

- Bundle numbers for this project must be measured from prerendered HTML, not
  read off `next build`.
- Largest remaining win, **not taken** (out of scope, visual change): chunk
  `1517` is 19.7 kB of `@radix-ui/react-dropdown-menu` + Popper, pulled in solely
  by `<ThemeToggle/>` in `SiteHeader`. A plain cycle button would strip ~19.7 kB
  from every public page.
- Phase 4 also fixed the foundation defects M2/M3/M4 in the same pass; suite went
  334 → 365 passing, 0 failing, with no existing test modified.

## Divergences from shipped docs

- `docs/design/landing-page-design.md`'s **≤60 kB performance budget is the
  defect** and needs rewriting against reality. Recorded under stale docs.
