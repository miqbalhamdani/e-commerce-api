# CSV Import / Export — Backend Contract

**Status: shipped.** This file is the complete, authoritative description of the
`/v1/imports*` and `/v1/exports*` HTTP surface. Phase 3 builds the 5-step import
wizard and the export flow **from this file alone** and must never read the Go
source.

Base path `/v1`. All routes authenticated (cookie session + CSRF header on
mutations). Every response is JSON. Every error uses the shared envelope.

Related contracts: `auth-tenancy-contract.md` (middleware, roles, envelope),
`products-contract.md` (product shape and filter vocabulary),
`categories-contract.md` (category paths), `media-contract.md` (the presigned
POST mechanics, which the CSV upload reuses byte for byte on the client side),
`dashboard-contract.md` (`InvalidateCounts`, fired after every import).

---

## 1. Route table

| Method | Path | admin | manager | viewer | Read-only org | Success |
|---|---|:--:|:--:|:--:|:--:|---|
| POST | `/imports/uploads` | ✅ | ✅ | **403** | blocked | 201 grant |
| POST | `/imports/preview` | ✅ | ✅ | **403** | blocked | 200 preview |
| POST | `/imports` | ✅ | ✅ | **403** | blocked | **202** job |
| GET | `/imports` | ✅ | ✅ | **403** | allowed | 200 `{data, meta}` |
| GET | `/imports/{id}` | ✅ | ✅ | **403** | allowed | 200 job |
| GET | `/imports/{id}/error-report` | ✅ | ✅ | **403** | allowed | 200 link |
| POST | `/imports/{id}/retry` | ✅ | ✅ | **403** | blocked | **202** new job |
| POST | `/exports` | ✅ | ✅ | **✅** | **allowed** | **202** job |
| GET | `/exports` | ✅ | ✅ | **✅** | allowed | 200 `{data, meta}` |
| GET | `/exports/{id}` | ✅ | ✅ | **✅** | allowed | 200 job |

Two things to internalise before building the UI:

1. **Import is manager+, export is viewer+.** This is the one asymmetry in the
   product. A viewer gets 403 on *every* `/imports` route including the reads,
   so the UI must hide the entire Imports nav item and the "Import CSV" button
   for viewers, while still showing "Export CSV".
2. **A past-due (read-only) organization can still export.** Import mutations
   return `403 FORBIDDEN` with `details: {"issue": "org_read_only"}`; `POST
   /exports` succeeds. Getting your own data out is never blocked.

---

## 2. The pipeline

```
 browser                       API                      object storage
   │                            │                             │
   │ 1  POST /imports/uploads   │                             │
   │───────────────────────────►│  exact key, 10-min policy    │
   │◄───────────────────────────│  pinned at 25 MiB            │
   │    {upload_url, fields,    │                             │
   │     storage_key}           │                             │
   │                            │                             │
   │ 2  POST multipart ───────────────────────────────────────►│
   │◄────────────────────────────────── 204 ──────────────────│
   │                            │                             │
   │ 3  POST /imports/preview   │  streams + validates 100 rows│
   │───────────────────────────►│                             │
   │◄───────────────────────────│                             │
   │                            │                             │
   │ 4  POST /imports  ────────►│  202 {id, status:"queued"}   │
   │                            │                             │
   │ 5  GET /imports/{id} × N   │  poll until terminal          │
   │                            │                             │
   │ 6  GET /imports/{id}/error-report → 15-minute signed URL  │
```

Export is the same skeleton without steps 1–3: `POST /exports` → poll
`GET /exports/{id}` → follow `download_url`.

### Step 2 — posting the file

Identical to media's step 2 and the frontend reuses that code path unchanged:

- append **every** entry of `fields` to the `FormData` first, in any order;
- append the file **last**, under the part name `file`;
- `withCredentials = false`, **no** `Authorization` header, **no** CSRF header;
- success is any 2xx (usually 204). A 4xx means the policy rejected the body —
  most often because it is larger than `max_bytes`, which storage enforces at
  the edge regardless of what was declared at step 1.

---

## 3. Job state machine

```
                       ┌──────────────────── (4) ─────────────────┐
                       │                                          ▼
   (1)        (2)      │       (3)                            ┌────────┐
  ─────► queued ───► processing ───► completed                │ failed │
           │            │       └──► completed_with_errors    └────────┘
           │            │                                          ▲
           └──── (4) ───┴───────────────────────────────────── (4) ┘
```

| # | Transition | When |
|---|---|---|
| 1 | *(create)* → `queued` | `POST /imports` or `POST /exports` returned 202 |
| 2 | `queued` → `processing` | a worker claimed the job |
| 3 | `processing` → `completed` / `completed_with_errors` | finished; `completed_with_errors` iff `error_rows > 0` |
| 4 | any non-terminal → `failed` | unrecoverable error, retries exhausted, or the worker was declared lost |

