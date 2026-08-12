# `billing` — Feature Design

**Status:** Design. Wave 3. Extends a green codebase — 5 features shipped.
**Owns:** `billing/` (Go), `migrations/0006_billing_events.sql`, `app/(app)/settings/billing/` (web).
**Builds on:** `docs/design/auth-tenancy-contract.md` (authoritative), `docs/design/frontend-foundation-contract.md` (authoritative).
**Traceability:** docs/03 §8 · docs/04 §8 · docs/01 §4.7, §9 · docs/02 §3.2 · docs/05 §4.9 (BIL-T01…T05), §7, §11.

> This feature owns **plan state**. It does not own plan *enforcement* (`plan.CheckLimit`),
> plan *limits* (`plan/plans.json`), the read-only *guard* (`web.ReadOnlyGuard`), or the
> 402 *modal*. All four already exist and are consumed, not reimplemented.

---

## 1. The one decision everything else follows from

**Stripe is the source of truth for the subscription lifecycle. The `subscriptions` row is a
projection of it, and is the source of truth for what the application enforces right now.**

Concretely:

| Question | Answered by |
|---|---|
| Has this org paid? What is its subscription status, period end, price? | **Stripe** |
| What limits does `plan.CheckLimit` apply on this request? | **`subscriptions.plan`** (local) |
| When did the grace clock start? | **`subscriptions.past_due_since`** (local — Stripe has no such concept) |
| What does a plan cost / allow? | **`plan/plans.json`** (neither) |

Two consequences that shape the whole implementation:

1. **A webhook event is a trigger, not a payload.** After verifying the signature and
   deduplicating, the handler *re-fetches* the authoritative object from the Stripe API and
   writes that. It never trusts the numbers embedded in the event body for state.
   This collapses three otherwise-separate problems into one code path:
   - **out-of-order delivery** (Stripe guarantees none) — irrelevant, we always write current truth;
   - **replay of a stale-but-valid body** — irrelevant, same;
   - **reconciliation** — the hourly cron calls the *same* `ApplySubscription(orgID, stripeSub)`
     the webhook calls. There is no second write path to keep in sync, which is the usual way
     reconciliation jobs rot.

   Cost: one extra Stripe API call per event. Accepted. Failure of that call returns 500 and
   Stripe retries — see §5.4.

2. **We never write to Stripe from the reconciler.** Drift is corrected locally and logged.
   A reconciler that pushes to Stripe is a reconciler that can double-charge.

---

## 2. API surface

Base `/v1`. Mounted per the auth contract §4. `details` is an **array** `[{field,issue}]` for
`VALIDATION_ERROR`; an **object** for 409 and 402.

| Method | Path | Auth | Role | CSRF | Rate limit |
|---|---|---|---|---|---|
| GET | `/billing` | session | **admin** | no | 100/min/user |
| POST | `/billing/checkout` | session | **admin** | yes | 100/min/user **+ 10/min/org** |
| POST | `/billing/portal` | session | **admin** | yes | 100/min/user **+ 10/min/org** |
| POST | `/billing/webhooks/stripe` | **none** (signature) | — | **no** | **none** — see §5.1 |

Manager and viewer get **403 `FORBIDDEN` `{required_roles:["admin"]}`** on the first three
(docs/01 §3.2, auth contract §4 RBAC matrix). `web.ReadOnlyGuard` is **not** mounted on
`/billing*` — a past-due org must be able to pay its way out.

### 2.1 `GET /billing` — 200

```jsonc
{
  "plan": "starter",                          // plan_code
  "status": "active",                         // active | past_due | canceled
  "current_period_end": "2026-09-01T00:00:00Z",  // null on Free / never subscribed
  "cancel_at_period_end": false,              // ADDITIVE — see below
  "past_due_since": null,                     // ADDITIVE
  "grace_ends_at": null,                      // ADDITIVE — past_due_since + 7d, else null
  "usage": {
    "products":   { "used": 342, "limit": 1000 },
    "categories": { "used": 18,  "limit": null },   // null = unlimited
    "users":      { "used": 2,   "limit": 3 }
  }
}
```

`usage` comes verbatim from `plan.Usage(ctx, tx)` (auth contract §5) — the shared counting
seam, not a second `count(*)`. See §8.

Three fields beyond docs/03 §8, each earning its place:

- **`cancel_at_period_end`** — a user can cancel in the Customer Portal. Without this the page
  says "renews 1 Sep" for a subscription that will not renew, which is a factually wrong
  statement about money.
- **`past_due_since` / `grace_ends_at`** — docs/04 §8 requires a 7-day grace countdown. The
  page cannot render "read-only in 3 days" without the clock. `grace_ends_at` is computed
  server-side so the grace constant lives in exactly one place (`web.TenantConfig.PastDueGrace`),
  not duplicated in TypeScript.

**Never returned:** `stripe_customer_id`, `stripe_subscription_id`, `stripe_price_id`. They are
internal correlation keys; the browser has no use for them and they are useful to an attacker
probing the Stripe account.

### 2.2 `POST /billing/checkout`

```jsonc
// Request — this is the ENTIRE accepted body. `web.Decode` rejects unknown fields.
{ "plan": "pro" }

// 201
{ "checkout_url": "https://checkout.stripe.com/c/pay/cs_test_…",
  "mode": "checkout" }          // ADDITIVE: "checkout" | "portal_update"
```

`plan` ∈ `{starter, pro}`. **`free` is rejected** — `400 [{field:"plan", issue:"unsupported_value"}]`.
Downgrading to Free means cancelling, which is a Portal action (§4.3).

**The request contains no price, no amount, no customer id, no org id, and no return URL.**
This is the price-tampering defence, stated as a rule rather than a validation: there is nothing
in the body to tamper *with*. `plan` → Stripe price id happens server-side through a map loaded
from the environment (§6.2). Success/cancel URLs are built from `APP_BASE_URL` config.

Two internal branches, one response shape:

| Precondition | Stripe surface | `mode` |
|---|---|---|
| `stripe_subscription_id IS NULL` (Free, or previously canceled) | Checkout Session, `mode=subscription` | `checkout` |
| `stripe_subscription_id IS NOT NULL` (already paying) | Billing Portal session with `flow_data.type=subscription_update_confirm` for the target price | `portal_update` |

Creating a *second* Checkout Session for an org that already has a live subscription would
create a second subscription and double-bill. The branch is not a convenience.

Errors:

| Status | Code | When | `details` |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | bad/absent plan, `plan: "free"` | `[{field:"plan", issue:"unsupported_value"}]` |
| **409** | `CONFLICT` | **current usage exceeds the target plan** | object, below |
| 409 | `CONFLICT` | target plan == current plan | `{issue:"already_on_plan", plan:"pro"}` |
| 403 | `FORBIDDEN` | not admin | `{required_roles:["admin"]}` |
| 429 | `RATE_LIMITED` | 10/min/org tripped | `{retry_after}` |
| 503 | `UNAVAILABLE` | Stripe API unreachable | `null` |

The downgrade block (BIL-T02, docs/04 §8):

```jsonc
// 409
{ "error": {
    "code": "CONFLICT",
    "message": "Your current usage exceeds the Starter plan.",
    "details": {
      "issue": "usage_exceeds_target_plan",
      "target_plan": "starter",
      "blocking": [
        { "resource": "products", "used": 1240, "limit": 1000 }
      ]
    } } }
```

