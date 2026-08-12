# Categories — Feature Design

Feature: hierarchical product categories (max 3 levels) in a multi-tenant SaaS catalog.
Backend: `e-commerce-api/category/` · Frontend: `e-commerce-web/` · Migration: `e-commerce-api/migrations/0002_categories.sql`

Design only. No ADRs, no implementation code.

---

## 0. Assumed foundation (owned by auth-tenancy — not designed here)

| Symbol | Contract used by this feature |
|---|---|
| `db.WithTenantTx(ctx, pool, fn)` | Opens tx, `SET LOCAL app.current_org`, commits/rolls back. Every category query runs inside it. |
| `web.Decode` / `web.JSON` / `web.Error` / `web.ErrorFrom` | Request binding + error envelope per docs/03 §1.1. |
| Middleware `auth → tenant → role`, `web.RequireRole("admin","manager")` | Applied at route level. |
| Request context | user_id, org_id, role. |
| `plan.CheckLimit(ctx, tx, "categories")` | → 402 `PLAN_LIMIT_REACHED`. Free = 10. |
| `activity.Record(ctx, tx, "category", id, action, diff)` | Audit trail, same tx. |
| Pagination helper + `meta{page,limit,total,total_pages}` | Used by `view=flat` only. |
| Frontend | API client (CSRF + 401 refresh), 402 upgrade modal, toast conventions, app shell, shadcn initialized. |

### 0.1 Cross-feature dependency (explicit)

`product_categories` is **owned by the products feature, migration `0003_products.sql`**. This design:

- **does not create it** — `0002_categories.sql` contains no reference to it (migrations run in order; 0002 cannot FK to a table that does not yet exist);
- **reads it at runtime** in the tree/count query and writes it in the delete-reassign/detach paths;
- depends on its shape from docs/02 §3.5: `(product_id, category_id, organization_id)`, PK `(product_id, category_id)`, `idx_pc_category ON (category_id)`, and **`category_id ... ON DELETE CASCADE`**.

**Consequence that must not be missed:** because of that CASCADE, a raw `DELETE FROM categories` silently drops product links. The store's product-count guard is therefore not a nicety — it is the only thing standing between a manager and unannounced data loss. The guard runs **inside the same transaction** as the delete, so no product can be assigned between check and delete.

Ordering note for the products feature: `0003` must not assume categories rows exist; `0002` must ship first.

---

## 1. Table schema

`e-commerce-api/migrations/0002_categories.sql` — the only migration this feature owns.

```sql
-- 0002_categories.sql
CREATE EXTENSION IF NOT EXISTS citext;

CREATE TYPE category_status AS ENUM ('active', 'archived');

CREATE TABLE categories (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  parent_id       uuid REFERENCES categories(id) ON DELETE RESTRICT,
  name            text NOT NULL,
  slug            citext NOT NULL,
  description     text,
  image_url       text,
  depth           smallint NOT NULL DEFAULT 0 CHECK (depth BETWEEN 0 AND 2),
  sort_order      integer NOT NULL DEFAULT 0,
  status          category_status NOT NULL DEFAULT 'active',
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),
  UNIQUE (organization_id, slug),
  UNIQUE (organization_id, name)
);

CREATE INDEX idx_categories_org_parent ON categories(organization_id, parent_id, sort_order);
```

### 1.1 Two additions beyond docs/02 §3.3 (with rationale)

Both are additive, both live in `0002`, neither changes any column in the spec'd DDL.

**(a) Composite self-FK — makes cross-tenant reparenting structurally impossible.**

```sql
ALTER TABLE categories ADD CONSTRAINT categories_org_id_key UNIQUE (organization_id, id);

ALTER TABLE categories
  ADD CONSTRAINT categories_parent_same_org_fkey
  FOREIGN KEY (organization_id, parent_id)
  REFERENCES categories (organization_id, id) ON DELETE RESTRICT;
```

The spec'd `parent_id REFERENCES categories(id)` is org-blind: a UUID belonging to another tenant satisfies it, and RLS `WITH CHECK` only validates the *new row's* `organization_id`, never the parent's. The store validates the parent by RLS-scoped SELECT (§4.1), but that is an application check on a security-critical invariant. This constraint makes the database refuse it too. See §6 threat T1.

**(b) Standalone index on `parent_id` for the RESTRICT check.**

```sql
CREATE INDEX idx_categories_parent ON categories(parent_id) WHERE parent_id IS NOT NULL;
```

