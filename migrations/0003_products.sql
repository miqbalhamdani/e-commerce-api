-- 0003_products.sql — the product catalogue.
--
-- Owns: product_status enum, products, product_categories, their RLS policies
-- and indexes.
--
-- Depends on:
--   0001 — organizations, users, activity_logs, app_current_org(),
--          set_updated_at(), the app_owner/app_rw roles, citext + pg_trgm.
--   0002 — categories, and specifically CONSTRAINT categories_org_id_key
--          UNIQUE (organization_id, id), which the composite FK below targets
--          in exactly that column order.
--
-- Does NOT create product_images. That belongs to 0004 (media). The product
-- store hydrates images through a to_regclass probe, so it is correct before
-- 0004 lands and needs no change after.

-- Extensions are re-issued defensively, as the migration superuser, before the
-- SET ROLE below: the generated tsvector column and the trigram indexes cannot
-- be created without them. Both already exist from 0001, so both are no-ops.
CREATE EXTENSION IF NOT EXISTS citext;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. Enum
-- ---------------------------------------------------------------------------
CREATE TYPE product_status AS ENUM ('draft', 'active', 'archived');

-- ---------------------------------------------------------------------------
-- 2. products
--
-- search_vector is GENERATED ALWAYS ... STORED rather than trigger-maintained:
-- there is no window in which an application bug can desynchronise the index
-- from the row. name/sku are indexed with the 'simple' configuration so SKUs
-- survive un-stemmed; description with 'english' so prose stems. The search
-- query ORs a tsquery from each configuration together (see product/search.go)
-- because querying with only one leaves half the vector unreachable.
--
-- Money is numeric(12,2), never float. The API serialises it as a string.
-- ---------------------------------------------------------------------------
CREATE TABLE products (
    id               uuid           PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id  uuid           NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name             text           NOT NULL,
    sku              citext         NOT NULL,
    description      text,
    price            numeric(12,2)  NOT NULL DEFAULT 0,
    compare_at_price numeric(12,2),
    cost             numeric(12,2),
    status           product_status NOT NULL DEFAULT 'draft',
    tags             text[]         NOT NULL DEFAULT '{}',
    search_vector    tsvector       GENERATED ALWAYS AS (
                         setweight(to_tsvector('simple',  coalesce(name, '')),                'A') ||
                         setweight(to_tsvector('simple',  coalesce(sku::text, '')),           'A') ||
                         setweight(to_tsvector('english', coalesce(description, '')),         'B')
                     ) STORED,
    created_by       uuid           REFERENCES users(id) ON DELETE SET NULL,
    created_at       timestamptz    NOT NULL DEFAULT now(),
    updated_at       timestamptz    NOT NULL DEFAULT now(),

    CONSTRAINT products_price_ck        CHECK (price >= 0),
    CONSTRAINT products_compare_at_ck   CHECK (compare_at_price IS NULL OR compare_at_price >= 0),
    CONSTRAINT products_cost_ck         CHECK (cost IS NULL OR cost >= 0),
    CONSTRAINT products_name_len        CHECK (char_length(name) BETWEEN 1 AND 200),
    CONSTRAINT products_sku_len         CHECK (char_length(sku)  BETWEEN 1 AND 64),
    CONSTRAINT products_desc_len        CHECK (description IS NULL OR char_length(description) <= 102400),
    CONSTRAINT products_tags_len        CHECK (cardinality(tags) <= 20),

    -- citext gives case-insensitive per-tenant SKU uniqueness for free:
    -- TSHIRT-BLU-M and tshirt-blu-m collide, which is what PRD-T01 wants.
    CONSTRAINT products_org_sku_key     UNIQUE (organization_id, sku),

    -- Mirrors categories_org_id_key. 0004 (media) needs it for the same
    -- defence-in-depth composite FK from product_images.
    CONSTRAINT products_org_id_key      UNIQUE (organization_id, id)
);

