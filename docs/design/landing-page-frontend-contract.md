# Landing Page — Frontend Contract

**Status:** built and green in `e-commerce-web/`. Authoritative for the
`(marketing)` route group.

Companion to `landing-page-design.md` (the phase-1 design) and
`frontend-foundation-contract.md` (the design system and test harness this is
built on). Where the design doc describes a `src/` layout and a
`getPublicPlans()` accessor, the shipped code follows the foundation instead:
there is no `src/`, and the plan accessor is the existing `lib/plans.ts`. That
is a reconciliation, not a deviation — the contract it satisfies is identical.

---

## 1. What exists

```
app/(marketing)/
  layout.tsx              marketing metadata + shell + the consent mount
  page.tsx                "/"  — hero, features, how-it-works, pricing, FAQ, final CTA
  pricing/page.tsx        "/pricing" — the same <PricingGrid/> as the "/" section
  terms/page.tsx          "/terms"   — PLACEHOLDER, see §4
  privacy/page.tsx        "/privacy" — PLACEHOLDER except the cookie section, see §4
  opengraph-image.tsx     build-time OG card (next/og), 1200×630
app/sitemap.ts            /sitemap.xml
app/robots.ts             /robots.txt
components/marketing/     sections + the three client islands
content/                  features.ts · steps.ts · faq.ts · plan-copy.ts
lib/site.ts               siteConfig, absoluteUrl, signupHref, contactHref
lib/consent.ts            the consent cookie record
lib/analytics.ts          loadAnalytics() — the only path to a vendor script
public/hero-catalog-placeholder.png
tests/marketing/          56 tests: LP-T01..LP-T06 + axe + a static-generation guard
```

All four marketing routes build as `○ (Static)`.

---

## 2. The hero screenshot — where the real asset goes

| | |
|---|---|
| **Path to replace** | `e-commerce-web/public/hero-catalog-placeholder.png` |
| **Dimensions** | **1200 × 750** (8:5). Keep them exactly, or update `width`/`height` in `components/marketing/hero.tsx` in the same commit. |
| **Format** | PNG source. Next serves AVIF then WebP from it (`images.formats` in `next.config.mjs`). |
| **Budget** | ≤ 120 KB for the PNG source. The placeholder is 7 KB, so the real asset will move the number — re-measure after swapping. |
| **What it must show** | The product list view with the category tree visible in the sidebar. Hierarchy and volume at a glance: that is the product. |
| **Rendered cap** | ~1024px wide (`sizes="(max-width: 768px) 100vw, (max-width: 1280px) 90vw, 1024px"`). Do not ship a 2560px screenshot. |

Two things to also do when the real asset lands:

1. **Update the `alt` text** in `hero.tsx` to describe what the screenshot
   actually shows. The current alt describes the intended image.
2. **Delete the `<figcaption>`** reading "Interface preview — a placeholder until
   the catalog screens ship". It is there so nobody mistakes a mock for the
   product; once the image is real it is noise. `tests/marketing/landing-page.test.tsx`
   asserts the width/height, not the caption, so removing it breaks nothing.

The image carries `priority` (emits the preload hint) and explicit dimensions, so
CLS is zero and the layout will not move when the file is swapped.

**Text-LCP fallback is already taken.** The hero headline is plain text above the
image and paints with the document, so the measured LCP element is text even if
the screenshot is slow. No further work is needed if a throttled run misses 2.0s
— the image is already below the fold boundary on a phone.

---

## 3. `planCopy` — how billing truth and marketing prose stay apart

Two files, deliberately:

| File | Owns | Changed by |
|---|---|---|
| `lib/plans.json` | ids, labels, prices, limits, order | the Go generator only; `npm run plans:check` CI-diffs it and fails on drift |
| `content/plan-copy.ts` | `bestFor`, `cta`, `badge`, and the footnote | anyone editing marketing copy |

```ts
export type PlanCopy = {
  bestFor: string;   // one line under the plan name
  cta: string;       // button label, verb-first
  badge?: string;    // set on exactly ONE plan: "Most popular"
};

export const PLAN_COPY: Record<PlanCode, PlanCopy> = { free: …, starter: …, pro: … };
```

`Record<PlanCode, PlanCopy>` is the load-bearing part: adding a plan code in Go
widens `PlanCode`, which breaks `tsc` here until someone writes copy for it. A
plan cannot reach the pricing page without copy, and the failure is at compile
time rather than as a blank card in production.

`components/marketing/pricing-grid.tsx` is the only component that reads plans,
and it is rendered by both `/#pricing` and `/pricing`, so the two surfaces cannot
disagree. Every number goes through `formatMoneyCents` / `formatNumber` /
`RESOURCE_LABELS`; `null` renders as "Unlimited …" and plurals are chosen on the
value (`1 team member` vs `3 team members`).