**`completed`, `completed_with_errors` and `failed` are terminal and
absorbing.** Nothing ever leaves them.

**Retry does not reopen a job.** `POST /imports/{id}/retry` creates a **new** job
row that reuses the same source file, column mapping and options, and links back
through `retry_of`. The UI must treat the returned `id` as a different job and
start polling that one.

Polling rules the UI must follow:

- Poll `GET /imports/{id}` every **2 s** while `status` is `queued` or
  `processing`; back off to 5 s after two minutes; **stop entirely** on any
  terminal status.
- Poll the banner with `GET /imports?status=queued,processing&limit=25` every
  **5 s** while the result is non-empty, and stop when it is empty.
- On a terminal transition, invalidate the products query cache: the catalogue
  has changed.

There is no websocket and no server-sent event stream. Progress lives on the job
row and is exact.

---

## 4. `POST /v1/imports/uploads` → 201

### Request

```jsonc
{ "filename": "products-aug.csv", "content_type": "text/csv", "size_bytes": 4823001 }
```

| Field | Required | Rules |
|---|---|---|
| `filename` | yes | 1..255 chars. **Display only** — it never enters a storage key |
| `content_type` | yes | exactly one of `text/csv`, `application/csv`, `application/vnd.ms-excel`, `application/octet-stream`. Case-sensitive, no `;charset=` parameter |
| `size_bytes` | yes | integer > 0 and ≤ `26214400` |

The wide `content_type` list is deliberate: browsers do not agree on what a
`.csv` file is. Send `file.type || "text/csv"`, and fall back to `text/csv` when
the browser reports an empty string.

### Response

```jsonc
{
  "upload_url": "https://bucket.s3.eu-west-1.amazonaws.com",
  "fields": {
    "key": "orgs/0f9c…/imports/Xq7fAbCdEfGhIjKlMnOpQr.csv",
    "Content-Type": "text/csv",
    "acl": "private",
    "x-amz-server-side-encryption": "AES256",
    "policy": "eyJ…",
    "x-amz-algorithm": "AWS4-HMAC-SHA256",
    "x-amz-credential": "…",
    "x-amz-date": "20260812T090000Z",
    "x-amz-signature": "…"
  },
  "storage_key": "orgs/0f9c…/imports/Xq7fAbCdEfGhIjKlMnOpQr.csv",
  "expires_at": "2026-08-12T09:10:00Z",
  "max_bytes": 26214400,
  "max_rows": 50000
}
```

`fields` is **opaque**: post it verbatim, never inspect or reorder it. The grant
is valid for **10 minutes** and for **exactly one key**.

`storage_key` is what you pass as `file_key` to preview, create and retry.

### Errors

| Status | `code` | When |
|---|---|---|
| 400 | `VALIDATION_ERROR` | missing/blank field, `size_bytes <= 0`, unknown field |
| 400 | `FILE_TOO_LARGE` | `size_bytes > 26214400` |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | `content_type` outside the set |
| 403 | `FORBIDDEN` | viewer, or `{"issue":"org_read_only"}` |
| 429 | `RATE_LIMITED` | more than 10 presigns/min/org |

---

## 5. `POST /v1/imports/preview` → 200

The wizard's Validate step (step 3). Synchronous. 10 requests/min/org. It writes
nothing: no product row and no category, ever.

### Request

```jsonc
{
  "file_key": "orgs/0f9c…/imports/Xq7fAbCdEfGhIjKlMnOpQr.csv",
  "column_mapping": {
    "Product Name": "name", "SKU": "sku", "Price": "price",
    "Category": "category_path", "Tags": "tags", "Status": "status",
    "Notes": null
  },
  "options": { "update_existing_by_sku": true, "create_missing_categories": false }
}
```

`column_mapping` may be **`{}`**, in which case the server maps the file with its
own suggestions and returns them. That is what lets the wizard call preview
immediately after upload, before the user has touched anything.

### Response

```jsonc
{
  "headers": ["Product Name", "SKU", "Price", "Category", "Tags", "Status", "Notes"],
  "suggested_mapping": {
    "Product Name": "name", "SKU": "sku", "Price": "price",
    "Category": "category_path", "Tags": "tags", "Status": "status", "Notes": null
  },
  "delimiter": ",",
  "total_rows": 5000,
  "new_row_count": 4300,
  "existing_row_count": 700,
  "sample": [
    {
      "row_number": 2,
      "status": "ok",
      "values": { "name": "Blue Cotton T-Shirt", "sku": "TSHIRT-BLU-M", "price": "19.99" },
      "errors": []
    },
    {
      "row_number": 3,
      "status": "error",
      "values": { "sku": "TSHIRT-BLU-L" },
      "errors": [
        { "column": "Product Name", "field": "name",  "issue": "required",
          "message": "Name is required." },
        { "column": "Price",        "field": "price", "issue": "negative_value",
          "message": "Value must not be negative." }
      ]
    }
  ],
  "sample_error_rows": 12,
  "plan": {
    "resource": "products", "used": 342, "limit": 1000, "plan": "starter",
    "after_import": 4642, "would_exceed": true
  }
}
```

