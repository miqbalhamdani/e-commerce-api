-- 0012_product_curations.sql — the featured-products curation list.
--
-- Owns: product_curations, its policy, its indexes and its constraints. Nothing
-- else. There is no is_featured boolean on products and no surrogate id here.
--
-- Depends on:
--   0001 — organizations, users, app_current_org(), the app_owner/app_rw roles.
--   0003 — products, and specifically CONSTRAINT products_org_id_key
--          UNIQUE (organization_id, id), which the composite FK below targets
--          in exactly that column order.
--
-- Nothing here depends on 0010 or 0011 (claimed by other features in this run),
-- so this file applies cleanly whatever those two contain.
--
-- Design notes that are load-bearing:
--
--  * THE PRIMARY KEY IS THE NATURAL KEY, (organization_id, product_id). A
--    product is featured at most once, the pair is the referencing side of the
--    composite same-org FK so that FK needs no index of its own, and no API
--    exposes a curation-row identity. The resource is the LIST; individual rows
--    have no URL, which is what makes replace-the-whole-list the only write
--    shape.
--
--  * `position` IS AN ORDERING KEY, NOT THE EXPOSED RANK. It is unique per
--    organization and monotonic, but it is NOT guaranteed dense: a product
--    deletion removes its curation row by FK cascade with no application code
--    running at all, which leaves a gap. Every read path therefore exposes
--        row_number() OVER (ORDER BY position) - 1
--    so the gap is invisible above the store layer and "#3 in Featured" copy
--    stays true with no compaction pass. Nothing may assume density.
--    Recompacting on cascade delete would need a trigger on a table another
--    feature owns and buys nothing, because a dense stored column would still
--    need the same ORDER BY in every read.
--
--  * THERE IS NO COUNTING TRIGGER for the 50-entry cap, for the same reason
--    product_images (0004) has none: a row-level AFTER INSERT that does
--    SELECT count(*) is not race-free under READ COMMITTED, and making it
--    correct needs the advisory lock curation/store.go already takes. The cap is
--    declarative instead:
--        CHECK (position BETWEEN 0 AND 49)  +  UNIQUE (organization_id, position)
--    is exactly 50 slots per organization, so a 51st row is physically
--    impossible whatever the application does. The friendly
--    422 LIMIT_EXCEEDED still comes from the handler; the constraints are the
--    backstop.
--
--  * THE UNIQUE CONSTRAINT IS DEFERRABLE so a full permutation applies in one
--    statement. Swapping positions 0 and 1 transiently duplicates a position
--    mid-statement; SET CONSTRAINTS ... DEFERRED re-checks once at COMMIT, when
--    the permutation is complete. Same mechanism as uq_images_product_sort.
--
--  * THERE IS NO updated_at COLUMN and therefore NO set_updated_at TRIGGER. A
--    curation row has exactly one mutable field (position); its history is the
--    activity log, and a row-level timestamp on a reorder that touches 50 rows
--    would say nothing the log does not. The cheatsheet's trigger line is
--    deliberately omitted and this paragraph is the record of that.
--
--  * NO SECURITY DEFINER FUNCTION. Every write path is a request that has
--    already proven a tenant; there is no sweeper and no untenanted work. The
--    ADR 0025 register stays at seven.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. product_curations
-- ---------------------------------------------------------------------------
CREATE TABLE product_curations (
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    product_id      uuid        NOT NULL REFERENCES products(id) ON DELETE CASCADE,
    position        smallint    NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    created_by      uuid        REFERENCES users(id) ON DELETE SET NULL,

    PRIMARY KEY (organization_id, product_id),

    -- 50 slots per organization, declaratively. Combined with
    -- uq_curations_position below this makes a 51st row physically impossible.
    CONSTRAINT curations_position_ck CHECK (position BETWEEN 0 AND 49),

    -- Defence in depth, mirroring product_categories and product_images.
    -- Foreign-key validation BYPASSES RLS on the referenced table, so
    -- `product_id REFERENCES products(id)` alone would accept another tenant's
    -- uuid. This makes the cross-tenant row unrepresentable even for a
    -- superuser (ISO-T09).
    CONSTRAINT curations_product_same_org_fkey
        FOREIGN KEY (organization_id, product_id)
        REFERENCES products (organization_id, id) ON DELETE CASCADE
);

ALTER TABLE product_curations
    ADD CONSTRAINT uq_curations_position UNIQUE (organization_id, position)
    DEFERRABLE INITIALLY IMMEDIATE;

-- ---------------------------------------------------------------------------
-- 2. Indexes
--
-- idx_curations_org is the cheatsheet's mandatory (organization_id) index with
-- `position` appended: same leading column, so it serves the tenant predicate
-- identically, and additionally serves ORDER BY c.position as an ordered range
-- scan with no sort node.
--
-- idx_curations_product exists because the PRIMARY KEY leads with
-- organization_id, so product_id alone is the leading column of no index. BOTH
-- FKs referencing products cascade on delete and the cascade looks rows up by
-- product_id — without this index every product deletion sequentially scans the
-- whole table across every organization (500 scans for a 500-id bulk delete).
-- It also serves the `?featured=` EXISTS subquery on the product list.
-- docs/02 §3.6d omitted it; corrected there this run.
-- ---------------------------------------------------------------------------
CREATE INDEX idx_curations_org     ON product_curations (organization_id, position);
CREATE INDEX idx_curations_product ON product_curations (product_id);

-- ---------------------------------------------------------------------------
-- 3. Row Level Security — template copied verbatim from 0001 §7.
--
-- docs/02 §769 lists product_curations among the tables that get the standard
-- policy; §3.6d showed only the columns. This block is the omission, corrected.
-- ---------------------------------------------------------------------------
ALTER TABLE product_curations ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_curations FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON product_curations
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 4. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON product_curations TO app_rw;

RESET ROLE;

COMMIT;

ANALYZE product_curations;
