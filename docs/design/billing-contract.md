# `billing` — Backend Contract

**Status:** Implemented (wave 3). Module `github.com/escape/e-commerce-api`, package `billing/`.
**Audience:** the phase-3 frontend building `app/(app)/settings/billing/`.

> This file is the interface. Build the billing screen from it alone.
> You should never need to open `billing/*.go`. If something you need is missing
> here, that is a bug in this file — say so rather than reading around it.

Base path `/v1`. All bodies are JSON. Errors use the shared envelope from
`docs/design/auth-tenancy-contract.md` §2.

---

## 1. What this feature owns, and what it does not

| Thing | Owner |
|---|---|
| Subscription **state** (`plan`, `status`, `past_due_since`, period end) | **billing** |
| Plan **limits** (the numbers) | `plan/plans.json` → mirrored at `e-commerce-web/lib/plans.json` |
| Plan **enforcement** (the 402) | `plan.CheckLimit`, called by products/categories/members |
| The read-only guard (403 `org_read_only`) | `web.ReadOnlyGuard` (foundation) |
| The 402 upgrade modal | frontend foundation, unchanged |

**The one rule that explains everything else:** Stripe is the source of truth for
the subscription lifecycle. Our `subscriptions` row is a *projection* of it, and
that projection is the source of truth for what the API enforces right now.
A webhook event is a **trigger**, not a payload — the server re-fetches the
authoritative object from Stripe before writing. This is why the UI must never
assume a redirect back from Stripe means the state has already changed (§7).

---

## 2. Endpoint table

| Method | Path | Auth | Role | CSRF | Success |
|---|---|---|---|---|---|
| GET | `/v1/billing` | session | **admin** | no | 200 |
| POST | `/v1/billing/checkout` | session | **admin** | **yes** | 201 |
| POST | `/v1/billing/portal` | session | **admin** | **yes** | 201 |
| POST | `/v1/billing/webhooks/stripe` | none (Stripe signature) | — | no | 200 |

- Manager and viewer receive **403 `FORBIDDEN`** with `details = {"required_roles":["admin"]}`
  on all three authenticated routes. The frontend should **hide** the billing
  nav entry for non-admins rather than disable it, and render an `EmptyState`
  ("Billing is managed by an admin") if the route is reached directly — do not
  fire a request that is guaranteed to 403.
- `web.ReadOnlyGuard` is deliberately **not** mounted on `/billing*`. A past-due
  organization that has gone read-only can still open Checkout and the Portal —
  it must be able to pay its way out.
- Rate limits: the standard 100/min/user, plus **10/min/org** on `checkout` and
  `portal` (each call mints a real Stripe URL). A trip is `429 RATE_LIMITED`
  with `details = {"retry_after": <seconds>}` and a `Retry-After` header.
- The webhook route is server-to-server only. It is never called from the
  browser and is documented here only so nobody mistakes it for a client API.

**If billing is not configured** (no `STRIPE_SECRET_KEY` in the environment)
these routes are **not mounted at all** and return **404**. Treat a 404 from
`/v1/billing` as "billing is unavailable in this environment", not as an error
state to retry.

---

## 3. `GET /v1/billing` → 200

```jsonc
{
  "plan": "starter",                              // PlanCode
  "status": "active",                             // active | past_due | canceled
  "current_period_end": "2026-09-01T00:00:00Z",   // null on Free / never subscribed
  "cancel_at_period_end": false,
  "past_due_since": null,                         // ISO-8601 or null
  "grace_ends_at": null,                          // past_due_since + 7d, else null
  "has_stripe_customer": true,                    // drives the "Manage payment" button
  "usage": {
    "products":   { "used": 342, "limit": 1000 },
    "categories": { "used": 18,  "limit": null },  // null = UNLIMITED
    "users":      { "used": 2,   "limit": 3 }
  }
}
```

Field notes:

| Field | Meaning for the UI |
|---|---|
| `plan` | Which `PlanCard` is "Current plan". Never infer it from usage. |
| `status` | Drives `StatusBadge` tone: `active`→success, `past_due`→warning, `canceled`→muted. |
| `current_period_end` | Render as "Renews 1 Sep 2026" — **unless** `cancel_at_period_end` is true, in which case render "Cancels 1 Sep 2026". Saying "renews" about a subscription that will not renew is a factually wrong statement about money. |
| `cancel_at_period_end` | The user cancelled in the Stripe Portal. Data and limits are unchanged until `current_period_end`. |
| `past_due_since` | When the first payment failure was recorded. |
| `grace_ends_at` | When writes stop. Computed server-side so the 7-day constant lives in exactly one place — **do not add 7 days in TypeScript.** |
| `has_stripe_customer` | `false` → hide the "Manage payment & invoices" button; the org has never been through Checkout and `POST /billing/portal` would 409. |
| `usage[r].limit` | `null` means **unlimited**: render "18 used · Unlimited" and **no progress bar**. A bar with no maximum is meaningless and a full-width bar reads as "at limit". |

**Never returned:** `stripe_customer_id`, `stripe_subscription_id`,
`stripe_price_id`. They are internal correlation keys. `has_stripe_customer` is
the only thing the browser needs to know about them.

`usage` is **uncached and computed in the same transaction as the read**, so it
always agrees with what `plan.CheckLimit` will enforce on the very next request.
It is the same counting seam the 402 uses. Products are counted **excluding
archived** — archiving is this schema's soft delete, and archived products do
not consume quota. (The dashboard's `totals.products` is a catalogue statistic
and *does* include archived; the two numbers legitimately differ. Do not try to
reconcile them in the UI.)

---

## 4. `POST /v1/billing/checkout`

### Request — this is the ENTIRE accepted body

```jsonc
{ "plan": "pro" }
```

`plan` ∈ `{"starter", "pro"}`. **`"free"` is rejected** — downgrading to Free
means cancelling, which is a Portal action.

Unknown fields are rejected with 400. There is deliberately **no** price, amount,
customer id, organization id or return URL in this body: there is nothing to
tamper with. Do not try to send any.

### 201

```jsonc
{ "checkout_url": "https://checkout.stripe.com/c/pay/cs_test_…",
  "mode": "checkout" }
```

`mode` is `"checkout"` or `"portal_update"`:

| `mode` | When | What the URL is |
|---|---|---|
| `checkout` | The org has no live Stripe subscription (Free, or previously cancelled) | A Stripe **Checkout Session** |
| `portal_update` | The org already has a live subscription | A Stripe **Billing Portal** deep link that confirms the plan change |

The field name stays `checkout_url` in both cases. **Navigate with a full
page load** (`window.location.assign(checkout_url)`) — Stripe is off-origin, so
a client-side router push will not work.

### Errors

| Status | `code` | When | `details` |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | absent/unknown plan, `"free"`, unknown body field | **array**: `[{"field":"plan","issue":"unsupported_value"}]` |
| 403 | `FORBIDDEN` | not admin | `{"required_roles":["admin"]}` |
| **409** | `CONFLICT` | **usage exceeds the target plan** | object, below |
| 409 | `CONFLICT` | already on that plan | `{"issue":"already_on_plan","plan":"pro"}` |
| 429 | `RATE_LIMITED` | 10/min/org tripped | `{"retry_after": 42}` |
| 503 | `UNAVAILABLE` | Stripe unreachable | `null` |

### The downgrade block — 409

```jsonc
{ "error": {
    "code": "CONFLICT",
    "message": "Your current usage exceeds the Starter plan.",
    "details": {
      "issue": "usage_exceeds_target_plan",
      "target_plan": "starter",
      "blocking": [
        { "resource": "products", "used": 1240, "limit": 1000 },
        { "resource": "users",    "used": 8,    "limit": 3 }
      ]
    } } }
```

**This is 409, not 402, and that is deliberate.** A 402 is routed by the shared
`lib/api.ts` straight into the upgrade modal — which would tell a user trying to
spend *less* to spend more. Nothing was created and no quota was consumed, so
402 is also semantically wrong. Open your own blocking dialog from this payload.

`blocking` is an **array**: one move can exceed on products *and* users at once,
and the dialog must name all of them. One row per entry, e.g.

> **You have 1,240 products; Starter allows 1,000.**
> Archive or delete 240 products to switch to Starter. Your data stays where it is.

with a link to `/products?status=archived`. `resource` is always one of
`"products" | "categories" | "users"`.

