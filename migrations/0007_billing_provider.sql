-- 0007_billing_provider.sql — the billing provider discriminator and the
-- platform-admin plan-assignment attribution columns.
--
-- Owns: four additive columns on subscriptions and two CHECK constraints.
--
-- Depends on:
--   0001 — subscriptions, plan_code, subscription_status, app_owner/app_rw.
--   0006 — nothing semantically; it simply precedes this file. golang-migrate
--          tracks a single version integer, so 0006 must exist and apply first.
--
-- Does NOT touch: stripe_customer_id, stripe_subscription_id, stripe_price_id.
-- They are KEPT AS THEY ARE (Data Model §3.2). Nothing in 0001-0006 is altered,
-- renamed or dropped. This file adds no grant, no policy and no index.
--
-- No RLS change: subscriptions is already ENABLE/FORCE ROW LEVEL SECURITY with
-- the tenant_isolation policy for app_rw (0001). New columns inherit it.
--
-- No new grants: 0001 grants SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN
-- SCHEMA public TO app_rw and column-level privileges are not used anywhere in
-- this schema. app_definer already holds SELECT ON subscriptions (0006).
--
-- Forward-only. There is no runtime migrator (Data Model §7.1): an existing
-- database gets this file applied by hand.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. provider — which adapter owns this row
--
--    text, not an enum: a new adapter must be an application change plus a
--    config change, never a migration. subscriptions_provider_ck below is the
--    only constraint on the value; the application validates the name against
--    ^[a-z][a-z0-9_]{0,31}$ before it can ever reach a route path.
--
--    ADD COLUMN ... NOT NULL DEFAULT is not a table rewrite on PG 11+; the
--    default is stored in the catalogue.
-- ---------------------------------------------------------------------------
ALTER TABLE subscriptions
    ADD COLUMN provider text NOT NULL DEFAULT 'manual';

-- ---------------------------------------------------------------------------
-- 2. Backfill BEFORE the 'manual' default can mislabel a real Stripe row.
--    A row is Stripe's if it carries any Stripe correlation key. In this
--    deployment the predicate matches zero rows; it ships anyway, because
--    "there is no data yet" stops being true silently. (BILL-T08)
--
--    Ordering is load-bearing: section 1 stamps every existing row 'manual',
--    and this statement then corrects the Stripe ones. Reversing them leaves
--    nothing to correct.
-- ---------------------------------------------------------------------------
UPDATE subscriptions
   SET provider = 'stripe'
 WHERE stripe_customer_id     IS NOT NULL
    OR stripe_subscription_id IS NOT NULL
    OR stripe_price_id        IS NOT NULL;

-- ---------------------------------------------------------------------------
-- 3. Manual plan assignment attribution (PRD §5.3, API Spec §10.3)
--
--    assigned_by_admin_id references platform_admins (a later migration) and is
--    DELIBERATELY NOT A FOREIGN KEY: an audit-bearing reference must survive
--    the deletion of the admin who made it. It is also what lets this
--    migration precede the platform-admin schema with no dependency.
--
--    There is deliberately NO expiry column. A stored-but-unenforced expiry is
--    worse than none: nothing in the product expires an assignment, so the
--    record would claim a grant had lapsed while the tenant kept the larger
--    plan forever. `expires_at` is rejected as an unknown body field by
--    web.Decode; see billing-port-contract.md §9.
-- ---------------------------------------------------------------------------
ALTER TABLE subscriptions
    ADD COLUMN assigned_by_admin_id uuid,
    ADD COLUMN assigned_reason      text,
    ADD COLUMN assigned_at          timestamptz;

-- ---------------------------------------------------------------------------
-- 4. Constraints
-- ---------------------------------------------------------------------------
ALTER TABLE subscriptions
    ADD CONSTRAINT subscriptions_provider_ck
        CHECK (provider <> ''),
    -- An assignment is all three columns or none of them. A half-written
    -- attribution is worse than no attribution: it reads as an audited action
    -- with the actor missing.
    ADD CONSTRAINT subscriptions_assignment_ck
        CHECK (num_nulls(assigned_by_admin_id, assigned_reason, assigned_at) IN (0, 3));

RESET ROLE;

COMMIT;
