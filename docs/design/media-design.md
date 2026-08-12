# Media Feature — Design

Product image uploads, thumbnails, reordering. Multi-tenant, RLS-isolated.

Scope: `e-commerce-api/media/` (Go) + `e-commerce-web/` image uploader inside the Product form.
Sources: docs/01 §4.5 & §1.2, docs/02 §3.6 & §4 & §6, docs/03 §5, docs/04 §5.2, docs/05 §4.6/§7/§9.

Design only — no implementation code here. Snippets are contracts (SQL DDL, JSON shapes, type
signatures), not the implementation.

---

## 0. Dependencies & assumptions

**Assumed to exist (auth-tenancy foundation — do not build):**

| Thing | Contract used here |
|---|---|
| `db.WithTenantTx(ctx, pool, fn)` | opens tx, `SET LOCAL app.current_org`, commits |
| `web.Decode` / `web.JSON` / `web.Error` / `web.ErrorFrom` | error envelope per docs/03 §1.1 |
| middleware `auth → tenant → role`, `web.RequireRole("admin","manager")` | all media routes are manager+ |
| request ctx carries `user_id`, `org_id`, `role` | store reads org via `current_setting('app.current_org')` |
| `cmd/worker/main.go` + asynq client/server already wired | media registers task handlers into the existing mux |
| Frontend: API client (CSRF + 401 refresh), toasts, app shell, shadcn initialized | uploader composes into these |

**Hard dependencies on other features:**

1. **Migration `0003_products.sql` (products feature)** must create `products`. Our migration
   `0004_product_images.sql` has an FK to `products(id)` and **will fail to apply if 0003 has not
   run**. This is the only ordering constraint media introduces. We do not create `products`.
2. **`GET /products/:id` (products feature) must embed `images[]`** sorted by `sort_order`. There is
   no `GET /media/images` in docs/03 §5, so the uploader reads current images from the product
   resource and polls it for thumbnail completion. Products owns that serialization; §9.4 below
   pins the exact shape media requires.
3. **Product delete / org delete cascade into `product_images`.** Media handles the S3 fallout via
   an AFTER DELETE trigger (§4.3) so the other features need no S3 knowledge.

**One small addition required from the foundation** (flagged, not designed here): the worker needs
to establish a tenant context from a task payload, not from an HTTP request. We need a way to build
a context carrying `org_id` outside the middleware chain — e.g. `auth.ContextWithOrg(ctx, orgID)`
— so `db.WithTenantTx` behaves identically in the worker. If the foundation exposes only the
middleware, media (and later importer/exporter) cannot run RLS-correct SQL in a task. This is the
single blocking ask.

---

## 1. Architecture at a glance

```
┌────────────┐  1. POST /media/uploads        ┌──────────────┐
│  Browser   │ ──────────────────────────────►│  API (chi)   │  presign, scope-locked policy
│ (Next.js)  │ ◄──────────────────────────────│ media/handler│  + Redis upload-intent (15m)
│            │     {upload_url, fields, key}  └──────┬───────┘
│            │                                       │
│            │  2. POST multipart direct to S3       │
│            │ ─────────────────────────────►┌───────▼──────┐
│            │      (never transits the API)  │  S3 bucket   │  orgs/{org}/pending/...
│            │                                └───────┬──────┘
│            │  3. POST /media/images {storage_key}   │
│            │ ──────────────────────────────►┌───────▼──────┐
│            │                                │ media/store  │ 4. HEAD + ranged GET 512B
│            │                                │              │    → CONTENT SNIFF (§7.2)
│            │                                │              │ 5. CopyObject pending → img
│            │ ◄──────────────────────────────│              │ 6. INSERT row (tx, row-locked)
│            │   201 {..., thumb_url: null}   └───────┬──────┘ 7. enqueue media:thumbnail
│            │                                        │
│            │  8. poll GET /products/:id             │      ┌──────────────┐
│            │ ◄──────────────────────────────────────┼─────►│ asynq worker │ decode, 200px+800px,
└────────────┘   thumb_url appears (or falls back)    │      │  media/task  │ PUT variants,
                                                      └──────│              │ UPDATE thumb_url
                                                             └──────────────┘
```

Two layers only, per TDD §4: `handler.go` (HTTP, no SQL) and `store.go` (SQL + rules, no
`http.ResponseWriter`). Everything media needs lives in `media/`. Shared code goes only in `web/`
and `db/`.

---

## 2. Go package layout

```
e-commerce-api/
├── cmd/
│   ├── api/main.go          ← mounts media.Routes(...) (foundation-owned file, one added line)
│   └── worker/main.go       ← calls media.RegisterTasks(mux, deps) (foundation-owned file)
├── media/
│   ├── handler.go           ← Presign, Register, Delete, Reorder — HTTP only
│   ├── store.go             ← SQL + rules: 10-image cap, sort_order allocation, reorder tx,
│   │                          delete + GC outbox
│   ├── storage.go           ← S3 wrapper: PresignPost, Head, GetRange, Copy, Put, DeleteMany
│   ├── keys.go              ← key generation (crypto/rand), parsing, org-prefix validation
│   ├── sniff.go             ← magic-byte detection + decode-config bomb guard
│   ├── intent.go            ← Redis upload-intent record (issue / consume / expire)
│   ├── task.go              ← asynq task types, payloads, constructors, handlers, RegisterTasks
│   ├── types.go             ← Image, inputs, sentinel errors
│   ├── store_test.go        ← testcontainers Postgres: MED-T03, MED-T04 reorder
│   ├── sniff_test.go        ← MED-T02 table-driven, real fixture bytes
│   └── task_test.go         ← thumbnail generation against fixture images
└── migrations/
    └── 0004_product_images.sql   ← the ONLY migration this feature owns
```