**Do not pre-check this client-side.** You have the usage numbers from
`GET /billing` and *could* disable the Downgrade button, but a stale render would
then silently block a legitimate downgrade. The button always fires; the server
always decides; the dialog explains. Same principle as "client validation is a
courtesy — the API is authoritative".

`toastErrors` may stay on: 409 is never toasted by the foundation, so it lands
inline where the user is acting.

---

## 5. `POST /v1/billing/portal`

```jsonc
// Request
{}                                  // no fields accepted
// 201
{ "portal_url": "https://billing.stripe.com/p/session/…" }
```

Opens the plain "manage payment method & invoices" portal. Navigate with a full
page load.

| Status | `code` | When | `details` |
|---|---|---|---|
| 409 | `CONFLICT` | the org never went through Checkout | `{"issue":"no_stripe_customer"}` |
| 403 | `FORBIDDEN` | not admin | `{"required_roles":["admin"]}` |
| 429 / 503 | as §4 | | |

Hide the button when `has_stripe_customer` is `false`; the 409 is defence in
depth, not the primary UX.

> Note for whoever configures the Stripe account: the Portal configuration used
> here **must have `subscription_update` disabled**. Plan changes may only happen
> through `POST /billing/checkout`, which is where the downgrade guard lives.
> Cancellation stays enabled — cancelling reverts to Free with data retained.

---

## 6. Grace-period states — what each means for the UI

There are three states on the wire (`status`) and **four** UI states, because
`past_due` splits on the clock. That split is not a database value; it is
`grace_ends_at` compared against now.

| UI state | Condition | Limits in force | Writes | What to render |
|---|---|---|---|---|
| **Active** | `status === "active"` | the paid plan's | yes | Normal page. Badge tone `success`. |
| **Cancelling** | `status === "active" && cancel_at_period_end` | the paid plan's, until `current_period_end` | yes | "Cancels on {date}" instead of "Renews on {date}". Offer re-subscribe via the plan picker. |
| **Past due — in grace** | `status === "past_due"` and `grace_ends_at` is in the future | **still the paid plan's** — deliberately | yes | Warning banner **on every page** (already mounted in the shell). Copy: "Payment failed… your organization becomes read-only in N days." N from `grace_ends_at`. |
| **Past due — expired** | `status === "past_due"` and `grace_ends_at` is in the past | still the paid plan's | **no** (403 `org_read_only` on every mutation outside `/billing*` and `/auth*`) | Same banner, different copy: *"Your organization is read-only until payment is updated. Existing data is safe and still readable."* The "in 7 days" copy is factually wrong once it already has. |
| **Canceled** | `status === "canceled"` | **Free** | yes, until a Free limit is hit | Plan shows Free. Existing data is **retained and editable**; creating past the Free ceiling returns 402. `current_period_end` is `null`. |

Rules worth stating explicitly, because they are easy to get backwards:

1. **`past_due` never changes the plan.** The org paid for the current period and
   is being given a chance to fix its card. Do not render Free limits during
   grace.
2. **The grace clock does not restart on repeated failures.** Stripe retries a
   failed invoice several times over ~two weeks; `past_due_since` is set on the
   *first* one and stays put.
3. **Recovery clears the clock.** After a successful payment, `status` returns to
   `active`, `past_due_since` and `grace_ends_at` are `null`, and writes resume.
4. **Cancellation destroys nothing.** Data is retained; only creation past the
   Free limits is blocked.

### The banner

`components/shell/past-due-banner.tsx` already exists and is already mounted in
`components/shell/app-shell.tsx`. It renders for **every role on every
authenticated page**, which is why the grace clock is on the session probe and
not on `/billing` (a viewer must see the banner; a viewer must never call
`/billing`).

`GET /auth/me` gains one field:

```jsonc
"subscription": {
  "plan": "pro",
  "status": "past_due",
  "current_period_end": "2026-09-01T00:00:00Z",
  "grace_ends_at": "2026-08-19T10:00:00Z"      // NEW — null unless past_due
}
```

Keep the banner `role="status"` (it is present on load, not an interruption) and
keep the `TriangleAlert` icon **plus** the words "Payment failed", so the warning
is never carried by colour alone.