**Deliberately 409, not 402.** A 402 is routed by `lib/api.ts` straight into the shared upgrade
modal — which would tell a user trying to *spend less* to spend more. It is also semantically
wrong: nothing was created, no quota was consumed. 409 with an object `details` is exactly the
shape the API conventions reserve for a business conflict, and the frontend opens its own
blocking dialog from it (§9.3). `blocking` is an array because a Pro→Free-adjacent move can
exceed on products *and* users at once, and the modal must name all of them.

### 2.3 `POST /billing/portal`

```jsonc
// Request
{}                                            // no body fields accepted
// 201
{ "portal_url": "https://billing.stripe.com/p/session/…" }
```

`409 {issue:"no_stripe_customer"}` if the org never went through Checkout — there is nothing to
manage. The frontend hides the button in that case; the 409 is the defence in depth.

### 2.4 `POST /billing/webhooks/stripe`

Request body is the raw Stripe event. Headers: `Stripe-Signature`.

| Status | When | Body |
|---|---|---|
| 200 | applied, **or duplicate, or unhandled type, or unresolvable customer** | `{"received": true}` |
| 400 | missing/invalid signature, body over cap, unparseable JSON | error envelope, `[{field:"signature", issue:"invalid_signature"}]` |
| 500 | DB write failed, or Stripe re-fetch failed | error envelope |

A 200 on "unresolvable customer" is intentional: a 4xx makes Stripe retry for three days and
then alert, and a customer we cannot map will never become mappable. It is logged and metered
instead (§6.3).

---

## 3. Data model — `migrations/0006_billing_events.sql`

Migration 0005 is import/export's. 0007 is reserved for team. This file adds one table, two
`SECURITY DEFINER` functions, and three additive columns on `subscriptions`.

### 3.1 The idempotency table

```sql
CREATE TABLE billing_events (
  event_id          text PRIMARY KEY,                 -- Stripe's "evt_…" — THE idempotency key
  organization_id   uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  type              text NOT NULL,                    -- "customer.subscription.updated"
  stripe_created_at timestamptz NOT NULL,             -- event.created
  payload_digest    text NOT NULL,                    -- sha256 hex of the raw body
  applied_plan      plan_code,                        -- what we wrote, for drift forensics
  applied_status    subscription_status,
  received_at       timestamptz NOT NULL DEFAULT now(),
  UNIQUE (event_id)                                   -- redundant with PK; states the intent
);

CREATE INDEX idx_billing_events_org ON billing_events (organization_id, received_at DESC);
CREATE INDEX idx_billing_events_org_key ON billing_events (organization_id);

-- RLS template, verbatim from auth contract §8.
ALTER TABLE billing_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing_events FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON billing_events
  FOR ALL TO app_rw
  USING      (organization_id = (SELECT app_current_org()))
  WITH CHECK (organization_id = (SELECT app_current_org()));
GRANT SELECT, INSERT, DELETE ON billing_events TO app_rw;
```

Notes on the shape:

- **`payload_digest`, not the payload.** Storing the raw event body would put customer email,
  billing address, and card metadata in our database for no operational gain. The digest is
  enough to prove "the same event id arrived with different content", which is the only forensic
  question the body would answer.
- **No `status` column.** A row exists if and only if the event was applied — because the insert
  and the state change are the *same transaction* (§5.3). A `status='failed'` row would be a lie:
  the transaction that would have written it was rolled back.
- **No `UPDATE` grant.** Rows are insert-once, delete-on-prune. Nothing may rewrite history.
- `text` for `event_id` rather than a synthetic key: Stripe's id *is* the natural key and making
  it the PK is what makes `ON CONFLICT DO NOTHING` the whole dedupe mechanism.

**Retention:** the reconcile job prunes `received_at < now() - interval '90 days'`. Bounded
growth without a separate cron.

**Isolation-suite obligation** (auth contract §8): append `"billing_events"` to
`testutil.TenantTables` and seed at least one row per org in the billing fixture, otherwise the
ISO-T06 probe is vacuous.

### 3.2 Additive columns on `subscriptions`

```sql
ALTER TABLE subscriptions
  ADD COLUMN cancel_at_period_end boolean NOT NULL DEFAULT false,
  ADD COLUMN stripe_price_id      text,
  ADD COLUMN last_synced_at       timestamptz;

CREATE INDEX idx_subscriptions_sync
  ON subscriptions (last_synced_at NULLS FIRST)
  WHERE stripe_subscription_id IS NOT NULL;
```

- `cancel_at_period_end` — §2.1.
- `stripe_price_id` — the drift detector. `plan` is our enum; `stripe_price_id` is what Stripe
  is actually billing. When they disagree, Stripe wins and we log it. Without this column
  "Stripe and the DB disagree" is undetectable rather than merely unhandled.
- `last_synced_at` — drives the reconcile sweep, and is the partial index's payload. The index
  is partial because Free orgs (the majority) have no Stripe subscription and must never be
  swept.

`plan`, `status`, `stripe_customer_id`, `stripe_subscription_id`, `current_period_end` and
`past_due_since` **already exist** (0001). No documented column changes.

### 3.3 Two `SECURITY DEFINER` functions — **RAISED FOR SECURITY REVIEW**

The auth contract §8 states there are exactly four `SECURITY DEFINER` functions and that
**"adding a fifth requires a security review — do not add one without raising it."**
Billing needs two, for the same structural reason the existing four exist: **the webhook and the
reconciler have no tenant context, by construction.**

The webhook arrives with no session, no cookie, and no org. Its only identifier is a Stripe
customer id. `app_rw` is `NOBYPASSRLS` and `subscriptions` is `FORCE ROW LEVEL SECURITY`, so
`SELECT organization_id FROM subscriptions WHERE stripe_customer_id = $1` with
`app.current_org` unset returns **zero rows**. There is no query that gets us out of this from
inside RLS; the lookup is inherently cross-tenant, exactly like `list_user_organizations`.

```sql
-- 5th. Resolve the tenant for a Stripe-signature-verified customer id.
CREATE FUNCTION billing_org_for_customer(p_customer_id text)
RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
  SELECT organization_id FROM subscriptions WHERE stripe_customer_id = p_customer_id;
$$;

-- 6th. The reconcile sweep's work list.
CREATE FUNCTION billing_orgs_to_reconcile(p_before timestamptz, p_limit int)
RETURNS TABLE (organization_id uuid, stripe_subscription_id text)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
  SELECT s.organization_id, s.stripe_subscription_id
  FROM subscriptions s
  WHERE s.stripe_subscription_id IS NOT NULL
    AND (s.last_synced_at IS NULL OR s.last_synced_at < p_before)
  ORDER BY s.last_synced_at NULLS FIRST
  LIMIT least(greatest(p_limit, 1), 500);
$$;

ALTER FUNCTION billing_org_for_customer(text)              OWNER TO app_definer;
ALTER FUNCTION billing_orgs_to_reconcile(timestamptz, int) OWNER TO app_definer;
REVOKE ALL ON FUNCTION billing_org_for_customer(text)              FROM PUBLIC;
REVOKE ALL ON FUNCTION billing_orgs_to_reconcile(timestamptz, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION billing_org_for_customer(text)              TO app_rw;
GRANT EXECUTE ON FUNCTION billing_orgs_to_reconcile(timestamptz, int) TO app_rw;
```