Facts the wizard depends on:

- `sample` covers the **first 100 data rows only**. `sample_error_rows` counts
  errored rows *within the sample*, not the file.
- `total_rows`, `new_row_count` and `existing_row_count` are computed over the
  **whole file**. `new_row_count + existing_row_count` counts **distinct SKUs**,
  so it can be smaller than `total_rows` when a SKU repeats.
- `plan.limit` is `null` for an unlimited plan. `plan.after_import` is
  `used + new_row_count`. `would_exceed` is the Confirm step's blocker.
- `row_number` is the **1-based spreadsheet row**: the header is row 1, so the
  first data row is **2**. Counted as records, so a quoted embedded newline does
  not shift the numbering.
- Preview never creates a category. With
  `create_missing_categories: true`, a path that does not exist yet comes back as
  `status: "warning"` with `issue: "category_would_be_created"`.
- `values` contains only the fields that were mapped and parsed; do not assume a
  key is present.

### Errors

400 `VALIDATION_ERROR` · 400 `UPLOAD_NOT_FOUND` · 400 `TOO_MANY_ROWS` ·
400 `UNSUPPORTED_MEDIA_TYPE` · 400 `FILE_TOO_LARGE` · 403 `FORBIDDEN` ·
422 `INVALID_MAPPING` · 429 `RATE_LIMITED`.

---

## 6. The `column_mapping` contract

An object keyed by **CSV header text**, valued by a target field or `null`.

| Target | Cell format | Rules |
|---|---|---|
| `name` | text | **must be mapped.** 1..200 chars, trimmed |
| `sku` | text | **must be mapped.** 1..64 chars, `^[A-Za-z0-9._-]+$`, case-insensitive uniqueness |
| `description` | HTML/text | sanitised with the same allowlist the product API uses; ≤ 100 KiB |
| `price` | decimal string | `^(0\|[1-9]\d{0,9})(\.\d{1,2})?$`. **Empty cell ⇒ `"0"`** |
| `compare_at_price` | decimal string | same pattern. **Empty cell ⇒ `null`** |
| `cost` | decimal string | same pattern. **Empty cell ⇒ `null`** |
| `status` | `draft`\|`active`\|`archived` | case-insensitive. Empty ⇒ `draft` |
| `tags` | comma-separated | trimmed, de-duplicated, ≤ 20 tags, ≤ 50 chars each |
| `category_path` | `A > B > C`, multiple separated by `\|` | see §7 |
| `null` / header absent | — | the column is **ignored** |

Two rules with real consequences:

- **A mapped-but-empty `category_path` cell CLEARS the product's categories.** An
  *unmapped* column leaves them alone. The mapped cell is the complete category
  set, which is what makes export → import lossless.
- **Only `name` and `sku` are required to be mapped.** Everything else is
  optional, and an unmapped field is simply not written on an update.

`422 INVALID_MAPPING` is returned when `name` or `sku` is unmapped, a mapped
header is not present in the file, the same target is mapped twice, or a target
is outside the table. Its `details` is an **object**:

```jsonc
{
  "error": {
    "code": "INVALID_MAPPING",
    "message": "The column mapping is not usable for this file.",
    "details": {
      "missing": ["name"],
      "unknown_headers": ["Ghost Column"],
      "duplicate_targets": ["sku"],
      "unknown_targets": ["organization_id"]
    }
  }
}
```

All four arrays are always present (possibly empty) and are sorted, so the
message is stable across retries. Re-check these client-side before submitting;
the server check exists so a hand-crafted request cannot slip through.

---

## 7. Category paths

`"Apparel > Men > T-Shirts"`. Segments split on `>`, trimmed, empties dropped, so
`"A >> B"` and `"A > B"` are the same path. Multiple paths per cell separated by
`|`. Maximum **3 levels**.

**The constraint the UI must explain to users:** category *names* are unique
across the whole organization, not per parent. So `"Apparel > Men"` and
`"Shoes > Men"` cannot both exist. Resolution therefore matches the **leaf name**
across the whole catalogue and uses the path only to verify:

| Situation | `issue` | Row outcome |
|---|---|---|
| leaf found, ancestry matches | — | linked |
| leaf found at a different path | `category_path_mismatch` | row fails; the message names both paths |
| leaf missing, `create_missing_categories: false` | `category_not_found` | row fails |
| leaf missing, `create_missing_categories: true` | — | the whole path is created |
| an intermediate segment exists under a different parent | `category_name_conflict` | row fails |
| more than 3 segments | `category_depth_exceeded` | row fails |
| category quota reached | `category_plan_limit` | **row fails, the job continues** |
| preview only, would be created | `category_would_be_created` | `status: "warning"` |

