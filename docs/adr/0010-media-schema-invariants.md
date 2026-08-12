# 0010 — Media schema: no `UNIQUE (storage_key)`, a slot-assigning trigger, and a deletions outbox

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** ruling **R10**; cross-feature contract **item 17**; `e-commerce-api/migrations/0004_product_images.sql:66, 83, 96–104, 128–134, 184`; tests **MED-T03**, **MED-T04**

## Context

The media design's DDL carried `UNIQUE (storage_key)`. That breaks products'
`duplicate` endpoint, which copies image *references* — two rows legitimately
share one storage key. Separately, the 10-image cap and the reorder operation
have to coexist, and `ON DELETE CASCADE` from `products` would orphan S3 objects
invisibly.

## Decision

**Drop `UNIQUE (storage_key)`** (R10). Key uniqueness at registration is
enforced instead by the org-scoped single-use Redis intent plus an org-prefix
check (ADR 0008).

**No counting trigger for the 10-image cap** (item 17). Instead
`CHECK (sort_order >= 0 AND sort_order <= 9)` plus a **deferrable**
`UNIQUE (product_id, sort_order)` makes an 11th row physically impossible and
lets a reorder permute all slots in a single `UPDATE`. The store's product-row
lock turns the collision into a friendly 409 (MED-T03).

**A second trigger `media_assign_slot`** (`trg_product_images_slot`) was added
(R10). Products' `image_ids` attach path sets `product_id` and knows nothing
about `sort_order`, so without it that path collides with the deferrable unique
constraint. It does not fire on reorder.

**A GC trigger + `media_deletions` outbox.** `trg_product_images_gc` enqueues a
purge row on delete — only for the **last** reference to a storage key, which is
what makes the dropped uniqueness safe. This closes MED-T04, where a cascade
from `products` would otherwise orphan objects silently.

`product_id` is **nullable**, required by products-contract §13 (detach = NULL),
which is what lets the uploader register detached images before a product exists.

## Consequences

- `media_deletions` is written with `db.WithTx`, **not** `WithTenantTx` — it is a
  fourth non-RLS table beyond the three the foundation contract §1 lists. R10
  records this as a divergence from that contract.
- Deletion is eventually consistent: the row is gone immediately, the S3 object
  goes when the sweeper (`idx_media_deletions_sweep`, `attempts < 10`) runs.
- `DeletePrefix` uses per-object deletes rather than batch `DeleteObjects`: the
  batch body-checksum requirement is inconsistently implemented across
  S3-compatible stores (MinIO returned 400).
- Anyone adding an attach path must respect `media_assign_slot` rather than
  setting `sort_order` themselves.
