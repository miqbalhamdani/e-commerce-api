# `categories` — API Contract

**Status:** Implemented (wave 2). Package `e-commerce-api/category`, migration `0002_categories.sql`.
**Audience:** the phase-3 frontend, and the products feature (migration 0003).

> This file is the interface. Build against it. You should never need to open
> `category/*.go`. If something you need is missing here, that is a bug in this
> file — say so rather than reading the Go source.
>
> It builds on `auth-tenancy-contract.md`: the error envelope (§2), pagination
> (§3), cookies/CSRF (§4) and the plan catalogue (§5) are defined there and are
> not repeated.

---

## 1. Routes

Base `/v1`. All routes sit in the authenticated group:
`Authenticate → RateLimitUser → CSRF → Tenant → (ReadOnlyGuard) → RequireRole`.

| Method | Path | admin | manager | viewer | ReadOnlyGuard |
|---|---|:--:|:--:|:--:|:--:|
| GET | `/categories` | ✅ | ✅ | ✅ | no |
| GET | `/categories/{id}` | ✅ | ✅ | ✅ | no |
| POST | `/categories` | ✅ | ✅ | 403 | yes |
| PATCH | `/categories/{id}` | ✅ | ✅ | 403 | yes |
| DELETE | `/categories/{id}` | ✅ | ✅ | 403 | yes |
| PUT | `/categories/reorder` | ✅ | ✅ | 403 | yes |

`PUT /categories/reorder` is a literal segment registered before `/{id}`;
`reorder` is never parsed as an id.

Mutations require `X-CSRF-Token` and an allowlisted `Origin`. An organization
past its payment grace window answers `403 {issue:"org_read_only"}` on the four
mutating routes.

---

## 2. Types

TypeScript, ready to paste into `lib/categories/types.ts`.

```ts
export type CategoryStatus = 'active' | 'archived';

/** The node shape shared by every response. */
export interface Category {
  id: string;
  name: string;
  slug: string;                 // server-generated, immutable after create
  parent_id: string | null;
  depth: 0 | 1 | 2;
  sort_order: number;           // 0-based within the sibling list
  status: CategoryStatus;
  description: string | null;
  image_url: string | null;

  /** Products linked DIRECTLY to this node. Drives the delete flow. */
  product_count: number;
  /** DISTINCT products across this node and all descendants. Badge only. */
  total_product_count: number;

  created_at: string;           // ISO 8601 UTC
  updated_at: string;
}

/** ?view=tree */
export interface CategoryNode extends Category {
  children: CategoryNode[];     // always an array, never null
  /** Present only when ?search is set. false = ancestor kept for context. */
  matched?: boolean;
  /** Present only when ?status is set. true = kept to host a descendant. */
  filtered?: boolean;
}

/** ?view=flat */
export interface CategoryFlatItem extends Category {
  path: string[];               // ["Apparel", "Men", "T-Shirts"]
}

/** GET /categories/{id} */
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

/** undefined = leave unchanged; null = clear. The API distinguishes them. */
export interface UpdateCategoryInput {
  name?: string;
  description?: string | null;
  parent_id?: string | null;
  image_url?: string | null;
  status?: CategoryStatus;
}

export interface ReorderInput  { parent_id: string | null; ordered_ids: string[] }
export interface ReorderResult { updated: number }

export const MAX_DEPTH = 2;
export const canHaveChildren = (c: Category) => c.depth < MAX_DEPTH;
```

### 2.1 The two count fields

`docs/03-API-Spec.md` §3 shows a single `product_count` whose example values
exceed the sum of the children — ambiguous between a direct count and a subtree
rollup. Both ship, because the UI needs both and cannot derive one from the
other:

- **`product_count`** — direct links only. This is the number the delete guard
  acts on and the number the "this category contains N products" modal must
  show. Never use `total_product_count` there.