Both match the shape the contract approves of: **an exact key the caller has already proven
possession of, a bounded result, `EXECUTE` to `app_rw` only, pinned `search_path`.**
`billing_org_for_customer` returns a single uuid and leaks nothing about any other org even if
called with a guessed customer id (Stripe ids are 24+ random chars; a wrong guess returns NULL).
`billing_orgs_to_reconcile` returns no tenant *data*, only the ids the sweep must visit, capped
at 500 per call.

**Rejected alternative:** a non-RLS `stripe_customers(stripe_customer_id, organization_id)`
mapping table, on the precedent of `users`/`refresh_tokens`. Rejected because it duplicates
state that already lives on `subscriptions` (two rows to keep in sync = a drift bug waiting), and
because *any* `app_rw` connection in *any* tenant context could then read the full org-id ↔
customer-id map — a strictly larger disclosure surface than a function that answers one key at
a time.

**Also rejected:** widening the `subscriptions` policy with `OR current_setting('app.webhook',true) = 'on'`.
A tenant predicate that can be turned off by a session variable is not a tenant predicate.

---

## 4. Stripe integration surface

### 4.1 What we ask Stripe to do

| Operation | Stripe call | Called from |
|---|---|---|
| Start a new paid subscription | `checkout.Session.New` (`mode=subscription`) | `POST /billing/checkout`, no existing sub |
| Change an existing subscription's plan | `billingportal.Session.New` + `flow_data.subscription_update_confirm` | `POST /billing/checkout`, existing sub |
| Payment method / invoices / cancel | `billingportal.Session.New` (plain) | `POST /billing/portal` |
| Read authoritative subscription state | `subscription.Get` | webhook + reconciler |
| Read a completed checkout session | `checkout.Session.Get` | webhook (`checkout.session.completed`) |

Checkout Session parameters that matter:

```
mode                        = subscription
line_items                  = [{ price: <priceIDFor(plan)>, quantity: 1 }]
customer                    = <stored stripe_customer_id>  OR  customer_email = <admin email>
client_reference_id         = <organization_id>            ← tenant bootstrap, see §5.2
subscription_data.metadata  = { organization_id: <uuid>, plan: <code> }
metadata                    = { organization_id: <uuid>, plan: <code> }
success_url                 = {APP_BASE_URL}/settings/billing?checkout=success
cancel_url                  = {APP_BASE_URL}/settings/billing?checkout=cancelled
allow_promotion_codes       = false
```

`subscription_data.metadata.organization_id` is the load-bearing one: it rides along onto the
Subscription object, so every later `customer.subscription.*` event carries its own tenant
without a database lookup. `billing_org_for_customer` is the **fallback**, used when metadata is
absent (subscriptions created by hand in the Stripe dashboard, or before this design shipped).

### 4.2 Portal configuration — a security control, not a setting

The Stripe Billing Portal configuration must have **`subscription_update` disabled** on the
default configuration used by `POST /billing/portal`. Only the deep-linked
`flow_data.subscription_update_confirm` session created by `POST /billing/checkout` — which has
already passed our downgrade guard — may change the plan.

If this is left enabled, a user reaches the portal via "Manage payment & invoices" and downgrades
there, walking straight past BIL-T02. **This configuration is part of the feature and belongs in
the environment setup checklist**, not in a runbook nobody reads.

`customer_update` (payment method, billing address) and `invoice_history` stay enabled.
**Cancellation stays enabled** — cancelling is always permitted, because per spec it reverts to
Free with data retained and creation blocked past Free limits. That is a valid, non-destructive
end state; blocking it would trap users in a paid plan.

**Belt and braces:** if a plan change lands via any path we did not gate, the webhook applies it
regardless (Stripe is truth) and the org simply becomes over-limit. `plan.CheckLimit` then blocks
*creation* while all existing data stays readable and editable. No data is destroyed by an
ungated downgrade — the worst case is a degraded but coherent state. That property is why
"Stripe wins" is safe to hold as an absolute rule.

### 4.3 Plan ↔ price mapping

`plans.json` **must not** contain Stripe price ids. It is byte-mirrored into the public web app
and rendered by the landing page; price ids are environment-specific (test vs live) and are
account metadata, not product truth. Introducing them there would also make the mirror
environment-dependent and break `TestWebMirrorIsIdentical`.

Instead, `internal/config`:

```
STRIPE_SECRET_KEY        (required, no default; sk_test_… in every non-prod env)
STRIPE_WEBHOOK_SECRET    (required, no default; comma-separated list to allow rotation)
STRIPE_PRICE_STARTER     (required)
STRIPE_PRICE_PRO         (required)
APP_BASE_URL             (required; the ONLY source of Stripe return URLs)
```

`billing.PriceMap` is `map[plan.Code]string`, built at startup, and **validated at startup**:
every non-free plan in `plan.All()` must have a price id, or the process refuses to boot. A
missing price id discovered at 2am during a checkout is a worse failure than a failed deploy.
The reverse map (`priceID → plan.Code`) is what turns a Stripe subscription back into our enum.

---

## 5. Webhook handling

### 5.1 How the route bypasses the middleware chain without opening a hole

It is registered as a **separate route, outside the authenticated group** — not as an exemption
inside any middleware.

```go
r.Route("/v1", func(r chi.Router) {
    // public, unauthenticated, no CSRF — registered on its own
    r.Post("/billing/webhooks/stripe", billingHandler.StripeWebhook)

    r.Group(func(r chi.Router) {            // the authenticated group, unchanged
        r.Use(web.Authenticate(codec, store.Epoch))
        r.Use(web.RateLimitUser(limiter, cfg.RateLimitUser))
        r.Use(web.CSRF(cfg.AllowedOrigins))
        r.Use(web.Tenant(pool, web.TenantConfig{PastDueGrace: cfg.PastDueGrace}))

        r.With(web.RequireRole(web.RoleAdmin)).Get("/billing",           billingHandler.Get)
        r.With(web.RequireRole(web.RoleAdmin)).Post("/billing/checkout", billingHandler.Checkout)
        r.With(web.RequireRole(web.RoleAdmin)).Post("/billing/portal",   billingHandler.Portal)
    })
})
```

Why this is safe, stated precisely:

1. **There is no bypass predicate.** Nowhere does any middleware contain
   `if strings.HasPrefix(path, "/billing/webhooks")`. That pattern is the classic auth-bypass
   bug class: it can be defeated by `//billing/webhooks/stripe`, `/billing/webhooks/../webhooks/stripe`,
   `%2f` encoding, a trailing `;`, or a case difference, because the router and the string check
   normalise differently. Here, chi's route table is the only thing deciding, and the router's
   own normalisation is what selects the handler — the same normalisation for everyone.
2. **The exempt route is one exact path with one exact method.** `GET /billing/webhooks/stripe`
   404s. There is no wildcard, no `/billing/webhooks/*`.
3. **Verification is unconditional and first.** The handler's first statement after reading the
   body is `webhook.ConstructEventWithTolerance(...)`. There is no branch that skips it — not
   for `APP_ENV=development`, not for a "test mode" flag. An unverified request never reaches a
   database call.
4. **Tenant comes from the signed payload only.** The handler uses
   `db.WithTenantTxAs(ctx, pool, orgID, uuid.Nil, ...)` with `orgID` derived from the *verified*
   event (§5.2). No header, query param, or unsigned body field influences it. Because
   `WithTenantTxAs` sets `app.current_org` the same way the HTTP path does, RLS is enforced on
   the webhook's writes identically to a normal request.
5. **CSRF is irrelevant here and its absence is not a hole.** CSRF protects *cookie-authenticated*
   requests. This route ignores cookies entirely; an attacker's browser forging a request to it
   gains nothing because the request would fail signature verification. Adding CSRF would only
   break Stripe.
