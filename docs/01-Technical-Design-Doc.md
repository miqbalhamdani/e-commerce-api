# Technical Design Document (TDD)
## SaaS Product & Category Management — Back-Office + Landing Page

**Version:** 1.0
**Date:** August 11, 2026
**Related:** PRD v2.0
**Status:** Draft

---

## 1. System Overview

A multi-tenant SaaS with two deliverables:

1. **Landing Page** — public, statically generated marketing site.
2. **Back-Office** — authenticated SPA for catalog management (products, categories, team, billing).

There is **no public API** — the REST API described in the API Spec is **internal**, consumed only by the back-office frontend.

### 1.1 High-Level Architecture

```
                 ┌──────────────────────────────┐
                 │        CDN / Edge (Vercel)    │
                 └───────┬───────────────┬──────┘
                         │               │
              ┌──────────▼─────┐  ┌──────▼──────────┐
              │  Landing Page  │  │   Back-Office    │
              │ (Next.js SSG)  │  │ (Next.js App)    │
              └────────────────┘  └──────┬───────────┘
                                         │ HTTPS / JSON (internal REST)
                                  ┌──────▼───────────┐
                                  │   API Service     │
                                  │   (Go, chi/Gin)   │
                                  ├──────┬───────────┤
                     ┌────────────┤ Auth │ RBAC      │
                     │            └──────┴───────────┘
              ┌──────▼──────┐   ┌──────────────┐   ┌─────────────┐
              │ PostgreSQL   │   │  S3 Storage  │   │   Stripe    │
              │ (RLS multi-  │   │  (images,    │   │ (billing)   │
              │  tenant)     │   │  CSV files)  │   └─────────────┘
              └──────────────┘   └──────────────┘
                     │
              ┌──────▼──────┐
              │ Redis        │  (sessions cache, rate limit, job queue)
              └──────────────┘
                     │
              ┌──────▼──────┐
              │ Worker       │  (CSV import/export, image processing,
              │ (Go+asynq)   │   email sending)
              └──────────────┘
```

### 1.2 Tech Stack

| Layer | Choice | Rationale |
|---|---|---|
| Frontend | Next.js 14+ (React, TypeScript) | SSG for landing page + app router for back-office in one codebase or monorepo |
| Styling | Tailwind CSS + shadcn/ui | Fast, consistent UI |
| Backend | **Go 1.23+** with chi (or Gin) router | High performance, low memory footprint, single static binary, excellent concurrency for CSV/image workers |
| Data access | pgx (Postgres driver, plain SQL) | No ORM, no code generation — queries are readable SQL strings; full control over RLS session vars |
| Migrations | golang-migrate | Plain SQL migrations (RLS policies included), forward-only |
| Database | PostgreSQL 16 | Relational fit, RLS for tenant isolation, full-text search |
| Cache/Queue | Redis + asynq (Go task queue) | Async jobs (CSV, emails, images) with retries and progress tracking |
| Storage | S3-compatible (AWS S3 / Cloudflare R2) | Product images, CSV files |
| Billing | Stripe Billing | Subscriptions, invoices, webhooks |
| Email | Resend / SES | Verification, invites, reset |
| Hosting | Vercel (frontend) + AWS ECS/Fly.io running Go containers (~20MB images) + managed Postgres | Simple ops, fast cold starts |
| Observability | Sentry + structured logs + uptime monitor | Error and availability tracking |

---

## 2. Multi-Tenancy Design

**Model:** Shared database, shared schema, tenant-id column + PostgreSQL Row-Level Security (RLS).

- Every tenant-owned table carries `organization_id`.
- API sets `SET LOCAL app.current_org = '<org_id>'` per request: HTTP middleware acquires a pgx connection, opens a transaction, sets the session var, and injects the tx into the request context.
- RLS policies enforce `organization_id = current_setting('app.current_org')::uuid` on SELECT/INSERT/UPDATE/DELETE.
- Application-level guard also scopes every query (defense in depth).
- Automated isolation tests: seeded two orgs, assert cross-tenant reads/writes fail.

**Why not schema-per-tenant:** operational overhead for 10k+ tenants outweighs benefits at this data scale.

---

## 3. Authentication & Authorization

### 3.1 Authentication
- **Email/password**: argon2id hashing; email verification token (24h expiry).
- **Google OAuth 2.0**: authorization code flow; auto-link by verified email.
- **Sessions**: short-lived JWT access token (15 min) + rotating refresh token (30 days) stored as httpOnly, Secure, SameSite=Lax cookies.
- **Password reset**: single-use token, 1h expiry.

### 3.2 Authorization (RBAC)

| Capability | Admin | Manager | Viewer |
|---|---|---|---|
| View catalog | ✅ | ✅ | ✅ |
| Create/edit/delete products & categories | ✅ | ✅ | ❌ |
| CSV import/export | ✅ | ✅ | export only |
| Manage users & roles | ✅ | ❌ | ❌ |
| Billing & plan | ✅ | ❌ | ❌ |
| Org settings | ✅ | ❌ | ❌ |

