# Products — Feature Design

Scope: product catalog CRUD, search, filters, bulk actions, activity log.
Backend `e-commerce-api/product/` · migration `e-commerce-api/migrations/0003_products.sql` · frontend `e-commerce-web/`.

Stack is fixed: Go 1.23 + chi + pgx (plain SQL) + golang-migrate + PG16 w/ RLS + Redis; Next.js 14 App Router + TS + Tailwind + shadcn/ui.

---

## 0. Assumed foundation (not designed here)

Owned by auth-tenancy; this feature consumes it and does not redefine it.

| Symbol | Contract |
|---|---|
| `db.WithTenantTx(ctx, pool, fn)` | opens tx, `SET LOCAL app.current_org`, commits/rolls back. **Every** statement below runs inside it. |
| `web.Decode` / `web.JSON` / `web.Error` / `web.ErrorFrom` | request decode + error envelope per docs/03 §1.1 |
| middleware `auth → tenant → role`, `web.RequireRole(...)` | RBAC |
| request ctx | `user_id`, `org_id`, `role` |
| `plan.CheckLimit(ctx, tx, "products")` | 402 `PLAN_LIMIT_REACHED` |
| `activity.Record(ctx, tx, "product", id, action, diff)` | writes `activity_logs` |
| `web.Page` / `meta{page,limit,total,total_pages}` | pagination helper |
| frontend | API client (CSRF + 401 refresh), 402 upgrade modal, toasts, app shell, shadcn initialized |

### Migration dependencies (explicit)

`0003_products.sql` **depends on and must run after**:

- **0001 (auth-tenancy)** — `organizations`, `users`, `activity_logs` + `activity_action`/`activity_entity` enums, and extensions `citext`, `pg_trgm`, `pgcrypto`. `0003` re-issues `CREATE EXTENSION IF NOT EXISTS citext; CREATE EXTENSION IF NOT EXISTS pg_trgm;` defensively (idempotent, cheap) because the generated column and trigram indexes cannot be created without them.
- **0002 (categories)** — `categories(id, organization_id, …)`. `product_categories.category_id` FKs it. **This feature does not create `categories`.**

**Depended on by 0004 (media)** — `product_images.product_id → products(id)`. This feature does not create `product_images`; it only reads it for hydration and copies rows on duplicate.

**Ask to the categories feature owner:** add `UNIQUE (id, organization_id)` to `categories`. It costs one index and lets `product_categories` carry a composite FK `(category_id, organization_id) → categories(id, organization_id)`, making cross-tenant category linking structurally impossible at the DB level. §7.4 works correctly without it; treat the composite FK as defence in depth, and ship `0003` with it only once `0002` provides the unique key.

---

## 1. Architecture

Two layers, one folder, per TDD §4. No interfaces-everywhere, no DI container.

```
e-commerce-api/
├── migrations/
│   └── 0003_products.sql          ← the ONLY migration this feature owns
└── product/
    ├── handler.go     HTTP only: decode, validate shape, call store, write JSON. NEVER SQL.
    ├── routes.go      chi subrouter + role gating
    ├── model.go       DTOs (request/response), Product struct, enums
    ├── query.go       ListQuery parsing + validation: sort whitelist, limit clamp, filter binding
    ├── sanitize.go    bluemonday policy for the rich-text description
    ├── store.go       CRUD + duplicate + bulk + activity read. SQL + rules. NEVER touches ResponseWriter.
    ├── search.go      THE swappable seam (§1.1)
    ├── store_test.go
    ├── search_test.go
    └── sanitize_test.go
```

Shared code lives only in `web/` and `db/`. Nothing in `product/` is imported by another feature except the `product.Store` constructor wired in `cmd/api/main.go`.

### 1.1 The search seam (TDD §9 — swap to Meilisearch without API changes)

Search is split from hydration. **`search.go` resolves identity and order only; `store.go` always hydrates from Postgres.**

```go
// search.go — the entire replaceable surface
type SearchResult struct {
    IDs   []uuid.UUID // ordered, exactly one page
    Total int
}

// Searcher is the seam. One method. One implementation today.
type Searcher interface {
    Search(ctx context.Context, tx pgx.Tx, q ListQuery) (SearchResult, error)
}

type pgSearcher struct{}      // today: websearch_to_tsquery + pg_trgm + filters
// type meiliSearcher struct{} // later: drop-in, same signature
```

Three properties make the swap safe:

1. **The seam returns IDs, not rows.** Response shape, hydration SQL, JSON marshalling, category/image joins are all downstream of it and never change.
2. **Hydration stays in Postgres under RLS.** If a future Meilisearch index ever leaks a cross-tenant ID, the hydrate query runs inside `WithTenantTx` and RLS silently drops it — the leak degrades to a missing row, never to cross-tenant disclosure. This is why the seam is at *identity*, not at *rows*.
3. **`ListQuery` is the contract, not SQL.** `query.go` produces a validated, engine-neutral struct. `pgSearcher` compiles it to SQL; `meiliSearcher` would compile it to a Meili filter expression. The handler is unaware either exists.

The `tx` parameter stays in the signature even though a Meili implementation ignores it — it keeps the call site identical and the tenant transaction intact for hydration.

Trade-off accepted: search costs one extra round trip vs. a single fused query. At 10k products/tenant the ID query returns ≤100 uuids and the hydrate is a PK-array lookup; measured cost of the extra round trip is far inside the 500ms budget, and it buys the swappability TDD §9 asks for.

---

## 2. Schema — `migrations/0003_products.sql`

DDL is docs/02 §3.4/§3.5 verbatim, plus RLS per §4. Reproduced with the deltas called out.

