# Products — API contract

Wave 2, migration `0003_products.sql`. This file is the **complete** description
of the product API. Phase 3 builds the UI from this document alone and must not
read `e-commerce-api/product/*.go`.

Read alongside:

- `auth-tenancy-contract.md` — the envelope, cookies, CSRF, pagination, RBAC,
  the `ReadOnlyGuard`, rate limits. Everything in §8 (wave-2 obligations) is
  honoured here.
- `categories-contract.md` — the `category_ids` a product carries come from
  there, and §11 of that file is the source of the composite-FK requirement this
  feature depends on.

Base path: `/v1`. Every route below is authenticated; see §7.

---

## 1. The product object

One shape, returned by every endpoint that returns a product — list item, detail,
create, update, duplicate. There is no "summary" variant.

```json
{
  "id": "9f1d2e3a-4b5c-6d7e-8f90-a1b2c3d4e5f6",
  "name": "Blue Cotton T-Shirt",
  "sku": "TSHIRT-BLU-M",
  "description": "<p>Soft cotton tee.</p>",
  "price": "19.99",
  "compare_at_price": "24.99",
  "cost": "7.50",
  "status": "active",
  "tags": ["summer", "cotton"],
  "categories": [{ "id": "…", "name": "T-Shirts" }],
  "images": [
    { "id": "…", "url": "https://…", "thumb_url": "https://…",
      "alt_text": null, "sort_order": 0 }
  ],
  "created_at": "2026-08-01T10:00:00Z",
  "updated_at": "2026-08-10T14:30:00Z"
}
```

### Field rules

| Field | Type | Notes |
|---|---|---|
| `id` | uuid | server-assigned |
| `name` | string | 1..200 chars, trimmed |
| `sku` | string | 1..64 chars, `^[A-Za-z0-9._-]+$`, **case-insensitively unique per organization** |
| `description` | string \| **null** | sanitized HTML (§6). `null` when absent — never `""` |
| `price` | **string** | always present, `"0"` if not supplied |
| `compare_at_price` | string \| null | |
| `cost` | string \| null | |
| `status` | `"draft" \| "active" \| "archived"` | |
| `tags` | string[] | never `null`; ≤ 20 entries, each ≤ 50 chars, de-duplicated, trimmed |
| `categories` | object[] | never `null`; ordered **by name ascending** |
| `images` | object[] | never `null`; ordered by `sort_order`. Empty until the media feature (migration 0004) ships |
| `created_at`, `updated_at` | string | UTC ISO-8601, always `…Z` |

**Money is a JSON string, never a number.** `price`, `compare_at_price` and
`cost` are `numeric(12,2)` in Postgres and serialize as `"19.99"`. A JSON number
round-trips through `float64` in both Go and JavaScript and loses cents. Parse
for display only; do arithmetic in integer cents or a decimal library, and send
strings back.

`categories[]` carries only `id` and `name` — never the parent chain, depth or
counts. Fetch `/v1/categories` for the tree.

---

## 2. Endpoints

| Method | Path | Role | Success |
|---|---|---|---|
| GET | `/v1/products` | viewer+ | 200 `{data, meta}` |
| GET | `/v1/products/{id}` | viewer+ | 200 product |
| GET | `/v1/products/{id}/activity` | viewer+ | 200 `{data, meta}` |
| POST | `/v1/products` | manager+ | **201** product |
| PATCH | `/v1/products/{id}` | manager+ | 200 product |
| DELETE | `/v1/products/{id}` | manager+ | **204** no body |
| POST | `/v1/products/{id}/duplicate` | manager+ | **201** product |
| POST | `/v1/products/bulk` | manager+ | 200 `{succeeded, failed, errors}` |

`bulk` is a literal path segment and is matched before `{id}`. There is no
`POST /v1/products/{id}`.

A malformed uuid in `{id}` is **400** `[{field:"id", issue:"invalid_uuid"}]`, not
404 — it is a client bug and answering 404 would hide it.

---

## 3. `GET /v1/products`

### Query parameters

