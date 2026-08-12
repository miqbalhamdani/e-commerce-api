# Landing Page — Frontend Design

Deliverable A (PRD §3). Public marketing site for the multi-tenant catalog SaaS.
Lives in `e-commerce-web/` inside the `(marketing)` route group.

**Stack (decided, not re-litigated):** Next.js 14+ App Router, SSG, TypeScript, Tailwind, shadcn/ui, hosted on Vercel/CDN. No backend, no database. The only data dependency is the shared plan configuration.

**Scope boundary:** the auth-tenancy feature owns the app skeleton (App Router setup, Tailwind config, shadcn init, the `(marketing)` vs `(app)` route-group split) and the `/signup` + `/login` screens. This document designs only what lives inside `(marketing)`.

---

## 1. Route & page structure

Everything under `(marketing)` is statically generated at build time. No route in this group reads a request, a cookie, or a session — see §7.1.

```
e-commerce-web/
  src/
    app/
      (marketing)/
        layout.tsx              # marketing shell: header, footer, consent mount, JSON-LD
        page.tsx                # "/"  — the landing page (all 6 sections)
        terms/page.tsx          # "/terms"
        privacy/page.tsx        # "/privacy"  (must describe the analytics cookie — LP-07)
        opengraph-image.tsx     # static OG image for "/"
      robots.ts                 # → /robots.txt
      sitemap.ts                # → /sitemap.xml
      (app)/                    # NOT OURS — auth-tenancy owns this
    components/
      marketing/…               # see §4
    content/
      features.ts  steps.ts  faq.ts  planCopy.ts   # marketing copy, typed, no JSX
    config/
      plans.json                # GENERATED — do not hand-edit (§5)
      plans.ts                  # typed accessor over plans.json (§5, §9)
    lib/
      analytics.ts  consent.ts  siteConfig.ts
```

### Routing decisions

| Decision | Choice | Reason |
|---|---|---|
| One page or six routes? | **One page (`/`) with in-page anchor sections** | Marketing sites convert better on a single scroll; also the smallest possible LCP path and the simplest sitemap. Sections get `id`s (`#features`, `#how`, `#pricing`, `#faq`) so header nav and footer can deep-link. |
| Terms / Privacy | Separate static routes | Legally must be linkable and indexable on their own URLs. Privacy is also where LP-07 points for the cookie explanation. |
| Contact | **No route** — `mailto:` link | See §8, the explicit LP-06 recommendation. |
| Rendering mode | Every route a Server Component, no `dynamic`, no `revalidate` | Guarantees `output: 'export'`-compatible fully static HTML. Client components are the three islands in §4.1 only. |
| Login/Signup | Cross-group `<Link>` to `/signup`, `/login` | Same Next app, so these are internal links, not external hrefs — no full page reload on the primary CTA. |

### CTA routing contract (LP-T02)

| Surface | Target |
|---|---|
| Header — primary | `/signup` |
| Header — secondary | `/login` |
| Hero — primary "Start Free" | `/signup?plan=free` |
| Hero — secondary "See pricing" | `#pricing` (in-page anchor) |
| Pricing card — Free | `/signup?plan=free` |
| Pricing card — Starter | `/signup?plan=starter` |
| Pricing card — Pro | `/signup?plan=pro` |
| Final CTA band | `/signup?plan=free` |
| Footer | `/terms`, `/privacy`, `mailto:…`, `/login` |

The `plan` query value is **`Plan['id']` taken from the plan config**, never a hand-typed string. A single helper builds it so LP-T02 has one place to break:

```ts
// src/lib/links.ts
export const signupHref = (planId?: PlanId) =>
  planId ? `/signup?plan=${planId}` : '/signup';
```

Auth-tenancy is responsible for what `/signup` does with an unknown or absent `plan` param (fall back to the default plan). Marketing must not assume it is validated here.

---

## 2. Section-by-section content plan

Copy direction is constrained by the PRD's explicit non-goals. **Never imply:** a storefront or checkout, multi-currency, Shopify/WooCommerce or any third-party integration, a public API or webhooks, native mobile apps, custom fields. Positioning is "the system of record for your catalog", never "sell online".