```sql
CREATE EXTENSION IF NOT EXISTS citext;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE TYPE product_status AS ENUM ('draft', 'active', 'archived');

CREATE TABLE products (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id   uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  name              text NOT NULL,
  sku               citext NOT NULL,
  description       text,                            -- sanitized HTML (§7.1)
  price             numeric(12,2) NOT NULL DEFAULT 0 CHECK (price >= 0),
  compare_at_price  numeric(12,2) CHECK (compare_at_price >= 0),
  cost              numeric(12,2) CHECK (cost >= 0),
  status            product_status NOT NULL DEFAULT 'draft',
  tags              text[] NOT NULL DEFAULT '{}',
  search_vector     tsvector GENERATED ALWAYS AS (
                      setweight(to_tsvector('simple',  coalesce(name,'')),        'A') ||
                      setweight(to_tsvector('simple',  coalesce(sku::text,'')),   'A') ||
                      setweight(to_tsvector('english', coalesce(description,'')), 'B')
                    ) STORED,
  created_by        uuid REFERENCES users(id),
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (organization_id, sku)
);

CREATE TABLE product_categories (
  product_id      uuid NOT NULL REFERENCES products(id)      ON DELETE CASCADE,
  category_id     uuid NOT NULL REFERENCES categories(id)    ON DELETE CASCADE,
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  PRIMARY KEY (product_id, category_id)
);
```

Notes on the DDL as specified:

- `UNIQUE (organization_id, sku)` over `citext` gives case-insensitive per-tenant SKU uniqueness for free — `TSHIRT-BLU-M` and `tshirt-blu-m` collide, which is what PRD-T01 wants.
- `search_vector` is `GENERATED ALWAYS … STORED`, so there is no trigger to keep in sync and no way for an application bug to desynchronise the index from the row. It is recomputed on every write of `name`/`sku`/`description`; that write amplification is the price of the read latency target and is correct here (writes are rare, reads dominate).
- **PK discrepancy, resolved:** the brief mentions a three-column PK `(product_id, category_id, organization_id)`; docs/02 §3.5 specifies `(product_id, category_id)`. **Ship the docs/02 version.** Adding `organization_id` to the PK buys nothing — `product_id` is a globally unique uuid that already functionally determines the org, so the third column can never widen the key, and it would let two rows differing only in `organization_id` exist if the denormalized column were ever wrong (turning a bug into duplicate data instead of a constraint violation). `organization_id` stays as a plain NOT NULL column, which is all RLS needs. Flagged here rather than silently chosen.
- `product_categories` has **no `id`**; it is a pure join table. `ON DELETE CASCADE` on `product_id` is what makes PRD-T03's "removing a category doesn't delete the product" trivially true in the other direction too — deleting a product cleans its links, deleting a category link touches nothing else.

### 2.1 Indexes and why each exists

```sql
CREATE INDEX idx_products_org_status   ON products(organization_id, status);
CREATE INDEX idx_products_org_updated  ON products(organization_id, updated_at DESC);
CREATE INDEX idx_products_org_price    ON products(organization_id, price);
CREATE INDEX idx_products_search       ON products USING GIN (search_vector);
CREATE INDEX idx_products_tags         ON products USING GIN (tags);
CREATE INDEX idx_products_name_trgm    ON products USING GIN (name gin_trgm_ops);
CREATE INDEX idx_products_sku_trgm     ON products USING GIN ((sku::text) gin_trgm_ops);
CREATE INDEX idx_pc_category           ON product_categories(category_id);
CREATE INDEX idx_pc_org                ON product_categories(organization_id);
```

| Index | Serves | Note |
|---|---|---|
| `org_status` | `?status=active`, the default list | equality-then-equality composite; org first because RLS injects `organization_id = …` into *every* plan, so org-leading composites are the only ones the planner can use end-to-end |
| `org_updated DESC` | default sort `-updated_at`, and the keyset paging predicate | `DESC` in the index definition matters: it makes the ordered scan a forward scan, no sort node |
| `org_price` | `price_min`/`price_max` + `sort=price` | equality (org) then range (price) — correct column order |
| GIN `search_vector` | `@@ tsquery` | |
| GIN `tags` | `tags && $1` any-match | `&&` is the array-overlap operator GIN supports; `@>` would mean all-match and is the wrong semantic for docs/03 "any-match" |
| GIN trgm on `name`, `sku::text` | `ILIKE '%q%'` partial matches (PRD-T04 "SKU partial") | requires ≥3 chars to be usable; shorter `q` falls back to FTS only |
| `idx_pc_category` | `?category_id=` EXISTS probe, and category-side reverse lookups | the FK `category_id` would otherwise be unindexed |
| `idx_pc_org` | RLS predicate on the join table | |

**Missing-index call-out:** `products.created_by` and `product_categories.product_id` — `product_id` is covered as the PK leading column; `created_by` is an unindexed FK, deliberately (it is never filtered on; the only cost is a seq scan on `users` delete, which cascades rarely). Sorting by `created_at` has no dedicated index and falls back to `org_updated` + sort node; at 10k rows/tenant that sort is sub-10ms, so a fourth composite is not worth the write cost. Revisit if a tenant crosses ~100k products.

**Post-migration:** the migration ends with `ANALYZE products;` so the planner has stats before first traffic (GIN + composite selection on an unanalyzed table produces bad plans that stick).

### 2.2 RLS (docs/02 §4)

```sql
ALTER TABLE products           ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_categories ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON products
  USING      (organization_id = (SELECT current_setting('app.current_org')::uuid))
  WITH CHECK (organization_id = (SELECT current_setting('app.current_org')::uuid));

CREATE POLICY tenant_isolation ON product_categories
  USING      (organization_id = (SELECT current_setting('app.current_org')::uuid))
  WITH CHECK (organization_id = (SELECT current_setting('app.current_org')::uuid));
```

Two things that are easy to get wrong:

1. **`current_setting` is wrapped in `(SELECT …)`.** Unwrapped, it is a volatile-ish call the planner re-evaluates per row; wrapped, it becomes an InitPlan evaluated once per query. On a 10k-row scan this is the difference between a comfortable and a blown p95. Non-negotiable.
2. **`WITH CHECK` is present on both tables, not just `USING`.** `USING` alone filters reads and blocks updates that move a row *out* of the tenant, but permits `INSERT` of a row belonging to another tenant. Both clauses, both tables.

The app role is a non-superuser without `BYPASSRLS`, and should additionally have `NOBYPASSRLS` asserted in 0001; also ensure it is **not** the table owner (owners bypass RLS unless `FORCE ROW LEVEL SECURITY` is set). If the migration user owns these tables, add `ALTER TABLE products FORCE ROW LEVEL SECURITY;` (and the same for `product_categories`) — cheap, and removes a whole class of "it worked in tests, leaked in prod" failure.

---

## 3. Pagination: how cursor-internal + page/limit-external is reconciled

