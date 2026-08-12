# 0007 — Migration 0002 adds a composite self-FK and `UNIQUE (organization_id, id)`

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **items 3, 7, 8, 2**; `e-commerce-api/migrations/0002_categories.sql:48–92`; `migrations/0003_products.sql:104–116`

## Context

`docs/02-Data-Model-Schema-Design.md` §3.3 gives `categories` a plain
`parent_id REFERENCES categories(id)`. That permits cross-tenant reparenting:
FK validation bypasses RLS (the same mechanism as ADR 0003), so a category could
be given a parent belonging to another organization.

Two features independently asked for `UNIQUE (organization_id, id)` on
`categories` — categories to anchor the composite self-FK, products to hang a
defence-in-depth composite FK off `product_categories`. It is **one** constraint
and must be created once, in the migration that owns the table.

## Decision

Migration **0002 (categories)** creates, beyond the DDL in docs/02 §3.3:

- `categories_org_id_key UNIQUE (organization_id, id)` — column order fixed as
  `(organization_id, id)` so a single constraint serves both FKs (item 7).
- A composite self-FK `(organization_id, parent_id) → (organization_id, id)`.
  `MATCH SIMPLE` (the default) skips the check when `parent_id IS NULL`, so
  roots are unaffected. Cross-tenant reparenting now fails at the database
  (item 3).
- A partial index `ON categories (parent_id) WHERE parent_id IS NOT NULL` to
  serve the `ON DELETE RESTRICT` probe, since root rows are the majority.
- `categories_not_self_parent CHECK (parent_id IS NULL OR parent_id <> id)`.

Migration **0003 (products)** only *references* the unique constraint. It owns:

- `product_categories` with a **2-column** PK `(product_id, category_id)` per
  docs/02 §3.5, with `organization_id` as a non-key column carried for RLS
  (item 8 — the dispatch brief wrongly paraphrased a 3-column PK; the doc is
  correct).
- `product_categories.category_id … ON DELETE CASCADE` (item 2).

## Consequences

- Item 2's warning stands: a raw category delete would silently drop product
  links. The **product-count guard is the only thing preventing unannounced data
  loss**, and it runs in the same transaction with the category row locked
  `FOR UPDATE`. Products' phase 2 was told not to weaken the FK behaviour.
- The unique constraint is load-bearing for two features; dropping it breaks
  both 0002's self-FK and 0003's composite FKs.
- Categories' `store_test.go` created a stand-in `product_categories` via
  `CREATE TABLE IF NOT EXISTS` before 0003 existed, probing `to_regclass`
  (ruling R7). Products' phase 2 re-ran the full suite after 0003 landed and
  confirmed categories' 395 tests still passed.
