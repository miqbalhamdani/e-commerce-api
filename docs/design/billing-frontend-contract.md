# `billing` — Frontend Contract

**Status:** implemented (wave 3), green. Branch `feature/wave-3`.
**Audience:** every feature that ships a screen under `/settings` — `team-settings` first.

> This file is the interface to the shared `settings/` frame. Build a settings
> section from it alone. **You should never need to open `components/billing/*`
> or `components/settings/*`.** If something you need is missing here, that is a
> bug in this file — say so rather than reading around it.
>
> The foundation contract (`frontend-foundation-contract.md`) still governs
> everything else: tokens, the API client, `useApiQuery`/`useApiMutation`, the
> 402 modal, toasts, loading/empty/error conventions, and the a11y gate.

---

## 1. The shared `settings/` frame

```
app/(app)/settings/
  layout.tsx            SHARED — the two-column frame + sub-nav. Do not fork.
  page.tsx              SHARED — the settings index (one card per section).
  billing/
    page.tsx            billing owns
    loading.tsx         billing owns
lib/settings-nav.ts     SHARED — the registry. This is the extension point.
components/settings/
  settings-nav.tsx      SHARED — renders the sub-nav from the registry
  settings-index.tsx    SHARED — renders the index from the same registry
```

### 1.1 Adding a settings section — the whole procedure

1. **Create the route:** `app/(app)/settings/<segment>/page.tsx`. It renders
   inside the settings frame automatically. Auth, org gating, page padding, the
   1200px cap, breadcrumbs and the sub-nav are already there.
2. **Append one entry to `SETTINGS_NAV`** in `lib/settings-nav.ts`:

   ```ts
   {
     href: "/settings/team",
     label: "Team",
     icon: Users,                       // lucide-react
     description: "Members, roles and invitations.",
     roles: ["admin"],                  // omit for every role
   }
   ```

   That single entry drives **both** the sub-nav and the settings index card.
   There is nothing else to register.
3. **Start the page with `<PageHeader>`** — your section owns the one `<h1>`.
4. **Add `loading.tsx`** if `<PageSkeleton>` is a poor shape for your screen.
5. **Write the tests**, including an axe assertion.

**Do not** edit `settings/layout.tsx`, `settings/page.tsx`, `settings-nav.tsx`
or `settings-index.tsx` to land a section. If you think you must, that is a
frame bug — say so.

### 1.2 What the frame owns vs what a section owns

| Concern | Owner |
|---|---|
| Two-column layout (sub-nav beside content) and its responsive collapse | frame |
| `<nav aria-label="Settings">` landmark, active item, `aria-current="page"` | frame |
| Role filtering of sections (hidden, never disabled) | frame, from `roles` |
| The settings index cards | frame, from `description` |
| The page `<h1>` (`<PageHeader>`) and everything below it | **section** |
| Data fetching, mutations, dialogs, empty/error states | **section** |
| Page padding, `<main>`, breadcrumbs, the content cap | app shell (neither) |

The frame renders **no heading of its own**, so your `<PageHeader>` is the only
`<h1>` and the heading order stays valid.

### 1.3 TypeScript — `lib/settings-nav.ts`

```ts
export type SettingsNavItem = {
  href: string;                  // absolute, always under "/settings/"
  label: string;                 // sub-nav label
  icon: LucideIcon;
  description: string;           // one line, shown on the index card
  roles?: Role[];                // omit = every role; listed = only those
};

export const SETTINGS_NAV: SettingsNavItem[];
export function visibleSettingsNav(role: Role | ""): SettingsNavItem[];
export function isSettingsNavItemActive(item: SettingsNavItem, pathname: string): boolean;
```

`isSettingsNavItemActive` matches the whole subtree, so `/settings/team/invites`
keeps "Team" active.

### 1.4 Two deliberate decisions, so you do not undo them

- **The registry lives in `lib/settings-nav.ts`, not at the top of
  `layout.tsx`** (which the design sketched). A Next layout is a server
  component; the sub-nav needs `usePathname()` and the session. A plain data
  module is importable from both sides and unit-testable without rendering a
  route. The contract — *one exported const that a sibling appends to* — is
  unchanged.
- **An entry is not registered before its page exists.** The sub-nav renders
  every visible entry, so a premature `/settings/team` is a link straight to
  `not-found`. Register in the same change that creates the route. The placeholder
  comment in `SETTINGS_NAV` marks where Team goes.

`/settings` itself is still in `NAV_ITEMS` for **every** role. Billing is
admin-only, so a viewer today reaches `/settings` and gets an honest
`EmptyState` ("Nothing to configure here"). If every settings section ends up
admin-only, adding `roles: ["admin"]` to the `/settings` entry in
`components/settings/nav.ts`
is the right one-line follow-up — that call belongs to whoever ships the last
section, not to billing.

---

## 2. What billing added outside its own folder

Small, additive, and listed so nobody re-does it or trips over it.