Rules honoured: one folder per feature; handlers never touch SQL; stores never touch
`http.ResponseWriter`; plain SQL with pgx; no interfaces until a second implementation exists.
`storage.go` is a concrete struct wrapping the AWS SDK v2 S3 client, not an interface — tests run
against MinIO via testcontainers, which is the real second implementation and needs no abstraction.

**Routing note.** `PUT /products/:id/images/reorder` lives under the products URL space but its
handler is `media.Handler.Reorder`. Media registers that one route itself; `cmd/api/main.go` mounts
it. Justification: the resource being mutated is `product_images`, and the 10-image cap and
`sort_order` invariants are media's business rules — splitting them across two stores would create
exactly the shared-mutable-state coupling TDD §4 rule 4 forbids.

---

## 3. Table schema

**File: `e-commerce-api/migrations/0004_product_images.sql`** (the only migration media owns).

```sql
-- Depends on 0003_products.sql (products table) and 000x organizations (foundation).

CREATE TABLE product_images (
  id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
  product_id      uuid NOT NULL REFERENCES products(id) ON DELETE CASCADE,
  storage_key     text NOT NULL,           -- S3 object key (original)
  url             text NOT NULL,           -- CDN URL
  thumb_url       text,                    -- 200px variant; NULL until worker finishes
  alt_text        text,
  sort_order      integer NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL DEFAULT now(),

  CONSTRAINT product_images_sort_range CHECK (sort_order >= 0 AND sort_order <= 9),
  CONSTRAINT product_images_key_unique  UNIQUE (storage_key)
);

-- Supersedes the plain idx_images_product from docs/02 §3.6: same columns, same order,
-- so it serves the ORDER BY sort_order lookup identically, and additionally makes the
-- 10-image cap a database invariant. DEFERRABLE so a reorder can permute in one UPDATE.
ALTER TABLE product_images
  ADD CONSTRAINT uq_images_product_sort UNIQUE (product_id, sort_order)
  DEFERRABLE INITIALLY IMMEDIATE;

ALTER TABLE product_images ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON product_images
  USING      (organization_id = current_setting('app.current_org')::uuid)
  WITH CHECK (organization_id = current_setting('app.current_org')::uuid);
```

### 3.1 The 10-image cap: no counting trigger, a slot constraint instead

docs/02 §3.6 calls a trigger optional. **Decision: no trigger.** Reasoning:

- A row-level `AFTER INSERT` trigger that does `SELECT count(*)` is not race-free on its own — two
  concurrent inserts in `READ COMMITTED` each see 10 and both pass. Making it correct requires the
  same product-row lock the store already takes, so the trigger buys nothing and duplicates the
  rule in a second language.
- `CHECK (sort_order BETWEEN 0 AND 9)` + `UNIQUE (product_id, sort_order)` gives a *stronger*
  guarantee than a counting trigger, declaratively: there are exactly ten slots per product, so an
  11th row is physically impossible regardless of concurrency, and it costs no extra index.
- The friendly 409 (`IMAGE_LIMIT_REACHED`, docs/03 §5, MED-T03) still comes from the store, which
  counts under `SELECT ... FROM products WHERE id = $1 FOR UPDATE`. The constraint is the backstop:
  if the store rule is ever bypassed, Postgres raises `23505`/`23514` and the store maps it to the
  same 409 rather than leaking a 500.

This matches docs/02 §6 ("Max 10 images/product — Store check") while closing the race the store
check alone would leave open.

### 3.2 GC outbox (same migration)

```sql
-- Not tenant-readable, never exposed via the API. RLS intentionally NOT enabled: the GC worker
-- runs without a tenant context and this table holds no customer-visible data (opaque S3 keys).
CREATE TABLE media_deletions (
  id           bigserial PRIMARY KEY,
  storage_key  text NOT NULL,
  enqueued_at  timestamptz NOT NULL DEFAULT now(),
  attempts     integer NOT NULL DEFAULT 0,
  last_error   text
);
CREATE INDEX idx_media_deletions_sweep ON media_deletions (enqueued_at) WHERE attempts < 10;

-- Captures BOTH explicit DELETE /media/images/:id and cascades from product/org deletion.
CREATE FUNCTION media_enqueue_deletion() RETURNS trigger AS $$
BEGIN
  INSERT INTO media_deletions (storage_key) VALUES
    (OLD.storage_key),
    (regexp_replace(OLD.storage_key, '/orig\.[a-z]+$', '/200.webp')),
    (regexp_replace(OLD.storage_key, '/orig\.[a-z]+$', '/800.webp'));
  RETURN OLD;
END; $$ LANGUAGE plpgsql;

CREATE TRIGGER trg_product_images_gc
  AFTER DELETE ON product_images
  FOR EACH ROW EXECUTE FUNCTION media_enqueue_deletion();
```

**We decline a trigger for counting and adopt one for GC capture.** The asymmetry is deliberate: a
counting trigger duplicates a rule the store must own anyway, whereas the GC trigger catches
deletions the store *never sees* — `ON DELETE CASCADE` from `products` and `organizations` fires
without any media code running. Without it, deleting a product silently orphans every one of its S3
objects. The variant key derivation is pure string manipulation on our own generated key layout
(§5), so it is deterministic and testable.

---

## 4. Store rules & transactions

All store methods run inside `db.WithTenantTx`, so RLS scopes every statement. Cross-tenant rows
are invisible rather than forbidden — a foreign org's image id returns **404, not 403** (no
existence oracle; docs/05 §7 IDOR sweep).

### 4.1 Sort-order allocation on register

```
tx:
  SELECT id FROM products WHERE id = $1 FOR UPDATE      -- 404 if not visible (RLS = wrong tenant)
  SELECT count(*), COALESCE(max(sort_order), -1)
    FROM product_images WHERE product_id = $1
  if count >= 10 -> ErrImageLimit (409 IMAGE_LIMIT_REACHED)
  INSERT ... sort_order = <lowest free slot in 0..9>
  RETURNING *
commit
```