| Param | Type | Rules | On violation |
|---|---|---|---|
| `q` | string | trimmed, ≤ 200 chars. Empty ⇒ no text predicate | 400 `{field:"q", issue:"too_long"}` |
| `category_id` | uuid | must parse. A uuid from another tenant simply matches nothing | 400 `{field:"category_id", issue:"invalid_uuid"}` |
| `status` | enum | `draft` \| `active` \| `archived`, case-sensitive | 400 `{field:"status", issue:"unsupported_value"}` |
| `price_min` | decimal string | `^(0\|[1-9][0-9]{0,9})(\.[0-9]{1,2})?$`. No sign, ≤ 2 dp, no leading zeros | 400 `{field:"price_min", issue:"unsupported_value"}` |
| `price_max` | decimal string | same pattern | 400 `{field:"price_max", issue:"unsupported_value"}` |
| — | | `price_min > price_max` | 400 `{field:"price_min", issue:"too_large"}` |
| `tags` | csv | split on `,`, trimmed, empty segments dropped, de-duplicated. ≤ 20 tags, each ≤ 50 chars. Matches **any** (array overlap), not all | 400 `{field:"tags", issue:"too_long"}` |
| `sort` | enum | §3.1 | 400 `{field:"sort", issue:"unsupported_value"}` |
| `page` | int | ≥ 1, default 1 | 400 `{field:"page", issue:"must_be_positive_integer"}` |
| `limit` | int | **exactly** 25, 50 or 100. Default 25. Not clamped — rejected | 400 `{field:"limit", issue:"unsupported_value"}` |

Filters compose with AND. `q` matches name (full-text + substring), SKU
(full-text + substring, case-insensitive) and description (full-text, stemmed
English). Tags are **not** searched by `q` — filter with `?tags=` instead.

`status` is unfiltered by default: **archived products appear in an unfiltered
list.** The UI is expected to ship a default `status` chip; that is a UI
default, not an API default.

### 3.1 The `sort` whitelist

Closed set. Anything else is 400 — never a silently applied default.

| Value | Orders by |
|---|---|
| `name` / `-name` | product name |
| `price` / `-price` | price |
| `created_at` / `-created_at` | creation time |
| `updated_at` / `-updated_at` | last modification |
| `relevance` / `-relevance` | full-text rank. **Requires a non-empty `q`** — otherwise 400 |

A leading `-` means descending. `id` is appended as a tiebreaker in the same
direction on every sort, so paging is stable across pages even when the sort
column has duplicate values.

**Defaults:** `-updated_at`, except when `q` is non-empty and `sort` was not
supplied, in which case the default is `-relevance`. Name and SKU are weighted
above description in the ranking.

Sorting is case-sensitive at the database collation level; do not assume
`name` sorts identically to `Array.prototype.sort`.

### 3.2 Response

```json
{
  "data": [ /* product objects, §1 */ ],
  "meta": { "page": 1, "limit": 25, "total": 342, "total_pages": 14 }
}
```

`data` is never `null`. `total` is exact and always describes the same filter
set as `data`. `total_pages = ceil(total / limit)`, minimum **1**.

**A page past the end is 200 with `data: []` and accurate `meta` — never a
404.** `meta.page` echoes what was requested, so `page: 9, total_pages: 1` is a
legitimate response.

Pagination is `page`/`limit` on the wire. There is no cursor token, and none
will be added; jump-to-page is part of the contract. (Internally the server
memoizes page boundaries in Redis for 120s to make Next cheap. It is invisible,
has no header, and never changes a result.)

---

## 4. `POST /v1/products` → 201

```json
{
  "name": "Blue Cotton T-Shirt",
  "sku": "TSHIRT-BLU-M",
  "description": "<p>Soft cotton tee.</p>",
  "price": "19.99",
  "compare_at_price": "24.99",
  "cost": "7.50",
  "status": "draft",
  "tags": ["summer"],
  "category_ids": ["…"],
  "image_ids": ["…"]
}
```

| Field | Required | Default | Limits |
|---|---|---|---|
| `name` | **yes** | — | 1..200 after trimming |
| `sku` | **yes** | — | 1..64, `^[A-Za-z0-9._-]+$` |
| `description` | no | `null` | ≤ 100 KiB **before** sanitization |
| `price` | no | `"0"` | decimal string, ≥ 0, ≤ 2 dp |
| `compare_at_price` | no | `null` | same |
| `cost` | no | `null` | same |
| `status` | no | `"draft"` | enum |
| `tags` | no | `[]` | ≤ 20, each ≤ 50 chars |
| `category_ids` | no | `[]` | ≤ 50, de-duplicated |
| `image_ids` | no | `[]` | ≤ 10, de-duplicated |