CREATE TRIGGER products_set_updated_at BEFORE UPDATE ON products
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- 3. product_categories
--
-- A pure join table: no surrogate id, 2-column primary key. Adding
-- organization_id to the key would buy nothing — product_id is a globally
-- unique uuid that already functionally determines the org — and would turn a
-- denormalisation bug into duplicate rows instead of a constraint violation.
--
-- organization_id is denormalized so RLS applies to the join table directly
-- (foundation contract §8). It is written from app_current_org(), never from
-- the request and never from the category row.
--
-- The composite FK is defence in depth for ISO-T04. The application's real
-- guard is the INSERT ... SELECT FROM categories chokepoint in
-- product/store.go: foreign-key validation BYPASSES RLS on the referenced
-- table, so `category_id REFERENCES categories(id)` alone happily accepts
-- another tenant's uuid. This constraint makes that row unrepresentable even
-- if the chokepoint is ever bypassed.
-- ---------------------------------------------------------------------------
CREATE TABLE product_categories (
    product_id      uuid NOT NULL REFERENCES products(id)      ON DELETE CASCADE,
    category_id     uuid NOT NULL REFERENCES categories(id)    ON DELETE CASCADE,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,

    PRIMARY KEY (product_id, category_id),

    CONSTRAINT product_categories_category_same_org_fkey
        FOREIGN KEY (organization_id, category_id)
        REFERENCES categories (organization_id, id) ON DELETE CASCADE,

    CONSTRAINT product_categories_product_same_org_fkey
        FOREIGN KEY (organization_id, product_id)
        REFERENCES products (organization_id, id) ON DELETE CASCADE
);

-- ---------------------------------------------------------------------------
-- 4. Indexes
--
-- Every composite leads with organization_id: RLS injects
-- `organization_id = app_current_org()` into every plan, so an org-leading
-- composite is the only shape the planner can use end to end.
-- ---------------------------------------------------------------------------
CREATE INDEX idx_products_org         ON products (organization_id);
CREATE INDEX idx_products_org_status  ON products (organization_id, status);
-- DESC in the definition matters: the default sort becomes a forward index
-- scan with no sort node.
CREATE INDEX idx_products_org_updated ON products (organization_id, updated_at DESC);
CREATE INDEX idx_products_org_price   ON products (organization_id, price);
CREATE INDEX idx_products_org_name    ON products (organization_id, name);

CREATE INDEX idx_products_search      ON products USING GIN (search_vector);
-- && is array-overlap (any-match). @> would be all-match, the wrong semantic.
CREATE INDEX idx_products_tags        ON products USING GIN (tags);
-- Trigram indexes back ILIKE '%q%' for q >= 3 chars, so typing "TSHI" finds
-- TSHIRT-BLU-M (PRD-T04, "SKU partial"). Below 3 chars the FTS branch carries.
CREATE INDEX idx_products_name_trgm   ON products USING GIN (name gin_trgm_ops);
CREATE INDEX idx_products_sku_trgm    ON products USING GIN ((sku::text) gin_trgm_ops);

-- Name and column list are load-bearing: category/store_test.go creates this
-- index with CREATE INDEX IF NOT EXISTS under the same name, which must become
-- a no-op once this migration has run.
CREATE INDEX idx_pc_category          ON product_categories (category_id);
CREATE INDEX idx_pc_org               ON product_categories (organization_id);

-- ---------------------------------------------------------------------------
-- 5. Row Level Security — template copied verbatim from 0001 §7.
--
-- product_categories gets its own policy keyed on its denormalized
-- organization_id, as mandated by the foundation contract §8.
-- ---------------------------------------------------------------------------
ALTER TABLE products ENABLE ROW LEVEL SECURITY;
ALTER TABLE products FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON products
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

ALTER TABLE product_categories ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_categories FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON product_categories
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 6. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON products           TO app_rw;
GRANT SELECT, INSERT, UPDATE, DELETE ON product_categories TO app_rw;

RESET ROLE;

COMMIT;

-- Give the planner statistics before first traffic. GIN plus composite
-- selection on an unanalyzed table produces bad plans that then stick.
ANALYZE products;
ANALYZE product_categories;