Personas to speak to, in priority order: Admin/Owner (decides, pays), Catalog Manager (uses it daily, feels the pain), Viewer (mentioned only as a seat type in the roles copy).

### 2.1 Hero — the 5-second test

The whole objective ("communicate the value proposition within 5 seconds") lives or dies here.

- **Headline:** *One place to organize every product you sell.*
- **Alternate for A/B later:** *Your product catalog, finally organized.*
- **Subheadline:** *Build a category structure that makes sense, manage thousands of products without a spreadsheet, and give your team exactly the access they need. Free to start.*
- **Primary CTA:** `Start Free` → `/signup?plan=free`
- **Secondary CTA:** `See pricing` → `#pricing` (ghost button; deliberately low-contrast against the primary so the 5-second read lands on one action)
- **Trust line under the CTAs:** *No credit card required · 50 products free forever* — the "50" is read from the plan config, not typed (§5).
- **Visual:** one product screenshot of the catalog list view with the category tree visible in the sidebar. It must show hierarchy and volume at a glance, because that *is* the product.

Deliberately absent: logo walls or customer counts we don't have, and any word suggesting we take orders.

### 2.2 Features — 6 blocks

Fixed by the PRD. Each is an icon + 3–5 word title + one sentence of benefit-first copy. Grid is 1 / 2 / 3 columns at 360 / 768 / 1440.

| # | Title | Copy direction | Persona |
|---|---|---|---|
| 1 | Category hierarchy | Nest categories as deep as your business actually is; move a branch and everything under it follows. | Catalog Manager |
| 2 | Product management | Create, edit, duplicate and archive products with the fields that matter — SKU, price, status, images. | Catalog Manager |
| 3 | CSV import & export | Bring your existing catalog in from a spreadsheet, validate before it commits, and export any view back out. | Catalog Manager |
| 4 | Search & filters | Find any product by name, SKU or category in one search box; filter by status and stack filters. | Viewer |
| 5 | Team roles | Owner, manager and viewer roles, so ops can edit and sales can only look. | Admin/Owner |
| 6 | Bulk actions | Recategorize, publish or archive hundreds of products in one pass instead of one at a time. | Catalog Manager |

Copy rule for #3: say "spreadsheet" and "CSV", never "integration" or "sync" — those imply the third-party connectors we do not have.

Content source: `src/content/features.ts`, typed as `Feature[]`, icons referenced by a `lucide-react` name key so the array stays serializable and testable.

### 2.3 How It Works — 3 steps

Section headline: *From spreadsheet to structured catalog in an afternoon.*

1. **Sign up** — Create your workspace. Free plan, no card.
2. **Build your categories** — Sketch out the hierarchy your catalog actually needs.
3. **Add your products** — Type them in, or import the spreadsheet you already have.

Numbered `<ol>`, horizontal at ≥768px with a connector rule between steps, vertical stack at 360px. The connector is a CSS pseudo-element, decorative, `aria-hidden`. The step number must be real text inside the `<li>`, not a background image — screen readers and the a11y gate both need it.

### 2.4 Pricing — the LP-03 section

Three cards at ≥768px, stacked at 360px. Starter is marked recommended.

Per card, all rendered from the config: plan name, formatted price, `/mo` suffix, limit list, CTA. Marketing-only text ("Best for a shop just getting started") lives in `planCopy.ts` keyed by `PlanId` — it is presentation, not billing truth, so it must not be pushed into the shared config (§5.3).

Limit rendering rules:
- `maxCategories: null` renders as **"Unlimited categories"**.
- Numbers use `Intl.NumberFormat('en-US')` → `1,000`, `10,000`.
- Price `0` renders as `$0`, with `Free forever` as the period label instead of `/mo`.
- Pluralize on the value (`1 user` vs `3 users`).

**Recommended badge accessibility (docs/05 §9 — status never by color alone):** the Starter card's emphasis is a colored ring *plus* a visible text badge reading "Most popular" *plus* `aria-label="Starter — most popular plan"` on the card heading region. Removing the color must leave the meaning intact.

Below the table: *Every plan includes the full feature set. Plans differ only in how much catalog and how many teammates they hold.* — true, and it removes the "which features do I lose" objection.