`organization_id`, `created_by`, `id`, `created_at`, `updated_at` are **not
accepted**. Sending any unknown key is 400
`[{field:"<name>", issue:"unknown_field"}]` — the decoder rejects the body
outright rather than silently dropping the field.

Every invalid field is reported in **one** response, so a form gets all its
errors in a single round trip.

Errors: 400 validation · 402 plan limit (§8.2) · **409** duplicate SKU (§8.1) ·
**422** `INVALID_CATEGORY` (§8.3).

---

## 5. `PATCH /v1/products/{id}` → 200

Partial update. **Omitted is not the same as `null`.**

- Key absent ⇒ the field is left alone.
- Key present with `null` ⇒ the field is cleared (nullable fields only:
  `description`, `compare_at_price`, `cost`).
- Key present with a value ⇒ the field is set.

A form that does not render a field must **omit** it. Sending the whole object
back with `null`s will wipe data.

`category_ids` and `image_ids`, when present, are **full replacements** of the
set — send the complete selection. `"category_ids": []` unlinks everything and
does *not* delete the product. When absent, links are untouched.

An entirely empty body `{}` is 400 `[{field:"body", issue:"required"}]`.

`updated_at` is bumped by the server on every write that changes something.

Errors: 400 · 404 · 409 duplicate SKU · 422 `INVALID_CATEGORY`.

---

## 6. `description` — sanitization

The server sanitizes on **write** with an allowlist and stores the clean value.
What comes back from the API is what is in the database; there is no second
sanitization pass on read, and none is needed client-side.

**Permitted elements:** `p` `br` `strong` `em` `b` `i` `u` `s` `ul` `ol` `li`
`h2` `h3` `h4` `blockquote` `code` `pre` `a`.

**Permitted attributes:** `href` on `<a>` only. URL schemes are limited to
`http`, `https`, `mailto` and relative paths. Outbound links are rewritten with
`rel="nofollow noreferrer"` and fully-qualified ones get `target="_blank"`.

Everything else is dropped: all `on*` handlers, `style`, `class`, `id`,
`srcdoc`, `data-*`, `<script>`, `<iframe>`, `<img>`, `<svg>`, `<style>`,
`<form>`, `<input>`, `<meta>`, `<base>`, `<link>`, `<object>`, `<embed>`,
`<template>`, `<math>`. Null bytes are stripped before parsing.

A description that sanitizes down to nothing is stored as `null`, not `""`, so
"no description" has exactly one representation.

Consequences for the editor:

- A rich-text editor may emit markup the policy drops. **The value returned by
  the API is authoritative** — re-hydrate the editor from the response rather
  than from local state.
- Sanitization is idempotent, so a save-reload-save cycle does not degrade the
  content.
- The 100 KiB cap applies to the **submitted** bytes. Over it: 400
  `[{field:"description", issue:"too_large"}]`.

---

## 7. Authentication, roles and read-only mode

Middleware chain: `Authenticate → RateLimitUser → CSRF → Tenant →
(ReadOnlyGuard) → RequireRole`.

- No/expired session ⇒ **401** `UNAUTHENTICATED` on every route including the
  reads.
- `viewer` may call the three GET routes. Every mutation ⇒ **403** `FORBIDDEN`.
- Role is resolved **per request** from `memberships`, so a role change takes
  effect on the very next request.
- An organization past its payment grace window is blocked from all five
  mutations by `ReadOnlyGuard` ⇒ 403 with `{"issue": "org_read_only"}`.
- Mutations require the CSRF header; see the foundation contract.

**Every cross-tenant id is 404, everywhere.** GET, PATCH, DELETE, duplicate and
activity all answer 404 `NOT_FOUND` for a product in another organization,
byte-identical to a product that does not exist. Inside `bulk`, the same id
appears in `errors[]` as `NOT_FOUND` with the same message as a genuinely absent
id. Do not build UI that infers existence from a status code.

---

## 8. Error reference

Shared envelope:

```json
{ "error": { "code": "…", "message": "…", "details": … } }
```

`details` is an **array** of `{field, issue}` for `VALIDATION_ERROR`, and an
**object** for `CONFLICT`, `PLAN_LIMIT_REACHED` and `INVALID_CATEGORY`.