6. **No rate limiter — deliberately.** `web.RateLimitIP` **fails closed** (auth contract §4). A
   Redis blip would therefore drop legitimate payment events, and a dropped
   `invoice.payment_failed` means an org silently keeps paid limits it is not paying for.
   The cost of not limiting is bounded: an unsigned flood costs one HMAC comparison and zero
   database work, and the body is capped. The route instead gets `http.MaxBytesReader` at
   **256 KiB** and a **10s** handler timeout. *Volumetric* protection belongs at the edge/WAF,
   not in a fail-closed limiter in front of the money path.

### 5.2 Resolving the tenant from an event

In order; the first that yields a uuid wins.

| Source | Available on | Note |
|---|---|---|
| `event.data.object.metadata.organization_id` | subscription, session | set by us at creation (§4.1) |
| `event.data.object.client_reference_id` | `checkout.session.completed` | **the bootstrap** — the only event that can arrive before `stripe_customer_id` is stored |
| `billing_org_for_customer(customer_id)` | everything with a customer | fallback (§3.3) |

**Cross-check, always.** If both metadata and the stored customer resolve, they must agree. A
mismatch means either a Stripe-side data error or an attempt to bind another org's customer;
the event is **not applied**, is logged at error with both org ids, and returns **200** (retrying
will not fix a mismatch). This is the check that stops "org A's admin causes a write to org B".

If nothing resolves: log `billing_webhook_unresolved_customer` with the event id and type,
return 200.

### 5.3 The idempotency mechanism (BIL-T03)

One transaction, marker first:

```
db.WithTenantTxAs(ctx, pool, orgID, uuid.Nil, func(tx) {
    INSERT INTO billing_events (event_id, organization_id, type, stripe_created_at, payload_digest)
    VALUES ($1,…) ON CONFLICT (event_id) DO NOTHING
    RETURNING event_id
    -- 0 rows  -> duplicate. Return a sentinel; the tx commits having done nothing. 200.
    -- 1 row   -> first delivery. Continue.

    <fetch already done, before the tx — see below>
    UPDATE subscriptions SET … WHERE organization_id = app_current_org()
    UPDATE billing_events SET applied_plan=…, applied_status=… WHERE event_id = $1
})
```

Why marker-and-apply must be **atomic and in this order**:

- *Mark, then apply in a second transaction*: a crash between them permanently loses the event —
  Stripe's retry sees the marker and skips. This is the common bug.
- *Apply, then mark*: a crash between them re-applies on retry. Harmless here (writes are
  idempotent by construction) but it leaves no audit row and makes duplicate detection untestable.
- *One transaction*: a crash rolls back **both**, so Stripe's retry reprocesses cleanly. Two
  concurrent deliveries of the same event serialise on the unique index — the second blocks,
  then gets `DO NOTHING` → zero rows → 200. No advisory lock needed; the PK *is* the lock.

The Stripe **re-fetch happens before opening the transaction**, not inside it. A network call
inside a transaction holds a pooled connection open for a Stripe round-trip and can trip
`idle_in_transaction_session_timeout` (30s on `app_rw`). Consequence: a duplicate event costs one
wasted Stripe read. Accepted — correctness over one API call.

`applied_plan`/`applied_status` are written by the same transaction, so the audit row can never
claim a state that was rolled back.

### 5.4 Per-event handling

| Event | Action |
|---|---|
| `checkout.session.completed` | Ignore unless `mode=subscription` **and** `payment_status ∈ {paid, no_payment_required}`. Store `stripe_customer_id`. Fetch `subscription.Get(session.subscription)` → `ApplySubscription`. |
| `customer.subscription.updated` | Fetch `subscription.Get(id)` → `ApplySubscription`. Covers plan change, renewal, recovery from past_due, and `cancel_at_period_end` toggles. |
| `customer.subscription.deleted` | `ApplyCanceled` (§7). No fetch needed — deletion is terminal and unambiguous. |
| `invoice.payment_failed` | Fetch the subscription; `ApplySubscription` maps its status. Not trusted to set `past_due` on its own — Stripe may already have retried successfully by the time we process it, in which case `ApplySubscription` correctly leaves the org active. |
| anything else | 200, no work. |

**`ApplySubscription(orgID, stripeSub)` is the single write path.** It is called by the webhook,
by the reconciler, and by nothing else. It is a pure function of `(orgID, stripeSub, currentRow)`,
which is what makes it safe to call repeatedly, in any order, from any source.

Failure modes:

| Failure | Response | Recovery |
|---|---|---|
| Signature invalid / body too large / unparseable | **400**, zero DB statements executed | none needed |
| Stripe re-fetch fails (network, 5xx) | **500** | Stripe retries with backoff for 3 days; reconciler catches it within the hour regardless |
| DB write fails | **500**, tx rolled back including the marker | as above |
| Handler panics | `web.Recoverer` → 500, tx rolled back | as above |

The reconciler is the real safety net: even if every webhook for an org is lost (TDD §9's
"Stripe webhook loss"), the org converges within one sweep interval.

### 5.5 Reconciliation

An asynq periodic task, hourly, in `cmd/worker`:

```
for orgID, subID := range billing_orgs_to_reconcile(now-2h, 200):
    stripeSub := subscription.Get(subID)          // authoritative
    before    := load subscriptions row (via WithTenantTxAs)
    ApplySubscription(orgID, stripeSub)           // same function as the webhook
    if before differs on {plan, status, current_period_end, stripe_price_id}:
        log.Warn("billing_reconcile_drift", org_id, field, was, now)
        metric billing_reconcile_drift_total{field}++
prune billing_events where received_at < now() - 90 days
```

- Sweeps only orgs with a Stripe subscription and `last_synced_at` older than 2 hours (Stripe's
  own retry window is far shorter, so a 2h lag means the webhook genuinely never landed).
- 200 per run, `ORDER BY last_synced_at NULLS FIRST` — a fair queue, and a bounded Stripe API
  spend per hour.
- **`billing_reconcile_drift_total` is the alert.** A steady non-zero rate means webhooks are
  being lost systematically; a spike on `status` means something is changing subscriptions
  outside our flows. This metric is the answer to "what happens if Stripe and your DB disagree":
  the DB is corrected, and somebody is told.
- Runs `RunAsTenant`-style via `db.WithTenantTxAs` per org — never one giant transaction.

---

## 6. Grace-period state machine

`subscriptions.past_due_since` (already shipped) is the clock. `web.Tenant` already computes
`Identity.ReadOnly = status == 'past_due' && now - past_due_since > PastDueGrace` (7 days), and
`web.ReadOnlyGuard` already returns `403 {issue:"org_read_only"}` on mutations outside
`/billing*` and `/auth*`. **Billing writes the clock; it does not implement the guard.**

### 6.1 States

```
                        checkout completed / sub active
        ┌──────────────────────────────────────────────────────┐
        │                                                      ▼
   ┌─────────┐   invoice failed    ┌──────────────────┐  recovered  ┌─────────┐
   │  FREE   │──── (n/a) ─────▶    │ PAST_DUE (grace) │────────────▶│ ACTIVE  │
   │ plan=   │                     │ ReadOnly = false │             │ paid    │
   │ free    │                     │ paid limits kept │◀────────────│ plan    │
   │ status= │                     └────────┬─────────┘  invoice    └────┬────┘
   │ active  │                              │ 7 days      failed         │
   └────▲────┘                              ▼                            │
        │                        ┌────────────────────┐                  │
        │                        │ PAST_DUE (expired) │   recovered      │
        │                        │ ReadOnly = TRUE    │──────────────────┘
        │                        │ reads OK, no writes│
        │                        └─────────┬──────────┘
        │      subscription.deleted        │  subscription.deleted
        └──────────────────────────────────┴───────────────────────
                          CANCELED → plan=free, status=canceled
```

