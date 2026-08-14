-- 0011_product_variants.sql — per-product variant sets, the from-price column,
-- and the searchable variant index.
--
-- Owns: product_variants, products.option_names / variant_index / has_variants,
-- the widened products.search_vector, and product_images_org_id_key.
--
-- Depends on:
--   0001 — organizations, app_current_org(), set_updated_at(), app_owner/app_rw,
--          citext, pgcrypto.
--   0003 — products, and specifically CONSTRAINT products_org_id_key
--          UNIQUE (organization_id, id), targeted below in exactly that column
--          order; plus the search_vector expression this file widens.
--   0004 — product_images.
--
-- Nothing here depends on 0010 (brands) or 0012 (curations); this file closes the
-- numbering gap between them and applies cleanly whatever those two contain.
--
-- LOAD-BEARING NOTES
--
--  * The 100-variant ceiling is DECLARATIVE, exactly as the 10-image cap in 0004:
--    CHECK (position BETWEEN 0 AND 99) + UNIQUE (product_id, position) gives 100
--    slots, so a 101st row is unrepresentable regardless of concurrency. No
--    counting trigger: an AFTER INSERT doing SELECT count(*) is not race-free
--    under READ COMMITTED. The unique is DEFERRABLE so a full reorder can permute
--    every position in one UPDATE (as uq_images_product_sort in 0004).
--
--  * ONE INVARIANT LIVES IN GO, NOT HERE: cardinality(option_values) must equal
--    cardinality(products.option_names) for the parent row. That is a cross-row
--    condition and a CHECK cannot see it. It is enforced at a single store
--    chokepoint (product.Store.ReplaceVariants) which replaces the entire set
--    atomically under a product-row lock — safe ONLY because VAR-07 guarantees
--    option names and the whole variant set are always written together, through
--    one function. ADDING A SECOND WRITE PATH TO THIS TABLE BREAKS THAT ARGUMENT:
--    the invariant must be promoted to a CONSTRAINT TRIGGER first. See
--    docs/02 §3.6b and docs/design/variants-contract.md §9.
--
--    Reviewed and accepted for v3 on these grounds: app_rw must retain
--    INSERT/UPDATE/DELETE (the one write path runs as app_rw), so no
--    privilege-level enforcement is available; the mechanical test
--    product.TestSingleVariantWritePath converts the decay of a code-shaped
--    control from silent to loud; and the drift detector in §9 of the contract is
--    the detection of last resort.
--
--  * search_vector is GENERATED ALWAYS ... STORED and must be DROPped and re-ADDed
--    to widen the expression, which rewrites products and rebuilds
--    idx_products_search. NOT converted to a trigger: a generated expression may
--    reference other columns of the SAME row — which is exactly what
--    variant_index is for — and a trigger reintroduces the drift window 0003
--    deliberately closed.
--
--  * COST. This migration takes ACCESS EXCLUSIVE on products twice (the
--    has_variants generated column; the DROP/ADD of search_vector) plus a GIN
--    rebuild, all in one transaction: every tenant's product reads and writes
--    block for the duration. Sub-second at the 10k-product target, and today paid
--    only at database initialisation because there is no runtime migrator
--    (ADR 0023 q11). It is the largest single migration cost in the release.
--
--  * NO SECURITY DEFINER FUNCTION. Every write path is a request that has already
--    proven a tenant. The ADR 0025 register stays at seven.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. Composite-FK target on product_images
--
-- products and categories already have theirs. product_variants.image_id needs
-- one for the same defence-in-depth reason: FK validation BYPASSES RLS on the
-- referenced table, so a bare `image_id REFERENCES product_images(id)` would
-- happily accept another tenant's uuid.
-- ---------------------------------------------------------------------------
ALTER TABLE product_images
    ADD CONSTRAINT product_images_org_id_key UNIQUE (organization_id, id);

-- ---------------------------------------------------------------------------
-- 2. products — the v3 variant columns
-- ---------------------------------------------------------------------------
ALTER TABLE products
    ADD COLUMN option_names  text[] NOT NULL DEFAULT '{}',
    ADD COLUMN variant_index text,
    ADD CONSTRAINT products_option_names_len
        CHECK (cardinality(option_names) <= 3),
    ADD CONSTRAINT products_variant_index_len
        CHECK (variant_index IS NULL OR char_length(variant_index) <= 65536);

-- has_variants is GENERATED rather than a maintained flag: it cannot drift, and
-- it is indexable, which is what backs the ?has_variants= filter.
ALTER TABLE products
    ADD COLUMN has_variants boolean
        GENERATED ALWAYS AS (cardinality(option_names) > 0) STORED;