TDD §4.2 says "cursor-based internally, page/limit exposed". Concretely:

**Chosen design — keyset with a Redis page-cursor map, OFFSET as the cold-path fallback.**

- The API surface is exactly docs/03: `?page=&limit=` in, `meta{page,limit,total,total_pages}` out. Never a cursor token in the contract.
- Every list sort is made **total** by appending `id` as a tiebreaker (`ORDER BY <sortcol> <dir>, id <dir>`). Without it, keyset paging over non-unique columns like `price` or `status` silently skips and repeats rows.
- The store computes `filterKey = sha256(org, q, category_id, status, price_min, price_max, sorted(tags), sort, limit)`. Redis holds `prod:cur:{org}:{filterKey}` — a small HASH of `page → sort-key tuple of that page's first row`, TTL 120s.
- **Warm path (page N with cursor known):** keyset. `WHERE (sortcol, id) > ($k, $kid)` + `LIMIT $limit`, index-only forward scan, O(limit). This covers the dominant flow — a user clicking Next through results — and every page after the first in a session.
- **Cold path (deep jump, expired cursor, direct link):** plain `OFFSET (page-1)*limit`. Bounded by design: `limit ≤ 100` and the performance target is a 10k-product tenant, so worst-case offset is 10,000 rows scanned on an index — tens of milliseconds, well inside 300ms.
- Either path writes the cursor for `page` and `page+1` back into Redis, so a cold entry self-heals into the warm path.

Why not pure OFFSET: it degrades linearly and the 10k figure is a target, not a ceiling. Why not expose cursors: docs/03 fixes `page/limit` and the UI needs a page count and jump-to-page. This design keeps the contract and gets keyset behaviour for the traffic that actually matters, with a fallback whose worst case is provably acceptable at the stated scale.

**Total count:** `count(*) OVER ()` in the same query as the ID resolution — one round trip, and the count can never disagree with the rows it accompanies. Valid because the filtered set is bounded by tenant size. Escape hatch if a tenant exceeds ~100k products: switch to a separate `COUNT(*)` memoized in Redis (§6) and mark `total` approximate; the response shape does not change.

`limit` is clamped to `{25, 50, 100}` (docs/04 §5.1). Anything else → nearest allowed value, not an error. `page` is clamped to `≥ 1`. `page` beyond `total_pages` returns an empty `data` array with correct `meta` — not a 404 (PRD-T07).

---

## 4. API surface

All routes are mounted under the shared `auth → tenant → role` chain. `viewer+` means any authenticated member; `manager+` is `web.RequireRole("admin","manager")`.

```go
// routes.go
r.Route("/products", func(r chi.Router) {
    r.Get("/",             h.List)      // viewer+
    r.Get("/{id}",         h.Get)       // viewer+
    r.Get("/{id}/activity",h.Activity)  // viewer+
    r.Group(func(r chi.Router) {
        r.Use(web.RequireRole("admin", "manager"))
        r.Post("/",              h.Create)
        r.Patch("/{id}",         h.Update)
        r.Delete("/{id}",        h.Delete)
        r.Post("/{id}/duplicate",h.Duplicate)
        r.Post("/bulk",          h.Bulk)
    })
})
```

Grouping the mutations under one `RequireRole` is deliberate: a future endpoint added inside the group is protected by default. Adding it outside the group is a visible, reviewable act.

### 4.1 `GET /products` — list / search / filter

Query params (docs/03 §4):

| Param | Type | Validation |
|---|---|---|
| `q` | string | ≤ 200 chars, trimmed; empty ⇒ no text predicate (PRD-T04 "empty query returns all") |
| `category_id` | uuid | must parse as uuid; existence enforced by RLS-scoped join, not by a pre-check |
| `status` | enum | `draft\|active\|archived`, else 422 |
| `price_min`, `price_max` | decimal string | ≥ 0; `min > max` ⇒ 422 |
| `tags` | csv | ≤ 20 tags, each ≤ 50 chars → `text[]`, matched with `&&` |
| `sort` | enum | whitelist §7.2 |
| `page`, `limit` | int | page ≥ 1; limit ∈ {25,50,100} |

Response — exactly docs/03 §4:

```json
{
  "data": [{
    "id": "…", "name": "Blue Cotton T-Shirt", "sku": "TSHIRT-BLU-M",
    "description": "<p>Soft cotton tee…</p>",
    "price": "19.99", "compare_at_price": "24.99", "cost": "7.50",
    "status": "active", "tags": ["summer","cotton"],
    "categories": [{ "id": "…", "name": "T-Shirts" }],
    "images": [{ "id": "…", "url": "…", "thumb_url": "…", "alt_text": null, "sort_order": 0 }],
    "created_at": "2026-08-01T10:00:00Z", "updated_at": "2026-08-10T14:30:00Z"
  }],
  "meta": { "page": 1, "limit": 25, "total": 342, "total_pages": 14 }
}
```

**Money is a JSON string, never a number.** `price`, `compare_at_price`, `cost` are `numeric(12,2)` and serialize as `"19.99"`. A JSON number would round-trip through float64 in both Go and JS and lose cents. Go DTO fields are `string` / `*string`; scanning uses `pgtype.Numeric` → string, never `float64`. The frontend parses only for display and arithmetic-free comparison.

Default sort: `-updated_at`. **Exception:** when `q` is non-empty and `sort` was not supplied, default to relevance (`ts_rank_cd DESC, updated_at DESC`) — a search that ignores relevance is not a search.