- **`total_product_count`** — `COUNT(DISTINCT product_id)` over the node and its
  descendants. A product in both *Men* and *T-Shirts* counts **once** under
  *Apparel*, so this is not the sum of the children's values.

Both are computed from `product_categories` on every read. There is no cached
or denormalized counter, so a bulk product assignment by another feature is
reflected on the next request with no invalidation step (CAT-T07).

Before migration 0003 creates `product_categories`, both fields are `0`.

---

## 3. `GET /categories`

### Query parameters

| Param | Values | Default | Notes |
|---|---|---|---|
| `view` | `tree` \| `flat` | `tree` | anything else → 400 `{field:"view", issue:"unsupported_value"}` |
| `status` | `active` \| `archived` | none | anything else → 400 `{field:"status", issue:"unsupported_value"}` |
| `search` | free text, ≤ 100 chars | none | case-insensitive substring on `name`; longer → 400 `too_long` |
| `page` | ≥ 1 | 1 | **flat only** — ignored in tree view |
| `limit` | 25 \| 50 \| 100 | 25 | **flat only** |

### `view=tree` — 200

No pagination: the whole tree comes back in one response, bounded by the depth
cap and by realistic taxonomy sizes.

```json
{
  "data": [
    {
      "id": "6f0f…", "name": "Apparel", "slug": "apparel",
      "parent_id": null, "depth": 0, "sort_order": 0, "status": "active",
      "description": null, "image_url": null,
      "product_count": 1, "total_product_count": 3,
      "created_at": "2026-01-04T09:12:00Z", "updated_at": "2026-02-11T14:03:00Z",
      "children": [
        {
          "id": "8a21…", "name": "Men", "slug": "men",
          "parent_id": "6f0f…", "depth": 1, "sort_order": 0, "status": "active",
          "description": null, "image_url": null,
          "product_count": 1, "total_product_count": 2,
          "created_at": "…", "updated_at": "…",
          "children": [
            { "id": "c3d4…", "name": "T-Shirts", "slug": "t-shirts",
              "parent_id": "8a21…", "depth": 2, "sort_order": 0, "status": "active",
              "description": null, "image_url": null,
              "product_count": 1, "total_product_count": 1,
              "created_at": "…", "updated_at": "…", "children": [] }
          ]
        }
      ]
    }
  ]
}
```

- `data` is never `null`; an empty tenant returns `{"data": []}`.
- `children` is never `null`; a leaf returns `[]`.
- Roots are ordered by `sort_order`, then `name`. Siblings likewise.
- There is no `meta` key in tree view.

### `view=flat` — 200

Same node shape **without `children`**, **with `path`**, ordered by
`depth`, then `sort_order`, then `name`, paginated with the standard envelope.

```json
{
  "data": [
    { "id": "6f0f…", "name": "Apparel", "depth": 0, "path": ["Apparel"],
      "product_count": 1, "total_product_count": 3, "…": "…" },
    { "id": "8a21…", "name": "Men", "depth": 1, "path": ["Apparel","Men"],
      "product_count": 1, "total_product_count": 2, "…": "…" }
  ],
  "meta": { "page": 1, "limit": 25, "total": 3, "total_pages": 1 }
}
```

`path` is the breadcrumb including the node itself, so a flat table needs no
second request.

### Filter semantics

**`status`** filters rows, but a node that does not match is still returned —
flagged `"filtered": true` — when it has a surviving descendant. Without that,
a matching child would be orphaned out of the tree and become unreachable.
Render such a node as a muted, non-selectable container.

**`search`** returns matching nodes **together with all their ancestors**, so
the breadcrumb stays renderable. Every surviving node carries `matched`:
`true` for a real hit, `false` for an ancestor kept only for context. Grey out
`matched: false` rows.

Counts are computed over the **unfiltered** tree: a badge always shows the real
number of products under a node, not the number that survived a filter.

---

## 4. `GET /categories/{id}` — 200

