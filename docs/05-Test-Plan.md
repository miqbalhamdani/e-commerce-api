# Test Plan
## SaaS Product & Category Management — Back-Office + Landing Page

**Version:** 1.0
**Date:** August 11, 2026
**Related:** PRD v2.0, TDD v1.0, API Spec v1.0, User Flow v1.0

---

## 1. Objectives & Scope

**Objective:** Verify that the single-phase release (Landing Page + Back-Office) meets all PRD requirements, with special emphasis on tenant isolation, RBAC, plan-limit enforcement, and CSV import integrity.

**In scope:** Landing page, auth & tenancy, categories, products, CSV import/export, media, team management, billing, dashboard, non-functional requirements (performance, security, accessibility).

**Out of scope:** Public API, integrations, multi-currency, custom fields, native mobile (per PRD non-goals).

---

## 2. Test Levels & Tooling (Go backend / Next.js frontend)

| Level | Target | Tooling | Gate |
|---|---|---|---|
| Unit | Go services (business rules), React components | Go `testing` + testify; Vitest + React Testing Library | ≥80% coverage on service packages |
| Integration | API endpoints against real Postgres/Redis | testcontainers-go, httptest | All endpoint suites green |
| **Tenant isolation** | RLS policies + app scoping | Dedicated Go suite (runs on every migration) | 100% pass, blocking |
| E2E | Critical user flows in browser | Playwright | All P0 flows green |
| Performance | API latency, search, landing page | k6 (API), Lighthouse CI (web) | Targets in §8 |
| Security | OWASP Top 10, authz matrix | ZAP baseline scan, manual checklist, gosec + govulncheck in CI | No high findings |
| Accessibility | WCAG 2.1 AA | axe-core in CI + manual keyboard/screen-reader pass | No critical violations |

CI pipeline: lint (golangci-lint, eslint) → unit → integration (+ isolation suite) → build → E2E on staging deploy → performance/a11y nightly.

---

## 3. Test Environments & Data

| Env | Use |
|---|---|
| CI (ephemeral) | Unit, integration, isolation suites via testcontainers |
| Staging | E2E, performance, security scans; Stripe test mode |

**Seed data:** 2 organizations (Org A, Org B) for isolation tests; per org: 3 users (admin/manager/viewer), 3-level category tree (12 nodes), 500 products; plus a "scale" tenant with 10,000 products for performance tests.

**Fixtures:** valid CSV (100 rows), dirty CSV (missing SKU, dup SKU, bad price, unknown category, bad encoding), 50k-row CSV, 26MB oversize CSV, images (valid jpg/png/webp, 6MB oversize, fake extension).

---

## 4. Functional Test Cases — Back-Office

Priority: **P0** = release-blocking, **P1** = major, **P2** = minor.

### 4.1 Auth & Tenancy

| ID | Case | Priority |
|---|---|---|
| AUTH-T01 | Signup creates user + org; verification email sent; login blocked until verified | P0 |
| AUTH-T02 | Verification link works once; expired (24h) link shows resend flow | P0 |
| AUTH-T03 | Login success/failure; generic error (no user enumeration) | P0 |
| AUTH-T04 | Google OAuth: new user (org-name prompt) and existing user (auto-link by verified email) | P1 |
| AUTH-T05 | Password reset: token single-use, 1h expiry, all sessions revoked after reset | P0 |
| AUTH-T06 | Refresh token rotation; reuse of rotated token revokes session family | P0 |
| AUTH-T07 | Auth endpoints rate-limited (10/min/IP → 429 + Retry-After) | P1 |
| AUTH-T08 | Signup with email that has a pending invite → joins existing org, no new org created | P1 |

### 4.2 Tenant Isolation (blocking suite)

| ID | Case | Priority |
|---|---|---|
| ISO-T01 | Org A user GET Org B product/category by id → 404 | P0 |
| ISO-T02 | Org A user PATCH/DELETE Org B resources → 404 | P0 |
| ISO-T03 | List endpoints never return cross-tenant rows (verified at DB level with RLS on) | P0 |
| ISO-T04 | product_categories join cannot link Org A product to Org B category | P0 |
| ISO-T05 | Import/export jobs, activity logs, images scoped per org | P0 |
| ISO-T06 | Direct SQL as app role without `app.current_org` set → zero rows / error | P0 |
| ISO-T07 | SKU/category-name uniqueness is per-org (same SKU allowed in two orgs) | P0 |

### 4.3 RBAC Matrix

Execute every mutating endpoint as each role; expected results:

| Action | Admin | Manager | Viewer |
|---|---|---|---|
| Product/category create/edit/delete | 2xx | 2xx | 403 |
| Bulk actions, CSV import | 2xx | 2xx | 403 |
| CSV export | 2xx | 2xx | 2xx |
| Invite/remove members, change roles | 2xx | 403 | 403 |
| Billing endpoints | 2xx | 403 | 403 |
| Org settings update | 2xx | 403 | 403 |