A category quota is never a reason to abandon the rest of the import.

---

## 8. `POST /v1/imports` → 202

Request body is **identical to preview's**, so the Confirm step submits exactly
what it previewed.

```jsonc
// 202
{
  "id": "8f2b…",
  "status": "queued",
  "total_rows": 5000,
  "new_row_count": 4300,
  "created_at": "2026-08-12T09:00:00Z"
}
```

The upload grant is **single use**: the same `file_key` cannot start a second
job. A replay answers `400 UPLOAD_NOT_FOUND`. (Retry is the supported way to
re-run a file, and it does not need a new upload.)

### Errors

| Status | `code` | `details` | When |
|---|---|---|---|
| 400 | `VALIDATION_ERROR` | array | malformed body |
| 400 | `UPLOAD_NOT_FOUND` | array | unknown, expired, already-used or another tenant's `file_key` |
| 400 | `FILE_TOO_LARGE` | object | the stored object is over 25 MiB |
| 400 | `TOO_MANY_ROWS` | object `{rows, max_rows}` | more than 50 000 records |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | object | the bytes are gzip/zip/PDF/binary/UTF-16 |
| 402 | `PLAN_LIMIT_REACHED` | object `{resource, used, limit, plan}` | `new_row_count` would exceed the quota |
| 403 | `FORBIDDEN` | object | viewer or read-only org |
| 422 | `INVALID_MAPPING` | object | see §6 |
| 429 | `JOB_LIMIT_REACHED` | object `{active, limit, retry_after}` | 5 jobs already running |
| 429 | `RATE_LIMITED` | object | more than 10 creates/min/org |

`429 JOB_LIMIT_REACHED` carries a `Retry-After` header, which the shared mutation
hook turns into a button cooldown automatically.

---

## 9. `GET /v1/imports/{id}` → 200

```jsonc
{
  "id": "8f2b…",
  "status": "processing",
  "source_filename": "products-aug.csv",
  "options": { "update_existing_by_sku": true, "create_missing_categories": false },
  "total_rows": 5000,
  "processed_rows": 3200,
  "success_rows": 3150,
  "created_rows": 2900,
  "updated_rows": 250,
  "error_rows": 50,
  "error_count": 61,
  "progress": 0.64,
  "error_report_url": null,
  "error_preview": [
    { "row_number": 17, "column": "Price", "field": "price", "value": "-2",
      "issue": "negative_value", "message": "Value must not be negative.",
      "sku": "TSHIRT-BLU-L" }
  ],
  "error_code": null,
  "error_message": null,
  "created_by": { "id": "3a1c…", "full_name": "Jane Doe" },
  "created_at": "2026-08-12T09:00:00Z",
  "started_at": "2026-08-12T09:00:02Z",
  "finished_at": null
}
```

| Field | Guarantee |
|---|---|
| `progress` | `processed_rows / total_rows`, 4 dp. `0` when `total_rows` is null. **Exactly `1` only in a terminal state** — never render 100 % while running |
| `error_preview` | the first **10** errors. Always an array, never `null` |
| `error_report_url` | **always `null` here.** Use `GET /imports/{id}/error-report`; the URL is short-lived and re-minted per request |
| `created_rows + updated_rows` | always equals `success_rows` |
| `error_rows` | source rows with ≥ 1 problem — the number to show the user |
| `error_count` | individual (row, field) errors; ≥ `error_rows` |
| `finished_at` | non-null **iff** `status` is terminal |
| `created_by` | `null` only if the user record was removed |

`error_code` is non-null only when `status` is `failed`, and is one of
`worker_lost`, `source_unreadable`, `too_many_errors`, `storage_unavailable`,
`internal`. `error_message` is a single renderable sentence and is always present
alongside it.

A `completed_with_errors` job caused by the product quota carries
`error_code: "plan_limit_reached"` with the quota named in `error_message`.

Cross-tenant or unknown `id` → **404 `NOT_FOUND`**, byte-identical in both cases.
A malformed uuid → **400 `VALIDATION_ERROR`** with
`details: [{"field":"id","issue":"invalid_uuid"}]`.

### `GET /v1/imports`

Same object, paginated newest first.

- `page` — integer ≥ 1, default 1.
- `limit` — **must be 25, 50 or 100**. Anything else is `400 VALIDATION_ERROR`
  with `{"field":"limit","issue":"unsupported_value"}`. It is **not clamped**.
- `status` — optional comma list of job statuses. An unknown value is a 400.

```jsonc
{ "data": [ /* ImportJob */ ], "meta": { "page": 1, "limit": 25, "total": 7, "total_pages": 1 } }
```

List items carry `error_preview: []` and `error_report_url: null` — fetch the
single job for the preview.

---

## 10. `GET /v1/imports/{id}/error-report` → 200

