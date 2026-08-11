-- 0004_product_images.sql — product image metadata, the S3 garbage-collection
-- outbox, and the slot invariants that cap a product at ten images.
--
-- Owns: product_images, media_deletions, their policies, indexes and triggers.
--
-- Depends on:
--   0001 — organizations, app_current_org(), the app_owner/app_rw roles.
--   0003 — products, and specifically CONSTRAINT products_org_id_key
--          UNIQUE (organization_id, id), which the composite FK below targets
--          in exactly that column order.
--
-- Design notes that are load-bearing:
--
--  * There is NO counting trigger for the ten-image cap. A row-level
--    AFTER INSERT that does SELECT count(*) is not race-free under READ
--    COMMITTED, and making it correct needs the same product-row lock the store
--    already takes. Instead the cap is declarative:
--        CHECK (sort_order BETWEEN 0 AND 9)  +  UNIQUE (product_id, sort_order)
--    gives exactly ten slots per product, so an eleventh row is physically
--    impossible regardless of concurrency. The friendly 409 still comes from
--    media/store.go, which counts under SELECT ... FOR UPDATE; the constraints
--    are the backstop.
--
--  * The unique constraint is DEFERRABLE so a reorder can permute every row in
--    a single UPDATE. Swapping slots 0 and 1 transiently duplicates a
--    sort_order mid-statement; deferring re-checks once at COMMIT, when the
--    permutation is complete.
--
--  * There IS a trigger, for two things the store can never see:
--      - media_enqueue_deletion(): ON DELETE CASCADE from products and
--        organizations fires without any media code running. Without capture,
--        deleting a product silently orphans its S3 objects forever.
--      - media_assign_slot(): the products feature attaches images by setting
--        product_id (POST/PATCH /products image_ids, and duplicate), and it
--        neither knows nor should know about sort_order. The trigger allocates
--        the lowest free slot on attach so that path cannot collide.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. product_images
--
-- product_id is NULLABLE on purpose: an image may be registered before the
-- product exists (the create-product form uploads first, then submits
-- image_ids), and PATCH detaches by setting product_id = NULL rather than
-- deleting the row. NULLs are distinct in a unique constraint, so detached
-- rows never contend for a slot.
--
-- storage_key is NOT unique: POST /products/{id}/duplicate copies image
-- REFERENCES — new rows pointing at the same stored object. The single-use
-- guarantee on registration comes from the Redis upload intent, not from here.
-- ---------------------------------------------------------------------------
CREATE TABLE product_images (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    product_id      uuid        REFERENCES products(id) ON DELETE CASCADE,
    storage_key     text        NOT NULL,
    url             text        NOT NULL,
    thumb_url       text,
    alt_text        text,
    sort_order      integer     NOT NULL DEFAULT 0,
    created_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT product_images_sort_range CHECK (sort_order >= 0 AND sort_order <= 9),
    CONSTRAINT product_images_alt_len    CHECK (alt_text IS NULL OR char_length(alt_text) <= 300),
    CONSTRAINT product_images_key_len    CHECK (char_length(storage_key) BETWEEN 1 AND 1024),

    -- Defence in depth, mirroring product_categories: foreign-key validation
    -- BYPASSES RLS on the referenced table, so `product_id REFERENCES
    -- products(id)` alone would accept another tenant's uuid. This makes the
    -- cross-tenant row unrepresentable even for a superuser.
    CONSTRAINT product_images_product_same_org_fkey
        FOREIGN KEY (organization_id, product_id)
        REFERENCES products (organization_id, id) ON DELETE CASCADE
);

-- Supersedes a plain (product_id, sort_order) index: same columns, same order,
-- so it serves the ORDER BY sort_order lookup identically, and additionally
-- makes the ten-image cap a database invariant.
ALTER TABLE product_images
    ADD CONSTRAINT uq_images_product_sort UNIQUE (product_id, sort_order)
    DEFERRABLE INITIALLY IMMEDIATE;

CREATE INDEX idx_product_images_org ON product_images (organization_id);
CREATE INDEX idx_product_images_key ON product_images (storage_key);