Lowest-free-slot rather than `max+1`: after a delete-and-compact the slots stay dense, and it keeps
`sort_order` inside the `0..9` CHECK without ever needing renumbering on insert.

The product row lock also serializes concurrent registers for the same product, which is what makes
the count correct. Lock scope is one product row, held for microseconds — no contention concern.

### 4.2 Reorder transaction (`PUT /products/:id/images/reorder`)

Body is the **complete** ordered id list. Partial lists are rejected (422) — a permutation is
atomic by definition and accepting a subset would make the result depend on unspecified tie-breaks.

```
tx:
  SELECT id FROM products WHERE id = $1 FOR UPDATE
  SELECT id FROM product_images WHERE product_id = $1 FOR UPDATE
  if set(body.image_ids) != set(current)  -> ErrImageSetMismatch (422)
  SET CONSTRAINTS uq_images_product_sort DEFERRED;
  UPDATE product_images AS pi
     SET sort_order = v.ord
    FROM (SELECT * FROM unnest($2::uuid[]) WITH ORDINALITY AS t(id, ord1)) v(id, ord1)
   WHERE pi.id = v.id AND pi.product_id = $1;   -- ord = ord1 - 1 (0-indexed)
commit    -- unique constraint re-checked here; a bad permutation aborts the whole tx
```

The `DEFERRABLE` constraint is what allows a single statement. Without it, swapping images 0 and 1
transiently duplicates a `sort_order` mid-statement and raises `23505`; the alternatives
(offset-by-1000 then rewrite, or delete-and-reinsert) are two extra statements and two extra index
churns for no benefit. Deferring re-checks the constraint once at COMMIT, when the permutation is
complete and consistent.

`WITH ORDINALITY` gives the position from the array itself — no client-computed indices to trust.

### 4.3 Delete (`DELETE /media/images/:id`) — the "DB deleted, S3 didn't" failure mode

This is the failure MED-T04 cares about. Three ordering options were considered:

| Order | Failure mode |
|---|---|
| S3 delete, then DB delete | DB delete fails → row points at a 404 object. Broken image in every product page. Worst. |
| DB delete, then S3 delete (fire and forget) | S3 delete fails → orphaned objects accumulate, billed forever, never noticed. |
| **DB delete + outbox row in one tx, S3 delete asynchronously with retries** | Chosen. |

Chosen flow:

```
tx:
  SELECT * FROM product_images WHERE id = $1                    -- 404 if invisible
  DELETE FROM product_images WHERE id = $1                      -- trigger writes 3 media_deletions rows
  UPDATE product_images SET sort_order = sort_order - 1
    WHERE product_id = <pid> AND sort_order > <deleted slot>    -- compact, deferred constraint
commit                                                          -- outbox rows are now durable
then (best effort, outside tx):
  enqueue media:purge{ deletion_ids }                            -- if this fails, sweeper catches it
→ 204
```

The DB row and the intent-to-delete-from-S3 commit atomically. After that, deleting from S3 is a
retryable background obligation that cannot be lost: if the enqueue fails, the process crashes, or
S3 is down for an hour, the periodic sweeper (§6.3) re-enqueues any `media_deletions` row older
than 5 minutes. The worker deletes the outbox row only after `DeleteObjects` returns success for
that key (S3 delete is idempotent — deleting a missing key succeeds — so replays are safe).

Consequence to accept: deletion from S3 is eventually consistent, typically sub-second. MED-T04
should assert on the eventual state (poll the bucket for up to ~10s) rather than immediately after
the 204, or drain the asynq queue synchronously in the test harness.

---

## 5. S3 key layout & bucket policy shape

### 5.1 Key layout

```
orgs/{org_id}/pending/{upload_token}                  ← client writes here, never CDN-served
orgs/{org_id}/img/{image_token}/orig.{jpg|png|webp}   ← promoted after content sniff passes
orgs/{org_id}/img/{image_token}/200.{jpg|png}         ← worker-written thumbnail
orgs/{org_id}/img/{image_token}/800.{jpg|png}         ← worker-written display variant
```

- `upload_token` / `image_token`: **22 chars of base64url over 16 crypto/rand bytes (128 bits)**.
  Not a UUIDv4 label, not a hash of anything client-controlled, not sequential. Brute-forcing a key
  is 2^128 (docs/05 §7 "S3 keys unguessable").
- **The client's filename never appears in the key.** Only a sanitized extension derived from the
  *sniffed* type is used. This removes path traversal (`../`), key injection, encoding tricks, and
  the "download as invoice.pdf.exe" class in one move. The original filename is kept only as the
  default `alt_text` suggestion in the UI, never persisted into a key.
- `org_id` in the prefix is defence in depth for IAM/CDN prefix scoping and for cheap per-tenant
  cost attribution — it is **not** the authorization mechanism (RLS is).
- The `orig`/`200`/`800` siblings under one `{image_token}` directory make variant keys derivable
  by string rule, which is what lets the GC trigger (§3.2) work in pure SQL.

### 5.2 Bucket configuration

| Setting | Value | Why |
|---|---|---|
| Block Public Access | fully on | nothing is world-readable directly |
| Default encryption | SSE-S3 (AES256) | at rest, no key management burden |
| Versioning | **off** | a versioned bucket keeps delete markers, so MED-T04's "objects are gone" assertion would be false and storage would grow forever. If compliance later requires versioning, the purge task must switch to deleting all versions. |
| CORS | `AllowedOrigins: [https://app.example.com]`, `AllowedMethods: [POST]`, `AllowedHeaders: [*]`, `ExposeHeaders: [ETag]`, `MaxAgeSeconds: 3000` | presigned POST from the browser only; no GET/PUT/DELETE from browsers |
| Lifecycle | expire `orgs/*/pending/*` after 1 day; abort incomplete multipart after 1 day | abandoned and never-registered uploads self-clean; this is the only cleanup path for bytes uploaded but never registered |
| CDN origin | CloudFront + OAC (or R2 custom domain) restricted to the `orgs/*/img/*` prefix | **the `pending/` prefix is unreachable from the internet** — unverified bytes are never served |
| CDN response headers | `X-Content-Type-Options: nosniff`, `Content-Disposition: inline`, `Cache-Control: public, max-age=31536000, immutable` | keys are content-addressed-by-randomness and never rewritten, so immutable caching is safe; nosniff blocks polyglot-file rendering |