```jsonc
{
  "download_url": "https://s3…X-Amz-Expires=900…",
  "expires_at": "2026-08-12T09:15:00Z",
  "filename": "products-aug-errors.csv",
  "error_rows": 50,
  "error_count": 61
}
```

- **15-minute** TTL, minted fresh on every call. Never cache it; call the
  endpoint again when the user clicks Download.
- Navigate to `download_url` directly (`window.location.href` or a plain
  anchor). It already carries `Content-Disposition: attachment`, so the browser
  downloads rather than renders. **Do not** attach cookies or the CSRF header.
- **404** when the job is not visible **or** has no report — the two are
  deliberately indistinguishable. A job with `error_rows: 0` has no report; hide
  the button rather than calling and handling a 404.
- A job can be `completed_with_errors` with no report if the report upload
  failed. Fall back to `error_preview` and hide the download button; a retry
  re-materialises it.

### Report format

UTF-8 **with BOM**, **CRLF** line endings, header:

```csv
row_number,column,field,value,issue,message,sku
17,Price,price,"-2",negative_value,"Value must not be negative.",TSHIRT-BLU-L
23,Category,category_path,"Apparel > Men > Tops > Tees",category_depth_exceeded,"Category paths may be at most 3 levels deep.",MUG-01
41,SKU,sku,"TSHIRT-BLU-M",duplicate_sku_in_file,"This SKU already appeared on row 12.",TSHIRT-BLU-M
```

- `row_number` is the spreadsheet row (header = 1, first data row = 2).
- `column` and `field` and `sku` may be empty for whole-row problems.
- `value` is truncated to 200 characters with a trailing `…`.
- Every cell is formula-escaped (see §14).

---

## 11. `POST /v1/imports/{id}/retry` → 202

No request body. Creates a **new** job reusing the source file, mapping and
options, with `retry_of` pointing at `{id}`. Runs the full create path, so it can
return 402 and 429 exactly like `POST /imports`.

```jsonc
// 202 — note this is a DIFFERENT id
{ "id": "c41e…", "status": "queued", "total_rows": 5000, "new_row_count": 700,
  "created_at": "2026-08-12T09:40:00Z" }
```

| Status | `code` | When |
|---|---|---|
| 400 | `UPLOAD_NOT_FOUND` | the source file aged out of its 7-day lifecycle → send the user back to step 1 |
| 402 | `PLAN_LIMIT_REACHED` | quota |
| 404 | `NOT_FOUND` | unknown or cross-tenant id |
| 409 | `CONFLICT` | the job is not retryable |
| 429 | `JOB_LIMIT_REACHED` | 5 jobs already running |

Only `failed` and `completed_with_errors` jobs are retryable. Otherwise:

```jsonc
{ "error": { "code": "CONFLICT", "message": "This import cannot be retried.",
             "details": { "issue": "not_retryable", "status": "completed" } } }
```

---

## 12. `POST /v1/exports` → 202

```jsonc
// Request — the SAME filter vocabulary as GET /v1/products
{ "filters": { "q": "tee", "status": "active", "category_id": "…",
               "tags": "summer,sale", "price_min": "10", "price_max": "50",
               "sort": "-updated_at" } }
```

- Every value is a **string**. `filters` may be `{}` (export everything).
- Filters are parsed by the identical parser `GET /v1/products` uses, so an
  invalid `sort` or an out-of-pattern `price_min` produces the identical
  `400 VALIDATION_ERROR`.
- **`page` and `limit` are rejected** as unknown fields. An export is the whole
  filtered set by definition.
- Accepted `sort` keys: `name`, `price`, `created_at`, `updated_at`,
  `relevance` (requires `q`), each optionally prefixed `-`.

```jsonc
// 202
{ "id": "5b7d…", "status": "queued", "created_at": "2026-08-12T10:00:00Z" }
```

Errors: 400 `VALIDATION_ERROR` · 429 `JOB_LIMIT_REACHED` (shared with imports) ·
429 `RATE_LIMITED` (10/min/org). **No 402 and no read-only 403.**

## 13. `GET /v1/exports/{id}` → 200 and `GET /v1/exports`

```jsonc
{
  "id": "5b7d…",
  "status": "completed",
  "filters": { "status": "active", "price_max": "50" },
  "row_count": 342,
  "file_bytes": 61044,
  "download_url": "https://s3…X-Amz-Expires=3600…",
  "expires_at": "2026-08-12T11:00:00Z",
  "filename": "products-20260812-100000.csv",
  "error_code": null,
  "error_message": null,
  "created_by": { "id": "3a1c…", "full_name": "Jane Doe" },
  "created_at": "2026-08-12T10:00:00Z",
  "finished_at": "2026-08-12T10:00:04Z"
}
```

- `download_url`, `expires_at` and `filename` are **non-null only when
  `status === "completed"`**.