Plus: RBAC-T08 — UI hides restricted controls for Viewer (E2E); RBAC-T09 — cannot demote/remove last Admin (409, UI disabled).

### 4.4 Categories

| ID | Case | Priority |
|---|---|---|
| CAT-T01 | CRUD happy path; slug auto-generated; unique name/slug per org (409 on dup) | P0 |
| CAT-T02 | Depth: create at levels 1–3 OK; attempt level 4 → 400 max_depth_exceeded; UI disables level-3 parents | P0 |
| CAT-T03 | Reorder endpoint persists order; drag-drop optimistic UI reverts on API failure | P1 |
| CAT-T04 | Delete empty category → 204 | P0 |
| CAT-T05 | Delete category with products → 409 with count; `reassign_to` moves all product links; `detach` removes links | P0 |
| CAT-T06 | Delete category with children blocked (409 has_children) | P0 |
| CAT-T07 | Product counts accurate in tree (incl. after bulk category assign) | P1 |
| CAT-T08 | Free plan: 11th category blocked with 402 + upgrade modal | P0 |

### 4.5 Products

| ID | Case | Priority |
|---|---|---|
| PRD-T01 | Create with all fixed fields; SKU unique per org (409 links existing) | P0 |
| PRD-T02 | Validation: negative price rejected; name/SKU required; description HTML sanitized (script tags stripped) | P0 |
| PRD-T03 | Multi-category assignment; removing category doesn't delete product | P0 |
| PRD-T04 | Search: name, SKU exact & partial, description terms; empty query returns all | P0 |
| PRD-T05 | Filters combine (status+category+price range+tags); results correct | P0 |
| PRD-T06 | Sorting asc/desc on name, price, created_at, updated_at | P1 |
| PRD-T07 | Pagination: limits 25/50/100 enforced; meta totals correct | P1 |
| PRD-T08 | Duplicate: draft status, deduplicated `-copy` SKU, fields & image refs copied | P1 |
| PRD-T09 | Bulk: set_status / assign_category / delete on 500 ids; 501 ids rejected; partial-failure report accurate | P0 |
| PRD-T10 | Activity log records diffs (old→new) for updates; created/deleted entries; correct user attribution | P1 |
| PRD-T11 | Plan limits: creating past product quota → 402; bulk import respects quota | P0 |
| PRD-T12 | Status lifecycle draft→active→archived; archived excluded from default list filter if set | P1 |

### 4.6 Media

| ID | Case | Priority |
|---|---|---|
| MED-T01 | Presigned upload → register → thumbnails generated async; thumb_url appears | P1 |
| MED-T02 | Reject >5MB and non-image content types (fake-extension file rejected by content sniff) | P0 |
| MED-T03 | 11th image on a product → 409 | P1 |
| MED-T04 | Image reorder persists; delete removes S3 objects (verified) | P2 |

### 4.7 CSV Import / Export

| ID | Case | Priority |
|---|---|---|
| IMP-T01 | Happy path: 100-row CSV imports fully; products correct incl. category-path resolution | P0 |
| IMP-T02 | Dirty CSV: bad rows skipped, good rows imported; error report CSV lists row #, field, reason | P0 |
| IMP-T03 | `update_existing_by_sku=true` updates instead of duplicating; false → dup SKUs error rows | P0 |
| IMP-T04 | `create_missing_categories=false` → unknown category = row error; true → categories created (respecting depth ≤3) | P1 |
| IMP-T05 | 50k-row file completes; progress increases monotonically; worker memory stays bounded (streaming) | P0 |
| IMP-T06 | 26MB / 50,001-row file rejected at upload step | P1 |
| IMP-T07 | Import exceeding plan quota blocked pre-start with clear message | P0 |
| IMP-T08 | Job survives worker restart (asynq retry) or fails cleanly to `failed` with message | P1 |
| IMP-T09 | Concurrent job limit (5/org) → 429 on 6th | P2 |
| EXP-T01 | Export honors current filters; file matches list results; link expires after 1h | P1 |
| EXP-T02 | Re-import of an exported file round-trips without data loss | P1 |

### 4.8 Team & Invitations

| ID | Case | Priority |
|---|---|---|
| TEAM-T01 | Invite → email → accept (existing account & new account paths) → correct role | P0 |
| TEAM-T02 | Expired (7d) / revoked invite link → friendly error | P1 |
| TEAM-T03 | Role change effective immediately (next request enforces new role) | P0 |
| TEAM-T04 | Removed member's sessions revoked; subsequent requests 401 | P0 |
| TEAM-T05 | User-quota enforcement per plan on invite (402) | P0 |

### 4.9 Billing

| ID | Case | Priority |
|---|---|---|
| BIL-T01 | Free→Starter→Pro upgrade via Stripe Checkout (test mode); webhook updates plan; new limits active immediately | P0 |
| BIL-T02 | Downgrade blocked while usage exceeds target plan; allowed after archive/delete | P0 |
| BIL-T03 | Webhook signature verification: invalid signature → 400, no state change; duplicate event idempotent | P0 |
| BIL-T04 | payment_failed → past_due banner; after grace, creates blocked (reads OK); recovery restores | P1 |
| BIL-T05 | Usage bars match actual counts | P2 |