`status` is unfiltered by default; archived products appear unless `status` is set (PRD-T12's "archived excluded from default list filter *if set*"). The UI ships a default `status` chip of `active,draft` — a UI default, not an API default, so the API stays orthogonal.

### 4.2 `GET /products/{id}` — 200 / 404

Single product, same object shape as a list item. **A product in another org returns 404, never 403** — a 403 confirms the id exists, which is a tenant-membership oracle. RLS already produces zero rows; the handler maps `pgx.ErrNoRows` → 404 `NOT_FOUND`.

### 4.3 `POST /products` — 201

```json
{ "name": "…", "sku": "…", "description": "<p>…</p>", "price": "19.99",
  "compare_at_price": "24.99", "cost": "7.50", "status": "draft",
  "tags": ["summer"], "category_ids": ["…"], "image_ids": ["…"] }
```

Validation: `name` 1..200 required; `sku` 1..64 required, `^[A-Za-z0-9._\-]+$`; `description` ≤ 100KB pre-sanitization then sanitized (§7.1); prices ≥ 0 with ≤ 2 dp; `status` in enum; `tags` ≤ 20; `category_ids` ≤ 50; `image_ids` ≤ 10.

`organization_id` and `created_by` come **only** from request context. They are not readable from the body — the decode struct has no field for them, so a mass-assignment attempt is dropped by the decoder, not filtered afterwards.

Order inside one `WithTenantTx`: `plan.CheckLimit` → insert product → link categories (§7.4) → link images → `activity.Record("created")`. All-or-nothing.

Errors: `409 CONFLICT` on duplicate SKU with `details.existing_product_id` so the form can link to it (docs/04 §5.2, PRD-T01); `402 PLAN_LIMIT_REACHED`; `422 VALIDATION_ERROR` with per-field details.

### 4.4 `PATCH /products/{id}` — 200

Partial update. Every field is a pointer/`json.RawMessage`-backed optional so that **omitted ≠ null**: omitting `compare_at_price` leaves it; sending `null` clears it. Without this distinction a form that doesn't render a field silently wipes it.

`category_ids` and `image_ids`, when present, are **full replacements** of the set (the form always submits the complete selection). When absent, links are untouched.

The store loads the current row `FOR UPDATE` inside the tx, computes the field-level diff old→new over the changed columns only, writes, bumps `updated_at = now()`, and calls `activity.Record("updated", diff)`. Empty diff ⇒ no activity row (avoids "updated" noise from no-op saves). Diff values are the same string-encoded scalars as the API (`{"price":{"old":"17.99","new":"19.99"}}`), and `description` diffs record the **sanitized** value, so the activity log can never become a second XSS store.

### 4.5 `DELETE /products/{id}` — 204

Hard delete; `product_categories` and `product_images` cascade. `activity.Record("deleted")` is written **before** the delete inside the same tx (activity_logs has no FK to products, so the entry survives, but ordering keeps the diff snapshot available). Records the deleted product's `{name, sku}` in the diff so the log is readable after the row is gone.

### 4.6 `POST /products/{id}/duplicate` — 201

Copies every field. New row: `status='draft'`, `name = "<orig> (copy)"` (docs/04 §5.3), `sku = <orig>-copy` deduplicated.

Dedup algorithm: query existing SKUs in-tenant matching `sku LIKE <base>-copy%` (citext ⇒ case-insensitive, uses the unique index), then pick the first free of `<base>-copy`, `<base>-copy-2`, `<base>-copy-3`, …. Wrap the insert in a bounded retry (5 attempts) on `23505` to close the read-then-write race between two concurrent duplicates. If the SKU would exceed 64 chars, truncate the base, not the suffix.

Category links and **image references** are copied — new `product_images` rows pointing at the *same* `storage_key`/`url` (a reference copy, not an S3 copy). Deleting the original's images must therefore not delete the file; that lifecycle rule belongs to the media feature and is flagged to it. `plan.CheckLimit` runs first — a duplicate is a create.

### 4.7 `POST /products/bulk` — 200

```json
{ "ids": ["…"], "action": "set_status", "params": { "status": "archived" } }
```

`action ∈ set_status | assign_category | remove_category | delete`. `params` is validated per action (`set_status` → `status`; `assign_category`/`remove_category` → `category_id`; `delete` → none).

`ids`: 1..500. **501 ids ⇒ the whole request is rejected** with `422 VALIDATION_ERROR` (`details.ids: "max 500"`) before any work — not truncated, not partially applied (PRD-T09). Duplicate ids are de-duplicated first and counted once.

```json
{ "succeeded": 42, "failed": 2,
  "errors": [
    { "id": "…", "code": "NOT_FOUND",        "message": "Product not found" },
    { "id": "…", "code": "INVALID_CATEGORY", "message": "Category not found" }
  ] }
```

**Partial-failure mechanics.** One `WithTenantTx` for the request; each id runs inside its own **savepoint** (`tx.Begin()` on a pgx tx nests as `SAVEPOINT`). A failing item rolls back to its savepoint and appends an entry to `errors[]`; the outer tx keeps going. Without savepoints the first error aborts the whole transaction and every subsequent statement fails with `25P02`, which is exactly how partial failures get silently swallowed. Every failure is reported per-item; nothing is aggregated into a single "some failed".

An id belonging to another org is invisible under RLS and reports as `NOT_FOUND` — same non-oracle rule as §4.2. `delete` and `set_status` write one activity entry per affected product, attributed to the acting user, so the bulk path and the single path produce identical audit trails.

Cost control: 500 ids × (savepoint + statement + activity insert) is the heaviest request in the feature. Statement-level work is batched via `pgx.Batch` per chunk of 100 within the savepoint loop where the action allows it, and the endpoint carries a 30s timeout.

### 4.8 `GET /products/{id}/activity` — 200

Paginated read of `activity_logs` filtered `entity_type='product' AND entity_id=$1`, joined to `users` for attribution, `ORDER BY created_at DESC, id DESC`. Served by `idx_activity_entity` exactly. Same `meta` envelope. Viewer-readable. This feature **reads** `activity_logs`; the table and `activity.Record` are owned by the foundation.

A 404 for the product itself is returned when the product is not visible, before reading logs — otherwise activity for a cross-tenant id would be probeable even though RLS empties the result.

---

## 5. The composed search query (`search.go`)

One query, one page of ids, one count. All filters compose into it; none are applied in Go.

```sql
WITH q AS (
  SELECT websearch_to_tsquery('simple',  $1)
      || websearch_to_tsquery('english', $1) AS tsq        -- $1 = q, only when q <> ''
)
SELECT p.id, count(*) OVER () AS total
FROM products p
WHERE ($1 = '' OR
        p.search_vector @@ (SELECT tsq FROM q)
     OR p.name      ILIKE '%' || $1 || '%'
     OR p.sku::text ILIKE '%' || $1 || '%')
  AND ($2::product_status IS NULL OR p.status = $2)
  AND ($3::numeric        IS NULL OR p.price >= $3)
  AND ($4::numeric        IS NULL OR p.price <= $4)
  AND ($5::text[]         IS NULL OR p.tags && $5)
  AND ($6::uuid           IS NULL OR EXISTS (
        SELECT 1 FROM product_categories pc
        WHERE pc.product_id = p.id AND pc.category_id = $6))
ORDER BY /* whitelisted fragment */ , p.id
LIMIT $7 OFFSET $8;          -- or keyset predicate, §3
```

Design points:

- **`websearch_to_tsquery('simple') || websearch_to_tsquery('english')`.** The generated `search_vector` mixes configs — `name`/`sku` are indexed with `simple` (no stemming, so SKUs survive intact) and `description` with `english` (stemmed). Querying with only one config would make half the vector unreachable: `'simple'` alone never matches a stemmed description lexeme, `'english'` alone mangles SKUs. `||` ORs the two tsqueries into a single tsquery, so it is still **one** GIN index scan, not two. This is the subtlety the docs' sketch glosses over and it is the difference between PRD-T04 passing and failing on "description terms".
- **Trigram OR for partials.** `ILIKE '%…%'` on `name` and `sku::text` is index-backed by the GIN trgm indexes for `q` ≥ 3 chars. The planner resolves the three-way OR as a `BitmapOr` across `idx_products_search`, `idx_products_name_trgm`, `idx_products_sku_trgm`, then a single heap fetch. Below 3 chars trigram can't help and the FTS branch carries it. Prefix-typing "TSHI" therefore matches `TSHIRT-BLU-M` (PRD-T04 "SKU partial").
- **`q` is a bind parameter everywhere**, including inside the `ILIKE` concatenation. `%` and `_` in user input are wildcards but not injection; they widen the match, which is acceptable for a search box. (If it ever needs to be literal, escape with `ESCAPE '\'`.)
- **All filters are `($n IS NULL OR …)`**, so one prepared statement serves every filter combination — no dynamic SQL assembly, no plan-cache explosion, and nothing for an attacker to inject into. The only dynamic text in the whole query is the ORDER BY fragment, and it comes from a closed map (§7.2).
- The **`EXISTS` subquery** for `category_id` beats a `JOIN` because it cannot duplicate rows if a product were ever linked twice, and it short-circuits on the first hit via `idx_pc_category`.
- **RLS adds `organization_id = …` to both `products` and `product_categories` automatically.** It is not written here on purpose: writing it manually would work but would train the codebase to rely on hand-written tenant predicates, and the one place someone forgets is the breach. RLS is the single source of tenant truth.

**Hydration** (second round trip, `store.go`, unchanged by any search swap):

```sql
SELECT p.*, cat.categories, img.images
FROM products p
JOIN unnest($1::uuid[]) WITH ORDINALITY AS o(id, ord) ON o.id = p.id
LEFT JOIN LATERAL (SELECT json_agg(json_build_object('id',c.id,'name',c.name) ORDER BY c.name)
                   FROM product_categories pc JOIN categories c ON c.id = pc.category_id
                   WHERE pc.product_id = p.id) cat(categories) ON true
LEFT JOIN LATERAL (SELECT json_agg(json_build_object('id',i.id,'url',i.url,'thumb_url',i.thumb_url,
                                                     'alt_text',i.alt_text,'sort_order',i.sort_order)
                                   ORDER BY i.sort_order)
                   FROM product_images i WHERE i.product_id = p.id) img(images) ON true
ORDER BY o.ord;
```

`WITH ORDINALITY` preserves the order the searcher chose — critical, because relevance order cannot be re-derived after the fact and would otherwise be lost. The two laterals kill the N+1 on categories and images in one statement.

### 5.1 Meeting the p95 targets

| Target | Path | Why it holds |
|---|---|---|
| list p95 < 300ms | `idx_products_org_updated` (DESC, forward scan, no sort node) + keyset or bounded offset ≤ 10k, then a PK-array hydrate of ≤ 100 rows | two index scans, no sequential scan, no N+1 |
| search p95 < 500ms | single BitmapOr over three GIN indexes on a ≤ 10k-row tenant partition, `count(*) OVER ()` on the already-materialized set, then the same bounded hydrate | GIN on 10k rows is sub-10ms; the budget is dominated by network and JSON, not the scan |

Guardrails: `statement_timeout = 5s` on the list path (a runaway search must fail fast, not queue); `ANALYZE` in the migration; and an `EXPLAIN (ANALYZE, BUFFERS)` assertion in `search_test.go` against a 10k-row seeded tenant asserting **no `Seq Scan on products`** — a plan regression test, not a stopwatch test, so it doesn't flake in CI.

---

## 6. Cache keys

**Deliberately minimal. Product rows are not cached.** A write-through or TTL cache of product JSON would need invalidation on create/update/delete/duplicate/bulk/image-change/category-rename, it would sit *outside* the RLS boundary (making a missing org prefix a cross-tenant disclosure rather than an empty result), and it buys nothing against a sub-300ms Postgres path on a 10k-row table. The correct answer here is "no cache", and saying so is part of the design.

Two narrow uses, both keyed by org, both safe to lose:

| Key | Type / TTL | Contents | Justification |
|---|---|---|---|
| `prod:cur:{org}:{filterKey}` | HASH, TTL 120s | `page → sort-key tuple` | Powers the keyset warm path (§3). Pure optimization: a miss silently degrades to OFFSET, so staleness costs latency, never correctness. TTL 120s ≈ one browsing session. |
| `prod:cnt:{org}:{filterKey}` | STRING, TTL 30s | total for a filter set | **Only enabled if a tenant crosses ~100k products** and `count(*) OVER ()` stops fitting the budget. Off by default; listed so the escape hatch in §3 has a defined shape rather than being invented under pressure. |

`filterKey = sha256(org_id ‖ q ‖ category_id ‖ status ‖ price_min ‖ price_max ‖ sorted(tags) ‖ sort ‖ limit)`.

Rules: **`{org}` is in every key** — a tenant-unscoped cache key is a cross-tenant read, and it is the single most common way an RLS-correct system leaks anyway. `org_id` is also hashed *into* `filterKey` so that even a bug in key assembly cannot collide two tenants. No cache is ever read outside `WithTenantTx`. Nothing user-visible depends on a cache hit.

---

## 7. Security

Threat-modelled against the trust boundary: every field of the HTTP request, plus the id in the path, is hostile.

### 7.1 Stored XSS via `description` (PRD-T02) — the headline risk

`description` is rich text, stored as HTML, and rendered by the frontend into a product page. Untreated it is a stored-XSS vector that fires for every viewer of the product, at manager privilege.

- **Allowlist, not blacklist.** `sanitize.go` uses `bluemonday` with an explicit policy. PRD-T02 says "script tags stripped"; a blacklist that strips `<script>` is trivially bypassed (`<img src=x onerror=…>`, `<svg/onload=…>`, `javascript:` hrefs, `<iframe srcdoc>`, mutation-XSS via malformed nesting). The allowlist subsumes the requirement and closes the rest.
- Permitted: `p br strong em b i u s ul ol li a h2 h3 h4 blockquote code pre`. Permitted attributes: `href` on `a` only. Everything else — all `on*` handlers, `style`, `class`, `id`, `srcdoc`, `data-*` — is dropped.
- `href` is restricted to `http`, `https`, `mailto` via `AllowURLSchemes`, killing `javascript:` and `data:text/html`. Links get `rel="nofollow noopener"` and `target="_blank"` forced.
- **Sanitize on write, store sanitized.** Not on read. Sanitizing on read means the database holds live payloads that leak through any consumer that forgets (CSV export, the activity log, a future public API). Store the clean value once.
- Size cap 100KB *before* sanitization, so a sanitizer DoS via a megabyte of nested tags is impossible.
- The sanitized value is what is written to the activity diff (§4.4) and what CSV export will read — one clean value, every consumer.
- **Defence in depth on the render side:** the product page uses `dangerouslySetInnerHTML` (unavoidable for rich text), so the app ships a CSP without `script-src 'unsafe-inline'`. Even a sanitizer bypass then fails to execute.
- Tests: `sanitize_test.go` is table-driven over a corpus — `<script>`, `<img onerror>`, `<svg onload>`, `javascript:` href, `data:` href, `<iframe>`, `<style>`, uppercase/mixed-case tags, null bytes, nested/unclosed tags — asserting the output contains no `<script`, no `on\w+=`, and no non-allowlisted scheme.

### 7.2 SQL injection on search / filter / sort — the sort whitelist

Everything except ORDER BY is a bind parameter (§5), including `q` inside `ILIKE`. **ORDER BY cannot be parameterized**, which makes `sort` the one genuine injection surface in this feature.

```go
// query.go — closed map. Values are compile-time constants, never derived from input.
var sortable = map[string]string{
    "name":       "p.name",
    "price":      "p.price",
    "created_at": "p.created_at",
    "updated_at": "p.updated_at",
    "relevance":  "ts_rank_cd(p.search_vector, (SELECT tsq FROM q))",
}
```

Parsing: strip a leading `-` → `dir = "DESC"` else `"ASC"` (**two constants, not a string from input**); look the remainder up in `sortable`; **unknown key ⇒ 422, never a default silently applied** — a silent default hides typos and, more importantly, a rejected value proves the whitelist is doing its job in tests. The final fragment is `sortable[k] + " " + dir + ", p.id " + dir`, assembled only from map values and the two direction constants. No `fmt.Sprintf` of user bytes into SQL anywhere in the package — enforced by a review rule and a `grep`-able convention that the only string-concatenated SQL fragment in `product/` is this one.

`relevance` is only selectable when `q` is non-empty (otherwise the CTE has no tsquery); requesting it without `q` ⇒ 422.

Same discipline for the other structured params: `status` is parsed into the Go enum before it reaches SQL, `tags` is passed as a `text[]` bind (not an interpolated list), `limit`/`page` are ints clamped to the allowed set.

### 7.3 IDOR / tenant isolation

Every read and write is scoped by RLS inside `WithTenantTx`; the handler never passes `org_id` from the request into SQL. Consequences relied on deliberately:

- A cross-tenant id yields zero rows → **404, not 403** (§4.2, §4.7). Uniform not-found responses mean an attacker enumerating uuids learns nothing about which ids exist elsewhere.
- The bulk endpoint reports cross-tenant ids as `NOT_FOUND` in `errors[]`, identical to genuinely absent ids — no oracle in the partial-failure report either. This is the subtle one: a bulk endpoint that distinguishes "not yours" from "doesn't exist" hands over a tenant-membership oracle at 500 ids per request.
- Activity read checks product visibility first, so logs are not a side channel around the product 404.

### 7.4 Cross-tenant category linking (ISO-T04) — the sharp edge

**The attack:** a manager in Org A posts `category_ids: ["<a category uuid belonging to Org B>"]`. RLS on `product_categories` does *not* stop this on its own — the inserted row's `organization_id` is Org A (set server-side), so `WITH CHECK` passes, and the FK `category_id → categories(id)` is validated by the system, which **bypasses RLS on the referenced table**. The row would be created, linking an Org A product to an Org B category. ISO-T04 exists precisely because this passes a naive implementation.

**The fix — never insert a client-supplied `category_id` directly. Insert `INSERT … SELECT` through the RLS-protected `categories` table:**

```sql
INSERT INTO product_categories (product_id, category_id, organization_id)
SELECT $1, c.id, (SELECT current_setting('app.current_org')::uuid)
FROM categories c
WHERE c.id = ANY($2::uuid[])          -- RLS on `categories` filters this SELECT to the caller's org
ON CONFLICT DO NOTHING
RETURNING category_id;
```

The store compares `len(returned) == len(distinct(requested))`. A mismatch means at least one id was not visible in this tenant → **422 `INVALID_CATEGORY`** with the offending ids in `details`, and the whole transaction rolls back. No partial linking, and the same non-oracle wording for "belongs to another org" and "does not exist".

This is used by create, update (set replacement), duplicate, and bulk `assign_category` — **one store helper, `linkCategories(ctx, tx, productID, ids)`, called by all four**, so there is exactly one place this check can be forgotten. `remove_category` is a `DELETE … WHERE product_id = … AND category_id = …` which RLS scopes on the join table directly and needs no extra guard.

`organization_id` on the join row is written from `current_setting`, never from the request or from the category row, so a compromised `categories` row cannot pivot the join into another tenant.

Belt and braces: the composite FK `(category_id, organization_id) → categories(id, organization_id)` requested in §0 makes the bad row unrepresentable even if this helper is ever bypassed.

### 7.5 Authorization

Route-level `RequireRole("admin","manager")` on all eight mutating operations, applied as a chi `Group` (§4) so the default for a new route inside it is *protected*. Viewer gets 403 on any mutation. Frontend hiding (§9) is UX, not a control — the API is the boundary and is tested independently (docs/05 §4.3 RBAC matrix).

### 7.6 Other input hardening

| Vector | Control |
|---|---|
| Request body DoS | `http.MaxBytesReader` 1MB on all product endpoints (descriptions are capped at 100KB) |
| Bulk amplification | ids ≤ 500 hard-rejected at 501; 30s endpoint timeout; savepoint loop is bounded |
| `q` DoS | `q` ≤ 200 chars; `statement_timeout` 5s on the list path |
| Mass assignment | decode structs contain no `organization_id`, `created_by`, `id`, `created_at` — unmappable, not merely ignored |
| Tag/array bombs | `tags` ≤ 20 × 50 chars, `category_ids` ≤ 50, `image_ids` ≤ 10 |
| Error leakage | `web.ErrorFrom` maps pgx errors to codes; raw `23505`/`23503` text and SQLSTATE never reach the client |
| Rate limiting | shared middleware (docs/03 §10); no product-specific override |

---

## 8. Go package layout and store surface

```go
// store.go
type Store struct{ pool *pgxpool.Pool; search Searcher; policy *bluemonday.Policy }

func (s *Store) List(ctx, q ListQuery) ([]Product, Meta, error)   // search seam → hydrate
func (s *Store) Get(ctx, id uuid.UUID) (Product, error)
func (s *Store) Create(ctx, in CreateInput, actor uuid.UUID) (Product, error)
func (s *Store) Update(ctx, id uuid.UUID, in UpdateInput, actor uuid.UUID) (Product, error)
func (s *Store) Delete(ctx, id uuid.UUID, actor uuid.UUID) error
func (s *Store) Duplicate(ctx, id uuid.UUID, actor uuid.UUID) (Product, error)
func (s *Store) Bulk(ctx, in BulkInput, actor uuid.UUID) (BulkResult, error)
func (s *Store) Activity(ctx, id uuid.UUID, page, limit int) ([]ActivityEntry, Meta, error)

// unexported, shared by Create/Update/Duplicate/Bulk — the single ISO-T04 chokepoint
func linkCategories(ctx context.Context, tx pgx.Tx, productID uuid.UUID, ids []uuid.UUID) error
func hydrate(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]Product, error)
func diffFields(old, new Product) map[string]FieldDiff
func dedupeSKU(ctx context.Context, tx pgx.Tx, base string) (string, error)
```

Every exported method opens exactly one `db.WithTenantTx`. Handlers hold a `*Store` and nothing else; they never see `pgx`.

**Error mapping** (`store.go` returns sentinels, `handler.go` maps them — the store never knows about status codes):

| Sentinel | HTTP | Code |
|---|---|---|
| `ErrNotFound` | 404 | `NOT_FOUND` |
| `ErrSKUConflict{ExistingID}` | 409 | `CONFLICT` (+ `details.existing_product_id`) |
| `ErrInvalidCategory{IDs}` | 422 | `INVALID_CATEGORY` |
| `plan.ErrLimitReached` | 402 | `PLAN_LIMIT_REACHED` |
| validation errors | 422 | `VALIDATION_ERROR` |

### Test map (docs/05 §4.5)

| Case | Where |
|---|---|
| PRD-T01 SKU unique/409 links existing | `store_test.go` + handler test |
| PRD-T02 negative price, required fields, HTML sanitized | `sanitize_test.go` (corpus) + validation table test |
| PRD-T03 multi-category; remove ≠ delete product | `store_test.go` |
| PRD-T04/T05/T06/T07 search, filter combos, sort, pagination | `search_test.go` on a 10k seeded tenant |
| PRD-T08 duplicate | `store_test.go` incl. concurrent-duplicate race |
| PRD-T09 bulk 500/501/partial | `store_test.go` — force a mid-batch failure, assert savepoint isolation |
| PRD-T10 activity diffs + attribution | `store_test.go` |
| PRD-T11 plan limits 402 | `store_test.go` with a stubbed limit |
| PRD-T12 status lifecycle | `store_test.go` |
| ISO-T04 cross-tenant category link | `store_test.go` — two orgs, assert 422 and zero rows in `product_categories` |

---

## 9. Frontend

### 9.1 Routes

```
e-commerce-web/app/(app)/products/
├── page.tsx                 List
├── new/page.tsx             Create  (manager+)
└── [id]/
    ├── page.tsx             Detail (Overview | Activity tabs)
    └── edit/page.tsx        Edit    (manager+)
```

**URL is the state.** All list state — `q`, `category_id`, `status`, `price_min`, `price_max`, `tags`, `sort`, `page`, `limit` — lives in `searchParams`. Filters are shareable, back/forward works, and the TanStack Query key *is* the search params object, so caching is correct by construction. Data fetching is client-side via the existing API client (it owns CSRF and the 401 refresh, both browser-side concerns); `keepPreviousData` prevents the table flashing empty between pages.

### 9.2 Component tree

```
ProductListPage
├── PageHeader ── NewProductButton            [manager+ only, rendered conditionally]
├── ProductFilters
│   ├── SearchInput               300ms debounce → replaces ?q (router.replace, no history spam)
│   ├── CategoryFilter            tree select, single
│   ├── StatusFilter              draft | active | archived
│   ├── PriceRangeFilter          min/max
│   ├── TagsFilter                multi
│   └── FilterChips               one clearable chip per active filter + "Clear all"
├── BulkActionBar                 [manager+] visible only when selection > 0
│   ├── SelectionSummary          "12 selected" · "Select all 342 matching" (capped 500)
│   ├── BulkActionMenu            Set status / Assign category / Remove category / Delete
│   └── BulkConfirmDialog         states: confirm(count) → progress → result
│       └── PartialFailureList    <Accordion> per-item id + reason, from errors[]
├── ProductTable
│   ├── SortableHeader × {name, price, created_at, updated_at}   toggles ±sort
│   ├── SelectAllCheckbox         page-scope; escalates to filter-scope
│   ├── ProductRow                thumb, name, sku, price, status badge, categories
│   │   └── RowActions            [manager+] Edit / Duplicate / Delete
│   └── ProductTableSkeleton
├── EmptyStateNoProducts          "Add product" + "Import CSV"          (no filters active)
├── EmptyStateNoResults           "No matches — clear filters?"          (filters active)
└── Pagination                    page numbers + 25/50/100 size

ProductForm  (shared by new/ and edit/)
├── NameField · SkuField          SkuField shows 409 inline w/ link to existing product
├── RichTextEditor                Tiptap; output HTML; server re-sanitizes regardless
├── PriceFields                   price, compare_at_price, cost — string inputs, 2dp
│                                 non-blocking warning if compare_at < price (docs/02 §6)
├── StatusSelect                  default draft
├── TagsInput
├── CategoryTreeSelect            multi-select tree → category_ids
├── ImageDropzone                 delegates to the media feature's uploader (§9.5)
└── FormActions                   Save / Cancel; dirty-state guard on navigate away

ProductDetailPage
├── ProductHeader                 name, sku, status badge, [manager+] Edit/Duplicate/Delete
├── Tabs
│   ├── OverviewTab               ImageGallery, sanitized description, prices, categories, tags
│   └── ActivityTab               ActivityList → ActivityEntry (actor, action, diff old→new) + Pagination
```

**Two distinct empty states are chosen by "are any filters active", not by "is data empty"** (docs/04 §5.1) — the single most common bug in this screen is showing "no products yet, create one" to a user whose filter simply matched nothing.

### 9.3 Viewer role — hidden, not disabled (docs/04 §10)

A `useCan()` hook off the session role gates rendering: `NewProductButton`, `RowActions`, `BulkActionBar`, the checkbox column, and the `/new` + `/edit` routes are **not rendered at all** for viewers. Disabled-but-visible controls advertise capabilities the user cannot have and generate support noise. Direct navigation to `/products/new` redirects to the list with a "You need Manager access" toast. The API returns 403 regardless — the UI check is ergonomics, never the control.

### 9.4 Bulk selection

Page-scope checkboxes accumulate ids in local state. "Select all N matching this filter" switches to filter-scope: the client sends the currently-visible ids up to the cap, and the summary shows `min(total, 500)`; above 500 the UI states the cap explicitly ("Only the first 500 will be affected") rather than failing at submit. Confirm dialog always shows the exact count. On response, `succeeded/failed` drives the toast ("42 updated, 0 failed"); any `errors[]` renders the expandable per-item list and the selection is *retained* so the user can retry just the failures.

### 9.5 Media integration (not designed here)

`ImageDropzone` calls the media feature's presign → direct-S3-upload → poll-for-thumbnail flow and yields `image_ids`. The product form only ever submits `image_ids: string[]`. Max 10 / 5MB each is enforced by media; the form surfaces its errors.

---

## 10. Shared contract (`e-commerce-web/lib/types/product.ts`)

Mirrors the Go DTOs exactly. Decimals are `string` on both sides.

```ts
export type ProductStatus = 'draft' | 'active' | 'archived';

export interface ProductCategoryRef { id: string; name: string; }
export interface ProductImage {
  id: string; url: string; thumb_url: string | null;
  alt_text: string | null; sort_order: number;
}

export interface Product {
  id: string;
  name: string;
  sku: string;
  description: string | null;        // sanitized HTML from the server
  price: string;                     // "19.99" — string, never number
  compare_at_price: string | null;
  cost: string | null;
  status: ProductStatus;
  tags: string[];
  categories: ProductCategoryRef[];
  images: ProductImage[];
  created_at: string;                // RFC3339
  updated_at: string;
}

export interface ProductListQuery {
  q?: string;
  category_id?: string;
  status?: ProductStatus;
  price_min?: string;
  price_max?: string;
  tags?: string[];                   // serialized csv
  sort?: ProductSort;
  page?: number;
  limit?: 25 | 50 | 100;
}

export type ProductSort =
  | 'name' | '-name' | 'price' | '-price'
  | 'created_at' | '-created_at' | 'updated_at' | '-updated_at'
  | 'relevance' | '-relevance';      // relevance requires q

export interface CreateProductInput {
  name: string; sku: string; description?: string;
  price: string; compare_at_price?: string | null; cost?: string | null;
  status: ProductStatus; tags: string[];
  category_ids: string[]; image_ids: string[];
}
// PATCH: every key optional; explicit null clears a nullable field.
export type UpdateProductInput = Partial<CreateProductInput>;

export type BulkAction = 'set_status' | 'assign_category' | 'remove_category' | 'delete';
export interface BulkRequest {
  ids: string[];                     // 1..500
  action: BulkAction;
  params?: { status?: ProductStatus; category_id?: string };
}
export interface BulkItemError { id: string; code: string; message: string; }
export interface BulkResult { succeeded: number; failed: number; errors: BulkItemError[]; }

export interface FieldDiff { old: string | null; new: string | null; }
export interface ActivityEntry {
  id: string;
  action: 'created' | 'updated' | 'deleted' | 'archived' | 'restored' | 'imported';
  user: { id: string; full_name: string } | null;
  diff: Record<string, FieldDiff> | null;
  created_at: string;
}

export interface Paginated<T> {
  data: T[];
  meta: { page: number; limit: number; total: number; total_pages: number };
}
```

Error codes the frontend must handle specifically: `CONFLICT` (SKU — inline field error + link via `details.existing_product_id`), `PLAN_LIMIT_REACHED` (the shared 402 upgrade modal), `INVALID_CATEGORY` (clear stale category selections and refetch the tree), `VALIDATION_ERROR` (map `details` onto form fields), `FORBIDDEN` (toast "You need Manager access").

---

## 11. Open items for other feature owners

1. **categories (0002):** add `UNIQUE (id, organization_id)` so `product_categories` can carry the composite FK (§0, §7.4).
2. **media (0004):** duplicate copies image *references* (same `storage_key`) — deleting one product's images must not delete the underlying S3 object while another row references it (§4.6).
3. **auth-tenancy (0001):** confirm the app DB role is not the owner of these tables, or accept `FORCE ROW LEVEL SECURITY` in 0003 (§2.2); confirm `citext` and `pg_trgm` are created in 0001.