| HTTP | `code` | `details` | Raised by |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | `[{field:"name", issue:"required"\|"too_long"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"sku", issue:"required"\|"too_long"\|"unsupported_value"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"description", issue:"too_large"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"price"\|"compare_at_price"\|"cost", issue:"unsupported_value"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"status", issue:"unsupported_value"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"tags"\|"category_ids"\|"image_ids", issue:"too_long"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"body", issue:"required"}]` | PATCH with `{}` |
| 400 | `VALIDATION_ERROR` | `[{field:"<any>", issue:"unknown_field"}]` | POST, PATCH |
| 400 | `VALIDATION_ERROR` | `[{field:"id", issue:"invalid_uuid"}]` | any `{id}` route |
| 400 | `VALIDATION_ERROR` | `[{field:"q"\|"status"\|"price_min"\|"price_max"\|"tags"\|"sort"\|"category_id"\|"page"\|"limit", issue:…}]` | GET list |
| 400 | `VALIDATION_ERROR` | `[{field:"ids", issue:"required"\|"too_long"}]` | POST bulk |
| 400 | `VALIDATION_ERROR` | `[{field:"action", issue:"unsupported_value"}]` | POST bulk |
| 400 | `VALIDATION_ERROR` | `[{field:"params.status"\|"params.category_id", issue:"required"\|"unsupported_value"}]` | POST bulk |
| 401 | `UNAUTHENTICATED` | `null` | any |
| 402 | `PLAN_LIMIT_REACHED` | `{resource:"products", used, limit, plan}` | POST, duplicate |
| 403 | `FORBIDDEN` | `{required_roles:[…]}` or `{issue:"org_read_only"}` | mutations |
| 404 | `NOT_FOUND` | `null` | GET/PATCH/DELETE/duplicate/activity by id |
| 409 | `CONFLICT` | `{issue:"already_exists", field:"sku", existing_product_id}` | POST, PATCH |
| 422 | `INVALID_CATEGORY` | `{field:"category_ids", category_ids:[…]}` | POST, PATCH, bulk assign |
| 429 | `RATE_LIMITED` | `{retry_after}` | any |
| 503 | `UNAVAILABLE` | `null` | a search that exceeds the 5s statement timeout |

### 8.1 409 — duplicate SKU

```json
{ "error": { "code": "CONFLICT",
             "message": "A product with this SKU already exists.",
             "details": { "issue": "already_exists",
                          "field": "sku",
                          "existing_product_id": "…" } } }
```

SKU uniqueness is **case-insensitive** and **per organization**:
`TSHIRT-BLU-M` and `tshirt-blu-m` collide; another tenant may hold the same SKU
freely. Render the error inline on the SKU field and link to
`/products/{existing_product_id}`.

### 8.2 402 — the Free-plan cap

The Free plan allows **50** products; `limit: null` means unlimited.

```json
{ "error": { "code": "PLAN_LIMIT_REACHED",
             "message": "You have reached the limit for your plan.",
             "details": { "resource": "products", "used": 50,
                          "limit": 50, "plan": "free" } } }
```

**Archived products do not count toward the quota**, so archiving frees room.
Duplicate is a create and is capped the same way. `PATCH` is never blocked by a
plan limit — a tenant at their cap can still edit what they have.

### 8.3 422 — `INVALID_CATEGORY`

```json
{ "error": { "code": "INVALID_CATEGORY",
             "message": "One or more categories could not be found.",
             "details": { "field": "category_ids",
                          "category_ids": ["…"] } } }
```

Raised when at least one requested category is not visible in the caller's
organization. `details.category_ids` lists exactly the offending ids so the form
can clear the stale selections.

The wording is **deliberately identical** for "belongs to another organization"
and "does not exist". Do not present them differently — the server does not tell
you which, on purpose.

Nothing is partially linked: the whole request rolls back, including the product
itself on `POST` and the previous links on `PATCH`.

---

## 9. `POST /v1/products/{id}/duplicate` → 201

No request body. Returns the new product.

- `status` is always `"draft"`, whatever the original was.
- `name` becomes `"<original> (copy)"`, truncated to 200 chars.
- `sku` becomes `"<original>-copy"`, then `-copy-2`, `-copy-3`, … on collision.
  If that would exceed 64 chars the **base** is truncated, never the suffix.