"PAST_DUE (grace)" and "PAST_DUE (expired)" are **not two database states** — they are one row
(`status='past_due'`) read through the elapsed-time predicate the foundation already applies.
Adding a third enum value would duplicate a clock that already exists and would require a
scheduled job to flip it. There is no job. Time does the work.

### 6.2 Transition table — exactly what `ApplySubscription` writes

`P` = plan resolved from `stripeSub.Items[0].Price.ID` via the reverse price map.

| Stripe subscription status | `plan` | `status` | `past_due_since` | `current_period_end` |
|---|---|---|---|---|
| `active`, `trialing` | `P` | `active` | **`NULL`** | from Stripe |
| `past_due`, `unpaid` | `P` (unchanged limits) | `past_due` | **`COALESCE(past_due_since, now())`** | from Stripe |
| `incomplete` | unchanged | unchanged | unchanged | unchanged (first payment not settled; wait) |
| `canceled`, `incomplete_expired` | `free` | `canceled` | `NULL` | `NULL` |
| `paused` | `P` | `past_due` | `COALESCE(past_due_since, now())` | from Stripe |

Every write also sets `stripe_price_id`, `cancel_at_period_end`, `last_synced_at = now()`, and
`updated_at` (via the existing trigger).

**Three rules that are easy to get wrong and are the substance of this table:**

1. **`COALESCE(past_due_since, now())` — never `now()`.** Stripe retries a failed invoice up to
   four times over ~two weeks, emitting `invoice.payment_failed` each time. Writing `now()` on
   each one restarts the 7-day clock forever and the org never goes read-only. BIL-T04 must
   assert this with two failures ~4 days apart.
2. **`past_due_since = NULL` on recovery — always.** Forgetting this means the *next* payment
   failure inherits an already-expired clock and the org goes read-only **instantly**, with no
   grace at all. This is the mirror-image bug of (1) and is the one that generates support
   tickets.
3. **`past_due` does not change `plan`.** The org has paid for the current period and is being
   given a chance to fix its card. Dropping them to Free limits during grace would block creation
   immediately, which is precisely what the 7-day grace exists to avoid.

On cancel we set `plan='free'` explicitly, in addition to `plan.For()` already mapping a canceled
subscription to Free. Belt and braces, and it makes `GET /billing`'s usage limits obviously
correct without depending on a mapping the reader has to go look up.

### 6.3 Observability

Structured log fields on every webhook: `event_id`, `event_type`, `org_id`, `outcome`
(`applied|duplicate|unhandled|unresolved|mismatch|rejected`), `request_id`.
**Never logged:** the raw body, customer email, address, or any card field.

Counters: `billing_webhook_total{type,outcome}`, `billing_webhook_signature_invalid_total`,
`billing_reconcile_drift_total{field}`, `billing_plan_change_total{from,to}`,
`billing_downgrade_blocked_total{resource}`.

`billing_webhook_signature_invalid_total` climbing is either a rotated secret we failed to
deploy, or someone probing the endpoint. Both are worth a page.

---

## 7. Go package layout

```
billing/
  handler.go    Get, Checkout, Portal, StripeWebhook           — no SQL, ever
  store.go      Snapshot, PrecheckPlanChange, ApplySubscription,
                ApplyCanceled, LinkCustomer, MarkEvent          — no http.ResponseWriter, ever
  stripe.go     Client interface + live impl + PriceMap         — the ONLY file importing stripe-go
  events.go     verified event -> {orgID, subscriptionID, intent}
  reconcile.go  asynq periodic task
  testdata/     recorded event fixtures (checkout_completed.json, sub_updated_pro.json,
                sub_deleted.json, invoice_payment_failed.json)  — docs/05 §11
migrations/0006_billing_events.sql
```

Dependency direction per the auth contract: `billing → plan, web, db, activity`. Nothing imports
`billing`.

**The one interface.** `stripe.go` defines:

```go
type Client interface {
    CreateCheckoutSession(ctx, CheckoutParams) (url string, err error)
    CreatePortalSession(ctx, PortalParams) (url string, err error)
    GetSubscription(ctx, id string) (Subscription, error)
    GetCheckoutSession(ctx, id string) (CheckoutSession, error)
}
```

The contract's rule 5 says "no interfaces until a second implementation actually exists". A
second implementation *does* exist and is mandatory: docs/05 §11 requires recorded-event fixtures
in integration tests, and the webhook's re-fetch (§1) means tests must stub `GetSubscription`.
The interface is four methods wide, lives inside `billing/`, and is not exported as a shared
abstraction.

`Subscription` is billing's own narrow struct — `{ID, CustomerID, PriceID, Status,
CurrentPeriodEnd, CancelAtPeriodEnd, Metadata}` — not `*stripe.Subscription`. This keeps
`stripe-go`'s types out of `store.go` and out of test fixtures, so a library upgrade touches one
file.

**Activity log:** `activity.Record(ctx, tx, activity.EntityOrganization, orgID, activity.ActionUpdated, diff)`
on every plan or status change, in the same transaction, with
`diff = {plan: {old, new}, status: {old, new}}`. `EntityOrganization` already exists in the 0001
enum — no `ALTER TYPE` needed.

---

## 8. Counts: the shared dependency with the dashboard feature

**The shared counting seam already exists, and it is `plan.Usage` / `plan.RegisterCount`. Neither
of us should build a second counting path — and one of us is about to.**

### 8.1 What billing uses

`GET /billing` calls `plan.Usage(ctx, tx)` (auth contract §5) inside its `WithTenantTx`, and
returns the result verbatim as the `usage` block. It returns
`map[plan.Resource]plan.UsageEntry` = `{used int, limit *int}` for `products`, `categories`,
`users` — exactly the three resources docs/03 §8 specifies, already respecting every
`plan.RegisterCount` override.

The downgrade guard (§2.2) calls the same `plan.Usage` and compares against
`plan.For(target).Limit(r)`.

**Billing therefore needs no new endpoint from dashboard.** What it needs is the inverse.

### 8.2 What billing needs *from* dashboard — the actual ask

> **`GET /dashboard/stats` must derive `totals.products` and `totals.categories` from
> `plan.Usage(ctx, tx)` — or, at minimum, from the same queries registered via
> `plan.RegisterCount` — rather than issuing its own `SELECT count(*) FROM products`.**

This is not a style preference. Per ADR 0017, the products feature **already registered a
soft-delete-aware count override**:

```go
plan.RegisterCount(plan.ResourceProducts, "products",
    `select count(*) from products where deleted_at is null`)
