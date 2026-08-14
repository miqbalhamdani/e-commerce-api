-- 0001_foundation.sql — auth & tenancy foundation.
-- Owns: extensions, roles, enums, users, organizations, memberships, invitations,
--       refresh_tokens, one_time_tokens, subscriptions, activity_logs, and all RLS
--       policies for the tables above.
--
-- MUST be executed by a superuser (it creates roles). Migrations 0002+ may run as
-- app_owner.
--
-- Do NOT add categories / products / product_categories / product_images here.
-- Those belong to 0002, 0003 and 0004 respectively.

BEGIN;

-- ---------------------------------------------------------------------------
-- 1. Extensions
-- ---------------------------------------------------------------------------
CREATE EXTENSION IF NOT EXISTS citext;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- ---------------------------------------------------------------------------
-- 2. Roles
--    app_owner   — owns every table; migrations run as this role.
--    app_definer — owns the two SECURITY DEFINER functions. NOLOGIN + BYPASSRLS
--                  so those functions still work under FORCE ROW LEVEL SECURITY.
--    app_rw      — the role the API logs in as. NOBYPASSRLS, not a table owner.
-- ---------------------------------------------------------------------------
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_owner') THEN
        CREATE ROLE app_owner NOLOGIN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_definer') THEN
        CREATE ROLE app_definer NOLOGIN BYPASSRLS;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_rw') THEN
        CREATE ROLE app_rw LOGIN PASSWORD 'app_rw' NOSUPERUSER NOCREATEDB
               NOCREATEROLE NOINHERIT NOBYPASSRLS;
    END IF;
END
$$;

GRANT app_owner   TO CURRENT_USER;
GRANT app_definer TO CURRENT_USER;

REVOKE ALL ON SCHEMA public FROM PUBLIC;
GRANT  USAGE          ON SCHEMA public TO app_rw;
-- app_definer needs CREATE because it owns the SECURITY DEFINER functions.
GRANT  USAGE, CREATE  ON SCHEMA public TO app_definer;
GRANT  ALL            ON SCHEMA public TO app_owner;

-- Session defaults for the API role.
ALTER ROLE app_rw SET statement_timeout                    = '15s';
ALTER ROLE app_rw SET idle_in_transaction_session_timeout  = '30s';
ALTER ROLE app_rw SET lock_timeout                         = '5s';

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 3. Enums
-- ---------------------------------------------------------------------------
CREATE TYPE member_role         AS ENUM ('admin', 'manager', 'viewer');
CREATE TYPE invitation_status   AS ENUM ('pending', 'accepted', 'revoked', 'expired');
CREATE TYPE plan_code           AS ENUM ('free', 'starter', 'pro');
CREATE TYPE subscription_status AS ENUM ('active', 'past_due', 'canceled');
CREATE TYPE otp_purpose         AS ENUM ('email_verification', 'password_reset');
CREATE TYPE activity_action     AS ENUM ('created', 'updated', 'deleted', 'archived',
                                         'restored', 'imported', 'exported');
CREATE TYPE activity_entity     AS ENUM ('product', 'category', 'organization',
                                         'member', 'media', 'import', 'export');

-- ---------------------------------------------------------------------------
-- 4. Helper: updated_at trigger
-- ---------------------------------------------------------------------------
CREATE FUNCTION set_updated_at() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END
$$;

-- ---------------------------------------------------------------------------
-- 5. Tables
-- ---------------------------------------------------------------------------

-- users — global identity, NOT tenant-owned (a user may belong to several orgs).
CREATE TABLE users (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email             citext      NOT NULL UNIQUE,
    password_hash     text,                       -- NULL for OAuth-only accounts
    full_name         text        NOT NULL,
    avatar_url        text,
    google_id         text UNIQUE,
    email_verified_at timestamptz,
    token_epoch       integer     NOT NULL DEFAULT 0,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT users_full_name_len CHECK (char_length(full_name) BETWEEN 1 AND 120),
    CONSTRAINT users_email_len     CHECK (char_length(email) <= 254)
);
CREATE TRIGGER users_set_updated_at BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- organizations — the tenant root. No organization_id column; RLS keys on id.
CREATE TABLE organizations (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text        NOT NULL,
    slug       citext      NOT NULL UNIQUE,
    logo_url   text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT organizations_name_len CHECK (char_length(name) BETWEEN 1 AND 80)
);
CREATE TRIGGER organizations_set_updated_at BEFORE UPDATE ON organizations
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- memberships
CREATE TABLE memberships (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id         uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role            member_role NOT NULL,
    last_used_at    timestamptz NOT NULL DEFAULT now(),
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (organization_id, user_id)
);
CREATE INDEX idx_memberships_user ON memberships (user_id);
CREATE INDEX idx_memberships_org  ON memberships (organization_id);

