-- 0009_platform_layer.sql — the platform-admin layer.
--
-- Owns: the platform_role enum; platform_admins, platform_sessions,
--       impersonation_sessions, platform_audit_logs; the app_platform role and
--       every grant it holds; the explicit revocation of all four platform
--       tables from app_rw; organizations.suspended_at / suspended_reason /
--       deleted_at / purge_after and the column-level UPDATE re-grant that makes
--       them unwritable by any tenant (or impersonated) request;
--       activity_logs.impersonated_by_admin_id / impersonated_by_email; the two
--       cross-tenant aggregate VIEWS and the two SECURITY DEFINER functions.
--
-- Depends on:
--   0001 — organizations, memberships, subscriptions, activity_logs,
--          app_current_org(), set_updated_at(), and the app_owner / app_definer /
--          app_rw roles.
--   0002..0008 — nothing semantically. golang-migrate tracks a single version
--          integer, so every lower-numbered migration must exist and apply first
--          or it is stranded forever. products / categories are referenced by the
--          aggregate views, so 0002 and 0003 are real dependencies of §6.
--
-- ---------------------------------------------------------------------------
-- OPERATOR STEP REQUIRED — app_platform ships NOLOGIN and passwordless.
-- ---------------------------------------------------------------------------
-- This file creates app_platform with NOLOGIN and no password. There is
-- deliberately no password in this SQL: a credential committed to a migration is
-- a credential in every clone of the repository, every CI log and every backup
-- of the schema. Provisioning it is an operator task of exactly the same class as
-- applying the migration itself:
--
--     ALTER ROLE app_platform LOGIN PASSWORD '<generated, out of band>';
--
-- Until that runs, PLATFORM_DATABASE_URL cannot connect and cmd/api refuses to
-- boot (config.Load requires PLATFORM_DATABASE_URL). That is the intended
-- failure mode: a deployment without a working platform console must fail loudly
-- rather than come up healthy with support tooling silently missing.
--
-- The integration suite performs this same ALTER ROLE from its fixture, so the
-- test path exercises the operator step rather than a special case.
--
-- MUST be executed by a superuser: it creates a role and reassigns object
-- ownership to app_definer.

-- 0008 ends with COMMIT while still SET ROLE app_owner, and SET ROLE outlives a
-- transaction. On a connection that replayed the directory in order this file
-- would therefore start as app_owner and fail at CREATE ROLE with 42501. Reset
-- first rather than depending on who ran last.
RESET ROLE;

BEGIN;

-- ---------------------------------------------------------------------------
-- 1. Enum
-- ---------------------------------------------------------------------------
CREATE TYPE platform_role AS ENUM ('owner', 'support');

-- ---------------------------------------------------------------------------
-- 2. The app_platform role.
--
-- NOBYPASSRLS, and it must stay that way: the release-blocking invariant of the
-- whole platform layer (docs/02 §4.1, ISO-T12) is that NO ROLE WHICH CAN LOG IN
-- HOLDS BYPASSRLS. app_definer holds BYPASSRLS and is NOLOGIN, so it is
-- reachable only through the named, reviewed objects it owns.
--
-- app_platform reaches tenant data through exactly nothing: it holds no grant on
-- any tenant table (§8, ISO-T14). Impersonation reaches tenant data as app_rw
-- with app.current_org set — the same db.WithTenantTx path a tenant uses. There
-- is no admin path through tenant tables.
-- ---------------------------------------------------------------------------
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_platform') THEN
        CREATE ROLE app_platform NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE
               NOINHERIT NOBYPASSRLS;
    END IF;
END
$$;

GRANT USAGE ON SCHEMA public TO app_platform;

