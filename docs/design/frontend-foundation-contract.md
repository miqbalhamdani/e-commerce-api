# Frontend Foundation Contract

**Status:** authoritative for `e-commerce-web/`. Wave-1 auth + tenancy + app shell are built, green, and frozen.

**Start with the cheat sheets.** `CHEATSHEET-api-conventions.md` +
`CHEATSHEET-frontend.md` carry everything a feature agent needs to begin, in ~200
lines instead of 1044. Come here for a signature they omit, the full token tables,
or the reasoning behind a rule.

This document is the interface between the foundation and every feature built on
top of it (products, categories, media, import/export). **You should be able to
build a complete screen from this document without reading foundation source.**

If something here disagrees with the code, the code is a bug — file it, do not
work around it. If something you need is *absent* here, it is not yet a shared
concern: build it locally in your feature, and only promote it to the foundation
once a second feature needs it.

Related, and authoritative for API semantics:
`docs/design/auth-tenancy-contract.md` (error envelope, status codes, pagination,
payload shapes) and `docs/design/auth-tenancy-design.md` (UX intent).

**Non-negotiables, stated once:**

- Auth is httpOnly cookies. **There is no token store and never will be.** Never
  read, write, or persist a JWT from JS.
- Never hardcode a plan limit or price. `lib/plans.ts` only.
- Never write a raw hex/rgb colour in a component. Semantic tokens only.
- WCAG 2.1 AA is a build gate, not a review note. Every screen ships with an axe
  assertion.

---

## 0. Layout of the project

```
app/
  (marketing)/         public: /, /pricing            — no session required
  (auth)/              /login /signup /forgot-password /reset-password
                       /verify-email /check-email /accept-invite
  (app)/               authenticated: session gate + AppShell + sidebar
  layout.tsx           ONLY the global provider: Theme. Query > UpgradeModal >
                       Confirm > Toaster are mounted per route group by
                       <AppProviders> in (app)/ and (auth)/, so the public
                       (marketing) routes do not ship them.
  globals.css          DESIGN TOKENS live here
components/
  ui/                  shadcn primitives (Radix). Extend; do not fork.
                       NOTE: `Field` AND `FormAlert` both live in ui/field.tsx.
  feedback/            skeletons, empty/error states, toasts' consumers,
                       confirm dialog, upgrade modal, inline field errors +
                       error summary, status badge
  shell/               app shell, sidebar, breadcrumbs, org switcher, user menu
  providers/           theme, react-query, session, app-providers
  auth/                wave-1 auth screens (reference implementations)
hooks/                 use-api, use-form-api-errors, use-cooldown, use-debounce
lib/                   api, errors, plans, plan-limit, toast, nav, session,
                       validation, utils, plans.json
types/api.ts           shared API payload types
tests/                 vitest + jsdom + MSW + jest-axe
middleware.ts          UX-only cookie-presence routing. NOT authorization.
```

Path alias: `@/*` → project root. Always import `@/lib/api`, never `../../lib/api`.

### Commands

| Command | What it does | Current state |
|---|---|---|
| `npm run typecheck` | `tsc --noEmit` | 0 errors, ~2s cold |
| `npm run test` | `vitest run` | 144 tests, 14 files, green |
| `npm run build` | `next build` | green |
| `npm run plans:check` | asserts `lib/plans.json` is byte-identical to the API's | green |
| `npm run dev` | Next dev server | needs `NEXT_PUBLIC_API_URL` |

`.env` needs exactly one variable: `NEXT_PUBLIC_API_URL` = the Go API base URL
**without** `/v1` (the client appends it). The API's own `.env` defaults to
`ADDR=:8080`, so `http://localhost:8080` is the normal value — but check what the
API is actually bound to before assuming, because 8080 is a commonly squatted
port and the client's built-in fallback is exactly that. A wrong base URL shows
up as HTML parse failures or bare 404s from an unrelated server, not as a clean
auth error.

Cookie names differ between environments: production uses the `__Host-` prefix
(`__Host-at`, `__Host-rt`, `__Host-csrf`); local dev with `INSECURE_COOKIES=true`
cannot, and emits `at` / `rt` / `csrf`. `getCsrfToken()` and `middleware.ts`
already accept both — do not add a third naming assumption anywhere.

---

## 1. Design tokens

Tokens are CSS custom properties in `app/globals.css`, surfaced as Tailwind
utilities in `tailwind.config.ts`. **You consume them as Tailwind class names
only** — `bg-card`, `text-muted-foreground`, `border-border`, `shadow-e2`,
`rounded-md`, `duration-fast`. You never reference `var(--…)` in a component and
you never write a colour literal.

Light and dark are authored as two separate palettes, not an inversion. Dark mode
is a `.dark` class on `<html>` driven by `next-themes`; because every colour is a
token, **no component ever branches on theme.** If you find yourself writing
`dark:` on a colour, you are missing a token — use the semantic one instead.

### 1.1 Colour — semantic roles

Each row is a background/foreground pair that is guaranteed AA. Use the pair;
never mix a background from one row with a foreground from another.

| Token pair | Role |
|---|---|
| `background` / `foreground` | page canvas and body text |
| `card` / `card-foreground` | raised content surface: panels, tables, forms |
| `popover` / `popover-foreground` | floating surfaces: menus, selects, tooltips |
| `muted` / `muted-foreground` | de-emphasised fills; `muted-foreground` is *the* secondary text colour |
| `accent` / `accent-foreground` | subtle tinted hover surface |
| `secondary` / `secondary-foreground` | low-emphasis buttons and chips |
| `primary` / `primary-foreground` | brand: primary buttons, active nav, links |
| `destructive` / `destructive-foreground` | errors and destructive actions |
| `success` / `success-foreground` | confirmed / healthy |
| `warning` / `warning-foreground` | degraded, near-limit, past-due |
| `info` / `info-foreground` | neutral notice |
| `sidebar`, `sidebar-foreground`, `sidebar-accent`, `sidebar-border` | app-shell chrome only |
| `border`, `input`, `ring` | hairlines, control outlines, focus ring |

