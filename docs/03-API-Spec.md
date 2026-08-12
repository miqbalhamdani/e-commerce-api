# API Specification (Internal REST API)
## SaaS Product & Category Management

**Version:** 1.0
**Date:** August 11, 2026
**Base URL:** `https://api.example.com/v1`
**Related:** PRD v2.0, TDD v1.0

> **Note:** Per PRD non-goals, there is no public API. This spec defines the **internal** API consumed exclusively by the back-office frontend.

---

## 1. Conventions

- **Format:** JSON request/response, UTF-8.
- **Auth:** httpOnly cookie session (JWT access + refresh). All endpoints require auth unless marked Public.
- **Tenancy:** Active organization resolved from the JWT; all resources implicitly scoped to it.
- **IDs:** UUID strings.
- **Timestamps:** ISO 8601 UTC.
- **Money:** decimal strings, e.g. `"19.99"` (single currency, USD).
- **Pagination:** `?page=1&limit=25` (limit ∈ {25, 50, 100}); responses include `meta`.
- **CSRF:** state-changing requests require `X-CSRF-Token` header.

### 1.1 Standard Error Envelope

```json
{
  "error": {
    "code": "VALIDATION_ERROR",
    "message": "SKU must be unique within your organization.",
    "details": [{ "field": "sku", "issue": "already_exists" }]
  }
}
```

| HTTP | Code | Meaning |
|---|---|---|
| 400 | VALIDATION_ERROR | Invalid input |
| 401 | UNAUTHENTICATED | Missing/expired session |
| 402 | PLAN_LIMIT_REACHED | Plan quota exceeded (includes `details.limit`, `details.plan`) |
| 403 | FORBIDDEN | Role lacks permission |
| 404 | NOT_FOUND | Resource not in tenant scope |
| 409 | CONFLICT | Uniqueness violation / category has products |
| 429 | RATE_LIMITED | Too many requests |
| 500 | INTERNAL | Unexpected error |

### 1.2 Pagination Meta

```json
{ "meta": { "page": 1, "limit": 25, "total": 342, "total_pages": 14 } }
```

---

## 2. Auth

| Method | Path | Role | Description |
|---|---|---|---|
| POST | /auth/signup | Public | Create user + organization |
| POST | /auth/login | Public | Email/password login |
| GET | /auth/google | Public | Redirect to Google OAuth |
| GET | /auth/google/callback | Public | OAuth callback |
| POST | /auth/logout | Any | Revoke session |
| POST | /auth/refresh | Any | Rotate tokens |
| POST | /auth/verify-email | Public | Verify with token |
| POST | /auth/forgot-password | Public | Send reset email |
| POST | /auth/reset-password | Public | Reset with token |
| GET | /auth/me | Any | Current user + membership + org |

**POST /auth/signup**
```json
// Request
{
  "full_name": "Jane Doe",
  "email": "jane@acme.com",
  "password": "••••••••",
  "organization_name": "Acme Inc"
}
// 201 Response
{
  "user": { "id": "…", "email": "jane@acme.com", "full_name": "Jane Doe" },
  "organization": { "id": "…", "name": "Acme Inc", "slug": "acme-inc" },
  "email_verification": "sent"
}
```

**GET /auth/me — 200**
```json
{
  "user": { "id": "…", "email": "jane@acme.com", "full_name": "Jane Doe" },
  "organization": { "id": "…", "name": "Acme Inc", "logo_url": null },
  "role": "admin",
  "subscription": { "plan": "starter", "status": "active" }
}
```

---

## 3. Categories

| Method | Path | Role | Description |
|---|---|---|---|
| GET | /categories | viewer+ | List (tree or flat) |
| GET | /categories/:id | viewer+ | Detail |
| POST | /categories | manager+ | Create |
| PATCH | /categories/:id | manager+ | Update |
| DELETE | /categories/:id | manager+ | Delete (with reassign flow) |
| PUT | /categories/reorder | manager+ | Bulk reorder |

**GET /categories?view=tree&status=active — 200**
```json
{
  "data": [
    {
      "id": "cat_1", "name": "Apparel", "slug": "apparel",
      "depth": 0, "sort_order": 0, "status": "active",
      "product_count": 128, "image_url": null,
      "children": [
        {
          "id": "cat_2", "name": "Men", "depth": 1, "product_count": 61,
          "children": [
            { "id": "cat_3", "name": "T-Shirts", "depth": 2, "product_count": 24, "children": [] }
          ]
        }
      ]
    }
  ]
}
```
Query params: `view=tree|flat` (default tree), `status`, `search`.

**POST /categories**
```json
// Request
{ "name": "T-Shirts", "description": "All tees", "parent_id": "cat_2", "image_url": null }
// 201 → full category object
// 400 if resulting depth > 2 → VALIDATION_ERROR (details.field="parent_id", issue="max_depth_exceeded")
// 402 PLAN_LIMIT_REACHED (Free plan, >10 categories)
```