- Everything else is copied: description, all three prices, tags, category
  links, and image **references** (new rows pointing at the same stored file —
  not a new upload).
- The copy is independent: later edits to the original do not touch it.
- Counts as a create for the plan limit ⇒ 402 possible.
- Writes its own `created` activity entry.

---

## 10. `POST /v1/products/bulk` → 200

```json
{ "ids": ["…", "…"],
  "action": "set_status",
  "params": { "status": "archived" } }
```

| `action` | `params` | Effect |
|---|---|---|
| `set_status` | `{"status": "draft"\|"active"\|"archived"}` | required |
| `assign_category` | `{"category_id": "…"}` | required; idempotent if already linked |
| `remove_category` | `{"category_id": "…"}` | required; **unlinks only, never deletes the product** |
| `delete` | — | hard delete |

`ids`: **1..500**, de-duplicated after the ceiling is checked.

- 0 ids ⇒ 400 `[{field:"ids", issue:"required"}]`.
- **501 ids ⇒ the entire request is rejected** with 400
  `[{field:"ids", issue:"too_long"}]` **before any work happens**. Not
  truncated, not partially applied. Chunk client-side at 500.
- The ceiling is checked on the raw list, so 501 ids containing duplicates is
  still rejected.

### Response — always 200, even with failures

```json
{ "succeeded": 42,
  "failed": 2,
  "errors": [
    { "id": "…", "code": "NOT_FOUND",        "message": "Product not found." },
    { "id": "…", "code": "INVALID_CATEGORY", "message": "Category not found." }
  ] }
```

- `errors` is never `null`; it is `[]` when nothing failed.
- `succeeded + failed == len(distinct(ids))`.
- Every failure is reported **per item**. Nothing is aggregated into "some
  failed", and one failure never aborts the others.
- Per-item `code` is one of `NOT_FOUND`, `INVALID_CATEGORY`, `CONFLICT`,
  `INTERNAL`.

**Whole-request failures** (an error envelope, not a partial result):
`assign_category` / `remove_category` with a `category_id` that is not visible in
the tenant ⇒ **422 `INVALID_CATEGORY`**, and nothing is linked. The category is
resolved once, so a bad category does not produce 500 identical per-item errors.

Activity entries are written per affected product, attributed to the acting
user, identical to the single-product paths. `set_status` to `archived` records
the `archived` action; the other two record `updated`.

---

## 11. `GET /v1/products/{id}/activity` → 200

Paginated, newest first (`created_at DESC, id DESC`). `page`/`limit` follow the
shared pagination contract. Readable by `viewer`.

```json
{
  "data": [
    { "id": "…",
      "action": "updated",
      "user": { "id": "…", "full_name": "Ada Lovelace" },
      "diff": { "price":  { "old": "17.99", "new": "19.99" },
                "status": { "old": "draft", "new": "active" } },
      "created_at": "2026-08-10T14:30:00Z" }
  ],
  "meta": { "page": 1, "limit": 25, "total": 31, "total_pages": 2 }
}
```

- `action` ∈ `created` · `updated` · `deleted` · `archived`.
- `user` is `null` for a system action.
- `diff` contains **only the fields that actually changed**, encoded exactly as
  the API encodes them (money as decimal strings, status as its enum value).
  `categories` and `tags` appear as comma-joined strings, not arrays.
- `created` entries have an empty `diff`. `deleted` entries record
  `{name, sku}` with `new: null`, so the log stays readable after the row is
  gone.
- A no-op save writes **no** entry.
- `description` diffs record the **sanitized** value.
- A 404 for the product is returned before any log is read, so activity for a
  cross-tenant id is not probeable.

---

## 12. TypeScript

Paste-ready.