Implemented via Go HTTP middleware: `RequireRole("admin", "manager")` wraps route groups; role loaded from `memberships` (user ↔ org) into the request context at auth time.

---

## 4. Core Module Design (API Service)

**Architecture principle: keep it simple.** No clean/hexagonal architecture, no interfaces-everywhere, no dependency injection framework. Just **two layers** organized by feature:

1. **Handler** — reads the HTTP request, validates input, calls the store, writes JSON.
2. **Store** — runs SQL queries (via pgx) and holds business rules (depth checks, plan limits, delete flows).

One folder per feature. Everything a feature needs lives in that one folder, so a new developer can read `product/` top to bottom and understand the whole feature.

```
.
├── cmd/
│   ├── api/main.go        ← starts HTTP server, wires routes
│   └── worker/main.go     ← runs background jobs (CSV, images, emails)
├── auth/                  ← signup, login, oauth, password reset
│   ├── handler.go
│   └── store.go
├── org/                   ← org profile, members, invitations
├── category/              ← CRUD, tree, reorder, delete/reassign
│   ├── handler.go         ← HTTP endpoints
│   ├── store.go           ← SQL + rules (depth ≤ 3, delete checks)
│   └── store_test.go
├── product/               ← CRUD, search, filters, bulk, duplicate
├── importer/              ← CSV import job + worker task
├── exporter/              ← CSV export job + worker task
├── media/                 ← presigned uploads, thumbnails
├── billing/               ← Stripe checkout, webhooks, plan limits
├── activity/              ← activity log
├── web/                   ← shared HTTP helpers: middleware (auth,
│                            tenant, role, rate limit), JSON responses,
│                            error envelope, pagination
├── db/                    ← pgx pool setup + tenant transaction helper
├── migrations/            ← plain SQL files (golang-migrate)
└── go.mod
```

**How a request flows (easy to trace):**

```
Request → chi router → middleware (auth → tenant → role)
        → product.Handler.Create → product.Store.Create (SQL in a tx)
        → JSON response
```

**Example — the whole pattern in one glance:**

```go
// product/handler.go
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
    var in CreateProductInput
    if err := web.Decode(r, &in); err != nil {          // parse + validate
        web.Error(w, http.StatusBadRequest, err)
        return
    }
    p, err := h.store.Create(r.Context(), in)           // business logic + SQL
    if err != nil {
        web.ErrorFrom(w, err)                           // maps to 402/409/etc.
        return
    }
    web.JSON(w, http.StatusCreated, p)
}

// product/store.go
func (s *Store) Create(ctx context.Context, in CreateProductInput) (Product, error) {
    return db.WithTenantTx(ctx, s.pool, func(tx pgx.Tx) (Product, error) {
        if err := s.checkPlanLimit(ctx, tx); err != nil {   // rule
            return Product{}, err                            // → 402
        }
        // plain SQL, easy to read and debug
        row := tx.QueryRow(ctx, `
            INSERT INTO products (organization_id, name, sku, price, status)
            VALUES (current_setting('app.current_org')::uuid, $1, $2, $3, $4)
            RETURNING id, name, sku, price, status, created_at`,
            in.Name, in.SKU, in.Price, in.Status)
        var p Product
        err := row.Scan(&p.ID, &p.Name, &p.SKU, &p.Price, &p.Status, &p.CreatedAt)
        return p, err
    })
}
```

`db.WithTenantTx` is the one shared helper: it opens a transaction, runs `SET LOCAL app.current_org = <org from context>`, executes the function, and commits — so RLS tenant isolation is automatic and impossible to forget.

**Rules of the architecture (fits on a sticky note):**
1. One folder per feature; handler.go + store.go.
2. Handlers never touch SQL; stores never touch `http.ResponseWriter`.
3. Plain SQL strings with pgx — no ORM, no code generation. What you read is what runs.
4. Shared code only in `web/` and `db/`. If only one feature uses it, it stays in that feature's folder.
5. No interfaces until a second implementation actually exists (tests use a real Postgres via testcontainers).

### 4.1 Category Hierarchy
- Adjacency list (`parent_id`) with `depth` column maintained by the store.
- Depth constraint: `depth <= 2` (0-indexed → 3 levels) enforced in store + DB CHECK.
- Reordering: `sort_order` integers; reorder endpoint accepts ordered id array, updates in one transaction.
- Delete flow: if products attached → API returns 409 with count; client prompts reassignment; `?reassign_to=<categoryId>` or `?detach=true` completes deletion.

### 4.2 Product Search & Filtering
- Postgres full-text: generated `tsvector` column over `name`, `sku`, `description` with GIN index; `websearch_to_tsquery` for queries.
- Trigram index (`pg_trgm`) on `name`/`sku` for partial matches.
- Filters compose into a single indexed query (status, price range, tags array, category join).
- Pagination: cursor-based internally, page/limit exposed (25/50/100).