Measured contrast, light theme: `foreground` on `background` 16.6:1;
`muted-foreground` on white 8.1:1; `primary` 6.3:1; `destructive` 6.4:1;
`success` 5.6:1; `warning` 6.1:1 — all against their `-foreground` partner.
`input` (the control outline) is 3.47:1 on card, clearing 1.4.11's 3:1 for
non-text. Dark theme is independently measured (`muted-foreground` 9.4:1,
`input` 3.79:1 on card).

**`tests/design/tokens.test.ts` parses `globals.css` and asserts every one of
these ratios.** A token edit that breaks contrast fails the suite rather than
silently shipping to four features. If you need a new colour, add the token *and*
a row to that test.

Status colours are never load-bearing on their own — see §7.

### 1.2 Type scale

`fontFamily`: `font-sans` = Inter (`--font-sans`), `font-mono` = JetBrains Mono.
Loaded via `next/font/google` in the root layout; do not add font links.

This is a **dense back-office scale**. Note that `base` is **14px, not 16px**,
and that `md` is the 16px step. Body copy is `text-base`.

| Class | Size | Line height | Use |
|---|---|---|---|
| `text-2xs` | 11px | 16px | uppercase eyebrow labels, dense metadata |
| `text-xs` | 12px | 18px | badges, table meta, captions |
| `text-sm` | 13px | 20px | hints, secondary lines, small buttons |
| `text-base` | **14px** | 24px | **default body, labels, inputs, buttons** |
| `text-md` | 16px | 24px | large buttons, card/section titles (`h3`) |
| `text-lg` | 18px | 25.6px | sub-section heading |
| `text-xl` | 20px | 28px | dialog titles |
| `text-2xl` | 24px | 32px | **page `<h1>`** (what `PageHeader` renders) |
| `text-3xl` | 30px | 36px | marketing only |

Hierarchy comes from size + weight, not family or colour. `h1`–`h4` get
`font-semibold tracking-tight` and `text-wrap: balance` globally; `p`/`li` get
`text-wrap: pretty`. Numerals in `th`, `td`, `output`, `time` are tabular by
default; add `.tabular` (mono + tabular-nums) anywhere else that numbers must
align in a column or update in place without reflow.

The `html` root stays at 16px so browser text-size preferences keep working —
never set a root font size.

### 1.3 Spacing, sizing, radii, elevation, motion

- **Spacing:** stock Tailwind 4px scale. In practice: `gap-1.5`/`gap-2` inside a
  control, `space-y-4` between form fields, `gap-4` between cards, `space-y-6`
  between page sections, `mb-6` under the page header. Page padding is
  `px-4 py-6 md:px-6 md:py-8`, applied by the shell — **do not re-pad your page.**
- **Content width:** the shell caps `<main>` at `max-w-[1200px]` centred. Forms
  cap themselves at `max-w-2xl`.
- **Control heights:** `h-8` small, `h-9` default, `h-11` large. Interactive rows
  are `min-h-11` on touch and `md:min-h-9` on pointer — never below a 44px touch
  target on mobile.
- **Radii:** `--radius: 0.5rem`. `rounded-sm` 4px (chips) · `rounded-md` 6px
  (buttons, inputs, small panels) · `rounded-lg` 8px (cards, tables, dialogs) ·
  `rounded-full` (badges, avatars, progress).
- **Elevation:** four levels, `shadow-e1` raised (buttons, cards),
  `shadow-e2` overlay (dropdowns, popovers, sheet), `shadow-e3` modal. Flat is
  level 0 — the default. Never invent a shadow.
- **Z-index:** `z-sticky` 20 (header) · `z-drawer` 40 (sidebar) · `z-modal` 50 ·
  `z-toast` 60. Never a numeric `z-[…]`.
- **Motion:** `duration-fast` 120ms (hover/colour) and `duration-slow` 240ms
  (layout, progress) are the two named steps; a bare `transition-*` utility
  defaults to 160ms. Those three are the whole vocabulary — no arbitrary
  `duration-[…]`. Animate colour, opacity, and
  transform only. `prefers-reduced-motion: reduce` is honoured globally in
  `globals.css` — you get it for free, but do not build a UI whose meaning
  depends on animation.
- **Breakpoints:** `xs` 375 · `md` 768 · `lg` 1024 (sidebar appears here) ·
  `2xl` 1440 container cap.
- **Focus:** one treatment product-wide — `:focus-visible` → `ring-2 ring-ring
  ring-offset-2`. Applied globally. **Never remove or override it**; on a tinted
  surface, only change the offset colour (`focus-visible:ring-offset-sidebar`).

---

## 2. API client — `lib/api.ts`

One HTTP client. Every request in the app goes through it, directly or via the
hooks in §3. It owns the `/v1` prefix, `credentials: "include"`, the CSRF header,
the 401→refresh→retry dance, and envelope parsing.

### 2.1 Exports

```ts
type ApiInit = {
  method?: HttpMethod;                  // default "GET"
  body?: unknown;                       // JSON-serialised; sets Content-Type
  query?: Record<string, unknown>;      // undefined/null/"" dropped; arrays repeat the key
  signal?: AbortSignal;
  headers?: Record<string, string>;
  cookieHeader?: string;                // SERVER components only, see §2.6
  noRefresh?: boolean;                  // opt out of refresh-on-401
};

api<T>(path, init?): Promise<T>         // the core entry point

apiGet   <T>(path, init?)               // convenience verbs — prefer these
apiPost  <T>(path, body?, init?)
apiPatch <T>(path, body?, init?)
apiPut   <T>(path, body?, init?)
apiDelete<T>(path, init?)

apiBaseUrl(): string                    // NEXT_PUBLIC_API_URL + "/v1"
buildUrl(path, query?): string
readCookie(name, jar?): string | null
getCsrfToken(jar?): string | null
refreshSession(): Promise<boolean>      // single-flight; never throws
setSessionExpiredHandler(fn | null)     // owned by SessionProvider — do not call
__resetApiClientState()                 // TEST SEAM ONLY

CSRF_COOKIE = "__Host-csrf"
CSRF_HEADER = "X-CSRF-Token"
```

