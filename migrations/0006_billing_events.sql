-- 0006_billing_events.sql — Stripe billing: the webhook idempotency ledger and
-- the three additive columns the subscription projection needs.
--
-- Owns: billing_events, its RLS policy and indexes; three additive columns on
--       subscriptions; one SECURITY DEFINER function (billing_org_for_customer).
--
-- Depends on:
--   0001 — organizations, subscriptions, plan_code, subscription_status,
--          app_current_org(), set_updated_at(), the app_owner/app_definer/app_rw
--          roles.
--   0005 — nothing semantically; it simply precedes this file. golang-migrate
--          tracks a single version integer, so 0005 must exist and apply first.
--
-- Does NOT touch 0001-0005 beyond ADD COLUMN on subscriptions. No documented
-- column is altered or dropped.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. billing_events — the idempotency ledger
--
-- Stripe's event id IS the natural key, so it is the primary key and
-- `ON CONFLICT (event_id) DO NOTHING` is the entire dedupe mechanism. No
-- advisory lock is needed: two concurrent deliveries of the same event
-- serialise on the unique index, and the loser gets zero rows back.
--
-- A row exists if and only if the event was APPLIED, because the insert and the
-- subscriptions UPDATE happen in the same transaction. There is deliberately no
-- status column: a status='failed' row would be a lie, since the transaction
-- that would have written it was rolled back.
--
-- payload_digest, never the payload. Storing the raw event body would put
-- customer email, billing address and card metadata in our database for no
-- operational gain. The digest answers the only forensic question the body
-- would ("the same event id arrived with different content") and answers
-- nothing else.
--
-- This table IS tenant-owned. The organization is resolved from the verified
-- event BEFORE the insert (metadata.organization_id, client_reference_id, or
-- billing_org_for_customer below), and every write runs inside
-- db.WithTenantTxAs, so the policy below is enforced on the webhook's writes
-- exactly as it is on an HTTP request's.
-- ---------------------------------------------------------------------------
CREATE TABLE billing_events (
    event_id          text        PRIMARY KEY,          -- Stripe "evt_..."
    organization_id   uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    type              text        NOT NULL,             -- "customer.subscription.updated"
    stripe_created_at timestamptz NOT NULL,             -- event.created
    payload_digest    text        NOT NULL,             -- sha256 hex of the raw body
    applied_plan      plan_code,                        -- what we wrote, for drift forensics
    applied_status    subscription_status,
    received_at       timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_billing_events_org      ON billing_events (organization_id, received_at DESC);
CREATE INDEX idx_billing_events_received ON billing_events (received_at);

-- ---------------------------------------------------------------------------
-- 2. Additive columns on subscriptions
--
--   cancel_at_period_end — a user can cancel in the Customer Portal. Without
--       this the billing page says "renews 1 Sep" for a subscription that will
--       not renew, which is a factually wrong statement about money.
--   stripe_price_id      — the drift detector. `plan` is our enum;
--       stripe_price_id is what Stripe is actually billing. When they disagree,
--       Stripe wins and we log it. Without this column "Stripe and the DB
--       disagree" is undetectable rather than merely unhandled.
--   last_synced_at       — when ApplySubscription last wrote from authoritative
--       Stripe state. Drives the drift log and answers "is this row stale?".
--
-- The index is partial because Free organizations (the majority) have no Stripe
-- subscription and must never appear in a sync sweep.
-- ---------------------------------------------------------------------------
ALTER TABLE subscriptions
    ADD COLUMN cancel_at_period_end boolean NOT NULL DEFAULT false,
    ADD COLUMN stripe_price_id      text,
    ADD COLUMN last_synced_at       timestamptz;

CREATE INDEX idx_subscriptions_sync
    ON subscriptions (last_synced_at NULLS FIRST)
    WHERE stripe_subscription_id IS NOT NULL;

-- stripe_customer_id is the key billing_org_for_customer resolves. It must be
-- unique or the resolver could return an arbitrary organization for a shared
-- customer, which is the one way this feature could write to the wrong tenant.
-- Partial, because the overwhelming majority of rows are NULL (Free plans).
CREATE UNIQUE INDEX idx_subscriptions_stripe_customer
    ON subscriptions (stripe_customer_id)
    WHERE stripe_customer_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- 3. RLS — the template from the auth contract §8, verbatim
-- ---------------------------------------------------------------------------
ALTER TABLE billing_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE billing_events FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON billing_events
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 4. Grants
--
-- No UPDATE and no sequence: rows are insert-once and delete-on-prune. Nothing
-- may rewrite history. applied_plan/applied_status are therefore written by the
-- INSERT itself, not by a follow-up UPDATE.
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, DELETE ON billing_events TO app_rw;

-- app_definer owns the resolver below and is BYPASSRLS, but it is not a table
-- owner, so it still needs an explicit grant. SELECT only.
GRANT SELECT ON subscriptions TO app_definer;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- 5. ONE SECURITY DEFINER function — the security review
--
--    0001 §9 states there are exactly four and that a fifth requires a security
--    review; 0005 added the fifth and sixth (the CSV reaper). This is the
--    SEVENTH and the only one billing adds. Here is the review.
--
--    WHY IT IS NECESSARY. A Stripe webhook arrives with no session, no cookie
--    and no organization. Its only identifier is a Stripe customer id.
--    subscriptions is FORCE ROW LEVEL SECURITY and app_rw is NOBYPASSRLS, so
--      SELECT organization_id FROM subscriptions WHERE stripe_customer_id = $1
--    with app.current_org unset returns ZERO rows. The lookup is inherently
--    cross-tenant — it is the step that DISCOVERS the tenant — and there is no
--    query that gets out of that from inside RLS. It is the same shape as
--    0001's list_user_organizations.
--
--    WHY IT IS SAFE.
--      * It takes an exact key the caller has already proven possession of: the
--        customer id is read out of a payload whose HMAC signature was verified
--        against STRIPE_WEBHOOK_SECRET before any database call is made.
--      * Stripe customer ids are 24+ characters of account-scoped randomness.
--        A guess returns NULL. It is not enumerable.
--      * It returns ONE uuid and no customer data. It is a resolver, not a
--        reader: knowing org B's id grants nothing, because every subsequent
--        statement runs under db.WithTenantTxAs and is filtered by the same
--        tenant_isolation policy as an HTTP request. ISO-T07 asserts exactly
--        this: called from an org A context it returns B's id and still yields
--        no readable row.
--      * The unique index above guarantees it can never return an arbitrary one
--        of several organizations.
--      * STABLE, pinned search_path, REVOKEd from PUBLIC, EXECUTE granted to
--        app_rw only.
--
--    WHAT IS DELIBERATELY *NOT* HERE. The design asked for a second function,
--    billing_orgs_to_reconcile, to give the hourly drift sweep an untenanted
--    work list. It is not in this migration. The sweep now takes its work list
--    from Stripe itself (subscription.List), which is the source of truth for
--    the lifecycle anyway, and resolves each subscription's tenant through
--    metadata or this one resolver before re-entering under that org with
--    db.WithTenantTxAs. That is strictly better: it also catches subscriptions
--    we never recorded, which a DB-driven work list cannot see by construction.
--
--    REJECTED: a non-RLS stripe_customers(customer_id, organization_id) mapping
--    table on the users/refresh_tokens precedent. It duplicates state that
--    already lives on subscriptions (two rows to keep in sync is a drift bug
--    waiting), and ANY app_rw connection in ANY tenant context could then read
--    the full org-id <-> customer-id map — a strictly larger disclosure surface
--    than a function that answers one key at a time.
--
--    REJECTED: widening the subscriptions policy with
--    `OR current_setting('app.webhook', true) = 'on'`. A tenant predicate that
--    can be switched off by a session variable is not a tenant predicate.
-- ---------------------------------------------------------------------------
SET ROLE app_definer;

CREATE FUNCTION billing_org_for_customer(p_customer_id text)
RETURNS uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public AS $$
    SELECT s.organization_id
      FROM subscriptions s
     WHERE s.stripe_customer_id = p_customer_id
     LIMIT 1;
$$;

RESET ROLE;

REVOKE ALL ON FUNCTION billing_org_for_customer(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION billing_org_for_customer(text) TO app_rw;

COMMIT;

ANALYZE billing_events;
