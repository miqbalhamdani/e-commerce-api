# CHEATSHEET — frontend (React / Next.js)

**Read this before touching `e-commerce-web/`, together with `CHEATSHEET-api-conventions.md`.**
Open `frontend-foundation-contract.md` in full only when you need a signature this
page does not list, the full token table, or the reasoning behind a rule.
Shipping under `/settings`? Also read `billing-frontend-contract.md` §1.

Path alias `@/*` → project root. Always `@/lib/api`, never `../../lib/api`.

## Non-negotiables

- Auth is httpOnly cookies. **There is no token store.** Never read or persist a JWT.
- Never hardcode a plan limit or price — `lib/plans.ts` only.
- Never write a hex/rgb colour in a component — semantic tokens only.
- WCAG 2.1 AA is a build gate. Every screen ships an axe assertion.

## Design system

Tokens are CSS custom properties in `app/globals.css`, consumed **as Tailwind class
names only** (`bg-card`, `text-muted-foreground`, `shadow-e2`, `duration-fast`).
Never `var(--…)` in a component.

- **Light and dark are authored independently, not inverted.** Every colour is a
  token, so **no component branches on theme — a `dark:` on a colour is a smell**,
  it means you are missing a token.
- **Dense back-office type scale:** `text-base` = **14px** (default body, labels,
  inputs, buttons) · `text-md` = 16px (card/section titles) · `text-2xl` = 24px =
  **the page `<h1>`**, which is what `<PageHeader>` renders. The `html` root stays
  at 16px — never set a root font size.
- **Spacing:** stock 4px scale. `space-y-4` between fields, `space-y-6` between
  page sections, `mb-6` under the page header.
- **`--radius: 0.5rem`** — `rounded-md` 6px (buttons, inputs), `rounded-lg` 8px
  (cards, tables, dialogs).
- **Elevation:** `shadow-e1` raised · `shadow-e2` overlay · `shadow-e3` modal.
  Flat is the default. Never invent a shadow. Z-index tokens only (`z-modal`…).
- **Motion:** `duration-fast` 120ms, `duration-slow` 240ms, bare `transition-*` 160ms.
  That is the whole vocabulary. Colour, opacity, transform only.
  `prefers-reduced-motion` is honoured globally.
- **Focus:** one global `:focus-visible` → `ring-2 ring-ring ring-offset-2`.
  **Never remove or override it**; on a tinted surface change only the offset colour.
- **The shell owns page padding** (`px-4 py-6 md:px-6 md:py-8`) and caps `<main>` at
  `max-w-[1200px]`. **Do not re-pad your page.** Forms cap at `max-w-2xl`.
- `tests/design/tokens.test.ts` asserts 23 contrast pairs in **both** themes (46
  assertions). Add a colour token ⇒ add its row there, or the suite goes stale.

Full token tables: `frontend-foundation-contract.md` §1.

## API client and hooks

`lib/api.ts` owns the `/v1` prefix, `credentials: "include"`, the CSRF header, the
401→refresh→retry dance and envelope parsing. Use `apiGet/apiPost/apiPatch/apiDelete`,
or better, the hooks:

```ts
useApiQuery<T>(key, path, { query })                 // key: ["products", { page, limit }]
useApiMutation<TIn, TOut>(path, method, {
  invalidate, successMessage, toastErrors, pathFor, init,
})  // → mutation & { cooldown: { remaining, active } }
```

Your component handles **400 and 409 only** — those are field-level and are never
toasted. 401 / 403 / 404 / 429 / 5xx / network are all pre-wired
(`frontend-foundation-contract.md` §3).

- **`cooldown` is keyed on `error.status === 429`, not on the error code** (ADR 0032).
  The API returns 429 under several codes (`RATE_LIMITED`, `JOB_LIMIT_REACHED`, …).
  Disable your submit with `cooldown.active` rather than writing a local `useCooldown`.
  With no parseable `Retry-After`: `RATE_LIMITED` defaults to 60 s, any other 429
  gets **no** cooldown rather than an invented one.