ALTER ROLE app_platform SET statement_timeout                   = '15s';
ALTER ROLE app_platform SET idle_in_transaction_session_timeout = '30s';
ALTER ROLE app_platform SET lock_timeout                        = '5s';

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 3. Platform tables.
--
-- NO ROW LEVEL SECURITY on any of them, deliberately: they have no
-- organization_id, so there is nothing for a tenant policy to key on. Isolation
-- here is by GRANT, asserted by ISO-T13 (app_rw holds nothing) and ISO-T14
-- (app_platform holds nothing on tenant tables).
--
-- They are NOT tenant tables and must never be appended to
-- internal/testutil/testutil.go's TenantTables: TenantTables drives the
-- per-tenant isolation assertions, and a table with no organization_id would
-- either fail them or, worse, be given a policy it cannot key on. See ADR 0036.
-- ---------------------------------------------------------------------------

-- platform_admins — a SEPARATE identity store. No foreign key to users, and
-- member_role has no platform value, so "tenant role grants platform access" is
-- unrepresentable rather than merely forbidden (PLAT-T03).
CREATE TABLE platform_admins (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email             citext        NOT NULL UNIQUE,
    password_hash     text          NOT NULL,   -- argon2id, as for tenant users
    full_name         text          NOT NULL,
    role              platform_role NOT NULL DEFAULT 'support',
    totp_secret       bytea         NOT NULL,   -- AES-256-GCM under PLATFORM_TOTP_KEY
    totp_confirmed_at timestamptz,              -- login is blocked until confirmed
    -- totp_last_step is the replay defence: a code is accepted only when its
    -- 30-second step is strictly greater, and the bump is a single conditional
    -- UPDATE so two concurrent submissions of one code cannot both win.
    totp_last_step    bigint,
    -- Owner-issued, single-use enrolment. Both columns are NULL once enrolled.
    -- A temporary password handed over in a chat window is a working credential;
    -- this is not.
    enrolment_token_hash text,
    enrolment_expires_at timestamptz,
    last_login_at     timestamptz,
    disabled_at       timestamptz,
    created_by        uuid REFERENCES platform_admins(id),
    created_at        timestamptz   NOT NULL DEFAULT now(),
    updated_at        timestamptz   NOT NULL DEFAULT now(),
    CONSTRAINT padmin_full_name_len CHECK (char_length(full_name) BETWEEN 1 AND 120),
    CONSTRAINT padmin_email_len     CHECK (char_length(email) <= 254)
);

-- Lookup key for POST /admin/auth/enroll, and the reason a token cannot be
-- reused across two admins.
CREATE UNIQUE INDEX idx_padmin_enrol ON platform_admins (enrolment_token_hash)
    WHERE enrolment_token_hash IS NOT NULL;

-- There is deliberately NO CHECK expressing "at least one enabled owner".
-- A partial-count invariant is not expressible as a row CHECK; the last-owner
-- guard is enforced in-transaction with FOR UPDATE on the owner rows, so two
-- concurrent demotions cannot both pass.