```

A dashboard that runs its own `count(*) FROM products` will include soft-deleted rows. The
dashboard would then say "1,240 products" while the billing usage bar says "1,190" on the same
screen refresh — and **BIL-T05 ("usage bars match actual counts") and DASH-T01 ("stat totals
correct") would both pass their own suites while contradicting each other in production.** That
is the worst class of divergence: two green test suites and a user looking at two different
numbers.

The same argument applies to any future soft delete on categories.

### 8.3 If dashboard exposes counts, this is the shape

If the dashboard owner prefers to own a counts source rather than call `plan.Usage`, the shape
billing can consume is:

```go
// dashboard package, callable in-process from a caller's transaction.
func Counts(ctx context.Context, tx pgx.Tx) (map[plan.Resource]int, error)
```

- **In-process, taking the caller's `pgx.Tx`** — not an HTTP call. Billing must not make an
  internal HTTP request to satisfy `GET /billing`; that adds a hop, a failure mode, and a second
  RLS context to reason about.
- Keys must be `plan.Resource` values (`products`, `categories`, `users`) so the mapping is
  compile-checked, not string-matched.
- It must be the **same** query set `plan.RegisterCount` holds. If dashboard adds a resource,
  it registers it.

### 8.4 Two hard constraints on that dependency

1. **Billing must never read a cached count.** TDD §6 proposes `cache:dash:{org_id}` with a 60s
   TTL for dashboard counts. If the downgrade guard reads a 60s-stale count, a user who just
   deleted 300 products is told they still can't downgrade (annoying), or — worse — a user who
   just imported 300 products is *allowed* to downgrade below their real usage (a correctness
   failure of BIL-T02). The usage bars have the same problem against BIL-T05.
   **`GET /billing` and the downgrade guard are uncached, always, and read inside the request's
   own transaction.** Dashboard may cache freely; it is a dashboard.
2. **The count must be taken inside the same transaction as the decision.** This is already how
   `plan.CheckLimit` works (auth contract §5 accepts a small over-count under concurrency). The
   downgrade guard inherits the same, weaker-still guarantee, and that is fine: a race that lets
   a downgrade through leaves the org over-limit, which `plan.CheckLimit` then handles by
   blocking creation. Degraded, coherent, no data loss (§4.2).

### 8.5 Also owed to the dashboard owner

ADR 0023 §2 (the `needs_onboarding` count gate) is still open and is explicitly *not* claimed
here. Billing adds no server-side round-trip to `app/(app)/layout.tsx`.

---

## 9. Frontend

### 9.1 Routes and ownership

```
app/(app)/settings/
  layout.tsx              ← NEW. Settings sub-nav. SHARED — see below.
  page.tsx                ← NEW. Settings index: links to the sub-pages this role can use.
  billing/
    page.tsx              ← billing owns
    loading.tsx           ← billing owns (FormSkeleton-shaped)
```

`/settings` is already in `NAV_ITEMS` and currently falls through to `not-found.tsx`
(frontend contract §12.2). Billing is the first feature to land under it, so billing creates the
segment.

> **Shared-ownership flag for the team feature (migration 0007):** `settings/layout.tsx` and
> `settings/page.tsx` are created here as the minimum viable settings frame — a `<nav>` of
> sub-sections filtered by `useCan(...)`, nothing more. Team should **extend** the sub-nav array
> with `/settings/team`, not fork the layout. The array is a single exported const at the top of
> `layout.tsx` for exactly that reason.

No changes to `app-shell.tsx`, `app/(app)/layout.tsx`, `globals.css`, `lib/api.ts`, or the
upgrade modal.

### 9.2 The `past_due` banner — how it mounts (it already does)

**`PastDueBanner` already exists at `components/shell/past-due-banner.tsx` and is already mounted
inside `<header>` in `components/shell/app-shell.tsx`, above the header bar, on every
authenticated page.** It already reads `session.subscription.status`, already renders only when
`status === "past_due"`, and already shows an admin-only CTA linking to `/settings/billing`.
Billing does not rewrite the shell and does not remount it.

Freshness needs no new machinery: `app/(app)/layout.tsx` is `export const dynamic = "force-dynamic"`
and re-fetches `GET /auth/me` server-side on every authenticated navigation. So a
`router.refresh()` after any billing action refreshes the banner *and* the sidebar
`PlanUsageBadge` together. No polling provider, no client session store, no context change.

Two small additive changes are needed for the **post-grace** half of docs/04 §8, and only these:

1. **`GET /auth/me` gains `subscription.grace_ends_at: string | null`** (`past_due_since + 7d`;
   null unless `past_due`). This is an auth-tenancy-owned response computed from a
   billing-owned column, so it needs that owner's sign-off — flagged, not assumed. It also
   needs one line in `types/api.ts`.
   *Rationale for putting it on the session rather than fetching `/billing` from the shell:* the
   banner renders for **every role on every page**, and `/billing` is admin-only. A viewer must
   see the banner; a viewer must never call `/billing`.
2. **`PastDueBanner` gains one optional prop, `graceEndsAt?: string | null`.** Additive, one
   file, no restructure. Copy branches:
   - grace remaining → today's copy, plus "…in N days" from `graceEndsAt`;
   - grace elapsed → *"Your organization is read-only until payment is updated. Existing data is
     safe and still readable."* — because the current copy ("becomes read-only if this isn't
     resolved within 7 days") is factually wrong once it already has.

   It stays `role="status"` (polite — it is present on load, not an interruption), keeps the
   `TriangleAlert` icon **plus** the words "Payment failed", so the warning is never carried by
   colour alone (WCAG 1.4.1).

### 9.3 Component tree

```
app/(app)/settings/billing/page.tsx            "use client"
│  useApiQuery<BillingSummary>(["billing"], "/billing")
│  gate: useCan("admin") — non-admins get <EmptyState> "Billing is managed by an admin",
│        NOT a request that is guaranteed to 403
│
├── <PageHeader title="Billing" description="Your plan, usage and invoices." />
├── <CheckoutReturnNotice />          ← reads ?checkout=success|cancelled, §9.5
├── <PlanSummaryCard>                 plan label · <StatusBadge> · renewal date · cancel notice
│     └── <StatusBadge tone={active:"success"|past_due:"warning"|canceled:"muted"}>
├── <UsageSection>                    ← BIL-T05
│     └── <UsageBar resource used limit />   ×3
├── <PlanPicker plans={PLANS} current={plan}>
│     └── <PlanCard> ×3  — price from formatMoneyCents, limits from lib/plans
│            "Current plan" | "Upgrade" | "Downgrade"  (never a disabled mystery button)
├── <ManagePaymentButton />           POST /billing/portal → location.assign(portal_url)
│                                     hidden when no Stripe customer exists
└── <DowngradeBlockedDialog />        opened from the 409 details
```

New files, all under `components/billing/`: `plan-summary-card.tsx`, `usage-bar.tsx`,
`plan-picker.tsx`, `downgrade-blocked-dialog.tsx`, `checkout-return-notice.tsx`.
Reused unchanged: `PageHeader`, `StatusBadge`, `Button`, `Dialog`, `EmptyState`, `ErrorState`,
`FormSkeleton`, `notify`, `useApiQuery`, `useApiMutation`, `useCan`, `lib/plans`,
`formatMoneyCents`, `formatNumber`, `formatDate`.

### 9.4 `UsageBar` — accessibility is the design here

```tsx
<UsageBar resource="products" used={342} limit={1000} />
```

Renders, in this order:

1. A label + a `.tabular` value: **"Products — 342 of 1,000"**. Unlimited renders
   **"Categories — 18 used · Unlimited"** and **no bar** (a progress bar with no maximum is
   meaningless, and a full-width bar reads as "at limit").
2. The track: `role="progressbar"`, `aria-valuenow={used}`, `aria-valuemin={0}`,
   `aria-valuemax={limit}`, `aria-label="Products usage"`, `aria-valuetext="342 of 1,000 products"`.
   Width from `usageRatio(used, limit)`.
3. At **≥80%**: `<StatusBadge tone="warning">Near limit</StatusBadge>`.
   At **≥100%**: `<StatusBadge tone="destructive">At limit</StatusBadge>`.

**Status is never colour alone** (WCAG 1.4.1, frontend contract §7): the fill colour changes
*and* a badge with an icon and a word appears *and* the numeric text is always present. A
monochrome screenshot, a colour-blind user, and a screen reader all get the same information.
Bar fill uses `bg-primary` / `bg-warning` / `bg-destructive` tokens — no colour literals.
Fill width transitions with `duration-slow`; `prefers-reduced-motion` is handled globally.

`usageRatio` and `isUnlimited` come from `lib/plans.ts`. **No limit is ever hardcoded.**

If a `Select` appears anywhere in this feature it carries an explicit `aria-label` (ADR 0022).
The plan picker uses `<Button>`s inside a `RadioGroup`, not a `Select`, so the choice is visible
without opening anything.

### 9.5 The upgrade flow, including the part that usually breaks

```
[Upgrade to Pro]
   └─ useApiMutation("/billing/checkout", "POST", { toastErrors: true })
        ├─ 201 → window.location.assign(checkout_url)      (full navigation; Stripe is off-origin)
        ├─ 409 usage_exceeds_target_plan → <DowngradeBlockedDialog>  ← NOT toasted
        └─ 429 → disable via mutation.cooldown.active, label "Try again in {n}s"

   … Stripe Checkout …

   → success_url  /settings/billing?checkout=success
        └─ <CheckoutReturnNotice>
             notify.success("Payment received")
             router.refresh()                       ← re-runs the server layout: banner + sidebar
             queryClient.invalidateQueries(["billing"])
             POLL: while data.plan === planBeforeCheckout, refetch every 1.5s, max 15s
                   show "Finalising your upgrade…"  (aria-live="polite")
             after 15s → "This is taking a little longer than usual. Refresh in a moment."