`idx_categories_org_parent` leads with `organization_id`, so the referential-integrity probe Postgres issues on delete (`WHERE parent_id = $1`) cannot use it. Unindexed-FK scan on every category delete. Partial, so root rows (the majority at depth 0) stay out of it.

### 1.2 RLS (docs/02 §4)

```sql
ALTER TABLE categories ENABLE ROW LEVEL SECURITY;
ALTER TABLE categories FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON categories
  USING       (organization_id = (SELECT current_setting('app.current_org')::uuid))
  WITH CHECK  (organization_id = (SELECT current_setting('app.current_org')::uuid));
```

- `(SELECT ...)` wrapper: lets the planner treat the tenant id as a one-time InitPlan instead of re-evaluating `current_setting` per row.
- `FORCE ROW LEVEL SECURITY` so the policy also applies if the app role ever ends up owning the table.
- App connects as a non-superuser role without `BYPASSRLS`.

### 1.3 Field rules

| Field | Rule |
|---|---|
| `name` | required, trimmed, 1–120 chars, unique per org (409). |
| `slug` | **server-generated** from `name`, never accepted from the client. Lowercase, NFKD-folded, non-alphanumerics → `-`, collapsed, trimmed, ≤ 120. Empty result (e.g. name is all emoji) → fall back to `category-<short-id>`. Collision → append `-2`, `-3`, … citext + `UNIQUE(org, slug)` makes the check case-insensitive. Slug is **immutable after create** — renaming does not re-slug (avoids breaking any stored reference); an explicit re-slug is out of scope. |
| `description` | optional, ≤ 2000 chars, plain text (no HTML — categories are not rich text). |
| `image_url` | optional, must parse as absolute `https://` URL on an allowlisted media host, ≤ 2048 chars. Rejects `javascript:`/`data:` and blocks the media bucket being used as an open redirect surface. |
| `depth` | store-maintained (`parent.depth + 1`, or 0 for root). Never client-supplied. |
| `sort_order` | store-maintained. New node → `max(sibling.sort_order) + 1`. |
| `status` | `active` \| `archived`. Archived nodes stay in the tree, rendered muted. |

---

## 2. API surface

All routes are mounted under the authenticated, tenant-scoped router. Read = viewer+, mutations = `web.RequireRole("admin","manager")`.

| Method | Path | Role |
|---|---|---|
| GET | `/categories` | viewer+ |
| GET | `/categories/:id` | viewer+ |
| POST | `/categories` | manager+ |
| PATCH | `/categories/:id` | manager+ |
| DELETE | `/categories/:id` | manager+ |
| PUT | `/categories/reorder` | manager+ |

Route registration order matters: `PUT /categories/reorder` is a literal segment and must be registered before any `/categories/{id}` pattern in chi so `reorder` is never parsed as an id.

### 2.1 GET /categories

Query: `view=tree|flat` (default `tree`), `status=active|archived`, `search=<text>`, plus `page`/`limit` (**flat only**).

`view=tree` — no pagination, whole tree in one response (bounded: see §5).

```json
{
  "data": [
    {
      "id": "…", "name": "Apparel", "slug": "apparel",
      "parent_id": null, "depth": 0, "sort_order": 0,
      "status": "active", "description": null, "image_url": null,
      "product_count": 43, "total_product_count": 128,
      "created_at": "2026-01-04T09:12:00Z", "updated_at": "2026-02-11T14:03:00Z",
      "children": [
        { "id": "…", "name": "Men", "depth": 1, "product_count": 37,
          "total_product_count": 61, "children": [
            { "id": "…", "name": "T-Shirts", "depth": 2,
              "product_count": 24, "total_product_count": 24, "children": [] }
        ]}
      ]
    }
  ]
}
```

`view=flat` — same node shape without `children`, ordered by `depth, sort_order, name`, paginated, plus `meta`. Each node also carries `path: ["Apparel","Men","T-Shirts"]` so the flat table can show breadcrumbs without a second request.

**Two count fields, deliberately.** docs/03 §3 shows one `product_count` per node with parent values exceeding child values, which reads as a rollup — but the delete guard and the "24 products" modal need the *direct* count. Returning one number forces the UI to guess. So:

- `product_count` — products linked **directly** to this node. Drives the delete flow.
- `total_product_count` — `COUNT(DISTINCT product_id)` across the node **and all descendants**. Distinct matters: one product may sit in both `Men` and `T-Shirts` and must be counted once in `Apparel`.