`content/faq.ts` is a **function**, not a constant, for the same reason: four of
the seven answers quote plan limits, and they read them from `lib/plans.ts`.

`tests/marketing/pricing.test.tsx` reads `lib/plans.json` off disk and asserts
the DOM against it. There is no price or limit literal anywhere in the tests.

---

## 4. Still placeholder

### `/terms` and `/privacy`

Both routes exist and resolve — they previously 404'd from the auth and
marketing footers, which is worse than an honest stub. What is there:

- A loud, non-dismissible notice: *"Placeholder — this text has not been through
  legal review"*, with the word "placeholder" in text, not colour alone.
- A section skeleton (numbered headings) with the body of each reading
  **"Pending legal review."** — deliberately not a draft. Convincing fake legal
  prose is worse than an obvious placeholder, because it can be mistaken for an
  agreement.
- `robots: { index: false }` on both, so a stub cannot be indexed.
- `TODO(legal):` at the top of each file.

**The exception, which is real and must stay accurate:** the privacy page's
section 7, *"Cookies this site sets"*. It factually describes the mechanism this
codebase implements, it is what the consent banner links to, and it names the
`cat_consent` cookie by importing the constant. Counsel may reword it;
engineering owns whether it is still true. If `lib/consent.ts` or
`lib/analytics.ts` changes, that section changes with it.
`tests/marketing/legal-pages.test.tsx` asserts both the placeholder banner and
the cookie section, so removing either fails the suite.

### Other placeholders

- **Analytics vendor is not chosen.** `lib/analytics.ts` is vendor-agnostic:
  set `NEXT_PUBLIC_ANALYTICS_SRC` (the script URL) and
  `NEXT_PUBLIC_ANALYTICS_HOST` (the CSP origin) and it works with no code change.
  With neither set, `loadAnalytics()` is a deliberate no-op — an unconfigured
  environment must not break the page, and must not pretend consent was honoured.
- **Domain.** `siteConfig.url` defaults to `https://catalog.example.com`,
  overridable with `NEXT_PUBLIC_SITE_URL`. It only affects absolute URLs in
  metadata, JSON-LD and the sitemap.
- **`hello@` mailbox.** `siteConfig.contactEmail` is
  `hello@catalog.example.com`. It must exist before launch — LP-06 is a mailto,
  so a dead address is a dead contact channel.
- **Footer copyright year** is `new Date().getFullYear()` evaluated at build
  time. A site not rebuilt across a new year shows a stale year.

---

## 5. How the consent gate wraps analytics

```
served HTML          →  contains NO analytics tag, ever
ConsentGate (client) →  mount: readConsent()
                          null        → show banner, load nothing
                          {false}     → hide banner, load nothing
                          {true}      → hide banner, loadAnalytics()
                        Accept  → writeConsent(true)  → loadAnalytics()
                        Decline → writeConsent(false) → nothing
lib/analytics.ts     →  loadAnalytics() is the ONLY code path that can create
                        a <script> pointing at the vendor. Two call sites, both
                        in ConsentGate.
```

**Storage.** First-party cookie `cat_consent`, `SameSite=Lax`, `Secure` on
HTTPS, ~180 days, no `Domain` attribute — so it stays scoped to the marketing
host and can never ride along on an authenticated API request. Value is
`{v, analytics, ts}`; bumping `CONSENT_VERSION` invalidates every stored choice
after a policy change, and a stale version re-asks.

**Withdrawal.** `CookiePreferencesButton` in the footer dispatches a
`catalog:consent-reopen` window event; `ConsentGate` listens and reopens, moving
focus to the first button — but only when reopened, never on a first page load.
Two islands, no shared provider hoisted into the static shell.

**UI posture.** Non-modal `role="region" aria-label="Cookie consent"`, not a
Dialog. It does not trap focus and does not block reading the page; consent
obtained by coercion is not consent. Accept and Decline are the same size and
the same visual weight — a test asserts the height classes match.

**CSP is the second line, not the gate.** CSP is static per response and cannot
be conditioned on a client-side choice, so the analytics host stays in
`script-src`/`connect-src` at all times. What actually prevents the load is
whether we run the loader. CSP caps the blast radius to one known host.

---

## 6. Security headers

Set in `next.config.mjs` `headers()` for `/:path*`:
CSP, `Strict-Transport-Security`, `X-Content-Type-Options: nosniff`,
`X-Frame-Options: DENY`, `Referrer-Policy`, `Permissions-Policy`. CSP includes
`frame-ancestors 'none'`, `base-uri 'self'`, `form-action 'self'`,
`object-src 'none'`, `upgrade-insecure-requests`.

Two deliberate compromises, stated rather than hidden:

1. **`script-src` carries `'unsafe-inline'`.** The App Router bootstraps every
   page with inline `self.__next_f.push(...)`. Removing `'unsafe-inline'`
   requires a per-response nonce, which requires dynamic rendering — which
   directly contradicts the "every marketing route is statically generated"
   constraint. On a page with no user input, no forms and no third-party script
   by default, trading a CDN-cacheable static page for a nonce is the wrong
   call. Revisit if the marketing site gains a server runtime.
2. **HSTS has no `includeSubDomains`.** It must be agreed with whoever owns the
   API and back-office subdomains first — enabling it unilaterally can break a
   sibling service still reachable over HTTP.

Header verification is a deploy-time check; nothing in vitest asserts response
headers.

---

## 7. Constraints a future change must not break

`tests/marketing/static.test.ts` enforces these by scanning source. The design
asked for an ESLint rule; there is no ESLint config in this repo and
`next lint` is disabled during builds, so a lint rule would be a rule nobody
runs. Same constraint, expressed as a test that actually executes.

1. **No route in `(marketing)` reads `cookies()`, `headers()`, `searchParams`,
   `draftMode()`, or exports `dynamic`/`revalidate`.** Any of them opts the route
   out of static generation and lets a per-visitor assumption into a page a CDN
   serves to everyone. (The scan strips comments first, so a doc comment naming
   the API is not a false positive.)
2. **`components/marketing/` contains exactly three client islands**:
   `mobile-nav.tsx`, `consent-gate.tsx`, `cookie-preferences-button.tsx`. A
   fourth `"use client"` fails the test. That is the intended friction — it needs
   a performance justification, not a quiet merge.
3. **Marketing code imports no `@/lib/api`, `@/lib/session`, `@/hooks/use-api`,
   or anything from `@/app/(app)`.** The public bundle contains no credentialed
   request of any kind.

---

## 8. Type-scale tokens added

The back-office scale stops at `text-3xl` (30px) because a dense admin screen has
no use for more. A marketing hero does. Three **new scale steps** were added to
`tailwind.config.ts` rather than writing raw values in components:

| Token | Size | Used by |
|---|---|---|
| `text-4xl` | 36px / 40px | section `<h2>`, pricing figure, hero at 360px |
| `text-5xl` | 44px / 48px | hero `<h1>` at ≥768px, `/pricing` `<h1>` |
| `text-6xl` | 56px / 60px | hero `<h1>` at ≥1024px |

They are marked **marketing only** in the config. Do not use them inside `(app)`.
No colour token was added, so `tests/design/tokens.test.ts` and its 47 contrast
assertions are untouched.

---

## 9. Measured sizes (from `next build`, not estimated)

| Asset | Size |
|---|---|
| `/` HTML | 116 KB raw, **15.9 KB gzip** |
| CSS (whole app, one file) | **9.4 KB gzip** |
| `/` First Load JS (Next's own number) | **101 kB** — of which **87.3 kB is the pre-existing app-wide shared baseline** |
| JS chunks unique to `/` vs a bare root-layout route | **5.4 KB gzip** |
| `(marketing)` layout island chunk | **5.7 KB gzip** |
| Hero placeholder PNG | 7 KB (real asset budget: ≤ 120 KB) |
| Build-time OG image | 42 KB PNG |

**The design's ≤ 60 kB client-JS budget is not met, and cannot be met from inside
`(marketing)`.** The marketing code itself is ~5 KB gzip. The other ~87 kB is
`app/layout.tsx` — outside this feature's territory — mounting `ThemeProvider`,
`QueryProvider`, `UpgradeModalProvider`, `ConfirmProvider` and sonner's
`<Toaster>` on **every** route, including the three public ones that need none of
them. Moving that provider stack down into the `(app)` and `(auth)` layouts would
drop the public pages close to the framework floor. That is a root-layout change
and belongs to whoever owns the shell.

**Lighthouse was not run** — no headless Chrome in this environment. The numbers
above are build output, not a Lighthouse score. LP-T06's ≥ 90 assertion is still
outstanding and needs a browser-based run.

---

## 10. Known gaps

1. **Lighthouse / LP-T06** — not run here. See §9.
2. **LP-T01 is structural, not visual.** jsdom has no layout engine and does not
   evaluate media queries, so the tests assert that every section, heading and CTA
   is present at 360/768/1440 and that nothing is conditionally dropped. "Two
   columns at 768px" and "no horizontal scroll at 360px" need a real browser.
   Carried as an explicit gap rather than faked with a mock that asserts nothing.
3. **LP-T05 asserts the injected `<script>` element**, not a captured network
   request — jsdom does not fetch script `src`. That is the closest observable
   proxy without a browser; a Playwright run should assert the request itself.
4. **Security headers are not asserted anywhere.** They are a deploy-time check.
5. **`/pricing/<id>` per-plan pages do not exist.** `id` is documented as the
   public slug and is used in `?plan=<id>`, but only `/pricing` is built. Add
   them if ads ever need a per-plan landing URL.