```ts
// ---------------------------------------------------------------------------
// Core
// ---------------------------------------------------------------------------

export type ProductStatus = 'draft' | 'active' | 'archived';

/** A decimal string such as "19.99". Never a number — see §1. */
export type Money = string;

export interface CategoryRef {
  id: string;
  name: string;
}

export interface ProductImage {
  id: string;
  url: string;
  thumb_url: string | null;
  alt_text: string | null;
  sort_order: number;
}

export interface Product {
  id: string;
  name: string;
  sku: string;
  description: string | null;
  price: Money;
  compare_at_price: Money | null;
  cost: Money | null;
  status: ProductStatus;
  tags: string[];
  categories: CategoryRef[];
  images: ProductImage[];
  created_at: string;
  updated_at: string;
}

export interface PageMeta {
  page: number;
  limit: number;
  total: number;
  total_pages: number;
}

export interface Paginated<T> {
  data: T[];
  meta: PageMeta;
}

// ---------------------------------------------------------------------------
// GET /v1/products
// ---------------------------------------------------------------------------

export type ProductSort =
  | 'name' | '-name'
  | 'price' | '-price'
  | 'created_at' | '-created_at'
  | 'updated_at' | '-updated_at'
  | 'relevance' | '-relevance';   // requires a non-empty q

export type PageLimit = 25 | 50 | 100;

export interface ProductListParams {
  q?: string;                 // <= 200 chars
  category_id?: string;
  status?: ProductStatus;
  price_min?: Money;
  price_max?: Money;
  tags?: string;              // comma-separated, <= 20 tags
  sort?: ProductSort;         // default '-updated_at', or '-relevance' when q is set
  page?: number;              // >= 1
  limit?: PageLimit;
}

export type ProductList = Paginated<Product>;

// ---------------------------------------------------------------------------
// Writes
// ---------------------------------------------------------------------------

export interface CreateProductInput {
  name: string;                  // required, 1..200
  sku: string;                   // required, 1..64, ^[A-Za-z0-9._-]+$
  description?: string | null;   // <= 100 KiB, sanitized server-side
  price?: Money;                 // default "0"
  compare_at_price?: Money | null;
  cost?: Money | null;
  status?: ProductStatus;        // default 'draft'
  tags?: string[];               // <= 20
  category_ids?: string[];       // <= 50
  image_ids?: string[];          // <= 10
}

/**
 * PATCH semantics: OMIT a key to leave the field alone, send null to clear it.
 * Never spread a whole Product into this — the nulls will wipe data.
 */
export interface UpdateProductInput {
  name?: string;
  sku?: string;
  description?: string | null;
  price?: Money;
  compare_at_price?: Money | null;
  cost?: Money | null;
  status?: ProductStatus;
  tags?: string[];
  category_ids?: string[];       // full replacement of the set
  image_ids?: string[];          // full replacement of the set
}

// ---------------------------------------------------------------------------
// POST /v1/products/bulk
// ---------------------------------------------------------------------------

export type BulkAction =
  | 'set_status' | 'assign_category' | 'remove_category' | 'delete';

export type BulkInput =
  | { ids: string[]; action: 'set_status';      params: { status: ProductStatus } }
  | { ids: string[]; action: 'assign_category'; params: { category_id: string } }
  | { ids: string[]; action: 'remove_category'; params: { category_id: string } }
  | { ids: string[]; action: 'delete' };

export const MAX_BULK_IDS = 500;

export interface BulkItemError {
  id: string;
  code: 'NOT_FOUND' | 'INVALID_CATEGORY' | 'CONFLICT' | 'INTERNAL';
  message: string;
}

export interface BulkResult {
  succeeded: number;
  failed: number;
  errors: BulkItemError[];   // [] when nothing failed, never null
}

// ---------------------------------------------------------------------------
// GET /v1/products/{id}/activity
// ---------------------------------------------------------------------------

export type ActivityAction = 'created' | 'updated' | 'deleted' | 'archived';

export interface FieldChange {
  old: string | null;
  new: string | null;
}

export interface ActivityEntry {
  id: string;
  action: ActivityAction;
  user: { id: string; full_name: string } | null;
  diff: Record<string, FieldChange>;
  created_at: string;
}

export type ProductActivityList = Paginated<ActivityEntry>;

// ---------------------------------------------------------------------------
// Errors
// ---------------------------------------------------------------------------

export type ProductErrorCode =
  | 'VALIDATION_ERROR' | 'UNAUTHENTICATED' | 'PLAN_LIMIT_REACHED'
  | 'FORBIDDEN' | 'NOT_FOUND' | 'CONFLICT' | 'INVALID_CATEGORY'
  | 'RATE_LIMITED' | 'UNAVAILABLE' | 'INTERNAL';

export type ProductFieldIssue =
  | 'required' | 'too_long' | 'too_large' | 'unsupported_value'
  | 'unknown_field' | 'invalid_uuid' | 'already_exists'
  | 'must_be_positive_integer';

export interface FieldIssue {
  field: string;
  issue: ProductFieldIssue;
}

/** 409 on a duplicate SKU. */
export interface SkuConflictDetails {
  issue: 'already_exists';
  field: 'sku';
  existing_product_id: string;
}

/** 422 INVALID_CATEGORY. */
export interface InvalidCategoryDetails {
  field: 'category_ids';
  category_ids: string[];
}

/** 402 PLAN_LIMIT_REACHED. limit === null means unlimited. */
export interface PlanLimitDetails {
  resource: 'products';
  used: number;
  limit: number | null;
  plan: 'free' | 'starter' | 'pro';
}

export interface ApiErrorEnvelope<D = unknown> {
  error: {
    code: ProductErrorCode;
    message: string;
    details?: D;
  };
}

export type ProductApiError =
  | ApiErrorEnvelope<FieldIssue[]>            // VALIDATION_ERROR
  | ApiErrorEnvelope<SkuConflictDetails>      // CONFLICT
  | ApiErrorEnvelope<InvalidCategoryDetails>  // INVALID_CATEGORY
  | ApiErrorEnvelope<PlanLimitDetails>        // PLAN_LIMIT_REACHED
  | ApiErrorEnvelope<undefined>;              // 401, 404, …
```