Filters:
- `status` filters rows; a parent excluded by status is still returned as a **skeleton** (id/name/depth only, `filtered: true`) when it has a surviving descendant, otherwise a matching child would be orphaned out of the tree.
- `search` matches `name ILIKE '%…%'`; matched nodes are returned **with all their ancestors** so the path stays renderable. Ancestors kept only for context are marked `matched: false`. `search` is capped at 100 chars.

### 2.2 GET /categories/:id

200 → single node, no `children`, with `product_count`, `total_product_count`, `path`, and `child_count`. 404 `NOT_FOUND` if outside tenant scope (RLS returns zero rows — indistinguishable from "does not exist", which is the desired behavior).

### 2.3 POST /categories

```json
{ "name": "T-Shirts", "description": "All tees", "parent_id": "…|null", "image_url": null }
```

`slug`, `depth`, `sort_order`, `status` are **not accepted** — unknown/forbidden fields are rejected rather than ignored, so a client cannot smuggle `depth: 0` under a level-2 parent.

- `201` → full category object (`product_count: 0`, `total_product_count: 0`).
- `400 VALIDATION_ERROR` — `details.field="parent_id"`, `issue="max_depth_exceeded"` when `parent.depth = 2`.
- `400 VALIDATION_ERROR` — `details.field="parent_id"`, `issue="not_found"` when the parent is absent **or belongs to another org** (same response for both; never confirm another tenant's id exists).
- `409 CONFLICT` — `details.field="name"`, `issue="already_exists"`.
- `402 PLAN_LIMIT_REACHED` — Free plan, 11th category, with `details.limit` + `details.plan`.

### 2.4 PATCH /categories/:id

Accepts any subset of `name`, `description`, `parent_id`, `image_url`, `status`. `parent_id: null` promotes to root. Omitted ≠ null: absent key means unchanged, explicit `null` means clear — the decoder must distinguish, so nullable optional fields are pointer-typed.

Reparenting rules (all → `400 VALIDATION_ERROR` on `parent_id`):

| Condition | `issue` |
|---|---|
| new parent is the node itself | `self_parent` |
| new parent is a descendant of the node | `cycle` |
| `new_parent.depth + 1 + subtree_height(node) > 2` | `max_depth_exceeded` |
| parent not visible in tenant | `not_found` |

`subtree_height` is what makes this correct: moving a node that has children can be legal for the node and illegal for its grandchildren. On a successful reparent the store **rewrites `depth` for the whole subtree** in one statement and appends the node to the end of its new sibling list.

200 → updated object.

### 2.5 DELETE /categories/:id

Query: `reassign_to=<uuid>` **xor** `detach=true` (both together → 400 `issue="conflicting_options"`).

Order of checks — children first, because "move your subcategories" is the more fundamental blocker:

1. **Has child categories** → `409 CONFLICT`, `details.issue="has_children"`, `details.child_count`. Not resolvable by any query param.
2. **Has directly-linked products, no strategy** → `409 CONFLICT`:
   ```json
   { "error": { "code": "CONFLICT", "message": "Category has 24 products.",
     "details": { "product_count": 24, "options": ["reassign_to", "detach"] } } }
   ```
3. **`?reassign_to=<id>`** → move links, then delete → `204`. Target must be visible in tenant, `active`, and not the node being deleted (else 400 `issue="invalid_reassign_target"`). Move is `INSERT … SELECT … ON CONFLICT DO NOTHING` then `DELETE` — products already in the target are not duplicated and are not lost.
4. **`?detach=true`** → delete links explicitly, then delete → `204`.
5. **Empty** → `204`.

Everything above happens in **one transaction** with the row locked `FOR UPDATE`, so the count reported in the 409 is the count acted upon.

### 2.6 PUT /categories/reorder

```json
{ "parent_id": "…|null", "ordered_ids": ["…","…","…"] }
// 200 → { "updated": 3 }
```

Validation, all `400 VALIDATION_ERROR`:

| Condition | `issue` |
|---|---|
| `ordered_ids` empty or > 500 entries | `invalid_length` |
| duplicate ids | `duplicate_ids` |
| any id not a child of `parent_id` (or not in tenant) | `not_siblings` |
| set is not the **complete** sibling set | `incomplete_sibling_set` |

The last two are the load-bearing ones: without them `reorder` becomes an undocumented reparenting endpoint (§6, T3). This endpoint changes `sort_order` and nothing else — never `parent_id`, never `depth`.

---

## 3. Query design

### 3.1 Tree + counts — one query, assembled in Go

```sql
SELECT c.id, c.parent_id, c.name, c.slug, c.description, c.image_url,
       c.depth, c.sort_order, c.status, c.created_at, c.updated_at,
       COALESCE(pc.cnt, 0) AS product_count
FROM categories c
LEFT JOIN (
  SELECT category_id, count(*) AS cnt
  FROM product_categories
  GROUP BY category_id
) pc ON pc.category_id = c.id
WHERE ($1::category_status IS NULL OR c.status = $1)
ORDER BY c.depth, c.sort_order, c.name;
```

RLS scopes both tables to the tenant — no `organization_id` predicate is written by hand, and none is needed. The subquery aggregates only the tenant's `product_categories` rows (RLS applies inside it), and `idx_pc_category` serves the grouping.

**No recursive CTE.** Depth is hard-capped at 2, so the tree is at most three ranks. Fetch the flat rows, build the parent→children map in Go, order children by `sort_order`. Simpler to read than a `WITH RECURSIVE`, and provably terminating.

**`total_product_count` is rolled up in Go, not SQL.** With ≤ 3 ranks the rollup is two passes over an in-memory slice. Doing it in SQL correctly requires `COUNT(DISTINCT product_id)` over a recursive descendant set — measurably more expensive and much harder to read for a number that is only ever displayed on a badge. Trade-off accepted: the Go rollup needs the distinct product-id sets per node, so when any node has children the store fetches `(category_id, product_id)` pairs instead of pre-grouped counts and does both counts in memory. Bounded by the tenant's link count; if a tenant ever crosses ~50k links, switch that path to a recursive CTE with `COUNT(DISTINCT …)`. Note the threshold now so the swap is a known move rather than a surprise.

**CAT-T07 (counts correct after bulk category assignment) falls out for free**: the count is computed from `product_categories` at read time. There is no derived counter to drift and no cache to invalidate.

### 3.2 Reorder — one transaction

```sql
-- 1. lock the sibling set in a deterministic order (id) to prevent deadlock
--    between two concurrent reorders of the same parent
SELECT id FROM categories
WHERE parent_id IS NOT DISTINCT FROM $1::uuid
ORDER BY id
FOR UPDATE;

-- 2. single-statement reorder
UPDATE categories c
SET sort_order = v.ord - 1, updated_at = now()
FROM (SELECT * FROM unnest($2::uuid[]) WITH ORDINALITY AS t(id, ord)) v
WHERE c.id = v.id
  AND c.parent_id IS NOT DISTINCT FROM $1::uuid
RETURNING c.id;
```

- `IS NOT DISTINCT FROM` so a `NULL` parent (root siblings) matches; plain `=` would silently match nothing.
- `unnest … WITH ORDINALITY` turns the client's array order into `sort_order` in one statement — no loop, no round-trip per node.
- The `parent_id` predicate in the UPDATE is a second line of defense: even if validation were bypassed, a foreign node cannot be touched.
- **`rowsAffected` must equal `len(ordered_ids)`** — otherwise roll back and return 400. This is what catches ids from another parent, another tenant (RLS silently drops them), or ids deleted concurrently. Comparing the count is the whole check; skipping it turns a partial write into a silently-reordered tree.
- Step 1's lock also makes the "complete sibling set" check race-free: siblings cannot be added or removed between validation and update.

### 3.3 Reparent — subtree depth rewrite

One `WITH RECURSIVE` walking down from the moved node, setting `depth = new_base + level`. This is the one place recursion is warranted — the subtree shape is not known up front. The DB `CHECK (depth BETWEEN 0 AND 2)` fires if the store's arithmetic is ever wrong, so the invariant has two independent enforcers as docs/02 §6 requires.

---

## 4. Store rules (`category/store.go`)

Every method body is `db.WithTenantTx(...)`. Handlers never see a `pgx.Tx`; the store never sees an `http.ResponseWriter`.

### 4.1 Parent resolution (used by Create and Update)

The single most security-relevant routine in the feature:

1. `parent_id == nil` → depth 0, done.
2. `SELECT id, depth FROM categories WHERE id = $1 FOR SHARE` — RLS-scoped, so another tenant's node returns **no rows** → `400 not_found`. `FOR SHARE` prevents the parent being deleted between check and insert.
3. `parent.depth == 2` → `400 max_depth_exceeded`.
4. On update, additionally: self-check, descendant/cycle check, `subtree_height` check.

Everything else in the feature depends on this being right, which is why it is one function called from both paths rather than two similar blocks.

### 4.2 Error mapping

The store returns typed sentinel errors; `web.ErrorFrom` maps them. Handlers never construct status codes for domain errors.

| Store error | HTTP | `code` | `details` |
|---|---|---|---|
| `ErrParentNotFound` | 400 | VALIDATION_ERROR | `field=parent_id, issue=not_found` |
| `ErrMaxDepth` | 400 | VALIDATION_ERROR | `field=parent_id, issue=max_depth_exceeded` |
| `ErrCycle` / `ErrSelfParent` | 400 | VALIDATION_ERROR | `field=parent_id, issue=cycle|self_parent` |
| `ErrNotSiblings` / `ErrIncompleteSet` | 400 | VALIDATION_ERROR | `field=ordered_ids, issue=…` |
| `ErrDuplicateName` (PG `23505` on `categories_organization_id_name_key`) | 409 | CONFLICT | `field=name, issue=already_exists` |
| `ErrHasChildren` | 409 | CONFLICT | `issue=has_children, child_count=n` |
| `ErrHasProducts` | 409 | CONFLICT | `product_count=n, options=["reassign_to","detach"]` |
| `ErrNotFound` | 404 | NOT_FOUND | — |
| `plan.ErrLimitReached` | 402 | PLAN_LIMIT_REACHED | `limit`, `plan` |

Unique violations are caught from the PG error code and mapped by **constraint name**, not by pre-checking with a SELECT — a pre-check is a race, the constraint is not.

### 4.3 Activity log

Recorded in the same tx, so an audit entry can never exist for a rolled-back change: `created`, `updated` (field-level diff, name/parent/status), `reordered` (`{parent_id, count}` — not the full array), `deleted` (`{name, strategy: none|reassign|detach, product_count}`).

---

## 5. Caching decision: **no cache**

**Decision: no Redis, no in-process cache for the category tree or its counts.** TDD §6 mandates caching only for dashboard counts (60s TTL); this feature adds nothing.

Reasoning:

1. **The dataset is tiny.** Free plan caps categories at 10; paid tiers are unbounded in principle but a 3-level merchandising taxonomy is realistically tens to low hundreds of rows. The tree query is an index scan over a small table plus a grouped scan of `product_categories` on `idx_pc_category`.
2. **Read volume is low.** The tree loads on one screen and populates a few pickers — not a per-request hot path like product search.
3. **Invalidation would be the expensive part, and it is a correctness risk.** A cached count must be invalidated by *product* writes — create, delete, edit-categories, CSV import, and bulk category assignment — i.e. by a feature this one does not own. CAT-T07 exists precisely because stale counts after bulk assignment are the expected failure. Trading a query that is correct by construction for a cache that is correct only if another team remembers to invalidate it is a bad trade at this scale.
4. **If it ever becomes a problem**, the cheap fix is HTTP-level: `ETag` on `GET /categories?view=tree` derived from `max(updated_at)` + row count, letting the browser 304. No shared state, no cross-feature invalidation contract. Not needed at launch.

**Cache keys defined by this feature: none.**

---

## 6. Security pass (threat model)

Trust boundary: authenticated HTTP requests from manager/admin/viewer sessions. Assets: another tenant's taxonomy and product links; the integrity of this tenant's hierarchy. Attacker model: an authenticated user of tenant A holding a valid session, plus a viewer trying to mutate.

| # | Threat (STRIDE) | Vector | Mitigation |
|---|---|---|---|
| **T1** | **Elevation / Tampering** — cross-tenant reparenting | POST/PATCH with `parent_id` = a UUID belonging to tenant B. FK `REFERENCES categories(id)` is org-blind, and RLS `WITH CHECK` validates only the new row's `organization_id`. **A category must never be reparented to another org's node.** | Three independent layers: (1) store resolves the parent by RLS-scoped SELECT → no rows → `400 not_found`; (2) composite FK `(organization_id, parent_id) → (organization_id, id)` (§1.1a) makes the write fail at the DB; (3) RLS on the SELECT itself. Layer 2 is why the extra constraint is worth the two lines. |
| **T2** | **Elevation** — cross-tenant reassign target | `DELETE /categories/:id?reassign_to=<tenant B uuid>` — would push tenant A's product links into tenant B's tree. | Target resolved by the same RLS-scoped lookup; `product_categories` insert carries `organization_id` from the session and is itself RLS-checked. Unknown target → 400, never 404-with-detail. |
| **T3** | **Tampering** — reorder as covert reparenting | `PUT /categories/reorder` with `parent_id=X` and `ordered_ids` containing nodes from another parent. | `parent_id` predicate in the UPDATE + `rowsAffected == len(ids)` assertion + complete-sibling-set check. The endpoint writes `sort_order` only. |
| **T4** | **Elevation** — viewer mutating | Viewer session calling POST/PATCH/DELETE/PUT. | `web.RequireRole("admin","manager")` on all four mutating routes; read routes viewer+. RBAC asserted per-route in tests, not assumed from the UI hiding buttons. |
| **T5** | **Information disclosure** — id probing | 404 vs 403 distinguishing "exists in another tenant" from "does not exist". | RLS returns zero rows either way; the store cannot tell the difference and neither can the attacker. All out-of-scope ids → uniform `404 NOT_FOUND`. |
| **T6** | **Tampering** — mass assignment | POST with `depth: 0`, `sort_order`, `slug`, or `organization_id` in the body. | Strict decode: input structs carry only client-settable fields, unknown fields rejected. `organization_id` always comes from `current_setting('app.current_org')`, never from a payload. |
| **T7** | **XSS (stored)** — `image_url` / `description` | `javascript:` URL in `image_url`; HTML in `description`. | `image_url` validated as absolute `https://` on an allowlisted media host. `description` stored as plain text and rendered as text (React escapes by default; no `dangerouslySetInnerHTML` anywhere in this feature). |
| **T8** | **DoS** — unbounded input | 100k-element `ordered_ids`; multi-MB `description`; pathological `search`. | Caps: `ordered_ids` ≤ 500, name ≤ 120, description ≤ 2000, search ≤ 100, request body ≤ 64KB. Global rate limiting from `web/`. |
| **T9** | **Repudiation** | Silent destructive delete. | `activity.Record` in the same tx for every mutation, including the delete strategy used and the product count affected. |
| **T10** | **Data loss (Tampering)** | `product_categories.category_id ON DELETE CASCADE` silently drops links on delete. | Product-count guard inside the same tx, with the category row locked `FOR UPDATE`; deletion only proceeds after an explicit strategy. See §0.1. |
| **T11** | **Spoofing / CSRF** | Cross-site POST/DELETE using the httpOnly session cookie. | `X-CSRF-Token` enforced by shared middleware on all state-changing requests (docs/03 §1); this feature adds no cookie-authenticated GET side effects. |

**Tenant-isolation tests are the blocking suite (docs/05 §4.2).** Minimum: tenant B's category id as `parent_id`, as `reassign_to`, inside `ordered_ids`, and as the `:id` path param — all four must fail without revealing existence.

---

## 7. Go package layout

```
e-commerce-api/
├── migrations/
│   └── 0002_categories.sql        ← the ONLY migration this feature owns
└── category/
    ├── handler.go     HTTP only: decode → store call → web.JSON. No SQL.
    ├── store.go       SQL + rules: depth, slug, delete flow, reorder. No ResponseWriter.
    ├── tree.go        flat rows → nested tree; total_product_count rollup;
    │                  search/status ancestor retention. Pure functions, no I/O.
    ├── slug.go        Slugify + uniqueness suffix loop.
    ├── types.go       Category, CreateInput, UpdateInput, ReorderInput, sentinel errors.
    ├── store_test.go  testcontainers Postgres: CAT-T01..T08 + tenant isolation.
    ├── tree_test.go   pure table-driven tests for assembly + rollup (no DB).
    └── handler_test.go httptest: status codes, RBAC, error envelope shape.
```

Consistent with TDD §4: one folder per feature, handler + store, no interfaces, no shared code outside `web/` and `db/`. `tree.go` and `slug.go` stay inside `category/` because nothing else uses them.

**Routes** (wired in `cmd/api/main.go`):

```
r.Route("/categories", func(r chi.Router) {
    r.Get("/", h.List)
    r.Group(func(r chi.Router) {          // manager+ only
        r.Use(web.RequireRole("admin", "manager"))
        r.Put("/reorder", h.Reorder)      // BEFORE /{id} — literal beats pattern
        r.Post("/", h.Create)
        r.Patch("/{id}", h.Update)
        r.Delete("/{id}", h.Delete)
    })
    r.Get("/{id}", h.Get)
})
```

`Store` holds only `*pgxpool.Pool`. `Handler` holds only `*Store`. No DI container, no interfaces — a second implementation does not exist.

---

## 8. Frontend design (`e-commerce-web/`)

### 8.1 Files

```
app/(app)/categories/
  page.tsx                        Server Component: initial tree fetch, renders shell
  loading.tsx                     Skeleton tree
components/categories/
  category-manager.tsx            'use client' — owns view mode, filters, panel/dialog state
  category-toolbar.tsx            view toggle, status filter, debounced search, "+ New Category"
  category-tree.tsx               role="tree", roving tabindex, keyboard reorder
  category-tree-node.tsx          recursive; role="treeitem"; expand, drag handle, actions
  category-flat-table.tsx         shadcn Table + breadcrumb path + pagination
  category-form-panel.tsx         shadcn Sheet — create & edit
  parent-select.tsx               tree-shaped picker; disables depth-2 (and invalid) nodes
  category-picker-dialog.tsx      reassign target picker
  delete-category-dialog.tsx      3 states: confirm | blocked-children | has-products
  product-count-badge.tsx         direct + rollup counts
lib/categories/
  types.ts                        shared contract (§8.5)
  api.ts                          typed wrappers over the shared API client
  use-category-tree.ts            fetch + cache + invalidate
  use-reorder.ts                  optimistic reorder + revert
  tree-utils.ts                   flatten, findNode, moveWithinSiblings, visible-order
```

### 8.2 Component tree

```
CategoriesPage (server)
└── CategoryManager (client)
    ├── CategoryToolbar          view toggle · status · search · + New
    ├── CategoryTree             view=tree            role="tree"
    │   └── CategoryTreeNode ×N  (recursive, ≤3 deep) role="treeitem"
    │       ├── ExpandChevron
    │       ├── DragHandle       aria-describedby → keyboard-reorder instructions
    │       ├── NodeLabel + StatusBadge
    │       ├── ProductCountBadge
    │       └── NodeActions      + child (hidden at depth 2) · Edit · Delete
    ├── CategoryFlatTable        view=flat, paginated, sortable
    ├── CategoryFormPanel        Sheet
    │   ├── NameField (+ live slug preview)
    │   ├── DescriptionField
    │   ├── ImageField
    │   └── ParentSelect         depth-2 nodes disabled
    ├── DeleteCategoryDialog
    │   ├── ConfirmState
    │   ├── BlockedByChildrenState
    │   └── HasProductsState → RadioGroup(reassign | detach)
    │       └── CategoryPickerDialog
    └── LiveRegion               aria-live="polite" — reorder/CRUD announcements
```

### 8.3 Interactions

**Create (docs/04 §4.1).** "+ New Category" opens the panel with `parent_id = null`; "+" on a node pre-fills that node as parent. Duplicate name (409) → inline field error, panel stays open. 402 → the shared upgrade modal (CAT-T08). Depth is unreachable by construction: `ParentSelect` disables depth-2 nodes, and `+` is not rendered on them. The 400 `max_depth_exceeded` path is still handled — the UI guard is convenience, the server is the boundary. On success the panel closes, the tree refetches, and the new node is highlighted and scrolled into view.

**Reorder (docs/04 §4.2, CAT-T03).** Drag is constrained to siblings — drop targets outside the dragged node's sibling list are not registered, so cross-parent drags are impossible rather than merely rejected. On drop: reorder local state immediately, fire `PUT /categories/reorder`, and on failure restore the snapshot taken before the mutation and toast "Couldn't save order". Concurrent reorders are serialized in a one-deep queue so a fast second drag cannot race the first response.

**Keyboard reorder (docs/05 §9 — required, not optional).** The tree is a real `role="tree"` with roving tabindex:

| Key | Action |
|---|---|
| `↑` / `↓` | move focus through visible nodes |
| `→` / `←` | expand / collapse (or move to parent) |
| `Home` / `End` | first / last visible node |
| **`Alt+↑` / `Alt+↓`** | **move the focused node within its siblings** — same optimistic path as drag |
| `Enter` | open edit panel |
| `Delete` | open delete dialog |
| type-ahead | jump to node by first letters |

Every reorder announces through the live region: "Men moved to position 2 of 4." Failure announces the revert as well as toasting — a toast alone is not an accessible failure signal. The drag handle is a real `<button>` carrying the same `Alt+Arrow` behavior, so pointer and keyboard share one code path (`moveWithinSiblings`) and cannot drift.

**Delete (docs/04 §4.3).** One dialog, three states driven by the API response. Optimistic deletion is deliberately **not** used — the outcome is unknown until the server answers.

**Viewer role.** Read-only: no "+ New", no drag handles, no row actions, tree not reorderable. The server enforces it independently (T4).

### 8.4 Data fetching

`page.tsx` fetches the tree server-side for a fast first paint; `CategoryManager` hydrates it as initial state. Mutations refetch the tree (one small request) rather than patching cached state — with a dataset this size, correctness beats cleverness, and it keeps `total_product_count` honest. The one exception is reorder, which is optimistic by requirement and reconciles on the next fetch.

### 8.5 Shared contract (`lib/categories/types.ts`)

```ts
export type CategoryStatus = 'active' | 'archived';

export interface Category {
  id: string;
  name: string;
  slug: string;
  parent_id: string | null;
  depth: 0 | 1 | 2;
  sort_order: number;
  status: CategoryStatus;
  description: string | null;
  image_url: string | null;
  product_count: number;        // direct links — drives the delete flow
  total_product_count: number;  // rollup incl. descendants, distinct products
  created_at: string;           // ISO 8601 UTC
  updated_at: string;
}

export interface CategoryNode extends Category {
  children: CategoryNode[];
  matched?: boolean;   // false = ancestor kept only for context under ?search
  filtered?: boolean;  // true = skeleton kept only to host a surviving descendant
}

export interface CategoryFlatItem extends Category {
  path: string[];      // ["Apparel", "Men", "T-Shirts"]
}

export interface CategoryDetail extends Category {
  path: string[];
  child_count: number;
}

export interface CreateCategoryInput {
  name: string;
  description?: string | null;
  parent_id?: string | null;
  image_url?: string | null;
}

// undefined = leave unchanged; null = clear
export interface UpdateCategoryInput {
  name?: string;
  description?: string | null;
  parent_id?: string | null;
  image_url?: string | null;
  status?: CategoryStatus;
}

export interface ReorderInput  { parent_id: string | null; ordered_ids: string[] }
export interface ReorderResult { updated: number }

export type DeleteStrategy =
  | { kind: 'none' }
  | { kind: 'reassign'; reassign_to: string }
  | { kind: 'detach' };

// Narrowed shapes of the shared error envelope (docs/03 §1.1)
export interface HasChildrenDetails { issue: 'has_children'; child_count: number }
export interface HasProductsDetails {
  product_count: number;
  options: Array<'reassign_to' | 'detach'>;
}
export type CategoryFieldIssue =
  | 'max_depth_exceeded' | 'not_found' | 'cycle' | 'self_parent'
  | 'already_exists' | 'not_siblings' | 'incomplete_sibling_set'
  | 'duplicate_ids' | 'invalid_length' | 'invalid_reassign_target'
  | 'conflicting_options';

export const MAX_DEPTH = 2;
export const canHaveChildren = (c: Category) => c.depth < MAX_DEPTH;
```

`canHaveChildren` is the single source of truth for disabling depth-2 parents in `ParentSelect` and hiding "+" in `NodeActions` — one predicate, so the two controls cannot disagree.

---

## 9. Test coverage map (docs/05 §4.4)

| ID | Covered by |
|---|---|
| CAT-T01 | `store_test.go` CRUD + slug generation + slug/name collision → 409; `slug.go` unit tests for folding/fallback |
| CAT-T02 | `store_test.go` create at depths 0/1/2, reject at 3 (create **and** reparent-with-subtree); component test that `ParentSelect` disables depth-2 |
| CAT-T03 | `store_test.go` reorder persistence + `rowsAffected` mismatch rollback; RTL test of optimistic revert + toast; **keyboard `Alt+↑/↓` covered by the same test** |
| CAT-T04 | `store_test.go` delete empty → 204 |
| CAT-T05 | `store_test.go` 409 with count; `reassign_to` moves links (incl. `ON CONFLICT` overlap case); `detach` removes links |
| CAT-T06 | `store_test.go` delete with children → 409 `has_children` |
| CAT-T07 | `tree_test.go` rollup with a product in two sibling categories (distinct); `store_test.go` count re-read after a bulk assignment |
| CAT-T08 | `handler_test.go` 11th category on Free → 402; RTL test that the upgrade modal opens |
| docs/05 §4.2 | Tenant isolation: foreign id as `parent_id`, `reassign_to`, in `ordered_ids`, as path param |
| docs/05 §9 | axe-core on the Category Manager; manual keyboard pass incl. reorder alternative and modal focus trap |