```

**The polling is the point.** `success_url` fires the instant Stripe redirects, which is
routinely *before* `checkout.session.completed` reaches our webhook. Without it, BIL-T01 ("new
limits active immediately") shows the user the old plan on the success screen and the E2E
scenario in docs/05 §6.4 is flaky by construction. The poll is bounded and degrades to an honest
message rather than spinning forever.

**`session_id` in the URL is display-only and is not even read.** State changes come from the
signed webhook. A user editing `?checkout=success` into the address bar sees a toast and a
refetch that returns their unchanged plan — no state is reachable from the query string.

`?checkout=cancelled` → `notify.info("Checkout cancelled")`, no refetch, no state change.

### 9.6 Downgrade

`[Downgrade to Starter]` fires the same `POST /billing/checkout`. The server is the only judge.
On 409 `usage_exceeds_target_plan`, `<DowngradeBlockedDialog>` renders the docs/04 §8 copy from
`details.blocking`:

> **You have 1,240 products; Starter allows 1,000.**
> Archive or delete 240 products to switch to Starter. Your data stays where it is.

with a `<Link href="/products?status=archived">Manage products</Link>` and a Cancel. One row per
entry in `blocking`. `useApiMutation`'s `toastErrors` is left on, but 409 is never toasted by the
foundation (frontend contract §3) — it lands here, inline, where the user is acting.

**Not pre-checked client-side.** The client has the usage numbers from `GET /billing` and *could*
disable the button, but a stale render would then silently block a legitimate downgrade. The
button always fires; the server always decides; the dialog explains. Same principle as
"client validation is a courtesy — the API is authoritative".

### 9.7 Shared types — `types/billing.ts`

Hand-written, snake_case matching the wire exactly, `| null` where the API says nullable.
Reuses `PlanCode`, `SubscriptionStatus` from `types/api.ts` — **not redeclared**.

```ts
import type { PlanCode, SubscriptionStatus } from "@/types/api";

export type UsageEntry = { used: number; limit: number | null };   // null = unlimited

export type BillingUsage = {
  products: UsageEntry;
  categories: UsageEntry;
  users: UsageEntry;
};

export type BillingSummary = {                 // GET /billing
  plan: PlanCode;
  status: SubscriptionStatus;
  current_period_end: string | null;
  cancel_at_period_end: boolean;
  past_due_since: string | null;
  grace_ends_at: string | null;
  usage: BillingUsage;
};

export type CheckoutInput  = { plan: Exclude<PlanCode, "free"> };
export type CheckoutResponse = { checkout_url: string; mode: "checkout" | "portal_update" };
export type PortalResponse   = { portal_url: string };

/** 409 CONFLICT details when a downgrade is blocked. Read with detailsObject<T>(e). */
export type DowngradeBlockedDetails = {
  issue: "usage_exceeds_target_plan";
  target_plan: PlanCode;
  blocking: { resource: keyof BillingUsage; used: number; limit: number }[];
};
```

And one line added to the existing `Session["subscription"]` in `types/api.ts`:
`grace_ends_at: string | null` (§9.2).

Query key: `["billing"]`. Invalidated after checkout return and after any portal return.

---

## 10. Redis

| Key | Type | TTL | Purpose |
|---|---|---|---|
| `rl:billing:{org_id}:{window}` | counter | 60 s | 10/min/org on `POST /billing/checkout` and `/billing/portal` |
| `lock:billing:{org_id}:session` | string | 10 s | collapses a double-clicked Upgrade into one Stripe session |

Both follow the auth contract §10 namespacing rule (`<kind>:<feature>:<org_id>:<rest>`).

**No Redis on the webhook path, and no cached billing state — deliberately.**

- Redis-based idempotency would **fail open** on a Redis blip and process an event twice; the
  Postgres PK cannot. Durability is the entire requirement here.
- Caching `GET /billing` would break BIL-T05 and BIL-T02 (§8.4).
- The org rate limit is a cost and abuse control (each call hits Stripe's API and mints a URL);
  if Redis is down, `RateLimitUser`'s fail-open behaviour applies and the 100/min/user limit
  still bounds it.

---

## 11. Security summary

Threat pass over the four surfaces this feature adds.

| # | Threat | Control | Where |
|---|---|---|---|
| 1 | **Forged webhook** (spoofing) | `webhook.ConstructEventWithTolerance`, constant-time HMAC inside `stripe-go`. Unconditional, first statement, no env-based skip. Failure → 400, **zero DB statements**. | §5.1 |
| 2 | **Replay** of a captured valid body | Two independent controls: 300 s signature tolerance bounds the capture window; `billing_events` PK makes any re-delivery a no-op forever. Neither alone is sufficient — tolerance permits a 2-minute replay, and the PK cannot help if the body is *new* to us. | §5.3 |
| 3 | **Auth/CSRF bypass via the public route** | Separate route registration, not a path predicate — nothing to defeat with `//`, `%2f`, `..`, or case. One exact method+path. Tenant comes only from the verified payload, applied through `WithTenantTxAs` so RLS holds. | §5.1 |
| 4 | **Webhook DoS** | 256 KiB `MaxBytesReader`, 10 s handler timeout, no DB work before verification. **No fail-closed limiter in front of the money path** — a Redis blip must not drop `invoice.payment_failed`. | §5.1 |
| 5 | **Cross-tenant session** — admin of A obtains a Checkout/Portal session for B | `orgID` is read **only** from `web.MustIdent(ctx).OrgID`. The request body accepts a single field, `plan`; there is no org id, customer id, or price to substitute. The customer id is read inside `WithTenantTx`, so RLS makes B's customer unreachable *by construction*, not by a check that could be forgotten. Before creating a portal session we additionally assert `stripeSub.Customer == storedCustomerID`. | §2.2, §2.3 |
| 6 | **Cross-tenant write via the webhook** | Metadata org ↔ stored-customer org must agree; a mismatch is not applied, is logged at error with both ids, and returns 200. | §5.2 |
| 7 | **Price / plan tampering** | Client sends an enum, never a price or an amount. `plan → price_id` resolves server-side from env. `free` rejected. Even if a price id were forged, Stripe would reject one from another account. Reverse mapping means a subscription on an unknown price is flagged as drift, not silently trusted. | §2.2, §4.3 |
| 8 | **Downgrade guard bypass via the Portal** | Portal `subscription_update` **disabled** on the default configuration; only the pre-checked deep-linked flow may change plans. And if a change lands anyway, Stripe wins, the org goes over-limit, `plan.CheckLimit` blocks creation, and **no data is lost**. | §4.2 |
| 9 | **Open redirect** via return URLs | `success_url` / `cancel_url` / `return_url` are built from `APP_BASE_URL` config. No client-supplied URL is accepted anywhere in this feature. | §2.2 |
| 10 | **Stripe and the DB disagree** | Refetch-on-event makes the DB converge on every event; the hourly reconciler converges even when every event is lost. Drift is corrected locally, never pushed to Stripe, and emits `billing_reconcile_drift_total` — the alert. | §1, §5.5 |
| 11 | **Secret handling** | `STRIPE_SECRET_KEY`, `STRIPE_WEBHOOK_SECRET` required with no defaults (auth contract §11). Webhook secret accepts a comma-separated list so rotation is a deploy, not an outage. Test mode only; no live key exists in any non-prod environment. | §4.3 |
| 12 | **Sensitive data at rest / in logs** | `billing_events` stores a **digest**, never the body. No email, address, or card field is stored or logged. `GET /billing` never returns Stripe ids. | §3.1, §6.3 |
| 13 | **Privilege escalation to billing** | `RequireRole(web.RoleAdmin)` on all three authenticated routes — a flat allowlist with no hierarchy. Manager/viewer → 403. The frontend *hides* rather than disables. | §2 |
| 14 | **Repudiation** | Every plan/status change writes an `activity_logs` entry in the same transaction, plus a `billing_events` row recording what was applied. | §7 |