- The URL is minted per request with a **1-hour** TTL. `expires_at` is one hour
  from *this response*, not from job completion. Never cache it.
- `filters` echoes the **normalized** form: absent filters are omitted, not
  returned as empty strings.
- An export matching zero products is `completed` with `row_count: 0` and a
  header-only file. That is a success, not an error.
- `GET /v1/exports` is the same object paginated, same `page`/`limit`/`status`
  rules as `GET /v1/imports`.
- Cross-tenant or unknown id → 404.

### Export column set

```csv
sku,name,description,price,compare_at_price,cost,status,tags,category_paths,image_urls,created_at,updated_at
```

- UTF-8 **with BOM**, **CRLF**.
- `tags` — comma-separated inside one field.
- `category_paths` — full paths, `|`-separated: `Apparel > Men > T-Shirts|Sale`.
- `image_urls`, `created_at`, `updated_at` — **read-only**. Re-importing the file
  ignores them. Map them to `null` in a round-trip import.

**Round-trip guarantee.** Exporting an organization and re-importing that exact
file into the same organization with `update_existing_by_sku: true` and the
identity mapping leaves every product byte-identical in `name`, `sku`,
`description`, all three prices, `status`, `tags` and category links. Images,
`created_at`, `created_by` and activity history are untouched.

---

## 14. Formula-injection escaping (both files)

A cell whose first character is `=`, `+`, `-`, `@`, tab or CR is a formula to
Excel, Sheets and LibreOffice. Both the export and the error report therefore
prefix such a value with a single `'`, and a value that already begins with `'`
followed by one of those characters (or another `'`) gets a second `'`.

The importer applies the **exact inverse** to every cell before validation, so a
product named `-Sale item` round-trips unchanged.

**Consequence for the frontend:** if you ever parse the exported CSV in the
browser (for a client-side preview), strip one leading `'` when the next
character is one of `= + - @ \t \r '`. Otherwise the preview will show
`'-Sale item` while the server sees `-Sale item`.

---

## 15. Error codes

| Status | `code` | `details` shape |
|---|---|---|
| 400 | `VALIDATION_ERROR` | **array** `[{field, issue}]` |
| 400 | `FILE_TOO_LARGE` | object `{size_bytes, max_bytes}` |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | object `{declared, accepted}` |
| 400 | `UPLOAD_NOT_FOUND` | array `[{field:"file_key", issue:"invalid_or_expired"}]` |
| 400 | `TOO_MANY_ROWS` | object `{rows, max_rows}` |
| 401 | `UNAUTHENTICATED` | — |
| 402 | `PLAN_LIMIT_REACHED` | object `{resource, used, limit, plan}` |
| 403 | `FORBIDDEN` | object `{required_roles}` or `{issue:"org_read_only"}` |
| 404 | `NOT_FOUND` | — |
| 409 | `CONFLICT` | object `{issue:"not_retryable", status}` |
| 422 | `INVALID_MAPPING` | object `{missing, unknown_headers, duplicate_targets, unknown_targets}` |
| 429 | `JOB_LIMIT_REACHED` | object `{active, limit, retry_after}` + `Retry-After` |
| 429 | `RATE_LIMITED` | object `{retry_after}` + `Retry-After` |
| 500 | `INTERNAL` | object `{request_id}` |

**`VALIDATION_ERROR` is 400, not 422, and its `details` is an ARRAY.** The two
422s and the business 409/429 carry **object** details. Branch on `code`, never
on the shape of `details`.

### Row-level `issue` vocabulary

Closed set, safe to switch on for translated messages:

`required` · `too_long` · `too_large` · `unsupported_value` · `invalid_number` ·
`negative_value` · `sku_pattern` · `duplicate_sku_in_file` ·
`duplicate_sku_existing` · `category_not_found` · `category_depth_exceeded` ·
`category_name_conflict` · `category_path_mismatch` · `category_plan_limit` ·
`category_would_be_created` *(preview only, a warning)* · `plan_limit_reached` ·
`field_too_large` · `record_too_large` · `wrong_field_count` ·
`too_many_field_errors` · `internal`

### Job-level `error_code` vocabulary

`worker_lost` · `source_unreadable` · `too_many_errors` ·
`storage_unavailable` · `internal` · `plan_limit_reached`

---

## 16. Limits, at a glance

| Limit | Value | Enforced |
|---|---|---|
| File size | 25 MiB (`26214400`) | in the upload policy, at the storage edge |
| Rows | 50 000 records | at create → `TOO_MANY_ROWS` |
| Columns | 200 | at create → `INVALID_MAPPING` |
| One cell | 64 KiB | row error `field_too_large` |
| One row | 256 KiB | row error `record_too_large` |
| Errors per row | 10, then `too_many_field_errors` | in the report |
| Errors per job | 100 000, then job `failed`/`too_many_errors` | worker |
| Concurrent jobs | **5 per org, imports and exports share the budget** | → `JOB_LIMIT_REACHED` |
| Presign / preview / create / export | 10 per minute per org each | → `RATE_LIMITED` |
| Upload grant | 10 minutes, single key, single use | policy + server |
| Uploaded file retention | 7 days | storage lifecycle |
| Export retention | 7 days | storage lifecycle |
| Error-report URL | 15 minutes | per request |
| Export URL | 1 hour | per request |