### 5.3 IAM shape (least privilege, two distinct principals)

```
API role    : s3:PutObject      on arn:.../orgs/*/pending/*     (the permission it delegates via presign)
              s3:GetObject      on arn:.../orgs/*/pending/*     (read first 512B to sniff)
              s3:PutObject      on arn:.../orgs/*/img/*         (CopyObject destination)
              s3:DeleteObject   on arn:.../orgs/*/pending/*     (drop the pending copy after promote)

Worker role : s3:GetObject      on arn:.../orgs/*/img/*
              s3:PutObject      on arn:.../orgs/*/img/*
              s3:DeleteObject   on arn:.../orgs/*/img/*         (purge task)
```

The API cannot delete promoted originals directly; only the worker can, and only via the purge task
whose input comes from the transactional outbox. A bug in a request handler therefore cannot mass-
delete customer images.

Local dev: MinIO with the same bucket name, prefixes, and CORS; presigned POST is
protocol-compatible.

---

## 6. asynq task contract

**This is the pattern importer/exporter must copy.** Media is the first feature to enqueue, so the
conventions are fixed here.

### 6.1 Conventions (feature-agnostic)

1. **Type name:** `"<feature>:<verb>"`, lowercase, colon-separated. Media defines
   `media:thumbnail` and `media:purge`. Later: `import:process`, `export:generate`.
   Declared as exported consts in the owning feature's `task.go`
   (`media.TaskTypeThumbnail`) so the worker main never hard-codes a string.
2. **Payload:** a JSON struct in the owning feature's package.
   **Every payload carries `org_id`** — the worker has no HTTP request and therefore no tenant
   middleware, so the payload is the only source of tenant context. Payloads carry **IDs only**:
   never file bytes, never presigned URLs, never secrets, never a whole entity. Redis is not a
   secure store and payloads are visible in the asynqmon UI.
3. **Tenant context in the worker:** the handler's first act is
   `ctx = auth.ContextWithOrg(ctx, p.OrgID)`, then all SQL goes through `db.WithTenantTx`. RLS
   applies in the worker exactly as it does in the API. **No worker query may bypass RLS**, so a
   task with a forged/mismatched `org_id` simply finds nothing rather than touching another tenant.
4. **Queues:** `critical` / `default` / `low`, weighted 6/3/1. User-visible latency → `default`;
   cleanup → `low`; nothing in media is `critical`.
5. **Idempotency:** every task sets an explicit deterministic `asynq.TaskID`
   (`media:thumbnail:{image_id}`) so a retry of the enqueue, or a double-submit, collapses to one
   task. **Handlers must be idempotent regardless** — asynq guarantees at-least-once.
6. **Enqueue timing:** enqueue **after** the transaction commits, never inside it. A task that
   starts before commit reads a row that does not exist yet. Where losing the enqueue is
   unacceptable (delete), the intent is written to a DB outbox inside the tx and a sweeper backstops
   the enqueue (§4.3) — that combination, not enqueue-in-tx, is the pattern to copy.
7. **Retries:** `MaxRetry` set per task; backoff `min(10s * 2^n, 10m)` with ±20% jitter, set once
   in a shared `RetryDelayFunc` in `cmd/worker/main.go`. Non-retryable failures (corrupt image,
   deleted row) return `asynq.SkipRetry` — retrying a permanently bad input just burns the queue.
8. **Timeouts:** every task sets `asynq.Timeout`. An unbounded task will eventually wedge a worker.
9. **Retention:** `asynq.Retention(24 * time.Hour)` so completed tasks stay inspectable for a day.
10. **Failure surfacing:** a global `asynq.ErrorHandler` in `cmd/worker/main.go` logs
    `{task_type, task_id, org_id, attempt, error}` structured and reports to Sentry once retries are
    exhausted. Features additionally surface state in their own domain where the user needs it —
    importer writes `import_jobs.status`; media deliberately does **not** add a status column (§6.2).
11. **Registration:** each feature exposes `RegisterTasks(mux *asynq.ServeMux, deps Deps)` from its
    own package. `cmd/worker/main.go` contains one line per feature and no task logic.

### 6.2 `media:thumbnail`

```jsonc
// payload
{
  "org_id":      "0f9c…",   // uuid — tenant context, REQUIRED
  "image_id":    "5b21…",   // uuid — product_images.id
  "storage_key": "orgs/0f9c…/img/Xq7…/orig.jpg",
  "request_id":  "req_01H…" // propagated from the HTTP request for log correlation
}
```

| Option | Value |
|---|---|
| Queue | `default` |
| TaskID | `media:thumbnail:{image_id}` |
| MaxRetry | 5 |
| Timeout | 60s |
| Retention | 24h |

Handler: set tenant ctx → `GET` original → decode-config guard → decode → resize to 200px and 800px
(longest edge, Lanczos, aspect preserved) → `PUT` both variants → `UPDATE product_images SET
thumb_url = $1 WHERE id = $2` (RLS-scoped). Idempotent: re-running overwrites the same two keys and
rewrites the same URL.

`asynq.SkipRetry` for: image row gone (product deleted mid-flight), object gone, undecodable bytes,
dimensions over the bomb guard.

