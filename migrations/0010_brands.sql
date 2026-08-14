-- 0010_brands.sql — per-tenant brand catalogue.
--
-- Owns: the brands table, its RLS policy and indexes; products.brand_id and its
-- composite same-org FK; the 'brand' value of activity_entity. Does NOT touch
-- products.search_vector, option_names, variant_index or has_variants — those
-- belong to the variants migration.
--
-- Runs as app_owner (granted by 0001), which also supplies citext and pgcrypto.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. Table
--
-- name is citext, so "Nike" and "nike" collide WITHIN a tenant and coexist
-- ACROSS tenants — the per-tenant case-insensitive uniqueness products.sku
-- already relies on (ISO-T10).
-- ---------------------------------------------------------------------------
CREATE TABLE brands (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name            citext      NOT NULL,
    slug            citext      NOT NULL,
    description     text,
    website_url     text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT brands_name_len        CHECK (char_length(name) BETWEEN 1 AND 120),
    CONSTRAINT brands_slug_len        CHECK (char_length(slug) BETWEEN 1 AND 140),
    CONSTRAINT brands_desc_len        CHECK (description IS NULL OR char_length(description) <= 2000),
    CONSTRAINT brands_website_url_len CHECK (website_url IS NULL OR char_length(website_url) <= 2048),
    -- https only: the backstop behind the store's field-level 400, surviving any
    -- second write path. The server NEVER dereferences the value.
    CONSTRAINT brands_website_url_ck  CHECK (website_url IS NULL OR website_url ~ '^https://'),

    CONSTRAINT brands_org_name_key UNIQUE (organization_id, name),
    CONSTRAINT brands_org_slug_key UNIQUE (organization_id, slug),

    -- MANDATORY, column order fixed. Target of products_brand_same_org_fkey
    -- below; removing or reordering it breaks that constraint.
    CONSTRAINT brands_org_id_key UNIQUE (organization_id, id)
);

CREATE TRIGGER brands_set_updated_at BEFORE UPDATE ON brands
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- 2. Indexes
-- ---------------------------------------------------------------------------
-- Always index the tenant key. name second: the default sort and the ?search
-- predicate, and at <=1000 rows per tenant this prefix is the whole access path.
-- No trigram index — ILIKE over a bounded set does not earn one.
CREATE INDEX idx_brands_org ON brands (organization_id, name);

-- ---------------------------------------------------------------------------
-- 3. Row Level Security — template copied verbatim from 0001 §7.
-- ---------------------------------------------------------------------------
ALTER TABLE brands ENABLE ROW LEVEL SECURITY;
ALTER TABLE brands FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON brands
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 4. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON brands TO app_rw;

-- ---------------------------------------------------------------------------
-- 5. products.brand_id
--
-- Nullable and undefaulted: every existing row is unbranded, so this is a
-- metadata-only ADD COLUMN with no table rewrite. No backfill — "unbranded" is
-- the correct starting state for every pre-existing product.
-- ---------------------------------------------------------------------------
ALTER TABLE products ADD COLUMN brand_id uuid;

-- THE COLUMN LIST ON ON DELETE SET NULL IS MANDATORY, NOT STYLISTIC. A bare
-- `ON DELETE SET NULL` on a multi-column FK nulls EVERY referencing column,
-- including organization_id, which is NOT NULL — so a brand delete would fail
-- with a not-null violation instead of detaching. PostgreSQL 15+ accepts the
-- column list; 16 is the documented target. BRA-T07 asserts this by direct SQL.
--
-- The single-column form `brand_id REFERENCES brands(id)` is NOT acceptable: it
-- is org-blind and RLS WITH CHECK never validates the referenced brand's org
-- (ISO-T09). MATCH SIMPLE skips the check when brand_id IS NULL, so unbranded
-- products are unaffected.
ALTER TABLE products
    ADD CONSTRAINT products_brand_same_org_fkey
    FOREIGN KEY (organization_id, brand_id)
    REFERENCES brands (organization_id, id)
    ON DELETE SET NULL (brand_id);

-- Serves three readers: the grouped product-count subquery on GET /brands, the
-- ?brand_id= product filter, and the FK's referential probe (leading column
-- organization_id). Partial: unbranded rows are the majority and stay out.
CREATE INDEX idx_products_org_brand ON products (organization_id, brand_id)
    WHERE brand_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- 6. activity_entity
--
-- ALTER TYPE ... ADD VALUE is allowed in a transaction from PG 12, but the new
-- value CANNOT BE USED in that same transaction. Nothing below references
-- 'brand', so this is safe; do not add a seed or backfill that does.
-- ---------------------------------------------------------------------------
ALTER TYPE activity_entity ADD VALUE IF NOT EXISTS 'brand';

RESET ROLE;

COMMIT;