Freshness needs no new machinery: `app/(app)/layout.tsx` is
`export const dynamic = "force-dynamic"` and re-fetches `GET /auth/me` on every
authenticated navigation, so a `router.refresh()` after any billing action
refreshes the banner *and* the sidebar plan badge together.

---

## 7. The post-Checkout polling contract — **read this before building the page**

`success_url` fires the instant Stripe redirects the browser back, which is
routinely **before** `checkout.session.completed` reaches our webhook. If you
render whatever `GET /billing` returns at that moment you will show the user
their *old* plan on the success screen.

Return URLs (built server-side from `APP_BASE_URL`, never from anything the
client sends):

```
success: {APP_BASE_URL}/settings/billing?checkout=success
cancel:  {APP_BASE_URL}/settings/billing?checkout=cancelled
```

Required behaviour on `?checkout=success`:

```
notify.success("Payment received")
router.refresh()                              // banner + sidebar badge
queryClient.invalidateQueries(["billing"])
POLL: while data.plan === planBeforeCheckout, refetch every 1500ms, max 15s
      show "Finalising your upgrade…"  (aria-live="polite")
after 15s → "This is taking a little longer than usual. Refresh in a moment."
```

On `?checkout=cancelled`: `notify.info("Checkout cancelled")`, no refetch, no
state change.

**`session_id` in the URL is display-only and must not be read.** All state
changes come from the signed webhook. A user typing `?checkout=success` into the
address bar gets a toast and a refetch that returns their unchanged plan — no
state is reachable from the query string.

Suggested query key: `["billing"]`. Invalidate it after any return from Stripe.

---

## 8. Error codes summary

| Status | `code` | `details` type | Where |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | **array** `[{field, issue}]` | bad `plan`, unknown body field |
| 401 | `UNAUTHENTICATED` | `null` | no session |
| 403 | `FORBIDDEN` | `{"required_roles":["admin"]}` | manager/viewer |
| 404 | `NOT_FOUND` | `null` | billing not configured in this environment |
| 409 | `CONFLICT` | **object** | `usage_exceeds_target_plan`, `already_on_plan`, `no_stripe_customer` |
| 429 | `RATE_LIMITED` | `{"retry_after": n}` | 10/min/org |
| 503 | `UNAVAILABLE` | `null` | Stripe unreachable |
| 500 | `INTERNAL` | `{"request_id": "…"}` | message is always "Something went wrong." |

`VALIDATION_ERROR` is **400**, never 422. Cross-tenant access is **404**, never
403 — but note that billing has no path-addressable resources, so this cannot
arise here: the organization always comes from the session, never from the URL
or the body.

Known `issue` strings introduced by this feature:
`unsupported_value` · `usage_exceeds_target_plan` · `already_on_plan` ·
`no_stripe_customer` · `invalid_signature` (webhook only).

---

## 9. Paste-ready TypeScript

`types/billing.ts` — hand-written, snake_case matching the wire exactly,
`| null` where the API says nullable. Reuses `PlanCode` and
`SubscriptionStatus` from `types/api.ts`; do **not** redeclare them.