-- invitations
CREATE TABLE invitations (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid              NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    email           citext            NOT NULL,
    role            member_role       NOT NULL,
    token_hash      text              NOT NULL UNIQUE,
    status          invitation_status NOT NULL DEFAULT 'pending',
    invited_by      uuid REFERENCES users(id) ON DELETE SET NULL,
    expires_at      timestamptz       NOT NULL,
    accepted_at     timestamptz,
    created_at      timestamptz       NOT NULL DEFAULT now(),
    UNIQUE (organization_id, email, status)
);
CREATE INDEX idx_invitations_email ON invitations (email) WHERE status = 'pending';
CREATE INDEX idx_invitations_org   ON invitations (organization_id, status);

-- subscriptions — exactly one row per organization.
CREATE TABLE subscriptions (
    id                     uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id        uuid                NOT NULL UNIQUE
                               REFERENCES organizations(id) ON DELETE CASCADE,
    plan                   plan_code           NOT NULL DEFAULT 'free',
    status                 subscription_status NOT NULL DEFAULT 'active',
    current_period_end     timestamptz,
    past_due_since         timestamptz,
    stripe_customer_id     text,
    stripe_subscription_id text,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now()
);
CREATE TRIGGER subscriptions_set_updated_at BEFORE UPDATE ON subscriptions
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- activity_logs — append-only audit trail.
CREATE TABLE activity_logs (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid            NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    user_id         uuid REFERENCES users(id) ON DELETE SET NULL,
    entity_type     activity_entity NOT NULL,
    entity_id       uuid            NOT NULL,
    action          activity_action NOT NULL,
    diff            jsonb,
    created_at      timestamptz     NOT NULL DEFAULT now()
);
CREATE INDEX idx_activity_org_created ON activity_logs (organization_id, created_at DESC);
CREATE INDEX idx_activity_entity
    ON activity_logs (organization_id, entity_type, entity_id, created_at DESC);