---

## 13. Notes for migration 0004 (media)

- `products` has `UNIQUE (organization_id, id)` named `products_org_id_key`, in
  exactly that column order. Build `product_images`' defence-in-depth composite
  FK against it.
- This feature reads `product_images` through a `to_regclass` probe and expects
  the columns `id, organization_id, product_id, storage_key, url, thumb_url,
  alt_text, sort_order`, with `product_id` **nullable** (an uploaded-but-not-yet-
  attached image) and `ON DELETE CASCADE` from `products`.
- `POST /products` and `PATCH /products` accept `image_ids` and **attach** them
  by setting `product_id`; `PATCH` detaches anything not in the list by setting
  `product_id = NULL` rather than deleting the row.
- Duplicate copies image **references** — new rows pointing at the same
  `storage_key`. Deleting the original's images must therefore not delete the
  underlying object. That lifecycle rule belongs to the media feature.
- Do not add an image count column to `products`.

---

## 14. Divergences

Flagged for the orchestrator.

1. **`VALIDATION_ERROR` is 400, not the 422 the products design document
   writes.** The foundation contract (§7, the normative status table) and the
   shipped categories contract both specify 400 for schema, enum and
   page/limit failures, and `web.Validation` in the foundation produces 400. A
   per-feature 422 would give the same frontend two different codes for the same
   class of failure. `INVALID_CATEGORY` remains **422**, as designed — it is a
   semantic rejection of a well-formed request, not a schema failure.
2. **`details` for `VALIDATION_ERROR` is an array, not an object.** Same
   resolution as the categories contract §12.2. Read `details[0].field`.
3. **`limit` outside {25, 50, 100} is rejected, not clamped.** The products
   design proposed clamping to the nearest allowed value; the foundation
   contract's pagination rule is a 400, and `web.ParsePage` is shared. A silent
   clamp would also make `meta.limit` disagree with the request.
4. **`total` is computed by an uncorrelated scalar subquery, not
   `count(*) OVER ()`** as the design sketched. The window form counts only the
   rows the query returns, which is wrong the moment the keyset predicate
   narrows the scan — `meta.total` would silently shrink on page 2. No wire
   difference; the number is simply correct on both paths.
5. **`description` is allowlist-sanitized, not "script tags stripped".**
   PRD-T02's wording describes a blacklist, which is bypassable through
   `<img onerror>`, `<svg onload>`, `javascript:` hrefs, `<iframe srcdoc>`,
   `<style>` and mutation XSS. The allowlist subsumes the stated requirement.
   §6 is the authoritative element list.
6. **`tags` are not matched by `q`.** The design's search sketch indexes name,
   SKU and description only. Use `?tags=` for tag filtering; a search box that
   users expect to match tags needs its own UI affordance.
7. **The 5s statement timeout on list/search surfaces as 503 `UNAVAILABLE`**,
   not a 500. Retry is safe.