### 2.5 FAQ — 7 questions

Chosen to kill the objections that would otherwise become support email, and to state the non-goals honestly rather than let a prospect discover them after signup.

1. Is the free plan really free? — Yes, indefinitely, with the free plan's limits. Limits read from config.
2. What happens when I hit a plan limit? — You can't add beyond the limit; upgrade any time and nothing is deleted.
3. Can I import my existing product spreadsheet? — Yes, CSV import with a validation step before anything commits.
4. Does this sell products or process payments? — **No.** It organizes and manages your catalog; checkout and storefront are not part of it. *(Directly discharges the storefront/checkout non-goal.)*
5. Does it connect to Shopify, WooCommerce or my other tools? — Not today. Data moves in and out by CSV. *(Discharges the integrations non-goal.)*
6. How many people can use my account? — Seat counts per plan, from config, plus the three roles.
7. Can I change or cancel my plan later? — Yes, up or down, effective on your next billing period.

**Implementation is `<details>`/`<summary>`, not a JS accordion.** Native disclosure gives keyboard, screen-reader and no-JS behavior for free, ships zero client JavaScript, and keeps the answers in the static HTML where the FAQ structured data (§6) and crawlers can see them. shadcn's Accordion is the wrong trade here — it would make the FAQ a client island for no user-visible gain.

### 2.6 Footer

Four link groups + a legal line. Required links: Terms, Privacy, Contact (mailto), Login. Plus in-page anchors to Features / Pricing / FAQ and a "Start Free" repeat. Contains a "Cookie preferences" button that reopens the consent choice (§7.3) — GDPR requires withdrawal to be as easy as consent.

---

## 3. Responsive behavior (LP-01 / LP-T01)

Tailwind defaults, tested at exactly the three specified widths.

| Section | 360 (mobile) | 768 (tablet) | 1440 (desktop) |
|---|---|---|---|
| Header | Logo + "Start Free"; nav in a sheet menu | Full nav inline | Full nav inline |
| Hero | Stacked, text then image, CTAs full-width | Stacked, centered, CTAs inline | Two-column text/screenshot or centered w/ wide screenshot |
| Features | 1 col | 2 col | 3 col |
| How It Works | Vertical `<ol>` | Horizontal 3-up | Horizontal 3-up |
| Pricing | Stacked cards, recommended first | 3 cards, may scroll x | 3 cards |
| FAQ | Full-width disclosures | Constrained to ~72ch | Constrained to ~72ch |
| Footer | Stacked groups | 2 col | 4 col |
| Consent banner | Full-width bottom sheet, buttons stacked | Bottom bar | Bottom bar, max-width container |

Hard rules: no horizontal page scroll at 360px; all tap targets ≥44×44px; body copy ≥16px; container `max-w-6xl` with `px-4 sm:px-6 lg:px-8`.

---

## 4. Component tree

```
app/(marketing)/layout.tsx                     [server]
├── <SiteHeader/>                              [server shell]
│   └── <MobileNav/>                           [CLIENT island — sheet open/close]
├── {children}
├── <SiteFooter/>                              [server]
│   └── <CookiePreferencesButton/>             [CLIENT island — reopens consent]
├── <ConsentGate/>                             [CLIENT island — banner + analytics loader]
└── <JsonLd/>                                  [server — <script type="application/ld+json">]

app/(marketing)/page.tsx                       [server]
├── <Hero/>                                    [server]
│   ├── <CtaButton href={signupHref('free')}/> (shadcn Button asChild + next/link)
│   └── <HeroScreenshot/>                      (next/image, priority)
├── <FeatureGrid features={features}/>         [server]
│   └── <FeatureCard/> ×6                      [server]
├── <HowItWorks steps={steps}/>                [server]
│   └── <StepItem/> ×3                         [server]
├── <Pricing plans={getPublicPlans()}/>        [server]
│   ├── <PlanCard plan copy/> ×3               [server]
│   │   └── <PlanLimitList limits/>            [server]
│   └── <PlanFootnote/>                        [server]
├── <Faq items={faq}/>                         [server, native <details>]
└── <FinalCta/>                                [server]
```

### 4.1 Client/server boundary