-- ---------------------------------------------------------------------------
-- 3. Widen search_vector
--
-- DROP COLUMN cascades to idx_products_search, so the index is recreated below.
-- variant_index carries weight 'A' with the 'simple' configuration, alongside
-- name and sku: a SKU or an option value must survive un-stemmed.
--
-- variant_index is deliberately NOT added to idx_products_name_trgm or
-- idx_products_sku_trgm. Partial (trigram) match on a variant SKU is out of scope
-- for v3 and VAR-T13 asserts it is not expected.
-- ---------------------------------------------------------------------------
ALTER TABLE products DROP COLUMN search_vector;

ALTER TABLE products
    ADD COLUMN search_vector tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('simple',  coalesce(name, '')),          'A') ||
        setweight(to_tsvector('simple',  coalesce(sku::text, '')),     'A') ||
        setweight(to_tsvector('simple',  coalesce(variant_index, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(description, '')),   'B')
    ) STORED;

CREATE INDEX idx_products_search ON products USING GIN (search_vector);

-- Backs ?has_variants=. Partial on true: the false case is the majority and is
-- served by the existing org indexes.
CREATE INDEX idx_products_org_has_variants
    ON products (organization_id) WHERE has_variants;

-- ---------------------------------------------------------------------------
-- 4. product_variants
-- ---------------------------------------------------------------------------
CREATE TABLE product_variants (
    id               uuid          PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id  uuid          NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    product_id       uuid          NOT NULL REFERENCES products(id)      ON DELETE CASCADE,
    option_values    text[]        NOT NULL,
    sku              citext,
    price            numeric(12,2) NOT NULL DEFAULT 0,
    compare_at_price numeric(12,2),
    weight_grams     integer,
    image_id         uuid,
    is_active        boolean       NOT NULL DEFAULT true,
    position         smallint      NOT NULL,
    created_at       timestamptz   NOT NULL DEFAULT now(),
    updated_at       timestamptz   NOT NULL DEFAULT now(),

    CONSTRAINT variants_price_ck     CHECK (price >= 0),
    CONSTRAINT variants_compare_ck   CHECK (compare_at_price IS NULL OR compare_at_price >= 0),
    CONSTRAINT variants_weight_ck    CHECK (weight_grams IS NULL OR weight_grams >= 0),
    CONSTRAINT variants_sku_len      CHECK (sku IS NULL OR char_length(sku) BETWEEN 1 AND 64),

    -- 1..3 values. Equality with the parent's option count is the Go invariant.
    CONSTRAINT variants_values_len   CHECK (cardinality(option_values) BETWEEN 1 AND 3),
    -- No blank option value can be stored, even if the chokepoint is bypassed.
    CONSTRAINT variants_values_blank CHECK (NOT ('' = ANY(option_values))),
    -- Bounds variant_index, and with it the generated tsvector.
    CONSTRAINT variants_values_size  CHECK (char_length(array_to_string(option_values, ' ')) <= 200),

    -- 100 slots. A 101st row is unrepresentable.
    CONSTRAINT variants_position_ck  CHECK (position BETWEEN 0 AND 99),

    -- One row per option combination within a product.
    CONSTRAINT uq_variants_combo     UNIQUE (product_id, option_values),

    CONSTRAINT variants_product_same_org_fkey
        FOREIGN KEY (organization_id, product_id)
        REFERENCES products (organization_id, id) ON DELETE CASCADE,
    -- The column list is mandatory, not stylistic: a bare ON DELETE SET NULL sets
    -- EVERY referencing column to NULL, including the NOT NULL organization_id,
    -- so deleting an image would fail instead of detaching it.
    CONSTRAINT variants_image_same_org_fkey
        FOREIGN KEY (organization_id, image_id)
        REFERENCES product_images (organization_id, id) ON DELETE SET NULL (image_id)
);

ALTER TABLE product_variants
    ADD CONSTRAINT uq_variants_position UNIQUE (product_id, position)
    DEFERRABLE INITIALLY IMMEDIATE;

-- Variant SKUs share the product SKU namespace per tenant, but only when set.
CREATE UNIQUE INDEX uq_variants_org_sku
    ON product_variants (organization_id, sku) WHERE sku IS NOT NULL;

CREATE INDEX idx_variants_product ON product_variants (product_id, position);
CREATE INDEX idx_variants_org     ON product_variants (organization_id);
-- Backs the from-price recompute: min(price) over active variants.
CREATE INDEX idx_variants_active_price
    ON product_variants (product_id, price) WHERE is_active;

CREATE TRIGGER product_variants_set_updated_at BEFORE UPDATE ON product_variants
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- ---------------------------------------------------------------------------
-- 5. Row Level Security — template copied verbatim from 0001 §7.
-- ---------------------------------------------------------------------------
ALTER TABLE product_variants ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_variants FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON product_variants
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 6. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON product_variants TO app_rw;

RESET ROLE;

COMMIT;

-- Not decoration: the rewrite above invalidates the statistics
-- idx_products_org_price selection depends on, and VAR-T09 asserts the price
-- filter and sort still use that index.
ANALYZE products;
ANALYZE product_variants;