CREATE TRIGGER platform_admins_set_updated_at BEFORE UPDATE ON platform_admins
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE platform_sessions (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    platform_admin_id uuid        NOT NULL REFERENCES platform_admins(id) ON DELETE CASCADE,
    token_hash        text        NOT NULL UNIQUE,
    ip                inet,
    user_agent        text,
    -- last_seen_at drives the 30-minute idle expiry. There is no platform
    -- refresh token: an 8h absolute / 30min idle session simply ends.
    last_seen_at      timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    revoked_at        timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_psession_admin ON platform_sessions (platform_admin_id)
    WHERE revoked_at IS NULL;

CREATE TABLE impersonation_sessions (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    platform_admin_id uuid        NOT NULL REFERENCES platform_admins(id) ON DELETE RESTRICT,
    organization_id   uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    reason            text        NOT NULL,
    writable          boolean     NOT NULL DEFAULT false,
    -- Escalation to writable is a SEPARATE act with its own reason and its own
    -- audit entry (IMP-T08), so it gets its own columns rather than a silent
    -- flip of `writable`.
    escalated_at      timestamptz,
    escalation_reason text,
    started_at        timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    ended_at          timestamptz,

    CONSTRAINT imp_reason_len CHECK (char_length(reason) BETWEEN 3 AND 500),
    -- 60-minute ceiling as an invariant, not a constant in Go. A hand-written
    -- INSERT of a 61-minute session is rejected at the database (IMP-T03).
    CONSTRAINT imp_max_duration CHECK (expires_at <= started_at + interval '60 minutes'),
    CONSTRAINT imp_escalation_reason
        CHECK (escalated_at IS NULL OR char_length(escalation_reason) BETWEEN 3 AND 500)
);

CREATE INDEX idx_imp_active ON impersonation_sessions (platform_admin_id, expires_at)
    WHERE ended_at IS NULL;
CREATE INDEX idx_imp_org ON impersonation_sessions (organization_id, started_at DESC);

-- One live impersonation per admin, as a DATABASE invariant. This is what makes
-- the 409 impersonation_active reliable under concurrency rather than a racy
-- SELECT-then-INSERT.
CREATE UNIQUE INDEX idx_imp_one_active ON impersonation_sessions (platform_admin_id)
    WHERE ended_at IS NULL;

-- platform_audit_logs — APPEND ONLY, enforced by GRANT (§8), not by convention.
-- admin_email and organization_id are denormalized so an entry stays readable
-- after its subject is deleted (AUD-T04).
CREATE TABLE platform_audit_logs (
    id                bigserial PRIMARY KEY,
    platform_admin_id uuid REFERENCES platform_admins(id) ON DELETE SET NULL,
    admin_email       citext      NOT NULL,
    action            text        NOT NULL,
    target_type       text        NOT NULL,
    target_id         uuid,
    organization_id   uuid,                     -- NOT a FK: outlives the org
    reason            text,
    before            jsonb,
    after             jsonb,
    ip                inet,
    created_at        timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX idx_paudit_admin   ON platform_audit_logs (platform_admin_id, created_at DESC);
CREATE INDEX idx_paudit_org     ON platform_audit_logs (organization_id, created_at DESC);
CREATE INDEX idx_paudit_action  ON platform_audit_logs (action, created_at DESC);
CREATE INDEX idx_paudit_created ON platform_audit_logs (created_at DESC);

-- ---------------------------------------------------------------------------
-- 4. organizations — lifecycle columns.
--
-- purge_after is start + 30 days. The purge ITSELF is an operator task, not a
-- background job: an automatic irreversible delete needs a much stronger story
-- than a cron entry.
-- ---------------------------------------------------------------------------
ALTER TABLE organizations
    ADD COLUMN suspended_at     timestamptz,
    ADD COLUMN suspended_reason text,
    ADD COLUMN deleted_at       timestamptz,
    ADD COLUMN purge_after      timestamptz;

CREATE INDEX idx_org_suspended ON organizations (suspended_at) WHERE suspended_at IS NOT NULL;
CREATE INDEX idx_org_deleted   ON organizations (deleted_at)   WHERE deleted_at   IS NOT NULL;

-- ---------------------------------------------------------------------------
-- 5. activity_logs — impersonation attribution.
--
-- No foreign key on either column, deliberately (docs/02 §3.11): the entry must
-- survive the deletion of the admin who wrote it. Attribution is read from the
-- request context by activity.Record, never from a parameter or a request field,
-- so there is no API by which a caller can suppress it.
-- ---------------------------------------------------------------------------
ALTER TABLE activity_logs
    ADD COLUMN impersonated_by_admin_id uuid,
    ADD COLUMN impersonated_by_email    citext;

CREATE INDEX idx_activity_impersonated
    ON activity_logs (organization_id, created_at DESC)
    WHERE impersonated_by_admin_id IS NOT NULL;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- 6. Cross-tenant reads — the CLOSED LIST.
--
-- Everything cross-tenant in this feature is in this section and nowhere else.
-- Two views and two functions, all owned by app_definer.
--
-- `OWNER TO app_definer` IS LOAD-BEARING AND EASY TO OMIT. With
-- security_invoker = off a view's body is evaluated with the privileges AND the
-- RLS identity of its OWNER. Every tenant table these views read is FORCE ROW
-- LEVEL SECURITY, which applies the policy to the table owner too — so a view
-- owned by app_owner is filtered by tenant_isolation, finds no app.current_org,
-- and SILENTLY RETURNS ZERO ROWS. No error, no warning. 0001:24-25 documents the
-- same mechanism for the SECURITY DEFINER functions. Only app_definer
-- (BYPASSRLS, NOLOGIN) works. The tests assert the views return ROWS, not merely
-- that they exist.
--
-- app_definer needs plain SELECT privileges on the tables too: BYPASSRLS skips
-- the policy, not the grant.
-- ---------------------------------------------------------------------------
GRANT SELECT ON products, categories, subscriptions, activity_logs,
                impersonation_sessions, users
    TO app_definer;

SET ROLE app_definer;

-- Reviewed 2026-08: aggregate only. Emits organization METADATA and COUNTS.
-- Never a catalogue row, never a member row, never a user row, never an email.
-- Adding a column here is a reviewed change; ISO-T16 enumerates the output
-- columns and fails on anything outside the metadata/count allowlist.
CREATE VIEW platform_org_overview AS
  SELECT o.id,
         o.name,
         o.slug,
         o.logo_url,
         o.created_at,
         o.suspended_at,
         o.suspended_reason,
         o.deleted_at,
         o.purge_after,
         coalesce(s.plan,   'free')::text     AS plan,
         coalesce(s.status, 'active')::text   AS status,
         coalesce(s.provider, 'manual')::text AS provider,
         (SELECT count(*) FROM products    p WHERE p.organization_id = o.id) AS product_count,
         (SELECT count(*) FROM categories  c WHERE c.organization_id = o.id) AS category_count,
         (SELECT count(*) FROM memberships m WHERE m.organization_id = o.id) AS member_count,
         (SELECT max(a.created_at) FROM activity_logs a WHERE a.organization_id = o.id)
                                                                             AS last_activity_at
    FROM organizations o
    LEFT JOIN subscriptions s ON s.organization_id = o.id;

-- Reviewed 2026-08: single-row aggregate. No identifiers at all — every column
-- is a count or a jsonb object of counts keyed by plan code.
CREATE VIEW platform_totals AS
  SELECT
    (SELECT count(*) FROM organizations)                             AS organizations_total,
    (SELECT count(*) FROM organizations
      WHERE suspended_at IS NULL AND deleted_at IS NULL)             AS organizations_active,
    (SELECT count(*) FROM organizations
      WHERE suspended_at IS NOT NULL AND deleted_at IS NULL)         AS organizations_suspended,
    (SELECT count(*) FROM organizations WHERE deleted_at IS NOT NULL) AS organizations_deleted,
    -- by_plan is derived rather than hardcoded, so a fourth plan_code needs no
    -- edit here. Organizations with no subscriptions row count as free: the row
    -- is upserted on first assignment and "no subscription" is never
    -- distinguishable from Free.
    (SELECT coalesce(jsonb_object_agg(t.plan, t.n), '{}'::jsonb)
       FROM (SELECT coalesce(s.plan, 'free')::text AS plan, count(*) AS n
               FROM organizations o
               LEFT JOIN subscriptions s ON s.organization_id = o.id
              WHERE o.deleted_at IS NULL
              GROUP BY 1) t)                                        AS by_plan,
    (SELECT count(*) FROM products)                                  AS products_total,
    (SELECT count(*) FROM categories)                                AS categories_total,
    (SELECT count(*) FROM memberships)                               AS members_total,
    (SELECT count(*) FROM organizations
      WHERE created_at > now() - interval '30 days')                 AS signups_last_30d,
    (SELECT count(*) FROM impersonation_sessions
      WHERE started_at > now() - interval '30 days')                 AS impersonations_last_30d;

RESET ROLE;

-- Stated explicitly even though creating them under SET ROLE already made
-- app_definer the owner: this is the line a reviewer looks for, and the one
-- whose absence returns zero rows with no error.
ALTER VIEW platform_org_overview SET (security_invoker = off);
ALTER VIEW platform_org_overview OWNER TO app_definer;
ALTER VIEW platform_totals       SET (security_invoker = off);
ALTER VIEW platform_totals       OWNER TO app_definer;

GRANT SELECT ON platform_org_overview TO app_platform;
GRANT SELECT ON platform_totals       TO app_platform;
-- Never to app_rw. A tenant request has no business reading either.
REVOKE ALL ON platform_org_overview FROM app_rw;
REVOKE ALL ON platform_totals       FROM app_rw;

-- ---------------------------------------------------------------------------
-- 7. SECURITY DEFINER functions — numbers 8 and 9.
--
-- The ADR 0025 register goes 7 -> 9 in this commit. Both satisfy the seven
-- containment rules from CHEATSHEET-backend.md, and the review is written here,
-- in the migration, as that rule requires.
-- ---------------------------------------------------------------------------
SET ROLE app_definer;

-- Reviewed 2026-08. Containment:
--   * no tenant argument — it is inherently cross-tenant by definition;
--   * returns organization IDS ONLY, never a name, never an email. Even a
--     compromised handler cannot render a member address it never received,
--     which is what makes "search by member email" (SU-10) safe to offer;
--   * REVOKE ALL FROM PUBLIC; EXECUTE granted to app_platform ALONE — not to
--     app_rw, so no tenant request and no impersonated request can call it;
--   * pinned search_path; STABLE because it only reads;
--   * the caller (GET /admin/orgs) has already proven a platform session;
--   * ILIKE arguments are parameterised. `%` or `_` inside p_q widen the
--     caller's own search and leak nothing, and the handler caps p_q at 100
--     characters.
CREATE FUNCTION platform_org_search(p_q text) RETURNS SETOF uuid
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
    SELECT o.id FROM organizations o
     WHERE o.name ILIKE '%' || p_q || '%'
        OR o.slug::text ILIKE '%' || p_q || '%'
     UNION
    SELECT m.organization_id FROM memberships m
      JOIN users u ON u.id = m.user_id
     WHERE u.email::text ILIKE '%' || p_q || '%'
$$;

-- Reviewed 2026-08. The ONLY writer of organizations.suspended_at /
-- suspended_reason / deleted_at / purge_after. Containment:
--   * takes the exact organization id the platform session named;
--   * writes four columns and returns void — it can read nothing out;
--   * REVOKE ALL FROM PUBLIC; EXECUTE to app_platform ALONE. app_rw cannot
--     call it, and §8's column-level UPDATE grant means app_rw cannot write
--     those columns directly either. So a tenant CANNOT LIFT ITS OWN
--     SUSPENSION — and neither can an impersonating admin, who is app_rw
--     exactly like the tenant (PLAT-T08b).
--   * VOLATILE (default) because it writes.
CREATE FUNCTION platform_set_org_lifecycle(
    p_org uuid,
    p_suspended_at timestamptz,
    p_suspended_reason text,
    p_deleted_at timestamptz,
    p_purge_after timestamptz) RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = public, pg_temp AS $$
    UPDATE organizations
       SET suspended_at     = p_suspended_at,
           suspended_reason = p_suspended_reason,
           deleted_at       = p_deleted_at,
           purge_after      = p_purge_after
     WHERE id = p_org
$$;

RESET ROLE;

ALTER FUNCTION platform_org_search(text) OWNER TO app_definer;
ALTER FUNCTION platform_set_org_lifecycle(uuid, timestamptz, text, timestamptz, timestamptz)
    OWNER TO app_definer;

REVOKE ALL ON FUNCTION platform_org_search(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION platform_set_org_lifecycle(uuid, timestamptz, text, timestamptz, timestamptz)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION platform_org_search(text) TO app_platform;
GRANT EXECUTE ON FUNCTION platform_set_org_lifecycle(uuid, timestamptz, text, timestamptz, timestamptz)
    TO app_platform;

-- app_definer needs to be able to read organizations for the lifecycle UPDATE's
-- WHERE clause and write the four columns. It already holds SELECT (0001:278).
GRANT UPDATE (suspended_at, suspended_reason, deleted_at, purge_after)
    ON organizations TO app_definer;

-- ---------------------------------------------------------------------------
-- 8. Grants.
--
-- 0001:273 ran `GRANT ... ON ALL TABLES IN SCHEMA public TO app_rw`, and
-- ALTER DEFAULT PRIVILEGES keeps granting app_rw everything app_owner creates.
-- Both would have handed app_rw full access to all four platform tables. The
-- REVOKEs below are therefore NOT belt-and-braces — they are the only thing
-- standing between the tenant role and the platform identity store.
-- ---------------------------------------------------------------------------
REVOKE ALL ON platform_admins          FROM app_rw;
REVOKE ALL ON platform_sessions        FROM app_rw;
REVOKE ALL ON impersonation_sessions   FROM app_rw;
REVOKE ALL ON platform_audit_logs      FROM app_rw;
REVOKE ALL ON SEQUENCE platform_audit_logs_id_seq FROM app_rw;

-- platform_admins gets no DELETE, for anyone: admins are DISABLED, never
-- deleted, so platform_audit_logs.platform_admin_id never fires its
-- ON DELETE SET NULL in normal operation and history keeps its actor.
GRANT SELECT, INSERT, UPDATE         ON platform_admins        TO app_platform;
GRANT SELECT, INSERT, UPDATE, DELETE ON platform_sessions      TO app_platform;
GRANT SELECT, INSERT, UPDATE         ON impersonation_sessions TO app_platform;

-- APPEND ONLY. No UPDATE. No DELETE. Not for support, not for an Owner, not for
-- any application role that exists or will exist. This is the one place where an
-- application bug and a malicious admin have the same shape, so the guarantee
-- cannot live in application code. AUD-T02 asserts it at the database level, as
-- each role, not through the API. Trimming is done by the migration superuser
-- through `platformctl trim-audit`, which records its own entry first.
GRANT SELECT, INSERT ON platform_audit_logs TO app_platform;
GRANT USAGE, SELECT ON SEQUENCE platform_audit_logs_id_seq TO app_platform;

-- app_platform holds NO GRANT ON ANY TENANT TABLE, ever (ISO-T14). A direct
-- `select * from products` as app_platform must ERROR with permission denied —
-- not return zero rows. The two failure modes mean different things and the test
-- asserts the error.

-- ---------------------------------------------------------------------------
-- 9. organizations — column-level UPDATE re-grant.
--
-- 0001 gave app_rw table-level UPDATE on organizations. That now includes the
-- four lifecycle columns, which would let a tenant admin — or an impersonating
-- platform admin, who runs as app_rw — clear their own suspension with a crafted
-- write. Narrow it to the columns the team-settings feature actually updates
-- (org/store.go:311 writes name and logo_url; the trigger writes updated_at).
--
-- Column-level grants are not additive with the table-level one, so the REVOKE
-- must come first.
-- ---------------------------------------------------------------------------
REVOKE UPDATE ON organizations FROM app_rw;
GRANT  UPDATE (name, slug, logo_url, updated_at) ON organizations TO app_rw;

COMMIT;

ANALYZE platform_admins;
ANALYZE platform_sessions;
ANALYZE impersonation_sessions;
ANALYZE platform_audit_logs;