### 4.3 CSV Import Pipeline (Async)
1. Client requests signed URL → uploads CSV to S3.
2. Client calls `POST /imports` with file key + column mapping.
3. API creates `import_jobs` row (status=queued), enqueues asynq task.
4. Worker streams CSV: validates each row (schema, SKU uniqueness, category resolution, plan limit).
5. Valid rows upsert in batches (500/txn); errors accumulated into an error-report CSV in S3.
6. Job status: queued → processing (progress %) → completed / completed_with_errors / failed.
7. Client polls `GET /imports/:id` for progress and error-report download URL.

Plan-limit check happens up front (same `checkPlanLimit` helper) (row count vs remaining quota) and per batch.

### 4.4 CSV Export
- `POST /exports` with current filters → async job → CSV in S3 → signed download URL (expires 1h).

### 4.5 Image Handling
- Direct-to-S3 uploads via presigned POST (max 5 MB, jpeg/png/webp).
- Worker generates thumbnails (200px, 800px) via Go `imaging`/`bimg` (libvips); stores variants.
- Max 10 images per product enforced in the media store.

### 4.6 Activity Log
- Store helper records `{org, user, entity_type, entity_id, action, diff}` on product/category mutations.
- Diff = changed fields old→new (JSON). Read endpoint paginated per product and org-wide (dashboard recent activity).

### 4.7 Billing & Plan Limits
- Stripe Checkout for upgrades; Stripe Customer Portal for payment method/invoices.
- Webhooks consumed: `checkout.session.completed`, `customer.subscription.updated|deleted`, `invoice.payment_failed`.
- Plan limits (products, categories, users) enforced by a `checkPlanLimit` store helper before inserts; returns 402 with upgrade hint.
- Grace handling: payment failure → status `past_due` (read-only after 7 days) → `canceled` reverts to Free limits (data retained, creation blocked past limits).

---

## 5. Landing Page Design

- Next.js SSG, fully static; pricing data imported from the same `plans.ts` config used by the back-office/billing (LP-03).
- SEO: metadata API, OG images, sitemap.xml, robots.txt.
- Cookie consent banner gating analytics scripts (GDPR).
- Performance budget: LCP < 2s, Lighthouse ≥ 90; images optimized via next/image.

---

## 6. Non-Functional Implementation

| Concern | Approach |
|---|---|
| Performance | Indexed queries, cursor pagination, Redis caching of dashboard counts (60s TTL) |
| Security | Secure headers middleware, CSRF (double-submit cookie), rate limiting (Redis: 100 req/min/user, 10/min auth endpoints), input validation (go-playground/validator), OWASP top-10 checklist in CI |
| GDPR | Org data export job (JSON+CSV bundle), account deletion (soft → 30-day purge), cookie consent |
| Accessibility | WCAG 2.1 AA; axe checks in CI |
| Backups | Managed Postgres PITR + daily snapshots (30-day retention) |
| Migrations | golang-migrate; plain SQL, forward-only, reviewed in PR |
| Testing | Go unit tests (services), integration tests with testcontainers-go (API + RLS isolation suite), E2E (Playwright: auth, product CRUD, import wizard) |
| CI/CD | GitHub Actions: lint → test → build → deploy preview → prod on main |

---

## 7. Environments

| Env | Purpose |
|---|---|
| local | Docker Compose: Postgres, Redis, MinIO, Stripe CLI |
| staging | Full stack, Stripe test mode, seeded demo tenant |
| production | HA API (2+ instances), managed Postgres, worker autoscaling |

---

## 8. Key Technical Decisions & Trade-offs

| Decision | Alternative | Why chosen |
|---|---|---|
| Shared schema + RLS | Schema-per-tenant | Ops simplicity at 10k tenants; RLS gives DB-level isolation |
| Postgres FTS | Meilisearch/ES | One less system; sufficient to 10k products/tenant; can swap later behind the product store (swap its search query only) |
| Adjacency list (depth ≤ 3) | Nested sets / ltree | Simplicity; depth is capped so recursive queries are trivial |
| Async CSV via queue | Sync request | Large files won't block/timeout; progress UX |
| Cookie-based JWT | localStorage tokens | XSS-resistant session handling |
| Go backend | Node/NestJS | Single static binary, small memory footprint, goroutines make CSV streaming & image workers cheap and fast |
| Plain SQL with pgx | GORM/ent/sqlc | Easiest to understand and debug — what you read is what runs; explicit RLS `SET LOCAL` per transaction |
| chi router | Gin, Echo | Plain `net/http` handlers — no framework magic to learn |
| 2-layer feature packages | Clean/hexagonal architecture | Fewer abstractions; new devs productive in a day; refactor to more layers only if complexity demands it |

---

## 9. Risks

| Risk | Mitigation |
|---|---|
| RLS misconfiguration → data leak | Isolation test suite runs in CI on every migration |
| Stripe webhook loss | Idempotent handlers + Stripe retry + reconciliation cron |
| Large CSV memory blowup | Streaming parser, batch upserts, 50k-row/25MB file cap |
| Search degradation at scale | Search lives in one store function — swap to Meilisearch later without API changes |