Only **three** client islands exist on this page: `MobileNav`, `CookiePreferencesButton`, `ConsentGate`. Everything else is a Server Component that renders to static HTML with zero hydration cost. This is the main lever for LP-05 — see §10.

Rule for reviewers: a PR that adds `'use client'` to anything in `components/marketing/` outside those three needs a performance justification.

### 4.2 shadcn/ui usage

Used: `Button` (with `asChild` so CTAs render as real `<a>` for crawlers and middle-click), `Card` for plan/feature cards, `Badge` for "Most popular", `Sheet` for mobile nav, `Separator`.
Deliberately not used: `Accordion` (see §2.5), `Dialog` for consent (a modal dialog for cookies is a dark-pattern-adjacent focus trap; a non-modal region is correct — §7.3).

---

## 5. How the plan config reaches the page (LP-03 / LP-T03)

### 5.1 The chain

The Go package `plan/plans.go`, owned by auth-tenancy, is the **single source of truth**. Billing enforces limits from it; marketing must display exactly the same numbers.

```
e-commerce-api/internal/plan/plans.go      ← source of truth (Go)
        │  go run ./cmd/plansgen -out ../e-commerce-web/src/config/plans.json
        ▼
e-commerce-web/src/config/plans.json       ← generated, COMMITTED, never hand-edited
        │  import (build time, tree-shaken, zero runtime cost)
        ▼
e-commerce-web/src/config/plans.ts         ← typed accessor (§9)
        │
        ▼
<Pricing/> rendered into static HTML at `next build`
```

`plans.json` is committed rather than fetched at build time. Reasons: the marketing build must not depend on the API being up or reachable; the file is reviewable in a diff, so a price change is visible in a PR; and it keeps `next build` hermetic and reproducible on a CDN host.

**Note on doc naming:** TDD §5 and test LP-T03 say `plans.ts`. That is satisfied — `plans.ts` is the module the frontend imports. It is a thin typed accessor over the generated `plans.json`, which is what carries the numbers. Nothing about the test changes.

### 5.2 Drift protection

Committing generated output invites staleness, so CI closes the loop:

1. A `plans:check` CI job regenerates `plans.json` from Go and fails if `git diff --exit-code` is dirty. Anyone who edits `plans.go` without regenerating gets a red build.
2. LP-T03 asserts the rendered DOM against values read from the same `plans.ts` — never against literals in the test file. A test containing the string `$19` is a bug in the test.
3. A build-time guard in `plans.ts` throws on an empty or malformed plan array, so a broken generator fails `next build` loudly instead of shipping an empty pricing table.

### 5.3 What does NOT go in the shared config

The shared config carries **billing truth only**: ids, display names, prices, limits, ordering. Marketing prose ("Best for a shop just getting started"), the feature bullet list, and the "Most popular" flag live in `src/content/planCopy.ts`, keyed by `PlanId`. Reason: a copy tweak must never require a change to the file that billing enforces against, and vice versa. `planCopy.ts` is typed as `Record<PlanId, PlanCopy>` so adding a plan in Go produces a TypeScript error here until copy is written for it — the failure is at compile time, not in production.

---

## 6. SEO asset plan (LP-04 / LP-T04)