-- refresh_tokens — keyed by user, not org. Not RLS-protected; the token is the secret.
CREATE TABLE refresh_tokens (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    organization_id uuid REFERENCES organizations(id) ON DELETE CASCADE,
    token_hash      text        NOT NULL UNIQUE,
    family_id       uuid        NOT NULL,
    replaced_by     uuid REFERENCES refresh_tokens(id) ON DELETE SET NULL,
    user_agent      text,
    ip              inet,
    expires_at      timestamptz NOT NULL,
    revoked_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_refresh_user   ON refresh_tokens (user_id) WHERE revoked_at IS NULL;
CREATE INDEX idx_refresh_family ON refresh_tokens (family_id);
CREATE INDEX idx_refresh_expiry ON refresh_tokens (expires_at);

-- one_time_tokens — email verification and password reset.
CREATE TABLE one_time_tokens (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    purpose    otp_purpose NOT NULL,
    token_hash text        NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_ott_user_purpose ON one_time_tokens (user_id, purpose) WHERE used_at IS NULL;
CREATE INDEX idx_ott_expiry       ON one_time_tokens (expires_at);

-- ---------------------------------------------------------------------------
-- 6. Tenant context helpers
-- ---------------------------------------------------------------------------
CREATE FUNCTION app_current_org() RETURNS uuid
    LANGUAGE sql STABLE PARALLEL SAFE AS
    $$ SELECT nullif(current_setting('app.current_org', true), '')::uuid $$;

CREATE FUNCTION app_current_user() RETURNS uuid
    LANGUAGE sql STABLE PARALLEL SAFE AS
    $$ SELECT nullif(current_setting('app.current_user', true), '')::uuid $$;

-- ---------------------------------------------------------------------------
-- 7. Row Level Security
--
--     TEMPLATE FOR MIGRATIONS 0002+ — copy verbatim, substitute the table name:
--
--         ALTER TABLE <t> ENABLE ROW LEVEL SECURITY;
--         ALTER TABLE <t> FORCE  ROW LEVEL SECURITY;
--         CREATE POLICY tenant_isolation ON <t>
--           FOR ALL TO app_rw
--           USING      (organization_id = (SELECT app_current_org()))
--           WITH CHECK (organization_id = (SELECT app_current_org()));
--
-- ---------------------------------------------------------------------------
ALTER TABLE organizations ENABLE ROW LEVEL SECURITY;
ALTER TABLE organizations FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON organizations
    FOR ALL TO app_rw
    USING      (id = (SELECT app_current_org()))
    WITH CHECK (id = (SELECT app_current_org()));

ALTER TABLE memberships ENABLE ROW LEVEL SECURITY;
ALTER TABLE memberships FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON memberships
    FOR ALL TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

ALTER TABLE invitations ENABLE ROW LEVEL SECURITY;
ALTER TABLE invitations FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON invitations
    FOR ALL TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

ALTER TABLE subscriptions ENABLE ROW LEVEL SECURITY;
ALTER TABLE subscriptions FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON subscriptions
    FOR ALL TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

ALTER TABLE activity_logs ENABLE ROW LEVEL SECURITY;
ALTER TABLE activity_logs FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON activity_logs
    FOR ALL TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 8. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO app_rw;
ALTER DEFAULT PRIVILEGES FOR ROLE app_owner IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO app_rw;

GRANT SELECT, UPDATE ON memberships, invitations TO app_definer;
GRANT SELECT         ON organizations           TO app_definer;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- 9. SECURITY DEFINER escape hatches, owned by app_definer.
--    This file creates FOUR of them. It is NOT the whole list — the register in
--    ADR 0025 is the authority, and the closed list is asserted by ISO-T12.
--    (The comment here used to read "there are exactly FOUR", which stopped
--    being true when 0005 added csv_reap_stale / csv_due_queued, 0006 added
--    billing_org_for_customer, and 0009 added platform_org_search /
--    platform_set_org_lifecycle. Nine as of 0009. ISO-T12 also enumerates every
--    view with security_invoker = off, because a view executes as its owner and
--    leaks rows exactly as a function can.)
--
--    Created here:
--      resolve_membership          — role for one (user, org) pair
--      resolve_pending_invitation  — live invite for an email/token at signup
--      accept_invitation           — marks one pending invite accepted
--      list_user_organizations     — the caller's own org list (org switcher)
--    Each takes an exact key that the caller has already proven, returns a
--    bounded result, and is EXECUTE-granted only to app_rw.
-- ---------------------------------------------------------------------------
SET ROLE app_definer;

-- Reads the caller's role for one exact (user, org) pair. Used by web.Tenant
-- before an org context exists. Cannot enumerate: both arguments are required
-- and it returns a single enum value.
CREATE FUNCTION resolve_membership(p_user uuid, p_org uuid)
RETURNS member_role
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public AS $$
    SELECT role FROM memberships WHERE user_id = p_user AND organization_id = p_org
$$;

-- Resolves a live invitation during signup, when no org context exists yet.
-- Matches on token_hash when a token was supplied, otherwise on the email the
-- caller just typed. Always filtered to pending + unexpired.
CREATE FUNCTION resolve_pending_invitation(p_email citext, p_token_hash text)
RETURNS TABLE (id uuid, organization_id uuid, role member_role, email citext)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public AS $$
    SELECT i.id, i.organization_id, i.role, i.email
    FROM invitations i
    WHERE i.status = 'pending'
      AND i.expires_at > now()
      AND ( (p_token_hash IS NOT NULL AND i.token_hash = p_token_hash)
         OR (p_token_hash IS NULL     AND i.email      = p_email) )
    ORDER BY i.created_at DESC
    LIMIT 1
$$;

-- Marks an invitation accepted during signup (same no-org-context problem).
CREATE FUNCTION accept_invitation(p_invitation uuid) RETURNS boolean
LANGUAGE sql SECURITY DEFINER SET search_path = public AS $$
    UPDATE invitations
       SET status = 'accepted', accepted_at = now()
     WHERE id = p_invitation AND status = 'pending'
    RETURNING true
$$;

-- Lists every organization a user belongs to. Powers the org switcher in
-- GET /auth/me and the "most recently used org" choice at login, both of which
-- are inherently cross-tenant and therefore cannot go through RLS. Takes only
-- an exact user id, which always comes from a signed JWT or a just-verified
-- credential — never from a request body.
CREATE FUNCTION list_user_organizations(p_user uuid)
RETURNS TABLE (organization_id uuid, name text, slug citext, logo_url text,
               role member_role, last_used_at timestamptz)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public AS $$
    SELECT o.id, o.name, o.slug, o.logo_url, m.role, m.last_used_at
    FROM memberships m
    JOIN organizations o ON o.id = m.organization_id
    WHERE m.user_id = p_user
    ORDER BY m.last_used_at DESC
$$;

RESET ROLE;

REVOKE ALL ON FUNCTION resolve_membership(uuid, uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION resolve_pending_invitation(citext, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION accept_invitation(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION list_user_organizations(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION resolve_membership(uuid, uuid) TO app_rw;
GRANT EXECUTE ON FUNCTION resolve_pending_invitation(citext, text) TO app_rw;
GRANT EXECUTE ON FUNCTION accept_invitation(uuid) TO app_rw;
GRANT EXECUTE ON FUNCTION list_user_organizations(uuid) TO app_rw;

COMMIT;