**Failure surfacing — no new column.** If thumbnailing fails permanently, `thumb_url` stays `NULL`.
That is not a broken state: `url` (the original) is always present and always renderable, so the UI
falls back to it, CSS-sized (§9.3). Adding a `thumb_status` enum would put a column in the schema
whose only consumer is a spinner, and would need a migration outside the DDL docs/02 §3.6 specifies.
Operators see the failure through Sentry and the asynq archive, which is where a background-job
failure belongs. **Later features should not copy this** — importer's failures *are* user-facing and
belong in `import_jobs.status`; the transferable rule is "surface failure where the user can act on
it, nowhere else".

### 6.3 `media:purge`

```jsonc
{
  "deletion_ids": [1042, 1043, 1044]   // media_deletions.id — bounded batch, max 100
}
```

No `org_id`: `media_deletions` is deliberately not tenant-scoped (§3.2) and the keys are opaque.

| Option | Value |
|---|---|
| Queue | `low` |
| TaskID | none (batches vary) |
| MaxRetry | 10 |
| Timeout | 30s |
| Retention | 24h |

Handler: read the rows → `DeleteObjects` (batched) → delete the outbox rows that succeeded →
`attempts++` and record `last_error` on the rest.

**Sweeper:** an asynq periodic task (`asynq.Scheduler`, every 5 minutes) selects up to 100
`media_deletions` rows with `enqueued_at < now() - interval '5 minutes'` and `attempts < 10`, and
enqueues a `media:purge` for them. This is the backstop that makes §4.3 lossless. Rows at
`attempts >= 10` stay in the table and are alerted on — a permanently stuck delete is an operational
problem, not something to silently drop.

### 6.4 Image library: `imaging` (pure Go), not `bimg`/libvips

**Decision: `github.com/disintegration/imaging`.**

libvips via `bimg` is 3–5× faster and dramatically lighter on peak memory — genuinely the better
image processing library. It loses on one constraint: it is cgo. TDD §1.2 justifies Go partly on
"single static binary" and budgets "~20MB images" for ECS/Fly. Adopting bimg means
`CGO_ENABLED=1`, a libvips + dependency chain in the runtime image (~150–250MB, not 20MB), no
`scratch`/`distroless-static` base, cross-compilation loss, and libvips CVEs entering our patch
surface — for a workload of two resizes on a ≤5MB image, off the request path, where latency is
invisible to the user. Trading the deployment story for background throughput we do not need is the
wrong trade.

The real cost of pure Go is memory: `imaging` decodes to `image.NRGBA`, 4 bytes/pixel, so a 24MP
JPEG costs ~96MB RSS during decode. Mitigations, all required:

- **Decode-config guard before decode** (`image.DecodeConfig`, header only): reject `W > 12000`,
  `H > 12000`, or `W*H > 50_000_000`. This is both a memory bound and the decompression-bomb
  defence (a 3KB PNG can declare 60000×60000).
- **Worker concurrency for the `default` queue capped at 4**, bounding worst-case image memory at
  ~400MB — inside the 512MB worker RSS target docs/05 §8 already sets for imports.
- `runtime/debug.SetMemoryLimit` on the worker as a soft ceiling.

**Encoding:** decode support is `image/jpeg`, `image/png`, `golang.org/x/image/webp` (decode-only,
pure Go). We therefore **do not encode WebP** — no pure-Go WebP encoder is worth the dependency
risk today. Variants are encoded as **JPEG q82 when the source is fully opaque, PNG when it has an
alpha channel** (so PNG/WebP transparency survives). Variant keys carry the actual extension
(`200.jpg` or `200.png`); the GC trigger's regexp already matches either. If WebP output later
proves worth it, the swap is contained inside `task.go` plus a variant-key rule change.

---

## 7. Security design

Threat model boundaries: (1) presigned POST is a **client-controlled write into our bucket**;
(2) `POST /media/images` accepts a client-supplied `storage_key`; (3) image bytes are attacker-
controlled input to a decoder; (4) CDN URLs are public-ish links.

### 7.1 Presign scope — the policy is the security boundary

The presigned POST policy pins **all** of:

| Condition | Value | Attack closed |
|---|---|---|
| `key` | exact, server-generated, `eq` (not `starts-with`) | client cannot choose or traverse to any other key, including another org's |
| `content-length-range` | `[1, 5242880]` | S3 rejects >5MB **at the edge**, so a 5GB upload never lands and never costs us storage. Client-declared `size_bytes` is a UX nicety, not the control. |
| `Content-Type` | `eq` the declared allowed type | stored object's served type cannot be `text/html` |
| `x-amz-server-side-encryption` | `AES256` | encryption cannot be omitted |
| `acl` | `private` | cannot self-grant public-read |
| `expiration` | **5 minutes** | a leaked policy is near-useless; 5 min covers a 5MB upload on a slow connection with margin |

`starts-with` on `key` is the classic mistake here — it lets a client write anywhere under the
prefix, including overwriting another product's existing image if prefixes overlap. We issue one
policy per one exact key.

Rate limit: **60 presigns/min/org**, on top of the global 100/min (docs/03 §10). Presigning is
cheap for us and expensive for the bucket; without a cap, one compromised manager token mints
unlimited write grants.

### 7.2 Content sniffing — where it happens, and why there

The upload goes **direct to S3 and never transits the API**, so we cannot sniff in a request body.
The declared `Content-Type` in the presign policy is client-supplied at both ends: an attacker
declares `image/jpeg`, and S3 enforces only that the *header matches the declaration*, not that the
*bytes match the header*. Extension is likewise meaningless. So:

**The sniff happens server-side in `POST /media/images`, synchronously, before any DB row exists
and before the object is reachable by the CDN.** Sequence:

1. `HeadObject(pending_key)` — exists? `ContentLength <= 5MB`? (re-verify; do not trust that the
   policy held).
2. `GetObject` with `Range: bytes=0-511` — 512 bytes is enough for every signature we accept, and
   avoids pulling 5MB into API memory.