`path` is relative to `/v1` and starts with `/` — `apiGet("/products")` hits
`{base}/v1/products`.

### 2.2 What it does for you

- **CSRF.** Every non-GET reads the double-submit cookie (`__Host-csrf`, falling
  back to `csrf` for local dev with insecure cookies) and echoes it in
  `X-CSRF-Token`. If a mutation is about to fire with no CSRF cookie present, the
  client mints one via a pre-flight refresh instead of burning a guaranteed 403
  and an IP rate-limit slot. `/auth/signup|login|verify-email|forgot-password|
  reset-password` are exempt (they predate a session). **You never touch CSRF.**
- **Session refresh.** A 401 triggers **one** `POST /auth/refresh`, shared
  single-flight across all concurrent 401s, then **exactly one** retry. A second
  401 propagates — there is no loop. If refresh fails, the session-expired
  handler fires (§2.5) and the original error is rethrown.
- **402.** Always routed to the shared upgrade modal *and* rethrown. See §4.
- **Empty bodies.** 204 and `Content-Length: 0` resolve as `undefined`.
- **`cache: "no-store"`** on every request.

### 2.3 What it throws

Always an `ApiError` (from `lib/errors.ts`), never a bare `Response` — except
`AbortError`, which is rethrown untouched so react-query can ignore it.

```ts
class ApiError extends Error {
  status: number;        // 0 for a network failure
  code: ApiErrorCode;
  details?: unknown;     // ARRAY for VALIDATION_ERROR, OBJECT for 402/some 409s
  retryAfter?: number;   // seconds, 429 only
  requestId?: string;
}

class PlanLimitError extends ApiError {   // always thrown for 402
  resource: "products" | "categories" | "users";
  used: number;
  limit: number | null;   // null = unlimited
  plan: PlanCode;
  get planLimitDetails(): PlanLimitDetails;
}

type ApiErrorCode =
  | "VALIDATION_ERROR"   // 400  <- NOT 422
  | "UNAUTHENTICATED"    // 401
  | "PLAN_LIMIT_REACHED" // 402
  | "FORBIDDEN"          // 403
  | "NOT_FOUND"          // 404  <- also every cross-tenant miss
  | "CONFLICT"           // 409
  | "RATE_LIMITED"       // 429
  | "INTERNAL"           // 500
  | "UNAVAILABLE"        // 503
  | "NETWORK";           // status 0, request never reached the API
```

`code` is taken from the envelope when present, else derived from the status.
`message` is the envelope's message, else a safe human default.

### 2.4 Reading `details` — use the helpers, never index it

`details` is **an array of `{field, issue}`** for `VALIDATION_ERROR` and for
uniqueness/FK-derived 409s, but **a free-form object** for 402 and for business
409s (e.g. `{product_count, options}`). Never assume which.

```ts
isApiError(e): e is ApiError
isPlanLimitError(e): e is PlanLimitError
hasCode(e, ...codes): boolean

fieldIssues(e): FieldIssue[]                  // [] when details is not an array
issueFor(e, "email"): string | undefined      // first issue for one field
detailsObject<T>(e): T | undefined            // undefined when details is an array
planLimitDetails(e): PlanLimitDetails | undefined

issueMessage(issue, fallback?): string        // known `issue` strings -> human copy
errorMessage(e): string                       // a sentence for any thrown value
```

`issueMessage` already covers the contract's known issue strings (`required`,
`too_short`, `invalid_email`, `already_exists`, `too_common`, `invalid_or_expired`,
`csrf_invalid`, `org_read_only`, `email_not_verified`, `last_admin`,
`must_be_positive_integer`, …). Add to the map in `lib/errors.ts` when the API
introduces a new one; **do not** write per-form copy for a generic issue.

### 2.5 Session expiry

Wired once by `<SessionProvider>`: when a refresh genuinely fails, it shows an
**info** toast ("Session expired" — the user did nothing wrong) and
`router.replace("/login?next=<current path>")`. A latch collapses a burst of
simultaneous failures into a single redirect and a single toast. **Features do
nothing.** The `?next=` round-trip is guarded by
`safeNext()` in `components/auth/login-form.tsx`, which rejects anything that is
not a same-origin absolute path — no open redirect.

### 2.6 Server components

`lib/session.ts` is `server-only`:

```ts
getSession(): Promise<Session | null>            // null on 401/403; never throws for a guest
requireSession(returnTo?): Promise<Session>      // else redirect(`/login?next=…`)
```

They forward the incoming `Cookie` header to `GET /v1/auth/me`. **This is the real
auth check.** `middleware.ts` is a cookie-*presence* check for UX routing only and
must never be treated as authorization.

To call the API from your own server component, pass `cookieHeader` explicitly:
`api<T>(path, { cookieHeader })`. Requests with `cookieHeader` set never attempt a
refresh (a server component cannot write cookies).

---

## 3. Data hooks — `hooks/use-api.ts`

Use these rather than calling `api()` in a component. They pre-wire the shared
error handling so your component handles only what is genuinely its business:
**400 and 409 on the form. Nothing else.**

```ts
useApiQuery<T>(
  key: readonly unknown[],
  path: string,
  options?: { query?: Record<string, unknown> } & UseQueryOptions<T, ApiError>,
): UseQueryResult<T, ApiError>
```

Passes react-query's `signal` through, so navigating away aborts in flight.