```ts
import type { PlanCode, SubscriptionStatus } from "@/types/api";

/** limit === null means UNLIMITED — render no progress bar. */
export type UsageEntry = { used: number; limit: number | null };

export type BillingUsage = {
  products: UsageEntry;
  categories: UsageEntry;
  users: UsageEntry;
};

/** GET /v1/billing */
export type BillingSummary = {
  plan: PlanCode;
  status: SubscriptionStatus;              // "active" | "past_due" | "canceled"
  current_period_end: string | null;       // ISO-8601
  cancel_at_period_end: boolean;
  past_due_since: string | null;           // ISO-8601
  grace_ends_at: string | null;            // ISO-8601; null unless past_due
  has_stripe_customer: boolean;
  usage: BillingUsage;
};

/** POST /v1/billing/checkout */
export type CheckoutInput = { plan: Exclude<PlanCode, "free"> };

export type CheckoutMode = "checkout" | "portal_update";
export type CheckoutResponse = { checkout_url: string; mode: CheckoutMode };

/** POST /v1/billing/portal */
export type PortalResponse = { portal_url: string };

/** 409 CONFLICT details when a downgrade is blocked. Read with detailsObject<T>(e). */
export type DowngradeBlockedDetails = {
  issue: "usage_exceeds_target_plan";
  target_plan: PlanCode;
  blocking: { resource: keyof BillingUsage; used: number; limit: number }[];
};

/** 409 CONFLICT details for the two simpler conflicts. */
export type AlreadyOnPlanDetails   = { issue: "already_on_plan"; plan: PlanCode };
export type NoStripeCustomerDetails = { issue: "no_stripe_customer" };

/** Derived UI state. There is no wire field for this — compute it. */
export type BillingUIState =
  | "active"
  | "cancelling"
  | "past_due_grace"
  | "past_due_expired"
  | "canceled";

export function billingUIState(s: BillingSummary, now = new Date()): BillingUIState {
  if (s.status === "canceled") return "canceled";
  if (s.status === "past_due") {
    const ends = s.grace_ends_at ? new Date(s.grace_ends_at) : null;
    return ends && ends.getTime() > now.getTime() ? "past_due_grace" : "past_due_expired";
  }
  return s.cancel_at_period_end ? "cancelling" : "active";
}
```

And one line added to the existing `Session["subscription"]` in `types/api.ts`:

```ts
grace_ends_at: string | null;
```

---

## 10. Suggested component tree (non-binding)

```
app/(app)/settings/billing/page.tsx            "use client"
│  useApiQuery<BillingSummary>(["billing"], "/billing")
│  gate: useCan("admin") — non-admins get <EmptyState>, NOT a guaranteed 403
│
├── <PageHeader title="Billing" description="Your plan, usage and invoices." />
├── <CheckoutReturnNotice />          ← ?checkout=success|cancelled, §7
├── <PlanSummaryCard>                 plan label · <StatusBadge> · renewal/cancel date
├── <UsageSection>  └── <UsageBar resource used limit /> ×3
├── <PlanPicker plans={PLANS} current={plan}>
│      "Current plan" | "Upgrade" | "Downgrade"  (never a disabled mystery button)
├── <ManagePaymentButton />           hidden when !has_stripe_customer
└── <DowngradeBlockedDialog />        opened from the 409 details
```

`UsageBar` accessibility, which is the design here:

1. Label + `.tabular` value: **"Products — 342 of 1,000"**. Unlimited renders
   **"Categories — 18 used · Unlimited"** and **no bar**.
2. Track: `role="progressbar"`, `aria-valuenow={used}`, `aria-valuemin={0}`,
   `aria-valuemax={limit}`, `aria-label="Products usage"`,
   `aria-valuetext="342 of 1,000 products"`.
3. At **≥80%**: `<StatusBadge tone="warning">Near limit</StatusBadge>`.
   At **≥100%**: `<StatusBadge tone="destructive">At limit</StatusBadge>`.

Status is never colour alone: the fill colour changes **and** a badge with an
icon and a word appears **and** the numeric text is always present. Use the
`bg-primary` / `bg-warning` / `bg-destructive` tokens — no colour literals. All
limits come from `lib/plans.ts`; **no limit is ever hardcoded.**

`/settings/layout.tsx` and `/settings/page.tsx` are created by this feature as
the minimum viable settings frame — a `<nav>` of sub-sections filtered by
`useCan(...)`, with the sub-nav array as a single exported const at the top of
`layout.tsx`. The team feature should **extend that array**, not fork the layout.

---

## 11. Divergences from `billing-design.md`

All additive; none changes a documented column or an existing response field.

1. **One `SECURITY DEFINER` function, not two.** Only `billing_org_for_customer`
   ships. The hourly reconciler takes its work list from **Stripe**
   (`subscription.List`) instead of from an untenanted database sweep, which
   removes the need for `billing_orgs_to_reconcile` entirely and also catches
   subscriptions we never recorded. The security review is written into
   `migrations/0006_billing_events.sql` §5.
2. **`has_stripe_customer` added to `GET /billing`.** The design told the
   frontend to hide the Portal button "when no Stripe customer exists" but
   returned nothing to decide that from, while also (correctly) forbidding
   `stripe_customer_id` on the wire. This boolean is the minimum disclosure that
   makes the documented behaviour implementable.
