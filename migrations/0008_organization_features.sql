-- 0008_organization_features.sql — per-tenant module flags.
--
-- Owns: the feature_key enum, organization_features, its RLS policy, its
--       updated_at trigger and its grants.
--
-- Depends on:
--   0001 — organizations, app_current_org(), set_updated_at(), the
--          app_owner/app_rw roles.
--   0007 — nothing semantically; it simply precedes this file. golang-migrate
--          tracks a single version integer, so every lower-numbered migration
--          must exist and apply before this one or it is stranded forever.
--
-- Does NOT create product_variants, brands, product_curations or
-- product_marketplace_links. Usage counters probe their tables with
-- to_regclass, so this migration is correct before any of them lands and needs
-- no change after.
--
-- updated_by references platform_admins CONCEPTUALLY and is deliberately NOT a
-- foreign key: platform_admins ships in 0009, a LATER migration, so the
-- constraint could not be written here even if it were wanted. It also means
-- the record survives an admin being removed.

BEGIN;

SET ROLE app_owner;

CREATE TYPE feature_key AS ENUM (
    'brands', 'variants', 'featured', 'marketplace_links'
);

-- ---------------------------------------------------------------------------
-- organization_features — the SPARSE override table.
--
-- A row means "this organization made an explicit choice". The ABSENCE of a row
-- means "use the shipped default", which lives in application config
-- (feature/features.json), next to plan/plans.json. That is why there is no
-- backfill here and none when a fifth module is added: every existing
-- organization already means "the default" by having no row.
--
-- No `id` column. (organization_id, feature) is the natural key and the primary
-- key. There is at most one row per organization per module, which is what makes
-- INSERT ... ON CONFLICT DO UPDATE the whole write path.
--
-- No `created_at`. A row is created and updated by the same act; updated_at
-- answers both questions, and activity_logs holds the history.
--
-- `enabled` is NOT NULL and has no DEFAULT. A NULL enabled would be a third
-- state meaning "default", and the absence of the row already means that — two
-- representations of one state is the bug this avoids. No default forces every
-- write to state its intent.
--
-- updated_by is ATTRIBUTION ONLY. Nothing reads it to make a decision, no code
-- path authorizes on it, and it is never returned to a tenant. It is not
-- validated at write time (no FK, no such table yet), so treating it as an
-- authorization input would be trusting an unvalidated uuid. Do not add an FK
-- later either: rows written by a since-deleted admin must survive.
-- ---------------------------------------------------------------------------
CREATE TABLE organization_features (
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    feature         feature_key NOT NULL,
    enabled         boolean     NOT NULL,
    updated_by      uuid,                      -- platform_admins(id); NOT an FK, see header
    updated_at      timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (organization_id, feature)
);

ALTER TABLE organization_features ENABLE ROW LEVEL SECURITY;
ALTER TABLE organization_features FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON organization_features
  FOR ALL TO app_rw
  USING      (organization_id = (SELECT app_current_org()))
  WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- GRANTS — full SELECT/INSERT/UPDATE/DELETE to app_rw, permanently.
--
-- Do NOT "harden" this to SELECT-only in a later migration. It looks like an
-- easy win — the table is only ever written by a platform admin, so why let the
-- tenant role write it at all? — and it would break the admin console.
--
-- The reason: app_platform holds NO grants on tenant tables by design
-- (docs/02 §4.1), and organization_features IS a tenant table. So app_platform
-- cannot be the writer here. The platform admin writes a flag through a
-- tenant-scoped db.WithTenantTxAs for the one target organization — the same
-- re-entry path impersonation uses, and the same path the backend cheat sheet
-- names as containment rule 1 ("re-enter under a tenant the caller already
-- proved"). That connection runs as app_rw. Revoking INSERT/UPDATE/DELETE from
-- app_rw therefore revokes them from the only writer that exists.
--
-- What actually stops a tenant writing its own flags is not a missing grant:
--   1. No tenant route reads or writes flag state at all (FEAT-T07). The only
--      flag data a tenant session ever receives is four booleans in
--      GET /auth/me, and web.Decode sets DisallowUnknownFields so a "features"
--      key in any request body is a 400.
--   2. The WITH CHECK above: a write can only ever name the transaction's own
--      organization, so even a bug cannot cross a tenant boundary.
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON organization_features TO app_rw;

CREATE TRIGGER organization_features_set_updated_at BEFORE UPDATE
    ON organization_features
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- No idx_organization_features_org.
--
-- The RLS template in CHEATSHEET-backend.md mandates
-- CREATE INDEX idx_<t>_org ON <t> (organization_id). Here the PRIMARY KEY index
-- on (organization_id, feature) already leads with organization_id, so it
-- serves every organization_id predicate the policy generates. A second index
-- would be redundant and would only slow writes. This is the one deliberate
-- deviation from the template — keep this comment so nobody "restores" it.
-- ---------------------------------------------------------------------------

COMMIT;

ANALYZE organization_features;