```ts
useApiMutation<TIn, TOut>(
  path: string,
  method: HttpMethod = "POST",
  options?: {
    invalidate?: readonly unknown[][];   // query keys to invalidate on success
    successMessage?: string;             // success toast
    toastErrors?: boolean;               // default true
    init?: Omit<ApiInit, "method" | "body">;
    pathFor?: (input: TIn) => string;    // dynamic paths: /products/:id
    onSuccess?, onError?, ...            // standard react-query options
  },
): UseMutationResult<TOut, ApiError, TIn> & {
  cooldown: { remaining: number; active: boolean };   // ticking 429 Retry-After
}
```

Two extras beyond stock react-query:

- **`cooldown`** — populated automatically from `Retry-After` on a 429 and
  cleared on the next success. Disable your submit control with it rather than
  letting the user hammer a rate-limited endpoint:
  `<Button loading={m.isPending} disabled={m.cooldown.active}>
   {m.cooldown.active ? \`Try again in ${m.cooldown.remaining}s\` : "Save"}</Button>`
- **A Retry that works** — network/500/503 toasts carry a Retry action wired to
  re-run the *same* mutation with the *same* input. You do not pass anything.

**Error routing, automatic:**

| | Handled by | You do |
|---|---|---|
| 400 `VALIDATION_ERROR` | nobody | map `fieldIssues(error)` onto the form |
| 409 `CONFLICT` | nobody | inline on the form (array details) or a targeted dialog (object details) |
| 402 `PLAN_LIMIT_REACHED` | shared upgrade modal | nothing (optionally explain why the flow stopped) |
| 401 | api client: refresh, then redirect + toast | nothing |
| 403 | toast, incl. `org_read_only` / `email_not_verified` / `required_roles` copy | nothing |
| 404 | toast ("It may have been deleted.") | nothing |
| 429 | warning toast + a ticking `cooldown` on the result | disable the submit while `cooldown.active` |
| 5xx / network | error toast with a **working Retry** action | nothing; input is never reset |

400 and 409 are **never** toasted. That is deliberate: they are field-level and
belong where the user is typing.

Query-key convention: `["products", { page, limit, q }]` — resource name first,
then a single params object. Invalidate with the prefix `["products"]`.

### 3.1 Form errors — `hooks/use-form-api-errors.ts`

```ts
const applyApiErrors = useApiFormErrors<Values>(form.setError, {
  email: { already_exists: "That email already has an account." },  // per-field copy override
});

catch (e) { if (applyApiErrors(e)) return; /* … */ }
```

Maps `details: [{field, issue}]` onto react-hook-form fields, focuses the first,
and falls back to `root` for a 400/409 with no field issues. Returns `true` when
it consumed the error.

### 3.2 Other hooks

- `useCooldown()` → `{ remaining, active, start(seconds), clear() }`. Ticking
  visible cooldown for 429 `Retry-After` and resend buttons. Pair with
  `formatCooldown(seconds)`.
- `useDebounce(value, delay = 300)` — search inputs.

---

## 4. The 402 upgrade modal

**Never build your own plan-limit UI.** There is exactly one 402 surface,
mounted once in the root layout, and it is wired to a bus that any request can
ring.

**Reactive (the common case): do nothing.** `api()` already calls
`handlePlanLimit(err)` on every 402 before rethrowing, so the modal opens
wherever the call came from. The error still propagates so your flow can abort.

**Proactive:** when you know an action is blocked *before* firing it (e.g. the
"New product" button on a maxed-out plan), open the modal yourself:

```ts
import { useUpgradeModal } from "@/components/feedback/upgrade-modal";

const upgrade = useUpgradeModal();   // { open(details), close() }
upgrade.open({ resource: "products", used, limit, plan });
```

```ts
type PlanLimitDetails = {
  resource: "products" | "categories" | "users";
  used: number;
  limit: number | null;   // null = unlimited
  plan: PlanCode;
};
```

The modal renders what was used, what the plan allows, what the next plan raises
it to and costs, and one way forward. Radix supplies the focus trap and ESC.

Low-level bus, if you catch a 402 outside the hooks:
`handlePlanLimit(error): boolean` from `lib/plan-limit.ts` — returns `true` when
the modal took ownership. `setPlanLimitHandler` is owned by the provider; do not
call it.

### 4.1 Plan limits — `lib/plans.ts`

`lib/plans.json` is a byte-identical mirror of the API's `plan/plans.json`, and
`npm run plans:check` fails the build on drift. It is the **single source of
truth**. Never hardcode a number or a price.

```ts
PLANS: readonly Plan[]                     // display order, cheapest first
PLANS_VERSION: number
allPlans(): readonly Plan[]
planFor(code): Plan                        // unknown/canceled -> Free
planLimit(plan | code, resource): number | null
isUnlimited(limit): boolean
nextPlanFor(from, resource): Plan | null   // cheapest plan that raises the ceiling
usageRatio(used, limit): number            // 0..1; unlimited reports 0
RESOURCE_LABELS                            // { products: {one,many}, … }

type Plan = {
  id: PlanCode;                // also the public URL slug: /pricing/<id>
  label: string;
  priceMonthlyCents: number;   // INTEGER cents
  maxProducts: number | null;  // null = unlimited
  maxCategories: number | null;
  maxUsers: number | null;
};
```

Render money with `formatMoneyCents(cents)` from `lib/utils.ts` — never divide by
100 yourself.

---

## 5. Toasts — `lib/toast.ts`

Import `notify`. **Never import `toast` from `sonner` directly**, or copy and
durations drift.

```ts
notify.success(message, description?)   // 2.5s — a mutation landed
notify.info(message, description?)      // 4s   — neutral
notify.warning(message, description?)   // 5s   — degraded, not failed
notify.error(message, description?)     // 6s
notify.retryable(message, onRetry, description?)   // error + a Retry action
notify.dismiss(id?)

toastApiError(e, { onRetry? }): boolean  // returns false => YOU must handle it inline
notifySessionExpired()
```

Rules:

- Toasts never steal focus and are announced through sonner's `aria-live` region.
- **Anything the user must act on is a dialog, not a toast.** A toast is
  dismissable notice; it may carry at most one optional recovery action.
- Message is a short sentence, sentence case, no trailing period on the title;
  the description carries the detail and does end in a period.
- Success toasts are for mutations only. Do not toast a successful read.
- `useApiMutation({ successMessage })` is the normal way to toast a success.

`<Toaster>` is mounted once, bottom-right, `richColors` + `closeButton`. Do not
mount another.

---

## 6. Loading, empty, and error states

Three distinct states. Never conflate them: a spinner over an empty list, or an
empty state while loading, both count as bugs.

### 6.1 Skeletons — `components/feedback/skeletons.tsx`

**Skeletons, not spinners**, for anything with more than one element. A skeleton
mirrors the real layout so nothing jumps when data arrives. Every skeleton is
wrapped in `role="status" aria-live="polite" aria-busy="true"` with one `sr-only`
label, so a screen reader hears "Loading results" once instead of a wall of empty
boxes.

```tsx
<PageSkeleton      label?="Loading page" />               // route-level Suspense fallback
<TableSkeleton     rows?=8 columns?=5 label?=… />         // list pages — pass the page `limit`
<FormSkeleton      fields?=5 label?=… />                  // detail / edit
<CardGridSkeleton  items?=6 label?=… />
```

`<Skeleton>` from `components/ui/skeleton` is the primitive for a one-off shape.
A spinner is only ever *inside* a button — use `<Button loading>`.

### 6.2 Empty and error

```tsx
<EmptyState icon={Package} title="No products yet"
            description="…" action={<Button>New product</Button>} />

<ErrorState title?="We couldn't load this" error={query.error} onRetry={query.refetch} />
```

`ErrorState` is `role="alert"` and **must** be given an `onRetry` when recovery is
possible — never a dead end. Distinguish "no data at all" (empty state, with the
create action) from "no results for this filter" (empty state, with a clear-filters
action). They are different copy.

The canonical list-page shape:

```tsx
if (query.isPending) return <TableSkeleton rows={limit} columns={5} />;
if (query.error)     return <ErrorState error={query.error} onRetry={query.refetch} />;
if (!query.data.data.length) return <EmptyState … />;
return <ProductTable rows={query.data.data} meta={query.data.meta} />;
```

---

## 7. Accessibility contract

A hard gate. `WCAG 2.1 AA`, axe in the suite, no exceptions granted per-feature.

What the foundation already guarantees, so you do not re-solve it:

- **Focus** — one global `:focus-visible` ring. Never removed.
- **Skip link** — first tabbable element on every authenticated page; `<main>` is
  `id="main-content" tabIndex={-1}`.
- **Landmarks** — `<aside aria-label="Sidebar">`, `<nav aria-label="Main">`,
  `<header>`, `<main>`. Your page adds none of these; it adds its own `<h1>`.
- **Reduced motion** — honoured globally.
- **Zoom** — viewport allows up to 5×; never disable it.
- **Dialogs** — every dialog is Radix (`Dialog`, `AlertDialog`, `Sheet`), which
  supplies the focus trap, ESC, restore-focus, and `aria-modal`. **Do not
  hand-roll a modal.** Always give it a `DialogTitle` (visually hidden if the
  design has no visible title).

What you are responsible for:

- **One `<h1>` per page**, from `<PageHeader>`. Headings descend without skipping.
- **Every input inside `<Field>`** (§8.2) — that is what gives you the bound
  label, `aria-invalid`, `aria-describedby`, and the `role="alert"` error.
- **Status is never colour alone** (1.4.1). Use
  `<StatusBadge tone="success|warning|destructive|muted|info">Active</StatusBadge>`
  — it renders icon + word + colour. Active nav items carry a shape cue as well
  as a colour change. If you add a coloured signal, add a word or an icon.
- **A keyboard path for every action.** No hover-only or right-click-only
  affordance. Row actions live in a real `DropdownMenu`, not a hover overlay.
- **Icon-only controls need `aria-label`**; decorative icons need
  `aria-hidden="true"`. (`[&_svg]` styling in `Button` assumes this.)
- **Radix controls that render a `<button role="…">` need an explicit
  `aria-label`/`aria-labelledby`** — `Select` and `Checkbox` both do, and a
  `<label htmlFor>` cannot name either. RTL's `getByRole(name:)` resolves the
  visible label regardless, so only axe catches it. Full patterns in §8.2.
- **Destructive actions are always confirmed** — `useConfirm()`, §8.3.
- **Live regions for async results** — a count that changes after a filter should
  be announced. Skeletons handle the loading half.
- **44px touch targets** on mobile: `min-h-11 md:min-h-9`.

Role-gated UI: **hide** what the role cannot use; do not render it disabled.

```ts
const canWrite = useCan("admin", "manager");   // from components/providers/session-provider
{canWrite && <Button>New product</Button>}
```

There is **no role hierarchy** — `admin`/`manager`/`viewer` is a flat allowlist.
Name every role that would work, never "the highest".

---

## 8. App shell contract

### 8.1 Adding a screen — the whole procedure

1. **Create the route:** `app/(app)/<segment>/page.tsx`. It renders into `<main>`
   automatically, inside a Suspense boundary whose fallback is `<PageSkeleton>`.
   Auth, org gating, sidebar, header, breadcrumbs, theme, and providers are all
   already there. **Your page does not render a layout, a title bar, or padding.**