3. **`billing_events` prunes inside the tenant transaction** (rows older than 90
   days for the org being written), rather than in an untenanted reconciler
   sweep. Same bound on growth, no extra privilege.
4. **Webhook verification uses `ConstructEventWithOptions` with
   `IgnoreAPIVersionMismatch: true`** and a 300 s tolerance, not
   `ConstructEventWithTolerance`. Signature verification is unchanged and still
   unconditional; only the SDK's *API-version* check is relaxed, because the
   event body is a trigger and is never deserialized for state — and an
   account-level Stripe API-version bump must not take the money path offline
   until an SDK upgrade ships.
5. **Stripe configuration is optional at boot.** An empty `STRIPE_SECRET_KEY`
   leaves all four routes unmounted (404), exactly as an empty `S3_BUCKET`
   disables media. When it *is* set, the webhook secret and both price ids are
   required and validated at startup, and a non-`sk_test_` key is refused
   outside production.
6. **No `lock:billing:{org}:session` Redis lock.** The 10/min/org limiter covers
   the abuse case, and a double-clicked Upgrade that mints two Checkout Sessions
   is harmless — only one can be completed. The lock added a failure mode
   (Redis down) in front of the money path for no correctness gain.
7. **`GET /auth/me` gains `subscription.grace_ends_at`** — approved
   cross-feature edit. The grace constant is pinned from the same configuration
   value `web.Tenant` uses, in `server.New`.
8. **Downgrade-blocked is 409, not 402** (§4), as designed.
9. **`POST /billing/checkout` may return a Billing Portal URL** when a live
   subscription exists; the field name stays `checkout_url` and `mode`
   disambiguates.

---

## 12. Test coverage backing this contract

| ID | Assertion |
|---|---|
| **BIL-T01** | Free org at its 50-product ceiling: `plan.CheckLimit` returns 402; the recorded `checkout.session.completed` fixture is posted with a stubbed `GetSubscription`; `plan.CheckLimit` then permits immediately, with no cache flush. Starter→Pro then goes through the `portal_update` branch and makes **no** Checkout Session. |
| **BIL-T02** | 1,240 products on Pro → `POST /checkout {plan:"starter"}` → 409 `blocking:[{products,1240,1000}]` and **zero Stripe calls**. Archive 300 → 201. |
| **BIL-T03** | (a) missing / garbage / wrong-secret / stale / mutated-body signatures → 400 `[{field:"signature",issue:"invalid_signature"}]`, `billing_events` unchanged, `subscriptions` byte-identical, zero Stripe calls. (b) the same event delivered three times → 200 each, **one** ledger row, **one** `activity_logs` entry. (c) eight concurrent deliveries of one event → all 200, one row, one log entry. |
| **BIL-T04** | `invoice.payment_failed` → `past_due` + clock set, plan unchanged; four days later a second failure leaves `past_due_since` **unchanged**; `grace_ends_at` agrees between `GET /billing` and `GET /auth/me`; past the window `POST /products` → 403 `org_read_only` while `GET /products` → 200 and `POST /billing/portal` → 201; recovery → `active`, clock `null`, writes restored. |
| **BIL-T05** | `GET /billing` usage == `plan.Usage` == a direct `count(*)`, before and after archiving. Unlimited renders as `null`. |
| RBAC | manager and viewer → 403 with `required_roles:["admin"]` on all three routes. |
| Cross-tenant | Org A's admin obtains sessions only for org A's customer/subscription; org B's projection is untouched. A webhook whose metadata claims org A while its customer belongs to org B is **not applied**, records no ledger row, and returns 200. |
| Isolation | `billing_events` is in `testutil.TenantTables` and seeded per org, so ISO-T01…T07 cover it. Additionally, `billing_org_for_customer` called from an org A context returns org B's id **and still yields zero readable rows** — proving it is a resolver, not a data leak. |
| Route shape | `GET` on the webhook path does not reach the handler; there is no wildcard beneath it; an unsigned POST with no cookies, Origin or CSRF header reaches **verification** (400), never 401/403. |
| Reconcile | With every webhook lost, one sweep converges the projection onto Stripe, reports drift, and writes **no** ledger row; a second sweep reports no drift. An unmappable subscription is skipped, not applied. |