```json
{
  "id": "8a21…", "name": "Men", "slug": "men", "parent_id": "6f0f…",
  "depth": 1, "sort_order": 0, "status": "active",
  "description": null, "image_url": null,
  "product_count": 1, "total_product_count": 2,
  "created_at": "…", "updated_at": "…",
  "path": ["Apparel", "Men"],
  "child_count": 1
}
```

No `children` key. `404 NOT_FOUND` when the id does not exist **or** belongs to
another organization — the two are deliberately indistinguishable.
A malformed uuid is `400 [{field:"id", issue:"invalid_uuid"}]`.

---

## 5. `POST /categories` — 201

```json
{ "name": "T-Shirts", "description": "All tees", "parent_id": "8a21…", "image_url": null }
```

Only these four keys are accepted. `slug`, `depth`, `sort_order`, `status`,
`id` and `organization_id` are **rejected**, not ignored:
`400 [{field:"<name>", issue:"unknown_field"}]`. A client cannot smuggle
`depth: 0` under a level-2 parent.

Server-assigned on create:

| Field | Rule |
|---|---|
| `slug` | generated from `name`: lowercased, accents folded to ASCII, runs of non-alphanumerics collapsed to `-`, trimmed, ≤ 120 chars. Collisions get `-2`, `-3`, …; a name that folds to nothing (all emoji, all CJK) becomes `category-<8 hex>`. Case-insensitive and unique per organization. **Immutable** — renaming does not re-slug. |
| `depth` | `parent.depth + 1`, or `0` for a root |
| `sort_order` | `max(sibling.sort_order) + 1`, or `0` for the first sibling |
| `status` | `active` |

Response body is the full `Category` with `product_count: 0` and
`total_product_count: 0`.

### Field rules

| Field | Rule | Failure |
|---|---|---|
| `name` | required, trimmed, 1–120 chars, unique per org | `required` / `too_long` / 409 `already_exists` |
| `description` | optional, ≤ 2000 chars, plain text (rendered as text, never as HTML) | `too_long` |
| `parent_id` | optional uuid; must be visible in the tenant and at depth ≤ 1 | see §8 |
| `image_url` | optional, absolute `https://` URL, ≤ 2048 chars; `javascript:` and `data:` are rejected | `invalid_url` / `too_long` / `unsupported_value` |

Empty and whitespace-only `description` / `image_url` are stored as `null`.

---

## 6. `PATCH /categories/{id}` — 200

Any subset of `name`, `description`, `parent_id`, `image_url`, `status`.

**Absent ≠ null.** An absent key leaves the field unchanged; an explicit `null`
clears it. `parent_id: null` promotes the node to a root. Send only what
changed. An empty body is `400 [{field:"body", issue:"required"}]`.

Response is the full updated `Category`.

Reparenting rules — all `400 VALIDATION_ERROR` on `parent_id`:

| Condition | `issue` |
|---|---|
| new parent is the node itself | `self_parent` |
| new parent is a descendant of the node | `cycle` |
| `new_parent.depth + 1 + subtree_height(node) > 2` | `max_depth_exceeded` |
| new parent not visible in the tenant (absent, or another org's) | `not_found` |

`subtree_height` matters: moving a node that has children can be legal for the
node and illegal for its grandchildren. On a successful reparent the server
rewrites `depth` for the **whole subtree** and appends the node to the end of
its new sibling list, so a follow-up `GET` is required to see the descendants'
new depths.

---

## 7. `DELETE /categories/{id}` — 204

Query: `?reassign_to=<uuid>` **xor** `?detach=true`. Both together →
`400 [{field:"detach", issue:"conflicting_options"}]`.

Checks run in this order, all inside one transaction with the row locked, so
the count reported in a 409 is the count that would be acted upon:

1. **Has child categories** → `409` `details.issue = "has_children"`. **Not
   resolvable by any query parameter** — the user must move or delete the
   subcategories first.
2. **Has directly-linked products, no strategy** → `409` with
   `details.product_count` and `details.options`.
3. **`?reassign_to=<id>`** → links move to the target, then the category is
   deleted → `204`. The target must be visible in the tenant, `active`, and not
   the node being deleted; otherwise
   `400 [{field:"reassign_to", issue:"invalid_reassign_target"}]`.
   Products already in the target are not duplicated and not lost.
4. **`?detach=true`** → links are deleted, then the category is deleted → `204`.
5. **Empty** → `204`.

A strategy on a category with no products is harmless and ignored.

The guard is load-bearing: `product_categories.category_id` is
`ON DELETE CASCADE`, so a category delete that skipped the count would silently
drop product links with no warning.

---

## 8. `PUT /categories/reorder` — 200

```json
{ "parent_id": "6f0f…", "ordered_ids": ["c3d4…", "8a21…", "0b71…"] }
```

```json
{ "updated": 3 }
```

`parent_id: null` reorders the root list. `sort_order` becomes the array index
(0-based). **This endpoint changes `sort_order` and nothing else** — never
`parent_id`, never `depth`. All siblings are updated in one transaction; a
partial write is impossible.

Validation, all `400 VALIDATION_ERROR` on `ordered_ids`:

| Condition | `issue` |
|---|---|
| empty, or more than 500 entries | `invalid_length` |
| duplicate ids | `duplicate_ids` |
| any id is not a child of `parent_id`, or not in the tenant | `not_siblings` |
| the set is not the **complete** sibling list | `incomplete_sibling_set` |

The last two are what stop `reorder` becoming an undocumented reparenting
endpoint. A `parent_id` that is not visible in the tenant has no siblings and
yields `not_siblings`.

Optimistic UI: apply locally, fire the request, and on any non-200 restore the
snapshot taken before the drag and refetch.

---

## 9. Error reference

All errors use the shared envelope from the foundation contract §2:

```json
{ "error": { "code": "…", "message": "…", "details": … } }
```

`details` is an **array** of `{field, issue}` for `VALIDATION_ERROR` and for
unique-constraint conflicts, and an **object** for the two business conflicts.

| HTTP | `code` | `details` | Raised by |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"name", issue:"required"\|"too_long"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"description", issue:"too_long"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"image_url", issue:"invalid_url"\|"too_long"\|"unsupported_value"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"parent_id", issue:"not_found"\|"max_depth_exceeded"\|"self_parent"\|"cycle"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"ordered_ids", issue:"invalid_length"\|"duplicate_ids"\|"not_siblings"\|"incomplete_sibling_set"}]` | PUT reorder |
| 400 | `VALIDATION_ERROR` | `[{field:"reassign_to", issue:"invalid_reassign_target"\|"invalid_uuid"}]` | DELETE |
| 400 | `VALIDATION_ERROR` | `[{field:"detach", issue:"conflicting_options"}]` | DELETE |
| 400 | `VALIDATION_ERROR` | `[{field:"<any>", issue:"unknown_field"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"view"\|"status"\|"search"\|"limit"\|"page", issue:"unsupported_value"\|"too_long"}]` | GET |
| 401 | `UNAUTHENTICATED` | `null` | any |
| 402 | `PLAN_LIMIT_REACHED` | `{resource:"categories", used, limit, plan}` | POST |
| 403 | `FORBIDDEN` | `{required_roles:[…]}` or `{issue:"org_read_only"}` | mutations |
| 404 | `NOT_FOUND` | `null` | GET/PATCH/DELETE by id |
| 409 | `CONFLICT` | `[{field:"name", issue:"already_exists"}]` | POST |
| 409 | `CONFLICT` | `{issue:"has_children", child_count:n}` | DELETE |
| 409 | `CONFLICT` | `{issue:"has_products", product_count:n, options:["reassign_to","detach"]}` | DELETE |
| 429 | `RATE_LIMITED` | `{retry_after}` | any |

```ts
export interface HasChildrenDetails {
  issue: 'has_children';
  child_count: number;
}
export interface HasProductsDetails {
  issue: 'has_products';
  product_count: number;
  options: Array<'reassign_to' | 'detach'>;
}
export type CategoryFieldIssue =
  | 'required' | 'too_long' | 'unknown_field' | 'unsupported_value'
  | 'invalid_uuid' | 'invalid_url' | 'already_exists'
  | 'max_depth_exceeded' | 'not_found' | 'cycle' | 'self_parent'
  | 'invalid_length' | 'duplicate_ids' | 'not_siblings'
  | 'incomplete_sibling_set' | 'invalid_reassign_target'
  | 'conflicting_options';