### 4.10 Dashboard

| ID | Case | Priority |
|---|---|---|
| DASH-T01 | Stat totals and status breakdown correct after CRUD/bulk/import operations | P1 |
| DASH-T02 | Recent activity shows org-wide last 20 with correct attribution; links navigate to entity | P2 |

---

## 5. Functional Test Cases — Landing Page

| ID | Case | Priority |
|---|---|---|
| LP-T01 | Renders correctly at 360px, 768px, 1440px breakpoints | P0 |
| LP-T02 | All CTAs route: Start Free → signup; Login → login; per-plan CTA → signup with plan param | P0 |
| LP-T03 | Pricing values match `plans.ts` config (single source of truth) | P0 |
| LP-T04 | SEO: title/meta/OG tags present; sitemap.xml & robots.txt served | P1 |
| LP-T05 | Cookie banner blocks analytics until consent; choice persisted | P1 |
| LP-T06 | Lighthouse: Performance ≥90, SEO ≥90, LCP <2s (nightly CI) | P0 |

---

## 6. E2E Scenarios (Playwright — P0 set)

1. **Golden path:** Landing → signup → verify (mailhog) → onboarding → create 3-level categories → create product with image → search/filter finds it → logout/login persists everything.
2. **Import journey:** Login as manager → import dirty 1k-row CSV → watch progress → download error report → verify counts in list & dashboard.
3. **Team journey:** Admin invites manager & viewer → each accepts → viewer sees read-only UI → manager edits product → activity log shows both users' actions.
4. **Billing journey:** Free org hits category limit → upgrade modal → Stripe test checkout → limit lifted → create succeeds.
5. **Category delete with reassign:** create products in a category → delete → reassign flow → products appear in target category.

---

## 7. Security Testing

| Area | Checks |
|---|---|
| Injection | SQLi attempts on search/filter params (sqlc parameterized — verify); stored XSS via product description (sanitizer strips scripts/event handlers) |
| AuthZ | Full RBAC matrix (§4.3); IDOR sweep: enumerate ids across tenants (ISO suite) |
| Session | Cookies httpOnly/Secure/SameSite; CSRF token required on mutations; logout revokes refresh token |
| Rate limiting | Auth brute-force (429), API flood (100/min) |
| Uploads | Content-type sniffing, size caps, S3 keys unguessable, signed URLs expire |
| Webhooks | Stripe signature required; replay (idempotency) test |
| Headers | CSP, HSTS, X-Content-Type-Options, frame-ancestors verified |
| Supply chain | gosec, govulncheck, npm audit in CI |
| Scan | OWASP ZAP baseline against staging; no High findings to ship |

---

## 8. Performance Testing (k6 + Lighthouse)

Targets on the 10k-product "scale" tenant:

| Metric | Target |
|---|---|
| Product list p95 | < 300ms |
| Search query p95 | < 500ms |
| Product create p95 | < 400ms |
| Category tree p95 | < 300ms |
| Sustained load | 200 RPS mixed read, error rate < 0.1% |
| 50k-row import | completes < 10 min; worker RSS < 512MB |
| Back-office page load | < 2s (LCP) |
| Landing page | LCP < 2s, Lighthouse ≥ 90 |

---

## 9. Accessibility Testing

- Automated: axe-core on landing page + all back-office screens (CI).
- Manual: full keyboard navigation of product form, category tree (incl. reorder alternative to drag-drop), import wizard, modals (focus trap, ESC).
- Screen reader smoke (NVDA/VoiceOver): landing page, product list, forms with errors announced.
- Color contrast ≥ 4.5:1; status conveyed by more than color (badges have text).

**Exit:** no critical/serious axe violations; keyboard path exists for every mutation.

---

## 10. Regression & Release Gates

**Entry criteria (per feature):** code merged, unit+integration green, feature deployed to staging.

**Release gates (all must pass):**
1. 100% P0 test cases pass; ≥95% P1 pass with no open blockers.
2. Tenant-isolation suite: 100% pass (hard gate, runs on every migration).
3. RBAC matrix: 100% pass.
4. E2E P0 scenarios green on staging.
5. ZAP scan: zero High; gosec/govulncheck clean.
6. Performance targets met on scale tenant.
7. Accessibility exit criteria met.
8. Stripe test-mode billing journey verified end-to-end.

**Defect SLAs:** P0 fix before release · P1 fix or explicitly waived by product owner · P2 backlog.

---

## 11. Risks to Test Coverage

| Risk | Mitigation |
|---|---|
| Stripe webhooks hard to test locally | Stripe CLI event forwarding in dev; recorded-event fixtures in integration tests |
| Drag-and-drop flaky in E2E | Test reorder via API + one stable Playwright DnD helper; keyboard reorder covers a11y path |
| Email flows in CI | Mailhog/Mailpit container; assert on captured messages |
| Large-file tests slow CI | 50k-row import runs nightly, not per-PR |
