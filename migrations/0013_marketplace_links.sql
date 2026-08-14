-- 0013_marketplace_links.sql — up to 8 outbound marketplace links per product.
--
-- Owns: the `marketplace` enum, product_marketplace_links, its policy, its
-- indexes and its constraints. Nothing else. There is no new column on products.
--
-- Depends on:
--   0001 — organizations, app_current_org(), the app_owner/app_rw roles.
--   0003 — products, and specifically CONSTRAINT products_org_id_key
--          UNIQUE (organization_id, id), which the composite FK below targets
--          in exactly that column order.
--
-- Nothing here depends on 0010..0012. `golang-migrate` tracks ONE version
-- integer, so this file must not be applied before 0010..0012 exist or those
-- three are permanently stranded (ADR 0023 q11: there is no runtime migrator,
-- so today the whole set applies only on a fresh volume).
--
-- ===========================================================================
-- THE SERVER NEVER DEREFERENCES THESE URLS (PRD §1.4).
--
-- The https-only CHECK below is NOT an SSRF control. https://127.0.0.1/,
-- https://169.254.169.254/latest/meta-data/ and https://billing.internal.svc/
-- all satisfy it, which is exactly the point. It exists so that javascript:,
-- data:, http: and protocol-relative //host can never reach an href a browser
-- renders.
--
-- The SSRF control is total abstention: no code path fetches the value at all.
-- That is enforced by tests, not by this file —
--   * tests/no_outbound_fetch_test.go   (static: the symbols are absent)
--   * tests/marketplace_links_test.go   (MKT-T06: a listener that fails at
--                                        TCP accept, across every code path)
--   * tests/main_test.go                (a deny-by-default RoundTripper, so a
--                                        future fetch breaks an EXISTING test)
-- Two defences, two threats, neither substituting for the other.
-- ===========================================================================
--
-- Other load-bearing choices:
--
--  * UNIQUENESS IS ON (product_id, position), NOT ON (product_id, marketplace).
--    Two Shopee storefronts on one product is legal (MKT-T05): `marketplace` is
--    a user-chosen classification, not an identity. uq_mkt_position is what
--    keeps the set an ordered list of at most 8 rather than a bag.
--
--  * THE 8-LINK CAP IS DECLARATIVE: CHECK (position BETWEEN 0 AND 7) plus
--    uq_mkt_position is exactly 8 slots per product, so a 9th row is
--    unrepresentable whatever the application does. No counting trigger — an
--    AFTER INSERT doing SELECT count(*) is not race-free under READ COMMITTED.
--    Same shape as the 10-image cap in 0004 and the 100-variant cap in 0011.
--    The friendly 422 LIMIT_EXCEEDED still comes from the application.
--
--  * `mkt_url_https`'s leading `^` IS LOAD-BEARING: Postgres `~` is unanchored.
--    The match is case-sensitive, so HTTPS:// is refused here exactly as
--    marketplacelink.Validate refuses it — no normalisation in either layer,
--    because a validator and a CHECK that disagree about what was checked is
--    how the bypass gets in.
--
--  * THERE IS NO updated_at COLUMN AND NO set_updated_at TRIGGER, deliberately
--    diverging from the RLS template. A link is never updated in place: the
--    replace-set deletes every row and re-inserts, so a mutation timestamp
--    would only ever equal created_at.
--
--  * NO SECURITY DEFINER FUNCTION. Nothing here sweeps across tenants; every
--    write is a request that has already proven one. The ADR 0025 register
--    stays at seven.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. The marketplace enum
--
-- `other` is the escape hatch that keeps the enum from being a lie: a tenant
-- listing somewhere we do not enumerate picks `other` rather than misfiling
-- under a brand name. Adding a member later is a migration — ALTER TYPE ...
-- ADD VALUE cannot be undone — which is why `other` absorbs the demand.
--
-- The value is TENANT-ASSERTED, never verified: nothing checks that a
-- `tokopedia` link points at a Tokopedia domain, and nothing can, because
-- knowing would require fetching the URL.
-- ---------------------------------------------------------------------------
CREATE TYPE marketplace AS ENUM (
    'tokopedia', 'shopee', 'lazada', 'tiktok_shop',
    'blibli', 'bukalapak', 'amazon', 'other'
);

-- ---------------------------------------------------------------------------
-- 2. product_marketplace_links
-- ---------------------------------------------------------------------------
CREATE TABLE product_marketplace_links (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    product_id      uuid        NOT NULL REFERENCES products(id)      ON DELETE CASCADE,
    marketplace     marketplace NOT NULL,
    label           text,
    url             text        NOT NULL,
    position        smallint    NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),

    -- Anchored and case-sensitive. See the header block: this defends the
    -- rendered href, NOT the network.
    CONSTRAINT mkt_url_https   CHECK (url ~ '^https://'),
    CONSTRAINT mkt_url_len     CHECK (char_length(url) BETWEEN 12 AND 2048),
    CONSTRAINT mkt_label_len   CHECK (label IS NULL OR char_length(label) <= 80),
    -- 8 slots per product, declaratively.
    CONSTRAINT mkt_position_ck CHECK (position BETWEEN 0 AND 7),

    -- Defence in depth, mirroring product_categories, product_images,
    -- product_variants and product_curations. Foreign-key validation BYPASSES
    -- RLS on the referenced table, so `product_id REFERENCES products(id)`
    -- alone would accept another tenant's uuid: the inserted row's own
    -- organization_id is the caller's, so WITH CHECK passes. This makes the
    -- cross-tenant row unrepresentable even for a superuser (ISO-T09).
    CONSTRAINT mkt_product_same_org_fkey
        FOREIGN KEY (organization_id, product_id)
        REFERENCES products (organization_id, id) ON DELETE CASCADE
);

-- DEFERRABLE INITIALLY IMMEDIATE is carried over from docs/02 §3.6c and is
-- currently UNEXERCISED: Replace deletes every row before inserting, so
-- positions never transiently collide. Kept because it costs nothing and an
-- in-place reorder — the obvious future change — would need it.
ALTER TABLE product_marketplace_links
    ADD CONSTRAINT uq_mkt_position UNIQUE (product_id, position)
    DEFERRABLE INITIALLY IMMEDIATE;

-- ---------------------------------------------------------------------------
-- 3. Indexes
--
-- idx_mkt_product serves both the whole-page load (WHERE product_id = ANY(...)
-- ORDER BY product_id, position) and the two ON DELETE CASCADE lookups, which
-- key on product_id. Without it every product deletion sequentially scans this
-- table across every organization.
--
-- idx_mkt_org is the cheatsheet's mandatory (organization_id) index. It keeps
-- the docs/02 name rather than the template's idx_product_marketplace_links_org.
-- ---------------------------------------------------------------------------
CREATE INDEX idx_mkt_product ON product_marketplace_links (product_id, position);
CREATE INDEX idx_mkt_org     ON product_marketplace_links (organization_id);

-- ---------------------------------------------------------------------------
-- 4. Row Level Security — template copied verbatim from 0001 §7, minus the
--    set_updated_at trigger (see the header: there is no updated_at column).
-- ---------------------------------------------------------------------------
ALTER TABLE product_marketplace_links ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_marketplace_links FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON product_marketplace_links
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 5. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON product_marketplace_links TO app_rw;

RESET ROLE;

COMMIT;

ANALYZE product_marketplace_links;