3. `http.DetectContentType` **intersected with our own explicit magic-byte table** — belt and
   braces, because `DetectContentType`'s allowlist is broader than ours:
   - JPEG `FF D8 FF`
   - PNG `89 50 4E 47 0D 0A 1A 0A`
   - WebP `52 49 46 46 xx xx xx xx 57 45 42 50` (`RIFF….WEBP`)
   Anything else → **400 `UNSUPPORTED_MEDIA_TYPE`**, and the pending object is deleted.
4. Sniffed type must **equal** the type declared at presign time. A mismatch means the client lied
   at one of the two steps; reject.
5. `image.DecodeConfig` on the ranged bytes → dimension/pixel-count guard (§6.4). A file that
   sniffs as PNG but declares 60000×60000 is rejected here, before the worker ever allocates.
6. **Promote:** `CopyObject` pending → `orgs/{org}/img/{token}/orig.{ext}` with
   `MetadataDirective=REPLACE` and `Content-Type` set from the **sniffed** type (not the client's),
   then `DeleteObject` on the pending key.

The pending prefix is not CDN-reachable (§5.2), so **unverified bytes are never served to anyone**,
even during the window between upload and register. `.jpg` containing HTML, a PHP polyglot, or an
SVG never reaches a promoted key. **SVG is never allowed** at any step — it is an XSS vector
(inline `<script>`, `onload`) and no `Content-Type` discipline makes user-supplied SVG safe to serve
from a domain we care about. This is MED-T02.

Sniffing in the *worker* instead was rejected: it would mean the API returns 201 for a malicious
file and the row (with a live `url`) exists until the worker catches up. Verification must gate row
creation.

### 7.3 Registering a `storage_key` you were not given

`POST /media/images` takes a client-supplied key. Three independent checks:

1. **Redis upload-intent.** Presign writes `media:upload:{storage_key}` → `{org_id, user_id,
   content_type, declared_size, issued_at}`, TTL 15 min. Register **consumes** it (`GETDEL`).
   No intent → 400 `UPLOAD_NOT_FOUND` (covers expired, replayed, and never-issued keys). The
   single-use consume also stops the same key being registered onto ten different products.
2. **Intent `org_id` must equal the request's `org_id`.** Even holding a valid key from another
   tenant, registration fails. This is the direct answer to "cross-tenant access to another org's
   storage key".
3. **Key prefix must be `orgs/{request_org_id}/pending/`.** Structural check, independent of Redis,
   so a Redis flush degrades to "uploads fail" rather than "any key is registerable".
4. `UNIQUE (storage_key)` on the table is the final backstop against double-registration.

Redis is availability-critical here but not integrity-critical: checks 3 and 4 hold without it.

### 7.4 AuthZ and tenant isolation

- All four routes sit behind `auth → tenant → role` with `web.RequireRole("admin","manager")`
  (docs/03 §5 "manager+"). Viewers get 403.
- Every store query runs under RLS via `db.WithTenantTx`. There is no query in `media/` that filters
  by `organization_id` in application code as its *only* tenant guard.
- **Cross-tenant ids return 404, not 403** — RLS makes the row invisible, so "not found" is the
  literal truth and leaks no existence information (docs/05 §4.2 IDOR sweep).
- The worker re-establishes tenant context from the payload and runs under the same RLS
  (§6.1 rule 3), so a task cannot escape its tenant even with a tampered payload.
- CDN URLs are unauthenticated but unguessable (128-bit token). Product images are semi-public by
  nature (they end up on a landing page); the design goal is "not enumerable", not "authenticated".
  Documented explicitly so nobody later assumes CDN URLs are access-controlled.

### 7.5 Residual risks accepted

| Risk | Mitigation / acceptance |
|---|---|
| Bytes uploaded but never registered occupy the bucket | pending lifecycle rule expires after 1 day; presign rate limit bounds the rate |
| A CDN URL shared outside the org stays valid | inherent to CDN caching; unguessable keys mean it cannot be *found*, only *leaked*. Purge on delete invalidates the origin; CDN cache TTL is the exposure window. |
| Decoder CVE in Go stdlib image packages | `govulncheck` in CI (docs/05 §7 supply chain); pure-Go decoders have a far smaller CVE surface than libvips — a secondary point for §6.4 |
| EXIF metadata (GPS) in originals | thumbnails are re-encoded and drop EXIF. Originals keep it. **Recommendation: strip EXIF on promote**, or accept and document. Flagged for product decision; not blocking. |

---

## 8. API surface

All routes: `manager+`. All errors use the docs/03 §1.1 envelope
`{"error": {"code": "...", "message": "...", "details": {...}}}`.

### 8.1 `POST /media/uploads`

```jsonc
// Request
{ "filename": "tee-front.jpg", "content_type": "image/jpeg", "size_bytes": 812345 }

// 201
{
  "upload_url":  "https://bucket.s3.amazonaws.com",
  "fields": {                                     // POST verbatim as multipart form fields
    "key": "orgs/0f9c…/pending/Xq7f…",
    "Content-Type": "image/jpeg",
    "acl": "private",
    "x-amz-server-side-encryption": "AES256",
    "policy": "eyJ…",
    "x-amz-algorithm": "AWS4-HMAC-SHA256",
    "x-amz-credential": "…",
    "x-amz-date": "…",
    "x-amz-signature": "…"
  },
  "storage_key": "orgs/0f9c…/pending/Xq7f…",
  "expires_at":  "2026-08-11T10:05:00Z",
  "max_bytes":   5242880
}
```

| Status | Code | When |
|---|---|---|
| 400 | `FILE_TOO_LARGE` | `size_bytes > 5242880` |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | `content_type` not in `{image/jpeg, image/png, image/webp}` |
| 422 | `VALIDATION_ERROR` | missing/blank fields, `size_bytes <= 0` |
| 429 | `RATE_LIMITED` | >60/min/org |

`filename` is used only to sanity-check the extension against `content_type`; it never enters a key.

### 8.2 `POST /media/images`

```jsonc
// Request
{ "storage_key": "orgs/0f9c…/pending/Xq7f…", "product_id": "…uuid…", "alt_text": "Front view" }

// 201 — the Image resource
{
  "id":         "…uuid…",
  "product_id": "…uuid…",
  "url":        "https://cdn.example.com/orgs/0f9c…/img/Xq7f…/orig.jpg",
  "thumb_url":  null,                 // generated async; populated within seconds
  "alt_text":   "Front view",
  "sort_order": 3,
  "created_at": "2026-08-11T10:04:12Z"
}
```

| Status | Code | When |
|---|---|---|
| 400 | `UPLOAD_NOT_FOUND` | no/expired/consumed upload intent, or key prefix mismatch |
| 400 | `UNSUPPORTED_MEDIA_TYPE` | content sniff failed or disagrees with the declared type (MED-T02) |
| 400 | `FILE_TOO_LARGE` | HeadObject reports >5MB |
| 400 | `IMAGE_TOO_LARGE` | dimensions/pixel count over the bomb guard |
| 404 | `NOT_FOUND` | product invisible under RLS (missing **or** other tenant) |
| 409 | `IMAGE_LIMIT_REACHED` | product already has 10 images (MED-T03); `details.limit = 10` |
| 422 | `VALIDATION_ERROR` | `alt_text` > 300 chars, malformed uuid |

### 8.3 `DELETE /media/images/:id`

`204 No Content`. `404 NOT_FOUND` if invisible. Remaining images are compacted so `sort_order` stays
dense from 0. S3 objects (original + both variants) are removed asynchronously and durably (§4.3).

### 8.4 `PUT /products/:id/images/reorder`

```jsonc
// Request — complete ordered list
{ "image_ids": ["…uuid-a…", "…uuid-c…", "…uuid-b…"] }

// 200
{ "images": [ /* Image objects in new order, sort_order 0..n-1 */ ] }
```

| Status | Code | When |
|---|---|---|
| 404 | `NOT_FOUND` | product invisible |
| 422 | `INVALID_IMAGE_SET` | list is not exactly the product's current image set (missing, extra, duplicated, or foreign ids); `details.expected_count` |

---

## 9. Frontend design

### 9.1 File layout (`e-commerce-web/`)

```
src/
├── components/product/
│   └── product-form.tsx                    ← (products feature) renders <ProductImageUploader/>
├── components/media/
│   ├── product-image-uploader.tsx          ← orchestrator; the form-field boundary
│   ├── image-dropzone.tsx                  ← drag-drop + click-to-browse + paste
│   ├── upload-queue-item.tsx               ← one in-flight file: name, progress bar, cancel, error
│   ├── image-grid.tsx                      ← dnd-kit SortableContext, aria-live announcer
│   ├── image-tile.tsx                      ← thumb | skeleton | fallback, handle, menu, cover badge
│   ├── image-alt-text-field.tsx            ← inline alt text edit (a11y: images need alt)
│   └── delete-image-dialog.tsx             ← shadcn AlertDialog confirm
├── hooks/media/
│   ├── use-image-upload.ts                 ← presign → XHR upload (progress) → register; 3 at a time
│   ├── use-image-reorder.ts                ← optimistic order + PUT + rollback
│   └── use-thumbnail-poll.ts               ← poll product while any thumb_url is null
├── lib/media/
│   ├── validate.ts                         ← client pre-validation: size, MIME, magic bytes
│   └── constants.ts                        ← MAX_IMAGES, MAX_BYTES, ACCEPTED_TYPES
└── types/media.ts                          ← shared contract types (§9.4)
```

### 9.2 Component tree

```
<ProductForm>                                       (products feature)
└── <ProductImageUploader value={images} productId>
    ├── <ImageDropzone disabled={images.length + queue.length >= 10}>
    │     "Drag images here or browse · JPEG, PNG, WebP · max 5MB · 10 images"
    ├── <ul aria-label="Uploading">
    │   └── <UploadQueueItem>  ← per in-flight file
    │         ├── thumbnail preview (URL.createObjectURL, revoked on unmount)
    │         ├── <Progress value={pct}> + aria-valuenow
    │         └── cancel button (aborts XHR) | inline error + Retry
    ├── <ImageGrid>                          ← DndContext + SortableContext (rectSortingStrategy)
    │   └── <ImageTile>  × n
    │         ├── <img> | <Skeleton> while thumb_url === null
    │         ├── drag handle (aria-roledescription="sortable image")
    │         ├── position badge; "Cover" badge on index 0
    │         └── <DropdownMenu>: Move left / Move right / Edit alt text / Delete
    ├── <div aria-live="polite" class="sr-only">  ← reorder + upload announcements
    └── <DeleteImageDialog>
```

### 9.3 Behaviour

**Upload (docs/04 §5.2 sub-flow).**

1. Drop/select → `lib/media/validate.ts` runs **before** any network call: extension-independent
   checks on size (`file.size > 5MB` → reject) and type — read the first 12 bytes with
   `FileReader`/`file.slice(0,12).arrayBuffer()` and match the same JPEG/PNG/WebP magic numbers the
   server uses. A fake `.jpg` is rejected client-side with a clear message. **This is UX, not
   security** — the server sniff (§7.2) is the control; the client version just avoids a pointless
   round trip and gives an instant, specific error. Also reject if it would exceed 10 total.
2. `POST /media/uploads` via the app API client (cookies + CSRF).
3. `XMLHttpRequest` POST of `FormData` (all `fields` first, `file` **last** — S3 ignores anything
   after the file part) to `upload_url`. XHR not `fetch`, because only XHR exposes
   `upload.onprogress`. **`xhr.withCredentials = false`** — app cookies must never be sent to the
   bucket origin. No `Authorization` header. Progress drives the bar; `xhr.abort()` powers cancel.
4. On 204 → `POST /media/images` with `storage_key`, `product_id`, `alt_text` (defaulted from the
   filename, sans extension, editable).
5. On 201 → move from queue to grid with `thumb_url: null` → tile renders `<Skeleton>`.
6. Max **3 concurrent** uploads; the rest queue.

**Thumbnail arrival.** `use-thumbnail-poll` refetches `GET /products/:id` every 2s while any image
has `thumb_url === null`, backing off to 5s after 10s, stopping at **30s**. After that (or if the
worker permanently failed) the tile renders `url` directly with `loading="lazy"` and CSS sizing —
correct-looking, just heavier. Never an error state to the user (§6.2).

**Reorder.** `@dnd-kit/core` + `@dnd-kit/sortable`. Optimistic local reorder → `PUT
/products/:id/images/reorder` with the full id list → on failure, roll back and toast. The grid is
disabled (not hidden) while a reorder is in flight, so ordering cannot be double-submitted.

**Delete.** shadcn `AlertDialog` ("Delete this image? This can't be undone.") → `DELETE
/media/images/:id` → optimistic removal, toast, rollback on failure.

**Accessibility (docs/05 §9 — "keyboard path exists for every mutation").** Drag-and-drop is never
the only path:

- dnd-kit's `KeyboardSensor`: Tab to handle, Space to lift, Arrows to move, Space to drop, Esc to
  cancel — with `screenReaderInstructions` and `announcements` wired to the `aria-live` region
  ("Image 2 moved to position 1 of 5").
- **Independent of drag entirely:** every tile's dropdown menu has *Move left* / *Move right*,
  reachable by Tab + Enter, each issuing the same reorder call. This is the fallback that survives
  a broken pointer sensor.
- Dropzone is a real `<button>`-labelled input, so click-to-browse is keyboard-reachable; the drop
  target is decorative.
- Progress bars: `role="progressbar"` with `aria-valuenow/min/max` and a text percentage.
- Alt text is a first-class editable field, not an afterthought — it is what makes the *rendered*
  product page accessible.
- Errors announced via `aria-live="assertive"`; focus returns to the dropzone after dialog close.

### 9.4 Shared contract (`src/types/media.ts`)

```ts
export const MAX_IMAGES_PER_PRODUCT = 10;
export const MAX_IMAGE_BYTES = 5 * 1024 * 1024;
export const ACCEPTED_IMAGE_TYPES = ['image/jpeg', 'image/png', 'image/webp'] as const;
export type AcceptedImageType = (typeof ACCEPTED_IMAGE_TYPES)[number];

/** Mirrors the Go `media.Image` JSON. Embedded in ProductDetail.images[]. */
export interface ProductImage {
  id: string;
  product_id: string;
  url: string;
  thumb_url: string | null;      // null => worker still running, or permanently failed
  alt_text: string | null;
  sort_order: number;
  created_at: string;            // RFC3339
}

export interface PresignRequest  { filename: string; content_type: AcceptedImageType; size_bytes: number }
export interface PresignResponse { upload_url: string; fields: Record<string, string>;
                                   storage_key: string; expires_at: string; max_bytes: number }
export interface RegisterImageRequest { storage_key: string; product_id: string; alt_text?: string }
export interface ReorderImagesRequest { image_ids: string[] }   // complete permutation
export interface ReorderImagesResponse { images: ProductImage[] }

/** Client-side upload state — not a server type. */
export type UploadStatus = 'validating' | 'presigning' | 'uploading' | 'registering' | 'done' | 'error';
export interface UploadItem {
  localId: string; file: File; previewUrl: string;
  status: UploadStatus; progress: number;         // 0..100
  error?: { code: string; message: string };
  abort?: () => void;
}
```

**Required of the products feature:** `ProductDetail.images: ProductImage[]`, sorted by
`sort_order` ascending. Media does not expose a list endpoint.

---

## 10. Test mapping (docs/05 §4.6)

| ID | Covered by |
|---|---|
| MED-T01 | Integration: presign → MinIO upload → register (asserts `thumb_url == null`) → run `media:thumbnail` inline → refetch asserts `thumb_url` non-null and both variant objects exist |
| MED-T02 | `sniff_test.go` table-driven over real fixture bytes: HTML renamed `.jpg`, SVG, PDF, zip, truncated JPEG, PNG bomb header, valid JPEG/PNG/WebP. Plus an API test asserting 400 `UNSUPPORTED_MEDIA_TYPE` and that the pending object was deleted. Plus a presign test asserting 400 at 5MB+1, and an S3-level test that the policy itself rejects an oversize body. |
| MED-T03 | `store_test.go`: 10 registers succeed, 11th → `ErrImageLimit` → 409. Plus a concurrency test firing 15 parallel registers and asserting exactly 10 rows (proves the row-lock + slot-constraint pair). |
| MED-T04 | `store_test.go` reorder: permute, refetch, assert order; assert set-mismatch → 422. Delete: assert 204, assert `media_deletions` rows exist pre-purge, run `media:purge`, assert all three MinIO objects 404. Separate test: delete the **product** and assert the cascade still populated `media_deletions` (the trigger path). |

Tenant isolation (docs/05 §4.2) additionally: org B registering org A's `storage_key` → 400;
org B deleting/reordering org A's image → 404.

---

## 11. Open items for the orchestrator

1. **Blocking:** the foundation must expose a way to build an org-scoped context outside the
   middleware (`auth.ContextWithOrg`) or the worker cannot run RLS-correct SQL (§0).
2. **Non-blocking:** strip EXIF from originals on promote? (privacy vs. fidelity — §7.5).
3. **Non-blocking:** `0004_product_images.sql` must run after `0003_products.sql`.