```

### 9.1 402 — the Free-plan cap

The Free plan allows **10** categories; the 11th `POST` is:

```json
{ "error": { "code": "PLAN_LIMIT_REACHED",
             "message": "…",
             "details": { "resource": "categories", "used": 10,
                          "limit": 10, "plan": "free" } } }
```

`limit: null` means unlimited (Starter and Pro). Open the shared upgrade modal;
do not close the create panel.

---

## 10. Caching

**None.** No Redis keys, no in-process cache, no `Cache-Control` beyond the
defaults. Counts are read live so they cannot go stale, and the frontend is
expected to refetch the tree after any mutation (one small request) rather than
patching cached state. Reorder is the single exception: apply optimistically,
reconcile on the next fetch.

---

## 11. Notes for migration 0003 (products)

- `categories` has `UNIQUE (organization_id, id)` named
  `categories_org_id_key`, in exactly that column order. Build the
  defence-in-depth composite FK against it:
  ```sql
  FOREIGN KEY (organization_id, category_id)
      REFERENCES categories (organization_id, id) ON DELETE CASCADE
  ```
- `product_categories` must carry its own denormalized `organization_id` with
  its own `tenant_isolation` policy (foundation contract §8).
- `product_categories.category_id` is expected to be `ON DELETE CASCADE`, and
  `idx_pc_category ON (category_id)` is expected to exist — the category tree
  read groups on it.
- The category store reads `product_categories` through a `to_regclass` probe,
  so nothing breaks before 0003 lands and nothing needs changing after.
- Do not add a category count column to `products` or a product count column to
  `categories`. Both counts are derived at read time on purpose.

---

## 12. Divergences

Flagged for the orchestrator.

1. **Two count fields instead of docs/03 §3's one.** Deliberate, ordered by the
   orchestrator, described in §2.1.
2. **`details` for `VALIDATION_ERROR` is an array, not an object.** The design
   and the task brief both write `details.field="parent_id"`; the foundation's
   canonical envelope (auth-tenancy-contract §2) is
   `details: [{field, issue}]`, and that is what ships — one envelope for the
   whole API beats a per-feature shape. Read `details[0].field`.
3. **The two 409 bodies carry an `issue` key.** The design showed
   `has_children` as `details.issue` but omitted it from the has-products
   payload. Both now have it, so a single discriminated union handles them.
4. **A `?status`-skeleton node carries its full data**, not just id/name/depth
   as the design's prose suggested. It is flagged `filtered: true`; render it
   muted rather than relying on absent fields.
5. **`image_url` host allowlist is configurable but empty by default.** The
   media feature owns the bucket host and has not shipped, so the check
   currently enforces "absolute `https://` URL, ≤ 2048 chars". Populating
   `category.AllowedImageHosts` at start-up tightens it with no code change.
6. **Slug folding uses a curated Latin transliteration table**, not full NFKD
   via `golang.org/x/text`. Every unmapped rune still degrades to a `-`
   separator and the empty-slug fallback covers the rest, so behaviour matches
   the design for all Latin scripts without adding a dependency.
7. **`?status` and `?search` are applied in the application, not in SQL.** Both
   filters must keep non-matching ancestors so the tree stays connected, so the
   query has to read every row of a depth-capped, tenant-scoped table anyway.
   No trigram index was added for `name` — it would only cost write
   amplification.
