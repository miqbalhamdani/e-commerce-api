-- 0002_categories.sql — hierarchical product categories.
--
-- Owns: category_status enum, the categories table, its RLS policy and indexes.
--
-- Does NOT create product_categories / products / product_images. Those belong
-- to 0003 and 0004. Migrations run in lexical order, so 0002 cannot reference a
-- table that does not exist yet. The category store READS product_categories at
-- runtime and probes for it with to_regclass first.
--
-- Runs as app_owner (granted to the migration user by 0001).

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. Enum
-- ---------------------------------------------------------------------------
CREATE TYPE category_status AS ENUM ('active', 'archived');

-- ---------------------------------------------------------------------------
-- 2. Table
--
-- depth is store-maintained (parent.depth + 1) and hard-capped at 2, giving a
-- maximum of three levels. The CHECK is the second, independent enforcer: if
-- the store's arithmetic is ever wrong the write fails rather than corrupting
-- the tree.
-- ---------------------------------------------------------------------------
CREATE TABLE categories (
    id              uuid            PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid            NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    parent_id       uuid,
    name            text            NOT NULL,
    slug            citext          NOT NULL,
    description     text,
    image_url       text,
    depth           smallint        NOT NULL DEFAULT 0,
    sort_order      integer         NOT NULL DEFAULT 0,
    status          category_status NOT NULL DEFAULT 'active',
    created_at      timestamptz     NOT NULL DEFAULT now(),
    updated_at      timestamptz     NOT NULL DEFAULT now(),

    CONSTRAINT categories_depth_ck      CHECK (depth BETWEEN 0 AND 2),
    CONSTRAINT categories_name_len      CHECK (char_length(name) BETWEEN 1 AND 120),
    CONSTRAINT categories_slug_len      CHECK (char_length(slug) BETWEEN 1 AND 140),
    CONSTRAINT categories_desc_len      CHECK (description IS NULL OR char_length(description) <= 2000),
    CONSTRAINT categories_image_url_len CHECK (image_url   IS NULL OR char_length(image_url)   <= 2048),
    CONSTRAINT categories_not_self_parent CHECK (parent_id IS NULL OR parent_id <> id),

    CONSTRAINT categories_org_slug_key UNIQUE (organization_id, slug),
    CONSTRAINT categories_org_name_key UNIQUE (organization_id, name),

    -- MANDATORY, and the column order is fixed as (organization_id, id).
    -- Two features depend on this one constraint:
    --   * the composite self-FK below, which makes cross-tenant reparenting
    --     fail at the database rather than only in the store;
    --   * migration 0003's defence-in-depth composite FK from
    --     product_categories (organization_id, category_id).
    -- Removing it or reordering the columns breaks 0003.
    CONSTRAINT categories_org_id_key UNIQUE (organization_id, id)
);

-- Composite self-FK. `parent_id REFERENCES categories(id)` on its own is
-- org-blind: a UUID belonging to another tenant satisfies it, and the RLS
-- WITH CHECK clause only validates the NEW row's organization_id, never the
-- parent's. This makes a cross-tenant parent a foreign-key violation.
-- MATCH SIMPLE (the default) skips the check when parent_id IS NULL, so roots
-- are unaffected.
ALTER TABLE categories
    ADD CONSTRAINT categories_parent_same_org_fkey
    FOREIGN KEY (organization_id, parent_id)
    REFERENCES categories (organization_id, id)
    ON DELETE RESTRICT;

CREATE TRIGGER categories_set_updated_at BEFORE UPDATE ON categories
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- 3. Indexes
-- ---------------------------------------------------------------------------
-- Always index the tenant key.
CREATE INDEX idx_categories_org ON categories (organization_id);

-- The tree read and the sibling lock: WHERE organization_id = ? AND parent_id
-- IS NOT DISTINCT FROM ? ORDER BY sort_order. Also serves the referential
-- probe for categories_parent_same_org_fkey, whose leading column is
-- organization_id.
CREATE INDEX idx_categories_org_parent ON categories (organization_id, parent_id, sort_order);

-- Partial index on parent_id alone. Root rows are the majority and stay out
-- of it; depth-1/2 rows make the ON DELETE RESTRICT probe an index scan.
CREATE INDEX idx_categories_parent ON categories (parent_id) WHERE parent_id IS NOT NULL;

-- No trigram index on name. ?search must return every match TOGETHER WITH its
-- ancestors so the breadcrumb stays renderable, which means the query has to
-- read the whole (tiny, depth-capped) tree either way and filter in Go. An
-- index here would only cost write amplification.

-- ---------------------------------------------------------------------------
-- 4. Row Level Security — template copied verbatim from 0001 §7.
-- ---------------------------------------------------------------------------
ALTER TABLE categories ENABLE ROW LEVEL SECURITY;
ALTER TABLE categories FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON categories
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 5. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON categories TO app_rw;

RESET ROLE;

COMMIT;