---

## 17. TypeScript types — paste-ready

```ts
import type { Paginated } from "@/types/api";

export const MAX_CSV_BYTES = 26_214_400; // 25 MiB
export const MAX_CSV_ROWS = 50_000;
export const MAX_CSV_COLUMNS = 200;
export const MAX_CONCURRENT_JOBS = 5;

export const CSV_CONTENT_TYPES = [
  "text/csv",
  "application/csv",
  "application/vnd.ms-excel",
  "application/octet-stream",
] as const;

export const IMPORT_TARGET_FIELDS = [
  "name",
  "sku",
  "description",
  "price",
  "compare_at_price",
  "cost",
  "status",
  "tags",
  "category_path",
] as const;
export type ImportTargetField = (typeof IMPORT_TARGET_FIELDS)[number];

/** Only these two must be mapped before the server will accept a job. */
export const REQUIRED_TARGET_FIELDS = ["name", "sku"] as const;

/** Keys are CSV header strings. `null` means the column is ignored. */
export type ColumnMapping = Record<string, ImportTargetField | null>;

export interface ImportOptions {
  update_existing_by_sku: boolean;
  create_missing_categories: boolean;
}

export type JobStatus =
  | "queued"
  | "processing"
  | "completed"
  | "completed_with_errors"
  | "failed";

export const TERMINAL_JOB_STATUSES: readonly JobStatus[] = [
  "completed",
  "completed_with_errors",
  "failed",
];

export type RowIssue =
  | "required"
  | "too_long"
  | "too_large"
  | "unsupported_value"
  | "invalid_number"
  | "negative_value"
  | "sku_pattern"
  | "duplicate_sku_in_file"
  | "duplicate_sku_existing"
  | "category_not_found"
  | "category_depth_exceeded"
  | "category_name_conflict"
  | "category_path_mismatch"
  | "category_plan_limit"
  | "category_would_be_created"
  | "plan_limit_reached"
  | "field_too_large"
  | "record_too_large"
  | "wrong_field_count"
  | "too_many_field_errors"
  | "internal";

export type JobErrorCode =
  | "worker_lost"
  | "source_unreadable"
  | "too_many_errors"
  | "storage_unavailable"
  | "plan_limit_reached"
  | "internal";

export interface RowError {
  column: string | null;
  field: ImportTargetField | null;
  issue: RowIssue;
  message: string;
}

export interface ImportRowError extends RowError {
  /** 1-based SPREADSHEET row. The header is 1, so the first data row is 2. */
  row_number: number;
  value: string | null;
  sku: string | null;
}

// --- POST /v1/imports/uploads ----------------------------------------------
export interface CsvPresignRequest {
  filename: string;
  content_type: (typeof CSV_CONTENT_TYPES)[number];
  size_bytes: number;
}
export interface CsvPresignResponse {
  upload_url: string;
  /** Opaque and signed. Append ALL of these BEFORE the file part. */
  fields: Record<string, string>;
  storage_key: string;
  expires_at: string;
  max_bytes: number;
  max_rows: number;
}

// --- POST /v1/imports/preview ----------------------------------------------
export interface ImportPreviewRequest {
  file_key: string;
  /** `{}` asks the server to use its own suggestions. */
  column_mapping: ColumnMapping;
  options: ImportOptions;
}
export interface PreviewRow {
  row_number: number;
  status: "ok" | "warning" | "error";
  values: Partial<Record<ImportTargetField, string>>;
  errors: RowError[];
}
export interface PlanProjection {
  resource: "products";
  used: number;
  limit: number | null; // null = unlimited
  plan: "free" | "starter" | "pro";
  after_import: number;
  would_exceed: boolean;
}
export interface ImportPreviewResponse {
  headers: string[];
  suggested_mapping: ColumnMapping;
  delimiter: string;
  total_rows: number;
  new_row_count: number;
  existing_row_count: number;
  sample: PreviewRow[]; // first 100 data rows
  sample_error_rows: number;
  plan: PlanProjection;
}

// --- POST /v1/imports, GET /v1/imports[/{id}] ------------------------------
export type CreateImportRequest = ImportPreviewRequest;

export interface CreateImportResponse {
  id: string;
  status: "queued";
  total_rows: number;
  new_row_count: number;
  created_at: string;
}

export interface Actor {
  id: string;
  full_name: string;
}

export interface ImportJob {
  id: string;
  status: JobStatus;
  source_filename: string | null;
  options: ImportOptions;
  total_rows: number | null;
  processed_rows: number;
  success_rows: number;
  created_rows: number;
  updated_rows: number;
  error_rows: number;
  error_count: number;
  /** 0..1, 4 dp. Exactly 1 only in a terminal state. */
  progress: number;
  /** Always null. Use GET /imports/{id}/error-report. */
  error_report_url: string | null;
  /** First 10 errors. Never null; `[]` on the list endpoint. */
  error_preview: ImportRowError[];
  error_code: JobErrorCode | null;
  error_message: string | null;
  created_by: Actor | null;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}
export type ImportJobList = Paginated<ImportJob>;

export interface ErrorReportLink {
  download_url: string;
  expires_at: string; // ~15 minutes out
  filename: string;
  error_rows: number;
  error_count: number;
}

// --- Exports ----------------------------------------------------------------
/** Exactly the GET /v1/products filter vocabulary. page/limit are REJECTED. */
export interface ExportFilters {
  q?: string;
  category_id?: string;
  status?: "draft" | "active" | "archived";
  price_min?: string;
  price_max?: string;
  tags?: string; // comma-separated
  sort?: string; // name|price|created_at|updated_at|relevance, optional leading "-"
}
export interface CreateExportRequest {
  filters: ExportFilters;
}
export interface CreateExportResponse {
  id: string;
  status: "queued";
  created_at: string;
}

export interface ExportJob {
  id: string;
  status: JobStatus;
  filters: ExportFilters;
  row_count: number | null;
  file_bytes: number | null;
  /** Non-null ONLY when status === "completed". Re-minted per request. */
  download_url: string | null;
  expires_at: string | null; // ~1 hour from THIS response
  filename: string | null;
  error_code: JobErrorCode | null;
  error_message: string | null;
  created_by: Actor | null;
  created_at: string;
  finished_at: string | null;
}
export type ExportJobList = Paginated<ExportJob>;

/** The export column order, for a client-side preview of a downloaded file. */
export const EXPORT_COLUMNS = [
  "sku",
  "name",
  "description",
  "price",
  "compare_at_price",
  "cost",
  "status",
  "tags",
  "category_paths",
  "image_urls",
  "created_at",
  "updated_at",
] as const;

// --- Errors -----------------------------------------------------------------
export type ImportExportErrorCode =
  | "VALIDATION_ERROR" // 400, details is an ARRAY
  | "FILE_TOO_LARGE" // 400
  | "UNSUPPORTED_MEDIA_TYPE" // 400
  | "UPLOAD_NOT_FOUND" // 400
  | "TOO_MANY_ROWS" // 400
  | "UNAUTHENTICATED" // 401
  | "PLAN_LIMIT_REACHED" // 402
  | "FORBIDDEN" // 403
  | "NOT_FOUND" // 404
  | "CONFLICT" // 409
  | "INVALID_MAPPING" // 422
  | "JOB_LIMIT_REACHED" // 429 (+ Retry-After)
  | "RATE_LIMITED" // 429 (+ Retry-After)
  | "INTERNAL"; // 500

export interface InvalidMappingDetails {
  missing: ImportTargetField[];
  unknown_headers: string[];
  duplicate_targets: ImportTargetField[];
  unknown_targets: string[];
}
export interface JobLimitDetails {
  active: number;
  limit: number;
  retry_after: number;
}
export interface SizeLimitDetails {
  rows?: number;
  max_rows?: number;
  size_bytes?: number;
  max_bytes?: number;
}
export interface UnsupportedTypeDetails {
  declared: string;
  accepted: string[];
}
export interface NotRetryableDetails {
  issue: "not_retryable";
  status: JobStatus;
}
```

---

## 18. Wizard checklist

The six steps and what each one calls:

| Step | Calls | Blocks on |
|---|---|---|
| 1 Upload | `POST /imports/uploads` → multipart POST to storage | file > 25 MiB client-side; the policy is the real gate |
| 2 Mapping | nothing | `name` and `sku` unmapped, or a target mapped twice |
| 3 Validate | `POST /imports/preview` | nothing; shows errors and warnings |
| 4 Confirm | nothing | `plan.would_exceed === true` → show the upgrade link |
| 5 Progress | `POST /imports`, then poll `GET /imports/{id}` | — |
| 6 Result | `GET /imports/{id}/error-report`, `POST /imports/{id}/retry` | — |

Notes that save a round trip:

- Upload the file during step 1, not on Confirm. By the time the user reaches
  step 4 the bytes are already stored, so Start is one fast `POST /imports`.
- Changing the file abandons the old `storage_key`; there is nothing to clean
  up, the lifecycle rule handles it.
- Once the job id exists, leaving the wizard is safe: the job is server-side and
  the banner takes over. Only attach a `beforeunload` guard during the upload
  itself.
- A 402 at step 5 means someone else filled the quota after the preview. Stay on
  Confirm and open the shared upgrade modal.
