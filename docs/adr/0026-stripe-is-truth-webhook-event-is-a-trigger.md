# 0026 — Stripe is truth for subscription lifecycle; a webhook event is a trigger, not a payload

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** billing design outcomes **B1**, **B2**, **B3**; findings **Z1**, **Z4**, **Z5**, **Z6**; `migrations/0006_billing_events.sql`; `docs/design/billing-contract.md`

## Context

A subscription's state lives in two places at once: Stripe's records and our
`subscriptions` row. Whenever two systems hold the same state, the interesting
question is which one is allowed to be wrong.

Webhook delivery makes this concrete. Stripe guarantees at-least-once delivery
and **no ordering**. A naive handler that deserializes the event body and writes
it has to cope with, separately:

- **replay** — the same event delivered twice;
- **out-of-order delivery** — `customer.subscription.updated` (cancelled)
  arriving before the `updated` (active) that preceded it, which would leave a
  paying customer downgraded;
- **missed events** — a delivery that never succeeded, needing a reconciler;
- **partial application** — the dedupe marker committing while the state write
  does not, so the retry is discarded and the state is never applied.

Each of those is normally a separate mechanism. TDD §9 asks for "idempotent
handlers + reconciliation" and does not say how.

## Decision

**Stripe is the source of truth for lifecycle. The `subscriptions` row is a
projection of it — and is truth for exactly one thing: what `plan.CheckLimit`
enforces.**

From that follows the operative rule:

> **A webhook event is a trigger, not a payload.**

After signature verification and dedupe, the handler **discards the event body's
state and re-fetches the object from Stripe**, then writes what it fetched. The
event says *something changed about subscription X*; Stripe says *what X is now*.

This collapses four problems into one idempotent write path, `ApplySubscription`,
shared by the webhook and an hourly drift cron:

- **Replay** — a re-fetch of an unchanged object writes the same values.
- **Out-of-order** — a stale event triggers a fetch of the *current* state, so an
  old event can never install an old state.
- **Missed events** — the reconciler calls the same function with no event at
  all.
- **Partial application** — migration 0006's `billing_events` takes the Stripe
  `event_id` as its primary key, and the **insert-and-apply happen in ONE
  transaction**, so a crash rolls back the dedupe marker along with the state.

### Supporting decisions

- **Signature verification is unchanged and unconditional.** The handler uses
  `ConstructEventWithOptions` with `IgnoreAPIVersionMismatch: true` and a 300 s
  tolerance. Only the SDK's *API-version* check is relaxed — justified precisely
  because the body is a trigger and is never deserialized for state (Z4).
- **The route is registered as one exact method and one exact path**, outside the
  authenticated group and outside the IP limiter (which fails closed — a Redis
  blip must never drop an `invoice.payment_failed`). There is deliberately no
  `strings.HasPrefix(path, "/billing/webhooks")` exemption anywhere: that pattern
  is defeated by `//`, `%2f`, `..`, a trailing `;` or a case difference, because
  the router and the string check normalise differently. chi's route table is the
  only thing deciding.
- **Stripe config is optional at boot** (Z5). An empty `STRIPE_SECRET_KEY` leaves
  every billing route — including the webhook — **unmounted (404)** rather than
  failing at request time, mirroring the media/S3 precedent. When it is set, the
  webhook secret and both price ids are required and validated at startup, and a
  non-`sk_test_` key is refused outside production.
- **No Redis lock on Checkout Session creation** (Z6). The 10/min/org limiter
  covers abuse, and a double-clicked upgrade minting two Sessions is harmless. A
  lock would put a Redis failure mode in front of the money path for no
  correctness gain.

## Alternatives considered

- **Trust the event body.** Rejected: it makes ordering the application's
  problem, and every fix for it (version counters, `created` comparisons) is
  another thing to get wrong on the money path.
- **A separate reconciler with its own write path.** Rejected: two write paths
  for one state is two sets of bugs, and the second one runs rarely enough that
  its bugs are found late.
- **A DB-driven reconciler work list.** Rejected — see ADR 0025: the work list
  now comes from `subscription.List`, which also surfaces subscriptions never
  recorded locally.

## Consequences

- **Every webhook costs an extra Stripe API call.** Accepted deliberately: the
  volume is low, and the alternative is correctness-by-ordering-assumption.
- The handler is dependent on Stripe being reachable at delivery time. A failed
  fetch must return non-2xx so Stripe retries — the dedupe marker rolls back with
  it.
- `billing_events` is tenant-owned and RLS-protected (org resolution happens
  before the insert), is in `TenantTables`, and is seeded per org (Z7). The
  90-day prune runs inside the per-org tenant transaction rather than as an
  untenanted sweep.
- Because the row is a projection, **a disagreement with Stripe is resolved by
  overwriting our row, never the reverse.** No repair path writes to Stripe from
  local state.
- The frontend must poll after checkout: `success_url` fires before the webhook
  lands (B4). The poll's baseline is stashed in `sessionStorage` before
  navigating off-origin (F4) — without it the poll always burns its full 15 s and
  shows "taking longer" even when the webhook was fast.