**DELETE /categories/:id**
- If empty: `204`.
- If has products and no strategy given: `409 CONFLICT`
```json
{ "error": { "code": "CONFLICT", "message": "Category has 24 products.",
  "details": { "product_count": 24, "options": ["reassign_to", "detach"] } } }
```
- Resolve: `DELETE /categories/:id?reassign_to=<categoryId>` or `?detach=true` → `204`.
- If has child categories: `409` (details.issue="has_children").

**PUT /categories/reorder**
```json
// Request — ordered siblings under one parent
{ "parent_id": "cat_1", "ordered_ids": ["cat_5", "cat_2", "cat_9"] }
// 200 { "updated": 3 }
```

---

## 4. Products

| Method | Path | Role | Description |
|---|---|---|---|
| GET | /products | viewer+ | List/search/filter |
| GET | /products/:id | viewer+ | Detail |
| POST | /products | manager+ | Create |
| PATCH | /products/:id | manager+ | Update |
| DELETE | /products/:id | manager+ | Delete |
| POST | /products/:id/duplicate | manager+ | Duplicate |
| POST | /products/bulk | manager+ | Bulk actions |
| GET | /products/:id/activity | viewer+ | Activity log |

**GET /products — query params**

| Param | Example | Notes |
|---|---|---|
| q | `q=blue tee` | Full-text on name/SKU/description |
| category_id | `category_id=cat_3` | |
| status | `status=active` | draft/active/archived |
| price_min / price_max | `price_min=10&price_max=50` | |
| tags | `tags=summer,sale` | any-match |
| sort | `sort=-updated_at` | name, price, created_at, updated_at (`-` = desc) |
| page / limit | `page=2&limit=50` | |

**200 Response**
```json
{
  "data": [
    {
      "id": "prod_1",
      "name": "Blue Cotton T-Shirt",
      "sku": "TSHIRT-BLU-M",
      "description": "<p>Soft cotton tee…</p>",
      "price": "19.99",
      "compare_at_price": "24.99",
      "cost": "7.50",
      "status": "active",
      "tags": ["summer", "cotton"],
      "categories": [{ "id": "cat_3", "name": "T-Shirts" }],
      "images": [
        { "id": "img_1", "url": "https://cdn…/orig.webp",
          "thumb_url": "https://cdn…/200.webp", "alt_text": null, "sort_order": 0 }
      ],
      "created_at": "2026-08-01T10:00:00Z",
      "updated_at": "2026-08-10T14:30:00Z"
    }
  ],
  "meta": { "page": 1, "limit": 25, "total": 342, "total_pages": 14 }
}
```

**POST /products**
```json
// Request
{
  "name": "Blue Cotton T-Shirt",
  "sku": "TSHIRT-BLU-M",
  "description": "<p>Soft cotton tee…</p>",
  "price": "19.99",
  "compare_at_price": "24.99",
  "cost": "7.50",
  "status": "draft",
  "tags": ["summer", "cotton"],
  "category_ids": ["cat_3"],
  "image_ids": ["img_1"]
}
// 201 → full product object
// 409 CONFLICT (sku already_exists)
// 402 PLAN_LIMIT_REACHED
```

**POST /products/:id/duplicate — 201**
Copies all fields; new product gets `status: "draft"`, `sku: "<orig>-copy"` (deduplicated), images referenced.

**POST /products/bulk**
```json
// Request
{
  "ids": ["prod_1", "prod_2", "prod_3"],
  "action": "set_status",            // set_status | assign_category | remove_category | delete
  "params": { "status": "archived" } // or { "category_id": "cat_3" }
}
// 200
{ "succeeded": 3, "failed": 0, "errors": [] }
```
Max 500 ids per request.

**GET /products/:id/activity — 200**
```json
{
  "data": [
    {
      "id": "act_1", "action": "updated",
      "user": { "id": "…", "full_name": "Jane Doe" },
      "diff": { "price": { "old": "17.99", "new": "19.99" } },
      "created_at": "2026-08-10T14:30:00Z"
    }
  ],
  "meta": { "page": 1, "limit": 25, "total": 6, "total_pages": 1 }
}
```

---

## 5. Media (Images)

| Method | Path | Role | Description |
|---|---|---|---|
| POST | /media/uploads | manager+ | Get presigned S3 upload |
| POST | /media/images | manager+ | Register uploaded image |
| DELETE | /media/images/:id | manager+ | Delete image |
| PUT | /products/:id/images/reorder | manager+ | Reorder product images |

**POST /media/uploads**
```json
// Request
{ "filename": "tee-front.jpg", "content_type": "image/jpeg", "size_bytes": 812345 }
// 201
{ "upload_url": "https://s3…", "fields": { "...": "..." }, "storage_key": "org_1/img/abc.jpg" }
// 400 if > 5MB or unsupported type
```