| File | Change | Why |
|---|---|---|
| `types/api.ts` | `Session["subscription"].grace_ends_at?: string \| null` | the past-due banner renders for every role; `/billing` is admin-only |
| `components/shell/past-due-banner.tsx` | one optional prop `graceEndsAt` + copy branch | "read-only in 7 days" is factually wrong once it already is |
| `components/shell/app-shell.tsx` | passes `graceEndsAt` through — **one line, no restructure** | — |
| `components/ui/progress.tsx` | honours `max` (fill is now a ratio, `aria-valuemax` is the real limit) and accepts `indicatorClassName`; `duration-500` → `duration-slow` | a 342/1000 bar must render 34%, not clamp at 100% |
| `components/feedback/empty-state.tsx`, `error-state.tsx` | optional `headingLevel?: 2 \| 3`, default 3 | under a page `<h1>` an `<h3>` skips a level and fails axe `heading-order` |
| `lib/navigate.ts` | new: `hardNavigate(url)` | Stripe is off-origin; jsdom refuses to navigate, so tests mock this seam |

Nothing else in the shell, `app/(app)/layout.tsx`, `globals.css`, `lib/api.ts`
or the upgrade modal was touched.

**`Progress` callers:** a bar with no `max` behaves exactly as before (percentage
value, `max` 100). If you pass `max`, pass `value` **clamped to it** — Radix
treats `value > max` as invalid and silently reports "indeterminate"; put the
true number in `aria-valuetext` and in visible text.

---

## 3. The billing screen — what exists, in case you touch it

`app/(app)/settings/billing/page.tsx` (server: reads `?checkout=`) →
`components/billing/billing-screen.tsx` (client) →

```
PageHeader (+ "Manage payment & invoices", hidden when !has_stripe_customer)
CheckoutReturnNotice     ?checkout=success → polite live region while polling
PlanSummaryCard          plan · StatusBadge · "Renews"/"Cancels" date
UsageSection → UsageBar ×3
PlanPicker → PlanCard ×3 "Current plan" | "Upgrade to X" | "Downgrade to X"
DowngradeBlockedDialog   opened from 409 `usage_exceeds_target_plan`
```

Behaviours worth knowing about from the outside:

- **Admin only.** `useCan("admin")`; a manager or viewer gets an `EmptyState` and
  **no request is fired** — a guaranteed 403 is not a UX.
- **404 = billing not configured**, rendered as an unavailable state with no
  retry, not as an error.
- **Post-checkout polling.** `success_url` fires before the webhook lands, so the
  screen refetches `["billing"]` every 1.5s for at most 15s, shows "Finalising
  your upgrade…", then degrades to "This is taking a little longer than usual."
  with a Refresh. The plan the user is leaving is stashed in `sessionStorage`
  (`billing:plan_before_checkout`) before the redirect, because React state does
  not survive a full page navigation; if it is missing, the first observed plan
  becomes the baseline.
- **Downgrade is never pre-checked client-side.** The button always fires; the
  server decides; the dialog explains, naming every entry in `blocking`.
- **The plan picker is three cards with a real button each, not a `Select`** —
  the design (`billing-design.md` §9.4) called for a visible choice. That also
  sidesteps the `SelectTrigger`/`aria-label` trap: a `role="combobox"` cannot be
  named by `<label for>`, and RTL's `getByRole(name:)` resolves the visual label
  anyway, so a missing `aria-label` passes tests and fails axe. **If you add a
  `Select` in a settings screen, give it an explicit `aria-label`.**
- **Links in:** the shared 402 upgrade modal and the past-due banner both point
  at `/settings/billing`. Both now land on a real page.

Team's screen will link here from the users usage bar ("Manage team" in the
downgrade dialog points at `/settings/team`) — that link 404s until Team ships,
by design.

---

## 4. Types — `types/billing.ts`

Exactly the contract's §9 shapes: `BillingSummary`, `BillingUsage`, `UsageEntry`,
`CheckoutInput`, `CheckoutResponse`, `PortalResponse`, `DowngradeBlockedDetails`,
`AlreadyOnPlanDetails`, `NoStripeCustomerDetails`, plus derived helpers
`billingUIState(summary, now?)`, `daysUntil(iso, now?)` and
`parseCheckoutReturn(value)`. `PlanCode` and `SubscriptionStatus` are imported
from `types/api.ts` and **not redeclared** — do the same in yours.

Query key: `["billing"]`.

---

## 5. Tests

`tests/billing/` (screen, usage bar, derived state, fixtures),
`tests/settings/settings-frame.test.tsx`, `tests/shell/past-due-banner.test.tsx`.

Reusable fixtures in `tests/billing/fixtures.ts`: `makeBilling(overrides)`,
`billingHandler`, `flippingBillingHandler`, `downgradeBlocked`,
`forbiddenAdminOnly`, `billingNotConfigured`, `sessionWith`, `sessionPastDue`.

Two harness notes that cost time if you learn them the hard way:

- Mocking `@/lib/toast` does **not** intercept `toastApiError` — it binds
  sonner's `toast` at module load. **Mock `sonner`.**
- `vi.mock("@/lib/navigate")` to assert an off-origin navigation; jsdom's
  `window.location` is not spy-friendly.

`tests/settings/settings-frame.test.tsx` asserts the frame contract itself
(registry shape, role filtering, active state, the nav landmark, the index).
If you extend `SETTINGS_NAV`, those tests should keep passing untouched — if
they do not, the frame's contract changed and this file needs updating with it.