2. **Register the nav item** — your feature owns its own nav module, so two
   features registering in parallel no longer collide on one array. Create
   `components/<feature>/nav.ts`:

   ```ts
   import type { NavItem } from "@/lib/nav/types";
   export const productsNav: NavItem[] = [
     { href: "/products", label: "Products", icon: Package, roles?: Role[], exact?: boolean },
   ];
   ```

   then add **one import + one spread** to `lib/nav/manifest.ts`, in the position
   it should render. `manifest.ts` is data only — never edit its logic, there is
   none. (`lib/nav.ts` stays the public import path and re-exports everything.)

   `roles` omitted = visible to every role; listed = visible only to those (items
   a role cannot use are **hidden**). `exact` limits the active state to the exact
   path; by default an item is active for its whole subtree, which is what you
   want for `/products/123`.

   Breadcrumbs derive from the pathname automatically, using this registry for the
   first label and a de-slugified segment thereafter. To label a dynamic segment
   (`/products/<id>` → the product's name), pass `labels` to `breadcrumbsFor`
   — do not render your own breadcrumb trail.
3. **Add `app/(app)/<segment>/loading.tsx`** if `<PageSkeleton>` is a poor match
   for your layout (usually: use `<TableSkeleton>`).
4. **Start the page with `<PageHeader>`:**

   ```tsx
   <PageHeader title="Products" description="…" actions={<Button>New product</Button>} />
   ```

   One `<h1>`, one primary action. If you need a second action, it is a
   `secondary`/`outline` variant or it goes in a menu.
5. **Write the tests** (§9). An axe assertion is not optional.

That is the entire contract. If you find yourself editing `app-shell.tsx`,
`app/(app)/layout.tsx`, or `globals.css` to land a feature, stop — you are almost
certainly solving it in the wrong place.

Shell pieces you inherit and must not duplicate: `OrgSwitcher`, `UserMenu`,
`ThemeToggle`, `Breadcrumbs`, `PlanUsageBadge`, `PastDueBanner`, `Logo`.

Sidebar is 15rem (`w-60`), fixed, `lg:` and up; below that it is a `Sheet`
triggered from the header. Header is `h-14`, sticky, `z-sticky`.

**Routes registered in `NAV_ITEMS` but not yet built** — `/products`,
`/categories`, `/imports`, `/settings` — currently fall through to
`app/(app)/not-found.tsx`. `/settings/billing` (linked from the upgrade modal) is
likewise pending. Whichever feature owns a segment creates it; until then those
links 404 by design, not by accident.

### 8.2 Forms

Every control goes in `<Field>`, which guarantees the four things axe fails you
for. `children` is a render prop receiving the props to spread on the control.

```tsx
<Field name="name" label="Name" required
       hint="Shown to customers."
       error={form.formState.errors.name?.message}>
  {(p) => <Input {...p} {...form.register("name")} />}
</Field>
```

`name` becomes the control `id` — so `ErrorSummary`'s `#field` anchors work.

- `<FormAlert tone="error|info|success|warning">` — **`components/ui/field.tsx`**,
  alongside `Field`, NOT `components/feedback/`. Non-field-specific errors
  (401, generic 409, network). `role="alert"`; renders nothing when empty.
- `<InlineFieldError id>` — `components/feedback/field-error.tsx`. The primitive
  `Field` uses; you rarely need it.
- `<ErrorSummary id errors>` — `components/feedback/field-error.tsx`. For long
  forms: a `role="alert"` block above the form with anchor links to each bad
  field. Move focus to it after a failed submit.

`FormAlert` ships with `Field` because it is the same form primitive at a
different scope, and the two are almost always imported together:
`import { Field, FormAlert } from "@/components/ui/field";`

Stack: `react-hook-form` + `zod` via `@hookform/resolvers/zod`, `mode: "onBlur"`,
`noValidate` on the `<form>`. Shared schemas live in `lib/validation.ts`; add
feature schemas next to the feature. **Client validation is a courtesy — the API
is authoritative**, and its `[{field, issue}]` details come back onto the form via
`useApiFormErrors`. A failed submit **never** clears input.

#### Radix controls that render a `<button role="…">` — name them explicitly

**Any Radix primitive whose trigger is a `<button>` with an ARIA role cannot be
named by a `<label htmlFor>`.** The HTML label/control association does not apply
to a `<button>`, so a control that looks labelled on screen is **nameless** to
assistive technology and fails axe's `button-name`.

Confirmed in this codebase on:

| Primitive | Renders as | Named by |
|---|---|---|
| `SelectTrigger` (`ui/select.tsx`) | `<button role="combobox">` | `aria-label` / `aria-labelledby` |
| `Checkbox` (`ui/checkbox.tsx`) | `<button role="checkbox">` | `aria-label` / `aria-labelledby` |

Assume the same for any other Radix trigger you reach for (`Switch`,
`RadioGroupItem`, `ToggleGroupItem`, …) unless you have verified otherwise.

> **The trap: RTL passes and axe fails.** `getByRole("checkbox", { name: … })`
> and `getByRole("combobox", { name: … })` resolve the *visible* label anyway, so
> the bug is green in the unit suite and only the axe assertion catches it.
> **Never treat a passing `getByRole(name:)` as evidence that a control is
> named.** This is why §10.3's axe assertion is not optional.

The correct patterns — a visible `<Label>` still renders, it just cannot be the
accessible name on its own:

```tsx
{/* visible label text: point the control at it by id */}
<Checkbox id="update_existing" aria-labelledby="update_existing-label" … />
<Label id="update_existing-label" htmlFor="update_existing">Update existing products</Label>

{/* no visible label (a table's select-row cell, a compact toolbar): aria-label */}
<Checkbox aria-label={`Select ${product.name}`} … />
<SelectTrigger id={p.id} aria-label="Status"><SelectValue /></SelectTrigger>
```

Inside `<Field>`, spread the render-prop props **and** add the name: `Field`
supplies `id`, `aria-describedby` and `aria-invalid`, but its `<label htmlFor>`
still cannot name a `role="…"` button.

Buttons: `<Button loading={isSubmitting} loadingLabel="Saving">Save</Button>` —
the spinner is prepended and the label stays, so the button never changes width
mid-request. `variant`: `default | destructive | outline | secondary | ghost |
link`. `size`: `sm | default | lg | icon`. `block` for full-width.

### 8.3 Tables — `components/ui/table.tsx`

All three list features render into this. `<TableSkeleton>` mirrors its markup,
so loading→loaded does not shift the layout.

```tsx
<Table caption="Products">                      {/* caption is REQUIRED */}
  <TableHeader>
    <TableRow>
      <TableHead>Name</TableHead>
      <TableHead numeric aria-sort="ascending">Price</TableHead>
    </TableRow>
  </TableHeader>
  <TableBody>
    <TableRow selected={isSelected}>
      <TableCell asHeader>Blue widget</TableCell>
      <TableCell numeric>1,200</TableCell>
    </TableRow>
  </TableBody>
</Table>
```

- `caption` is **required** and `sr-only` by default (`captionHidden={false}` to
  show it). Without it a screen reader announces "table" and nothing else.
- `<TableCell asHeader>` renders `<th scope="row">` — use it for the cell that
  names the row. `<TableHead>` is `<th scope="col">`.
- `numeric` right-aligns and applies tabular figures.
- `selected` sets `aria-selected`, not just a background colour.
- **Sortable columns:** put a real `<button>` inside `<TableHead>` and set
  `aria-sort` on the `<TableHead>`. Never attach the sort handler to the `<th>` —
  it is not keyboard reachable.
- The wrapper is a keyboard-scrollable region, so a wide table satisfies 2.1.1.

`tests/design/table.test.tsx` asserts this contract. If it breaks, every list
screen built on it breaks its own axe gate too.

### 8.4 Confirmation

```ts
const confirm = useConfirm();
if (await confirm({ title, description, confirmLabel?, cancelLabel?, destructive? })) {
  await remove.mutateAsync(id);
}
```

Promise-based `AlertDialog`, mounted once. Destructive actions are **always**
confirmed — never a single click. Name the object and the consequence in the
description; `confirmLabel` is a verb ("Delete product"), not "OK".

### 8.5 Pagination

`?page=&limit=`, `limit ∈ {25, 50, 100}`. **Out-of-range is rejected, not
clamped** — so a limit selector must offer only those three values, and a
hand-edited URL yields a 400 you should surface as an in-page error rather than
silently correcting.

```ts
import { ALLOWED_LIMITS, DEFAULT_LIMIT, type Paginated } from "@/types/api";
const q = useApiQuery<Paginated<Product>>(["products", { page, limit }], "/products",
                                          { query: { page, limit } });
// q.data.data, q.data.meta.{page,limit,total,total_pages}
```

---

## 9. Shared TypeScript types — `types/api.ts`

Import these. **Do not redeclare them**, and do not widen them locally.

```ts
type Role = "admin" | "manager" | "viewer";        // FLAT allowlist, no hierarchy
type PlanCode = "free" | "starter" | "pro";
type SubscriptionStatus = "active" | "past_due" | "canceled";
type HttpMethod = "GET" | "POST" | "PATCH" | "PUT" | "DELETE";

type Paginated<T> = { data: T[]; meta: { page; limit; total; total_pages } };
type Collection<T> = { data: T[] };                // non-paginated: no meta

const ALLOWED_LIMITS = [25, 50, 100] as const;
type PageLimit = 25 | 50 | 100;
const DEFAULT_LIMIT = 25;

type SessionUser = { id; email; full_name; email_verified; avatar_url: string | null };
type SessionOrganization = { id; name; slug; logo_url: string | null };
type OrganizationSummary = { id; name; role: Role };

type Session = {                                   // GET /v1/auth/me
  user: SessionUser;
  organization: SessionOrganization | null;        // null pre-onboarding
  role: Role | "";                                 // "" pre-onboarding
  subscription: { plan: PlanCode; status: SubscriptionStatus;
                  current_period_end: string | null } | null;
  organizations: OrganizationSummary[];
};
```

Plus the auth request/response types (`SignupInput`, `SignupResponse`,
`LoginInput`, `RefreshResponse`, `VerifyEmailResponse`, …). Feature payload types
(`Product`, `Category`, `MediaAsset`) belong in `types/<feature>.ts`, mirroring
your feature's contract document, following the same convention: hand-written,
snake_case field names matching the wire format exactly, `| null` where the API
says nullable.

Accessing the session in a client component:

```ts
useSession(): Session          // throws outside (app) — inside it is always present
useOptionalSession(): Session | null
useCan(...roles: Role[]): boolean
```

Formatting helpers in `lib/utils.ts`: `cn`, `formatMoneyCents(cents)`,
`formatNumber(n)`, `formatDate(iso)` (renders `—` for null/invalid),
`initials(name, email?)`.

---

## 10. Testing

`vitest` + `jsdom` + `@testing-library/react` + `MSW` + `jest-axe`. Tests live in
`tests/**/*.test.{ts,tsx}` — mirror the source path
(`tests/products/product-table.test.tsx`).

Run: `npm run test` (once) · `npm run test:watch`.

### 10.1 What the harness gives you

`tests/setup.ts` runs for every file and already handles:

- `@testing-library/jest-dom` matchers and `toHaveNoViolations`.
- `NEXT_PUBLIC_API_URL = "http://api.test"` — so `tests/mocks/handlers.ts`
  exports `API = "http://api.test/v1"`. **Use that constant** in every handler.
- MSW `server.listen({ onUnhandledRequest: "error" })` — **an unmocked request
  fails the test.** That is intentional: it stops a feature from silently hitting
  the real API.
- Per-test reset: `server.resetHandlers()`, RTL `cleanup()`,
  `__resetApiClientState()` (drops the single-flight refresh latch), CSRF cookie
  cleared, router mock reset, pathname reset to `/dashboard`.
- jsdom gaps Radix and next-themes need: `matchMedia`, `scrollIntoView`,
  `hasPointerCapture`, `ResizeObserver`.
- `next/navigation` mocked wholesale. Assert navigation via the exported
  `routerMock` (`push`, `replace`, `refresh`, …); set the current path with
  `setPathname("/products")`.

### 10.2 Rendering

```tsx
import { renderWithProviders, expectNoA11yViolations, sessionFixture } from "@/tests/utils";

const { user, container } = renderWithProviders(<ProductTable … />, {
  session: sessionFixture,             // omit for an unauthenticated screen
});
```

Wraps in `QueryClientProvider` (retries off), `SessionProvider`,
`UpgradeModalProvider`, `ConfirmProvider` — so a component under test can throw a
402 or call `useConfirm()` and it works. Returns a pre-`setup()` `userEvent`.

`sessionFixture` is an `admin` on the `free` plan. Spread and override for other
cases: `{ ...sessionFixture, role: "viewer" }`.

### 10.3 The axe assertion — required

**Every screen and every dialog gets one.** A feature without axe assertions is
not done.

```ts
it("has no accessibility violations", async () => {
  const { container } = renderWithProviders(<ProductsPage />);
  await screen.findByRole("heading", { name: "Products" });   // settle first
  await expectNoA11yViolations(container);
});
```

`color-contrast` is disabled in that helper because jsdom cannot compute it;
contrast is enforced instead at the token layer by
`tests/design/tokens.test.ts`. If you add a colour token, add its ratio there.

Assert an open dialog's container too — axe on the page root will not see a Radix
portal.

### 10.4 Mocking the API

Handler factories in `tests/mocks/handlers.ts` emit the **exact** envelope the Go
API emits. Use them; never hand-write a response shape.

```ts
errorEnvelope(code, message, details?)
validationError(message, [{ field, issue }])       // 400
conflictArray(message, [{ field, issue }])         // 409 with ARRAY details
rateLimited(retryAfter)                            // 429 + Retry-After header
unauthenticated()                                  // 401
planLimit({ resource, used, limit, plan })         // 402
```

Default handlers cover `GET /auth/me`, `POST /auth/refresh`, `POST /auth/logout`.
Override per test:

```ts
server.use(http.post(`${API}/products`, () => validationError("Invalid.", [
  { field: "name", issue: "required" },
])));
```

### 10.5 What to test

Query by **role and accessible name**, in the order a real user would find them.
`getByTestId` is a last resort and needs a comment saying why.

For each screen: the happy path; the loading skeleton; the empty state; the error
state with retry; 400 field-error mapping; 409 handling; 402 opening the shared
modal; a 403-hidden control being absent for the wrong role; keyboard-only
completion of the primary action; and axe.

**Do not** test the api client's refresh/CSRF/402 plumbing again — `tests/lib/`
covers it. Test *your* behaviour.

Component tests stop at the jsdom boundary. Anything needing a real browser
(actual focus order across a page transition, real file upload, drag and drop,
CSS-dependent layout, true cross-page navigation) is out of scope for vitest;
carry it as an explicit gap or a Playwright test, do not fake it with mocks that
assert nothing.

---

## 11. Behaviours the foundation already implements

Listed so a downstream feature neither re-implements nor accidentally breaks
them. All are covered by tests.

- **Signup, taken email:** 409 + `issueFor(e,"email") === "already_exists"` →
  inline error on the email field with a link to Login. A deliberate enumeration
  trade-off; **login compensates by staying generic.**
- **Login is generic:** wrong password, unknown email, and OAuth-only account all
  render a byte-identical "Invalid email or password." Never distinguish them.
  The single exception is 403 `email_not_verified`, which is actionable and offers
  an inline resend.
- **Signup with a pending invitation** joins that organization instead of creating
  one; `organization_name` is suppressed and the confirmation says which org.
- **Password reset revokes all sessions** (API-side); the UI says so.
- **429** → ticking `useCooldown` on the submit button plus a message naming the
  wait, never a bare failure.
- **Session expiry** → info toast + `/login?next=<path>`, and `safeNext()` refuses
  off-origin redirects.
- **Cross-tenant access is 404, never 403**, and no UI distinguishes them.
- **Org switching** routes to `/login?org=<id>&next=<path>` because
  `POST /auth/login` with `organization_id` is the only way to change the active
  tenant. Never a silent no-op.
- **`past_due`** shows a banner in the shell; the org is read-only and the 403
  `org_read_only` toast copy already exists.

---

## 12. Known open items

Honest inventory of what the foundation does **not** yet do, so no one assumes it
does. None of these block starting a feature.

1. **`needs_onboarding` is only half-implemented.** `app/(app)/layout.tsx` gates on
   *organization presence* (`session.organization === null` → `/onboarding`),
   which covers the OAuth path. The design also wants a gate derived from "org has
   zero categories and zero products" — that needs counts from the products and
   categories endpoints, which do not exist yet. **Whichever of those two features
   lands first should add the count source and finish the gate in
   `app/(app)/layout.tsx`**, rather than each building its own empty-org nudge.
2. **Routes registered but not built.** `/products`, `/categories`, `/imports`,
   `/settings` are in `NAV_ITEMS`, and `/settings/billing` is linked from the
   upgrade modal and the past-due banner. They currently fall through to
   `app/(app)/not-found.tsx`. Each is owned by its feature.
3. **`/terms` and `/privacy` 404.** Linked from both the auth and marketing
   footers. Owned by the landing-page feature (`landing-page-design.md`);
   deliberately not stubbed here rather than inventing legal copy.
4. **No CI workflow exists in the repo** (no `.github/`). `npm run typecheck`,
   `npm run test`, `npm run build`, and `npm run plans:check` are all green and
   are the four gates a workflow should run — but nothing runs them automatically
   yet. Plan drift is still caught server-side by the Go suite's
   `TestWebMirrorIsIdentical`.
5. **No E2E layer.** Everything is vitest + jsdom. Real focus order across
   navigations, file upload, and drag-and-drop cannot be asserted here; the media
   and import/export features will need Playwright. Do not fake them with mocks
   that assert nothing.