- Network/500/503 toasts carry a **working Retry** wired to re-run the same mutation
  with the same input. You pass nothing. Input is never reset.
- Form errors: `useApiFormErrors(form.setError, overrides)` maps
  `details:[{field,issue}]` onto react-hook-form and focuses the first bad field.

## The 402 upgrade modal — never build your own

There is exactly one 402 surface, mounted once, wired to a bus.
**Reactive (the common case): do nothing** — `api()` calls `handlePlanLimit(err)` on
every 402 before rethrowing, so the modal opens wherever the call came from.
**Proactive** (a "New product" button on a maxed plan):

```ts
const upgrade = useUpgradeModal();
upgrade.open({ resource: "products", used, limit, plan });   // limit: number | null
```

## Toasts, skeletons, empty and error states

`notify.success|info|warning|error|retryable` from `@/lib/toast`. **Never import
`toast` from `sonner` directly.** Success toasts are for mutations only.
**Anything the user must act on is a dialog, not a toast.**

Three distinct states, never conflated — a spinner over an empty list is a bug:

```tsx
if (q.isPending) return <TableSkeleton rows={limit} columns={5} />;
if (q.error)     return <ErrorState error={q.error} onRetry={q.refetch} />;
if (!q.data.data.length) return <EmptyState … />;
```

Skeletons, not spinners, for anything with more than one element; a spinner only
ever lives inside `<Button loading>`. `ErrorState` is `role="alert"` and **must**
get an `onRetry` when recovery is possible.

**`EmptyState` and `ErrorState` default to `headingLevel={3}`.** When one is the
first thing under the page `<h1>`, **pass `headingLevel={2}`** — headings must not
skip a level (axe `heading-order`).

## Existing primitives — check here before building one

`components/ui/`: `alert-dialog` `alert` `avatar` `badge` `button` `card` `checkbox`
`dialog` `dropdown-menu` **`field`** `form` `input` `label` **`progress`** `select`
`separator` `sheet` `skeleton` `sonner` **`table`** `tabs` **`textarea`** `tooltip`.

- **`<FormAlert>` lives in `components/ui/field.tsx`**, alongside `Field` — *not* in
  `components/feedback/`. `import { Field, FormAlert } from "@/components/ui/field";`
  (A stale directory map once led a feature to conclude it did not exist.)
- **`table`** — `caption` is **required** (sr-only by default). `<TableCell asHeader>`
  = `<th scope="row">`; `numeric` right-aligns with tabular figures; a sortable header
  is a real `<button>` inside `<TableHead>` with `aria-sort` on the `<TableHead>`.
- **`progress`** — the fill is a **ratio**, honouring an explicit `max`
  (342/1000 renders 34%, `aria-valuemax` reports 1000). Clamp an over-limit value and
  state the true number in `aria-valuetext`.
- **`textarea`** — exists; do not add a rich-text editor (ADR 0018).

## Adding a screen — the whole procedure

1. `app/(app)/<segment>/page.tsx`. Auth, org gating, sidebar, header, breadcrumbs,
   theme, providers, padding and the Suspense boundary are already there.
   **Your page renders no layout, title bar or padding.**
2. Append one entry to `NAV_ITEMS` in `lib/nav.ts`
   (`{ href, label, icon, roles?, exact? }`). Breadcrumbs derive from it; extend
   `breadcrumbsFor` for a dynamic segment rather than rendering your own trail.
3. Add `loading.tsx` if `<PageSkeleton>` is a poor match (usually `<TableSkeleton>`).
4. Start with `<PageHeader title description actions />` — one `<h1>`, one primary action.
5. Write the tests, including axe.

Editing `app-shell.tsx`, `app/(app)/layout.tsx` or `globals.css` to land a feature
means you are solving it in the wrong place.