-- ---------------------------------------------------------------------------
-- 2. media_deletions — the transactional outbox for S3 garbage collection.
--
-- Deliberately NOT tenant-scoped and never exposed through the API: the purge
-- worker runs without a tenant context (it is triggered by a sweeper, not a
-- request) and the rows hold nothing but opaque storage keys.
-- ---------------------------------------------------------------------------
CREATE TABLE media_deletions (
    id          bigserial   PRIMARY KEY,
    storage_key text        NOT NULL,
    enqueued_at timestamptz NOT NULL DEFAULT now(),
    attempts    integer     NOT NULL DEFAULT 0,
    last_error  text
);

CREATE INDEX idx_media_deletions_sweep ON media_deletions (enqueued_at) WHERE attempts < 10;

-- ---------------------------------------------------------------------------
-- 3. GC capture
--
-- Captures BOTH the explicit DELETE /media/images/{id} and every cascade from
-- product or organization deletion.
--
-- The NOT EXISTS guard is what makes POST /products/{id}/duplicate safe: a
-- duplicated product holds a second row pointing at the SAME storage_key, so
-- deleting one copy must not delete the shared object. Only the last reference
-- enqueues a purge.
--
-- One row per image, holding the ORIGINAL key. The purge worker deletes every
-- object under that key's directory (orig + the 200/800 variants), so the
-- variant extension — jpg or png, depending on whether the source had an alpha
-- channel — never has to be reproduced in SQL.
-- ---------------------------------------------------------------------------
CREATE FUNCTION media_enqueue_deletion() RETURNS trigger AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM product_images
         WHERE storage_key = OLD.storage_key AND id <> OLD.id
    ) THEN
        INSERT INTO media_deletions (storage_key) VALUES (OLD.storage_key);
    END IF;
    RETURN OLD;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_product_images_gc
    AFTER DELETE ON product_images
    FOR EACH ROW EXECUTE FUNCTION media_enqueue_deletion();

-- ---------------------------------------------------------------------------
-- 4. Slot allocation on attach
--
-- Fires only on INSERT and on an UPDATE that names product_id, so a reorder
-- (which sets sort_order alone) is untouched and its deferred permutation
-- still works.
--
-- Raising unique_violation rather than a bespoke SQLSTATE is deliberate: it is
-- literally a slot collision, and web.ErrorFrom already renders 23505 as a 409
-- for callers outside media that do not know about IMAGE_LIMIT_REACHED.
-- ---------------------------------------------------------------------------
CREATE FUNCTION media_assign_slot() RETURNS trigger AS $$
DECLARE
    slot integer;
BEGIN
    IF NEW.product_id IS NULL THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.product_id IS NOT DISTINCT FROM NEW.product_id THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM product_images
         WHERE product_id = NEW.product_id AND sort_order = NEW.sort_order AND id <> NEW.id
    ) THEN
        RETURN NEW;
    END IF;

    SELECT s.n INTO slot
      FROM generate_series(0, 9) AS s(n)
     WHERE NOT EXISTS (
        SELECT 1 FROM product_images
         WHERE product_id = NEW.product_id AND sort_order = s.n AND id <> NEW.id)
     ORDER BY s.n
     LIMIT 1;

    IF slot IS NULL THEN
        RAISE EXCEPTION 'product % already holds the maximum of 10 images', NEW.product_id
            USING ERRCODE = 'unique_violation', CONSTRAINT = 'uq_images_product_sort';
    END IF;

    NEW.sort_order := slot;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_product_images_slot
    BEFORE INSERT OR UPDATE OF product_id ON product_images
    FOR EACH ROW EXECUTE FUNCTION media_assign_slot();

-- ---------------------------------------------------------------------------
-- 5. Row Level Security — template copied verbatim from 0001 §7.
-- ---------------------------------------------------------------------------
ALTER TABLE product_images ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_images FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON product_images
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 6. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON product_images  TO app_rw;
GRANT SELECT, INSERT, UPDATE, DELETE ON media_deletions TO app_rw;
GRANT USAGE, SELECT ON SEQUENCE media_deletions_id_seq  TO app_rw;

RESET ROLE;

COMMIT;

ANALYZE product_images;