**POST /media/images**
```json
// Request (after S3 upload completes)
{ "storage_key": "org_1/img/abc.jpg", "product_id": "prod_1", "alt_text": "Front view" }
// 201 → image object (thumbnails generated async; thumb_url may be null briefly)
// 409 if product already has 10 images
```

---

## 6. Imports & Exports (CSV)

| Method | Path | Role | Description |
|---|---|---|---|
| POST | /imports | manager+ | Start import job |
| GET | /imports | manager+ | List jobs |
| GET | /imports/:id | manager+ | Job status/progress |
| GET | /imports/:id/error-report | manager+ | Signed URL for error CSV |
| POST | /exports | viewer+ | Start export job |
| GET | /exports/:id | viewer+ | Job status + download URL |

**POST /imports**
```json
// Request
{
  "file_key": "org_1/imports/products-aug.csv",
  "column_mapping": {
    "Product Name": "name",
    "SKU": "sku",
    "Price": "price",
    "Category": "category_path",   // "Apparel > Men > T-Shirts"
    "Tags": "tags",
    "Status": "status"
  },
  "options": { "update_existing_by_sku": true, "create_missing_categories": false }
}
// 202
{ "id": "imp_1", "status": "queued" }
```

**GET /imports/:id — 200**
```json
{
  "id": "imp_1",
  "status": "processing",
  "total_rows": 5000,
  "processed_rows": 3200,
  "success_rows": 3150,
  "error_rows": 50,
  "progress": 0.64,
  "error_report_url": null,
  "created_at": "2026-08-11T09:00:00Z"
}
```
Terminal statuses: `completed`, `completed_with_errors` (error_report_url populated), `failed`.

**POST /exports**
```json
// Request — reuses product list filters
{ "filters": { "status": "active", "category_id": "cat_3" } }
// 202 { "id": "exp_1", "status": "queued" }
```

**GET /exports/:id — 200 (done)**
```json
{ "id": "exp_1", "status": "completed",
  "download_url": "https://s3…signed…", "expires_at": "2026-08-11T11:00:00Z" }
```

---

## 7. Organization, Team & Invitations

| Method | Path | Role | Description |
|---|---|---|---|
| GET | /organization | viewer+ | Org profile |
| PATCH | /organization | admin | Update name/logo |
| GET | /members | admin | List members |
| PATCH | /members/:id | admin | Change role |
| DELETE | /members/:id | admin | Remove member |
| POST | /invitations | admin | Invite by email + role |
| GET | /invitations | admin | List pending invites |
| DELETE | /invitations/:id | admin | Revoke |
| POST | /invitations/accept | Public | Accept with token |

**POST /invitations**
```json
// Request
{ "email": "sam@acme.com", "role": "manager" }
// 201 { "id": "inv_1", "status": "pending", "expires_at": "2026-08-18T09:00:00Z" }
// 402 PLAN_LIMIT_REACHED (user quota)
```

---

## 8. Billing

| Method | Path | Role | Description |
|---|---|---|---|
| GET | /billing | admin | Current plan, status, usage |
| POST | /billing/checkout | admin | Stripe Checkout session for plan change |
| POST | /billing/portal | admin | Stripe Customer Portal session |
| POST | /billing/webhooks/stripe | Public* | Stripe webhook (signature-verified) |

**GET /billing — 200**
```json
{
  "plan": "starter",
  "status": "active",
  "current_period_end": "2026-09-01T00:00:00Z",
  "usage": {
    "products": { "used": 342, "limit": 1000 },
    "categories": { "used": 18, "limit": null },
    "users": { "used": 2, "limit": 3 }
  }
}
```

**POST /billing/checkout**
```json
// Request
{ "plan": "pro" }
// 201 { "checkout_url": "https://checkout.stripe.com/…" }
```

---

## 9. Dashboard

| Method | Path | Role | Description |
|---|---|---|---|
| GET | /dashboard/stats | viewer+ | Catalog stats + recent activity |

**200**
```json
{
  "totals": { "products": 342, "categories": 18 },
  "products_by_status": { "draft": 20, "active": 300, "archived": 22 },
  "recent_activity": [
    { "id": "act_9", "entity_type": "product", "entity_id": "prod_1",
      "entity_name": "Blue Cotton T-Shirt", "action": "updated",
      "user": { "full_name": "Jane Doe" }, "created_at": "2026-08-11T08:45:00Z" }
  ]
}
```

---

## 10. Rate Limits

| Scope | Limit |
|---|---|
| Auth endpoints (login, signup, reset) | 10 req/min/IP |
| General API | 100 req/min/user |
| Import/export job creation | 5 concurrent jobs/org |

`429` responses include `Retry-After` header.