**Under `/settings`** the frame is a second extension point: create
`app/(app)/settings/<segment>/page.tsx` and append one entry to `SETTINGS_NAV` in
`lib/settings-nav.ts` (`{ href, label, icon, description, roles? }`) — that one entry
drives both the sub-nav and the settings index card. Do not fork
`settings/layout.tsx` or `settings-nav.tsx`. (`billing-frontend-contract.md` §1.)

## A11y traps that pass tests and fail axe

**Any Radix primitive that renders a `<button role="…">` cannot be named by a
`<Label htmlFor>`.** The HTML label/control association does not apply to a
`<button>`, so the control is nameless to AT and fails axe `button-name`. Confirmed
on `SelectTrigger` (`role="combobox"`) and `Checkbox` (`role="checkbox"`); assume the
same for `Switch`, `RadioGroupItem`, `ToggleGroupItem` (ADR 0022).

> **The trap:** RTL's `getByRole("combobox", { name })` / `getByRole("checkbox", { name })`
> resolves the visible label **anyway**, so the bug is green in the unit suite and
> only the axe assertion catches it. **A passing `getByRole(name:)` is not evidence
> that a control is named.**

```tsx
<Checkbox id="x" aria-labelledby="x-label" />
<Label id="x-label" htmlFor="x">Update existing products</Label>
<SelectTrigger id={p.id} aria-label="Status"><SelectValue /></SelectTrigger>   {/* no visible label */}
```

**`<section aria-labelledby>` fails axe `landmark-unique`** when its accessible name
matches the `role="region"` that the shared `Table` wrapper creates from a same-named
`caption`. Use a plain `<div>` + `<h2>` around a named table.

Also yours: one `<h1>` per page, no skipped levels · every input inside `<Field>` ·
status never colour alone (`<StatusBadge>` renders icon + word + colour) · a keyboard
path for every action · `aria-label` on icon-only controls, `aria-hidden` on
decorative icons · destructive actions always `useConfirm()` · 44px touch targets
(`min-h-11 md:min-h-9`). Role-gated UI is **hidden**, never disabled —
`useCan("admin","manager")`; roles are a **flat allowlist with no hierarchy**, so
name every role that would work.

## Test gotchas

- **Mocking `@/lib/toast`'s `notify` does NOT intercept `toastApiError`.**
  `toastApiError` calls `notify` through a module-local binding, so the mock never
  sees it. **Mock `sonner` instead.**
- **MSW's XHR interceptor hangs indefinitely on a `FormData` containing a jsdom
  `File`** — the file's stream is never readable, so the test times out. Reuse
  `tests/media/xhr-stub.ts` for the direct-to-storage upload leg.
- MSW runs with `onUnhandledRequest: "error"` — an unmocked request **fails** the test.
  Use the handler factories in `tests/mocks/handlers.ts` (`validationError`,
  `conflictArray`, `rateLimited`, `planLimit`, …); never hand-write an envelope.
- Render with `renderWithProviders` and assert an **open dialog's own container**
  with axe — the page root will not see a Radix portal.
- `color-contrast` is disabled in `expectNoA11yViolations` (jsdom cannot compute it);
  contrast is enforced at the token layer instead.

## What jsdom cannot test — carry it to Playwright, do not fake it

**jsdom does not enforce CSP, has no layout engine, and has no sequential focus
navigation.** Three production defects hid behind 1289 green unit tests and needed a
real browser or a real request to find: a production CSP `connect-src 'self'` that
blocked **every** API call (the app was dead under `next start` while the suite was
green), focus never resetting after a route change (WCAG 2.4.3, on every navigation),
and a misconfigured `S3_SSE` that made object storage answer every upload with 501.

Anything **origin-, layout- or focus-dependent** — real file upload, drag and drop,
actual focus order across a navigation, CSS-dependent layout, true cross-page
navigation — belongs in Playwright (`e2e/`). Carry it as an explicit gap rather than
a mock that asserts nothing.