**gosec / govulncheck note:** `stripe-go` is the only new runtime dependency. It is confined to
`billing/stripe.go`; nothing else in the module imports it.

---

## 12. Test mapping

| ID | Level | Assertion |
|---|---|---|
| **BIL-T01** | integration + E2E | Free→Starter→Pro. Feed the recorded `checkout.session.completed` fixture with a stubbed `GetSubscription`; assert `subscriptions.plan`, then assert `plan.CheckLimit` **immediately** permits a create that was 402 one statement earlier. The limit change must be observable without any cache flush. |
| **BIL-T02** | integration | Seed 1,240 products on Pro; `POST /billing/checkout {plan:"starter"}` → 409 with `blocking:[{products,1240,1000}]` and **no Stripe call made** (assert on the stub). Delete 300, retry → 201. |
| **BIL-T03** | integration | (a) Tampered signature → 400 **and** `billing_events` row count unchanged **and** `subscriptions` row byte-identical. (b) Same event posted twice → 200 both times, one `billing_events` row, one `activity_logs` entry. (c) Two concurrent goroutines posting the same event → same result (exercises the unique-index serialisation). |
| **BIL-T04** | integration | `invoice.payment_failed` → `past_due`, `past_due_since` set. Advance the clock 4 days, second failure → **`past_due_since` unchanged**. Advance past 7 days → `web.Tenant` marks `ReadOnly`, `POST /products` → 403 `org_read_only`, `GET /products` → 200. Recovery event → `active`, `past_due_since` **NULL**, writes restored. |
| **BIL-T05** | integration + vitest | `GET /billing` usage equals `plan.Usage` equals a direct count, **including after a soft delete** (the ADR 0017 path). Component test asserts the rendered bar text, `aria-valuenow`, and the "Near limit"/"At limit" badge. |
| **ISO-T01…T07** | isolation suite | `billing_events` appended to `testutil.TenantTables` + seeded per org. Additionally: org A cannot read org B's `billing_events`; `billing_org_for_customer` with org B's customer id, called from an org A context, returns B's id **but yields no readable row** (proving the function is a resolver, not a data leak). |
| **RBAC** | integration | manager and viewer → 403 on all three authenticated billing routes. |
| a11y | vitest + axe | Billing page, `DowngradeBlockedDialog` container (Radix portal — assert separately), and every `UsageBar` state: normal, near-limit, at-limit, unlimited. |
| E2E | Playwright | docs/05 §6.4: Free org hits the category limit → upgrade modal → Stripe test checkout → limit lifted → create succeeds. Uses Stripe CLI event forwarding. |

---

## 13. Divergences and things needing another owner's sign-off

Listed for the orchestrator. All additive; none changes a documented column or an existing
response field.

1. **Two new `SECURITY DEFINER` functions** — `billing_org_for_customer`,
   `billing_orgs_to_reconcile`. Auth contract §8 mandates a security review before adding a
   fifth. **Raised here, per that instruction.** Justification and the two rejected alternatives
   are in §3.3.
2. **`GET /auth/me` gains `subscription.grace_ends_at`** — auth-tenancy owns that response;
   billing owns the column it derives from. Needs that owner's sign-off. Without it the past-due
   banner cannot tell "3 days left" from "already read-only", and docs/04 §8 requires both. (§9.2)
3. **`PastDueBanner` gains one optional prop** (`graceEndsAt`) and a second copy branch. One
   file, additive, no shell restructure. (§9.2)
4. **Three additive columns on `subscriptions`** — `cancel_at_period_end`, `stripe_price_id`,
   `last_synced_at`. Each justified in §3.2. No existing column is altered.
5. **Three additive fields on `GET /billing`** beyond docs/03 §8 — `cancel_at_period_end`,
   `past_due_since`, `grace_ends_at`; and `mode` on the checkout response. Justified in §2.1/§2.2.
6. **Downgrade-blocked is 409, not 402** — deliberate; 402 would open the upgrade modal at a user
   trying to spend less, and nothing was created. (§2.2)
7. **`POST /billing/checkout` may return a Billing Portal URL**, not a Checkout URL, when a live
   subscription exists. The field name stays `checkout_url` per docs/03; `mode` disambiguates.
   The alternative — a second endpoint — would split the downgrade guard across two gates. (§2.2)
8. **`settings/layout.tsx` and `settings/page.tsx` are created by billing and shared with team**
   (migration 0007). Flagged so team extends rather than forks. (§9.1)
9. **The Stripe Portal configuration is a security control** (`subscription_update` disabled) and
   must be in the environment setup checklist, not a runbook. (§4.2)
10. **One four-method interface (`billing.Client`)** against the contract's "no interfaces until a
    second implementation exists" — the second implementation is the fixture stub that docs/05 §11
    mandates. Scoped to `billing/`. (§7)
11. **The dashboard counting dependency (§8.2) is a cross-feature correctness requirement, not a
    preference.** If dashboard ships its own `count(*)`, BIL-T05 and DASH-T01 both pass while
    disagreeing in production.