| Asset | Mechanism | Notes |
|---|---|---|
| Title / description | `metadata` export in `(marketing)/layout.tsx` with `title.template`, overridden per route | Home title ~55 chars, description ~155 |
| Canonical | `metadata.alternates.canonical`, base from `metadataBase` | Prevents www/non-www duplication |
| Open Graph | `metadata.openGraph` — type `website`, title, description, url, siteName, image 1200×630 | |
| Twitter | `metadata.twitter` — `summary_large_image` | |
| OG image | `app/(marketing)/opengraph-image.tsx` using `next/og` `ImageResponse` | Generated **at build time**, not per request, so it is a static asset on the CDN. Fonts embedded locally; no remote fetch (also a CSP requirement, §7.2). |
| `sitemap.xml` | `app/sitemap.ts` returning `MetadataRoute.Sitemap` | Lists `/`, `/terms`, `/privacy`. Statically evaluated at build. `lastModified` from build timestamp. |
| `robots.txt` | `app/robots.ts` returning `MetadataRoute.Robots` | `allow: /`, **`disallow: ['/api/', '/login', '/signup', '/app/']`** — the back-office must not be crawled — plus `sitemap` URL. |
| Structured data | `<JsonLd/>` in the marketing layout | Three graphs: `Organization`; `SoftwareApplication` whose `offers` are **generated from the plan config** (same source as §5, so pricing can't drift between the visible table and the rich result); `FAQPage` generated from `faq.ts`. |
| Semantic HTML | One `<h1>` (hero) only; each section is `<section aria-labelledby>` with an `<h2>`; steps are `<ol>`; footer nav in `<nav aria-label>`; `<main>` wraps page content | Also feeds the a11y gate |
| Images | Every `next/image` has meaningful `alt`; decorative art gets `alt=""` | |
| Language | `<html lang="en">` (skeleton, owned by auth-tenancy — verify it is set) | |

`siteConfig.ts` holds name, base URL, description, contact address, and social handles, so the metadata, the JSON-LD, the sitemap, and the footer all read one object.

---

## 7. Security & privacy (threat pass)

Scoped to what a public static page actually exposes. Assets worth protecting here are: the visitor's privacy/consent state, the integrity of the served page, and the reputation of the domain.

### 7.1 No session assumptions leak into a public page

This is the highest-value invariant, because getting it wrong turns a CDN-cached page into a data leak.

- No route in `(marketing)` reads `cookies()`, `headers()`, or `searchParams`. Any of these opts the route out of static generation and, worse, invites per-visitor content into a shared cache.
- The header never renders a "logged in as…" state and never probes `/api/me`. It always shows Login + Start Free. Personalization belongs in `(app)`.
- Marketing components import nothing from the back-office auth module. A lint rule (`no-restricted-imports`) forbids `@/lib/auth*` and `@/app/(app)/**` from `components/marketing/**` and `app/(marketing)/**`.
- CTAs are plain links; the marketing bundle contains no token handling, no `fetch` to the API, and no credentialed request of any kind.
- Cache posture: marketing responses are immutable static assets with a long `Cache-Control` and **no `Vary: Cookie`**, which is safe precisely because the content is identical for every visitor.

### 7.2 Security headers

Set once for the marketing routes (`next.config.js` `headers()` if the host serves them, or the equivalent CDN/`vercel.json` rule — whichever the deploy target uses; docs/05 §7 verifies them either way).

| Header | Value | Why |
|---|---|---|
| `Content-Security-Policy` | `default-src 'self'; script-src 'self' <analytics-host>; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self' <analytics-host>; frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'; upgrade-insecure-requests` | The analytics host is the *only* third-party origin. `frame-ancestors 'none'` blocks clickjacking. `form-action 'self'` matters even with mailto-only, as a defense against injected forms. |
| `Strict-Transport-Security` | `max-age=63072000; includeSubDomains; preload` | Required by docs/05 §7. `includeSubDomains` must be agreed with the back-office/API subdomains before enabling. |
| `X-Content-Type-Options` | `nosniff` | |
| `Referrer-Policy` | `strict-origin-when-cross-origin` | Don't leak full landing URLs to the analytics vendor |
| `Permissions-Policy` | `camera=(), microphone=(), geolocation=(), interest-cohort=()` | Nothing here needs any of it |
| `X-Frame-Options` | `DENY` | Belt-and-braces alongside `frame-ancestors` for old agents |

`'unsafe-inline'` in `style-src` is a concession to Next's inlined critical CSS. It is not extended to `script-src` — that stays strict, which is the directive that actually matters for XSS. The JSON-LD `<script type="application/ld+json">` is not executable and is unaffected. If the analytics vendor demands inline script, it gets a nonce, never `'unsafe-inline'`.

**CSP and the consent gate interact:** the analytics origin stays in `script-src`/`connect-src` at all times (CSP is static, per-response, and cannot be conditioned on a client-side choice). The gate that actually prevents loading is the runtime one in §7.3 — CSP is the second line, capping the blast radius to that one known host if the loader is ever compromised.

### 7.3 Cookie consent + analytics gating (LP-07 / LP-T05)

**Mechanism.** No analytics script tag exists in the served HTML. `analytics.ts` exports `loadAnalytics()`, which injects the vendor script only when called. `ConsentGate` calls it in exactly two situations: on mount if stored consent is already `granted`, or immediately after the visitor clicks Accept. Declining, dismissing, or never answering means the function is never called and no third-party request is ever made. This is the property LP-T05 asserts — verified by watching the network, not by reading a flag.

**Storage.** A first-party cookie `cat_consent` (`SameSite=Lax`, `Secure`, ~180 days, no `httpOnly` because the client must read it). Value is a small JSON blob `{v: 1, analytics: boolean, ts: number}` — versioned so a future policy change can invalidate stale consent. Cookie rather than `localStorage`: it is the conventional, auditable place for a consent record, and it survives being read by a future server-rendered surface if one ever appears. The cookie itself is strictly necessary, so it needs no consent to set.

**Hydration safety.** The banner renders `null` on the server and on the first client paint, then reveals after reading the cookie in an effect. This avoids a hydration mismatch and, importantly, keeps the banner out of the LCP element's critical path (§10).

**UI and GDPR posture.**
- Non-modal `role="region"` `aria-label="Cookie consent"` bar pinned to the bottom. **Not** a `Dialog` — it must not trap focus or block reading the page, which would be coercive.
- **Accept** and **Decline** are equally prominent (same size, same visual weight). An oversized Accept next to a greyed-out Decline is not free consent under GDPR and is a compliance finding, not a design opinion.
- One sentence of plain-language explanation + link to `/privacy`.
- Keyboard reachable, `Esc` does *not* silently accept, and the choice persists so it is asked once.
- Footer "Cookie preferences" reopens the banner so consent can be withdrawn as easily as given.

**Residual risk accepted:** a visitor who clears cookies is asked again. That is correct behavior, not a defect.

### 7.4 Other surfaces

- **Supply chain.** The marketing bundle has a deliberately tiny dependency set (`next`, `react`, `tailwind`, a few Radix primitives via shadcn, `lucide-react`). Every additional third-party script on a marketing page is an XSS vector on the domain that also serves the back-office. New client dependencies here get reviewed.
- **Link hygiene.** Any external link gets `rel="noopener noreferrer"`.
- **No user input is accepted anywhere on this page** once §8 is adopted — which removes injection, spam, and abuse from the threat model entirely rather than mitigating them.
- **Cookie-domain hygiene.** The consent cookie must be scoped to the marketing host and must not be set on a parent domain shared with the API, so it can never be sent alongside authenticated API requests.

---

## 8. LP-06 recommendation — contact form vs mailto

### Recommendation: **`mailto:` link, not a form.**

Rendered as a real "Contact us" button in the footer and inside the FAQ answer about support, pointing at `mailto:hello@<domain>` with a `?subject=` prefill.

**Reasoning:**

1. **A form needs a backend this feature does not have.** The page is statically exported with no server runtime. A form therefore means a third-party endpoint (Formspree/Basin) or a new serverless function — either one breaks the "no backend" premise, and the third-party option punches a hole in the CSP `connect-src`, adds a GDPR data processor to the privacy policy, and puts submitted personal data in a vendor we haven't reviewed.
2. **A public unauthenticated form is the single largest abuse surface on an otherwise inert page.** It brings spam bots, email-header injection, and a free outbound-mail amplifier for anyone who wants one. Defending it properly means CAPTCHA (another third-party script, another consent question, another a11y burden), rate limiting (needs server state), and validation — a large amount of machinery to protect a "Should" requirement.
3. **LP-06 explicitly permits either.** The requirement is "Contact form **or** mailto link", and it is a *Should*, not a Must. Spending the security and performance budget here would be poorly allocated.
4. **It costs zero bytes and zero latency,** which directly protects the LP-05 budget, and it works with JavaScript disabled.

**Trade-off accepted:** a `mailto:` converts worse than an inline form and exposes an address to scrapers. Mitigations: the address is a role account (`hello@`) behind spam filtering, never a personal one, and it is a single address that can be rotated if it gets scraped.

**Revisit when** the marketing site gains a real backend, or when sales asks for lead capture with attribution — at which point the right answer is a proper lead form posting to our own API with server-side validation and rate limiting, not a third-party widget.

---

## 9. Shared types / contract

This is the contract the billing feature must satisfy. It is the frontend-facing shape of `plan/plans.go`.

```ts
// src/config/plans.ts — the ONLY module allowed to import plans.json

export type PlanId = 'free' | 'starter' | 'pro';

/** null means unlimited. JSON cannot express Infinity, so null is the sentinel. */
export interface PlanLimits {
  maxProducts: number | null;
  maxCategories: number | null;
  maxUsers: number | null;
}

export interface Plan {
  id: PlanId;
  name: string;              // display name, e.g. "Starter"
  priceMonthlyCents: number; // integer minor units. 0 for Free. NEVER a float.
  currency: 'USD';           // single-currency by PRD non-goal; typed as a literal so
                             // adding a currency is a compile error, not a silent bug
  limits: PlanLimits;
  order: number;             // display order, ascending
  isDefault: boolean;        // exactly one plan is true (the free tier)
}

export interface PlansConfig {
  version: string;      // semver of the config shape
  generatedAt: string;  // ISO-8601, from the generator
  plans: Plan[];
}

export function getPublicPlans(): Plan[];        // sorted by `order`
export function getPlan(id: PlanId): Plan;
export function formatPrice(p: Plan): string;    // "$0" | "$19"
export function formatLimit(v: number | null, noun: string): string; // "Unlimited categories" | "1,000 products"
```

Current expected content, for reference only — **the landing page hardcodes none of it** (LP-03):

| id | name | priceMonthlyCents | maxProducts | maxCategories | maxUsers |
|---|---|---|---|---|---|
| `free` | Free | 0 | 50 | 10 | 1 |
| `starter` | Starter | 1900 | 1000 | `null` | 3 |
| `pro` | Pro | 4900 | 10000 | `null` | 10 |

### Contract rules for the billing/auth-tenancy owner

1. **Money is integer minor units.** `priceMonthlyCents`, never a decimal string or float, so Go and TS agree exactly.
2. **`null` is the unlimited sentinel** in JSON. In Go this is a `*int` (nil = unlimited); the generator must emit `null`, not `0` and not `-1`. `0` would render as "0 categories".
3. **`id` is a stable slug** and is a public API — it appears in `/signup?plan=<id>` URLs that will end up in ads and bookmarks. Renaming an id is a breaking change requiring a redirect.
4. **Adding a plan** requires adding a `PlanId` union member, which breaks `planCopy.ts`'s `Record<PlanId, PlanCopy>` at compile time until marketing copy exists. This is intentional — a plan can never ship to the pricing page without copy.
5. **Marketing copy is not part of this contract** (§5.3).
6. **A price change is a marketing rebuild.** Because the page is static, changing `plans.go` requires re-running the generator *and* redeploying the marketing site. Whoever owns the release checklist must know this; a stale CDN page showing an old price is a legal exposure, not just a bug.

---

## 10. Performance budget (LP-05 / LP-T06)

Targets: **LCP < 2.0s**, Lighthouse Performance ≥ 90 and SEO ≥ 90, full page load < 2s, measured in nightly CI on a throttled mobile profile (the pessimistic case — the 1440px desktop run will always be easier).

### Budget allocation

| Resource | Budget | How it's held |
|---|---|---|
| HTML (`/`, compressed) | ≤ 25 KB | Static, CDN-cached, single document |
| CSS | ≤ 20 KB | Tailwind JIT purged to what this page uses; no icon-font or UI-kit CSS |
| **JS (client, compressed)** | **≤ 60 KB** | Framework baseline + only the three islands in §4.1. Every other component is a Server Component contributing 0 bytes. |
| Hero image | ≤ 120 KB | See below |
| Fonts | ≤ 40 KB | Max 2 weights, `next/font` self-hosted, subset to latin, `display: swap` |
| Third-party before consent | **0 bytes** | §7.3 — this is the cheapest performance win on the page and it's mandated anyway |
| Total transferred, first view | ≤ 300 KB | |

### The hero screenshot is the LCP element — treat it as such

It is the single biggest risk to the budget, so it gets explicit handling:

- `next/image` with `priority` (emits the preload hint) and **without** lazy loading. This is the one image on the page that must never be lazy.
- Explicit `width`/`height` (or `sizes` + `fill` in a fixed-aspect container) so it reserves layout space — CLS ≈ 0.
- Served as AVIF with WebP fallback via Next's image config; source is a real PNG screenshot committed to the repo (not fetched remotely, which CSP forbids anyway).
- `sizes="(max-width: 768px) 100vw, 720px"` so a 360px phone downloads a phone-sized file, not the desktop one.
- **Cap the rendered width at ~1200px.** A full-bleed 2560px screenshot is unreadable at any size *and* blows the budget.
- If the throttled measurement still misses 2.0s, the fallback is to make the LCP element the headline text instead: a small inline-SVG or blurred `placeholder="blur"` frame paints first, with the screenshot below the fold boundary. Text LCP is far cheaper. Decide with the Lighthouse number, not by intuition.

### Per-section cost

| Section | Client JS | Images | Risk |
|---|---|---|---|
| Header | Sheet primitive only (mobile nav) | logo (inline SVG) | low |
| Hero | none | 1, LCP-critical | **highest — see above** |
| Features | none | none (inline SVG icons, tree-shaken from lucide; **no icon font**) | low |
| How It Works | none | none (CSS + numerals) | low |
| Pricing | none — pure static HTML from build-time data | none | low |
| FAQ | none — native `<details>` | none | low |
| Footer | tiny (preferences button) | none | low |
| Consent banner | small; renders after paint | none | medium — must not block or shift the hero |

### Guardrails

- **CI budget assertion.** Lighthouse CI runs nightly (per LP-T06) and asserts Performance ≥ 90, SEO ≥ 90, Accessibility ≥ 95, LCP < 2000ms. A bundle-size check fails the build if client JS exceeds the 60 KB budget, so a stray `'use client'` is caught in the PR rather than in the nightly.
- **No analytics in the Lighthouse run** — consent is not granted in a fresh profile, so the measured page is the real un-consented page. Correct, and it means the score can't be gamed by an artificially clean run.
- **No animation library.** Any motion is CSS transitions honoring `prefers-reduced-motion`.
- **Accessibility is a hard gate, not a score:** axe-core runs in CI (docs/05 §9) with zero critical/serious violations to ship, contrast ≥ 4.5:1 verified on every text/background pair including the ghost CTA and the muted footer text, and no status conveyed by color alone (§2.4).

---

## 11. Test hooks for docs/05 §5

| Test | What the design provides |
|---|---|
| LP-T01 | Section-by-breakpoint table in §3; no horizontal scroll at 360px is an explicit assertion |
| LP-T02 | Single `signupHref()` helper (§1) and the full CTA table — the test enumerates that table |
| LP-T03 | Test reads `getPublicPlans()` and asserts against the DOM; literals in the test are forbidden (§5.2) |
| LP-T04 | `metadata` export, `app/sitemap.ts`, `app/robots.ts`, build-time OG image (§6) |
| LP-T05 | Network-level assertion that the analytics host is never contacted pre-consent, plus cookie persistence across reload (§7.3) |
| LP-T06 | Budget table and CI assertions (§10) |

---

## 12. Open items for the orchestrator

1. **Hero screenshot asset** — needs a real back-office screenshot, which does not exist until the catalog UI ships. Interim: a high-fidelity mock at the correct aspect ratio so layout and budget are validated now, swapped before launch. Flag this as a cross-feature dependency, not a marketing task.
2. **Analytics vendor not chosen.** The design is vendor-agnostic (one host, one `loadAnalytics()` call site). A cookieless, EU-hosted option would shrink the consent burden considerably but does not remove the LP-07 requirement.
3. **Domain and `hello@` mailbox** must exist before launch for §8 and for `metadataBase`.
4. **HSTS `includeSubDomains`** must be coordinated with whoever owns the API and back-office subdomains before it is enabled — enabling it unilaterally can break a sibling service over HTTP.
5. **Terms and Privacy content** is legal copy, not engineering output. The routes and layout are designed here; the text is an external dependency, and Privacy specifically must document the analytics cookie described in §7.3.
